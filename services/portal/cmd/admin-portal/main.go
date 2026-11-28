// admin-portal は NaaS 管理者向けの画面。
package main

import (
	"os"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/adminportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/run"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func main() {
	run.Healthcheck()
	log := run.Logger("admin-portal")
	cfg, err := config.Load(true)
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	for _, w := range cfg.Warnings {
		log.Warn("config", "warning", w)
	}
	tenant := api.NewTenant(cfg.TenantURL, cfg.TenantAPIToken, nil)
	authAdmin := api.NewAuthAdmin(cfg.AuthAdminURL, cfg.AuthAdminToken, nil)
	notifier := api.NewNotifier(cfg.NotifierURL, cfg.NotifierAPIToken, nil)
	oidc := oidcrp.New(run.OIDCConfig(cfg))
	srv, err := web.New(web.Options{
		Portal:        web.PortalAdmin,
		OIDC:          oidc,
		SessionKey:    cfg.SessionKey,
		CookieSecure:  cfg.CookieSecure,
		PublicURL:     cfg.PublicURL,
		BaseDomain:    cfg.BaseDomain,
		SupportEmail:  cfg.SupportEmail,
		Logger:        log,
		RequiredGroup: web.AdminGroup,
		Ready:         adminportal.ReadyCheck(oidc, authAdmin, tenant, notifier),
	})
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}
	app := adminportal.New(srv, tenant, authAdmin, notifier)
	if err := run.Serve(log, cfg.ListenAddr, app.Handler()); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
