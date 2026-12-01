// user-portal は利用者向けの画面。
package main

import (
	"os"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/run"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/userportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func main() {
	run.Healthcheck()
	log := run.Logger("user-portal")
	cfg, err := config.Load(false)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	for _, w := range cfg.Warnings {
		log.Warn("config", "warning", w)
	}
	// user-portal は tenant の利用者向けの経路だけを呼ぶ（auth の管理 API と notifier は呼ばない）。
	tenant := api.NewTenant(cfg.TenantURL, cfg.TenantAPIToken, run.HTTPClient("tenant"))
	oidc := oidcrp.New(run.OIDCConfig(cfg))
	srv, err := web.New(web.Options{
		Portal:       web.PortalUser,
		OIDC:         oidc,
		SessionKey:   cfg.SessionKey,
		CookieSecure: cfg.CookieSecure,
		PublicURL:    cfg.PublicURL,
		BaseDomain:   cfg.BaseDomain,
		SupportEmail: cfg.SupportEmail,
		Logger:       log,
		Ready:        userportal.ReadyCheck(oidc, tenant),
	})
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}
	app := userportal.New(srv, tenant)
	if err := run.Serve(log, cfg.ListenAddr, app.Handler()); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
