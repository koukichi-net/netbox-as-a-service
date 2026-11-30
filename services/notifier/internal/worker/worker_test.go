package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/mailer"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
)

func TestNextDelayDefault(t *testing.T) {
	retry := config.DefaultRetryIntervals
	if len(retry) != 6 {
		t.Fatalf("再送は 6 回まで: %d", len(retry))
	}
	var prev time.Duration
	for attempt := 1; attempt <= 6; attempt++ {
		d, ok := NextDelay(retry, attempt)
		if !ok {
			t.Fatalf("%d 回目の失敗のあとは再送するはず", attempt)
		}
		if d <= prev {
			t.Fatalf("間隔が広がっていない: %d 回目 %v <= %v", attempt, d, prev)
		}
		prev = d
	}
	if _, ok := NextDelay(retry, 7); ok {
		t.Fatal("7 回目（再送 6 回目）の失敗のあとは再送しない")
	}
	if _, ok := NextDelay(retry, 0); ok {
		t.Fatal("0 回目はない")
	}
}

type call struct {
	kind     string
	attempts int
	delay    time.Duration
	err      string
}

type fakeQueue struct {
	msgs  []*store.Message
	calls []call
}

func (q *fakeQueue) Claim(ctx context.Context, lease time.Duration) (*store.Message, error) {
	if len(q.msgs) == 0 {
		return nil, nil
	}
	m := q.msgs[0]
	q.msgs = q.msgs[1:]
	m.Attempts++
	return m, nil
}
func (q *fakeQueue) MarkSent(ctx context.Context, id string, attempts int) error {
	q.calls = append(q.calls, call{kind: "sent", attempts: attempts})
	return nil
}
func (q *fakeQueue) MarkRetry(ctx context.Context, id string, attempts int, lastErr string, d time.Duration) error {
	q.calls = append(q.calls, call{kind: "retry", attempts: attempts, delay: d, err: lastErr})
	return nil
}
func (q *fakeQueue) MarkFailed(ctx context.Context, id string, attempts int, lastErr string) error {
	q.calls = append(q.calls, call{kind: "failed", attempts: attempts, err: lastErr})
	return nil
}

func newWorker(t *testing.T, q Queue, send SendFunc) *Worker {
	t.Helper()
	r, err := render.New()
	if err != nil {
		t.Fatal(err)
	}
	return &Worker{
		Queue: q, Renderer: r, Send: send,
		From:         &mail.Address{Name: "NetBox as a Service", Address: "naas-admin@iikanzi.com"},
		EnvelopeFrom: "bounce@naas.iikanzi.com",
		Retry:        config.DefaultRetryIntervals,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func msg(attempts int) *store.Message {
	return &store.Message{
		ID: "01JABCDEFGHJKMNPQRSTVWXYZ0", Template: "instance_deleted", To: "taro@example.com",
		Data: map[string]string{"name": "山田", "netbox_id": "lab-01"}, Attempts: attempts,
	}
}

func TestProcessOneSuccess(t *testing.T) {
	q := &fakeQueue{msgs: []*store.Message{msg(0)}}
	var gotFrom, gotTo string
	var raw []byte
	w := newWorker(t, q, func(ctx context.Context, from, to string, m []byte) error {
		gotFrom, gotTo, raw = from, to, m
		return nil
	})
	did, err := w.ProcessOne(context.Background())
	if err != nil || !did {
		t.Fatal(did, err)
	}
	if gotFrom != "bounce@naas.iikanzi.com" || gotTo != "taro@example.com" {
		t.Fatalf("エンベロープ: %q -> %q", gotFrom, gotTo)
	}
	m, err := mail.ReadMessage(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("From") != "NetBox as a Service <naas-admin@iikanzi.com>" {
		t.Fatalf("ヘッダーの From: %q", m.Header.Get("From"))
	}
	if m.Header.Get("Message-ID") != "<01jabcdefghjkmnpqrstvwxyz0@iikanzi.com>" {
		t.Fatalf("Message-ID: %q", m.Header.Get("Message-ID"))
	}
	if len(q.calls) != 1 || q.calls[0].kind != "sent" || q.calls[0].attempts != 1 {
		t.Fatalf("%+v", q.calls)
	}
	if did, _ := w.ProcessOne(context.Background()); did {
		t.Fatal("空のときは false")
	}
}

// HaaS のテンプレートは HaaS の差出人で送る。Message-ID のドメインも差出人に合わせる
func TestProcessOneHaaSFrom(t *testing.T) {
	haas := &mail.Address{Name: "Headscale as a Service", Address: "haas-admin@haas.example.com"}
	for _, c := range []struct {
		template, from, msgIDDomain string
		data                        map[string]string
	}{
		{"haas_instance_deleted", "Headscale as a Service <haas-admin@haas.example.com>", "haas.example.com",
			map[string]string{"name": "山田", "headscale_id": "acme-vpn"}},
		{"instance_deleted", "NetBox as a Service <naas-admin@iikanzi.com>", "iikanzi.com",
			map[string]string{"name": "山田", "netbox_id": "lab-01"}},
	} {
		for _, envelope := range []string{"bounce@naas.iikanzi.com", ""} {
			m := msg(0)
			m.Template, m.Data = c.template, c.data
			q := &fakeQueue{msgs: []*store.Message{m}}
			var gotFrom string
			var raw []byte
			w := newWorker(t, q, func(ctx context.Context, from, to string, b []byte) error {
				gotFrom, raw = from, b
				return nil
			})
			w.ProductFrom = map[render.Product]*mail.Address{render.ProductHaaS: haas}
			w.EnvelopeFrom = envelope
			if _, err := w.ProcessOne(context.Background()); err != nil {
				t.Fatal(err)
			}
			if q.calls[0].kind != "sent" {
				t.Fatalf("%s: %+v", c.template, q.calls)
			}
			parsed, err := mail.ReadMessage(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if got := parsed.Header.Get("From"); got != c.from {
				t.Errorf("%s の From: %q", c.template, got)
			}
			if got := parsed.Header.Get("Message-ID"); !strings.HasSuffix(got, "@"+c.msgIDDomain+">") {
				t.Errorf("%s の Message-ID: %q", c.template, got)
			}
			// エンベロープ From は指定があればそれ、なければヘッダーの From のアドレス
			wantEnv := envelope
			if wantEnv == "" {
				a, _ := mail.ParseAddress(c.from)
				wantEnv = a.Address
			}
			if gotFrom != wantEnv {
				t.Errorf("%s のエンベロープ From（指定 %q）: %q", c.template, envelope, gotFrom)
			}
		}
	}
}

func TestProcessOneRetrySchedule(t *testing.T) {
	retry := config.DefaultRetryIntervals
	for attempt := 1; attempt <= 7; attempt++ {
		q := &fakeQueue{msgs: []*store.Message{msg(attempt - 1)}}
		w := newWorker(t, q, func(context.Context, string, string, []byte) error {
			return errors.New("dial tcp: connection refused")
		})
		if _, err := w.ProcessOne(context.Background()); err != nil {
			t.Fatal(err)
		}
		c := q.calls[0]
		if attempt <= 6 {
			if c.kind != "retry" || c.delay != retry[attempt-1] {
				t.Fatalf("%d 回目: %+v", attempt, c)
			}
		} else if c.kind != "failed" {
			t.Fatalf("7 回目で再送をやめるはず: %+v", c)
		}
		if !strings.Contains(c.err, "connection refused") {
			t.Fatalf("last_error: %q", c.err)
		}
	}
}

func TestProcessOnePermanent(t *testing.T) {
	q := &fakeQueue{msgs: []*store.Message{msg(0)}}
	w := newWorker(t, q, func(context.Context, string, string, []byte) error {
		return &mailer.PermanentError{Err: &textproto.Error{Code: 550, Msg: "5.1.1 user unknown"}}
	})
	if _, err := w.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q.calls[0].kind != "failed" {
		t.Fatalf("5xx は再送しない: %+v", q.calls)
	}
}

func TestProcessOneBrokenData(t *testing.T) {
	m := msg(0)
	m.Data = nil
	q := &fakeQueue{msgs: []*store.Message{m}}
	sent := false
	w := newWorker(t, q, func(context.Context, string, string, []byte) error { sent = true; return nil })
	if _, err := w.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sent || q.calls[0].kind != "failed" {
		t.Fatalf("data がないものは送らずに failed: sent=%v %+v", sent, q.calls)
	}
}

func TestProcessOnePolicyRejectIsRetried(t *testing.T) {
	q := &fakeQueue{msgs: []*store.Message{msg(0)}}
	w := newWorker(t, q, func(context.Context, string, string, []byte) error {
		// mailer.Send は 5.7.1 を一時的な失敗として返す（PermanentError ではない）
		return errors.New("RCPT TO: 554 5.7.1 <taro@example.com>: Relay access denied")
	})
	if _, err := w.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q.calls[0].kind != "retry" {
		t.Fatalf("中継の拒否は再送する: %+v", q.calls)
	}
}

type fakeCleaner struct {
	purgeArg, deleteArg time.Duration
	purgeErr            error
	deleted             bool
}

func (c *fakeCleaner) PurgeFailedData(ctx context.Context, d time.Duration) (int64, error) {
	c.purgeArg = d
	return 2, c.purgeErr
}
func (c *fakeCleaner) DeleteOld(ctx context.Context, d time.Duration) (int64, error) {
	c.deleteArg, c.deleted = d, true
	return 3, nil
}

func TestJanitorRunOnce(t *testing.T) {
	c := &fakeCleaner{}
	j := &Janitor{Store: c, FailedDataRetention: 24 * time.Hour, MessageRetention: 90 * 24 * time.Hour,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.purgeArg != 24*time.Hour || c.deleteArg != 90*24*time.Hour {
		t.Fatalf("%+v", c)
	}
	c = &fakeCleaner{purgeErr: errors.New("db down")}
	j.Store = c
	if err := j.RunOnce(context.Background()); err == nil || c.deleted {
		t.Fatal("data の掃除に失敗したら止める")
	}
}
