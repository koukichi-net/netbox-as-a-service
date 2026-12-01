// Package worker は queued のメッセージを取り出して送る。
package worker

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/mailer"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/telemetry"
)

type Queue interface {
	Claim(ctx context.Context, lease time.Duration) (*store.Message, error)
	MarkSent(ctx context.Context, id string, attempts int) error
	MarkRetry(ctx context.Context, id string, attempts int, lastErr string, delay time.Duration) error
	MarkFailed(ctx context.Context, id string, attempts int, lastErr string) error
}

// SendFunc は組み立て済みのメールを送る。envelopeFrom は MAIL FROM に使う。
type SendFunc func(ctx context.Context, envelopeFrom, to string, msg []byte) error

type Worker struct {
	Queue    Queue
	Renderer *render.Renderer
	Send     SendFunc
	From     *mail.Address // ヘッダーの From（ProductFrom に無い製品のテンプレート）
	// ProductFrom は製品ごとのヘッダーの From（render.ProductOf で選ぶ）。無い製品は From を使う
	ProductFrom  map[render.Product]*mail.Address
	EnvelopeFrom string          // SMTP の MAIL FROM。空なら、そのメールのヘッダーの From のアドレス
	Retry        []time.Duration // i 回目の失敗のあとに待つ時間。長さが再送の上限回数になる
	Poll         time.Duration
	Lease        time.Duration
	Wake         <-chan struct{}
	Log          *slog.Logger
}

// mailsDone はメールの送信の結果（sent、retry、failed）ごとの数（docs/otel-design.md 3.3）。
// ラベルはテンプレートの名前と結果だけ（宛先は入れない）。
var mailsDone = telemetry.Counter("naas.notifier.mails", "メールの送信の結果ごとの数")

// NextDelay は attempt 回目（1 始まり）の送信に失敗したあと、次に送るまでの時間を返す。
// 再送の上限に達していたら ok は false。
func NextDelay(retry []time.Duration, attempt int) (time.Duration, bool) {
	if attempt < 1 || attempt > len(retry) {
		return 0, false
	}
	return retry[attempt-1], true
}

func (w *Worker) Run(ctx context.Context) {
	poll := w.Poll
	if poll <= 0 {
		poll = 2 * time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		// 取り出せるものがある間は続けて送る
		for ctx.Err() == nil {
			did, err := w.ProcessOne(ctx)
			if err != nil {
				w.Log.Error("送信処理に失敗しました", "err", err)
				break
			}
			if !did {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.Wake:
		}
	}
}

// ProcessOne は 1 件を取り出して送る。取り出すものがなければ false を返す。
func (w *Worker) ProcessOne(ctx context.Context) (bool, error) {
	lease := w.Lease
	if lease <= 0 {
		lease = 10 * time.Minute
	}
	m, err := w.Queue.Claim(ctx, lease)
	if err != nil || m == nil {
		return false, err
	}
	// 送信を始めたら、停止の合図が来ても DB の更新までは終える
	ctx = context.WithoutCancel(ctx)
	// 1 通の送信を 1 本のトレースにする（取り出すものがないときは span を作らない）
	ctx, span := telemetry.StartRoot(ctx, "notifier.send", attribute.String("message.template", m.Template))
	outcome := "failed"
	var spanErr error
	defer func() {
		mailsDone.Add(ctx, 1, metric.WithAttributes(attribute.String("message.template", m.Template), attribute.String("outcome", outcome)))
		telemetry.End(span, spanErr)
	}()
	log := w.Log.With("id", m.ID, "template", m.Template, "attempt", m.Attempts)

	raw, buildErr := w.build(ctx, m)
	var sendErr error
	if buildErr != nil {
		sendErr = &mailer.PermanentError{Err: buildErr}
	} else {
		envFrom := w.EnvelopeFrom
		if envFrom == "" {
			envFrom = w.fromFor(m.Template).Address
		}
		sendErr = w.Send(ctx, envFrom, m.To, raw)
	}

	if sendErr == nil {
		err := w.Queue.MarkSent(ctx, m.ID, m.Attempts)
		if errors.Is(err, store.ErrLost) {
			outcome = "sent"
			log.WarnContext(ctx, "送信後の更新対象がありませんでした（ほかのワーカーが取り直した可能性）")
			return true, nil
		}
		if err != nil {
			return true, err
		}
		outcome = "sent"
		log.InfoContext(ctx, "送信しました")
		return true, nil
	}

	spanErr = sendErr
	msg := oneLine(sendErr.Error())
	delay, retry := NextDelay(w.Retry, m.Attempts)
	if mailer.IsPermanent(sendErr) || !retry {
		log.ErrorContext(ctx, "送信をあきらめました", "err", msg)
		err = w.Queue.MarkFailed(ctx, m.ID, m.Attempts, msg)
	} else {
		outcome = "retry"
		log.WarnContext(ctx, "送信に失敗しました。あとで再送します", "err", msg, "retry_in", delay.String())
		err = w.Queue.MarkRetry(ctx, m.ID, m.Attempts, msg, delay)
	}
	if errors.Is(err, store.ErrLost) {
		return true, nil
	}
	return true, err
}

func (w *Worker) build(ctx context.Context, m *store.Message) ([]byte, error) {
	if m.Data == nil {
		return nil, errors.New("data がありません")
	}
	// 件名と本文（テキストと HTML）の描画を span にする（属性はテンプレートの名前だけ）
	_, span := telemetry.StartSpan(ctx, "template.render", attribute.String("template.name", m.Template))
	r, err := w.Renderer.Render(m.Template, m.Data)
	telemetry.End(span, err)
	if err != nil {
		return nil, err
	}
	from := w.fromFor(m.Template)
	msg := &mailer.Message{
		From:      from,
		To:        m.To,
		Subject:   r.Subject,
		Text:      r.Text,
		HTML:      r.HTML,
		MessageID: MessageID(m.ID, from.Address),
		Date:      time.Now(),
		Template:  m.Template,
	}
	return msg.Bytes()
}

// fromFor はテンプレートの製品の差出人を返す（HaaS のテンプレートは HAAS_MAIL_FROM）。
func (w *Worker) fromFor(template string) *mail.Address {
	if f := w.ProductFrom[render.ProductOf(template)]; f != nil {
		return f
	}
	return w.From
}

// MessageID はメッセージの ID と差出人のドメインから Message-ID を作る。
// 再送しても同じ値になるので、受け手側で重複を見分けられる。
func MessageID(id, from string) string {
	domain := from[strings.LastIndexByte(from, '@')+1:]
	return strings.ToLower(id) + "@" + domain
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
