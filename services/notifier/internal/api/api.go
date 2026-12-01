// Package api は notifier の HTTP API。
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/ulid"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
)

type Store interface {
	Enqueue(ctx context.Context, m store.NewMessage) (*store.Message, bool, error)
	List(ctx context.Context, status string, page, perPage int) ([]*store.Message, int, error)
	Retry(ctx context.Context, id string) error
	Ping(ctx context.Context) error
}

type Server struct {
	Store    Store
	Renderer *render.Renderer
	// Token はすべての操作ができるトークン（INTERNAL_API_TOKEN）
	Token string
	// ReadOnlyToken は一覧の取得だけができるトークン（READONLY_API_TOKEN。省略可）
	ReadOnlyToken string
	// URLs は data の URL に許すホストとスキーム（ALLOWED_URL_HOSTS、REQUIRE_HTTPS_URLS）。NaaS と auth のテンプレートに使う
	URLs *validate.URLPolicy
	// HaaSURLs は HaaS のテンプレート（haas_*）に使う（HAAS_ALLOWED_URL_HOSTS）。nil ならどの URL も通さない
	HaaSURLs *validate.URLPolicy
	Log      *slog.Logger
	// Wake は新しいメッセージを積んだことをワーカーに知らせる（省略可）
	Wake chan<- struct{}
}

// urlPolicy はテンプレートの製品の URL の許可リストを返す。HaaS のホスト（利用者が設定した OIDC の発行元へ
// 転送しうるテナントの Headscale など）を、NaaS と auth のメールのリンク先として通さないため、製品ごとに分ける
func (s *Server) urlPolicy(template string) *validate.URLPolicy {
	if render.ProductOf(template) == render.ProductHaaS {
		return s.HaaSURLs
	}
	return s.URLs
}

// maxPage は page の上限。OFFSET が桁あふれしないようにする
const maxPage = 100000

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.Handle("POST /v1/messages", s.auth(true, http.HandlerFunc(s.createMessage)))
	mux.Handle("GET /v1/messages", s.auth(false, http.HandlerFunc(s.listMessages)))
	mux.Handle("POST /v1/messages/{id}/retry", s.auth(true, http.HandlerFunc(s.retryMessage)))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "見つかりません", nil)
	})
	// span を作らない要求：ヘルスチェック、どの経路にも合わない要求
	return telemetry.HTTPHandler(mux, mux, telemetry.SkipPatterns("GET /healthz", "GET /readyz", "/"))
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "DB に接続できません", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// auth は Bearer トークンを確かめる。write が true の操作は INTERNAL_API_TOKEN だけが行える。
func (s *Server) auth(write bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		full := ok && s.Token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.Token)) == 1
		readOnly := ok && s.ReadOnlyToken != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.ReadOnlyToken)) == 1
		switch {
		case full:
		case readOnly && !write:
		case readOnly:
			writeError(w, http.StatusForbidden, "forbidden", "このトークンでは参照しかできません", nil)
			return
		default:
			writeError(w, http.StatusUnauthorized, "unauthorized", "認証が必要です", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type createReq struct {
	Template       string         `json:"template"`
	To             string         `json:"to"`
	Data           map[string]any `json:"data"`
	IdempotencyKey string         `json:"idempotency_key"`
}

func (s *Server) createMessage(w http.ResponseWriter, r *http.Request) {
	var req createReq
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "JSON を読めません", nil)
		return
	}
	fields := map[string]string{}
	to, msg := validate.Recipient(req.To)
	if msg != "" {
		fields["to"] = msg
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		// 契約では必須に近いが、省略されたら毎回別のメッセージとして扱う
		key = "auto:" + ulid.New()
	} else if msg := validateKey(key); msg != "" {
		fields["idempotency_key"] = msg
	}
	var data map[string]string
	if req.Template == "" {
		fields["template"] = "必須です"
	} else {
		var errs map[string]string
		data, errs = render.Validate(req.Template, req.Data, s.urlPolicy(req.Template))
		for k, v := range errs {
			fields[k] = v
		}
	}
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	subject, err := s.Renderer.Subject(req.Template, data)
	if err != nil {
		s.Log.ErrorContext(r.Context(), "件名を描画できません", "template", req.Template, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "内部エラー", nil)
		return
	}
	m, created, err := s.Store.Enqueue(r.Context(), store.NewMessage{
		ID: ulid.New(), IdempotencyKey: key, Template: req.Template, To: to, Subject: subject, Data: data,
	})
	if err != nil {
		s.Log.ErrorContext(r.Context(), "メッセージを保存できません", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "内部エラー", nil)
		return
	}
	if !created && (m.Template != req.Template || m.To != to) {
		writeError(w, http.StatusConflict, "idempotency_key_conflict",
			"同じ idempotency_key で、テンプレートか宛先の異なる依頼がすでにあります", nil)
		return
	}
	if created {
		s.Log.Info("メッセージを受け付けました", "id", m.ID, "template", m.Template)
		s.wake()
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"id": m.ID})
}

func (s *Server) wake() {
	if s.Wake != nil {
		select {
		case s.Wake <- struct{}{}:
		default:
		}
	}
}

// retryMessage は failed の行を queued に戻す。data が残っているとき（FAILED_DATA_RETENTION の間）だけできる。
func (s *Server) retryMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !ulid.Valid(id) {
		writeError(w, http.StatusNotFound, "not_found", "見つかりません", nil)
		return
	}
	err := s.Store.Retry(r.Context(), id)
	switch {
	case err == nil:
		s.Log.Info("再送を受け付けました", "id", id)
		s.wake()
		writeJSON(w, http.StatusAccepted, map[string]string{"id": id, "status": "queued"})
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "見つかりません", nil)
	case errors.Is(err, store.ErrNotFailed):
		writeError(w, http.StatusConflict, "not_failed", "failed の状態のメッセージだけを再送できます", nil)
	case errors.Is(err, store.ErrDataPurged):
		writeError(w, http.StatusConflict, "data_purged", "本文のデータが保存期間を過ぎて消えているため、再送できません。依頼元からもう一度送ってください", nil)
	default:
		s.Log.ErrorContext(r.Context(), "再送に戻せません", "id", id, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "内部エラー", nil)
	}
}

func validateKey(k string) string {
	if utf8.RuneCountInString(k) > 200 {
		return "200 文字以内にしてください"
	}
	for _, r := range k {
		if r < 0x21 || r > 0x7e {
			return "ASCII の印字可能文字だけを使ってください"
		}
	}
	return ""
}

type messageView struct {
	ID             string     `json:"id"`
	IdempotencyKey string     `json:"idempotency_key"`
	Template       string     `json:"template"`
	To             string     `json:"to"`
	Subject        string     `json:"subject"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastError      *string    `json:"last_error"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
	CreatedAt      time.Time  `json:"created_at"`
	SentAt         *time.Time `json:"sent_at"`
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fields := map[string]string{}
	page, perPage := 1, 50
	if v := q.Get("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxPage {
			fields["page"] = fmt.Sprintf("1〜%d の整数を指定してください", maxPage)
		}
		page = n
	}
	if v := q.Get("per_page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			fields["per_page"] = "1〜200 の整数を指定してください"
		}
		perPage = n
	}
	status := q.Get("status")
	switch status {
	case "", "queued", "sent", "failed":
	default:
		fields["status"] = "queued、sent、failed のどれかを指定してください"
	}
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	items, total, err := s.Store.List(r.Context(), status, page, perPage)
	if err != nil {
		s.Log.ErrorContext(r.Context(), "一覧を読めません", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "内部エラー", nil)
		return
	}
	views := make([]messageView, 0, len(items))
	for _, m := range items {
		views = append(views, messageView{
			ID: m.ID, IdempotencyKey: m.IdempotencyKey, Template: m.Template, To: m.To, Subject: m.Subject,
			Status: m.Status, Attempts: m.Attempts, LastError: m.LastError, NextAttemptAt: m.NextAttemptAt,
			CreatedAt: m.CreatedAt, SentAt: m.SentAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": views, "total": total, "page": page, "per_page": perPage})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type errBody struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Fields  map[string]string `json:"fields,omitempty"`
}

func writeError(w http.ResponseWriter, code int, ecode, msg string, fields map[string]string) {
	writeJSON(w, code, map[string]errBody{"error": {Code: ecode, Message: msg, Fields: fields}})
}
