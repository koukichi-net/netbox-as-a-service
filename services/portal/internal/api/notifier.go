package api

import (
	"context"
	"net/http"
	"time"
)

// Message は GET /v1/messages の 1 件（本文は含まない）。
// 宛先の項目名は設計書に明記がないため、notifier の実装（to）に合わせる。
type Message struct {
	ID             string     `json:"id"`
	IdempotencyKey string     `json:"idempotency_key"`
	Template       string     `json:"template"`
	To             string     `json:"to"`
	Subject        string     `json:"subject"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastError      string     `json:"last_error"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
	CreatedAt      time.Time  `json:"created_at"`
	SentAt         *time.Time `json:"sent_at"`
}

// Recipient は宛先を返す。
func (m Message) Recipient() string { return m.To }

type Notifier struct{ *client }

func NewNotifier(base, token string, hc *http.Client) *Notifier {
	return &Notifier{newClient(base, token, hc)}
}

func (n *Notifier) ListMessages(ctx context.Context, status string, page, perPage int) (*List[Message], error) {
	var out List[Message]
	path := "/v1/messages" + query("status", status, "page", itoa(page), "per_page", itoa(perPage))
	if err := n.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
