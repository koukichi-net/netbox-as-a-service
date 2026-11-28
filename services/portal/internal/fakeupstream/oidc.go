package fakeupstream

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// OIDC の偽物（auth の代わり）。discovery、authorize、token、userinfo、jwks、end_session、revocation を最低限だけ持つ。
// 認可コード + PKCE（S256）だけを受け付け、クライアント認証は client_secret_basic だけにする（auth と同じ）。
// ログインの画面の代わりに、見本の利用者を選ぶだけの画面を出す。選んだ人は Cookie に覚え、次からは画面を出さない。

// SSOCookie は偽の auth が覚えるログイン中の利用者の Cookie。
const SSOCookie = "fake_oidc_sub"

type OIDCClient struct {
	Secret         string
	RedirectURIs   []string
	PostLogoutURIs []string
	RequiredGroup  string
}

type authCode struct {
	client, redirect, sub, nonce, challenge string
	exp                                     time.Time
}

type accessToken struct {
	sub, client string
	exp         time.Time
}

type oidcState struct {
	issuer  string
	key     *rsa.PrivateKey
	kid     string
	clients map[string]*OIDCClient
	codes   map[string]authCode
	tokens  map[string]accessToken
	// AccessTTL はアクセストークンの期限（既定 12 時間）。
	accessTTL time.Duration
	// idTokenHook があれば、署名の前に ID トークンのクレームを書き換える（テストで不正な ID トークンを作る）。
	idTokenHook func(map[string]any)
	// accessTokenLen が 0 より大きければ、アクセストークンをその長さにする（Cookie の上限を試すため）。
	accessTokenLen int
	// revokeFails が真なら、revocation は 503 を返す。
	revokeFails bool
}

func (f *Fake) initOIDC(issuer string) {
	f.oidc = oidcState{
		issuer: strings.TrimRight(issuer, "/"), clients: map[string]*OIDCClient{},
		codes: map[string]authCode{}, tokens: map[string]accessToken{}, accessTTL: 12 * time.Hour,
	}
	if issuer == "" {
		return
	}
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	f.oidc.key, f.oidc.kid = k, "fake-"+randToken()[:8]
}

// Issuer は OIDC の issuer を返す。
func (f *Fake) Issuer() string { return f.oidc.issuer }

// AddClient は OIDC のクライアントを登録する（auth の clients.yaml の 1 件に当たる）。
func (f *Fake) AddClient(id string, c OIDCClient) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidc.clients[id] = &c
}

// SetAccessTTL はアクセストークンの期限を変える。
func (f *Fake) SetAccessTTL(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidc.accessTTL = d
}

// SetIDTokenHook は ID トークンのクレームを書き換える関数を設定する（nil で戻す）。
func (f *Fake) SetIDTokenHook(fn func(map[string]any)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidc.idTokenHook = fn
}

// SetAccessTokenLength はアクセストークンの長さを変える（0 で既定に戻す）。
func (f *Fake) SetAccessTokenLength(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidc.accessTokenLen = n
}

// SetRevokeFails は revocation を失敗させる（auth が応答しないときの試験）。
func (f *Fake) SetRevokeFails(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.oidc.revokeFails = fail
}

// TokenValid はアクセストークンが失効していないかを返す（テスト用）。
func (f *Fake) TokenValid(tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.oidc.tokens[tok]
	return ok && time.Now().Before(t.exp)
}

// TokensOf は利用者に発行した、失効していないアクセストークンを返す（テスト用）。
func (f *Fake) TokensOf(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k, t := range f.oidc.tokens {
		if t.sub == sub {
			out = append(out, k)
		}
	}
	return out
}

// RevokeTokens は利用者のアクセストークンをすべて失効させる（auth でのログアウトや無効化に当たる）。
func (f *Fake) RevokeTokens(sub string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokeLocked(sub)
}

func (f *Fake) revokeLocked(sub string) {
	for k, t := range f.oidc.tokens {
		if t.sub == sub {
			delete(f.oidc.tokens, k)
		}
	}
}

// IssueToken はログインの手順を飛ばしてアクセストークンを作る（テスト用）。
func (f *Fake) IssueToken(sub, client string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := randToken()
	f.oidc.tokens[tok] = accessToken{sub: sub, client: client, exp: time.Now().Add(f.oidc.accessTTL)}
	return tok
}

func (f *Fake) isOIDC(path string) bool {
	if f.oidc.issuer == "" {
		return false
	}
	switch path {
	case "/.well-known/openid-configuration", "/authorize", "/oauth/token", "/userinfo", "/keys", "/end_session", "/revoke":
		return true
	}
	return false
}

func (f *Fake) serveOIDC(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, Call{Caller: CallerOIDC, Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery})
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		is := f.oidc.issuer
		writeJSON(w, 200, map[string]any{
			"issuer": is, "authorization_endpoint": is + "/authorize", "token_endpoint": is + "/oauth/token",
			"userinfo_endpoint": is + "/userinfo", "jwks_uri": is + "/keys", "end_session_endpoint": is + "/end_session",
			"revocation_endpoint":      is + "/revoke",
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"}, "code_challenge_methods_supported": []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
			"scopes_supported":                      []string{"openid", "profile", "email", "groups"},
		})
	case "/authorize":
		f.authorize(w, r)
	case "/oauth/token":
		f.token(w, r)
	case "/userinfo":
		f.userinfoEndpoint(w, r)
	case "/keys":
		writeJSON(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &f.oidc.key.PublicKey, KeyID: f.oidc.kid, Algorithm: "RS256", Use: "sig"}}})
	case "/end_session":
		f.endSession(w, r)
	case "/revoke":
		f.revoke(w, r)
	}
}

// revoke は RFC 7009 のトークンの失効。クライアント認証は client_secret_basic。ほかのクライアントや未知のトークンでも 200。
func (f *Fake) revoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		tokenError(w, 405, "invalid_request")
		return
	}
	if f.oidc.revokeFails {
		tokenError(w, 503, "temporarily_unavailable")
		return
	}
	id, secret, ok := r.BasicAuth()
	id, _ = url.QueryUnescape(id)
	secret, _ = url.QueryUnescape(secret)
	c, known := f.oidc.clients[id]
	if !ok || !known || subtle.ConstantTimeCompare([]byte(secret), []byte(c.Secret)) != 1 {
		tokenError(w, 401, "invalid_client")
		return
	}
	_ = r.ParseForm()
	if t, ok := f.oidc.tokens[r.PostForm.Get("token")]; ok && t.client == id {
		delete(f.oidc.tokens, r.PostForm.Get("token"))
	}
	w.WriteHeader(200)
}

func fakePage(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><html lang="ja"><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>%s · 偽の ID 基盤</title><body style="font-family:system-ui,sans-serif;max-width:32rem;margin:48px auto;padding:0 16px;line-height:1.7">
<p style="color:#888;font-size:13px">開発用の偽の ID 基盤（fakeupstream）</p><h1 style="font-size:20px">%s</h1>%s</body></html>`,
		html.EscapeString(title), html.EscapeString(title), body)
}

func (f *Fake) authorize(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p := r.Form
	c, ok := f.oidc.clients[p.Get("client_id")]
	if !ok {
		fakePage(w, 400, "ログインを始められませんでした", "<p>未登録のクライアントです。</p>")
		return
	}
	redirect := p.Get("redirect_uri")
	if !slices.Contains(c.RedirectURIs, redirect) {
		fakePage(w, 400, "ログインを始められませんでした", "<p>登録されていない redirect_uri です。</p>")
		return
	}
	back := func(q url.Values) {
		q.Set("state", p.Get("state"))
		http.Redirect(w, r, redirect+"?"+q.Encode(), http.StatusFound)
	}
	if p.Get("response_type") != "code" || !slices.Contains(strings.Fields(p.Get("scope")), "openid") ||
		p.Get("code_challenge") == "" || p.Get("code_challenge_method") != "S256" {
		back(url.Values{"error": {"invalid_request"}})
		return
	}
	sub := p.Get("sub")
	if r.Method == http.MethodPost && sub != "" {
		http.SetCookie(w, &http.Cookie{Name: SSOCookie, Value: sub, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	} else if ck, err := r.Cookie(SSOCookie); err == nil {
		sub = ck.Value
	}
	u, ok := f.Users[sub]
	if !ok {
		f.picker(w, p)
		return
	}
	if u.Disabled {
		fakePage(w, 403, "このアカウントは無効にされています", "")
		return
	}
	if c.RequiredGroup != "" && !u.inGroup(c.RequiredGroup) {
		fakePage(w, 403, "このサービスを使う権限がありません", "<p>"+html.EscapeString(u.Email)+"</p>")
		return
	}
	code := randToken()
	f.oidc.codes[code] = authCode{client: p.Get("client_id"), redirect: redirect, sub: sub, nonce: p.Get("nonce"),
		challenge: p.Get("code_challenge"), exp: time.Now().Add(2 * time.Minute)}
	back(url.Values{"code": {code}})
}

// picker は見本の利用者を選ぶ画面。
func (f *Fake) picker(w http.ResponseWriter, p url.Values) {
	users := make([]*User, 0, len(f.Users))
	for _, u := range f.Users {
		if !u.Disabled && u.EmailVerified {
			users = append(users, u)
		}
	}
	sort.Slice(users, func(i, j int) bool { return users[i].Email < users[j].Email })
	var b strings.Builder
	b.WriteString(`<p>ログインする利用者を選んでください。</p><form method="post" action="/authorize">`)
	for k, vs := range p {
		if k == "sub" {
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(&b, `<input type="hidden" name="%s" value="%s">`, html.EscapeString(k), html.EscapeString(v))
		}
	}
	for _, u := range users {
		fmt.Fprintf(&b, `<p><button type="submit" name="sub" value="%s" data-email="%s" style="font:inherit;padding:6px 12px">%s（%s）</button></p>`,
			html.EscapeString(u.ID), html.EscapeString(u.Email), html.EscapeString(u.DisplayName), html.EscapeString(u.Email))
	}
	b.WriteString(`</form>`)
	fakePage(w, 200, "ログイン", b.String())
}

func tokenError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		tokenError(w, 405, "invalid_request")
		return
	}
	id, secret, ok := r.BasicAuth()
	c, known := f.oidc.clients[id]
	if !ok || !known || subtle.ConstantTimeCompare([]byte(secret), []byte(c.Secret)) != 1 {
		tokenError(w, 401, "invalid_client")
		return
	}
	_ = r.ParseForm()
	if r.PostForm.Get("grant_type") != "authorization_code" {
		tokenError(w, 400, "unsupported_grant_type")
		return
	}
	code := r.PostForm.Get("code")
	ac, ok := f.oidc.codes[code]
	delete(f.oidc.codes, code) // 1 回限り
	if !ok || time.Now().After(ac.exp) || ac.client != id || ac.redirect != r.PostForm.Get("redirect_uri") {
		tokenError(w, 400, "invalid_grant")
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != ac.challenge {
		tokenError(w, 400, "invalid_grant")
		return
	}
	u, ok := f.Users[ac.sub]
	if !ok || u.Disabled {
		tokenError(w, 400, "invalid_grant")
		return
	}
	at := randToken()
	for len(at) < f.oidc.accessTokenLen {
		at += randToken()
	}
	if n := f.oidc.accessTokenLen; n > 0 {
		at = at[:n]
	}
	f.oidc.tokens[at] = accessToken{sub: u.ID, client: id, exp: time.Now().Add(f.oidc.accessTTL)}
	ah := sha256.Sum256([]byte(at))
	now := time.Now()
	claims := map[string]any{
		"iss": f.oidc.issuer, "sub": u.ID, "aud": id, "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix(),
		"nonce": ac.nonce, "at_hash": base64.RawURLEncoding.EncodeToString(ah[:16]), "amr": []string{"pwd"},
		"email": u.Email, "email_verified": u.EmailVerified, "name": u.DisplayName, "groups": u.Groups,
	}
	if f.oidc.idTokenHook != nil {
		f.oidc.idTokenHook(claims)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.oidc.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", f.oidc.kid))
	if err != nil {
		tokenError(w, 500, "server_error")
		return
	}
	idt, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		tokenError(w, 500, "server_error")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{
		"access_token": at, "token_type": "Bearer", "expires_in": int(f.oidc.accessTTL / time.Second), "id_token": idt,
	})
}

func (f *Fake) userinfoEndpoint(w http.ResponseWriter, r *http.Request) {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	t, ok := f.oidc.tokens[tok]
	u, known := f.Users[t.sub]
	if !ok || time.Now().After(t.exp) || !known || u.Disabled {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		tokenError(w, 401, "invalid_token")
		return
	}
	writeJSON(w, 200, map[string]any{
		"sub": u.ID, "email": u.Email, "email_verified": u.EmailVerified, "name": u.DisplayName, "groups": u.Groups,
	})
}

func (f *Fake) endSession(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, ok := f.oidc.clients[q.Get("client_id")]
	to := q.Get("post_logout_redirect_uri")
	if hint := q.Get("id_token_hint"); hint != "" {
		if t, err := jwt.ParseSigned(hint, []jose.SignatureAlgorithm{jose.RS256}); err == nil {
			var cl jwt.Claims
			if t.Claims(&f.oidc.key.PublicKey, &cl) == nil {
				f.revokeLocked(cl.Subject)
			}
		}
	}
	if ck, err := r.Cookie(SSOCookie); err == nil {
		// auth と同じく、そのセッションから発行したトークンを失効させる（偽物では利用者のトークンをすべて）。
		f.revokeLocked(ck.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: SSOCookie, Value: "", Path: "/", MaxAge: -1})
	if !ok || !slices.Contains(c.PostLogoutURIs, to) {
		fakePage(w, 200, "ログアウトしました", "")
		return
	}
	if s := q.Get("state"); s != "" {
		to += "?state=" + url.QueryEscape(s)
	}
	http.Redirect(w, r, to, http.StatusFound)
}
