package config

import (
	"os"
	"strings"
	"testing"
)

func loadHaaS(env map[string]string) (*Config, error) {
	return LoadHaaSUserFrom(func(k string) string { return env[k] }, func(p string) ([]byte, error) { return nil, os.ErrNotExist })
}

func TestLoadHaaSUser(t *testing.T) {
	env := base()
	env["OIDC_CLIENT_ID"] = "haas-user-portal"
	if _, err := loadHaaS(env); err == nil || !strings.Contains(err.Error(), "CONTROL_URL") || !strings.Contains(err.Error(), "CONTROL_API_TOKEN") {
		t.Fatalf("CONTROL_URL and CONTROL_API_TOKEN are required: %v", err)
	}
	env["CONTROL_URL"] = "http://haas-control:8080/"
	env["CONTROL_API_TOKEN"] = "ct"
	env["AUTH_ADMIN_TOKEN"] = "x"
	c, err := loadHaaS(env)
	if err != nil {
		t.Fatal(err)
	}
	if c.ControlURL != "http://haas-control:8080" || c.TenantAPIToken != "t" || c.ControlAPIToken != "ct" || c.AuthAdminToken != "" {
		t.Errorf("%+v", c)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "haas-user-portal") {
		t.Errorf("warnings: %v", c.Warnings)
	}
	env["CONTROL_URL"] = "ftp://x"
	if _, err := loadHaaS(env); err == nil {
		t.Error("bad CONTROL_URL accepted")
	}
	// haas-tenant と同じ値なら警告する
	env["CONTROL_URL"] = "http://haas-control:8080"
	env["CONTROL_API_TOKEN"] = "t"
	delete(env, "AUTH_ADMIN_TOKEN")
	if c, err := loadHaaS(env); err != nil || len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "同じ値") {
		t.Errorf("same token: %v %v", err, c)
	}
}

func adminEnv() map[string]string {
	env := base()
	env["AUTH_ADMIN_URL"], env["AUTH_ADMIN_TOKEN"] = "http://auth-admin:8081", "a"
	env["NOTIFIER_URL"], env["NOTIFIER_API_TOKEN"] = "http://notifier:8080", "n"
	return env
}

func TestAdminHaaSIsOptional(t *testing.T) {
	c, err := load(true, adminEnv(), nil)
	if err != nil || c.HaaSTenantURL != "" {
		t.Fatalf("without HaaS: %v %+v", err, c)
	}
	env := adminEnv()
	env["HAAS_TENANT_URL"] = "http://haas-tenant:8080"
	if _, err := load(true, env, nil); err == nil || !strings.Contains(err.Error(), "HAAS_TENANT_API_TOKEN") {
		t.Fatalf("token is required: %v", err)
	}
	env["HAAS_TENANT_API_TOKEN_FILE"] = "/run/secrets/h"
	c, err = load(true, env, map[string]string{"/run/secrets/h": "ht\n"})
	if err != nil || c.HaaSTenantAPIToken != "ht" || c.HaaSControlURL != "" || c.HaaSControlAPIToken != "" {
		t.Fatalf("without control: %v %+v", err, c)
	}
	// HAAS_CONTROL_URL があれば、haas-control 用の別のトークンも要る
	env["HAAS_CONTROL_URL"] = "http://haas-control:8080"
	if _, err := load(true, env, map[string]string{"/run/secrets/h": "ht\n"}); err == nil || !strings.Contains(err.Error(), "HAAS_CONTROL_API_TOKEN") {
		t.Fatalf("control token is required: %v", err)
	}
	env["HAAS_CONTROL_API_TOKEN_FILE"] = "/run/secrets/hc"
	c, err = load(true, env, map[string]string{"/run/secrets/h": "ht\n", "/run/secrets/hc": "hct\n"})
	if err != nil || c.HaaSTenantAPIToken != "ht" || c.HaaSControlAPIToken != "hct" || c.HaaSControlURL != "http://haas-control:8080" {
		t.Fatalf("%v %+v", err, c)
	}
	// URL が無ければ、残りは使わない（警告を出す）
	env = adminEnv()
	env["HAAS_CONTROL_URL"] = "http://haas-control:8080"
	c, err = load(true, env, nil)
	if err != nil || c.HaaSControlURL != "" || len(c.Warnings) == 0 {
		t.Errorf("%v %+v", err, c)
	}
}
