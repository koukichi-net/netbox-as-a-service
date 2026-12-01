// Package outbox は notifier へのメール依頼を扱う。
// 依頼は状態の変更と同じトランザクションで outbox 表に積み、コミット後に送る。
// notifier が落ちていても本処理は成功し、依頼は後から再送される（idempotency_key で二重送信を防ぐ）。
package outbox

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/textutil"
)

type Message struct {
	Template       string         `json:"template"`
	To             string         `json:"to"`
	Data           map[string]any `json:"data"`
	IdempotencyKey string         `json:"idempotency_key"`
}

// Enqueue は依頼を積む。同じ idempotency_key がすでにあれば何もしない。
func Enqueue(ctx context.Context, tx *sql.Tx, id string, now time.Time, m Message) error {
	data, err := json.Marshal(m.Data)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO outbox (id, idempotency_key, template, to_addr, data, attempts, next_attempt_at, created_at)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?)
		ON DUPLICATE KEY UPDATE id = id`, id, m.IdempotencyKey, m.Template, m.To, data, now, now)
	return err
}

// Client は notifier の POST /v1/messages を呼ぶ。
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// permanentError は再送しても通らない失敗。notifier が依頼の中身を拒んだ（400、422）ときだけにする。
// 401・403・404 などは設定の誤りや配備の途中で起こりうるので、直れば届くよう再送を続ける。
type permanentError struct{ error }

func (c *Client) Send(ctx context.Context, m Message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return permanentError{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return permanentError{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	err = fmt.Errorf("notifier が %d を返しました: %s", resp.StatusCode, bytes.TrimSpace(b))
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		return permanentError{err}
	}
	return err
}

type Dispatcher struct {
	DB             *sql.DB
	Client         *Client
	Now            func() time.Time
	Log            *slog.Logger
	Interval       time.Duration // 定期的に見直す間隔
	ReportInterval time.Duration // 送るのをあきらめた件数をログに出す間隔
	MaxAttempts    int
	BatchSize      int

	kick chan struct{}
}

func NewDispatcher(d *sql.DB, c *Client, now func() time.Time, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		DB: d, Client: c, Now: now, Log: log,
		Interval: 5 * time.Second, ReportInterval: 15 * time.Minute, MaxAttempts: 20, BatchSize: 20,
		kick: make(chan struct{}, 1),
	}
}

// Kick は送信待ちがあることを知らせる（コミット直後に呼ぶ）。待たない。
func (d *Dispatcher) Kick() {
	if d == nil {
		return
	}
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

func (d *Dispatcher) Run(ctx context.Context) {
	t := time.NewTicker(d.Interval)
	defer t.Stop()
	lastCleanup, lastReport := time.Time{}, time.Time{}
	for {
		for {
			n, err := d.Flush(ctx)
			if err != nil {
				if ctx.Err() == nil {
					d.Log.Error("メール依頼の送信に失敗", "err", err)
				}
				break
			}
			if n < d.BatchSize {
				break
			}
		}
		if time.Since(lastCleanup) > time.Hour {
			d.cleanup(ctx)
			lastCleanup = time.Now()
		}
		if time.Since(lastReport) > d.ReportInterval {
			d.reportGivenUp(ctx)
			lastReport = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
		}
	}
}

func backoff(attempts int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempts && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}

// Flush は期限の来た依頼を 1 回分送る。処理した件数を返す。
func (d *Dispatcher) Flush(ctx context.Context) (int, error) {
	tx, err := d.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := d.Now()
	rows, err := tx.QueryContext(ctx, `SELECT id, idempotency_key, template, to_addr, data, attempts FROM outbox
		WHERE sent_at IS NULL AND attempts < ? AND next_attempt_at <= ?
		ORDER BY next_attempt_at, id LIMIT ? FOR UPDATE SKIP LOCKED`, d.MaxAttempts, now, d.BatchSize)
	if err != nil {
		return 0, err
	}
	type item struct {
		id       string
		attempts int
		msg      Message
	}
	var items []item
	for rows.Next() {
		var it item
		var data []byte
		if err := rows.Scan(&it.id, &it.msg.IdempotencyKey, &it.msg.Template, &it.msg.To, &data, &it.attempts); err != nil {
			rows.Close()
			return 0, err
		}
		if err := json.Unmarshal(data, &it.msg.Data); err != nil {
			rows.Close()
			return 0, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, it := range items {
		// 依頼 1 件を 1 本のトレースにする（notifier の受け口までつながる）
		spanCtx, span := telemetry.StartRoot(ctx, "outbox.send", attribute.String("message.template", it.msg.Template))
		sendCtx, cancel := context.WithTimeout(spanCtx, 5*time.Second)
		err := d.Client.Send(sendCtx, it.msg)
		cancel()
		telemetry.End(span, err)
		if err == nil {
			if _, err := tx.ExecContext(ctx, "UPDATE outbox SET attempts = attempts + 1, sent_at = ?, last_error = NULL WHERE id = ?", d.Now(), it.id); err != nil {
				return 0, err
			}
			d.Log.Info("メールを依頼しました", "template", it.msg.Template, "idempotency_key", it.msg.IdempotencyKey)
			continue
		}
		attempts := it.attempts + 1
		var perm permanentError
		if errors.As(err, &perm) {
			attempts = d.MaxAttempts
		}
		level := slog.LevelWarn
		if attempts >= d.MaxAttempts {
			level = slog.LevelError
		}
		d.Log.Log(spanCtx, level, "メールの依頼に失敗", "template", it.msg.Template, "idempotency_key", it.msg.IdempotencyKey,
			"attempts", attempts, "give_up", attempts >= d.MaxAttempts, "err", err)
		if _, err := tx.ExecContext(ctx, "UPDATE outbox SET attempts = ?, next_attempt_at = ?, last_error = ? WHERE id = ?",
			attempts, d.Now().Add(backoff(attempts)), textutil.Truncate(err.Error(), 2000), it.id); err != nil {
			return 0, err
		}
	}
	return len(items), tx.Commit()
}

func (d *Dispatcher) cleanup(ctx context.Context) {
	if _, err := d.DB.ExecContext(ctx, "DELETE FROM outbox WHERE sent_at IS NOT NULL AND sent_at < ?", d.Now().Add(-7*24*time.Hour)); err != nil && ctx.Err() == nil {
		d.Log.Warn("送信済みの依頼を消せません", "err", err)
	}
}

// GivenUp は送るのをあきらめた依頼の件数。
func (d *Dispatcher) GivenUp(ctx context.Context) (int, error) {
	var n int
	err := d.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND attempts >= ?", d.MaxAttempts).Scan(&n)
	return n, err
}

// reportGivenUp は、あきらめた依頼があればその件数をログに出す（運用者が気づけるように、定期的に出し続ける）。
func (d *Dispatcher) reportGivenUp(ctx context.Context) {
	n, err := d.GivenUp(ctx)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			d.Log.Warn("送れなかったメール依頼の件数を数えられません", "err", err)
		}
	case n > 0:
		d.Log.Error("送るのをあきらめたメール依頼があります", "given_up", n)
	}
}
