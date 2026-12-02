package siteportal

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func newApp(t *testing.T, publicURL, support string) http.Handler {
	t.Helper()
	srv, err := web.New(web.Options{
		Portal:       web.PortalSite,
		PublicURL:    publicURL,
		SupportEmail: support,
		CookieSecure: strings.HasPrefix(publicURL, "https://"),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return New(srv, Links{
		NaaS:    "https://naas.iikanzi.com",
		HaaS:    "https://haas.iikanzi.com",
		Account: "https://id.iikanzi.com/account",
	}).Handler()
}

func get(t *testing.T, h http.Handler, path string, mod ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for _, m := range mod {
		m(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

var hrefRe = regexp.MustCompile(`href="([^"]+)"`)

func TestHome(t *testing.T) {
	h := newApp(t, "https://iikanzi.com", "abuse@koukichi.net")
	// 要求の Host を変えても、リンク先は設定のまま（利用者の入力からホストを作らない）
	w := get(t, h, "/", func(r *http.Request) { r.Host = "evil.example"; r.Header.Set("X-Forwarded-Host", "evil.example") })
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`<title>iikanzi.com</title>`,
		`href="https://naas.iikanzi.com/" data-testid="service-naas"`,
		`href="https://haas.iikanzi.com/" data-testid="service-haas"`,
		`href="https://id.iikanzi.com/account" data-testid="account-link"`,
		`NetBox as a Service`, `Headscale as a Service`,
		`<span class="fqdn-id">naas</span><span class="fqdn-dom">.iikanzi.com</span>`,
		`href="mailto:abuse@koukichi.net"`,
		`/static/icon.svg?v=`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "evil.example") {
		t.Error("request host leaked into the page")
	}
	// 載せるリンクは、同じサイトの中（/ と /static/）と設定した 3 つと mailto だけ。管理者ポータルなどは載せない
	allowed := map[string]bool{
		"/": true, "#main": true, "https://naas.iikanzi.com/": true, "https://haas.iikanzi.com/": true,
		"https://id.iikanzi.com/account": true, "mailto:abuse@koukichi.net": true,
	}
	for _, m := range hrefRe.FindAllStringSubmatch(body, -1) {
		if !allowed[m[1]] && !strings.HasPrefix(m[1], "/static/") {
			t.Errorf("unexpected link %q", m[1])
		}
	}
	for _, ng := range []string{"ts.net", "8443", "traefik", "管理者"} {
		if strings.Contains(body, ng) {
			t.Errorf("body contains %q", ng)
		}
	}
	// ログインが無いので Cookie を出さない
	if c := w.Header().Values("Set-Cookie"); len(c) > 0 {
		t.Errorf("Set-Cookie = %v", c)
	}
}

func TestNoSupport(t *testing.T) {
	body := get(t, newApp(t, "https://iikanzi.com", ""), "/").Body.String()
	if strings.Contains(body, "mailto:") || strings.Contains(body, "お問い合わせ") {
		t.Error("support shown without SUPPORT_EMAIL")
	}
}

func TestHeaders(t *testing.T) {
	h := newApp(t, "https://iikanzi.com", "")
	for _, path := range []string{"/", "/nope"} {
		w := get(t, h, path)
		hd := w.Header()
		csp := hd.Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "form-action 'self';",
			"frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP %q lacks %q", path, csp, want)
			}
		}
		for k, v := range map[string]string{
			"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "same-origin",
			"Cross-Origin-Opener-Policy": "same-origin", "Strict-Transport-Security": "max-age=31536000",
			"Cache-Control": "no-store",
		} {
			if hd.Get(k) != v {
				t.Errorf("%s: %s = %q, want %q", path, k, hd.Get(k), v)
			}
		}
	}
	// 開発（http）は HSTS を付けない
	if v := get(t, newApp(t, "http://localhost:8080", ""), "/").Header().Get("Strict-Transport-Security"); v != "" {
		t.Errorf("HSTS on http: %q", v)
	}
}

func TestNotFoundAndOthers(t *testing.T) {
	h := newApp(t, "https://iikanzi.com", "")
	for _, path := range []string{"/nope", "/instances", "/login", "/admin", "/traefik/dashboard/", "/index.html", "/favicon.ico"} {
		w := get(t, h, path)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, w.Code)
		}
		if !strings.Contains(w.Body.String(), "ページが見つかりません") {
			t.Errorf("%s: not the 404 page", path)
		}
	}
	// POST は受けない（GET 以外は登録の無い要求として 404）
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x=1"))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Errorf("POST /: status = %d", w.Code)
	}

	w = get(t, h, "/robots.txt")
	if w.Code != http.StatusOK || w.Body.String() != "User-agent: *\nDisallow:\n" ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("robots: %d %q %q", w.Code, w.Header().Get("Content-Type"), w.Body.String())
	}
	for _, p := range []string{"/static/icon.svg", "/static/css/app.css", "/healthz", "/readyz"} {
		if w := get(t, h, p); w.Code != http.StatusOK {
			t.Errorf("%s: status = %d", p, w.Code)
		}
	}
}

func TestSplitHost(t *testing.T) {
	for in, want := range map[string][2]string{
		"https://naas.iikanzi.com":   {"naas", ".iikanzi.com"},
		"http://haas.localhost:8080": {"haas", ".localhost:8080"},
		"http://localhost:8080":      {"localhost:8080", ""},
		"http://127.0.0.1:18501":     {"127.0.0.1:18501", ""},
		"http://[::1]:8080":          {"[::1]:8080", ""},
	} {
		id, dom := splitHost(in)
		if id != want[0] || dom != want[1] {
			t.Errorf("splitHost(%q) = %q %q", in, id, dom)
		}
	}
}

func TestSiteHasNoLogin(t *testing.T) {
	srv, err := web.New(web.Options{Portal: web.PortalSite, PublicURL: "https://iikanzi.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Error("Handle on PortalSite should panic")
		}
	}()
	srv.NewRouter().Handle("GET /x", func(http.ResponseWriter, *http.Request) {})
}

func TestSiteNeedsPublicURL(t *testing.T) {
	for _, u := range []string{"", "iikanzi.com", "ftp://iikanzi.com"} {
		if _, err := web.New(web.Options{Portal: web.PortalSite, PublicURL: u}); err == nil {
			t.Errorf("PublicURL %q accepted", u)
		}
	}
}
