package telemetry

import (
	"net/http"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// SkipPatterns は、ここに挙げたパターン（mux に登録したとおりの文字列）で span を作らない判定を返す。
func SkipPatterns(patterns ...string) func(string) bool {
	set := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		set[p] = true
	}
	return func(p string) bool { return set[p] }
}

// HTTPHandler は、内部のサービスから受けた HTTP 要求に span を作り、要求数と処理時間を数える。
// 呼び出し元から届いた traceparent を引き継ぐ（サービスをまたいでトレースをつなぐ）。
//
// span 名と http.route は「メソッド + ルートのひな形」（mux に登録したパターン。例 GET /v1/instances/{id}）。
// 実際のパス、クエリー、ヘッダー、接続元のアドレスは属性にしない。
// skip が真を返すパターン（ヘルスチェック、静的ファイル、画面のポーリングなど）と、
// mux のどのパターンにも合わない要求には span を作らない。そのときは呼び出し先にも
// 「記録しない」を伝え（traceparent の sampled を落とす）、先のサービスでも span を作らせない。
// メトリクスはどの要求でも数える（ラベルはメソッド、ルート、状態コードだけ）。
func HTTPHandler(mux *http.ServeMux, next http.Handler, skip func(pattern string) bool) http.Handler {
	return httpHandler(mux, next, skip, true)
}

// PublicHTTPHandler は HTTPHandler と同じだが、外（利用者のブラウザーなど）から要求を受ける入口に使う。
// 届いた traceparent と tracestate は使わず、いつも新しいトレースを始める（外から sampled や
// トレース ID を決めさせない）。
func PublicHTTPHandler(mux *http.ServeMux, next http.Handler, skip func(pattern string) bool) http.Handler {
	return httpHandler(mux, next, skip, false)
}

func httpHandler(mux *http.ServeMux, next http.Handler, skip func(pattern string) bool, extract bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := current.Load()
		if st == nil {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		_, pattern := mux.Handler(r)
		route := routeOf(pattern)
		method := normalizeMethod(r.Method)

		ctx := r.Context()
		if extract {
			ctx = st.prop.Extract(ctx, propagation.HeaderCarrier(r.Header))
		} else {
			// 外から届いたものも、ctx に先に入っているものも引き継がない
			ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
		}
		var span trace.Span
		if pattern == "" || (skip != nil && skip(pattern)) {
			ctx = Untraced(ctx)
		} else {
			opts := []trace.SpanStartOption{
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.request.method", method),
					attribute.String("http.route", route),
				),
			}
			if !extract {
				opts = append(opts, trace.WithNewRoot())
			}
			ctx, span = st.tracer.Start(ctx, spanName(method, route), opts...)
			ctx = withDBBudget(ctx, span)
		}

		status := 0
		hooked := httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					if status == 0 {
						status = code
					}
					next(code)
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(b []byte) (int, error) {
					if status == 0 {
						status = http.StatusOK
					}
					return next(b)
				}
			},
		})
		completed := false
		defer func() {
			// panic で抜けたときは 500 として数え、panic はそのまま上へ伝える。
			// ただし http.ErrAbortHandler（クライアントの中断で処理をやめる合図）は 500 にせず、
			// span も Error にしない（状態コードがまだなければ 499 として数える）
			var rec any
			aborted := false
			if !completed {
				rec = recover()
				aborted = rec == http.ErrAbortHandler
			}
			switch {
			case aborted && status == 0:
				status = statusClientClosed
			case !completed && !aborted:
				status = http.StatusInternalServerError
			case status == 0:
				status = http.StatusOK
			}
			defer func() {
				if rec != nil {
					panic(rec)
				}
			}()
			attrs := []attribute.KeyValue{
				attribute.String("http.request.method", method),
				attribute.Int("http.response.status_code", status),
			}
			if route != "" {
				attrs = append(attrs, attribute.String("http.route", route))
			}
			st.serverDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(attrs...))
			if span != nil {
				span.SetAttributes(attribute.Int("http.response.status_code", status))
				if status >= 500 {
					span.SetStatus(codes.Error, "")
				}
				span.End()
			}
		}()
		next.ServeHTTP(hooked, r.WithContext(ctx))
		completed = true
	})
}

// statusClientClosed は、クライアントが中断した要求を数えるときの状態コード（nginx の 499 にならう）。
const statusClientClosed = 499

// routeOf は ServeMux のパターン（"GET /v1/x/{id}"、"/healthz" など）からルートのひな形を取り出す。
func routeOf(pattern string) string {
	if pattern == "" {
		return ""
	}
	if _, rest, ok := strings.Cut(pattern, " "); ok {
		pattern = strings.TrimLeft(rest, " \t")
	}
	// ホスト付きのパターン（example.com/x）はホストを落とす
	if i := strings.IndexByte(pattern, '/'); i > 0 {
		pattern = pattern[i:]
	}
	return pattern
}

func spanName(method, route string) string {
	if route == "" {
		return method
	}
	return method + " " + route
}

// normalizeMethod は、知らないメソッドを _OTHER にまとめる（値の種類を増やさない）。
func normalizeMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	}
	return "_OTHER"
}

// TransportOption は Transport の動きを変える。
type TransportOption func(*transport)

// WithoutPropagation は、呼び出し先に traceparent を送らない（span は作る）。
// テナントのコンテナ（Headscale、NetBox など）を呼ぶときに使う。
func WithoutPropagation() TransportOption { return func(t *transport) { t.propagate = false } }

// Transport は外への HTTP 呼び出しに子の span を作り、W3C の traceparent を付ける。
// peer は宛先のサービス名（"tenant"、"headscale" など）。メトリクスのラベルになるので、
// ホスト名ではなく固定の名前を渡す。base が nil なら http.DefaultTransport。
//
// 呼び出しの ctx に span がなければ（要求の外の、空振りのポーリングなど）span を作らず、traceparent も付けない。
// span の属性はメソッド、宛先の名前、状態コードだけ（URL は載せない）。状態を Error にするのは、
// 通信の失敗と 5xx だけ（4xx は呼び出し元が扱う結果なので Unset のまま）。無効のときは base をそのまま使う。
func Transport(peer string, base http.RoundTripper, opts ...TransportOption) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	t := &transport{peer: peer, base: base, propagate: true}
	for _, o := range opts {
		o(t)
	}
	return t
}

type transport struct {
	peer      string
	base      http.RoundTripper
	propagate bool
}

func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	st := current.Load()
	if st == nil {
		return t.base.RoundTrip(r)
	}
	start := time.Now()
	ctx := r.Context()
	var span trace.Span
	if trace.SpanContextFromContext(ctx).IsValid() {
		method := normalizeMethod(r.Method)
		ctx, span = st.tracer.Start(ctx, method+" "+t.peer,
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(attribute.String("http.request.method", method), attribute.String("peer.service", t.peer)))
		r = r.Clone(ctx)
		if t.propagate {
			st.prop.Inject(ctx, propagation.HeaderCarrier(r.Header))
		}
	}
	resp, err := t.base.RoundTrip(r)
	outcome := "success"
	if err != nil || resp.StatusCode >= 500 {
		outcome = "failure"
	}
	if span != nil {
		switch {
		case err != nil:
			span.SetAttributes(attribute.String("error.type", errorType(err)))
			span.SetStatus(codes.Error, "")
		default:
			span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
			if resp.StatusCode >= 500 {
				span.SetStatus(codes.Error, "")
			}
		}
		span.End()
	}
	st.clientDuration.Record(ctx, time.Since(start).Seconds(), metric.WithAttributes(
		attribute.String("peer.service", t.peer),
		attribute.String("outcome", outcome),
	))
	return resp, err
}
