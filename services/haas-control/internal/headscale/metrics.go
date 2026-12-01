package headscale

import (
	"context"
	"errors"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
)

// relays は Headscale への中継の結果ごとの数（docs/otel-design.md 3.3）。ラベルはメソッドと結果
// （success、rejected：Headscale が 4xx で断った、failure：届かない・5xx・応答が大きすぎる、canceled）だけ。
// インスタンスの ID は入れない。
var relays = telemetry.Counter("haas.control.relays", "Headscale への中継の結果ごとの数")

func countRelay(ctx context.Context, method string, err error) {
	relays.Add(ctx, 1, metric.WithAttributes(attribute.String("http.request.method", method), attribute.String("outcome", relayOutcome(err))))
}

func relayOutcome(err error) string {
	var he *Error
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &he) && he.HTTPStatus < http.StatusInternalServerError:
		return "rejected"
	}
	return "failure"
}
