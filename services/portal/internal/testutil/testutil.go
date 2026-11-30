// Package testutil はハンドラーのテストで使う道具（偽の上流と OIDC、Cookie 付きのクライアント、CSRF の取り出し）。
package testutil

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// 試験専用のダミー値。
var Tokens = fakeupstream.Tokens{
	TenantUser: "test-tenant-user", TenantAdmin: "test-tenant-admin",
	AuthAdmin: "test-auth-admin", Notifier: "test-notifier",
}

const (
	BaseDomain   = "naas.example.test"
	UserSecret   = "test-user-secret-0123456789abcdef0123"
	AdminSecret  = "test-admin-secret-0123456789abcdef012"
	SessionKeyV  = "test-session-key-0123456789abcdef0123456789"
	SessionKeyV2 = "another-session-key-0123456789abcdef01234567"
)

// Upstream は偽の上流（OIDC を含む）を起動する。issuer は起動した URL。
func Upstream(t *testing.T) (*fakeupstream.Fake, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(nil)
	t.Cleanup(srv.Close)
	f := fakeupstream.New(Tokens, BaseDomain, srv.URL)
	f.Seed()
	srv.Config.Handler = f
	return f, srv
}

func Logger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Portal は起動したポータル。
type Portal struct {
	URL    string
	Server *web.Server
}

// StartPortal はポータルを起動する。build は web.Server から http.Handler を作る。
// opts を書き換えたいときは mod を渡す。
func StartPortal(t *testing.T, f *fakeupstream.Fake, upstream, portal string, mod func(*web.Options),
	build func(*web.Server) http.Handler) *Portal {
	t.Helper()
	ts := httptest.NewServer(nil)
	t.Cleanup(ts.Close)
	clientID, secret := fakeupstream.UserClientID, UserSecret
	if portal == web.PortalAdmin {
		clientID, secret = fakeupstream.AdminClientID, AdminSecret
	}
	if portal == web.PortalAdmin {
		f.SeedClients("http://unused.invalid", ts.URL, UserSecret, AdminSecret)
	} else {
		f.SeedClients(ts.URL, "http://unused.invalid", UserSecret, AdminSecret)
	}
	o := web.Options{
		Portal: portal,
		OIDC: oidcrp.New(oidcrp.Config{
			Issuer: upstream, InternalURL: upstream, ClientID: clientID, ClientSecret: secret,
			RedirectURL: ts.URL + "/auth/callback",
		}),
		SessionKey: []byte(SessionKeyV),
		PublicURL:  ts.URL,
		BaseDomain: BaseDomain,
		Logger:     Logger(),
	}
	if portal == web.PortalAdmin {
		o.RequiredGroup = web.AdminGroup
	}
	if mod != nil {
		mod(&o)
	}
	srv, err := web.New(o)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = build(srv)
	return &Portal{URL: ts.URL, Server: srv}
}

// Client はリダイレクトを追わない、Cookie 付きのクライアント。
type Client struct {
	T    *testing.T
	Base string
	HTTP *http.Client
}

func NewClient(t *testing.T, base string) *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{T: t, Base: base, HTTP: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type Resp struct {
	Status   int
	Body     string
	Location string
	Header   http.Header
}

func (c *Client) do(req *http.Request) Resp {
	c.T.Helper()
	res, err := c.HTTP.Do(req)
	if err != nil {
		c.T.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return Resp{Status: res.StatusCode, Body: string(b), Location: res.Header.Get("Location"), Header: res.Header}
}

func (c *Client) abs(path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return c.Base + path
}

func (c *Client) Get(path string) Resp {
	c.T.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.abs(path), nil)
	return c.do(req)
}

func (c *Client) GetJSON(path string) Resp {
	c.T.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.abs(path), nil)
	req.Header.Set("Accept", "application/json")
	return c.do(req)
}

// Post はフォームを送る。csrf を自動で付けない（付けるときは PostForm を使う）。
func (c *Client) Post(path string, form url.Values) Resp {
	c.T.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.abs(path), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

// Submit は page の画面からフォームを送ったときと同じく、Origin と Referer を付けて送る（csrf は form に入れておく）。
func (c *Client) Submit(page, path string, form url.Values) Resp {
	c.T.Helper()
	req, _ := http.NewRequest(http.MethodPost, c.abs(path), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", c.Base)
	req.Header.Set("Referer", c.abs(page))
	return c.do(req)
}

// Cookie は c.Base に送る Cookie の値を返す（無ければ ""）。
func (c *Client) Cookie(name string) string {
	u, _ := url.Parse(c.Base)
	for _, ck := range c.HTTP.Jar.Cookies(u) {
		if ck.Name == name {
			return ck.Value
		}
	}
	return ""
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// CSRF は画面を開いて CSRF トークンを取り出す。
func (c *Client) CSRF(page string) string {
	c.T.Helper()
	r := c.Get(page)
	m := csrfRe.FindStringSubmatch(r.Body)
	if m == nil {
		c.T.Fatalf("csrf token not found on %s (status %d)", page, r.Status)
	}
	return m[1]
}

// PostForm は page で取った CSRF トークンを付けて送る。
func (c *Client) PostForm(page, path string, form url.Values) Resp {
	c.T.Helper()
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", c.CSRF(page))
	return c.Post(path, form)
}

// StartLogin は /login（next 付き）を開き、偽の auth の authorize の URL を返す。
func (c *Client) StartLogin(next string) *url.URL {
	c.T.Helper()
	p := "/login"
	if next != "" {
		p += "?next=" + url.QueryEscape(next)
	}
	r := c.Get(p)
	if r.Status != http.StatusSeeOther {
		c.T.Fatalf("/login: status %d", r.Status)
	}
	u, err := url.Parse(r.Location)
	if err != nil || !strings.HasSuffix(u.Path, "/authorize") {
		c.T.Fatalf("/login: location %q", r.Location)
	}
	return u
}

// Authorize は偽の auth で sub を選び、ポータルの callback の URL（code と state 付き）を返す。
func (c *Client) Authorize(authz *url.URL, sub string) string {
	c.T.Helper()
	form := authz.Query()
	form.Set("sub", sub)
	authz2 := *authz
	authz2.RawQuery = ""
	r := c.Post(authz2.String(), form)
	if r.Status != http.StatusFound {
		c.T.Fatalf("authorize: status %d %.200s", r.Status, r.Body)
	}
	return r.Location
}

// Login は sub としてログインし、callback の応答を返す。
func (c *Client) Login(sub, next string) Resp {
	c.T.Helper()
	cb := c.Authorize(c.StartLogin(next), sub)
	return c.Get(cb)
}

// MustLogin はログインして、行き先へ転送されたことを確かめる。
func (c *Client) MustLogin(sub string) {
	c.T.Helper()
	r := c.Login(sub, "")
	if r.Status != http.StatusSeeOther {
		c.T.Fatalf("login as %s: status %d %.300s", sub, r.Status, r.Body)
	}
}

// Contains は本文に want が含まれることを確かめる。
func (r Resp) Contains(t *testing.T, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(r.Body, w) {
			t.Errorf("body does not contain %q (status %d)", w, r.Status)
		}
	}
}

func (r Resp) NotContains(t *testing.T, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if strings.Contains(r.Body, w) {
			t.Errorf("body unexpectedly contains %q", w)
		}
	}
}

func (r Resp) Expect(t *testing.T, status int) Resp {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status = %d, want %d; location=%q body=%.300s", r.Status, status, r.Location, r.Body)
	}
	return r
}

// SetCookies は Set-Cookie をまとめた文字列（属性を確かめるのに使う）。
func (r Resp) SetCookies() string { return strings.Join(r.Header.Values("Set-Cookie"), "\n") }

// --- HaaS ---

// HaaSTokens は HaaS の試験専用のダミー値。
var HaaSTokens = fakeupstream.HaaSTokens{User: "test-haas-user", Admin: "test-haas-admin",
	ControlUser: "test-haas-control-user", ControlAdmin: "test-haas-control-admin"}

const (
	HaaSBaseDomain  = "haas.example.test"
	HaaSUserSecret  = "test-haas-user-secret-0123456789abcdef"
	HaaSSessionKeyV = "test-haas-session-key-0123456789abcdef012345"
)

// HaaSUpstream は haas-tenant と haas-control の偽物を起動する（同じ URL を両方に使う）。
func HaaSUpstream(t *testing.T) (*fakeupstream.HaaS, *httptest.Server) {
	t.Helper()
	h := fakeupstream.NewHaaS(HaaSTokens, HaaSBaseDomain)
	h.Seed()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

// StartHaaSPortal は HaaS の利用者ポータルを起動する。f は OIDC の偽物（auth）。
func StartHaaSPortal(t *testing.T, f *fakeupstream.Fake, issuer string, mod func(*web.Options),
	build func(*web.Server) http.Handler) *Portal {
	t.Helper()
	ts := httptest.NewServer(nil)
	t.Cleanup(ts.Close)
	f.SeedHaaSClient(ts.URL, HaaSUserSecret)
	o := web.Options{
		Portal:  web.PortalUser,
		Product: web.ProductHaaS,
		OIDC: oidcrp.New(oidcrp.Config{
			Issuer: issuer, InternalURL: issuer, ClientID: fakeupstream.HaaSUserClientID, ClientSecret: HaaSUserSecret,
			RedirectURL: ts.URL + "/auth/callback",
		}),
		SessionKey: []byte(HaaSSessionKeyV),
		PublicURL:  ts.URL,
		BaseDomain: HaaSBaseDomain,
		Logger:     Logger(),
	}
	if mod != nil {
		mod(&o)
	}
	srv, err := web.New(o)
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = build(srv)
	return &Portal{URL: ts.URL, Server: srv}
}
