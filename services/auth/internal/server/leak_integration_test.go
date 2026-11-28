//go:build integration

package server

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
)

// 公開側の応答（画面、OIDC、静的ファイル）に、その人が経由していないクライアントの URL が出ないことを確かめる。
// hidden は本番の管理者ポータルにあたるクライアント（itHiddenOrigin）。

const itHiddenHost = "hidden-admin.example"

// formActionOf は応答の CSP の form-action の値（'self' 以降）を返す。
func formActionOf(t *testing.T, label string, pg page) string {
	t.Helper()
	csp := pg.header.Get("Content-Security-Policy")
	for _, d := range strings.Split(csp, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(d), "form-action "); ok {
			return v
		}
	}
	t.Fatalf("%s: CSP に form-action がありません: %q", label, csp)
	return ""
}

// expectNoHidden は応答の本文とヘッダー（Location、CSP を含む）に hidden のホスト名が無いことを確かめる。
func expectNoHidden(t *testing.T, label string, pg page) {
	t.Helper()
	if pg.status >= 500 {
		t.Errorf("%s: %d %s", label, pg.status, truncate(pg.body, 300))
	}
	if strings.Contains(pg.body, itHiddenHost) {
		t.Errorf("%s: 本文にほかのクライアントのホスト名があります: %s", label, truncate(pg.body, 2000))
	}
	for k, vs := range pg.header {
		for _, v := range vs {
			if strings.Contains(v, itHiddenHost) {
				t.Errorf("%s: ヘッダー %s にほかのクライアントのホスト名があります: %s", label, k, v)
			}
		}
	}
}

func expectFormAction(t *testing.T, label string, pg page, want string) {
	t.Helper()
	if got := formActionOf(t, label, pg); got != want {
		t.Errorf("%s: form-action %q（期待 %q）", label, got, want)
	}
}

// expectAllowedBy は、フォームを送ったあとの転送先（loc）のオリジンが form-action で許されていることを確かめる。
// 許されていなければ、ブラウザーは CSP で転送を止めてしまう。
func expectAllowedBy(t *testing.T, label, formAction, loc string) {
	t.Helper()
	o := clients.Origin(loc)
	if o == "" {
		return // 同じオリジンの中の転送
	}
	if !slices.Contains(strings.Fields(formAction), o) {
		t.Errorf("%s: 転送先 %q のオリジンが form-action（%s）にありません", label, loc, formAction)
	}
}

func TestPublicResponsesDoNotLeakOtherClients(t *testing.T) {
	e := newEnv(t)
	member := e.createUser("leak@example.com", goodPW, "Leak", true)
	e.createUser("root@example.com", goodPW, "Root", true, "naas-admin")

	q := func(v url.Values) string { return "?" + v.Encode() }
	// 未ログインで開ける画面・OIDC・静的ファイル。hidden の client_id は推測できるものとして、それを使う要求も試す
	anonPaths := []string{
		"/", "/login", "/login?ar=nope", "/signup", "/forgot", "/reset", "/reset?token=bad", "/verify", "/verify?token=bad",
		"/verify/resend", "/logged-out", "/logout", "/account", "/reauth", "/nothing/here", "/robots.txt", "/favicon.ico",
		"/static/css/app.css", "/static/js/app.js", "/static/icon.svg", "/static/", "/.well-known/openid-configuration",
		"/keys", "/healthz", "/userinfo", "/authorize", "/authorize/callback?id=nope", "/end_session",
		"/authorize" + q(url.Values{"client_id": {"hidden"}, "response_type": {"code"}, "scope": {"openid"}}),
		"/authorize" + q(url.Values{"client_id": {"hidden"}, "response_type": {"code"}, "scope": {"openid"}, "prompt": {"none"}}),
		"/authorize" + q(url.Values{"client_id": {"hidden"}, "redirect_uri": {itRPBase + "/cb"}, "response_type": {"code"}, "scope": {"openid"}}),
		"/end_session" + q(url.Values{"client_id": {"hidden"}}),
		"/end_session" + q(url.Values{"client_id": {"hidden"}, "post_logout_redirect_uri": {itRPBase + "/bye"}}),
		"/end_session" + q(url.Values{"id_token_hint": {"not-a-token"}}),
	}
	anon := e.browser()
	for _, p := range anonPaths {
		expectNoHidden(t, "未ログイン GET "+p, anon.get(p))
	}
	for p, v := range map[string]url.Values{
		"/login":         {"email": {member.Email}, "password": {"wrong password"}},
		"/signup":        {"email": {"x"}},
		"/forgot":        {"email": {"nobody@example.com"}},
		"/verify/resend": {"email": {"nobody@example.com"}},
		"/reset":         {"password": {"x"}},
	} {
		expectNoHidden(t, "未ログイン POST "+p, anon.post(p, v))
	}

	// 認可要求に結びつかない画面の form-action は 'self' だけ
	for _, p := range []string{"/signup", "/forgot", "/verify/resend", "/logged-out"} {
		pg := e.browser().follow(e.browser().get(p))
		if pg.loc == "" && strings.HasPrefix(pg.header.Get("Content-Type"), "text/html") {
			expectFormAction(t, p, pg, "'self'")
		}
	}

	// 直接開いたログイン画面は、ログイン後に転送される既定の戻り先（利用者ポータル）だけを足す
	direct := e.browser()
	lp := direct.get("/login")
	expectFormAction(t, "直接のログイン", lp, "'self' "+clients.Origin(itReturn))
	res := direct.post("/login", url.Values{"email": {member.Email}, "password": {goodPW}})
	if res.status != http.StatusSeeOther || res.loc != itReturn {
		t.Fatalf("直接のログインのあと: %d %q", res.status, res.loc)
	}
	expectAllowedBy(t, "直接のログイン", formActionOf(t, "直接のログイン", lp), res.loc)

	// ログイン済みの利用者（hidden を経由していない）が開く画面
	for _, p := range []string{"/", "/login", "/account", "/reauth", "/logout", "/nothing/here",
		"/end_session" + q(url.Values{"client_id": {"hidden"}})} {
		pg := direct.follow(direct.get(p))
		expectNoHidden(t, "ログイン済み "+p, pg)
		if pg.loc == "" && strings.HasPrefix(pg.header.Get("Content-Type"), "text/html") {
			expectFormAction(t, "ログイン済み "+p, pg, "'self'")
		}
	}

	// app 経由の認可要求：ログイン画面の form-action は app のオリジンだけで、送り返しが止められない
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	pg := b.get(app.authURL(f))
	if !strings.HasPrefix(pg.loc, "/login?ar=") {
		t.Fatalf("ログイン画面へ: %d %q", pg.status, pg.loc)
	}
	ar := strings.TrimPrefix(pg.loc, "/login?ar=")
	login := b.get(pg.loc)
	expectNoHidden(t, "app のログイン画面", login)
	expectFormAction(t, "app のログイン画面", login, "'self' "+itRPBase)
	// パスワードを誤って描き直した画面も同じ
	retry := b.post("/login", url.Values{"email": {member.Email}, "password": {"wrong password"}, "ar": {ar}})
	expectNoHidden(t, "app のログイン画面（誤り）", retry)
	expectFormAction(t, "app のログイン画面（誤り）", retry, "'self' "+itRPBase)
	res = b.follow(b.post("/login", url.Values{"email": {member.Email}, "password": {goodPW}, "ar": {ar}}))
	app.exchange(t, app.codeFrom(t, res, f), f)
	expectAllowedBy(t, "app のログイン", formActionOf(t, "app のログイン画面", login), res.loc)

	// end_session の確認画面：その要求の戻り先のオリジンだけ
	pg = b.get("/end_session" + q(url.Values{"client_id": {"app"}, "post_logout_redirect_uri": {itRPBase + "/bye"}, "state": {"z"}}))
	if !strings.HasPrefix(pg.loc, "/logout?rp=") {
		t.Fatalf("確認へ: %d %q", pg.status, pg.loc)
	}
	confirm := b.get(pg.loc)
	expectNoHidden(t, "ログアウトの確認", confirm)
	expectFormAction(t, "ログアウトの確認", confirm, "'self' "+itRPBase)
	rpv := strings.ReplaceAll(between(confirm.body, `name="rp" value="`, `"`), "&amp;", "&")
	out := b.post("/logout", url.Values{"rp": {rpv}})
	if out.status != http.StatusSeeOther || out.loc != itRPBase+"/bye?state=z" {
		t.Fatalf("ログアウト後: %d %q", out.status, out.loc)
	}
	expectAllowedBy(t, "ログアウト", formActionOf(t, "ログアウトの確認", confirm), out.loc)

	// hidden 経由の認可要求：その画面には hidden のオリジンだけが載り、app のオリジンは載らない
	hcfg := app.cfg
	hcfg.ClientID, hcfg.ClientSecret, hcfg.RedirectURL = "hidden", itSecretB, itHiddenOrigin+"/auth/callback"
	hb := e.browser()
	pg = hb.get((&rp{cfg: hcfg}).authURL(newFlow()))
	if !strings.HasPrefix(pg.loc, "/login?ar=") {
		t.Fatalf("hidden のログイン画面へ: %d %q", pg.status, pg.loc)
	}
	har := strings.TrimPrefix(pg.loc, "/login?ar=")
	expectFormAction(t, "hidden のログイン画面", hb.get(pg.loc), "'self' "+itHiddenOrigin)
	// グループに入っていない人の「権限がありません」の画面のフォームは auth の中で完結する
	forbidden := hb.follow(hb.post("/login", url.Values{"email": {member.Email}, "password": {goodPW}, "ar": {har}}))
	expectStatus(t, forbidden, http.StatusForbidden, "このサービスを使う権限がありません")
	expectFormAction(t, "権限がありません", forbidden, "'self'")
	// 管理者なら hidden へ戻る
	hb2 := e.browser()
	pg = hb2.get((&rp{cfg: hcfg}).authURL(newFlow()))
	hlogin := hb2.get(pg.loc)
	res = hb2.follow(hb2.post("/login", url.Values{"email": {"root@example.com"}, "password": {goodPW},
		"ar": {strings.TrimPrefix(pg.loc, "/login?ar=")}}))
	if res.status != http.StatusFound || !strings.HasPrefix(res.loc, itHiddenOrigin+"/auth/callback?") {
		t.Fatalf("hidden へ戻るはず: %d %q", res.status, res.loc)
	}
	expectAllowedBy(t, "hidden のログイン", formActionOf(t, "hidden のログイン画面", hlogin), res.loc)
}
