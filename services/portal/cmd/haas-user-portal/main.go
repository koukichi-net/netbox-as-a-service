// haas-user-portal は HaaS（Headscale as a Service）の利用者向けの画面。
package main

import (
	"os"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/run"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

func main() {
	run.Healthcheck()
	log := run.Logger("haas-user-portal")
	cfg, err := config.LoadHaaSUser()
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(1)
	}
	for _, w := range cfg.Warnings {
		log.Warn("config", "warning", w)
	}
	// haas-tenant と haas-control は別のトークンで呼ぶ（TENANT_API_TOKEN と CONTROL_API_TOKEN）。
	tenant := haasapi.NewTenant(cfg.TenantURL, cfg.TenantAPIToken, run.HTTPClient("haas-tenant"))
	control := haasapi.NewControl(cfg.ControlURL, cfg.ControlAPIToken, run.HTTPClient("haas-control"))
	oidc := oidcrp.New(run.OIDCConfig(cfg))
	srv, err := web.New(web.Options{
		Portal:       web.PortalUser,
		Product:      web.ProductHaaS,
		OIDC:         oidc,
		SessionKey:   cfg.SessionKey,
		CookieSecure: cfg.CookieSecure,
		PublicURL:    cfg.PublicURL,
		BaseDomain:   cfg.BaseDomain,
		SupportEmail: cfg.SupportEmail,
		Logger:       log,
		Ready:        haasportal.ReadyCheck(oidc, tenant, control),
	})
	if err != nil {
		log.Error("init", "err", err)
		os.Exit(1)
	}
	app := haasportal.New(srv, tenant, control)
	if err := run.Serve(log, cfg.ListenAddr, app.Handler()); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
