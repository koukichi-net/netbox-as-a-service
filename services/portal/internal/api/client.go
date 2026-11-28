// Package api は auth / tenant / notifier の内部 API を呼ぶクライアント。
// 契約は docs/design.md の 5・7・12 章に従う。
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Error は相手のサービスが返したエラー、または通信の失敗を表す。
type Error struct {
	Status  int               // HTTP ステータス。通信できなかったときは 0
	Code    string            // snake_case のエラーコード
	Message string            // 相手が返した文面（画面にはそのまま出さない）
	Fields  map[string]string // 項目ごとのエラー
}

func (e *Error) Error() string {
	return fmt.Sprintf("api: %d %s: %s", e.Status, e.Code, e.Message)
}

// CodeUnavailable は通信できなかったか、相手が 5xx を返したことを表す。
const CodeUnavailable = "unavailable"

// CodeOf は err が *Error ならそのコードを返す。
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if err != nil {
		return CodeUnavailable
	}
	return ""
}

// IsNotFound は 404 かどうか。
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

// List は一覧の形 {"items":[…],"total":…,"page":…,"per_page":…}。
type List[T any] struct {
	Items   []T `json:"items"`
	Total   int `json:"total"`
	Page    int `json:"page"`
	PerPage int `json:"per_page"`
}

type client struct {
	base  string
	token string
	http  *http.Client
}

func newClient(base, token string, hc *http.Client) *client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &client{base: base, token: token, http: hc}
}

// do は JSON を送り、2xx なら out に読み込む。out が nil なら本文を捨てる。
func (c *client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &Error{Code: CodeUnavailable, Message: err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return &Error{Status: resp.StatusCode, Code: CodeUnavailable, Message: err.Error()}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil || len(bytes.TrimSpace(raw)) == 0 || resp.StatusCode == http.StatusNoContent {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return &Error{Status: resp.StatusCode, Code: CodeUnavailable, Message: "応答を解釈できません: " + err.Error()}
		}
		return nil
	}
	var env struct {
		Error struct {
			Code    string            `json:"code"`
			Message string            `json:"message"`
			Fields  map[string]string `json:"fields"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	e := &Error{Status: resp.StatusCode, Code: env.Error.Code, Message: env.Error.Message, Fields: env.Error.Fields}
	if e.Code == "" {
		switch {
		case resp.StatusCode == http.StatusNotFound:
			e.Code = "not_found"
		case resp.StatusCode >= 500:
			e.Code = CodeUnavailable
		default:
			e.Code = fmt.Sprintf("http_%d", resp.StatusCode)
		}
	}
	return e
}

// Ping は相手の /healthz を確かめる（/readyz 用）。
func (c *client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %d", resp.StatusCode)
	}
	return nil
}

func query(kv ...string) string {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			v.Set(kv[i], kv[i+1])
		}
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}

func itoa(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprint(n)
}
