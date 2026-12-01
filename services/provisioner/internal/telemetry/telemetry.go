// Package telemetry は OpenTelemetry の計装（docs/otel-design.md 3 章）。
//
// OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない（外へ何も送らず、ゴルーチンも増やさない）。
// 送り先、サービス名、リソースの属性は OTEL_EXPORTER_OTLP_ENDPOINT・OTEL_SERVICE_NAME・
// OTEL_RESOURCE_ATTRIBUTES で決まる（compose が渡す。サービス独自の変数は増やさない）。
//
// このパッケージは各サービスのモジュールに同じ中身で置く（サービスどうしで import しない決まりのため）。
// 直すときは 8 つのモジュールの internal/telemetry をそろえて直す。
package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	// ScopeName は、このパッケージとサービスの業務メトリクスが使う計装の名前。
	ScopeName = "naas/telemetry"

	// EndpointEnv が空なら計装を丸ごと無効にする。
	EndpointEnv = "OTEL_EXPORTER_OTLP_ENDPOINT"

	shutdownTimeout = 5 * time.Second // 終了のときに flush を待つ上限
	errorLogEvery   = time.Minute     // 送信の失敗などを警告に出す間隔（その間の失敗はまとめて数える）

	queueSize        = 512  // span とログの待ち行列（あふれたら捨てる）
	maxValueLen      = 1024 // 属性の値とログの本文の長さの上限（バイト）
	maxSpanAttrs     = 64   // span 1 本の属性の数の上限
	maxSpanEvents    = 32   // span 1 本のイベントの数の上限
	maxLogAttrs      = 32   // ログ 1 件の属性の数の上限
	exportTimeout    = 10 * time.Second
	exportIdleConn   = 30 * time.Second // 送信の接続を使い回す上限（メトリクスの間隔 60 秒より短くする）
	logsPerSecond    = 10               // OTLP に送るログの上限（毎秒）
	logBurst         = 20               // 一度に送れるログの数
	defaultInterval  = 60 * time.Second // メトリクスを送る間隔
	exportRetryCount = 1                // 使い回した接続が閉じられていたときにやり直す回数
)

// exportInterval はメトリクスを送る間隔（試験で短くする）。
var exportInterval = defaultInterval

// state は有効なときの計装。nil なら無効（どの関数もそのまま素通しする）。
type state struct {
	tp     *sdktrace.TracerProvider
	mp     *sdkmetric.MeterProvider
	lp     *sdklog.LoggerProvider
	tracer trace.Tracer
	prop   propagation.TextMapPropagator
	logs   *logLimiter

	serverDuration metric.Float64Histogram
	clientDuration metric.Float64Histogram

	shutdownOnce sync.Once
	shutdownErr  error
}

var current atomic.Pointer[state]

// Enabled は計装が有効かどうか。
func Enabled() bool { return current.Load() != nil }

// Telemetry は Setup が作った計装。Shutdown で送り残しを flush する。nil でも使える。
type Telemetry struct {
	st *state
}

// Options は Setup の設定。
type Options struct {
	// ServiceName は OTEL_SERVICE_NAME が空のときの service.name（例 "naas-tenant"）。
	ServiceName string
	// Logger は計装そのものの警告（送信の失敗、ログを上限で捨てた件数など）を出すロガー。
	// 標準出力だけに出すものを渡す（OTLP に送るロガーを渡すと、送信の失敗が送信を呼ぶ）。nil なら slog.Default。
	Logger *slog.Logger
}

// exporters は試験で差し替えるための送り口。
type exporters struct {
	span   sdktrace.SpanExporter
	reader sdkmetric.Reader
	log    sdklog.Exporter
}

// Setup は環境変数を読んで計装を始める。OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない。
// 失敗したときは無効の *Telemetry とエラーを返す（計装の失敗でサービスを止めない）。
func Setup(ctx context.Context, o Options) (*Telemetry, error) {
	if os.Getenv(EndpointEnv) == "" {
		return &Telemetry{}, nil
	}
	hc := exportHTTPClient()
	tex, err := otlptracehttp.New(ctx, otlptracehttp.WithHTTPClient(hc))
	if err != nil {
		return &Telemetry{}, err
	}
	mex, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithHTTPClient(hc),
		otlpmetrichttp.WithTemporalitySelector(sdkmetric.DeltaTemporalitySelector))
	if err != nil {
		return &Telemetry{}, err
	}
	lex, err := otlploghttp.New(ctx, otlploghttp.WithHTTPClient(hc))
	if err != nil {
		return &Telemetry{}, err
	}
	return setup(ctx, o, exporters{
		span:   tex,
		reader: sdkmetric.NewPeriodicReader(mex, sdkmetric.WithInterval(exportInterval)),
		log:    lex,
	})
}

// exportHTTPClient は OTLP の送信に使うクライアント。環境変数のプロキシは使わない（内部の Collector に直接送る）。
// 使わない接続は 30 秒で閉じ（60 秒ごとのメトリクスの送信が、Collector に閉じられた古い接続に当たらないように）、
// それでも使い回した接続が閉じられていたら（EOF、接続のリセット）1 回だけ送り直す。
// otlp*http の再送は、この種類の失敗を再送の対象にしないため。
func exportHTTPClient() *http.Client {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          10,
		IdleConnTimeout:       exportIdleConn,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{Transport: retryClosedConn{next: tr}, Timeout: exportTimeout}
}

// retryClosedConn は、使い回した接続が相手に閉じられていたときの失敗を 1 回だけやり直す。
// 本文を作り直せる（GetBody がある）要求だけをやり直す。
type retryClosedConn struct{ next http.RoundTripper }

func (t retryClosedConn) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	for i := 0; i < exportRetryCount && err != nil && closedConn(err) && r.GetBody != nil && r.Context().Err() == nil; i++ {
		body, gerr := r.GetBody()
		if gerr != nil {
			break
		}
		r2 := r.Clone(r.Context())
		r2.Body = body
		resp, err = t.next.RoundTrip(r2)
	}
	return resp, err
}

// closedConn は、使い回した接続が相手に閉じられていたときの失敗かどうか。net/http の
// errServerClosedIdle（"http: server closed idle connection"）は公開されていないので、文で見分ける。
//
// 相手が本文を読み切ったあと、応答を返す前に接続が切れた場合も同じ失敗になるので、送り直すと同じデータが
// 2 回届くことがある（span、データポイント、ログが 1 回分重なる）。届かないよりよいので、これは受け入れる。
func closedConn(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		strings.Contains(err.Error(), "http: server closed idle connection")
}

func setup(ctx context.Context, o Options, ex exporters) (*Telemetry, error) {
	logger := o.Logger
	if logger == nil {
		logger = slog.Default()
	}
	res, err := newResource(ctx, o.ServiceName)
	if err != nil {
		return &Telemetry{}, err
	}

	limits := sdktrace.NewSpanLimits()
	limits.AttributeValueLengthLimit = maxValueLen
	limits.AttributeCountLimit = maxSpanAttrs
	limits.EventCountLimit = maxSpanEvents
	limits.AttributePerEventCountLimit = 16
	limits.LinkCountLimit = 8
	limits.AttributePerLinkCountLimit = 16
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSpanLimits(limits),
		// 全件を記録する（parentbased_always_on）。間引きは Collector でまとめて行う
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
		// ctx に載せた属性（構築ジョブの job.kind と job.id）をすべての span に付ける
		sdktrace.WithSpanProcessor(ctxAttrsProcessor{}),
		sdktrace.WithBatcher(scrubExporter{ex.span}, sdktrace.WithMaxQueueSize(queueSize), sdktrace.WithMaxExportBatchSize(queueSize)),
	)
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(ex.reader))
	lp := sdklog.NewLoggerProvider(
		sdklog.WithResource(res),
		sdklog.WithAttributeCountLimit(maxLogAttrs),
		sdklog.WithAttributeValueLengthLimit(maxValueLen),
		sdklog.WithProcessor(&logFilter{next: sdklog.NewBatchProcessor(ex.log,
			sdklog.WithMaxQueueSize(queueSize), sdklog.WithExportMaxBatchSize(queueSize))}),
	)

	st := &state{
		tp: tp, mp: mp, lp: lp, tracer: tp.Tracer(ScopeName), prop: propagation.TraceContext{},
		logs: newLogLimiter(logsPerSecond, logBurst, logger),
	}
	meter := mp.Meter(ScopeName)
	if st.serverDuration, err = meter.Float64Histogram("http.server.request.duration",
		metric.WithDescription("受けた HTTP 要求の処理時間"), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(durationBuckets...)); err != nil {
		return shutdownOnError(tp, mp, lp, err)
	}
	if st.clientDuration, err = meter.Float64Histogram("http.client.request.duration",
		metric.WithDescription("外への HTTP 呼び出しの時間（宛先のサービスと結果ごと）"), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(durationBuckets...)); err != nil {
		return shutdownOnError(tp, mp, lp, err)
	}
	// Go ランタイム：メモリ、ゴルーチン数、GC の目標など 8 個
	if err := runtime.Start(runtime.WithMeterProvider(mp)); err != nil {
		return shutdownOnError(tp, mp, lp, err)
	}

	otel.SetErrorHandler(&errorHandler{log: logger})
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetTextMapPropagator(st.prop)
	current.Store(st)
	return &Telemetry{st: st}, nil
}

func shutdownOnError(tp *sdktrace.TracerProvider, mp *sdkmetric.MeterProvider, lp *sdklog.LoggerProvider, err error) (*Telemetry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	_ = tp.Shutdown(ctx)
	_ = mp.Shutdown(ctx)
	_ = lp.Shutdown(ctx)
	return &Telemetry{}, err
}

// durationBuckets は処理時間のヒストグラムの境目（秒）。バケットは 8 個（境目 7 個）。
var durationBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 5}

// Shutdown は送り残しを flush して計装を止める。待つのは ctx の期限と 5 秒の短いほう。
// 2 回目からは何もしない。無効のときも何もしない。
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil || t.st == nil {
		return nil
	}
	return t.st.shutdown(ctx)
}

// Shutdown は、いま有効な計装を止めて送り残しを flush する（待つのは ctx の期限と 5 秒の短いほう）。
// graceful shutdown の中で、HTTP サーバーを止めたあとの残り時間の ctx を渡して呼ぶ（全体の時間を延ばさない）。
func Shutdown(ctx context.Context) error {
	st := current.Load()
	if st == nil {
		return nil
	}
	return st.shutdown(ctx)
}

func (st *state) shutdown(ctx context.Context) error {
	st.shutdownOnce.Do(func() {
		current.CompareAndSwap(st, nil)
		ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()
		st.logs.report(true)
		st.shutdownErr = errors.Join(st.tp.Shutdown(ctx), st.mp.Shutdown(ctx), st.lp.Shutdown(ctx))
	})
	return st.shutdownErr
}

// newResource は service.name（既定値）と環境変数の属性からリソースを作る。
// OTEL_SERVICE_NAME と OTEL_RESOURCE_ATTRIBUTES が既定値より優先する。
// service.version は付けない（コミットのたびに全サービスを作り直すため、配備側でも渡さない）。
func newResource(ctx context.Context, serviceName string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{}
	if serviceName != "" {
		attrs = append(attrs, attribute.String("service.name", serviceName))
	}
	return resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attrs...),
		resource.WithFromEnv(),
	)
}

// errorHandler は送信の失敗などを、1 分に 1 行の警告にまとめて出す
// （Collector が止まっていてもログがあふれないように）。標準出力にだけ出す。
type errorHandler struct {
	log *slog.Logger

	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (h *errorHandler) Handle(err error) {
	h.mu.Lock()
	now := time.Now()
	if !h.last.IsZero() && now.Sub(h.last) < errorLogEvery {
		h.suppressed++
		h.mu.Unlock()
		return
	}
	n := h.suppressed
	h.last, h.suppressed = now, 0
	h.mu.Unlock()
	h.log.Warn("OpenTelemetry の送信に失敗しました（同じ種類の警告は 1 分に 1 回だけ出します）",
		"err", redactString(err.Error()), "suppressed", n)
}
