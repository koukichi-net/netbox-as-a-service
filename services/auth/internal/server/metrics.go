package server

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// logins はログインの結果ごとの数（docs/otel-design.md 3.3）。ラベルは方法（password、passkey）と
// 結果（success、failure、locked、email_unverified、disabled）だけ（利用者やメールアドレスは入れない）。
var logins = telemetry.Counter("naas.auth.logins", "ログインの結果ごとの数")

func countLogin(ctx context.Context, method, outcome string) {
	logins.Add(ctx, 1, metric.WithAttributes(attribute.String("login.method", method), attribute.String("outcome", outcome)))
}
