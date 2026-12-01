package telemetry

import (
	"context"
	"errors"
	"math/rand/v2"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// ctxAttrsKey は WithSpanAttributes で ctx に載せた属性のキー。
type ctxAttrsKey struct{}

// WithSpanAttributes は、この ctx から先で作るすべての span（StartSpan などの span、HTTPHandler の
// 受け口の span、Transport の呼び出しの span）に attrs を付ける。構築ジョブの job.kind と job.id に使う
// （Collector の tail_sampling は根の span を待たずに判定するため、どの span からもジョブだと分かるようにする）。
// 無効のときは ctx をそのまま返す。
func WithSpanAttributes(ctx context.Context, attrs ...attribute.KeyValue) context.Context {
	if current.Load() == nil || len(attrs) == 0 {
		return ctx
	}
	prev, _ := ctx.Value(ctxAttrsKey{}).([]attribute.KeyValue)
	merged := make([]attribute.KeyValue, 0, len(prev)+len(attrs))
	merged = append(append(merged, prev...), attrs...)
	return context.WithValue(ctx, ctxAttrsKey{}, merged)
}

// ctxAttrsProcessor は span を作るときに、ctx に載せた属性を付ける。
type ctxAttrsProcessor struct{}

func (ctxAttrsProcessor) OnStart(ctx context.Context, s sdktrace.ReadWriteSpan) {
	if attrs, ok := ctx.Value(ctxAttrsKey{}).([]attribute.KeyValue); ok {
		s.SetAttributes(attrs...)
	}
}
func (ctxAttrsProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (ctxAttrsProcessor) Shutdown(context.Context) error   { return nil }
func (ctxAttrsProcessor) ForceFlush(context.Context) error { return nil }

// noopSpan は記録しない span（無効のときや、親がないときに返す）。
var noopSpan = trace.SpanFromContext(context.Background())

// StartSpan は ctx の span の子として内部の処理の span を作る（Docker の操作、SMTP など）。
// ctx に span がなければ作らない（要求の外のポーリングで根の span を増やさない）。
// 返す ctx には、この span の下に作る DB の span の数を数えるものを載せる（WrapConnector の上限。親 1 つにつき 200 個）。
// 属性に秘密、メールアドレス、利用者が入力した文章を入れない（docs/otel-design.md 3.5）。
func StartSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	st := current.Load()
	if st == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, noopSpan
	}
	ctx, span := st.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindInternal), trace.WithAttributes(attrs...))
	return withDBBudget(ctx, span), span
}

// StartClientSpan は StartSpan と同じだが、外への呼び出し（SMTP、Docker のコマンドなど HTTP 以外）の span にする。
func StartClientSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	st := current.Load()
	if st == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, noopSpan
	}
	ctx, span := st.tracer.Start(ctx, name, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attrs...))
	return withDBBudget(ctx, span), span
}

// StartRoot は新しいトレースの根の span を作る（構築ジョブ 1 件、メール 1 通の送信など、要求の外で始まる処理）。
func StartRoot(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	st := current.Load()
	if st == nil {
		return ctx, noopSpan
	}
	ctx, span := st.tracer.Start(ctx, name, trace.WithNewRoot(), trace.WithSpanKind(trace.SpanKindInternal), trace.WithAttributes(attrs...))
	return withDBBudget(ctx, span), span
}

// End は span を閉じる。err があれば状態をエラーにし、error.type を付ける。
// エラーの本文は載せない（秘密やメールアドレスを含みうるため）。
func End(span trace.Span, err error) {
	if err != nil {
		span.SetAttributes(attribute.String("error.type", errorType(err)))
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

func errorType(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "error"
}

// Untraced は、この ctx から先で span を作らないようにする。呼び出し先には traceparent の
// sampled を落として伝えるので、先のサービスでも span を作らない（ポーリングや heartbeat に使う）。
func Untraced(ctx context.Context) context.Context {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && !sc.IsSampled() {
		return ctx
	}
	var tid trace.TraceID
	var sid trace.SpanID
	putUint64(tid[:8], rand.Uint64())
	putUint64(tid[8:], rand.Uint64()|1)
	putUint64(sid[:], rand.Uint64()|1)
	return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid}))
}

func putUint64(b []byte, v uint64) {
	for i := range 8 {
		b[i] = byte(v >> (56 - 8*i))
	}
}

// Meter は業務メトリクスを作るためのメーター。無効のときは何もしない。
// Setup の前に作った計器も、Setup のあとは送られる（OpenTelemetry の global の仕組み）。
// ラベルにインスタンスの ID、利用者の ID、メールアドレス、IP アドレス、トークン、エラーの本文を入れない。
func Meter() metric.Meter { return otel.Meter(ScopeName) }

// Counter は業務の数を数える計器を作る。作れなければ何もしない計器を返す。
func Counter(name, desc string) metric.Int64Counter {
	c, err := Meter().Int64Counter(name, metric.WithDescription(desc))
	if err != nil {
		otel.Handle(err)
	}
	return c
}

// Histogram は業務の時間（秒）を測る計器を作る。bounds はバケットの境目（7 個以下にする）。
func Histogram(name, desc string, bounds ...float64) metric.Float64Histogram {
	h, err := Meter().Float64Histogram(name, metric.WithDescription(desc), metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(bounds...))
	if err != nil {
		otel.Handle(err)
	}
	return h
}
