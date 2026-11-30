package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func base() map[string]string {
	return map[string]string{
		"TENANT_URL":             "http://haas-tenant:8080",
		"NOTIFIER_URL":           "http://notifier:8080/",
		"INTERNAL_API_TOKEN":     "tok",
		"PROVISIONER_API_TOKEN":  "ptok",
		"BASE_DOMAIN":            "haas.localhost",
		"TRAEFIK_DYNAMIC_DIR":    "/dyn",
		"TENANT_EDGE_NETWORK":    "haas-tenant-edge",
		"TRAEFIK_TENANT_EDGE_IP": "198.18.20.2",
		"WORKER_ID":              "w1",
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envMap(base()))
	if err != nil {
		t.Fatal(err)
	}
	if c.NotifierURL != "http://notifier:8080" || c.StateDir != "/var/lib/haas/tenants" || c.StateVolume != "" || c.MaxConcurrentJobs != 1 ||
		c.HeadscaleImage != stack.HeadscaleImage || c.TraefikEntrypoint != "websecure" || !c.TraefikTLS || c.PublicScheme != "https" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if !strings.HasPrefix(c.HeadscaleImage, "ghcr.io/juanfont/headscale:0.29.8@sha256:") {
		t.Errorf("headscale image = %q", c.HeadscaleImage)
	}
	if got := c.PublicURL(c.FQDN("acme")); got != "https://acme.haas.localhost" {
		t.Errorf("PublicURL = %q", got)
	}
	if c.ProvisionerAPIToken != "ptok" || c.InternalAPIToken != "tok" {
		t.Errorf("tokens: %q %q", c.ProvisionerAPIToken, c.InternalAPIToken)
	}
	// NaaS のプール（198.18.0.0/20）と重ならない
	if c.TenantSubnetPool.String() != "198.18.32.0/20" {
		t.Errorf("subnet pool = %s", c.TenantSubnetPool)
	}
	if c.TraefikTenantEdgeIP.String() != "198.18.20.2" {
		t.Errorf("traefik ip = %s", c.TraefikTenantEdgeIP)
	}
	if !slices.Equal(c.TraefikMiddlewares, []string{"haas-tenant-headers@file"}) {
		t.Errorf("middlewares = %v", c.TraefikMiddlewares)
	}
	if l := c.Limits; l.Mem != "128m" || l.MemReservation != "32m" || l.MemSwap != "" || l.CPUs != "0.5" || l.Pids != 128 {
		t.Errorf("limits = %+v", l)
	}
	if c.HealthTimeout.String() != "3m0s" {
		t.Errorf("health timeout = %s", c.HealthTimeout)
	}
}

func TestLoadOverrides(t *testing.T) {
	m := base()
	m["HEADSCALE_MEM_LIMIT"] = "256M"
	m["HEADSCALE_MEM_RESERVATION"] = "48m"
	m["HEADSCALE_MEMSWAP_LIMIT"] = "512m"
	m["HEADSCALE_CPUS"] = "1"
	m["HEADSCALE_PIDS_LIMIT"] = "64"
	m["TRAEFIK_MIDDLEWARES"] = "haas-tenant-secure@file, haas-tenant-ratelimit@file"
	m["STATE_VOLUME"] = "naas_haas-provisioner-state"
	m["PUBLIC_SCHEME"] = "http"
	m["PUBLIC_PORT"] = "8080"
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if l := c.Limits; l.Mem != "256m" || l.MemReservation != "48m" || l.MemSwap != "512m" || l.CPUs != "1" || l.Pids != 64 {
		t.Errorf("limits = %+v", l)
	}
	if !slices.Equal(c.TraefikMiddlewares, []string{"haas-tenant-secure@file", "haas-tenant-ratelimit@file"}) {
		t.Errorf("middlewares = %v", c.TraefikMiddlewares)
	}
	if c.StateVolume != "naas_haas-provisioner-state" {
		t.Errorf("state volume = %q", c.StateVolume)
	}
	if got := c.PublicURL(c.FQDN("acme")); got != "http://acme.haas.localhost:8080" {
		t.Errorf("PublicURL = %q", got)
	}
}

func TestLoadPublicPort(t *testing.T) {
	for _, tc := range []struct{ scheme, port, want string }{
		{"https", "443", "https://acme.haas.localhost"},
		{"http", "80", "http://acme.haas.localhost"},
		{"https", "8443", "https://acme.haas.localhost:8443"},
	} {
		m := base()
		m["PUBLIC_SCHEME"], m["PUBLIC_PORT"] = tc.scheme, tc.port
		c, err := Load(envMap(m))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.PublicURL(c.FQDN("acme")); got != tc.want {
			t.Errorf("%s:%s = %q, want %q", tc.scheme, tc.port, got, tc.want)
		}
	}
}

func TestLoadTokenFile(t *testing.T) {
	m := base()
	delete(m, "PROVISIONER_API_TOKEN")
	p := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(p, []byte("from-file\n"), 0o600)
	m["PROVISIONER_API_TOKEN_FILE"] = p
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.ProvisionerAPIToken != "from-file" {
		t.Errorf("token = %q", c.ProvisionerAPIToken)
	}
}

func TestLoadErrors(t *testing.T) {
	m := base()
	delete(m, "TENANT_URL")
	m["PUBLIC_SCHEME"] = "ftp"
	m["HEADSCALE_MEM_LIMIT"] = "1.5GB"
	m["MAX_CONCURRENT_JOBS"] = "0"
	m["TENANT_EDGE_NETWORK"] = "bad name"
	m["TRAEFIK_TLS"] = "maybe"
	m["TENANT_SUBNET_POOL"] = "198.18.32.1/20"
	m["HEADSCALE_CPUS"] = "0"
	m["HEADSCALE_PIDS_LIMIT"] = "4"
	m["TRAEFIK_TENANT_EDGE_IP"] = "traefik"
	m["TRAEFIK_MIDDLEWARES"] = "bad middleware"
	m["STATE_VOLUME"] = "../x"
	m["STATE_DIR"] = "relative"
	m["HEADSCALE_IMAGE"] = "bad image"
	delete(m, "PROVISIONER_API_TOKEN")
	_, err := Load(envMap(m))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"TENANT_URL", "PUBLIC_SCHEME", "HEADSCALE_MEM_LIMIT", "MAX_CONCURRENT_JOBS", "TENANT_EDGE_NETWORK", "TRAEFIK_TLS",
		"TENANT_SUBNET_POOL", "HEADSCALE_CPUS", "HEADSCALE_PIDS_LIMIT", "TRAEFIK_TENANT_EDGE_IP", "TRAEFIK_MIDDLEWARES", "STATE_VOLUME",
		"STATE_DIR", "HEADSCALE_IMAGE", "PROVISIONER_API_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
	m = base()
	delete(m, "TRAEFIK_TENANT_EDGE_IP")
	if _, err := Load(envMap(m)); err == nil || !strings.Contains(err.Error(), "TRAEFIK_TENANT_EDGE_IP is required") {
		t.Errorf("missing traefik ip: %v", err)
	}
}
