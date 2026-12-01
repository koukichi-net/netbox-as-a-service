// Package oidcrp は auth（OpenID Connect のプロバイダー）を使う側の処理。
// 認可コード + PKCE（S256）でログインし、ID トークンは go-oidc で検証する（JWT の処理は手書きしない）。
//
// ブラウザーが開く authorize と end_session は公開 URL（issuer）のまま使い、
// サーバーから呼ぶ token・userinfo・jwks は、discovery の URL のホストを内部 URL に差し替えて呼ぶ。
package oidcrp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
)

// Scopes はログインで求めるスコープ。
var Scopes = []string{oidc.ScopeOpenID, "profile", "email", "groups"}

// ErrInvalidToken は userinfo がアクセストークンを受け付けなかった（401）ことを表す。
// 失効、期限切れ、利用者の無効化、auth でのログアウトのどれでもこうなる。
var ErrInvalidToken = errors.New("oidcrp: access token is not valid")

type Config struct {
	Issuer       string // 公開 URL（iss の検証にも使う）
	InternalURL  string // サーバーから呼ぶときの URL（空なら Issuer）
	ClientID     string
	ClientSecret string
	RedirectURL  string
	HTTPClient   *http.Client
}

// UserInfo は userinfo の応答のうち使うもの。
type UserInfo struct {
	Subject       string   `json:"sub"`
	Email         string   `json:"email"`
	EmailVerified bool     `json:"email_verified"`
	Name          string   `json:"name"`
	Groups        []string `json:"groups"`
}

// Tokens はコードの交換で得たもの。ID トークンは検証に使うだけで持ち出さない
// （Cookie に入れると、グループの多い人で上限を超えるため。ログアウトは id_token_hint なしで行う）。
type Tokens struct {
	AccessToken string
	Subject     string
	Expiry      time.Time
}

type endpoints struct {
	Issuer     string `json:"issuer"`
	Authorize  string `json:"authorization_endpoint"`
	Token      string `json:"token_endpoint"`
	UserInfo   string `json:"userinfo_endpoint"`
	JWKS       string `json:"jwks_uri"`
	EndSession string `json:"end_session_endpoint"`
	Revocation string `json:"revocation_endpoint"`
}

// discoveryRetryDelay は discovery の取得に失敗したあと、取り直さずに失敗を返す時間。
// auth が応答しない間、すべての要求が auth を待たないようにする。
const discoveryRetryDelay = 5 * time.Second

// discoveryTimeout は discovery の取得 1 回にかける時間の上限。
const discoveryTimeout = 5 * time.Second

// discovered は discovery を読んで用意したもの。いったん作ったら変えない。
type discovered struct {
	ep       endpoints
	verifier *oidc.IDTokenVerifier
	oauth    *oauth2.Config
}

type Client struct {
	cfg Config
	hc  *http.Client

	mu        sync.Mutex
	d         *discovered
	inflight  chan struct{} // 取得中なら閉じるのを待つ（同時の取得を 1 本にまとめる）
	failErr   error         // 直前の失敗。failUntil までは取り直さずにこれを返す
	failUntil time.Time
	// retryDelay と now はテストで変える。
	retryDelay time.Duration
	now        func() time.Time
}

func New(cfg Config) *Client {
	cfg.Issuer = strings.TrimRight(cfg.Issuer, "/")
	cfg.InternalURL = strings.TrimRight(cfg.InternalURL, "/")
	if cfg.InternalURL == "" {
		cfg.InternalURL = cfg.Issuer
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	// 転送は追わない（内部 URL から外へ出ていかないようにする）。
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{cfg: cfg, hc: &c, retryDelay: discoveryRetryDelay, now: time.Now}
}

// Issuer は公開 URL を返す。
func (c *Client) Issuer() string { return c.cfg.Issuer }

// internalize は issuer で始まる URL を内部 URL に差し替える。
func (c *Client) internalize(u string) string {
	if rest, ok := strings.CutPrefix(u, c.cfg.Issuer); ok && (rest == "" || strings.HasPrefix(rest, "/")) {
		return c.cfg.InternalURL + rest
	}
	return u
}

// setup は discovery を内部 URL から読み、各エンドポイントと検証器を用意する。
// auth より先に起動しても動けるよう、最初に要るときに読む。通信はロックの外で行い、同時の取得は 1 本にまとめる。
// 失敗したら retryDelay のあいだは取り直さずに同じ失敗を返す。
func (c *Client) setup(ctx context.Context) (*discovered, error) {
	c.mu.Lock()
	d := c.d
	c.mu.Unlock()
	if d != nil {
		return d, nil
	}
	// まだ読めていないときだけ、取得（またはほかの要求の取得の待ち）を span（oidc.discovery）にする
	ctx, span := telemetry.StartSpan(ctx, "oidc.discovery")
	d, err := c.setupSlow(ctx)
	telemetry.End(span, err)
	return d, err
}

func (c *Client) setupSlow(ctx context.Context) (*discovered, error) {
	for {
		c.mu.Lock()
		if c.d != nil {
			d := c.d
			c.mu.Unlock()
			return d, nil
		}
		if c.failErr != nil && c.now().Before(c.failUntil) {
			err := c.failErr
			c.mu.Unlock()
			return nil, err
		}
		if ch := c.inflight; ch != nil {
			c.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.inflight = ch
		c.mu.Unlock()

		// 先に来た要求が取り消されても、待っている要求のために取得は続ける。
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoveryTimeout)
		d, err := c.discover(fctx)
		cancel()

		c.mu.Lock()
		c.inflight = nil
		if err == nil {
			c.d, c.failErr = d, nil
		} else {
			c.failErr, c.failUntil = err, c.now().Add(c.retryDelay)
		}
		close(ch)
		c.mu.Unlock()
		return d, err
	}
}

func (c *Client) discover(ctx context.Context) (*discovered, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.InternalURL+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery: %s", resp.Status)
	}
	var ep endpoints
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ep); err != nil {
		return nil, fmt.Errorf("discovery: %w", err)
	}
	if strings.TrimRight(ep.Issuer, "/") != c.cfg.Issuer {
		return nil, fmt.Errorf("discovery: issuer が OIDC_ISSUER と一致しません（%q）", ep.Issuer)
	}
	if ep.Authorize == "" || ep.Token == "" || ep.UserInfo == "" || ep.JWKS == "" {
		return nil, errors.New("discovery: 必要なエンドポイントがありません")
	}
	ep.Token, ep.UserInfo, ep.JWKS = c.internalize(ep.Token), c.internalize(ep.UserInfo), c.internalize(ep.JWKS)
	if ep.Revocation != "" {
		ep.Revocation = c.internalize(ep.Revocation)
	}
	// 鍵の取得は以後も続くので、要求の ctx ではなく長く生きる ctx に HTTP クライアントを持たせる。
	keyCtx := oidc.ClientContext(context.Background(), c.hc)
	keys := oidc.NewRemoteKeySet(keyCtx, ep.JWKS)
	return &discovered{
		ep: ep,
		verifier: oidc.NewVerifier(c.cfg.Issuer, keys, &oidc.Config{
			ClientID:             c.cfg.ClientID,
			SupportedSigningAlgs: []string{oidc.RS256},
		}),
		oauth: &oauth2.Config{
			ClientID:     c.cfg.ClientID,
			ClientSecret: c.cfg.ClientSecret,
			RedirectURL:  c.cfg.RedirectURL,
			Scopes:       Scopes,
			// 自動判定にすると、失敗したときに別の方式で送り直して認可コードを使い切るため、Basic に固定する。
			Endpoint: oauth2.Endpoint{AuthURL: ep.Authorize, TokenURL: ep.Token, AuthStyle: oauth2.AuthStyleInHeader},
		},
	}, nil
}

// AuthCodeURL は authorize へ送る URL を作る。
func (c *Client) AuthCodeURL(ctx context.Context, state, nonce, verifier string) (string, error) {
	d, err := c.setup(ctx)
	if err != nil {
		return "", err
	}
	return d.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), nil
}

// Exchange は認可コードをトークンに換え、ID トークンを検証して nonce を照合する。
func (c *Client) Exchange(ctx context.Context, code, verifier, nonce string) (*Tokens, error) {
	d, err := c.setup(ctx)
	if err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.hc)
	tok, err := d.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, errors.New("token: id_token がありません")
	}
	// 署名の検証（鍵が手元になければ JWKS の取得を待つ）を span にする。JWKS の取得そのものは
	// go-oidc が長く生きる ctx で行うので、呼び出しの span は付かない
	vctx, span := telemetry.StartSpan(ctx, "oidc.id_token.verify")
	idt, err := d.verifier.Verify(oidc.ClientContext(vctx, c.hc), raw)
	telemetry.End(span, err)
	if err != nil {
		return nil, fmt.Errorf("id_token: %w", err)
	}
	if nonce == "" || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		return nil, errors.New("id_token: nonce が一致しません")
	}
	if idt.AccessTokenHash != "" {
		if err := idt.VerifyAccessToken(tok.AccessToken); err != nil {
			return nil, fmt.Errorf("id_token: %w", err)
		}
	}
	if tok.AccessToken == "" || idt.Subject == "" {
		return nil, errors.New("token: アクセストークンか sub がありません")
	}
	return &Tokens{AccessToken: tok.AccessToken, Subject: idt.Subject, Expiry: tok.Expiry}, nil
}

// UserInfo はアクセストークンで userinfo を呼ぶ。401 なら ErrInvalidToken を返す。
func (c *Client) UserInfo(ctx context.Context, accessToken string) (*UserInfo, error) {
	d, err := c.setup(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.ep.UserInfo, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, ErrInvalidToken
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("userinfo: %s", resp.Status)
	}
	var u UserInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&u); err != nil {
		return nil, fmt.Errorf("userinfo: %w", err)
	}
	if u.Subject == "" {
		return nil, errors.New("userinfo: sub がありません")
	}
	if u.Groups == nil {
		u.Groups = []string{}
	}
	return &u, nil
}

// Revoke はアクセストークンを auth の revocation エンドポイントで失効させる（RFC 7009）。
func (c *Client) Revoke(ctx context.Context, accessToken string) error {
	d, err := c.setup(ctx)
	if err != nil {
		return err
	}
	if d.ep.Revocation == "" {
		return errors.New("revocation: discovery に revocation_endpoint がありません")
	}
	form := url.Values{"token": {accessToken}, "token_type_hint": {"access_token"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.ep.Revocation, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(c.cfg.ClientSecret))
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("revocation: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("revocation: %s", resp.Status)
	}
	return nil
}

// EndSessionURL はログアウトのためにブラウザーを送る URL を返す。discovery が読めないときは issuer の既定のパスを使う。
// id_token_hint は付けない（auth は確認の画面を挟んで、post_logout_redirect_uri に戻す）。
func (c *Client) EndSessionURL(ctx context.Context, postLogoutRedirect string) string {
	endpoint := c.cfg.Issuer + "/end_session"
	if d, err := c.setup(ctx); err == nil && d.ep.EndSession != "" {
		endpoint = d.ep.EndSession
	}
	q := url.Values{}
	q.Set("client_id", c.cfg.ClientID)
	if postLogoutRedirect != "" {
		q.Set("post_logout_redirect_uri", postLogoutRedirect)
	}
	return endpoint + "?" + q.Encode()
}

// Ping は auth の /healthz を内部 URL で確かめる（/readyz 用）。
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.InternalURL+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth healthz: %d", resp.StatusCode)
	}
	return nil
}
