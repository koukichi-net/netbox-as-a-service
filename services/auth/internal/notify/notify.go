// Package notify は notifier の POST /v1/messages を呼ぶクライアント。
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// Message は notifier に送る依頼。
type Message struct {
	Template       string            `json:"template"`
	To             string            `json:"to"`
	Data           map[string]string `json:"data"`
	IdempotencyKey string            `json:"idempotency_key"`
}

// Sender はメールの送信を依頼するもの。テストで差し替えられるようにする。
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Client は notifier の HTTP クライアント。
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Attempts は一時的な失敗のときに試す回数（初回を含む）。
	Attempts int
	// Backoff は再試行の前に待つ時間の初期値。試すたびに倍にする。
	Backoff time.Duration
}

// NewClient は既定の設定で Client を作る。
func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL:  baseURL,
		Token:    token,
		HTTP:     &http.Client{Timeout: 5 * time.Second, Transport: telemetry.Transport("notifier", nil)},
		Attempts: 3,
		Backoff:  500 * time.Millisecond,
	}
}

// StatusError は notifier が 2xx 以外を返したときのエラー。
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("notifier が %d を返しました: %s", e.Status, e.Body)
}

func (e *StatusError) temporary() bool {
	return e.Status >= 500 || e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout
}

// Send は依頼を送る。ネットワークの失敗と 5xx は再試行し、4xx はすぐに諦める。
// 同じ idempotency_key を使うので、再試行しても二重には送られない。
func (c *Client) Send(ctx context.Context, m Message) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	attempts := max(c.Attempts, 1)
	wait := c.Backoff
	var lastErr error
	for i := range attempts {
		if i > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return fmt.Errorf("%w（直前のエラー：%v）", ctx.Err(), lastErr)
			}
			wait *= 2
		}
		lastErr = c.post(ctx, body)
		if lastErr == nil {
			return nil
		}
		if se, ok := lastErr.(*StatusError); ok && !se.temporary() {
			return lastErr
		}
	}
	return lastErr
}

func (c *Client) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &StatusError{Status: resp.StatusCode, Body: string(b)}
	}
	return nil
}
