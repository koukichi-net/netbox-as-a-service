package main

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/telemetry"
)

// registerMetrics は業務のメトリクス（docs/otel-design.md 3.3）を登録する。
// メトリクスを送るたび（60 秒ごと）に DB で数える。ラベルは状態の名前だけ（インスタンスの ID などは入れない）。
// OpenTelemetry が無効なら何もしない。
func registerMetrics(svc *service.Service) error {
	if !telemetry.Enabled() {
		return nil
	}
	m := telemetry.Meter()
	instances, err := m.Int64ObservableGauge("haas.instances", metric.WithDescription("状態ごとのインスタンスの数"))
	if err != nil {
		return err
	}
	jobs, err := m.Int64ObservableGauge("haas.jobs", metric.WithDescription("待っているジョブと実行中のジョブの数"))
	if err != nil {
		return err
	}
	_, err = m.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		st, err := svc.Stats(ctx)
		if err != nil {
			return err
		}
		for s, n := range st.ByStatus {
			o.ObserveInt64(instances, int64(n), metric.WithAttributes(attribute.String("state", string(s))))
		}
		o.ObserveInt64(jobs, int64(st.Queue.Waiting), metric.WithAttributes(attribute.String("status", "queued")))
		o.ObserveInt64(jobs, int64(st.Queue.Running), metric.WithAttributes(attribute.String("status", "running")))
		return nil
	}, instances, jobs)
	return err
}
