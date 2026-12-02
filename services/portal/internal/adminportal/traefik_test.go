package adminportal_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/adminportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

const (
	authz      = adminportal.TraefikAuthzPath
	loginAgain = "/login?next=%2Ftraefik%2Fdashboard%2F"
)

// authzGet は Traefik の forwardAuth と同じく、ブラウザーの Cookie と X-Forwarded-* を付けて認可の経路を呼ぶ。
func authzGet(t *testing.T, c *tu.Client, extra map[string]string) tu.Resp {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.Base+authz, nil)
	req.Header.Set("X-Forwarded-Method", "GET")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "admin.example.ts.net:8443")
	req.Header.Set("X-Forwarded-Uri", "/traefik/api/overview")
	for k, v := range extra {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return tu.Resp{Status: res.StatusCode, Body: string(b), Location: res.Header.Get("Location"), Header: res.Header}
}

// noSideEffects は認可の応答が Cookie を書かず、キャッシュさせず、ヘッダーを付けていることを確かめる。
func noSideEffects(t *testing.T, r tu.Resp) {
	t.Helper()
	if sc := r.SetCookies(); sc != "" {
		t.Errorf("Set-Cookie: %s", sc)
	}
	if got := r.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	for k, want := range map[string]string{"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"} {
		if got := r.Header.Get(k); got != want {
			t.Errorf("%s = %q", k, got)
		}
	}
	if !strings.Contains(r.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("CSP = %q", r.Header.Get("Content-Security-Policy"))
	}
}

func TestTraefikAuthzAnonymous(t *testing.T) {
	e := setup(t)
	r := authzGet(t, e.c, nil).Expect(t, http.StatusFound)
	if r.Location != e.portal.URL+loginAgain {
		t.Errorf("location = %q", r.Location)
	}
	noSideEffects(t, r)
	// 戻り先は固定。要求の X-Forwarded-*、クエリ、Host からは作らない
	r = authzGet(t, e.c, map[string]string{
		"X-Forwarded-Uri": "//evil.example/x", "X-Forwarded-Host": "evil.example", "X-Forwarded-Prefix": "//evil.example",
		"X-Forwarded-For": "100.64.0.1", "Host": "evil.example",
	}).Expect(t, http.StatusFound)
	if r.Location != e.portal.URL+loginAgain {
		t.Errorf("location with forged headers = %q", r.Location)
	}
	for _, q := range []string{"?next=https://evil.example/", "?next=//evil.example/", "?next=%2F%2Fevil.example"} {
		if r := e.c.Get(authz+q).Expect(t, http.StatusFound); r.Location != e.portal.URL+loginAgain {
			t.Errorf("%s: location = %q", q, r.Location)
		}
	}
	// 壊れた Cookie も同じ（消さない）
	u, _ := url.Parse(e.c.Base)
	e.c.HTTP.Jar.SetCookies(u, []*http.Cookie{{Name: "naas_admin_session", Value: "broken", Path: "/"}})
	r = authzGet(t, e.c, nil).Expect(t, http.StatusFound)
	noSideEffects(t, r)
	// forwardAuth は GET で呼ぶ。ほかのメソッドは受けない
	e.c.Post(authz, nil).Expect(t, http.StatusMethodNotAllowed)
}

func TestTraefikAuthzAdmin(t *testing.T) {
	e := admin(t)
	before := e.c.Cookie("naas_admin_session")
	for range 3 {
		r := authzGet(t, e.c, nil).Expect(t, http.StatusNoContent)
		noSideEffects(t, r)
		if r.Body != "" {
			t.Errorf("body = %q", r.Body)
		}
	}
	// X-Forwarded-* を変えても結果は変わらない（判定に使わない）
	authzGet(t, e.c, map[string]string{"X-Forwarded-Uri": "/anything", "X-Forwarded-Host": "other.example", "X-Forwarded-For": "203.0.113.9"}).
		Expect(t, http.StatusNoContent)
	if after := e.c.Cookie("naas_admin_session"); after != before {
		t.Error("session cookie changed")
	}
	// 管理者ポータルの経路の一覧には出ない（ログインの要る画面ではない）
	for _, r := range adminportal.New(e.portal.Server, nil, nil, nil).Routes() {
		if strings.Contains(r.Pattern, "_authz") {
			t.Errorf("listed as a route: %s", r.Pattern)
		}
	}
}

func TestTraefikAuthzLoginReturnsToDashboard(t *testing.T) {
	e := setup(t)
	r := authzGet(t, e.c, nil).Expect(t, http.StatusFound)
	next, _ := url.Parse(r.Location)
	if next.Scheme+"://"+next.Host != e.portal.URL || next.Path != "/login" {
		t.Errorf("location = %q", r.Location)
	}
	cb := e.c.Authorize(e.c.StartLogin(next.Query().Get("next")), adminID)
	r = e.c.Get(cb).Expect(t, http.StatusSeeOther)
	if r.Location != "/traefik/dashboard/" {
		t.Errorf("after login: %q", r.Location)
	}
	authzGet(t, e.c, nil).Expect(t, http.StatusNoContent)
}

func TestTraefikAuthzNotAdmin(t *testing.T) {
	// ログイン中に naas-admin から外された人（管理者ポータルのセッションを持つ、管理者でない人）は 403
	e := admin(t)
	authzGet(t, e.c, nil).Expect(t, http.StatusNoContent)
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{} })
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }
	r := authzGet(t, e.c, nil).Expect(t, http.StatusForbidden)
	noSideEffects(t, r)
	r.Contains(t, "権限がありません")
	// Cookie は消さない（画面を開けば、画面の側で今までどおり消す）
	if e.c.Cookie("naas_admin_session") == "" {
		t.Error("session cookie dropped")
	}

	// 利用者ポータルのセッション（同じ SESSION_KEY でも、ポータルごとに鍵を分けている）は、名前を変えても通らない
	f2, up2 := tu.Upstream(t)
	user := tu.StartPortal(t, f2, up2.URL, web.PortalUser, nil, func(s *web.Server) http.Handler {
		rt := s.NewRouter()
		rt.Public("GET /login", s.Login)
		rt.Public("GET /auth/callback", s.Callback)
		rt.Handle("GET /{$}", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		return rt.Handler()
	})
	uc := tu.NewClient(t, user.URL)
	uc.MustLogin(satoID)
	val := uc.Cookie("naas_session")
	if val == "" {
		t.Fatal("no user session")
	}
	e2 := setup(t)
	u, _ := url.Parse(e2.c.Base)
	e2.c.HTTP.Jar.SetCookies(u, []*http.Cookie{{Name: "naas_admin_session", Value: val, Path: "/"}, {Name: "naas_session", Value: val, Path: "/"}})
	if r := authzGet(t, e2.c, nil).Expect(t, http.StatusFound); r.Location != e2.portal.URL+loginAgain {
		t.Errorf("location = %q", r.Location)
	}
}

func TestTraefikAuthzExpiredOrRevoked(t *testing.T) {
	// セッションの期限（最長 24 時間）を過ぎた
	e := admin(t)
	later := time.Now().Add(25 * time.Hour)
	e.portal.Server.Now = func() time.Time { return later }
	r := authzGet(t, e.c, nil).Expect(t, http.StatusFound)
	noSideEffects(t, r)

	// auth でログアウト・無効化された（アクセストークンの失効）
	e2 := admin(t)
	authzGet(t, e2.c, nil).Expect(t, http.StatusNoContent)
	e2.f.RevokeTokens(adminID)
	later2 := time.Now().Add(31 * time.Second)
	e2.portal.Server.Now = func() time.Time { return later2 }
	if r := authzGet(t, e2.c, nil).Expect(t, http.StatusFound); r.Location != e2.portal.URL+loginAgain {
		t.Errorf("location = %q", r.Location)
	}
}

// syncBuffer はログを集める（ハンドラーのゴルーチンから書かれる）。
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func captureLogs(e env) *syncBuffer {
	buf := &syncBuffer{}
	e.portal.Server.Logger = slog.New(slog.NewTextHandler(buf, nil))
	return buf
}

func TestTraefikAuthzHead(t *testing.T) {
	e := admin(t)
	req, _ := http.NewRequest(http.MethodHead, e.c.Base+authz, nil)
	res, err := e.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent || len(res.Header.Values("Set-Cookie")) != 0 {
		t.Errorf("HEAD as admin: %d %v", res.StatusCode, res.Header.Values("Set-Cookie"))
	}
	anon := tu.NewClient(t, e.c.Base)
	req, _ = http.NewRequest(http.MethodHead, anon.Base+authz, nil)
	res, err = anon.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound || res.Header.Get("Location") != e.portal.URL+loginAgain {
		t.Errorf("HEAD anonymous: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
}

func TestTraefikAuthzAuthUnavailable(t *testing.T) {
	// auth（userinfo）に繋がらない：ログインへ送らず（セッションは消さず）503
	f, up := tu.Upstream(t)
	p := tu.StartPortal(t, f, up.URL, web.PortalAdmin, nil, func(s *web.Server) http.Handler {
		return adminportal.New(s, nil, nil, nil).Handler()
	})
	c := tu.NewClient(t, p.URL)
	c.MustLogin(adminID)
	authzGet(t, c, nil).Expect(t, http.StatusNoContent)
	up.Close()
	later := time.Now().Add(31 * time.Second) // userinfo の覚えた結果を使わせない
	p.Server.Now = func() time.Time { return later }
	r := authzGet(t, c, nil).Expect(t, http.StatusServiceUnavailable)
	noSideEffects(t, r)
	if r.Location != "" {
		t.Errorf("location = %q", r.Location)
	}
}

func TestTraefikAuthzLogs(t *testing.T) {
	e := admin(t)
	logs := captureLogs(e)
	now := time.Now()
	e.portal.Server.Now = func() time.Time { return now }
	for range 5 {
		authzGet(t, e.c, nil).Expect(t, http.StatusNoContent)
	}
	if n := strings.Count(logs.String(), "forward auth: allowed"); n != 1 {
		t.Fatalf("allowed logged %d times, want 1:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), "sub="+adminID) {
		t.Errorf("allowed log has no sub:\n%s", logs)
	}
	// 数分たてば、もう 1 行残す
	now = now.Add(6 * time.Minute)
	authzGet(t, e.c, nil)
	authzGet(t, e.c, nil)
	if n := strings.Count(logs.String(), "forward auth: allowed"); n != 2 {
		t.Errorf("allowed logged %d times after 6 minutes, want 2", n)
	}
	// 断ったときは sub を残す
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{} })
	now = now.Add(31 * time.Second)
	authzGet(t, e.c, nil).Expect(t, http.StatusForbidden)
	if !strings.Contains(logs.String(), "forward auth: forbidden") || !strings.Contains(logs.String(), "sub="+adminID) {
		t.Errorf("forbidden log:\n%s", logs)
	}
	// 秘密（Cookie、アクセストークン）は出さない
	secrets := append([]string{e.c.Cookie("naas_admin_session")}, e.f.TokensOf(adminID)...)
	for _, v := range secrets {
		if v != "" && strings.Contains(logs.String(), v) {
			t.Errorf("secret %.8s… in logs", v)
		}
	}
}
