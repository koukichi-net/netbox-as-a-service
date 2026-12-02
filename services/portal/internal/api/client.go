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
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error は相手のサービスが返したエラー、または通信の失敗を表す。
type Error struct {
	Status  int               // HTTP ステータス。通信できなかったときは 0
	Code    string            // snake_case のエラーコード
	Message string            // 相手が返した文面（画面にはそのまま出さない）
	Fields  map[string]string // 項目ごとのエラー
	// RetryAfter は 429 などで待つ秒数（Retry-After のヘッダー。無ければ本文の retry_after_seconds）。無ければ 0。
	RetryAfter int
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
	e := errorFrom(resp.StatusCode, raw)
	if n := retryAfter(resp.Header.Get("Retry-After")); n > 0 {
		e.RetryAfter = n
	}
	return e
}

// maxRetryAfter は待つ秒数として受け取る上限（1 日）。tenant の RESTART_COOLDOWN_SECONDS には上限が無いが、
// これを超える値は誤りとみなし、秒数の分からない 429 と同じに扱う（画面は「少し待ってから」になる）。
const maxRetryAfter = 24 * 60 * 60

// retryAfterSeconds は本文の retry_after_seconds（エラーの中か、本文の頭）を読む（無い、読めない、範囲の外は 0）。
func retryAfterSeconds(vs ...*float64) int {
	for _, v := range vs {
		if v != nil && *v > 0 && *v <= maxRetryAfter {
			return int(math.Ceil(*v))
		}
	}
	return 0
}

// retryAfter は Retry-After の秒数を読む（日付の形や読めない値は 0）。
func retryAfter(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 || n > maxRetryAfter {
		return 0
	}
	return n
}

// RetryAfterOf は err が *Error なら Retry-After の秒数を返す（無ければ 0）。
func RetryAfterOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.RetryAfter
	}
	return 0
}

// errorFrom は 2xx 以外の応答を *Error にする（design.md 3 章のエラーの形）。
func errorFrom(status int, raw []byte) *Error {
	var env struct {
		Error struct {
			Code    string            `json:"code"`
			Message string            `json:"message"`
			Fields  map[string]string `json:"fields"`
			// RetryAfterSeconds は 429（restart_cooldown など）で待つ秒数。エラーの中にも本文の頭にも置けるようにして読む
			RetryAfterSeconds *float64 `json:"retry_after_seconds"`
		} `json:"error"`
		RetryAfterSeconds *float64 `json:"retry_after_seconds"`
	}
	_ = json.Unmarshal(raw, &env)
	e := &Error{Status: status, Code: env.Error.Code, Message: env.Error.Message, Fields: env.Error.Fields,
		RetryAfter: retryAfterSeconds(env.Error.RetryAfterSeconds, env.RetryAfterSeconds)}
	if e.Code == "" {
		switch {
		case status == http.StatusNotFound:
			e.Code = "not_found"
		case status >= 500:
			e.Code = CodeUnavailable
		default:
			e.Code = fmt.Sprintf("http_%d", status)
		}
	}
	return e
}

// Client はほかのパッケージの API クライアント（HaaS の haas-tenant と haas-control）が使う、汎用のクライアント。
// 認証（Bearer）とエラーの形は NaaS の内部 API と同じ。
type Client struct{ c *client }

// NewClient は base（末尾の / なし）を呼ぶクライアントを作る。hc が nil なら 10 秒で切る。
func NewClient(base, token string, hc *http.Client) *Client {
	return &Client{newClient(base, token, hc)}
}

// Do は JSON を送り、2xx なら out に読み込む（out が nil なら本文を捨てる）。2xx 以外は *Error を返す。
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	return c.c.do(ctx, method, path, in, out)
}

// Ping は相手の /healthz を確かめる。
func (c *Client) Ping(ctx context.Context) error { return c.c.Ping(ctx) }

// Text は GET で本文をそのまま受け取る（YAML などの JSON でない応答）。max バイトを超えたらエラーにする。
func (c *Client) Text(ctx context.Context, path string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.c.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.c.token)
	resp, err := c.c.http.Do(req)
	if err != nil {
		return nil, &Error{Code: CodeUnavailable, Message: err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, &Error{Status: resp.StatusCode, Code: CodeUnavailable, Message: err.Error()}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errorFrom(resp.StatusCode, raw)
	}
	if int64(len(raw)) > max {
		return nil, &Error{Status: resp.StatusCode, Code: CodeUnavailable, Message: "応答が大きすぎます"}
	}
	return raw, nil
}

// Query は問い合わせの文字列を作る（空の値は付けない）。
func Query(kv ...string) string { return query(kv...) }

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
