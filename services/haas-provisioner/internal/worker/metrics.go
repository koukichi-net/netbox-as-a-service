package worker

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// 業務のメトリクス（docs/otel-design.md 3.3）。ラベルはジョブの種類と結果だけ（ジョブやインスタンスの ID は入れない）。
var (
	jobsDone = telemetry.Counter("haas.provisioner.jobs", "終わったジョブの数（種類と結果ごと）")
	jobTime  = telemetry.Histogram("haas.provisioner.job.duration", "ジョブの所要時間（種類と結果ごと）",
		10, 30, 60, 120, 300, 600, 1200)
)

// recordJob はジョブ 1 件の結果（success、failure、lock_lost、interrupted）と所要時間を数える。
func recordJob(ctx context.Context, kind, outcome string, took time.Duration) {
	attrs := metric.WithAttributes(attribute.String("job.kind", kind), attribute.String("outcome", outcome))
	jobsDone.Add(ctx, 1, attrs)
	jobTime.Record(ctx, took.Seconds(), attrs)
}

// jobKind はジョブの種類。知らないものは other にまとめる（ラベルの値を増やさない）。
func jobKind(t string) string {
	switch t {
	case "provision", "reconfigure", "restart", "destroy":
		return t
	}
	return "other"
}

// stage は構築の段階（イメージ、起動、起動を待つ、など）を、ジョブのトレースの子の span にし、
// 始まりと終わりをジョブのログに記録する（logStage）。返した関数を、名前付きの戻り値 err を渡して defer で呼ぶ。
func stage(ctx context.Context, name string) (context.Context, func(*error)) {
	ctx, span := telemetry.StartSpan(ctx, "stage "+name)
	ctx, endLog := logStage(ctx, name)
	return ctx, func(err *error) {
		endLog(*err)
		telemetry.End(span, *err)
	}
}
