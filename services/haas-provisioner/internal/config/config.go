// Package config は環境変数から haas-provisioner の設定を読む。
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

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
)

type Config struct {
	ListenAddr  string
	TenantURL   string
	NotifierURL string
	// haas-tenant を呼ぶときのトークンと、notifier を呼ぶときのトークン
	ProvisionerAPIToken string
	InternalAPIToken    string

	BaseDomain   string
	PublicScheme string
	PublicPort   string

	StateDir string
	// StateVolume は STATE_DIR をマウントしている名前付きボリューム。テナントのコンテナに config.yaml の
	// ディレクトリを渡すのに使う。空なら起動時に自分のコンテナのマウントから調べる（main）
	StateVolume       string
	TraefikDynamicDir string
	TraefikEntrypoint string
	TraefikTLS        bool
	TraefikProbeURL   string
	// TraefikMiddlewares はテナントのルーターに付けるミドルウェア（deploy/traefik/haas.*.yml で定義される）
	TraefikMiddlewares []string
	TenantEdgeNetwork  string
	TenantSubnetPool   netip.Prefix
	// TraefikTenantEdgeIP は TENANT_EDGE_NETWORK での Traefik のアドレス。Headscale の trusted_proxies に入れる
	TraefikTenantEdgeIP netip.Addr

	HeadscaleImage    string
	MaxConcurrentJobs int
	WorkerID          string

	// テナントの Headscale の資源の上限
	Limits stack.Limits

	// 以下は設計書にない補助の設定（省略時は設計書どおりの値）
	ClaimInterval     time.Duration
	HeartbeatInterval time.Duration
	HealthTimeout     time.Duration
	ProbeTimeout      time.Duration
	DockerBin         string
}

var (
	memLimitRe   = regexp.MustCompile(`^[0-9]+[bkmg]?$`)
	cpusRe       = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	middlewareRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(@[a-z]+)?$`)
	domainRe     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	nameRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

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
		StateDir:            get("STATE_DIR", "/var/lib/haas/tenants"),
		StateVolume:         get("STATE_VOLUME", ""),
		TraefikDynamicDir:   get("TRAEFIK_DYNAMIC_DIR", ""),
		TraefikEntrypoint:   get("TRAEFIK_ENTRYPOINT", "websecure"),
		TraefikTLS:          boolean("TRAEFIK_TLS", true),
		TraefikProbeURL:     strings.TrimRight(get("TRAEFIK_PROBE_URL", ""), "/"),
		TenantEdgeNetwork:   get("TENANT_EDGE_NETWORK", ""),
		HeadscaleImage:      get("HEADSCALE_IMAGE", stack.HeadscaleImage),
		MaxConcurrentJobs:   integer("MAX_CONCURRENT_JOBS", 1, 1),
		WorkerID:            get("WORKER_ID", hostname),
		ClaimInterval:       duration("CLAIM_INTERVAL", 3*time.Second),
		HeartbeatInterval:   duration("HEARTBEAT_INTERVAL", 30*time.Second),
		// Headscale は数秒で起動する。起動時に DERP の一覧と（設定があれば）OIDC の発行元を取りに行くので、その分を見込む
		HealthTimeout: duration("HEALTH_TIMEOUT", 3*time.Minute),
		ProbeTimeout:  duration("PROBE_TIMEOUT", 2*time.Minute),
		DockerBin:     get("DOCKER_BIN", "docker"),
	}

	required("TENANT_URL", c.TenantURL)
	required("NOTIFIER_URL", c.NotifierURL)
	required("INTERNAL_API_TOKEN", c.InternalAPIToken)
	required("PROVISIONER_API_TOKEN", c.ProvisionerAPIToken)
	required("BASE_DOMAIN", c.BaseDomain)
	required("TRAEFIK_DYNAMIC_DIR", c.TraefikDynamicDir)
	required("TENANT_EDGE_NETWORK", c.TenantEdgeNetwork)
	required("WORKER_ID", c.WorkerID)

	if v := get("TRAEFIK_TENANT_EDGE_IP", ""); v == "" {
		errs = append(errs, errors.New("TRAEFIK_TENANT_EDGE_IP is required"))
	} else if a, err := netip.ParseAddr(v); err != nil {
		errs = append(errs, fmt.Errorf("TRAEFIK_TENANT_EDGE_IP: invalid IP address %q", v))
	} else {
		c.TraefikTenantEdgeIP = a
	}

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
	if c.BaseDomain != "" && !domainRe.MatchString(c.BaseDomain) {
		errs = append(errs, fmt.Errorf("BASE_DOMAIN: invalid domain %q", c.BaseDomain))
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).MatchString(c.TraefikEntrypoint) {
		errs = append(errs, fmt.Errorf("TRAEFIK_ENTRYPOINT: invalid name %q", c.TraefikEntrypoint))
	}
	if c.TenantEdgeNetwork != "" && !nameRe.MatchString(c.TenantEdgeNetwork) {
		errs = append(errs, fmt.Errorf("TENANT_EDGE_NETWORK: invalid name %q", c.TenantEdgeNetwork))
	}
	if c.StateVolume != "" && !nameRe.MatchString(c.StateVolume) {
		errs = append(errs, fmt.Errorf("STATE_VOLUME: invalid name %q", c.StateVolume))
	}
	if !strings.HasPrefix(c.StateDir, "/") {
		errs = append(errs, fmt.Errorf("STATE_DIR must be an absolute path"))
	}
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:@-]*$`).MatchString(c.HeadscaleImage) {
		errs = append(errs, fmt.Errorf("HEADSCALE_IMAGE: invalid image reference %q", c.HeadscaleImage))
	}
	// テナントのルーターに付けるミドルウェア（カンマ区切り。既定は deploy/traefik/haas.*.yml の haas-tenant-headers）
	for _, m := range strings.Split(get("TRAEFIK_MIDDLEWARES", "haas-tenant-headers@file"), ",") {
		if m = strings.TrimSpace(m); m == "" {
			continue
		}
		if !middlewareRe.MatchString(m) {
			errs = append(errs, fmt.Errorf("TRAEFIK_MIDDLEWARES: invalid name %q", m))
			continue
		}
		c.TraefikMiddlewares = append(c.TraefikMiddlewares, m)
	}
	// NaaS のプール（198.18.0.0/20）と重ねない（docs/haas-design.md 2.1）
	pool := get("TENANT_SUBNET_POOL", "198.18.32.0/20")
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
			errs = append(errs, fmt.Errorf("%s: invalid value %q (例 128m)", key, v))
		}
		return v
	}
	// 既定値は docs/haas-design.md 3.1（待機中は 15〜20MiB の実測）
	c.Limits = stack.Limits{
		Mem:            mem("HEADSCALE_MEM_LIMIT", "128m", false),
		MemReservation: mem("HEADSCALE_MEM_RESERVATION", "32m", true),
		MemSwap:        mem("HEADSCALE_MEMSWAP_LIMIT", "", true),
		CPUs:           get("HEADSCALE_CPUS", "0.5"),
		Pids:           integer("HEADSCALE_PIDS_LIMIT", 128, 16),
	}
	if !cpusRe.MatchString(c.Limits.CPUs) || strings.Trim(c.Limits.CPUs, "0.") == "" {
		errs = append(errs, fmt.Errorf("HEADSCALE_CPUS: invalid value %q (例 0.5)", c.Limits.CPUs))
	}
	return c, errors.Join(errs...)
}

// PublicURL は FQDN の公開 URL（末尾のスラッシュなし）を返す。Headscale の server_url になる。
func (c *Config) PublicURL(fqdn string) string {
	host := fqdn
	if c.PublicPort != "" && !((c.PublicScheme == "https" && c.PublicPort == "443") || (c.PublicScheme == "http" && c.PublicPort == "80")) {
		host += ":" + c.PublicPort
	}
	return c.PublicScheme + "://" + host
}

// FQDN は headscale_id の FQDN を返す。headscale_id は検査済みであること。
func (c *Config) FQDN(id string) string {
	return id + "." + c.BaseDomain
}
