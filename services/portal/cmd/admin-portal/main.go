// admin-portal は NaaS 管理者向けの画面。
package main

import (
	"os"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/adminportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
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
	tenant := api.NewTenant(cfg.TenantURL, cfg.TenantAPIToken, run.HTTPClient("tenant"))
	authAdmin := api.NewAuthAdmin(cfg.AuthAdminURL, cfg.AuthAdminToken, run.HTTPClient("auth"))
	notifier := api.NewNotifier(cfg.NotifierURL, cfg.NotifierAPIToken, run.HTTPClient("notifier"))
	oidc := oidcrp.New(run.OIDCConfig(cfg))
	// HaaS の画面は HAAS_TENANT_URL があるときだけ出す。haas-tenant と haas-control は別のトークンで呼ぶ。
	// /readyz には HaaS を含めない（HaaS が止まっていても、NaaS の管理は続けられるようにする）。
	var haas *adminportal.HaaS
	if cfg.HaaSTenantURL != "" {
		haas = &adminportal.HaaS{Tenant: haasapi.NewTenant(cfg.HaaSTenantURL, cfg.HaaSTenantAPIToken, run.HTTPClient("haas-tenant"))}
		if cfg.HaaSControlURL != "" {
			haas.Control = haasapi.NewControl(cfg.HaaSControlURL, cfg.HaaSControlAPIToken, run.HTTPClient("haas-control"))
		}
	}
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
	if haas != nil {
		app.WithHaaS(haas)
	}
	if err := run.Serve(log, cfg.ListenAddr, app.Handler()); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
