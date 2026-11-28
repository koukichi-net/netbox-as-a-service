//go:build integration

package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// rp はテスト用の OIDC の利用側（x/oauth2 と go-oidc）。
type rp struct {
	e        *env
	cfg      oauth2.Config
	provider *gooidc.Provider
	verifier *gooidc.IDTokenVerifier
}

func (e *env) rp(clientID, secret, path string) *rp {
	e.t.Helper()
	ctx := context.Background()
	p, err := gooidc.NewProvider(ctx, e.issuer)
	if err != nil {
		e.t.Fatalf("discovery: %v", err)
	}
	ep := p.Endpoint()
	// 自動判定だと、失敗したときに別の方式で送り直し、その間に code を使い切ってしまう
	ep.AuthStyle = oauth2.AuthStyleInHeader
	return &rp{
		e: e, provider: p, verifier: p.Verifier(&gooidc.Config{ClientID: clientID}),
		cfg: oauth2.Config{
			ClientID: clientID, ClientSecret: secret, Endpoint: ep, RedirectURL: itRPBase + path,
			Scopes: []string{gooidc.ScopeOpenID, "profile", "email", "groups"},
		},
	}
}

type flow struct {
	state, nonce, verifier string
}

func newFlow() flow {
	return flow{state: randomString(12), nonce: randomString(12), verifier: oauth2.GenerateVerifier()}
}

func (r *rp) authURL(f flow, extra ...oauth2.AuthCodeOption) string {
	opts := append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(f.verifier), gooidc.Nonce(f.nonce)}, extra...)
	return r.cfg.AuthCodeURL(f.state, opts...)
}

// codeFrom は利用側への転送から code を取り出す。state も確かめる。
func (r *rp) codeFrom(t *testing.T, pg page, f flow) string {
	t.Helper()
	if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, r.cfg.RedirectURL+"?") {
		t.Fatalf("利用側への転送のはず: %d %q %s", pg.status, pg.loc, truncate(pg.body, 1000))
	}
	u, _ := url.Parse(pg.loc)
	if u.Query().Get("state") != f.state {
		t.Fatalf("state が違います: %q", u.Query().Get("state"))
	}
	code := u.Query().Get("code")
	if code == "" {
		t.Fatalf("code がありません: %s", pg.loc)
	}
	return code
}

type tokens struct {
	access  string
	idToken *gooidc.IDToken
	rawID   string
	claims  map[string]any
}

func (r *rp) exchange(t *testing.T, code string, f flow) tokens {
	t.Helper()
	ctx := context.Background()
	tok, err := r.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := r.verifier.Verify(ctx, raw)
	if err != nil {
		t.Fatalf("ID トークンの検証: %v", err)
	}
	if idt.Nonce != f.nonce {
		t.Fatalf("nonce が違います: %q", idt.Nonce)
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		t.Fatal(err)
	}
	if tok.TokenType != "Bearer" || tok.Expiry.IsZero() {
		t.Fatalf("token: %+v", tok)
	}
	return tokens{access: tok.AccessToken, idToken: idt, rawID: raw, claims: claims}
}

func oauthErrCode(err error) string {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) {
		return re.ErrorCode
	}
	return ""
}

// userinfo は利用側と同じように userinfo を呼び、状態コードと中身を返す。
func (e *env) userinfo(access string) (int, map[string]any, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.issuer+"/userinfo", nil)
	req.Header.Set("Authorization", "Bearer "+access)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	b, _ := io.ReadAll(res.Body)
	_ = json.Unmarshal(b, &m)
	return res.StatusCode, m, res.Header
}

// signIn は利用側から始めて、ログイン画面でパスワードを入れ、code を受け取るまでを行う。
func (r *rp) signIn(t *testing.T, b *browser, email, pw string, f flow) string {
	t.Helper()
	pg := b.get(r.authURL(f))
	if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, "/login?ar=") {
		t.Fatalf("ログイン画面への転送のはず: %d %q %s", pg.status, pg.loc, truncate(pg.body, 500))
	}
	ar := strings.TrimPrefix(pg.loc, "/login?ar=")
	login := b.get(pg.loc)
	if login.status != http.StatusOK {
		// このブラウザーはログイン済み（SSO）
		return r.codeFrom(t, b.follow(login), f)
	}
	expectStatus(t, login, 200, "ログイン先", "テスト", `name="ar" value="`+ar+`"`)
	res := b.follow(b.post("/login", url.Values{"email": {email}, "password": {pw}, "ar": {ar}}))
	return r.codeFrom(t, res, f)
}

func TestOIDCFullFlow(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("alice@example.com", goodPW, "山田 花子", true, "naas-admin", "ops")
	// 管理者のグループの最後の 1 人は外せないので、もう 1 人入れておく
	e.createUser("root@example.com", goodPW, "Root", true, "naas-admin")
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	code := app.signIn(t, b, u.Email, goodPW, f)
	tk := app.exchange(t, code, f)

	// ID トークンのクレーム
	c := tk.claims
	if c["sub"] != u.ID || c["email"] != u.Email || c["email_verified"] != true || c["name"] != "山田 花子" ||
		c["iss"] != e.issuer || c["azp"] != "app" {
		t.Errorf("ID トークン: %v", c)
	}
	if g, _ := c["groups"].([]any); len(g) != 2 || g[0] != "naas-admin" || g[1] != "ops" {
		t.Errorf("groups: %v", c["groups"])
	}
	if amr, _ := c["amr"].([]any); len(amr) != 1 || amr[0] != "pwd" {
		t.Errorf("amr: %v", c["amr"])
	}
	if _, ok := c["auth_time"]; !ok {
		t.Error("auth_time がありません")
	}
	if tk.idToken.Expiry.Sub(time.Now()) > 11*time.Minute {
		t.Errorf("ID トークンの期限が長すぎます: %v", tk.idToken.Expiry)
	}

	// userinfo（go-oidc と生の HTTP の両方で）
	ui, err := app.provider.UserInfo(context.Background(), oauth2.StaticTokenSource(&oauth2.Token{AccessToken: tk.access}))
	if err != nil || ui.Subject != u.ID || ui.Email != u.Email || !ui.EmailVerified {
		t.Fatalf("userinfo: %v %+v", err, ui)
	}
	st, m, _ := e.userinfo(tk.access)
	if st != 200 || m["name"] != "山田 花子" || m["groups"] == nil {
		t.Fatalf("userinfo: %d %v", st, m)
	}

	// グループの変更は userinfo にすぐ反映される
	e.api("PUT", "/v1/users/"+u.ID+"/groups", map[string]any{"groups": []string{"ops"}})
	if _, m, _ := e.userinfo(tk.access); len(m["groups"].([]any)) != 1 {
		t.Errorf("グループの変更が反映されていません: %v", m["groups"])
	}

	// end_session（id_token_hint あり）→ その場でログアウトし、利用側へ戻る
	es := e.issuer + "/end_session?" + url.Values{
		"id_token_hint": {tk.rawID}, "post_logout_redirect_uri": {itRPBase + "/bye"}, "state": {"s123"},
	}.Encode()
	pg := b.get(es)
	if pg.status != http.StatusFound || pg.loc != itRPBase+"/bye?state=s123" {
		t.Fatalf("end_session: %d %q %s", pg.status, pg.loc, pg.body)
	}
	if b.cookie("iid_session") != "" {
		t.Error("ログインセッションの Cookie が消えていません")
	}
	// 失効したアクセストークンの userinfo は 401
	st, m, h := e.userinfo(tk.access)
	if st != 401 || m["error"] != "invalid_token" || !strings.Contains(h.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("失効後の userinfo: %d %v %v", st, m, h)
	}
	// もう一度利用側から来ると、ログイン画面が出る
	pg = b.follow(b.get(app.authURL(newFlow())))
	expectStatus(t, pg, 200, "パスワード")
}

func TestOIDCSSOAndPrompt(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("sso@example.com", goodPW, "SSO", true, "naas-admin")
	app := e.rp("app", itSecretA, "/cb")
	adm := e.rp("admin", itSecretB, "/admin/cb")
	b := e.browser()
	f := newFlow()
	app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)

	// 2 つ目のサービスは、ログイン画面を出さずに code が返る
	f2 := newFlow()
	pg := b.follow(b.get(adm.authURL(f2)))
	tk := adm.exchange(t, adm.codeFrom(t, pg, f2), f2)
	if tk.claims["sub"] != u.ID {
		t.Errorf("sub: %v", tk.claims["sub"])
	}

	// prompt=login なら、ログイン済みでもログイン画面を出す（偽の時計なので、前のログインと時刻をずらす）
	e.clock.Advance(time.Second)
	pg = b.follow(b.get(app.authURL(newFlow(), oauth2.SetAuthURLParam("prompt", "login"))))
	expectStatus(t, pg, 200, `name="password"`)

	// max_age を過ぎていればログイン画面を出す
	e.clock.Advance(10 * time.Minute)
	pg = b.follow(b.get(app.authURL(newFlow(), oauth2.SetAuthURLParam("max_age", "60"))))
	expectStatus(t, pg, 200, `name="password"`)
	f3 := newFlow()
	pg = b.follow(b.get(app.authURL(f3, oauth2.SetAuthURLParam("max_age", "3600"))))
	app.codeFrom(t, pg, f3)

	// prompt=none でログインしていなければ、利用側に login_required を返す
	f4 := newFlow()
	nb := e.browser()
	pg = nb.follow(nb.get(app.authURL(f4, oauth2.SetAuthURLParam("prompt", "none"))))
	if pg.status != http.StatusFound || !strings.Contains(pg.loc, "error=login_required") || !strings.Contains(pg.loc, "state="+f4.state) {
		t.Fatalf("prompt=none: %d %q", pg.status, pg.loc)
	}
}

func TestOIDCPKCE(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("pkce@example.com", goodPW, "PKCE", true)
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()

	// code_challenge なし・plain は、利用側に invalid_request を返す
	for name, q := range map[string]url.Values{
		"challenge なし": {"code_challenge": nil},
		"plain":        {"code_challenge": {"abcdefghijklmnopqrstuvwxyzabcdefghijklmnopq"}, "code_challenge_method": {"plain"}},
	} {
		f := newFlow()
		au, _ := url.Parse(app.authURL(f))
		qq := au.Query()
		qq.Del("code_challenge")
		qq.Del("code_challenge_method")
		for k, v := range q {
			for _, s := range v {
				qq.Add(k, s)
			}
		}
		au.RawQuery = qq.Encode()
		pg := b.get(au.String())
		if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, itRPBase+"/cb?") || !strings.Contains(pg.loc, "error=invalid_request") {
			t.Errorf("%s: %d %q", name, pg.status, pg.loc)
		}
	}

	// verifier の不一致・欠落は invalid_grant / invalid_request
	f := newFlow()
	code := app.signIn(t, b, u.Email, goodPW, f)
	_, err := app.cfg.Exchange(context.Background(), code, oauth2.VerifierOption(oauth2.GenerateVerifier()))
	if oauthErrCode(err) != "invalid_grant" {
		t.Errorf("verifier の不一致: %v", err)
	}
	f = newFlow()
	code = app.signIn(t, b, u.Email, goodPW, f)
	if _, err := app.cfg.Exchange(context.Background(), code); oauthErrCode(err) != "invalid_request" {
		t.Errorf("verifier なし: %v", err)
	}
}

func TestOIDCClientAndRedirectErrors(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("err@example.com", goodPW, "Err", true, "naas-admin")
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()

	// 未知のクライアント・登録されていない redirect_uri は、利用側に戻さずに画面で知らせる
	bad := app.cfg
	bad.ClientID = "unknown"
	pg := b.get((&rp{cfg: bad}).authURL(newFlow()))
	expectStatus(t, pg, 400, `data-code="unknown_client"`, "登録されていません")
	if pg.loc != "" {
		t.Error("未知のクライアントで転送してはいけない")
	}
	bad = app.cfg
	bad.RedirectURL = "https://evil.example/cb"
	pg = b.get((&rp{cfg: bad}).authURL(newFlow()))
	expectStatus(t, pg, 400, `data-code="redirect_uri_mismatch"`)
	bad.RedirectURL = itRPBase + "/cb/extra"
	pg = b.get((&rp{cfg: bad}).authURL(newFlow()))
	expectStatus(t, pg, 400, `data-code="redirect_uri_mismatch"`)

	ctx := context.Background()
	// トークンの交換で redirect_uri が違う
	f := newFlow()
	code := app.signIn(t, b, u.Email, goodPW, f)
	other := app.cfg
	other.RedirectURL = itRPBase + "/bye"
	if _, err := other.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_grant" {
		t.Errorf("redirect_uri の不一致: %v", err)
	}
	// 同じ code はもう使えない（上で消費済み）
	if _, err := app.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_grant" {
		t.Errorf("使用済みの code: %v", err)
	}

	// client_secret の誤り
	f = newFlow()
	code = app.signIn(t, b, u.Email, goodPW, f)
	wrong := app.cfg
	wrong.ClientSecret = "wrong-secret"
	if _, err := wrong.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_client" {
		t.Errorf("秘密の誤り: %v", err)
	}

	// 別のクライアントの code
	f = newFlow()
	code = app.signIn(t, b, u.Email, goodPW, f)
	adm := e.rp("admin", itSecretB, "/admin/cb")
	if _, err := adm.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_grant" {
		t.Errorf("別のクライアントの code: %v", err)
	}

	// 一度成功したら、同じ code の二度目は失敗する
	f = newFlow()
	code = app.signIn(t, b, u.Email, goodPW, f)
	app.exchange(t, code, f)
	if _, err := app.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_grant" {
		t.Errorf("code の再利用: %v", err)
	}

	// code の期限切れ
	f = newFlow()
	code = app.signIn(t, b, u.Email, goodPW, f)
	e.clock.Advance(3 * time.Minute)
	if _, err := app.cfg.Exchange(ctx, code, oauth2.VerifierOption(f.verifier)); oauthErrCode(err) != "invalid_grant" {
		t.Errorf("期限切れの code: %v", err)
	}
}

func TestOIDCRequiredGroup(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("member@example.com", goodPW, "Member", true)
	e.createUser("root@example.com", goodPW, "Root", true, "naas-admin")
	adm := e.rp("admin", itSecretB, "/admin/cb")
	b := e.browser()
	f := newFlow()
	pg := b.get(adm.authURL(f))
	ar := strings.TrimPrefix(pg.loc, "/login?ar=")
	pg = b.follow(b.post("/login", url.Values{"email": {u.Email}, "password": {goodPW}, "ar": {ar}}))
	expectStatus(t, pg, 403, "このサービスを使う権限がありません", "テストの管理画面", u.Email, "別のアカウントでログイン")
	if pg.loc != "" {
		t.Fatalf("利用側に戻してはいけない: %q", pg.loc)
	}
	// グループに入れれば、同じ手続きを続けられる
	if r := e.api("PUT", "/v1/users/"+u.ID+"/groups", map[string]any{"groups": []string{"naas-admin"}}); r.status != 200 {
		t.Fatalf("groups: %d %s", r.status, r.raw)
	}
	pg = b.follow(b.get("/login?ar=" + url.QueryEscape(ar)))
	tk := adm.exchange(t, adm.codeFrom(t, pg, f), f)
	if g, _ := tk.claims["groups"].([]any); len(g) != 1 || g[0] != "naas-admin" {
		t.Errorf("groups: %v", tk.claims["groups"])
	}
	// グループから外すと、ログイン済みでも次の認可は止まる
	e.api("PUT", "/v1/users/"+u.ID+"/groups", map[string]any{"groups": []string{}})
	f2 := newFlow()
	pg = b.follow(b.get(adm.authURL(f2)))
	expectStatus(t, pg, 403, "このサービスを使う権限がありません")
	// 「別のアカウントでログイン」は、ログアウトして同じ手続きのログイン画面に戻る
	next := between(pg.body, `name="next" value="`, `"`)
	pg = b.post("/logout", url.Values{"next": {strings.ReplaceAll(next, "&amp;", "&")}})
	if pg.status != http.StatusSeeOther || !strings.HasPrefix(pg.loc, "/login?ar=") {
		t.Fatalf("別のアカウント: %d %q", pg.status, pg.loc)
	}
	expectStatus(t, b.get(pg.loc), 200, `name="password"`)
}

func between(s, a, b string) string {
	i := strings.Index(s, a)
	if i < 0 {
		return ""
	}
	s = s[i+len(a):]
	j := strings.Index(s, b)
	if j < 0 {
		return ""
	}
	return s[:j]
}

func TestOIDCRevocation(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("rev@example.com", goodPW, "Rev", true)
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	tk := app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)

	revoke := func(clientID, secret, token string) int {
		req, _ := http.NewRequest("POST", e.issuer+"/revoke", strings.NewReader(url.Values{"token": {token}, "token_type_hint": {"access_token"}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(clientID, secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	// 別のクライアントからは失効させられない
	if st := revoke("short", itSecretS, tk.access); st != 200 {
		t.Errorf("別のクライアント: %d", st)
	}
	if st, _, _ := e.userinfo(tk.access); st != 200 {
		t.Fatalf("別のクライアントの失効で無効になってはいけない: %d", st)
	}
	if st := revoke("app", "wrong", tk.access); st != 401 {
		t.Errorf("秘密の誤り: %d", st)
	}
	if st := revoke("app", itSecretA, "unknown-token"); st != 200 {
		t.Errorf("未知のトークン: %d", st)
	}
	if st := revoke("app", itSecretA, tk.access); st != 200 {
		t.Fatalf("失効: %d", st)
	}
	if st, _, _ := e.userinfo(tk.access); st != 401 {
		t.Fatalf("失効後の userinfo: %d", st)
	}
	// ブラウザーのセッションは残る（同じブラウザーで再び code を受け取れる）
	f2 := newFlow()
	app.codeFrom(t, b.follow(b.get(app.authURL(f2))), f2)
}

func TestOIDCDisableRevokesEverything(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("dis@example.com", goodPW, "Dis", true)
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	tk := app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)

	r := e.api("PATCH", "/v1/users/"+u.ID, map[string]any{"disabled": true})
	if r.status != 200 || r.obj("user")["disabled"] != true {
		t.Fatalf("無効化: %d %s", r.status, r.raw)
	}
	if st, _, _ := e.userinfo(tk.access); st != 401 {
		t.Fatalf("無効化後の userinfo: %d", st)
	}
	if pg := b.get("/account"); pg.status != http.StatusSeeOther || pg.loc != "/login" {
		t.Fatalf("無効化後のアカウント画面: %d %q", pg.status, pg.loc)
	}
	pg := b.login(u.Email, goodPW)
	expectStatus(t, pg, 403, `data-code="account_disabled"`)
	// 戻しても、古いトークンは使えないまま
	e.api("PATCH", "/v1/users/"+u.ID, map[string]any{"disabled": false})
	if st, _, _ := e.userinfo(tk.access); st != 401 {
		t.Fatalf("再有効化後の古いトークン: %d", st)
	}
	f2 := newFlow()
	app.exchange(t, app.signIn(t, e.browser(), u.Email, goodPW, f2), f2)
}

func TestOIDCTokenExpiryAndSessionLogout(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("exp@example.com", goodPW, "Exp", true)
	short := e.rp("short", itSecretS, "/short/cb")
	b := e.browser()
	f := newFlow()
	tk := short.exchange(t, short.signIn(t, b, u.Email, goodPW, f), f)
	if st, _, _ := e.userinfo(tk.access); st != 200 {
		t.Fatalf("%d", st)
	}
	e.clock.Advance(6 * time.Minute)
	if st, _, _ := e.userinfo(tk.access); st != 401 {
		t.Fatalf("期限切れのトークン: %d", st)
	}

	// 画面からのログアウトでも、そのセッションから発行したトークンは失効する
	app := e.rp("app", itSecretA, "/cb")
	f2 := newFlow()
	tk2 := app.exchange(t, app.signIn(t, b, u.Email, goodPW, f2), f2)
	other := e.browser()
	f3 := newFlow()
	tk3 := app.exchange(t, app.signIn(t, other, u.Email, goodPW, f3), f3)
	pg := b.post("/logout", nil)
	if pg.status != http.StatusSeeOther || pg.loc != "/logged-out" {
		t.Fatalf("logout: %d %q", pg.status, pg.loc)
	}
	if st, _, _ := e.userinfo(tk2.access); st != 401 {
		t.Errorf("ログアウトしたセッションのトークン: %d", st)
	}
	if st, _, _ := e.userinfo(tk3.access); st != 200 {
		t.Errorf("別のブラウザーのトークンは残るはず: %d", st)
	}
}

func TestEndSessionWithoutHint(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("bye@example.com", goodPW, "Bye", true)
	b := e.browser()
	b.login(u.Email, goodPW)
	// ヒントがなければ確認の画面を挟む
	pg := b.get("/end_session?" + url.Values{"client_id": {"app"}, "post_logout_redirect_uri": {itRPBase + "/bye"}, "state": {"z"}}.Encode())
	if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, "/logout?rp=") {
		t.Fatalf("確認へ: %d %q", pg.status, pg.loc)
	}
	confirm := b.get(pg.loc)
	expectStatus(t, confirm, 200, "ログアウトしますか", u.Email)
	if b.cookie("iid_session") == "" {
		t.Fatal("確認の前にログアウトしてはいけない")
	}
	rp := strings.ReplaceAll(between(confirm.body, `name="rp" value="`, `"`), "&amp;", "&")
	pg = b.post("/logout", url.Values{"rp": {rp}})
	if pg.status != http.StatusSeeOther || pg.loc != itRPBase+"/bye?state=z" {
		t.Fatalf("ログアウト後: %d %q", pg.status, pg.loc)
	}
	// 登録されていない戻り先は使わない
	pg = b.post("/logout", url.Values{"rp": {"https://evil.example/"}})
	if pg.loc != "/logged-out" {
		t.Errorf("未登録の戻り先: %q", pg.loc)
	}
	// ログインしていなければ、そのまま戻す
	pg = e.browser().get("/end_session?" + url.Values{"client_id": {"app"}, "post_logout_redirect_uri": {itRPBase + "/bye"}}.Encode())
	if pg.status != http.StatusFound || pg.loc != itRPBase+"/bye" {
		t.Errorf("未ログイン: %d %q", pg.status, pg.loc)
	}
	// 登録されていない post_logout_redirect_uri は画面で知らせる
	pg = e.browser().get("/end_session?" + url.Values{"client_id": {"app"}, "post_logout_redirect_uri": {"https://evil.example/"}}.Encode())
	expectStatus(t, pg, 400, `data-code="end_session_failed"`)
	// 引数なしなら auth のログアウト済みの画面へ
	pg = e.browser().get("/end_session")
	if pg.status != http.StatusFound || pg.loc != e.issuer+"/logged-out" {
		t.Errorf("引数なし: %d %q", pg.status, pg.loc)
	}
}

func TestCallbackIsBoundToSession(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("bind@example.com", goodPW, "Bind", true)
	app := e.rp("app", itSecretA, "/cb")
	a := e.browser()
	f := newFlow()
	pg := a.get(app.authURL(f))
	ar := strings.TrimPrefix(pg.loc, "/login?ar=")
	pg = a.post("/login", url.Values{"email": {u.Email}, "password": {goodPW}, "ar": {ar}})
	pg = a.get(pg.loc) // /login?ar= → /authorize/callback?id=
	if !strings.HasPrefix(pg.loc, "/authorize/callback?id=") {
		t.Fatalf("callback へ: %q", pg.loc)
	}
	// 別のブラウザーが同じ id でコールバックを開いても code は出ない
	other := e.browser()
	pg2 := other.get(pg.loc)
	if pg2.status != http.StatusSeeOther || !strings.HasPrefix(pg2.loc, "/login?ar=") {
		t.Fatalf("別のブラウザー: %d %q", pg2.status, pg2.loc)
	}
	app.codeFrom(t, a.get(pg.loc), f)
	// 期限切れの手続き
	expectStatus(t, other.get("/login?ar=01NOTEXISTING0000000000000"), 400, `data-code="auth_request_expired"`)
	expectStatus(t, other.get("/authorize/callback?id=nope"), 400, `data-code="auth_request_expired"`)
}

func TestKeysAndSecretSurviveRestart(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	e1 := newEnvOn(t, db, nil)
	u := e1.createUser("restart@example.com", goodPW, "Restart", true)
	app := e1.rp("app", itSecretA, "/cb")
	f := newFlow()
	tk := app.exchange(t, app.signIn(t, e1.browser(), u.Email, goodPW, f), f)

	e2 := newEnvOn(t, db, e1)
	if e2.keys.Signing().ID() != e1.keys.Signing().ID() {
		t.Error("再起動で署名鍵が変わってはいけない")
	}
	if st, _, _ := e2.userinfo(tk.access); st != 200 {
		t.Errorf("再起動後もアクセストークンは使えるはず: %d", st)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM oidc_signing_keys").Scan(&n)
	if n != 1 {
		t.Errorf("署名鍵は 1 つのはず: %d", n)
	}
}
