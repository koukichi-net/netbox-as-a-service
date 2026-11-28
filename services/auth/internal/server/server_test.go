package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/password"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/validate"
)

// DB を使わずに確かめられる部分（認証、ルーティング、画面、CSRF、ヘッダー、入力の検査）のテスト。

const unitIssuer = "https://id.example.com"

func unitClients(t *testing.T) *clients.Registry {
	t.Helper()
	src := `clients:
  - id: app
    name: テストのアプリ
    secret_file: /s
    redirect_uris: ["https://app.example.com/cb"]
    post_logout_redirect_uris: ["https://app.example.com/bye"]
`
	r, err := clients.Parse([]byte(src), "/", func(string) ([]byte, error) { return []byte(strings.Repeat("s", 40)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var unitKeys *oidcop.KeySet

func unitKeyring(t *testing.T) *crypt.Keyring {
	t.Helper()
	k, err := crypt.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newUnitServer(t *testing.T, secure bool) *Server {
	return newUnitServerWith(t, secure, nil)
}

// newUnitServerWith は DB を使わないサーバーを作る。回数の上限は DB を使うので、既定では数えない。
func newUnitServerWith(t *testing.T, secure bool, edit func(*Options)) *Server {
	t.Helper()
	if unitKeys == nil {
		k, err := oidcop.NewMemoryKeySet("unit-key")
		if err != nil {
			t.Fatal(err)
		}
		unitKeys = k
	}
	o := Options{
		Store:            store.New(nil),
		Hasher:           password.NewHasher(password.Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}, 1),
		Clients:          unitClients(t),
		Keys:             unitKeys,
		AdminAPIToken:    "test-token",
		Issuer:           unitIssuer + "/",
		BrandName:        "テスト ID",
		DefaultReturnURL: "https://portal.example.com/",
		CookieSecure:     secure,
		Keyring:          unitKeyring(t),
		RateLimits:       config.RateLimits{Window: time.Minute},
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if edit != nil {
		edit(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func do(t *testing.T, h http.Handler, method, path, auth, body string) (*httptest.ResponseRecorder, errorBody) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var eb errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	return rec, eb
}

func TestNewRejectsBadOptions(t *testing.T) {
	base := Options{Clients: unitClients(t), Keyring: unitKeyring(t), Issuer: unitIssuer}
	o := base
	o.Keyring = nil
	if _, err := New(o); err == nil {
		t.Error("Keyring がなければエラーのはず")
	}
	o = base
	o.Issuer = "id.example.com"
	if _, err := New(o); err == nil {
		t.Error("不正な issuer はエラーのはず")
	}
}

func TestHealthzNoAuth(t *testing.T) {
	s := newUnitServer(t, false)
	for name, h := range map[string]http.Handler{"public": s.Handler(), "admin": s.AdminHandler()} {
		if rec, _ := do(t, h, "GET", "/healthz", "", ""); rec.Code != 200 {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
}

// 管理 API と /readyz は内部網向けの待ち受けにだけ載せる。
func TestPublicListenerHasNoAdminAPI(t *testing.T) {
	s := newUnitServer(t, false)
	pub := s.Handler()
	for _, c := range []struct{ m, p string }{
		{"GET", "/v1/users"}, {"GET", "/v1/users/x"}, {"PATCH", "/v1/users/x"}, {"PUT", "/v1/users/x/groups"}, {"GET", "/readyz"},
	} {
		rec, eb := do(t, pub, c.m, c.p, "Bearer test-token", "{}")
		if rec.Code != 404 {
			t.Errorf("公開側の %s %s: %d %q", c.m, c.p, rec.Code, eb.Error.Code)
		}
		if strings.HasPrefix(c.p, "/v1/") && eb.Error.Code != "not_found" {
			t.Errorf("公開側の %s %s は JSON の 404: %q", c.m, c.p, eb.Error.Code)
		}
	}
	adm := s.AdminHandler()
	for _, p := range []string{"/login", "/authorize", "/.well-known/openid-configuration", "/oauth/token", "/userinfo"} {
		if rec, eb := do(t, adm, "GET", p, "", ""); rec.Code != 404 || eb.Error.Code != "not_found" {
			t.Errorf("管理側の %s: %d %q", p, rec.Code, eb.Error.Code)
		}
	}
}

func TestAdminAuthRequired(t *testing.T) {
	h := newUnitServer(t, false).AdminHandler()
	for _, path := range []string{"/v1/users", "/v1/users/x"} {
		for _, auth := range []string{"", "Bearer wrong", "test-token", "Basic dGVzdA==", "Bearer test-token "} {
			rec, eb := do(t, h, "GET", path, auth, "")
			if rec.Code != 401 || eb.Error.Code != "unauthorized" || rec.Header().Get("WWW-Authenticate") == "" {
				t.Errorf("%s auth=%q: status %d code %q", path, auth, rec.Code, eb.Error.Code)
			}
		}
	}
	for _, m := range []string{"PATCH", "PUT"} {
		path := "/v1/users/x"
		if m == "PUT" {
			path += "/groups"
		}
		if rec, _ := do(t, h, m, path, "", "{}"); rec.Code != 401 {
			t.Errorf("%s %s: %d", m, path, rec.Code)
		}
	}
}

func TestRemovedAPIsAreGone(t *testing.T) {
	h := newUnitServer(t, false).AdminHandler()
	for _, c := range []struct{ m, p string }{
		{"POST", "/v1/users"}, {"POST", "/v1/sessions"}, {"GET", "/v1/sessions/abc"}, {"POST", "/v1/password-resets"},
		{"POST", "/v1/users/verify"}, {"POST", "/v1/users/x/password"},
	} {
		rec, eb := do(t, h, c.m, c.p, "Bearer test-token", "{}")
		if rec.Code != 404 && rec.Code != 405 {
			t.Errorf("%s %s は廃止したはず: %d %q", c.m, c.p, rec.Code, eb.Error.Code)
		}
	}
}

func TestAdminNotFoundAndMethodNotAllowedAreJSON(t *testing.T) {
	h := newUnitServer(t, false).AdminHandler()
	rec, eb := do(t, h, "GET", "/v1/nothing", "Bearer test-token", "")
	if rec.Code != 404 || eb.Error.Code != "not_found" {
		t.Errorf("404: %d %q", rec.Code, eb.Error.Code)
	}
	rec, eb = do(t, h, "DELETE", "/v1/users", "Bearer test-token", "")
	if rec.Code != 405 || eb.Error.Code != "method_not_allowed" || rec.Header().Get("Allow") == "" {
		t.Errorf("405: %d %q allow=%q", rec.Code, eb.Error.Code, rec.Header().Get("Allow"))
	}
}

func TestAdminInputValidation(t *testing.T) {
	h := newUnitServer(t, false).AdminHandler()
	for _, body := range []string{"", "{", "[]", `{"disabled":"yes"}`, `{} {}`} {
		rec, eb := do(t, h, "PATCH", "/v1/users/x", "Bearer test-token", body)
		if rec.Code != 400 || eb.Error.Code != "invalid_json" {
			t.Errorf("body=%q: %d %q", body, rec.Code, eb.Error.Code)
		}
	}
	big := `{"groups":["` + strings.Repeat("a", maxBodyBytes) + `"]}`
	if rec, eb := do(t, h, "PUT", "/v1/users/x/groups", "Bearer test-token", big); rec.Code != 413 || eb.Error.Code != "request_too_large" {
		t.Errorf("big: %d %q", rec.Code, eb.Error.Code)
	}
	if rec, eb := do(t, h, "PATCH", "/v1/users/x", "Bearer test-token", `{}`); rec.Code != 422 || eb.Error.Fields["disabled"] == "" {
		t.Errorf("disabled なし: %d %+v", rec.Code, eb)
	}
	for _, body := range []string{`{}`, `{"groups":["Admins"]}`, `{"groups":[""]}`, `{"groups":["a b"]}`} {
		if rec, eb := do(t, h, "PUT", "/v1/users/x/groups", "Bearer test-token", body); rec.Code != 422 || eb.Error.Fields["groups"] == "" {
			t.Errorf("%s: %d %+v", body, rec.Code, eb)
		}
	}
	many := make([]string, maxGroups+1)
	for i := range many {
		many[i] = "g" + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	b, _ := json.Marshal(map[string]any{"groups": many})
	if rec, _ := do(t, h, "PUT", "/v1/users/x/groups", "Bearer test-token", string(b)); rec.Code != 422 {
		t.Errorf("多すぎるグループ: %d", rec.Code)
	}
	for _, q := range []string{"group=Bad%20Name", "page=0", "per_page=x", "q=" + strings.Repeat("a", 255)} {
		if rec, _ := do(t, h, "GET", "/v1/users?"+q, "Bearer test-token", ""); rec.Code != 422 {
			t.Errorf("%s: %d", q, rec.Code)
		}
	}
}

func TestPagesRenderWithSecurityHeaders(t *testing.T) {
	h := newUnitServer(t, false).Handler()
	for _, path := range []string{"/login", "/signup", "/forgot", "/verify/resend", "/logged-out"} {
		rec, _ := do(t, h, "GET", path, "", "")
		if rec.Code != 200 {
			t.Errorf("%s: %d", path, rec.Code)
			continue
		}
		hd := rec.Header()
		if !strings.HasPrefix(hd.Get("Content-Type"), "text/html") {
			t.Errorf("%s: content-type %q", path, hd.Get("Content-Type"))
		}
		csp := hd.Get("Content-Security-Policy")
		// 認可要求のない画面の form-action は 'self' だけ。直接開いたログインだけは、ログイン後に転送される
		// 既定の戻り先（DefaultReturnURL）を足す。登録済みのクライアント（app.example.com）は載せない
		formAction := "form-action 'self';"
		if path == "/login" {
			formAction = "form-action 'self' https://portal.example.com;"
		}
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", formAction} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP に %q がありません: %s", path, want, csp)
			}
		}
		if strings.Contains(csp, "app.example.com") || strings.Contains(rec.Body.String(), "app.example.com") {
			t.Errorf("%s: 登録済みのクライアントのオリジンが見えています: %s", path, csp)
		}
		if hd.Get("X-Frame-Options") != "DENY" || hd.Get("X-Content-Type-Options") != "nosniff" ||
			hd.Get("Referrer-Policy") != "same-origin" || hd.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: ヘッダー %v", path, hd)
		}
		if hd.Get("Strict-Transport-Security") == "" {
			t.Errorf("%s: https の issuer なら HSTS を付けるはず", path)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "テスト ID") || !strings.Contains(body, `name="csrf"`) && path != "/logged-out" {
			t.Errorf("%s: ブランド名か CSRF がありません", path)
		}
		if strings.Contains(body, "<script>") || strings.Contains(body, "style=") {
			t.Errorf("%s: インラインのスクリプトかスタイルがあります", path)
		}
	}
}

func TestLoginPageHasPasskeyAndConditionalUI(t *testing.T) {
	rec, _ := do(t, newUnitServer(t, false).Handler(), "GET", "/login", "", "")
	body := rec.Body.String()
	for _, want := range []string{`autocomplete="username webauthn"`, `data-passkey-login`, `パスキーでログイン`, `/forgot`, `/signup`} {
		if !strings.Contains(body, want) {
			t.Errorf("ログイン画面に %q がありません", want)
		}
	}
}

func TestUnknownPageIsHTML404(t *testing.T) {
	h := newUnitServer(t, false).Handler()
	rec, _ := do(t, h, "GET", "/nothing/here", "", "")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "ページが見つかりません") {
		t.Errorf("404: %d", rec.Code)
	}
	rec, _ = do(t, h, "DELETE", "/login", "", "")
	if rec.Code != 405 || rec.Header().Get("Allow") == "" {
		t.Errorf("405: %d", rec.Code)
	}
	for _, p := range []string{"/oauth/introspect", "/device_authorization", "/ready"} {
		if rec, _ := do(t, h, "POST", p, "", ""); rec.Code != 404 && rec.Code != 405 {
			t.Errorf("%s は提供しないはず: %d", p, rec.Code)
		}
	}
}

func formRequest(path string, v url.Values, cookies ...*http.Cookie) *http.Request {
	req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return req
}

func TestCSRFRequired(t *testing.T) {
	s := newUnitServer(t, false)
	h := s.Handler()
	// CSRF の Cookie とトークンを得る
	rec, _ := do(t, h, "GET", "/signup", "", "")
	var csrfCookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "iid_csrf" {
			csrfCookie = c
		}
	}
	if csrfCookie == nil || !csrfCookie.HttpOnly || csrfCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("CSRF の Cookie: %+v", csrfCookie)
	}
	token := s.csrfMAC(csrfCookie.Value)

	cases := []struct {
		name   string
		req    *http.Request
		status int
	}{
		{"トークンなし", formRequest("/login", url.Values{"email": {"a@example.com"}}, csrfCookie), 403},
		{"Cookie なし", formRequest("/login", url.Values{"csrf": {token}}), 403},
		{"違うトークン", formRequest("/login", url.Values{"csrf": {"x" + token}}, csrfCookie), 403},
	}
	other := formRequest("/login", url.Values{"csrf": {token}}, csrfCookie)
	other.Header.Set("Origin", "https://evil.example")
	cases = append(cases, struct {
		name   string
		req    *http.Request
		status int
	}{"別のオリジン", other, 403})
	cross := formRequest("/login", url.Values{"csrf": {token}}, csrfCookie)
	cross.Header.Set("Sec-Fetch-Site", "cross-site")
	cases = append(cases, struct {
		name   string
		req    *http.Request
		status int
	}{"cross-site", cross, 403})
	// 正しいトークンなら入力の検査まで進む（空のフォームは 422）
	cases = append(cases, struct {
		name   string
		req    *http.Request
		status int
	}{"正しいトークン", formRequest("/login", url.Values{"csrf": {token}}, csrfCookie), 422})
	for _, c := range cases {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, c.req)
		if rr.Code != c.status {
			t.Errorf("%s: %d（期待 %d）", c.name, rr.Code, c.status)
		}
	}
}

func TestJSONAPIGuards(t *testing.T) {
	s := newUnitServer(t, false)
	h := s.Handler()
	req := httptest.NewRequest("POST", "/passkeys/login/begin", strings.NewReader("{}"))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 415 {
		t.Errorf("Content-Type なし: %d", rr.Code)
	}
	req = httptest.NewRequest("POST", "/passkeys/login/begin", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	var eb errorBody
	_ = json.Unmarshal(rr.Body.Bytes(), &eb)
	if rr.Code != 403 || eb.Error.Code != "csrf_failed" {
		t.Errorf("CSRF なし: %d %q", rr.Code, eb.Error.Code)
	}
}

func TestSecureCookieNames(t *testing.T) {
	s := newUnitServer(t, true)
	rec, _ := do(t, s.Handler(), "GET", "/login", "", "")
	found := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == "__Host-iid_csrf" {
			found = true
			if !c.Secure || c.Path != "/" || c.Domain != "" {
				t.Errorf("__Host- の Cookie の属性: %+v", c)
			}
		}
	}
	if !found {
		t.Error("__Host-iid_csrf がありません")
	}
}

func TestDiscovery(t *testing.T) {
	rec, _ := do(t, newUnitServer(t, false).Handler(), "GET", "/.well-known/openid-configuration", "", "")
	if rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	str := func(k string) string { v, _ := d[k].(string); return v }
	list := func(k string) string {
		a, _ := d[k].([]any)
		var out []string
		for _, v := range a {
			out = append(out, v.(string))
		}
		return strings.Join(out, " ")
	}
	checks := map[string]string{
		"issuer":                 unitIssuer,
		"authorization_endpoint": unitIssuer + "/authorize",
		"token_endpoint":         unitIssuer + "/oauth/token",
		"userinfo_endpoint":      unitIssuer + "/userinfo",
		"jwks_uri":               unitIssuer + "/keys",
		"end_session_endpoint":   unitIssuer + "/end_session",
		"revocation_endpoint":    unitIssuer + "/revoke",
	}
	for k, want := range checks {
		if str(k) != want {
			t.Errorf("%s: %q（期待 %q）", k, str(k), want)
		}
	}
	for k, want := range map[string]string{
		"scopes_supported":                      "openid profile email groups",
		"response_types_supported":              "code",
		"grant_types_supported":                 "authorization_code",
		"code_challenge_methods_supported":      "S256",
		"id_token_signing_alg_values_supported": "RS256",
	} {
		if list(k) != want {
			t.Errorf("%s: %q（期待 %q）", k, list(k), want)
		}
	}
	if !strings.Contains(list("claims_supported"), "groups") || !strings.Contains(list("token_endpoint_auth_methods_supported"), "client_secret_basic") {
		t.Errorf("claims / auth methods: %v", d)
	}
	for _, m := range strings.Fields(list("token_endpoint_auth_methods_supported")) {
		if m == "none" {
			t.Errorf("機密クライアントだけなので none は載せない: %v", d["token_endpoint_auth_methods_supported"])
		}
	}
	if list("response_modes_supported") != "query" {
		t.Errorf("response_modes_supported: %v", d["response_modes_supported"])
	}
	for _, k := range []string{"introspection_endpoint", "device_authorization_endpoint", "check_session_iframe"} {
		if _, ok := d[k]; ok {
			t.Errorf("%s は出さないはず", k)
		}
	}
}

func TestKeys(t *testing.T) {
	rec, _ := do(t, newUnitServer(t, false).Handler(), "GET", "/keys", "", "")
	var ks struct {
		Keys []map[string]any `json:"keys"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &ks) != nil || len(ks.Keys) != 1 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	k := ks.Keys[0]
	if k["kid"] != "unit-key" || k["alg"] != "RS256" || k["use"] != "sig" || k["kty"] != "RSA" || k["d"] != nil {
		t.Errorf("鍵: %v", k)
	}
}

func TestAuthorizeErrorsShownOnPage(t *testing.T) {
	h := newUnitServer(t, false).Handler()
	cases := map[string]string{
		"/authorize?client_id=nope&redirect_uri=https://app.example.com/cb&response_type=code&scope=openid":                        "unknown_client",
		"/authorize?client_id=app&redirect_uri=https://evil.example/cb&response_type=code&scope=openid":                            "redirect_uri_mismatch",
		"/authorize?response_type=code&scope=openid":                                                                               "invalid_request",
		"/authorize?client_id=app&response_type=code&scope=openid":                                                                 "invalid_request",
		"/authorize?client_id=app&redirect_uri=https://app.example.com/cb&response_type=code&scope=openid&response_mode=form_post": "unsupported_response_mode",
		"/authorize?client_id=app&redirect_uri=https://app.example.com/cb&response_type=code&scope=openid&response_mode=fragment":  "unsupported_response_mode",
	}
	for path, code := range cases {
		rec, _ := do(t, h, "GET", path, "", "")
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `data-code="`+code+`"`) {
			t.Errorf("%s: %d（期待 400 %s）", path, rec.Code, code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Errorf("%s: 利用側に戻してはいけない: %s", path, loc)
		}
	}
}

func TestUserinfoRejectsMissingOrBadToken(t *testing.T) {
	h := newUnitServer(t, false).Handler()
	for _, auth := range []string{"", "Bearer ", "Bearer not-a-token", "Basic abc"} {
		rec, _ := do(t, h, "GET", "/userinfo", auth, "")
		if rec.Code != 401 || !strings.HasPrefix(rec.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("auth=%q: %d %q", auth, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	}
	if rec, _ := do(t, h, "DELETE", "/userinfo", "", ""); rec.Code != 405 {
		t.Errorf("DELETE: %d", rec.Code)
	}
}

func TestStaticAssets(t *testing.T) {
	s := newUnitServer(t, false)
	h := s.Handler()
	rec, _ := do(t, h, "GET", "/static/css/app.css?v="+s.ui.assetV, "", "")
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("css: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	for _, p := range []string{"/static/js/app.js", "/static/icon.svg", "/static/fonts/ibm-plex-mono-latin-400-normal.woff2"} {
		if rec, _ := do(t, h, "GET", p, "", ""); rec.Code != 200 {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if rec, _ := do(t, h, "GET", "/static/css/", "", ""); rec.Code != 404 {
		t.Errorf("ディレクトリの一覧は出さないはず: %d", rec.Code)
	}
}

func TestAllTemplatesParsed(t *testing.T) {
	s := newUnitServer(t, false)
	for _, name := range []string{"login", "signup", "resend", "forgot", "reset", "account", "reauth", "logout", "forbidden", "message"} {
		if _, ok := s.ui.pages[name]; !ok {
			t.Errorf("テンプレート %s がありません", name)
		}
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                  "/fb",
		"/account":          "/account",
		"/account#passkeys": "/account#passkeys",
		"/login?ar=X":       "/login?ar=X",
		"//evil.example":    "/fb",
		"/\\evil.example":   "/fb",
		"https://evil":      "/fb",
		"account":           "/fb",
		"/a\nb":             "/fb",
	}
	for in, want := range cases {
		if got := safeNext(in, "/fb"); got != want {
			t.Errorf("%q: %q（期待 %q）", in, got, want)
		}
	}
}

func TestPostLogoutTarget(t *testing.T) {
	s := newUnitServer(t, false)
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"https://app.example.com/bye", "https://app.example.com/bye", true},
		{"https://app.example.com/bye?state=abc", "https://app.example.com/bye?state=abc", true},
		{unitIssuer + "/logged-out", "/logged-out", true},
		{"https://app.example.com/other", "", false},
		{"https://evil.example/bye", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := s.postLogoutTarget(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: %q %v", c.in, got, ok)
		}
	}
}

func TestDefaultPasskeyName(t *testing.T) {
	icloud := []byte{0xfb, 0xfc, 0x30, 0x07, 0x15, 0x4e, 0x4e, 0xcc, 0x8c, 0x0b, 0x6e, 0x02, 0x05, 0x57, 0xd7, 0xbd}
	zero := make([]byte, 16)
	cases := []struct {
		aaguid []byte
		ua     string
		want   string
	}{
		{icloud, "", "iCloud キーチェーン"},
		{zero, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36", "Chrome（Mac）"},
		{zero, "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/140.0 Safari/537.36 Edg/140.0", "Edge（Windows）"},
		{zero, "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Version/18.0 Mobile Safari/604.1", "Safari（iOS）"},
		{zero, "curl/8", "パスキー"},
	}
	for _, c := range cases {
		if got := defaultPasskeyName(c.aaguid, c.ua); got != c.want {
			t.Errorf("%q: %q（期待 %q）", c.ua, got, c.want)
		}
	}
	rows := []store.Passkey{{Name: "Chrome（Mac）"}, {Name: "Chrome（Mac） 2"}}
	if got := uniqueName("Chrome（Mac）", rows); got != "Chrome（Mac） 3" {
		t.Errorf("uniqueName: %q", got)
	}
	if got := uniqueName("別", rows); got != "別" {
		t.Errorf("uniqueName: %q", got)
	}
}

func TestNormalizePasskeyName(t *testing.T) {
	if n, m := normalizePasskeyName("  仕事の Mac  "); n != "仕事の Mac" || m != "" {
		t.Errorf("%q %q", n, m)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("あ", 65), "a\tb"} {
		if _, m := normalizePasskeyName(bad); m == "" {
			t.Errorf("%q はエラーのはず", bad)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("あいう", 7); got != "あい" {
		t.Errorf("文字の途中で切らないはず: %q", got)
	}
	if got := truncate("abc", 5); got != "abc" {
		t.Errorf("got %q", got)
	}
}

func TestClientIP(t *testing.T) {
	// TRUSTED_PROXIES が空なら X-Forwarded-For は見ない
	plain := newUnitServer(t, false)
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	r.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.9")
	if got := plain.clientIP(r); got != "10.0.0.5" {
		t.Errorf("信頼するプロキシーがなければ接続元: %q", got)
	}

	s := newUnitServerWith(t, false, func(o *Options) {
		o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("198.18.18.0/24")}
	})
	cases := []struct {
		remote string
		xff    []string
		want   string
	}{
		{"10.0.0.5:1234", nil, "10.0.0.5"},
		{"10.0.0.5:1234", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},
		// 信頼するプロキシーを右端から飛ばす
		{"10.0.0.5:1234", []string{"1.1.1.1, 203.0.113.9, 198.18.18.7"}, "203.0.113.9"},
		// 複数の行に分かれていても順に読む
		{"10.0.0.5:1234", []string{"6.6.6.6", "203.0.113.9"}, "203.0.113.9"},
		// 信頼しない接続元の X-Forwarded-For は偽装できるので見ない
		{"192.0.2.1:1234", []string{"203.0.113.9"}, "192.0.2.1"},
		{"10.0.0.5:1234", []string{"garbage"}, "10.0.0.5"},
		{"[::ffff:10.0.0.5]:1234", []string{"2001:db8::1"}, "2001:db8::1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := s.clientIP(r); got != c.want {
			t.Errorf("%s %v: %q（期待 %q）", c.remote, c.xff, got, c.want)
		}
	}
}

func TestRateKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9":          "203.0.113.9",
		"2001:db8:1:2:3:4:5:6": "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1": "2001:db8:1:2::/64",
		"::ffff:203.0.113.9":   "::ffff:203.0.113.9",
		"not-an-ip":            "not-an-ip",
	} {
		if got := rateKey(in); got != want {
			t.Errorf("%q: %q（期待 %q）", in, got, want)
		}
	}
}

func TestRemovedPasskeysLabel(t *testing.T) {
	if got := removedPasskeysLabel([]string{"仕事の Mac"}); got != "仕事の Mac（パスワードの再設定による削除）" {
		t.Errorf("1 個: %q", got)
	}
	if got := removedPasskeysLabel([]string{"A", "B"}); got != "A、B（パスワードの再設定により 2 個すべて削除）" {
		t.Errorf("2 個: %q", got)
	}
	long := []string{strings.Repeat("あ", 60), strings.Repeat("い", 60)}
	if got := removedPasskeysLabel(long); got != "登録済みのパスキー 2 個すべて（パスワードの再設定による削除）" {
		t.Errorf("長い: %q", got)
	}
}

func TestSalutation(t *testing.T) {
	now := time.Now()
	if got := salutation(store.User{DisplayName: "悪意のある文面"}); got != genericSalutation {
		t.Errorf("確認前は表示名を使わない: %q", got)
	}
	if got := salutation(store.User{DisplayName: "山田", EmailVerifiedAt: &now}); got != "山田" {
		t.Errorf("確認済みなら表示名: %q", got)
	}
}

func TestParsePaging(t *testing.T) {
	cases := []struct {
		q           string
		page, per   int
		wantErrKeys []string
	}{
		{"", 1, 50, nil},
		{"page=3&per_page=10", 3, 10, nil},
		{"per_page=1000", 1, 200, nil},
		{"page=0&per_page=x", 1, 50, []string{"page", "per_page"}},
	}
	for _, c := range cases {
		v, _ := url.ParseQuery(c.q)
		errs := validate.Errors{}
		p, pp := parsePaging(v, errs)
		if p != c.page || pp != c.per || len(errs) != len(c.wantErrKeys) {
			t.Errorf("%q: got %d %d %v", c.q, p, pp, errs)
		}
	}
}

func TestSealedCookie(t *testing.T) {
	s := newUnitServer(t, false)
	v := s.seal("reset", "abc")
	if got, ok := s.unseal("reset", v); !ok || got != "abc" {
		t.Fatalf("%q %v", got, ok)
	}
	for _, bad := range []string{"", "abc", v + "x", "YWJk." + strings.SplitN(v, ".", 2)[1], strings.SplitN(v, ".", 2)[0] + ".AAAA"} {
		if _, ok := s.unseal("reset", bad); ok {
			t.Errorf("%q は弾くはず", bad)
		}
	}
	if _, ok := s.unseal("verify", v); ok {
		t.Error("用途が違えば弾くはず")
	}
}

func TestRenderTooManyRequests(t *testing.T) {
	s := newUnitServer(t, false)
	rec := httptest.NewRecorder()
	s.tooManyRequests(rec, httptest.NewRequest("POST", "/signup", nil), 90*time.Second)
	if rec.Code != 429 || rec.Header().Get("Retry-After") != "91" || !strings.Contains(rec.Body.String(), `data-code="too_many_requests"`) ||
		!strings.Contains(rec.Body.String(), "2 分ほど待って") {
		t.Errorf("画面: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.tooManyRequests(rec, httptest.NewRequest("POST", "/passkeys/login/begin", nil), time.Second)
	var eb errorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &eb)
	if rec.Code != 429 || eb.Error.Code != "too_many_requests" {
		t.Errorf("JSON: %d %s", rec.Code, rec.Body.String())
	}
}

func TestTokenLinksRedirectWithoutToken(t *testing.T) {
	h := newUnitServer(t, true).Handler()
	rec, _ := do(t, h, "GET", "/reset?token=not-a-valid-token", "", "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/reset" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("reset: %d %v", rec.Code, rec.Header())
	}
	rec, _ = do(t, h, "GET", "/verify?token=short", "", "")
	if rec.Code != 303 || rec.Header().Get("Location") != "/verify" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("verify: %d %v", rec.Code, rec.Header())
	}
	for _, c := range rec.Result().Cookies() {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode {
			t.Errorf("Cookie の属性: %+v", c)
		}
	}
	rec, _ = do(t, h, "GET", "/verify", "", "")
	if rec.Code != 400 {
		t.Errorf("結果の Cookie がなければ無効の画面: %d", rec.Code)
	}
}
