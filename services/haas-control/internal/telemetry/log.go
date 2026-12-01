package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/trace"
)

// LogHandler は、いまの slog のハンドラー（標準出力の JSON）に trace_id と span_id を足したものを返す。
// 標準出力にはこれまでどおりすべてのログを全文で出す。
// 計装が有効なら、WARN 以上のログを OTLP にも送る。OTLP に送るのは、許可した名前の属性（ID や
// 値の種類が限られるもの）だけで、エラーは本文ではなく種類（error.type）だけにする。件数にも上限を付ける
// （毎秒 10 件。超えたぶんは数えて捨て、まとめて 1 行で標準出力に知らせる）。Setup のあとに呼ぶ。
func (t *Telemetry) LogHandler(base slog.Handler) slog.Handler {
	h := slog.Handler(&traceHandler{next: base})
	if t == nil || t.st == nil {
		return h
	}
	otlp := &otlpHandler{next: otelslog.NewHandler(ScopeName, otelslog.WithLoggerProvider(t.st.lp)), limit: t.st.logs}
	return &fanout{handlers: []slog.Handler{h, otlp}}
}

// traceHandler は ctx に記録中の span があれば trace_id と span_id を足す。
type traceHandler struct{ next slog.Handler }

func (h *traceHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && sc.IsSampled() {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.next.Handle(ctx, r)
}

func (h *traceHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &traceHandler{next: h.next.WithAttrs(as)}
}

func (h *traceHandler) WithGroup(name string) slog.Handler {
	return &traceHandler{next: h.next.WithGroup(name)}
}

// fanout は 1 件のログを複数のハンドラーに渡す。
type fanout struct{ handlers []slog.Handler }

func (f *fanout) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (f *fanout) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range f.handlers {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (f *fanout) WithAttrs(as []slog.Attr) slog.Handler {
	hs := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		hs[i] = h.WithAttrs(as)
	}
	return &fanout{handlers: hs}
}

func (f *fanout) WithGroup(name string) slog.Handler {
	hs := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		hs[i] = h.WithGroup(name)
	}
	return &fanout{handlers: hs}
}

// allowedLogKeys は OTLP に送ってよいログの属性。ID か、値の種類が限られるものだけ
// （各サービスの WARN 以上のログと With で使っている名前から選んだ）。
// 実際のパス（path）、API キーの接頭辞（prefix）、設定の値、利用者が入力した文章などは入れない。
//
// 注意：code、id、status、method などの一般的な名前も通す。ログを書くときに、これらの名前で秘密や
// 利用者の入力（トークン、メールアドレス、入力された文章など）を渡すと、そのまま外（New Relic）へ出る。
// これらの名前には、ID か、決まった値（状態コード、エラーの符号など）だけを入れること。
var allowedLogKeys = map[string]bool{
	// ID（インスタンスの ID と内部の利用者 ID はログに載せてよい。docs/otel-design.md 3.5）
	"instance_id": true, "instance": true, "netbox_id": true, "headscale_id": true, "job_id": true,
	"user_id": true, "sub": true, "actor_id": true, "passkey_id": true, "id": true, "worker_id": true,
	// 値の種類が限られるもの
	"job_type": true, "job_kind": true, "actor_role": true, "status": true, "code": true, "method": true,
	"pattern": true, "listener": true, "component": true, "service": true, "template": true, "task": true,
	"scope": true, "peer": true, "retryable": true, "rolled_back": true, "give_up": true, "given_up": true,
	// 数と時間
	"attempts": true, "attempt": true, "count": true, "rows": true, "bytes": true, "max_bytes": true,
	"duration": true, "duration_ms": true, "ms": true, "retry_in": true, "retry_after": true,
	"suppressed": true, "max_concurrent_jobs": true,
}

// otlpHandler は OTLP に送るログを絞る（WARN 以上、件数の上限、許可した属性、エラーは種類だけ）。
type otlpHandler struct {
	next    slog.Handler
	limit   *logLimiter
	grouped bool // WithGroup のあと。グループの中の属性は送らない
}

func (h *otlpHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && h.next.Enabled(ctx, l)
}

func (h *otlpHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < slog.LevelWarn || !h.limit.allow() {
		return nil
	}
	nr := slog.NewRecord(r.Time, r.Level, truncate(redactString(r.Message), maxValueLen), r.PC)
	if !h.grouped {
		r.Attrs(func(a slog.Attr) bool {
			if a, ok := otlpAttr(a); ok {
				nr.AddAttrs(a)
			}
			return true
		})
	}
	return h.next.Handle(ctx, nr)
}

func (h *otlpHandler) WithAttrs(as []slog.Attr) slog.Handler {
	if h.grouped {
		return h
	}
	var kept []slog.Attr
	for _, a := range as {
		if a, ok := otlpAttr(a); ok {
			kept = append(kept, a)
		}
	}
	return &otlpHandler{next: h.next.WithAttrs(kept), limit: h.limit}
}

func (h *otlpHandler) WithGroup(string) slog.Handler {
	return &otlpHandler{next: h.next, limit: h.limit, grouped: true}
}

// otlpAttr は OTLP に送る形にした属性を返す。送らないものは false。
// エラー（err、error、または error の値）は本文を送らず、種類だけを error.type にする。
func otlpAttr(a slog.Attr) (slog.Attr, bool) {
	a.Value = a.Value.Resolve()
	if a.Value.Kind() == slog.KindAny {
		if err, ok := a.Value.Any().(error); ok {
			return slog.String("error.type", errorKind(err)), true
		}
	}
	if a.Key == "err" || a.Key == "error" {
		return slog.String("error.type", "error"), true
	}
	if !allowedLogKeys[a.Key] {
		return a, false
	}
	if a.Key == "method" && a.Value.Kind() == slog.KindString {
		// 標準外のメソッドの文字列をそのまま送らない
		return slog.String(a.Key, normalizeMethod(a.Value.String())), true
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, truncate(redactString(a.Value.String()), maxValueLen)), true
	case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindBool, slog.KindDuration, slog.KindTime:
		return a, true
	}
	// グループ、スライス、構造体などは送らない
	return a, false
}

// errorKind はエラーの種類（本文は含めない）。包んでいるだけの型を飛ばし、最初に見つかった具体的な型の名前を返す。
func errorKind(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	for e := err; e != nil; {
		switch name := fmt.Sprintf("%T", e); name {
		case "*errors.errorString", "*fmt.wrapError", "*fmt.wrapErrors", "*errors.joinError":
		default:
			return name
		}
		switch u := e.(type) {
		case interface{ Unwrap() error }:
			e = u.Unwrap()
		case interface{ Unwrap() []error }:
			if es := u.Unwrap(); len(es) > 0 {
				e = es[0]
			} else {
				e = nil
			}
		default:
			e = nil
		}
	}
	return "error"
}

// truncate は s を n バイトまでにする（UTF-8 の途中で切らない）。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// logLimiter は OTLP に送るログの件数の上限（トークンバケット）。捨てた件数は、1 分に 1 回、
// 標準出力のロガーにまとめて出す。
type logLimiter struct {
	rate  float64
	burst float64
	log   *slog.Logger

	mu         sync.Mutex
	tokens     float64
	last       time.Time
	dropped    int
	lastReport time.Time
	now        func() time.Time
}

func newLogLimiter(perSecond, burst int, log *slog.Logger) *logLimiter {
	return &logLimiter{rate: float64(perSecond), burst: float64(burst), tokens: float64(burst), log: log, now: time.Now}
}

func (l *logLimiter) allow() bool {
	l.mu.Lock()
	now := l.now()
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+now.Sub(l.last).Seconds()*l.rate)
	}
	l.last = now
	ok := l.tokens >= 1
	if ok {
		l.tokens--
	} else {
		l.dropped++
	}
	l.mu.Unlock()
	l.report(false)
	return ok
}

// report は捨てた件数を出す。force でなければ 1 分に 1 回まで。
func (l *logLimiter) report(force bool) {
	l.mu.Lock()
	now := l.now()
	if l.dropped == 0 || (!force && !l.lastReport.IsZero() && now.Sub(l.lastReport) < errorLogEvery) {
		l.mu.Unlock()
		return
	}
	n := l.dropped
	l.dropped, l.lastReport = 0, now
	l.mu.Unlock()
	l.log.Warn("OTLP に送るログが上限（毎秒 10 件）を超えたため、超えたぶんを送りませんでした（標準出力には出ています）",
		"dropped", n)
}

// logFilter は OTLP に送る直前のもう一段の守り：WARN 未満を落とし、許可していない属性を落とし、
// 文字列を伏せて切る（otelslog 以外から送られたログにも効く）。
type logFilter struct{ next sdklog.Processor }

func (p *logFilter) Enabled(ctx context.Context, param sdklog.EnabledParameters) bool {
	return param.Severity >= otellog.SeverityWarn && p.next.Enabled(ctx, param)
}

func (p *logFilter) OnEmit(ctx context.Context, r *sdklog.Record) error {
	if r.Severity() < otellog.SeverityWarn {
		return nil
	}
	var kept []attribute.KeyValue
	r.WalkAttributes(func(kv attribute.KeyValue) bool {
		if string(kv.Key) == "error.type" || allowedLogKeys[string(kv.Key)] {
			switch kv.Value.Type() {
			case attribute.STRING:
				kept = append(kept, attribute.String(string(kv.Key), truncate(redactString(kv.Value.AsString()), maxValueLen)))
			case attribute.BOOL, attribute.INT64, attribute.FLOAT64:
				kept = append(kept, kv)
			}
		}
		return true
	})
	r.SetAttributes(kept...)
	if b := r.Body(); b.Type() == attribute.STRING {
		r.SetBody(attribute.StringValue(truncate(redactString(b.AsString()), maxValueLen)))
	} else {
		r.SetBody(attribute.Value{})
	}
	return p.next.OnEmit(ctx, r)
}

func (p *logFilter) Shutdown(ctx context.Context) error   { return p.next.Shutdown(ctx) }
func (p *logFilter) ForceFlush(ctx context.Context) error { return p.next.ForceFlush(ctx) }
