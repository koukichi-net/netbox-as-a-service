// Package siteportal はドメインの頂点（https://iikanzi.com/）の入口のページ。各サービスへのリンクを並べる。
// ログインも DB も無く、ほかのサービスを呼ばない。リンク先は起動時に検査した設定（config.SiteConfig）だけから作る。
// 管理者ポータルと Traefik の管理ページは Tailscale の中だけのものなので載せない（ホスト名を公開しない）。
package siteportal

import (
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// Links はリンク先（どれも末尾の / なし）。
type Links struct {
	NaaS    string // NaaS の利用者ポータル
	HaaS    string // HaaS の利用者ポータル
	Account string // ID 基盤のアカウントの画面
}

// Service は画面に並べるサービスの 1 つ。
type Service struct {
	Key  string // naas / haas（試験の目印）
	Name string
	URL  string
	// HostID と HostDom はホスト名の表示（naas と .iikanzi.com。ほかの画面のホスト名と同じ出し方）
	HostID  string
	HostDom string
	Text    string
}

// App は site-portal の画面。
type App struct {
	s        *web.Server
	services []Service
	account  string
}

// New は App を作る。s は web.PortalSite の Server。
func New(s *web.Server, l Links) *App {
	svc := func(key, product, u, text string) Service {
		id, dom := splitHost(u)
		return Service{Key: key, Name: web.Brands[product].Name, URL: u + "/", HostID: id, HostDom: dom, Text: text}
	}
	return &App{
		s: s,
		services: []Service{
			svc("naas", web.ProductNaaS, l.NaaS,
				"自分専用の NetBox を、サーバーを用意せずに使えます。IP アドレスやラック、配線の管理をすぐに始められます。"),
			svc("haas", web.ProductHaaS, l.HaaS,
				"自分専用の Headscale（Tailscale の制御サーバー）を、サーバーを用意せずに使えます。手元の端末をつなぎ、自分だけのネットワークを作れます。"),
		},
		account: l.Account,
	}
}

// splitHost は URL のホスト（ポートを含む）を、最初のラベルと残りに分ける（naas.iikanzi.com → naas と .iikanzi.com）。
func splitHost(raw string) (string, string) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, ""
	}
	// IP アドレス（手元の試し）は分けない
	if net.ParseIP(u.Hostname()) != nil {
		return u.Host, ""
	}
	if i := strings.IndexByte(u.Host, '.'); i > 0 {
		return u.Host[:i], u.Host[i:]
	}
	return u.Host, ""
}

// Handler は経路を登録した http.Handler を返す。登録の無いパスは 404。
func (a *App) Handler() http.Handler {
	rt := a.s.NewRouter()
	rt.Public("GET /{$}", a.home)
	rt.Public("GET /robots.txt", robots)
	return rt.Handler()
}

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	p := a.s.NewPage(w, r, "", "")
	p.Data = map[string]any{"Services": a.services, "Account": a.account}
	a.s.Render(w, r, http.StatusOK, "home", p)
}

// robots は全体を許可する。
func robots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = w.Write([]byte("User-agent: *\nDisallow:\n"))
}
