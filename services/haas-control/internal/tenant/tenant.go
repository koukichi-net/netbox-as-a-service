// Package tenant は haas-tenant の GET /v1/instances/{id}/control を呼び、操作者の権限と
// テナントの Headscale への行き方（base_url と運営用の API キー）を受け取る（haas-design.md 5.1）。
// 稼働中（running）と分かった結果だけを、操作者とインスタンスの組ごとに TTL まで覚える。
package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
)

// StatusRunning は Headscale を操作できる状態。
const StatusRunning = "running"

// maxEntries は覚えておく結果の数の上限。
const maxEntries = 10_000

// Actor は操作者（ポータルから受け取った actor_id と actor_role）。
type Actor struct {
	ID   string
	Role string
}

// Control は haas-tenant が返す、テナントの Headscale への行き方。
type Control struct {
	HeadscaleID string
	Status      string
	// BaseURL は Headscale の根（パスは空。/api/v1 は呼び出し側で足す）
	BaseURL *url.URL
	APIKey  string
	// APIKeyPrefix は運営用の API キーの接頭辞（Headscale の一覧の prefix と比べる形。分からなければ空）
	APIKeyPrefix string
}

// Error は haas-tenant が返したエラー（状態コードと本文の code、message、fields）。
type Error struct {
	Status  int
	Code    string
	Message string
	Fields  map[string]string
}

func (e *Error) Error() string {
	return fmt.Sprintf("haas-tenant: %d %s: %s", e.Status, e.Code, e.Message)
}

// ErrUnavailable は haas-tenant に届かない、または 5xx や解釈できない応答が返ったこと。
var ErrUnavailable = errors.New("haas-tenant に届きません")

type cacheKey struct {
	instance, actorID, actorRole string
}

type cacheEntry struct {
	c       *Control
	expires time.Time
}

type Client struct {
	base  string
	token string
	http  *http.Client
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	cache map[cacheKey]cacheEntry
}

// New は Client を作る。ttl が 0 なら結果を覚えない。
func New(baseURL, token string, timeout, ttl time.Duration, now func() time.Time) *Client {
	if now == nil {
		now = time.Now
	}
	return &Client{
		base:  strings.TrimRight(baseURL, "/"),
		token: token,
		http:  newHTTPClient(timeout),
		ttl:   ttl,
		now:   now,
		cache: map[cacheKey]cacheEntry{},
	}
}

// newHTTPClient は、環境変数のプロキシを使わず、リダイレクトをたどらない HTTP クライアントを作る。
func newHTTPClient(timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Timeout:   timeout,
		Transport: telemetry.Transport("haas-tenant", tr),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Control は、操作者がインスタンスを操作してよいかを確かめ、Headscale への行き方を返す。
// haas-tenant が 2xx 以外を返したら *Error、届かなければ ErrUnavailable を包んだエラーを返す。
func (c *Client) Control(ctx context.Context, instanceID string, a Actor) (*Control, error) {
	key := cacheKey{instanceID, a.ID, a.Role}
	if c.ttl > 0 {
		c.mu.Lock()
		e, ok := c.cache[key]
		if ok && c.now().Before(e.expires) {
			c.mu.Unlock()
			return e.c, nil
		}
		if ok {
			delete(c.cache, key)
		}
		c.mu.Unlock()
	}

	ctl, err := c.fetch(ctx, instanceID, a)
	if err != nil {
		return nil, err
	}
	if c.ttl > 0 && ctl.Status == StatusRunning {
		c.mu.Lock()
		if len(c.cache) >= maxEntries {
			c.sweepLocked()
		}
		c.cache[key] = cacheEntry{c: ctl, expires: c.now().Add(c.ttl)}
		c.mu.Unlock()
	}
	return ctl, nil
}

// Forget は、インスタンスについて覚えている結果を捨てる（Headscale が運営用のキーを断ったときなど）。
func (c *Client) Forget(instanceID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.cache {
		if k.instance == instanceID {
			delete(c.cache, k)
		}
	}
}

func (c *Client) sweepLocked() {
	now := c.now()
	for k, e := range c.cache {
		if !now.Before(e.expires) {
			delete(c.cache, k)
		}
	}
	if len(c.cache) >= maxEntries {
		clear(c.cache)
	}
}

type controlBody struct {
	HeadscaleID  string `json:"headscale_id"`
	Status       string `json:"status"`
	BaseURL      string `json:"base_url"`
	APIKey       string `json:"api_key"`
	APIKeyPrefix string `json:"api_key_prefix"`
}

func (c *Client) fetch(ctx context.Context, instanceID string, a Actor) (*Control, error) {
	q := url.Values{"actor_id": {a.ID}, "actor_role": {a.Role}}
	u := c.base + "/v1/instances/" + url.PathEscape(instanceID) + "/control?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, redactURL(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("%w: 応答を読めません: %v", ErrUnavailable, err)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: 状態コード %d", ErrUnavailable, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var eb struct {
			Error struct {
				Code    string            `json:"code"`
				Message string            `json:"message"`
				Fields  map[string]string `json:"fields"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &eb)
		return nil, &Error{Status: resp.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message, Fields: eb.Error.Fields}
	}

	// 契約（haas-design.md 5.1）の平たい形 {headscale_id, status, base_url, api_key, api_key_prefix} だけを読む
	var cb controlBody
	if err := json.Unmarshal(body, &cb); err != nil {
		return nil, fmt.Errorf("%w: 応答を解釈できません", ErrUnavailable)
	}
	return toControl(cb)
}

func toControl(cb controlBody) (*Control, error) {
	if cb.Status == "" {
		return nil, fmt.Errorf("%w: 応答に status がありません", ErrUnavailable)
	}
	ctl := &Control{HeadscaleID: cb.HeadscaleID, Status: cb.Status, APIKey: cb.APIKey}
	if cb.Status != StatusRunning {
		// 稼働中でなければ Headscale を呼ばないので、行き方は確かめない
		return ctl, nil
	}
	base, err := ParseBaseURL(cb.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if cb.APIKey == "" || strings.ContainsAny(cb.APIKey, " \t\r\n") {
		return nil, fmt.Errorf("%w: 応答の api_key が空か不正です", ErrUnavailable)
	}
	ctl.BaseURL = base
	// 接頭辞は、まずキーの本体から取り出し（Headscale の一覧に出るのはこの値）、取り出せなければ api_key_prefix を使う。
	// どちらも Headscale の接頭辞の形（base64url の文字で 12 文字か 7 文字）を確かめ、合わなければ空にする
	// （空なら haas-control は API キーの経路を 500 にし、運営用のキーを見分けられないまま操作させない）
	ctl.APIKeyPrefix = headscale.APIKeyPrefix(cb.APIKey)
	if ctl.APIKeyPrefix == "" {
		ctl.APIKeyPrefix = headscale.NormalizeAPIKeyPrefix(cb.APIKeyPrefix)
	}
	return ctl, nil
}

// ParseBaseURL は haas-tenant が返した base_url を確かめる。http(s) でホストがあり、利用者情報・問い合わせ・断片を含まないこと。
// パスは空か / か /api/v1 だけを受け付け、/api/v1 は外して返す。
func ParseBaseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("base_url が http(s)://ホスト[:ポート] の形ではありません")
	}
	p := strings.TrimRight(u.Path, "/")
	if p != "" && p != "/api/v1" {
		return nil, errors.New("base_url にパスが含まれています")
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

// redactURL は接続のエラーから URL の問い合わせ（actor_id など）を除く。
func redactURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil {
			u.RawQuery = ""
			return &url.Error{Op: ue.Op, URL: u.String(), Err: ue.Err}
		}
	}
	return err
}

// Ping は haas-tenant の /healthz が 200 を返すかを確かめる（/readyz に使う）。
func (c *Client) Ping(ctx context.Context) error {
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
		return fmt.Errorf("haas-tenant /healthz: 状態コード %d", resp.StatusCode)
	}
	return nil
}
