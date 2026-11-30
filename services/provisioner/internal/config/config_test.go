package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func base() map[string]string {
	return map[string]string{
		"TENANT_URL":             "http://tenant:8080",
		"NOTIFIER_URL":           "http://notifier:8080/",
		"INTERNAL_API_TOKEN":     "tok",
		"PROVISIONER_API_TOKEN":  "ptok",
		"BASE_DOMAIN":            "naas.localhost",
		"TRAEFIK_DYNAMIC_DIR":    "/dyn",
		"TENANT_EDGE_NETWORK":    "naas_tenant-edge",
		"TRAEFIK_TENANT_EDGE_IP": "198.18.16.2",
		"WORKER_ID":              "w1",
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(envMap(base()))
	if err != nil {
		t.Fatal(err)
	}
	if c.NotifierURL != "http://notifier:8080" || c.StateDir != "/var/lib/naas/tenants" || c.MaxConcurrentJobs != 1 ||
		c.NetboxImage != "naas-netbox:current" || c.TraefikEntrypoint != "websecure" || !c.TraefikTLS || c.PublicScheme != "https" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if got := c.PublicURL(c.FQDN("acme")); got != "https://acme.naas.localhost" {
		t.Errorf("PublicURL = %q", got)
	}
	if c.ProvisionerAPIToken != "ptok" || c.InternalAPIToken != "tok" {
		t.Errorf("tokens: %q %q", c.ProvisionerAPIToken, c.InternalAPIToken)
	}
	if c.TenantSubnetPool.String() != "198.18.0.0/20" {
		t.Errorf("subnet pool = %s", c.TenantSubnetPool)
	}
	l := c.Limits
	if l.Netbox.CPUs != "1.0" || l.Worker.CPUs != "0.5" || l.Postgres.CPUs != "0.5" || l.Redis.CPUs != "0.25" ||
		l.Netbox.Pids != 512 || l.Worker.Pids != 512 || l.Postgres.Pids != 256 || l.Redis.Pids != 128 ||
		l.Netbox.Mem == "" || l.Netbox.MemReservation == "" || l.Netbox.MemSwap != "" {
		t.Errorf("limits = %+v", l)
	}
	if l.MCP.Mem != "192m" || l.MCP.MemReservation != "96m" || l.MCP.CPUs != "0.25" || l.MCP.Pids != 64 || l.MCP.MemSwap != "" {
		t.Errorf("mcp limits = %+v", l.MCP)
	}
	tu := c.Tuning
	if tu.WebWorkers != 1 || tu.WebThreads != 2 || tu.WebBackpressure != 0 || tu.PgSharedBuffers != "32MB" || tu.PgMaxConnections != 30 ||
		tu.RedisMaxMemory != "48m" || tu.RedisMaxMemoryPolicy != "volatile-lru" {
		t.Errorf("tuning = %+v", tu)
	}
}

func TestLoadLimitOverrides(t *testing.T) {
	m := base()
	m["NETBOX_MEM_LIMIT"] = "2g"
	m["WORKER_MEMSWAP_LIMIT"] = "1g"
	m["REDIS_CPUS"] = "0.1"
	m["POSTGRES_PIDS_LIMIT"] = "100"
	m["MCP_MEM_LIMIT"] = "256m"
	m["MCP_CPUS"] = "0.5"
	m["REDIS_MAXMEMORY"] = ""
	m["TENANT_SUBNET_POOL"] = "198.19.0.0/24"
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.Netbox.Mem != "2g" || c.Limits.Worker.MemSwap != "1g" || c.Limits.Redis.CPUs != "0.1" || c.Limits.Postgres.Pids != 100 ||
		c.Limits.MCP.Mem != "256m" || c.Limits.MCP.CPUs != "0.5" || c.TenantSubnetPool.String() != "198.19.0.0/24" {
		t.Errorf("overrides not applied: %+v %s", c.Limits, c.TenantSubnetPool)
	}
}

func TestLoadPublicPort(t *testing.T) {
	m := base()
	m["PUBLIC_SCHEME"] = "http"
	m["PUBLIC_PORT"] = "8080"
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.PublicURL("a.naas.localhost"); got != "http://a.naas.localhost:8080" {
		t.Errorf("PublicURL = %q", got)
	}
	m["PUBLIC_PORT"] = "80"
	c, _ = Load(envMap(m))
	if got := c.PublicURL("a.naas.localhost"); got != "http://a.naas.localhost" {
		t.Errorf("PublicURL with default port = %q", got)
	}
}

func TestLoadTokenFile(t *testing.T) {
	m := base()
	delete(m, "INTERNAL_API_TOKEN")
	p := filepath.Join(t.TempDir(), "tok")
	os.WriteFile(p, []byte("from-file\n"), 0o600)
	m["INTERNAL_API_TOKEN_FILE"] = p
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalAPIToken != "from-file" {
		t.Errorf("token = %q", c.InternalAPIToken)
	}
}

func TestLoadWebBackpressure(t *testing.T) {
	m := base()
	m["NETBOX_WEB_BACKPRESSURE"] = "512"
	c, err := Load(envMap(m))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tuning.WebBackpressure != 512 {
		t.Errorf("WebBackpressure = %d", c.Tuning.WebBackpressure)
	}
	// Traefik が開いたままにする接続で埋まる小さな値は断る（本番で起きた 2 も）
	for _, v := range []string{"2", "64", "255"} {
		m["NETBOX_WEB_BACKPRESSURE"] = v
		if _, err := Load(envMap(m)); err == nil || !strings.Contains(err.Error(), "NETBOX_WEB_BACKPRESSURE") {
			t.Errorf("NETBOX_WEB_BACKPRESSURE=%s: err = %v", v, err)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	m := base()
	delete(m, "TENANT_URL")
	m["PUBLIC_SCHEME"] = "ftp"
	m["NETBOX_MEM_LIMIT"] = "1.5GB"
	m["MAX_CONCURRENT_JOBS"] = "0"
	m["TENANT_EDGE_NETWORK"] = "bad name"
	m["TRAEFIK_TLS"] = "maybe"
	m["TENANT_SUBNET_POOL"] = "198.18.0.1/20"
	m["NETBOX_CPUS"] = "0"
	m["POSTGRES_SHARED_BUFFERS"] = "32"
	m["REDIS_MAXMEMORY_POLICY"] = "evict-everything"
	m["MCP_PIDS_LIMIT"] = "4"
	m["TRAEFIK_TENANT_EDGE_IP"] = "traefik"
	delete(m, "PROVISIONER_API_TOKEN")
	_, err := Load(envMap(m))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"TENANT_URL", "PUBLIC_SCHEME", "NETBOX_MEM_LIMIT", "MAX_CONCURRENT_JOBS", "TENANT_EDGE_NETWORK", "TRAEFIK_TLS",
		"TENANT_SUBNET_POOL", "NETBOX_CPUS", "POSTGRES_SHARED_BUFFERS", "REDIS_MAXMEMORY_POLICY", "MCP_PIDS_LIMIT", "TRAEFIK_TENANT_EDGE_IP", "PROVISIONER_API_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}
