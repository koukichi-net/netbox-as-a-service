package userportal_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/userportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

const (
	satoID   = fakeupstream.SatoID
	running  = "01JINST00000000000LABTOKYO"
	failed   = "01JINST00000000000EDGELABX" // 構築に失敗
	fukuoka  = "01JINST00000000000LABFUKUO" // プラグインの変更に失敗（元に戻せなかった）
	rejected = "01JINST000000000000SCRATCH"
	othersID = "01JINST0000000000000NOCHQX" // 田中さんのもの
	kobe     = "01JINST000000000000LABKOBE" // 期限まで 8 日（延長できる）
	nara     = "01JINST000000000000LABNARA" // 期限まで 2 日
	sendai   = "01JINST00000000000LABSENDA" // プラグインの変更を巻き戻した
	expired  = "01JINST00000000000EXPIREDX" // 期限切れで削除された
)

type env struct {
	f      *fakeupstream.Fake
	c      *tu.Client
	portal *tu.Portal
}

func setupWith(t *testing.T, mod func(*web.Options)) env {
	t.Helper()
	f, up := tu.Upstream(t)
	tenant := api.NewTenant(up.URL, tu.Tokens.TenantUser, nil)
	p := tu.StartPortal(t, f, up.URL, web.PortalUser, mod, func(s *web.Server) http.Handler {
		s.Ready = userportal.ReadyCheck(s.OIDC, tenant)
		return userportal.New(s, tenant).Handler()
	})
	return env{f: f, c: tu.NewClient(t, p.URL), portal: p}
}

func setup(t *testing.T) env { return setupWith(t, nil) }

// loggedIn は佐藤さんとしてログインしたクライアントを返す。
func loggedIn(t *testing.T) env {
	e := setup(t)
	e.c.MustLogin(satoID)
	return e
}

func callCount(f *fakeupstream.Fake, suffix string) int {
	n := 0
	for _, c := range f.CallLog() {
		if strings.HasSuffix(c, suffix) {
			n++
		}
	}
	return n
}

func TestSecurityHeaders(t *testing.T) {
	e := setup(t)
	r := e.c.Get("/").Expect(t, 200)
	csp := r.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", "form-action 'self' " + e.f.Issuer()} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if r.Header.Get("X-Content-Type-Options") != "nosniff" || r.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("missing headers: %v", r.Header)
	}
	// 未ログインの画面では Cookie を発行しない
	if sc := r.SetCookies(); sc != "" {
		t.Errorf("anonymous page set cookies: %s", sc)
	}
	r.Contains(t, `href="`+e.f.Issuer()+`/signup"`, `href="/login"`)
	e.c.Get("/static/css/app.css").Expect(t, 200)
	e.c.Get("/healthz").Expect(t, 200)
	e.c.Get("/readyz").Expect(t, 200)
}

func TestRedirectsToLoginWithNext(t *testing.T) {
	e := setup(t)
	for _, p := range []string{"/instances", "/instances/new", "/instances/" + running} {
		r := e.c.Get(p).Expect(t, http.StatusSeeOther)
		if r.Location != "/login?next="+url.QueryEscape(p) {
			t.Errorf("%s: location = %q", p, r.Location)
		}
	}
	e.c.GetJSON("/api/netbox-ids/lab-osaka").Expect(t, http.StatusUnauthorized)
	r := e.c.Post("/instances/"+running+"/delete", url.Values{"confirm": {"lab-tokyo"}})
	if r.Status != http.StatusSeeOther || r.Location != "/login" {
		t.Errorf("post without login: %d %q", r.Status, r.Location)
	}
	// 登録とアカウントの画面は auth に移った
	for _, p := range []string{"/signup", "/account", "/forgot"} {
		if r := e.c.Get(p); r.Status != http.StatusSeeOther || r.Location != e.f.Issuer()+p {
			t.Errorf("%s: %d %q", p, r.Status, r.Location)
		}
	}
	for _, p := range []string{"/verify?token=x", "/reset?token=x"} {
		e.c.Get(p).Expect(t, http.StatusNotFound)
	}
}

func TestLoginRedirectsToAuthorizeWithPKCE(t *testing.T) {
	e := setup(t)
	r := e.c.Get("/login?next=/instances/new").Expect(t, http.StatusSeeOther)
	u, _ := url.Parse(r.Location)
	q := u.Query()
	if u.Scheme+"://"+u.Host != e.f.Issuer() || u.Path != "/authorize" {
		t.Fatalf("location = %q", r.Location)
	}
	checks := map[string]string{
		"client_id": fakeupstream.UserClientID, "response_type": "code", "scope": "openid profile email groups",
		"code_challenge_method": "S256", "redirect_uri": e.portal.URL + "/auth/callback",
	}
	for k, want := range checks {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if len(q.Get(k)) < 32 {
			t.Errorf("%s too short: %q", k, q.Get(k))
		}
	}
	sc := r.SetCookies()
	if !strings.Contains(sc, "naas_login=") || !strings.Contains(sc, "HttpOnly") || !strings.Contains(sc, "SameSite=Lax") {
		t.Errorf("login cookie: %s", sc)
	}
	// state や戻り先を平文で Cookie に入れない
	if strings.Contains(sc, q.Get("state")) || strings.Contains(sc, "instances") {
		t.Errorf("login cookie is not sealed: %s", sc)
	}
}

func TestLoginFlowCreatesSession(t *testing.T) {
	e := setup(t)
	cb := e.c.Authorize(e.c.StartLogin("/instances/new"), satoID)
	r := e.c.Get(cb).Expect(t, http.StatusSeeOther)
	if r.Location != "/instances/new" {
		t.Errorf("after login: %q", r.Location)
	}
	sc := r.SetCookies()
	for _, want := range []string{"naas_session=", "HttpOnly", "SameSite=Lax", "Path=/", "naas_login=;"} {
		if !strings.Contains(sc, want) {
			t.Errorf("Set-Cookie lacks %q: %s", want, sc)
		}
	}
	if strings.Contains(sc, "Domain=") || strings.Contains(sc, "__Host-") {
		t.Errorf("unexpected attributes in dev mode: %s", sc)
	}
	e.c.Get("/instances").Expect(t, 200).Contains(t, "lab-tokyo", `href="`+e.f.Issuer()+`/account"`)
	// 同じ callback をもう一度使っても通らない（ログイン前の状態は消した）
	again := tu.NewClient(t, e.portal.URL)
	again.Get(cb).Expect(t, http.StatusBadRequest)
	// ログイン済みで /login を開いたら、そのまま行き先へ
	if r := e.c.Get("/login?next=/instances"); r.Status != http.StatusSeeOther || r.Location != "/instances" {
		t.Errorf("/login when logged in: %d %q", r.Status, r.Location)
	}
}

func TestCallbackRejectsBadState(t *testing.T) {
	e := setup(t)
	authz := e.c.StartLogin("")
	cb, _ := url.Parse(e.c.Authorize(authz, satoID))
	q := cb.Query()
	q.Set("state", "forged-state-value-forged-state-value")
	cb.RawQuery = q.Encode()
	e.c.Get(cb.String()).Expect(t, http.StatusBadRequest).Contains(t, "ログインをやり直してください")
	if n := callCount(e.f, "/oauth/token"); n != 0 {
		t.Error("code was exchanged despite a bad state")
	}
	e.c.Get("/instances").Expect(t, http.StatusSeeOther)

	// ログイン前の Cookie が無い（別のブラウザーで開いた）場合も断る
	cb2 := e.c.Authorize(e.c.StartLogin(""), satoID)
	other := tu.NewClient(t, e.portal.URL)
	other.Get(cb2).Expect(t, http.StatusBadRequest)

	// 先に始めたログインのコードを、あとから始めたログインの Cookie で使うことはできない
	first := e.c.StartLogin("")
	_ = e.c.StartLogin("")
	e.c.Get(e.c.Authorize(first, satoID)).Expect(t, http.StatusBadRequest)

	// auth がエラーで戻した場合
	authz4 := e.c.StartLogin("")
	r := e.c.Get("/auth/callback?error=access_denied&state=" + url.QueryEscape(authz4.Query().Get("state")))
	r.Expect(t, http.StatusForbidden).Contains(t, "ログインできませんでした")
}

func TestCallbackRejectsBadIDToken(t *testing.T) {
	cases := map[string]func(map[string]any){
		"nonce":    func(c map[string]any) { c["nonce"] = "something-else" },
		"issuer":   func(c map[string]any) { c["iss"] = "http://evil.example" },
		"audience": func(c map[string]any) { c["aud"] = "another-client" },
		"expired":  func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
		"at_hash":  func(c map[string]any) { c["at_hash"] = "AAAAAAAAAAAAAAAAAAAAAA" },
	}
	for name, hook := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.f.SetIDTokenHook(hook)
			r := e.c.Login(satoID, "")
			r.Expect(t, http.StatusBadGateway).Contains(t, "ログインを完了できませんでした")
			if strings.Contains(r.SetCookies(), "naas_session=") && !strings.Contains(r.SetCookies(), "naas_session=;") {
				t.Errorf("session issued: %s", r.SetCookies())
			}
			e.c.Get("/instances").Expect(t, http.StatusSeeOther)
		})
	}
}

func TestNextIsValidated(t *testing.T) {
	cases := map[string]string{
		"/instances/new":       "/instances/new",
		"https://evil.example": "/instances",
		"//evil.example/x":     "/instances",
		"/\\evil.example":      "/instances",
		"/login":               "/instances",
		"/auth/callback?x=1":   "/instances",
		"":                     "/instances",
	}
	for next, want := range cases {
		e := setup(t)
		r := e.c.Login(satoID, next)
		if r.Status != http.StatusSeeOther || r.Location != want {
			t.Errorf("next=%q: %d %q, want %q", next, r.Status, r.Location, want)
		}
	}
}

func TestUserinfo401EndsSession(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances").Expect(t, 200)
	e.f.RevokeTokens(satoID) // auth でのログアウト・無効化・再設定など
	// 30 秒のキャッシュが切れるまでは前の結果を使うので、時計を進める
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }
	r := e.c.Get("/instances").Expect(t, http.StatusSeeOther)
	if !strings.HasPrefix(r.Location, "/login") || !strings.Contains(r.SetCookies(), "naas_session=;") {
		t.Errorf("after revoke: %q %s", r.Location, r.SetCookies())
	}
	e.c.Get("/instances").Expect(t, http.StatusSeeOther)
}

func TestUserinfoIsCached(t *testing.T) {
	e := loggedIn(t)
	base := callCount(e.f, "/userinfo") // ログインのときの 1 回
	now := time.Now()
	var mu sync.Mutex
	e.portal.Server.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	e.c.Get("/instances").Expect(t, 200)
	e.c.Get("/instances/"+running).Expect(t, 200)
	if got := callCount(e.f, "/userinfo") - base; got != 0 {
		t.Errorf("userinfo called %d times within 30s", got)
	}
	mu.Lock()
	now = now.Add(31 * time.Second)
	mu.Unlock()
	e.c.Get("/instances").Expect(t, 200)
	if got := callCount(e.f, "/userinfo") - base; got != 1 {
		t.Errorf("userinfo calls after 31s = %d, want 1", got)
	}
}

func TestSessionCookieTampering(t *testing.T) {
	e := loggedIn(t)
	u, _ := url.Parse(e.portal.URL)
	var val string
	for _, c := range e.c.HTTP.Jar.Cookies(u) {
		if c.Name == "naas_session" {
			val = c.Value
		}
	}
	if val == "" {
		t.Fatal("no session cookie")
	}
	set := func(c *tu.Client, base, name, v string) {
		bu, _ := url.Parse(base)
		c.HTTP.Jar.SetCookies(bu, []*http.Cookie{{Name: name, Value: v, Path: "/"}})
	}
	// 1 文字変えたら通らない
	b := []byte(val)
	if b[len(b)/2] == 'A' {
		b[len(b)/2] = 'B'
	} else {
		b[len(b)/2] = 'A'
	}
	c2 := tu.NewClient(t, e.portal.URL)
	set(c2, e.portal.URL, "naas_session", string(b))
	c2.Get("/instances").Expect(t, http.StatusSeeOther)
	// ログイン前の状態の Cookie 名に入れ替えても使えない（名前を追加データに入れている）
	c3 := tu.NewClient(t, e.portal.URL)
	set(c3, e.portal.URL, "naas_login", val)
	c3.Get("/auth/callback?code=x&state=y").Expect(t, http.StatusBadRequest)
	// 別の鍵のポータルでは読めない
	e2 := setupWith(t, func(o *web.Options) { o.SessionKey = []byte(tu.SessionKeyV2) })
	set(e2.c, e2.portal.URL, "naas_session", val)
	e2.c.Get("/instances").Expect(t, http.StatusSeeOther)
}

func TestSecureCookiesUseHostPrefix(t *testing.T) {
	e := setupWith(t, func(o *web.Options) { o.CookieSecure = true })
	r := e.c.Get("/login").Expect(t, http.StatusSeeOther)
	sc := r.SetCookies()
	for _, want := range []string{"__Host-naas_login=", "Secure", "HttpOnly", "SameSite=Lax", "Path=/"} {
		if !strings.Contains(sc, want) {
			t.Errorf("Set-Cookie lacks %q: %s", want, sc)
		}
	}
	if strings.Contains(sc, "Domain=") {
		t.Errorf("Domain must not be set: %s", sc)
	}
	if r := e.c.Get("/"); !strings.Contains(r.Header.Get("Strict-Transport-Security"), "max-age") {
		t.Error("HSTS missing")
	}
	s, l, f := e.portal.Server.CookieNames()
	if s != "__Host-naas_session" || l != "__Host-naas_login" || f != "__Host-naas_flash" {
		t.Errorf("cookie names: %s %s %s", s, l, f)
	}
	// ログインが切れたときに入力を預かる Cookie も __Host- の規則に従う
	if d := e.portal.Server.DraftCookieName(); d != "__Host-naas_draft" {
		t.Errorf("draft cookie name: %s", d)
	}
	r = e.c.Submit("/instances/new", "/instances/new", url.Values{"netbox_id": {"lab-osaka"}}).Expect(t, http.StatusSeeOther)
	sc = r.SetCookies()
	for _, want := range []string{"__Host-naas_draft=", "__Host-naas_flash=session_expired_draft", "Secure", "HttpOnly", "SameSite=Lax", "Path=/", "Max-Age=600"} {
		if !strings.Contains(sc, want) {
			t.Errorf("Set-Cookie lacks %q: %s", want, sc)
		}
	}
	if strings.Contains(sc, "Domain=") {
		t.Errorf("Domain must not be set: %s", sc)
	}
}

func TestCSRFRejected(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.c.Post(page+"/delete", url.Values{"confirm": {"lab-tokyo"}}).Expect(t, http.StatusForbidden)
	e.c.Post(page+"/delete", url.Values{"confirm": {"lab-tokyo"}, "csrf": {"forged"}}).Expect(t, http.StatusForbidden)
	e.c.Post("/logout", url.Values{}).Expect(t, http.StatusForbidden)

	// 別のセッションのトークンは通らない
	other := tu.NewClient(t, e.portal.URL)
	other.MustLogin(fakeupstream.TanakaID)
	tok := other.CSRF("/instances")
	e.c.Post(page+"/delete", url.Values{"csrf": {tok}, "confirm": {"lab-tokyo"}}).Expect(t, http.StatusForbidden)
	if e.f.Instance(running).Status != "running" {
		t.Error("instance changed despite CSRF failure")
	}
	// Origin が違えば拒否
	tok = e.c.CSRF("/instances")
	req, _ := http.NewRequest(http.MethodPost, e.portal.URL+"/logout", strings.NewReader(url.Values{"csrf": {tok}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	res, err := e.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin post: %d", res.StatusCode)
	}
}

// accessTokenOf は佐藤さんに発行したアクセストークンを返す（ログインは 1 回だけしている前提）。
func accessTokenOf(t *testing.T, e env) string {
	t.Helper()
	toks := e.f.TokensOf(satoID)
	if len(toks) != 1 {
		t.Fatalf("tokens: %d", len(toks))
	}
	return toks[0]
}

func TestLogout(t *testing.T) {
	e := loggedIn(t)
	tok := accessTokenOf(t, e)
	r := e.c.PostForm("/instances", "/logout", nil).Expect(t, http.StatusSeeOther)
	u, _ := url.Parse(r.Location)
	q := u.Query()
	// ID トークンは持たないので id_token_hint は付けない（auth は確認の画面を挟んで戻す）
	if u.Scheme+"://"+u.Host+u.Path != e.f.Issuer()+"/end_session" || q.Has("id_token_hint") ||
		q.Get("post_logout_redirect_uri") != e.portal.URL+"/" || q.Get("client_id") != fakeupstream.UserClientID {
		t.Fatalf("logout location = %q", r.Location)
	}
	// end_session へ送る前に、アクセストークンを失効させている
	if e.f.TokenValid(tok) || callCount(e.f, "POST /revoke") != 1 {
		t.Errorf("token not revoked: valid=%v calls=%d", e.f.TokenValid(tok), callCount(e.f, "POST /revoke"))
	}
	if !strings.Contains(r.SetCookies(), "naas_session=;") {
		t.Errorf("session not cleared: %s", r.SetCookies())
	}
	// auth の end_session を経て戻る
	back := e.c.Get(r.Location).Expect(t, http.StatusFound)
	if back.Location != e.portal.URL+"/" {
		t.Errorf("end_session redirect = %q", back.Location)
	}
	e.c.Get("/").Expect(t, 200).Contains(t, "ログアウトしました")
	e.c.Get("/instances").Expect(t, http.StatusSeeOther)
	// ログインしていない状態の POST は、CSRF を見ずに戻すだけ
	if r := e.c.Post("/logout", nil); r.Status != http.StatusSeeOther || r.Location != "/" {
		t.Errorf("logout when logged out: %d %q", r.Status, r.Location)
	}
}

// 失効の要求が失敗しても、ログアウトは続ける。
func TestLogoutContinuesWhenRevokeFails(t *testing.T) {
	e := loggedIn(t)
	e.f.SetRevokeFails(true)
	r := e.c.PostForm("/instances", "/logout", nil).Expect(t, http.StatusSeeOther)
	if !strings.Contains(r.Location, "/end_session?") || !strings.Contains(r.SetCookies(), "naas_session=;") {
		t.Errorf("logout: %q %s", r.Location, r.SetCookies())
	}
}

// グループの多い利用者でも、セッションの Cookie が上限に収まる（ID トークンを Cookie に入れない）。
func TestLoginWithManyGroups(t *testing.T) {
	e := setup(t)
	groups := make([]string, 50)
	for i := range groups {
		groups[i] = fmt.Sprintf("org-%02d-department-of-network-operations-and-infrastructure-engineering-tokyo-region", i)
	}
	e.f.UpdateUser(satoID, func(u *fakeupstream.User) { u.Groups = groups })
	var idTokenLen int
	e.f.SetIDTokenHook(func(c map[string]any) {
		b, _ := json.Marshal(c)
		idTokenLen = len(b)
	})
	r := e.c.Login(satoID, "").Expect(t, http.StatusSeeOther)
	if idTokenLen < 4096 {
		t.Fatalf("ID トークンが小さすぎて試験にならない: %d", idTokenLen)
	}
	for _, c := range r.Header.Values("Set-Cookie") {
		if strings.HasPrefix(c, "naas_session=") && len(c) > 4000 {
			t.Errorf("session cookie too large: %d", len(c))
		}
	}
	e.c.Get("/instances").Expect(t, 200)
}

// それでも上限を超える（アクセストークンが長すぎる）ときは、理由を書いた画面を出す。
func TestSessionTooLargeIsExplained(t *testing.T) {
	e := setup(t)
	e.f.SetAccessTokenLength(4000)
	r := e.c.Login(satoID, "")
	r.Expect(t, http.StatusInternalServerError).Contains(t, "ログインの情報が大きすぎて", `data-code="session_too_large"`)
	if strings.Contains(r.SetCookies(), "naas_session=") && !strings.Contains(r.SetCookies(), "naas_session=;") {
		t.Errorf("session issued: %.200s", r.SetCookies())
	}
}

func TestInstancesShowsOnlyOwn(t *testing.T) {
	e := loggedIn(t)
	r := e.c.Get("/instances").Expect(t, 200)
	r.Contains(t, "lab-tokyo", "dc-osaka", "稼働中", "構築中", "承認待ち")
	r.NotContains(t, "noc-hq", "campus-net", "old-test")
	r.Contains(t, `data-poll-url="/instances/status"`)
	j := e.c.GetJSON("/instances/status").Expect(t, 200)
	var body struct {
		Sig      string            `json:"sig"`
		Statuses map[string]string `json:"statuses"`
	}
	if err := json.Unmarshal([]byte(j.Body), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body.Statuses[othersID]; ok || body.Statuses[running] != "running" {
		t.Errorf("statuses: %v", body.Statuses)
	}
}

func TestOtherOwnersInstanceIs404(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances/"+othersID).Expect(t, 404).NotContains(t, "noc-hq")
	e.c.Get("/instances/does-not-exist").Expect(t, 404)
	r := e.c.GetJSON("/instances/" + othersID + "/status")
	if strings.Contains(r.Body, "running") {
		t.Errorf("status leaked: %s", r.Body)
	}
	tok := e.c.CSRF("/instances")
	e.c.Post("/instances/"+othersID+"/delete", url.Values{"csrf": {tok}, "confirm": {"noc-hq"}}).Expect(t, 404)
	e.c.Post("/instances/"+othersID+"/plugins", url.Values{"csrf": {tok}}).Expect(t, 404)
	e.c.Post("/instances/"+othersID+"/extend", url.Values{"csrf": {tok}}).Expect(t, 404)
	if e.f.Instance(othersID).Status != "running" {
		t.Error("other owner's instance was changed")
	}
	for _, c := range e.f.CallsTo("/v1/instances/") {
		if c.Method != http.MethodGet {
			t.Errorf("tenant was asked to change: %s", c)
		}
	}
}

func TestTokenSeparation(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances").Expect(t, 200)
	e.c.Get("/instances/new").Expect(t, 200)
	e.c.GetJSON("/api/netbox-ids/lab-osaka").Expect(t, 200)
	page := "/instances/" + running
	e.c.PostForm(page, page+"/plugins", url.Values{"plugins": {"netbox_bgp"}}).Expect(t, http.StatusSeeOther)
	page = "/instances/" + rejected
	e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"scratch"}}).Expect(t, http.StatusSeeOther)
	e.f.Mu(func() {
		for _, c := range e.f.Calls {
			if c.Caller != fakeupstream.CallerTenantUser && c.Caller != fakeupstream.CallerOIDC {
				t.Errorf("user-portal used %s: %s", c.Caller, c)
			}
			if strings.HasPrefix(c.Path, "/v1/users") || strings.HasPrefix(c.Path, "/v1/messages") {
				t.Errorf("user-portal called %s", c)
			}
			if c.Method == http.MethodGet && c.Path == "/v1/instances" && !strings.Contains(c.Query, "owner_id="+satoID) {
				t.Errorf("list without owner_id: %s?%s", c, c.Query)
			}
			if c.Method == http.MethodPut || c.Method == http.MethodDelete {
				if c.Body["actor_role"] != "user" || c.Body["actor_id"] != satoID {
					t.Errorf("%s body = %v", c, c.Body)
				}
			}
		}
	})
}

func TestInstanceStates(t *testing.T) {
	e := loggedIn(t)
	cases := []struct {
		id   string
		want []string
		not  []string
	}{
		{running, []string{"NetBox を開く", `href="https://lab-tokyo.` + tu.BaseDomain + `"`, "初期パスワード", "変更を反映する", "元に戻せません", `data-testid="expiry"`}, []string{"data-poll-url", "元の組み合わせに戻しました"}},
		{"01JINST000000000000DCOSAKA", []string{"構築しています", "数分かかります", `data-poll-url="/instances/01JINST000000000000DCOSAKA/status"`}, []string{"NetBox を開く", "順番を待っています"}},
		{"01JINST0000000000BRANCH01A", []string{"構築の順番を待っています", `<span class="mono queue-n">2</span>`, "data-poll-url", `data-queue="2"`}, nil},
		{"01JINST000000000000LABKYOT", []string{"変更の順番を待っています", `<span class="mono queue-n">1</span>`, "data-poll-url"}, nil},
		{"01JINST0000000000000TMPLAB", []string{"削除の順番を待っています", `<span class="mono queue-n">3</span>`}, nil},
		{"01JINST000000000000HOMENET", []string{"運営の承認をお待ちください", "申請を取り下げる"}, []string{"data-poll-url", "元に戻せません", `data-testid="expiry"`}},
		{"01JINST00000000000COREWNET", []string{"プラグインや MCP サーバーの変更を反映しています", `data-job="reconfigure"`, "変更中", "data-poll-url"}, []string{"削除する", "順番を待っています", "再起動"}},
		{failed, []string{"構築がうまくいきませんでした", "運営に", `data-job="provision"`, `class="track"`}, []string{"password authentication failed", "プラグインの変更"}},
		{fukuoka, []string{"プラグインや MCP サーバーの変更がうまくいかず", `data-job="reconfigure"`, "変更の受付", `data-testid="expiry"`}, []string{"構築がうまく", "netbox did not become healthy"}},
		{rejected, []string{"却下されました", "用途の記載がなかったため"}, nil},
		{"01JINST0000000000000OLDLAB", []string{"削除しています", "data-poll-url"}, []string{"確認のため", `data-testid="expiry"`}},
		{sendai, []string{"元の構成に戻しました", `data-testid="rolled-back"`}, []string{"ImproperlyConfigured"}},
		// 稼働中に last_error が残っていても、巻き戻しの記録（last_rollback_at）がなければ巻き戻しとは言わない
		{kobe, nil, []string{`data-testid="rolled-back"`}},
	}
	for _, tc := range cases {
		r := e.c.Get("/instances/"+tc.id).Expect(t, 200)
		r.Contains(t, tc.want...)
		r.NotContains(t, tc.not...)
	}
	// 失敗したジョブの種類が分からないときは、中立な文言にして段階を出さない
	e.f.Mu(func() { e.f.Instances[failed].FailedJobType = "" })
	r := e.c.Get("/instances/"+failed).Expect(t, 200)
	r.Contains(t, "構築・変更・削除のいずれかの処理がうまくいきませんでした")
	r.NotContains(t, `class="track"`, "構築がうまくいきませんでした")
	e.f.Mu(func() { e.f.Instances[failed].FailedJobType = "destroy" })
	e.c.Get("/instances/"+failed).Contains(t, "削除がうまくいきませんでした", "削除の受付")
	// 一覧にも順番待ちが出る
	e.c.Get("/instances").Contains(t, "構築の順番待ち", "変更の順番待ち", "削除の順番待ち")
}

func TestPollSigChangesWithQueuePosition(t *testing.T) {
	e := loggedIn(t)
	id := "01JINST0000000000BRANCH01A"
	sig := func() string {
		var b struct {
			Sig string `json:"sig"`
		}
		_ = json.Unmarshal([]byte(e.c.GetJSON("/instances/"+id+"/status").Body), &b)
		return b.Sig
	}
	before := sig()
	e.f.Mu(func() { e.f.Instances[id].QueuePosition = 1 })
	if after := sig(); after == before || after == "" {
		t.Errorf("sig did not change when the queue moved: %q", after)
	}
}

// jstDaysLeft は、portal と同じく日本時間の日付の差で残りの日数を数える（試験で期待する値を求める）。
func jstDaysLeft(exp, now time.Time) int {
	jst := time.FixedZone("JST", 9*60*60)
	day := func(t time.Time) time.Time {
		t = t.In(jst)
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, jst)
	}
	return int(day(exp).Sub(day(now)).Hours()+12) / 24
}

func TestExpiry(t *testing.T) {
	e := loggedIn(t)
	// 時計を止め、期待する日数はその時刻から求める（日付の境をまたいでも落ちないように）
	now := time.Now()
	e.portal.Server.Now = func() time.Time { return now }
	if n := jstDaysLeft(*e.f.Instance(nara).ExpiresAt, now); n < 1 || n > 2 {
		t.Fatalf("lab-nara の見本の残りが %d 日", n)
	}
	// 45 日先：押せない
	r := e.c.Get("/instances/"+running).Expect(t, 200)
	r.Contains(t, `data-tone=""`, fmt.Sprintf("あと %d 日", jstDaysLeft(*e.f.Instance(running).ExpiresAt, now)), "30 日延長する", "有効期限の 10 日前、", "時</strong>から延長できます", ` disabled>`,
		`data-testid="expires-at" datetime="`)
	// 8 日先：押せる・注意
	r = e.c.Get("/instances/"+kobe).Expect(t, 200)
	r.Contains(t, `data-tone="warn"`, "延長すると、有効期限が")
	r.NotContains(t, "から延長できます", ` disabled>`)
	// 2 日先：強い注意
	e.c.Get("/instances/"+nara).Expect(t, 200).Contains(t, `data-tone="bad"`, fmt.Sprintf("あと %d 日", jstDaysLeft(*e.f.Instance(nara).ExpiresAt, now)))
	// 一覧
	e.c.Get("/instances").Expect(t, 200).Contains(t, `irow-exp exp-warn`, `irow-exp exp-bad`)

	// 押せないものを偽造して送っても断られる
	before := *e.f.Instance(running).ExpiresAt
	e.c.PostForm("/instances/"+running, "/instances/"+running+"/extend", nil).Expect(t, http.StatusSeeOther)
	e.c.Get("/instances/"+running).Contains(t, `data-flash="extend_not_available"`)
	if !e.f.Instance(running).ExpiresAt.Equal(before) {
		t.Error("extended despite not extendable")
	}
	// 押せるものは延びる
	before = *e.f.Instance(kobe).ExpiresAt
	e.c.PostForm("/instances/"+kobe, "/instances/"+kobe+"/extend", nil).Expect(t, http.StatusSeeOther)
	after := *e.f.Instance(kobe).ExpiresAt
	if after.Sub(before) != 30*24*time.Hour {
		t.Errorf("extended by %v", after.Sub(before))
	}
	e.c.Get("/instances/"+kobe).Contains(t, `data-flash="extended"`, "有効期限を "+web.JPDate(after)+" まで延長しました")
	for _, c := range e.f.CallsTo("/v1/instances/" + kobe + "/extend") {
		if c.Caller != fakeupstream.CallerTenantUser || c.Body["actor_role"] != "user" {
			t.Errorf("extend call: %s %v", c, c.Body)
		}
	}
}

// 日数は portal の設定ではなく、tenant がインスタンスごとに返す値を使う。
func TestDaysComeFromTenant(t *testing.T) {
	oldBy, oldWin := fakeupstream.ExtendBy, fakeupstream.ExtendWindow
	fakeupstream.ExtendBy, fakeupstream.ExtendWindow = 14*24*time.Hour, 7*24*time.Hour
	t.Cleanup(func() { fakeupstream.ExtendBy, fakeupstream.ExtendWindow = oldBy, oldWin })
	e := loggedIn(t)
	exp := *e.f.Instance(running).ExpiresAt
	r := e.c.Get("/instances/"+running).Expect(t, 200)
	r.Contains(t, "14 日延長する", "有効期限の 7 日前、", web.JPDateHour(exp.Add(-7*24*time.Hour)), "延長は 1 回につき 14 日です")
	// 延長できる日の表示と、ボタンを押せる時刻が食い違わない：tenant の extendable_from の時刻を切り上げて出す
	e.f.Mu(func() {
		t := time.Now().Add(7*24*time.Hour + 30*time.Minute) // あと 30 分で延長できる
		e.f.Instances[running].ExpiresAt = &t
	})
	r = e.c.Get("/instances/"+running).Expect(t, 200)
	r.Contains(t, ` disabled>`, web.JPDateHour(time.Now().Add(30*time.Minute)))
	// 申請の画面とトップには日数を書かない（インスタンスごとに tenant が決める）
	e.c.Get("/instances/new").NotContains(t, "60 日", "30 日", "10 日前")
}

func TestExpiredDeletionIsExplained(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances/"+expired).Expect(t, 200).Contains(t, "有効期限（", "が切れたため、この NetBox は削除されました", "期限切れで削除")
	// 自分で消したもの（期限の前）は 404 のまま
	e.f.Mu(func() { e.f.Instances[rejected].Status, e.f.Instances[rejected].DeleteReason = "deleted", "withdrawn" })
	e.c.Get("/instances/"+rejected).Expect(t, 404)
	// 期限を過ぎてから自分で消したもの（更新日時は期限より後）も、理由が expired でなければ 404
	e.f.Mu(func() {
		in := e.f.Instances[kobe]
		past := time.Now().Add(-time.Hour)
		in.Status, in.DeleteReason, in.ExpiresAt, in.UpdatedAt = "deleted", "user", &past, time.Now()
	})
	e.c.Get("/instances/"+kobe).Expect(t, 404)
	// 他人の期限切れは 404
	e.f.Mu(func() { e.f.Instances[expired].OwnerID = fakeupstream.TanakaID })
	e.c.Get("/instances/"+expired).Expect(t, 404)
}

func TestCreateInstanceUsesUserinfo(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances/new").Expect(t, 200).Contains(t, "Topology Views", "4.2.1", "."+tu.BaseDomain)
	post := func(v url.Values) tu.Resp { return e.c.PostForm("/instances/new", "/instances/new", v) }
	post(url.Values{"netbox_id": {"Admin"}}).Expect(t, 422).Contains(t, "予約されています", `id="netbox_id-error"`)
	post(url.Values{"netbox_id": {"lab-tokyo"}}).Expect(t, 422).Contains(t, "すでに使われています")
	post(url.Values{"netbox_id": {"lab-osaka"}, "plugins": {"evil_plugin"}}).Expect(t, 422).Contains(t, "一覧にないプラグイン")

	r := post(url.Values{"netbox_id": {"Lab-Osaka"}, "plugins": {"netbox_bgp", "netbox_topology_views"}, "note": {"検証用"}})
	r.Expect(t, http.StatusSeeOther)
	var created fakeupstream.Instance
	e.f.Mu(func() {
		for _, it := range e.f.Instances {
			if it.NetboxID == "lab-osaka" {
				created = *it
			}
		}
	})
	if created.OwnerID != satoID || created.OwnerEmail != fakeupstream.DemoUserEmail || created.OwnerName != "佐藤 健" || created.Status != "pending" {
		t.Fatalf("created: %+v", created)
	}
	if strings.Join(created.Plugins, ",") != "netbox_topology_views,netbox_bgp" {
		t.Errorf("plugins = %v", created.Plugins)
	}
	e.c.Get(r.Location).Contains(t, "lab-osaka の申請を受け付けました")
	e.f.Mu(func() { e.f.Quota = 1 })
	post(url.Values{"netbox_id": {"another-one"}}).Expect(t, 422).Contains(t, "上限に達しています")
}

// MCP サーバー：申請では既定で有効（外せる）、稼働後はプラグインと同じフォームで付け外しでき、
// 有効で稼働中なら URL と接続の例を出す。
func TestMCP(t *testing.T) {
	e := loggedIn(t)
	const checked = `data-testid="mcp-option" checked`
	e.c.Get("/instances/new").Expect(t, 200).Contains(t, `name="mcp" value="on"`, checked)
	post := func(v url.Values) tu.Resp { return e.c.PostForm("/instances/new", "/instances/new", v) }
	// 入力に誤りがあって画面に戻すときは、送った選択をそのまま残す
	post(url.Values{"netbox_id": {"Admin"}}).Expect(t, 422).NotContains(t, checked)
	post(url.Values{"netbox_id": {"Admin"}, "mcp": {"on"}}).Expect(t, 422).Contains(t, checked)

	post(url.Values{"netbox_id": {"mcp-on"}, "mcp": {"on"}}).Expect(t, http.StatusSeeOther)
	post(url.Values{"netbox_id": {"mcp-off"}}).Expect(t, http.StatusSeeOther)
	e.f.Mu(func() {
		for _, it := range e.f.Instances {
			if (it.NetboxID == "mcp-on") != it.MCPEnabled && (it.NetboxID == "mcp-on" || it.NetboxID == "mcp-off") {
				t.Errorf("%s: mcp_enabled = %v", it.NetboxID, it.MCPEnabled)
			}
		}
	})

	// 有効で稼働中：URL、Claude Code の例、トークンの作り方と注意書き
	page := "/instances/" + running
	r := e.c.Get(page).Expect(t, 200)
	mcpURL := "https://lab-tokyo." + tu.BaseDomain + "/mcp"
	r.Contains(t, `data-testid="mcp-panel"`, mcpURL, "claude mcp add --transport http netbox "+mcpURL,
		`--header "Authorization: Bearer &lt;NetBox の API トークン&gt;"`, "https://lab-tokyo."+tu.BaseDomain+"/user/api-tokens/",
		"読み取り専用のトークン", "プラグインのデータ（BGP など）は読めません", "OAuth", checked)
	// 無効なもの（マイグレーション前からある行など）は案内を出さず、チェックも外れている
	r = e.c.Get("/instances/"+kobe).Expect(t, 200)
	r.NotContains(t, `data-testid="mcp-panel"`, checked)
	r.Contains(t, `name="mcp" value="on"`)
	// 承認待ちは状態だけ出す（URL はまだ使えない）
	r = e.c.Get("/instances/01JINST000000000000HOMENET").Expect(t, 200)
	r.NotContains(t, `data-testid="mcp-panel"`)
	r.Contains(t, "MCP サーバーは有効です")

	// 付け外しはプラグインの変更と同じ POST と更新ジョブ。お知らせは変えたものに合わせる
	shown := func(v url.Values) url.Values { v.Set("plugins_shown", "1"); return v }
	r = e.c.PostForm("/instances/"+kobe, "/instances/"+kobe+"/plugins", shown(url.Values{"plugins": {"netbox_inventory"}, "mcp": {"on"}})).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(kobe); got.Status != "updating" || !got.MCPEnabled || strings.Join(got.Plugins, ",") != "netbox_inventory" {
		t.Errorf("enable: %+v", got)
	}
	e.c.Get(r.Location).Contains(t, `data-flash="mcp_updated"`, "MCP サーバーの変更を受け付けました")
	r = e.c.PostForm(page, page+"/plugins", shown(url.Values{"plugins": {"netbox_bgp"}})).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(running); got.Status != "updating" || got.MCPEnabled {
		t.Errorf("disable: %+v", got)
	}
	e.c.Get(r.Location).Contains(t, `data-flash="config_updated"`)
}

// MCP サーバーだけを変えるとき、入っているプラグインは外さない（プラグインの一覧が空のとき、取れないとき）。
func TestMCPChangeKeepsPlugins(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	before := strings.Join(e.f.Instance(running).Plugins, ",")
	var catalog []fakeupstream.Plugin
	e.f.Mu(func() { catalog = e.f.Plugins })
	if before == "" {
		t.Fatal("試験の前提：プラグインが入っていること")
	}
	// 一覧が空：チェックボックスは出さず、プラグインは送らない
	e.f.Mu(func() { e.f.Plugins = nil })
	r := e.c.Get(page).Expect(t, 200)
	r.Contains(t, "選べるプラグインはいまありません", "入っているプラグインは変わりません", `name="mcp" value="on"`, "変更を反映する")
	r.NotContains(t, `name="plugins_shown"`, `name="plugins"`)
	r = e.c.PostForm(page, page+"/plugins", url.Values{}).Expect(t, http.StatusSeeOther) // MCP のチェックを外して送る
	got := e.f.Instance(running)
	if strings.Join(got.Plugins, ",") != before || got.MCPEnabled || got.Status != "updating" {
		t.Errorf("一覧が空のとき: plugins %q → %q, mcp=%v", before, strings.Join(got.Plugins, ","), got.MCPEnabled)
	}
	e.c.Get(r.Location).Contains(t, `data-flash="mcp_updated"`)
	// 画面を開いたときは一覧があり、送るまでに空になった（plugins_shown はあるがチェックなし）：それでも外さない
	e.f.Mu(func() { e.f.Instances[running].Status = "running" })
	e.c.PostForm(page, page+"/plugins", url.Values{"plugins_shown": {"1"}, "mcp": {"on"}}).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(running); strings.Join(got.Plugins, ",") != before || !got.MCPEnabled {
		t.Errorf("送るまでに一覧が空になったとき: %q mcp=%v", strings.Join(got.Plugins, ","), got.MCPEnabled)
	}

	// 一覧の取得に失敗：その旨を出し、プラグインは送らない
	e.f.Mu(func() {
		e.f.Instances[running].Status = "running"
		e.f.Plugins = catalog
		e.f.FailNext["GET /v1/plugins"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"}
	})
	r = e.c.Get(page).Expect(t, 200)
	r.Contains(t, `data-testid="plugins-unavailable"`, `name="mcp" value="on"`)
	r.NotContains(t, `name="plugins_shown"`, `name="plugins"`)
	e.c.PostForm(page, page+"/plugins", url.Values{}).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(running); strings.Join(got.Plugins, ",") != before || got.MCPEnabled {
		t.Errorf("一覧が取れないとき: %q mcp=%v", strings.Join(got.Plugins, ","), got.MCPEnabled)
	}
	// 送るときに一覧が取れなければ、何も変えずに上流のエラーにする（画面を開いたあとで一覧が取れなくなった）
	e.f.Mu(func() { e.f.Instances[running].Status = "running" })
	tok := e.c.CSRF(page)
	e.f.Mu(func() { e.f.FailNext["GET /v1/plugins"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"} })
	if code := e.c.Submit(page, page+"/plugins", url.Values{"csrf": {tok}, "plugins_shown": {"1"}, "mcp": {"on"}}).Status; code < 500 {
		t.Errorf("一覧が取れないまま送った: %d", code)
	}
	if got := e.f.Instance(running); got.Status != "running" || strings.Join(got.Plugins, ",") != before {
		t.Errorf("一覧が取れないまま変わった: %+v", got)
	}
}

func TestAvailabilityEndpoint(t *testing.T) {
	e := loggedIn(t)
	cases := map[string]string{"lab-osaka": "", "lab-tokyo": "taken", "admin": "reserved", "x": "invalid_format", "Bad_ID": "invalid_format"}
	for id, reason := range cases {
		r := e.c.GetJSON("/api/netbox-ids/"+id).Expect(t, 200)
		var body struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		}
		_ = json.Unmarshal([]byte(r.Body), &body)
		if body.Reason != reason || body.Available != (reason == "") {
			t.Errorf("%s: %+v", id, body)
		}
	}
}

func TestDeleteRequiresConfirmation(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"lab-tokyx"}}).Expect(t, 422).Contains(t, "一致しません")
	if e.f.Instance(running).Status != "running" {
		t.Fatal("deleted without confirmation")
	}
	r := e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"lab-tokyo"}})
	if r.Status != http.StatusSeeOther || r.Location != "/instances" {
		t.Fatalf("delete: %d %q", r.Status, r.Location)
	}
	if e.f.Instance(running).Status != "deleting" {
		t.Errorf("status = %s", e.f.Instance(running).Status)
	}
	page = "/instances/" + rejected
	e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"scratch"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/instances").Contains(t, "scratch の申請を取り下げました")
}

func TestChangePlugins(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.c.PostForm(page, page+"/plugins", url.Values{"plugins_shown": {"1"}, "plugins": {"netbox_floorplan"}}).Expect(t, http.StatusSeeOther)
	got := e.f.Instance(running)
	if got.Status != "updating" || strings.Join(got.Plugins, ",") != "netbox_floorplan" {
		t.Errorf("after change: %s %v", got.Status, got.Plugins)
	}
	page = "/instances/" + failed
	e.c.PostForm(page, page+"/plugins", url.Values{"plugins": {"netbox_bgp"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(page).Contains(t, "いまの状態ではこの操作はできません")
}

// 削除が終わったら、詳細の画面の取り直しは一覧へ戻す（tenant は削除済みも 200 で返す）。
func TestPollAfterDeletionRedirects(t *testing.T) {
	e := loggedIn(t)
	id := "01JINST0000000000000OLDLAB" // 削除中
	poll := func(id string) map[string]any {
		r := e.c.GetJSON("/instances/"+id+"/status").Expect(t, 200)
		var m map[string]any
		if err := json.Unmarshal([]byte(r.Body), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := poll(id); m["redirect"] != nil {
		t.Fatalf("deleting: %v", m)
	}
	e.f.Mu(func() { e.f.Instances[id].Status = "deleted" })
	if m := poll(id); m["redirect"] != "/instances" {
		t.Errorf("deleted: %v", m)
	}
	// 削除が終わった直後に画面を開き直しても 404 になる（一覧へ戻すのは上の JSON）
	e.c.Get("/instances/"+id).Expect(t, 404)
	// 期限切れの削除は、理由を見せる画面のままにする
	e.f.Mu(func() { e.f.Instances[id].DeleteReason = "expired" })
	if m := poll(id); m["redirect"] != nil || m["sig"] == "" {
		t.Errorf("expired: %v", m)
	}
	e.c.Get("/instances/"+id).Expect(t, 200).Contains(t, `data-testid="expired"`)
	// 見つからないもの、他人のものも一覧へ
	for _, other := range []string{"does-not-exist", othersID} {
		if m := poll(other); m["redirect"] != "/instances" {
			t.Errorf("%s: %v", other, m)
		}
	}
	// 期限切れで削除中のものは、その旨を出す
	e.f.Mu(func() { e.f.Instances[id].Status = "deleting" })
	e.c.Get("/instances/"+id).Contains(t, "有効期限が切れたため、削除しています")
}

// 取り直しのエラーは JSON で返し、ログインが切れたら 401 の JSON を返す（app.js は読み直す）。
func TestPollErrorsAreJSON(t *testing.T) {
	e := loggedIn(t)
	e.f.Mu(func() { e.f.FailNext["GET /v1/instances"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"} })
	r := e.c.GetJSON("/instances/status").Expect(t, http.StatusBadGateway)
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || !strings.Contains(r.Body, `"code":"unavailable"`) {
		t.Errorf("poll error: %s %s", r.Header.Get("Content-Type"), r.Body)
	}
	anon := tu.NewClient(t, e.portal.URL)
	r = anon.GetJSON("/instances/status").Expect(t, http.StatusUnauthorized)
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		t.Errorf("401: %s", r.Header.Get("Content-Type"))
	}
}

// プラグインの変更のエラーは項目のそばに出し、選んだ内容を残す。
func TestPluginChangeErrorsAreShown(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.f.Mu(func() {
		e.f.FailNext["PUT /v1/instances/:id/plugins"] = fakeupstream.FakeError{Status: 422, Code: "validation_failed",
			Fields: map[string]string{"plugins": "netbox_floorplan はこの NetBox の版では使えません"}}
	})
	r := e.c.PostForm(page, page+"/plugins", url.Values{"plugins_shown": {"1"}, "plugins": {"netbox_floorplan"}}).Expect(t, 422)
	r.Contains(t, `data-testid="plugins-error"`, "netbox_floorplan はこの NetBox の版では使えません")
	// 送った値（floorplan だけ）で描き、元の組み合わせ（topology_views、bgp）には戻さない
	r.Contains(t, `value="netbox_floorplan" checked`)
	r.NotContains(t, `value="netbox_bgp" checked`, `value="netbox_topology_views" checked`)
	// 一覧にないキー（portal の検査）も同じ場所に出す
	r = e.c.PostForm(page, page+"/plugins", url.Values{"plugins_shown": {"1"}, "plugins": {"netbox_bgp", "evil"}}).Expect(t, 422)
	r.Contains(t, `data-testid="plugins-error"`, "一覧にないプラグイン", `value="netbox_bgp" checked`)
	// 出す場所のない項目のエラーは、フォーム全体のメッセージにまとめる
	e.f.Mu(func() {
		e.f.FailNext["PUT /v1/instances/:id/plugins"] = fakeupstream.FakeError{Status: 422, Code: "validation_failed",
			Fields: map[string]string{"actor_role": "必須です"}}
	})
	r = e.c.PostForm(page, page+"/plugins", url.Values{"plugins_shown": {"1"}, "plugins": {"netbox_bgp"}}).Expect(t, 422)
	r.Contains(t, `data-testid="form-message"`, "入力内容（actor_role）：必須です")
}

// 申請の画面は、入力しない項目（userinfo から送るメールアドレスや表示名）のエラーも表示する。
func TestCreateShowsOwnerFieldErrors(t *testing.T) {
	e := loggedIn(t)
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances"] = fakeupstream.FakeError{Status: 422, Code: "validation_failed",
			Fields: map[string]string{"owner_email": "メールアドレスの形式が正しくありません", "owner_name": "200 文字以内にしてください"}}
	})
	r := e.c.PostForm("/instances/new", "/instances/new", url.Values{"netbox_id": {"lab-osaka"}, "plugins": {"netbox_bgp"}}).Expect(t, 422)
	r.Contains(t, `data-testid="form-message"`, `data-code="validation_failed"`,
		"アカウントのメールアドレス：メールアドレスの形式が正しくありません（アカウントの画面で確かめてください）",
		"アカウントの表示名：200 文字以内にしてください", `value="lab-osaka"`, `value="netbox_bgp" checked`)
}

func TestUpstreamErrors(t *testing.T) {
	e := loggedIn(t)
	e.f.Mu(func() { e.f.FailNext["GET /v1/instances"] = fakeupstream.FakeError{Status: 403, Code: "forbidden"} })
	e.c.Get("/instances").Expect(t, http.StatusForbidden).Contains(t, "この操作は許可されていません")
	e.f.Mu(func() { e.f.FailNext["GET /v1/instances"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"} })
	e.c.Get("/instances").Expect(t, http.StatusBadGateway).Contains(t, "一時的に表示できません")
}

func TestAuthDown(t *testing.T) {
	e := setupWith(t, func(o *web.Options) {
		o.OIDC = oidcrp.New(oidcrp.Config{Issuer: "http://127.0.0.1:1", ClientID: "x", ClientSecret: "y"})
	})
	e.c.Get("/").Expect(t, 200)
	e.c.Get("/login").Expect(t, http.StatusServiceUnavailable)
	e.c.Get("/readyz").Expect(t, http.StatusServiceUnavailable)
}

func TestAuthDownWhileLoggedIn(t *testing.T) {
	e := loggedIn(t)
	// userinfo に届かないときはログアウト扱いにせず、一時的なエラーにする（セッションは消さない）
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }
	e.portal.Server.OIDC = oidcrp.New(oidcrp.Config{Issuer: e.f.Issuer(), InternalURL: "http://127.0.0.1:1", ClientID: "x", ClientSecret: "y"})
	r := e.c.Get("/instances").Expect(t, http.StatusServiceUnavailable)
	if strings.Contains(r.SetCookies(), "naas_session=;") {
		t.Error("session was cleared while auth was down")
	}
}

// 登録したすべての経路を回し、例外として明示したもの以外はログインが要ることを確かめる。
func TestEveryRouteRequiresLoginByDefault(t *testing.T) {
	e := setup(t)
	tenant := api.NewTenant("http://unused.invalid", tu.Tokens.TenantUser, nil)
	routes := userportal.New(e.portal.Server, tenant).Routes()
	public := map[string]bool{
		"GET /healthz": true, "GET /readyz": true, "GET /static/": true, "GET /{$}": true, "GET /login": true,
		"GET /auth/callback": true, "GET /logout": true, "POST /logout": true,
		"GET /signup": true, "GET /account": true, "GET /forgot": true,
	}
	seen := map[string]bool{}
	for _, rt := range routes {
		seen[rt.Pattern] = true
		if rt.Public != public[rt.Pattern] {
			t.Errorf("%s: public=%v, want %v", rt.Pattern, rt.Public, public[rt.Pattern])
		}
		if rt.Public {
			continue
		}
		method, path, _ := strings.Cut(rt.Pattern, " ")
		path = strings.ReplaceAll(path, "{id}", running)
		var r tu.Resp
		if method == http.MethodPost {
			r = e.c.Post(path, url.Values{"csrf": {"x"}})
		} else {
			r = e.c.Get(path)
		}
		switch {
		case strings.HasPrefix(path, "/api/"):
			if r.Status != http.StatusUnauthorized {
				t.Errorf("%s: %d, want 401", rt.Pattern, r.Status)
			}
		case r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login"):
			t.Errorf("%s: %d %q, want a redirect to /login", rt.Pattern, r.Status, r.Location)
		}
	}
	for p := range public {
		if !seen[p] {
			t.Errorf("public route %s is not registered", p)
		}
	}
	// 再起動の経路も、上でログインなしに 303 /login になることを確かめている
	for _, p := range []string{"GET /instances/{id}/restart", "POST /instances/{id}/restart"} {
		if !seen[p] {
			t.Errorf("route %s is not registered", p)
		}
	}
	// 利用者ポータルに管理者の操作の経路はない
	for p := range seen {
		for _, admin := range []string{"/approve", "/reject", "/retry", "/repair", "/jobs", "/users", "/haas/", "/mail"} {
			if strings.Contains(p, admin) {
				t.Errorf("user portal has an admin route: %s", p)
			}
		}
	}
	if len(routes) < 20 {
		t.Errorf("routes: %d", len(routes))
	}
	for _, c := range e.f.CallLog() {
		if strings.Contains(c, "/v1/") {
			t.Errorf("tenant was called without login: %s", c)
		}
	}
}

// expire は auth でのログアウトに当たる状態を作る（佐藤さんのアクセストークンをすべて失効させる）。
// clock を進めると、userinfo の 30 秒のキャッシュも切れる。
func expire(t *testing.T, e env, advance bool) {
	t.Helper()
	e.f.RevokeTokens(satoID)
	if advance {
		later := time.Now().Add(31 * time.Second)
		e.portal.Server.Now = func() time.Time { return later }
	}
}

func TestAvailabilityAfterLogoutAtAuthIs401JSON(t *testing.T) {
	e := loggedIn(t)
	e.c.Get("/instances/new").Expect(t, 200)
	expire(t, e, true)
	r := e.c.GetJSON("/api/netbox-ids/lab-osaka").Expect(t, http.StatusUnauthorized)
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal([]byte(r.Body), &body); err != nil || body.Error.Code != "unauthenticated" {
		t.Errorf("body = %q", r.Body)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type = %q", ct)
	}
	// Accept を付けない取得でも、/api/ は JSON で返す（画面の JS が扱えるように）
	e.c.Get("/api/netbox-ids/lab-osaka").Expect(t, http.StatusUnauthorized)
}

// 申請の画面の表示と、状態を変える POST は、userinfo の覚えた結果を使わない。ほかの画面と空き確認は使う。
func TestApplicationChecksUserinfoEveryTime(t *testing.T) {
	e := loggedIn(t)
	now := time.Now()
	e.portal.Server.Now = func() time.Time { return now }
	base := callCount(e.f, "/userinfo")
	calls := func() int { return callCount(e.f, "/userinfo") - base }
	e.c.Get("/instances").Expect(t, 200)
	if got := calls(); got != 0 {
		t.Fatalf("GET /instances: %d calls", got)
	}
	e.c.Get("/instances/new").Expect(t, 200)
	if got := calls(); got != 1 {
		t.Errorf("GET /instances/new: %d calls, want 1", got)
	}
	e.c.GetJSON("/api/netbox-ids/lab-osaka").Expect(t, 200)
	if got := calls(); got != 1 {
		t.Errorf("availability used userinfo: %d calls", got)
	}
	tok := e.c.CSRF("/instances") // キャッシュを使う画面
	r := e.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "netbox_id": {"lab-osaka"}}).Expect(t, http.StatusSeeOther)
	if got := calls(); got != 2 {
		t.Errorf("POST /instances/new: %d calls, want 2", got)
	}
	e.c.Get(r.Location).Expect(t, 200)
	tok = e.c.CSRF("/instances/" + running)
	e.c.Submit("/instances/"+kobe, "/instances/"+kobe+"/extend", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	if got := calls(); got != 3 {
		t.Errorf("POST extend: %d calls, want 3", got)
	}

	// auth でログアウトした直後（キャッシュの 30 秒以内）でも、申請の画面を開いた時点で気づく
	e.c.Get("/instances").Expect(t, 200)
	expire(t, e, false)
	e.c.Get("/instances").Expect(t, 200) // 覚えた結果を使う画面は、まだ通る（今の作りのまま）
	r = e.c.Get("/instances/new").Expect(t, http.StatusSeeOther)
	if r.Location != "/login?next="+url.QueryEscape("/instances/new") {
		t.Errorf("location = %q", r.Location)
	}
}

func TestExpiredApplicationKeepsInput(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	expire(t, e, false) // POST はキャッシュを使わないので、時計を進めなくても気づく
	note := "検証用です。<b>太字</b> & \"引用\"\n2 行目"
	form := url.Values{"csrf": {tok}, "netbox_id": {"lab-osaka"}, "plugins": {"netbox_bgp", "netbox_topology_views"}, "mcp": {"on"}, "note": {note}}
	r := e.c.Submit("/instances/new", "/instances/new", form).Expect(t, http.StatusSeeOther)
	if r.Location != "/login?next="+url.QueryEscape("/instances/new") {
		t.Fatalf("location = %q", r.Location)
	}
	sc := r.SetCookies()
	for _, want := range []string{"naas_session=;", "naas_draft=", "naas_flash=session_expired_draft"} {
		if !strings.Contains(sc, want) {
			t.Errorf("Set-Cookie lacks %q: %s", want, sc)
		}
	}
	// 預かった入力は暗号化してあり、Cookie から読めない
	if d := e.c.Cookie("naas_draft"); d == "" || strings.Contains(d, "lab-osaka") {
		t.Errorf("draft cookie = %q", d)
	}
	e.f.Mu(func() {
		for _, it := range e.f.Instances {
			if it.NetboxID == "lab-osaka" {
				t.Error("instance was created while logged out")
			}
		}
	})

	// ログインし直すと申請の画面に戻り、入力とお知らせが出る
	if r := e.c.Login(satoID, "/instances/new"); r.Status != http.StatusSeeOther || r.Location != "/instances/new" {
		t.Fatalf("login: %d %q", r.Status, r.Location)
	}
	r = e.c.Get("/instances/new").Expect(t, 200)
	r.Contains(t, `data-flash="session_expired_draft"`, "ログインが切れていたため、申請は行われていません",
		`value="lab-osaka"`, `value="netbox_bgp" checked`, `value="netbox_topology_views" checked`, `data-testid="mcp-option" checked`,
		"検証用です。&lt;b&gt;太字&lt;/b&gt; &amp; &#34;引用&#34;\n2 行目")
	r.NotContains(t, "<b>太字</b>", `data-testid="form-message"`)
	if !strings.Contains(r.SetCookies(), "naas_draft=;") {
		t.Errorf("draft was not cleared: %s", r.SetCookies())
	}
	// 一度だけ戻す
	r = e.c.Get("/instances/new").Expect(t, 200)
	r.NotContains(t, `value="lab-osaka"`, `data-testid="flash"`)

	// 戻した入力のまま送ると申請できる
	tok = e.c.CSRF("/instances/new")
	form.Set("csrf", tok)
	r = e.c.Submit("/instances/new", "/instances/new", form).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "lab-osaka の申請を受け付けました")
}

func TestExpiredApplicationDraftLimits(t *testing.T) {
	// 500 文字の日本語は預かれる
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	expire(t, e, false)
	long := strings.Repeat("あ", 500)
	r := e.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "netbox_id": {"lab-osaka"}, "note": {long + "超過分"}})
	if !strings.Contains(r.SetCookies(), "naas_flash=session_expired_draft") {
		t.Fatalf("draft not saved: %s", r.SetCookies())
	}
	e.c.Login(satoID, "/instances/new")
	r = e.c.Get("/instances/new").Expect(t, 200)
	r.Contains(t, ">"+long+"</textarea>")
	r.NotContains(t, "超過分")

	// Cookie に入らない大きさなら預からず、お知らせだけを出す
	e = loggedIn(t)
	tok = e.c.CSRF("/instances/new")
	expire(t, e, false)
	r = e.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "netbox_id": {"lab-osaka"}, "note": {strings.Repeat("<", 500)}})
	sc := r.SetCookies()
	if strings.Contains(sc, "naas_draft=") || !strings.Contains(sc, "naas_flash=session_expired;") {
		t.Errorf("Set-Cookie: %s", sc)
	}
	e.c.Login(satoID, "/instances/new")
	e.c.Get("/instances/new").Expect(t, 200).Contains(t, `data-flash="session_expired"`, "ログインが切れていたため、操作は行われていません")
}

func TestExpiredDraftFromOtherSiteIsNotKept(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	expire(t, e, false)
	req, _ := http.NewRequest(http.MethodPost, e.portal.URL+"/instances/new",
		strings.NewReader(url.Values{"csrf": {tok}, "netbox_id": {"evil-id"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	res, err := e.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	sc := strings.Join(res.Header.Values("Set-Cookie"), "\n")
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login" || strings.Contains(sc, "naas_draft=") || strings.Contains(sc, "naas_flash=") {
		t.Errorf("cross-site post: %d %q %s", res.StatusCode, res.Header.Get("Location"), sc)
	}
	// 古い（10 分を過ぎた）預かりは戻さない
	e2 := loggedIn(t)
	tok = e2.c.CSRF("/instances/new")
	expire(t, e2, false)
	e2.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "netbox_id": {"lab-osaka"}}).Expect(t, http.StatusSeeOther)
	e2.c.Login(satoID, "/instances/new")
	later := time.Now().Add(11 * time.Minute)
	e2.portal.Server.Now = func() time.Time { return later }
	e2.c.Get("/instances/new").Expect(t, 200).NotContains(t, `value="lab-osaka"`)
}

// 申請以外の状態を変える POST も、ログインが切れていたら操作せず、ログインし直したあとの元の画面でお知らせを出す。
func TestExpiredPostsShowNoticeAfterLogin(t *testing.T) {
	e := loggedIn(t)
	cases := []struct {
		name, page, path string
		form             url.Values
	}{
		{"plugins", "/instances/" + running, "/instances/" + running + "/plugins", url.Values{"plugins": {"netbox_bgp"}}},
		{"extend", "/instances/" + kobe, "/instances/" + kobe + "/extend", url.Values{}},
		{"delete", "/instances/" + running, "/instances/" + running + "/delete", url.Values{"confirm": {"lab-tokyo"}}},
	}
	for _, c := range cases {
		before := e.f.Instance(strings.Split(c.page, "/")[2])
		c.form.Set("csrf", e.c.CSRF(c.page))
		expire(t, e, false)
		r := e.c.Submit(c.page, c.path, c.form).Expect(t, http.StatusSeeOther)
		if r.Location != "/login?next="+url.QueryEscape(c.page) {
			t.Errorf("%s: location = %q", c.name, r.Location)
		}
		if strings.Contains(r.SetCookies(), "naas_draft=") {
			t.Errorf("%s: draft saved: %s", c.name, r.SetCookies())
		}
		after := e.f.Instance(before.ID)
		if after.Status != before.Status || strings.Join(after.Plugins, ",") != strings.Join(before.Plugins, ",") ||
			!after.ExpiresAt.Equal(*before.ExpiresAt) {
			t.Errorf("%s: instance changed while logged out: %+v", c.name, after)
		}
		if r := e.c.Login(satoID, c.page); r.Location != c.page {
			t.Errorf("%s: after login: %q", c.name, r.Location)
		}
		e.c.Get(c.page).Expect(t, 200).Contains(t, `data-flash="session_expired"`,
			"ログインが切れていたため、操作は行われていません。もう一度お試しください")
	}
}
