// site-portal はドメインの頂点（https://iikanzi.com/）の入口のページ。各サービスへのリンクを並べる。
// ログイン、DB、ほかのサービスの呼び出しを持たない。
package main

import (
	"os"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/run"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/siteportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func main() {
	run.Healthcheck()
	log := run.Logger("site-portal")
	cfg, err := config.LoadSite()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	srv, err := web.New(web.Options{
		Portal:       web.PortalSite,
		PublicURL:    cfg.PublicURL,
		SupportEmail: cfg.SupportEmail,
		// Cookie は使わない。CookieSecure は HSTS を付けるかどうかだけに効く
		CookieSecure: cfg.Secure,
		Logger:       log,
	})
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}
	app := siteportal.New(srv, siteportal.Links{NaaS: cfg.NaaSURL, HaaS: cfg.HaaSURL, Account: cfg.AccountURL()})
	if err := run.Serve(log, cfg.ListenAddr, app.Handler()); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
