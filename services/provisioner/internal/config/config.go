// Package config は環境変数から provisioner の設定を読む。
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
)

type Config struct {
	ListenAddr  string
	TenantURL   string
	NotifierURL string
	// tenant を呼ぶときのトークンと、notifier を呼ぶときのトークン
	ProvisionerAPIToken string
	InternalAPIToken    string

	BaseDomain   string
	PublicScheme string
	PublicPort   string

	StateDir          string
	TraefikDynamicDir string
	TraefikEntrypoint string
	TraefikTLS        bool
	TraefikProbeURL   string
	TenantEdgeNetwork string
	TenantSubnetPool  netip.Prefix
	// TraefikTenantEdgeIP は TENANT_EDGE_NETWORK での Traefik のアドレス。MCP サーバー（uvicorn）が
	// X-Forwarded-For・X-Forwarded-Proto を信じる相手として渡す（FORWARDED_ALLOW_IPS）
	TraefikTenantEdgeIP string

	NetboxImage       string
	PluginCatalogFile string
	MaxConcurrentJobs int
	WorkerID          string

	// テナントの各サービスの資源の上限と、メモリを抑える設定
	Limits Limits
	Tuning stack.Tuning

	// 以下は設計書にない補助の設定（省略時は設計書どおりの値）
	ClaimInterval     time.Duration
	HeartbeatInterval time.Duration
	HealthTimeout     time.Duration
	ProbeTimeout      time.Duration
	DockerBin         string
}

// Limits はテナントのサービスごとの資源の上限（compose の mem_limit など）。
type Limits struct {
	Netbox, Worker, Postgres, Redis stack.Limits
	// MCP は NetBox MCP サーバー（mcp_enabled のテナントだけで動く）
	MCP stack.Limits
}

var (
	memLimitRe = regexp.MustCompile(`^[0-9]+[bkmg]?$`)
	cpusRe     = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	pgSizeRe   = regexp.MustCompile(`^[0-9]+(kB|MB|GB)$`)
	policyRe   = regexp.MustCompile(`^(noeviction|allkeys-lru|allkeys-lfu|allkeys-random|volatile-lru|volatile-lfu|volatile-random|volatile-ttl)$`)
)

// minWebBackpressure は NETBOX_WEB_BACKPRESSURE に指定できる最小の値。Traefik は上流ごとに
// 開いたままの接続を最大 200 本（maxIdleConnsPerHost の既定）持つので、それより大きくする。
const minWebBackpressure = 256

// Load は環境変数を読み、検査した設定を返す。getenv は os.Getenv を差し替えられるようにしたもの。
func Load(getenv func(string) string) (*Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var errs []error
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	// 秘密の値は KEY か KEY_FILE で受け取る
	secret := func(key string) string {
		if v := getenv(key); v != "" {
			return strings.TrimSpace(v)
		}
		if p := strings.TrimSpace(getenv(key + "_FILE")); p != "" {
			b, err := os.ReadFile(p)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s_FILE: %w", key, err))
				return ""
			}
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	required := func(key, v string) {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required", key))
		}
	}
	boolean := func(key string, def bool) bool {
		v := get(key, "")
		if v == "" {
			return def
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid bool %q", key, v))
			return def
		}
		return b
	}
	integer := func(key string, def, min int) int {
		v := get(key, "")
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < min {
			errs = append(errs, fmt.Errorf("%s: invalid integer %q", key, v))
			return def
		}
		return n
	}
	duration := func(key string, def time.Duration) time.Duration {
		v := get(key, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q", key, v))
			return def
		}
		return d
	}

	hostname, _ := os.Hostname()
	c := &Config{
		ListenAddr:          get("LISTEN_ADDR", ":8080"),
		TenantURL:           strings.TrimRight(get("TENANT_URL", ""), "/"),
		NotifierURL:         strings.TrimRight(get("NOTIFIER_URL", ""), "/"),
		InternalAPIToken:    secret("INTERNAL_API_TOKEN"),
		ProvisionerAPIToken: secret("PROVISIONER_API_TOKEN"),
		BaseDomain:          strings.ToLower(strings.Trim(get("BASE_DOMAIN", ""), ".")),
		PublicScheme:        strings.ToLower(get("PUBLIC_SCHEME", "https")),
		PublicPort:          get("PUBLIC_PORT", ""),
		StateDir:            get("STATE_DIR", "/var/lib/naas/tenants"),
		TraefikDynamicDir:   get("TRAEFIK_DYNAMIC_DIR", ""),
		TraefikEntrypoint:   get("TRAEFIK_ENTRYPOINT", "websecure"),
		TraefikTLS:          boolean("TRAEFIK_TLS", true),
		TraefikProbeURL:     strings.TrimRight(get("TRAEFIK_PROBE_URL", ""), "/"),
		TenantEdgeNetwork:   get("TENANT_EDGE_NETWORK", ""),
		TraefikTenantEdgeIP: get("TRAEFIK_TENANT_EDGE_IP", ""),
		NetboxImage:         get("NETBOX_IMAGE", "naas-netbox:current"),
		PluginCatalogFile:   get("PLUGIN_CATALOG_FILE", ""),
		MaxConcurrentJobs:   integer("MAX_CONCURRENT_JOBS", 1, 1),
		WorkerID:            get("WORKER_ID", hostname),
		ClaimInterval:       duration("CLAIM_INTERVAL", 3*time.Second),
		HeartbeatInterval:   duration("HEARTBEAT_INTERVAL", 30*time.Second),
		HealthTimeout:       duration("HEALTH_TIMEOUT", 30*time.Minute),
		ProbeTimeout:        duration("PROBE_TIMEOUT", 2*time.Minute),
		DockerBin:           get("DOCKER_BIN", "docker"),
	}

	required("TENANT_URL", c.TenantURL)
	required("NOTIFIER_URL", c.NotifierURL)
	required("INTERNAL_API_TOKEN", c.InternalAPIToken)
	required("PROVISIONER_API_TOKEN", c.ProvisionerAPIToken)
	required("BASE_DOMAIN", c.BaseDomain)
	required("TRAEFIK_DYNAMIC_DIR", c.TraefikDynamicDir)
	required("TENANT_EDGE_NETWORK", c.TenantEdgeNetwork)
	required("TRAEFIK_TENANT_EDGE_IP", c.TraefikTenantEdgeIP)
	if c.TraefikTenantEdgeIP != "" {
		if _, err := netip.ParseAddr(c.TraefikTenantEdgeIP); err != nil {
			errs = append(errs, fmt.Errorf("TRAEFIK_TENANT_EDGE_IP: invalid IP address %q", c.TraefikTenantEdgeIP))
		}
	}
	required("WORKER_ID", c.WorkerID)

	for key, v := range map[string]string{"TENANT_URL": c.TenantURL, "NOTIFIER_URL": c.NotifierURL, "TRAEFIK_PROBE_URL": c.TraefikProbeURL} {
		if v == "" {
			continue
		}
		if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s: invalid URL %q", key, v))
		}
	}
	if c.PublicScheme != "http" && c.PublicScheme != "https" {
		errs = append(errs, fmt.Errorf("PUBLIC_SCHEME must be http or https"))
	}
	if c.PublicPort != "" {
		if n, err := strconv.Atoi(c.PublicPort); err != nil || n < 1 || n > 65535 {
			errs = append(errs, fmt.Errorf("PUBLIC_PORT: invalid port %q", c.PublicPort))
		}
	}
	if !regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`).MatchString(c.BaseDomain) && c.BaseDomain != "" {
		errs = append(errs, fmt.Errorf("BASE_DOMAIN: invalid domain %q", c.BaseDomain))
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(c.TraefikEntrypoint) {
		errs = append(errs, fmt.Errorf("TRAEFIK_ENTRYPOINT: invalid name %q", c.TraefikEntrypoint))
	}
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`).MatchString(c.TenantEdgeNetwork) && c.TenantEdgeNetwork != "" {
		errs = append(errs, fmt.Errorf("TENANT_EDGE_NETWORK: invalid name %q", c.TenantEdgeNetwork))
	}
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:@-]*$`).MatchString(c.NetboxImage) {
		errs = append(errs, fmt.Errorf("NETBOX_IMAGE: invalid image reference %q", c.NetboxImage))
	}
	pool := get("TENANT_SUBNET_POOL", "198.18.0.0/20")
	if p, err := netip.ParsePrefix(pool); err != nil || !p.Addr().Is4() || p.Bits() > 28 || p.Masked() != p {
		errs = append(errs, fmt.Errorf("TENANT_SUBNET_POOL: invalid IPv4 prefix %q (/28 以上の大きさで、ネットワークアドレスから書く)", pool))
	} else {
		c.TenantSubnetPool = p
	}

	mem := func(key, def string, optional bool) string {
		v := strings.ToLower(get(key, def))
		if v == "" && optional {
			return ""
		}
		if !memLimitRe.MatchString(v) {
			errs = append(errs, fmt.Errorf("%s: invalid value %q (例 512m)", key, v))
		}
		return v
	}
	// 既定値は「定常は小さく、初回のマイグレーションのときだけ多く使う」実測から決めた（docs/design.md 6 章）
	limits := func(prefix, limit, reservation, cpus string, pids int) stack.Limits {
		l := stack.Limits{
			Mem:            mem(prefix+"_MEM_LIMIT", limit, false),
			MemReservation: mem(prefix+"_MEM_RESERVATION", reservation, true),
			MemSwap:        mem(prefix+"_MEMSWAP_LIMIT", "", true),
			CPUs:           get(prefix+"_CPUS", cpus),
			Pids:           integer(prefix+"_PIDS_LIMIT", pids, 16),
		}
		if !cpusRe.MatchString(l.CPUs) || strings.Trim(l.CPUs, "0.") == "" {
			errs = append(errs, fmt.Errorf("%s_CPUS: invalid value %q (例 0.5)", prefix, l.CPUs))
		}
		return l
	}
	c.Limits = Limits{
		// netbox の上限は、プラグイン 11 個の初回マイグレーションの最大（ページキャッシュ込みで 1140〜1295MiB）に余裕を足した値。定常は 320〜410MiB
		Netbox:   limits("NETBOX", "1536m", "384m", "1.0", 512),
		Worker:   limits("WORKER", "512m", "320m", "0.5", 512),
		Postgres: limits("POSTGRES", "256m", "96m", "0.5", 256),
		Redis:    limits("REDIS", "96m", "16m", "0.25", 128),
		// MCP サーバーは放置で約 81〜84MiB、ツールを 100 回呼んだあとで約 91MiB、最大（memory.peak）で約 103MiB（docs/design.md 6 章）
		MCP: limits("MCP", "192m", "96m", "0.25", 64),
	}
	pgSize := func(key, def string) string {
		v := get(key, def)
		if !pgSizeRe.MatchString(v) {
			errs = append(errs, fmt.Errorf("%s: invalid value %q (例 32MB)", key, v))
		}
		return v
	}
	// NETBOX_WEB_BACKPRESSURE が 0（既定）なら GRANIAN_BACKPRESSURE を渡さず、Granian の既定（backlog / workers = 1024）に
	// 任せる。backpressure は同時に受け付ける「接続」の上限で、Traefik が開いたままにする接続も数えるため、小さくすると
	// 新しい接続を受け付けなくなる。同時に処理する要求は NETBOX_WEB_THREADS で抑える（docs/design.md 6 章）
	c.Tuning = stack.Tuning{
		WebWorkers:           integer("NETBOX_WEB_WORKERS", 1, 1),
		WebThreads:           integer("NETBOX_WEB_THREADS", 2, 1),
		WebBackpressure:      integer("NETBOX_WEB_BACKPRESSURE", 0, 0),
		MallocArenaMax:       integer("NETBOX_MALLOC_ARENA_MAX", 2, 0),
		PgSharedBuffers:      pgSize("POSTGRES_SHARED_BUFFERS", "32MB"),
		PgMaxConnections:     integer("POSTGRES_MAX_CONNECTIONS", 30, 5),
		PgWorkMem:            pgSize("POSTGRES_WORK_MEM", "2MB"),
		PgMaintenanceWorkMem: pgSize("POSTGRES_MAINTENANCE_WORK_MEM", "32MB"),
		RedisMaxMemory:       mem("REDIS_MAXMEMORY", "48m", true),
		RedisMaxMemoryPolicy: get("REDIS_MAXMEMORY_POLICY", "volatile-lru"),
	}
	if n := c.Tuning.WebBackpressure; n != 0 && n < minWebBackpressure {
		errs = append(errs, fmt.Errorf("NETBOX_WEB_BACKPRESSURE: %d is too small (未設定にするか、%d 以上にする)", n, minWebBackpressure))
	}
	if !policyRe.MatchString(c.Tuning.RedisMaxMemoryPolicy) {
		errs = append(errs, fmt.Errorf("REDIS_MAXMEMORY_POLICY: invalid value %q", c.Tuning.RedisMaxMemoryPolicy))
	}
	return c, errors.Join(errs...)
}

// PublicURL は netbox_id の公開 URL（末尾のスラッシュなし）を返す。
func (c *Config) PublicURL(fqdn string) string {
	host := fqdn
	if c.PublicPort != "" && !((c.PublicScheme == "https" && c.PublicPort == "443") || (c.PublicScheme == "http" && c.PublicPort == "80")) {
		host += ":" + c.PublicPort
	}
	return c.PublicScheme + "://" + host
}

// FQDN は netbox_id の FQDN を返す。netbox_id は検査済みであること。
func (c *Config) FQDN(netboxID string) string {
	return netboxID + "." + c.BaseDomain
}
