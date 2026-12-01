package headscale

import (
	"context"
	"errors"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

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

// resourceOf は span の属性 headscale.resource にする、API の種類（パスの最初の区切り）。
// 知らないものは other にする（ID や名前はパスの 2 つ目以降にしか入らないが、念のため値を限る）。
func resourceOf(segs []string) string {
	if len(segs) > 0 {
		switch segs[0] {
		case "user", "node", "auth", "preauthkey", "apikey", "policy":
			return segs[0]
		}
	}
	return "other"
}

// endRelaySpan は headscale.api の span を閉じる。結果（relayOutcome）を属性にし、Headscale が 4xx で断ったもの
// （利用者の誤りのことが多い）はエラーにしない。エラーの本文は載せない。
func endRelaySpan(span trace.Span, err error) {
	if !span.IsRecording() {
		span.End()
		return
	}
	outcome := relayOutcome(err)
	span.SetAttributes(attribute.String("headscale.outcome", outcome))
	if outcome == "rejected" {
		err = nil
	}
	telemetry.End(span, err)
}
