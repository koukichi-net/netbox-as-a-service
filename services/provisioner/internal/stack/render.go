package stack

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

// MCPImage は NetBox MCP サーバー（netboxlabs/netbox-mcp-server、Apache-2.0）。タグと multi-arch の digest（index）で固定する
// （linux/amd64 と linux/arm64 がある）。正本は mcp-image.txt の 1 行で、Makefile の make dev-up / prod-up も同じファイルを読んで
// 先に pull する。上げるときはこのファイルだけを書き換え、環境変数の名前と既定値が変わっていないかを確かめる（docs/operations.md 2.6）
//
//go:embed mcp-image.txt
var mcpImageFile string

var MCPImage = strings.TrimSpace(mcpImageFile)

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"q":  yamlQuote,
	"cq": composeQuote,
}).ParseFS(templateFS, "templates/*.tmpl"))

// yamlQuote は値を YAML の二重引用符の文字列にする（JSON の文字列は YAML としても正しい）。
func yamlQuote(v any) (string, error) {
	b, err := json.Marshal(fmt.Sprint(v))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// composeQuote は compose ファイル用。compose は $ を変数展開するので、$$ にして文字どおりに渡す。
func composeQuote(v any) (string, error) {
	return yamlQuote(strings.ReplaceAll(fmt.Sprint(v), "$", "$$"))
}

// テナントで使う postgres と valkey のイメージ。タグに加えて multi-arch の digest（index）で固定する
// （docker buildx imagetools inspect で調べた値。上げるときは両方を書き換える）。
const (
	PostgresImage = "docker.io/postgres:18-alpine@sha256:0115267ab5a509022df9319c77be365cef335adb71556c75f60f5360ee247e71"
	RedisImage    = "docker.io/valkey/valkey:9.1-alpine@sha256:56729e68bdda139cbd3f6a2538683dc3523325fc5711ea1a379938f1b37893f0"
	// TenantLabel はテナントのコンテナとネットワークに付けるラベル（値は netbox_id）
	TenantLabel = "io.naas.tenant"

	// NetboxService と NetboxPort は compose の netbox のサービス名と待ち受け（netbox-docker の granian）。
	// テナントの網の中では、この名前とポートで netbox に届く
	NetboxService = "netbox"
	NetboxPort    = 8080
	// MCPPort は MCP サーバーの待ち受け（イメージの既定）。MCPPath は streamable HTTP の経路（FastMCP の既定）
	MCPPort = 8000
	MCPPath = "/mcp"
	// MCPService は compose の MCP サーバーのサービス名
	MCPService = "mcp"
)

// Limits はサービス 1 つ分の資源の上限。
type Limits struct {
	Mem            string // mem_limit（上限）
	MemReservation string // mem_reservation（目安。空なら付けない）
	MemSwap        string // memswap_limit（メモリとスワップの合計。空なら付けない）
	CPUs           string
	Pids           int
}

// Tuning はテナントのメモリを抑えるための設定。
type Tuning struct {
	WebWorkers      int // GRANIAN_WORKERS
	WebThreads      int // GRANIAN_BLOCKING_THREADS
	WebBackpressure int // GRANIAN_BACKPRESSURE（0 なら付けず、Granian の既定に任せる）
	MallocArenaMax  int // MALLOC_ARENA_MAX（0 なら付けない）

	PgSharedBuffers      string
	PgMaxConnections     int
	PgWorkMem            string
	PgMaintenanceWorkMem string

	RedisMaxMemory       string // 空なら maxmemory を付けない
	RedisMaxMemoryPolicy string
}

type ComposeData struct {
	Project  string
	NetboxID string
	FQDN     string
	// AllowedHosts は netbox の ALLOWED_HOSTS（空白区切り）
	AllowedHosts string
	NetboxPort   int
	PublicURL    string
	// SecureCookies は NetBox の Cookie（sessionid、csrftoken）に Secure を付けるか。公開 URL が https のときだけ
	SecureCookies bool
	Image         string
	EdgeNetwork   string
	EdgeAlias     string
	Plugins       string // カンマ区切り
	Subnet        string // 空なら網の設定を描かない（この仕組みより前に作ったテナントの網を作り直さないため）
	TenantLabel   string

	Netbox, Worker, Postgres, Redis Limits
	Tuning                          Tuning
	RedisMaxMemory                  string // valkey の書き方（48mb など）

	PostgresImage string
	RedisImage    string

	// MCPEnabled なら NetBox MCP サーバー（サービス mcp）を描く
	MCPEnabled bool
	MCP        Limits
	MCPImage   string
	MCPAlias   string // tenant-edge 網での mcp の別名（Traefik がつなぐ）
	// MCPNetboxURL は mcp が NetBox をテナントの網の中で直接呼ぶ URL（http://netbox:8080/）。
	// Host ヘッダーは netbox になるので、NetBox の ALLOWED_HOSTS に netbox を足す（AllowedHosts）
	MCPNetboxURL string
	// MCPTrustedProxy は mcp（uvicorn）が X-Forwarded-For・X-Forwarded-Proto を信じる相手（tenant-edge 網での Traefik のアドレス）
	MCPTrustedProxy string
	MCPService      string
	MCPPort         int
	MCPPath         string
}

type Params struct {
	NetboxID    string
	FQDN        string
	PublicURL   string
	Image       string
	EdgeNetwork string
	Plugins     []string
	Subnet      string

	Netbox, Worker, Postgres, Redis Limits
	Tuning                          Tuning

	MCPEnabled bool
	MCP        Limits // MCPEnabled のときだけ使う
	// MCPTrustedProxy は tenant-edge 網での Traefik のアドレス（MCPEnabled のときは必須）
	MCPTrustedProxy string
}

func NewComposeData(p Params) (*ComposeData, error) {
	if err := ValidateNetboxID(p.NetboxID); err != nil {
		return nil, err
	}
	for _, k := range p.Plugins {
		if !ValidPluginKey(k) {
			return nil, fmt.Errorf("invalid plugin key %q", k)
		}
	}
	if p.Subnet != "" {
		if _, err := netip.ParsePrefix(p.Subnet); err != nil {
			return nil, fmt.Errorf("invalid subnet %q", p.Subnet)
		}
	}
	limits := map[string]Limits{"netbox": p.Netbox, "netbox-worker": p.Worker, "postgres": p.Postgres, "redis": p.Redis}
	if p.MCPEnabled {
		limits[MCPService] = p.MCP
	}
	for name, l := range limits {
		if l.Mem == "" || l.CPUs == "" || l.Pids <= 0 {
			return nil, fmt.Errorf("%s: resource limits are required", name)
		}
	}
	if p.Tuning.WebWorkers < 1 || p.Tuning.WebThreads < 1 || p.Tuning.WebBackpressure < 0 || p.Tuning.PgMaxConnections < 1 {
		return nil, fmt.Errorf("tuning values are required")
	}
	if p.MCPEnabled {
		if _, err := netip.ParseAddr(p.MCPTrustedProxy); err != nil {
			return nil, fmt.Errorf("mcp: invalid trusted proxy address %q", p.MCPTrustedProxy)
		}
	}
	return &ComposeData{
		Project:  ProjectName(p.NetboxID),
		NetboxID: p.NetboxID,
		FQDN:     p.FQDN,
		// netbox は MCP サーバーがテナントの網の中から呼ぶときの Host（外からは Traefik が Host で振り分けるので届かない）。
		// MCP サーバーの有無にかかわらず入れる（付け外しのたびに netbox を作り直さないため）
		AllowedHosts:    p.FQDN + " " + NetboxService,
		NetboxPort:      NetboxPort,
		PublicURL:       p.PublicURL,
		SecureCookies:   strings.HasPrefix(p.PublicURL, "https://"),
		Image:           p.Image,
		EdgeNetwork:     p.EdgeNetwork,
		EdgeAlias:       EdgeAlias(p.NetboxID),
		Plugins:         strings.Join(p.Plugins, ","),
		Subnet:          p.Subnet,
		TenantLabel:     TenantLabel,
		Netbox:          p.Netbox,
		Worker:          p.Worker,
		Postgres:        p.Postgres,
		Redis:           p.Redis,
		Tuning:          p.Tuning,
		RedisMaxMemory:  valkeyBytes(p.Tuning.RedisMaxMemory),
		PostgresImage:   PostgresImage,
		RedisImage:      RedisImage,
		MCPEnabled:      p.MCPEnabled,
		MCP:             p.MCP,
		MCPImage:        MCPImage,
		MCPAlias:        MCPAlias(p.NetboxID),
		MCPNetboxURL:    fmt.Sprintf("http://%s:%d/", NetboxService, NetboxPort),
		MCPTrustedProxy: p.MCPTrustedProxy,
		MCPService:      MCPService,
		MCPPort:         MCPPort,
		MCPPath:         MCPPath,
	}, nil
}

func RenderCompose(d *ComposeData) ([]byte, error) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "compose.yaml.tmpl", d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// EnvFiles はサービスごとの秘密の env ファイルの中身を返す（ファイル名→中身）。
// 値は英数字だけなので、引用や変数展開を気にしなくてよい。
func EnvFiles(s *Secrets) map[string][]byte {
	line := func(kv ...string) []byte {
		var b strings.Builder
		b.WriteString("# provisioner が作る秘密のファイル。権限は 0600 のままにする\n")
		for i := 0; i+1 < len(kv); i += 2 {
			b.WriteString(kv[i] + "=" + kv[i+1] + "\n")
		}
		return []byte(b.String())
	}
	return map[string][]byte{
		"netbox.env": line(
			"DB_PASSWORD", s.PostgresPassword,
			"REDIS_PASSWORD", s.RedisPassword,
			"REDIS_CACHE_PASSWORD", s.RedisPassword,
			"SECRET_KEY", s.SecretKey,
			"API_TOKEN_PEPPER_1", s.APITokenPepper,
		),
		"postgres.env": line("POSTGRES_PASSWORD", s.PostgresPassword),
		"redis.env":    line("REDIS_PASSWORD", s.RedisPassword),
	}
}

type TraefikData struct {
	Name       string
	Rule       string
	Entrypoint string
	TLS        bool
	ServerURL  string

	// MCP サーバーの経路（MCPEnabled のときだけ描く）。名前は netbox_id に使えない「_」で区切り、
	// ほかのテナントのルーターの名前（tenant-<netbox_id>）とぶつからないようにする
	MCPEnabled   bool
	MCPName      string
	MCPRule      string
	MCPServerURL string
}

// mcpPaths は MCP サーバーへ送るパス。NetBox 本体のルーターはこれを除くので、MCP サーバーが無いテナントでは
// Traefik が 404 を返す（NetBox は /mcp を使っていない。NetBox のログイン画面への転送にしない）
const mcpPaths = "(Path(`" + MCPPath + "`) || PathPrefix(`" + MCPPath + "/`))"

// TraefikParams はテナントの Traefik の設定を描くための値。
type TraefikParams struct {
	NetboxID   string
	FQDN       string
	Entrypoint string
	TLS        bool // ルーターに tls: {} を付けるか（TRAEFIK_TLS）
	MCPEnabled bool // MCP サーバーの経路を描くか
}

func NewTraefikData(p TraefikParams) (*TraefikData, error) {
	if err := ValidateNetboxID(p.NetboxID); err != nil {
		return nil, err
	}
	host := "Host(`" + p.FQDN + "`)"
	return &TraefikData{
		Name:         "tenant-" + p.NetboxID,
		Rule:         host + " && !" + mcpPaths,
		Entrypoint:   p.Entrypoint,
		TLS:          p.TLS,
		ServerURL:    fmt.Sprintf("http://%s:%d", EdgeAlias(p.NetboxID), NetboxPort),
		MCPEnabled:   p.MCPEnabled,
		MCPName:      "tenant-" + p.NetboxID + "_mcp",
		MCPRule:      host + " && " + mcpPaths,
		MCPServerURL: fmt.Sprintf("http://%s:%d", MCPAlias(p.NetboxID), MCPPort),
	}, nil
}

func RenderTraefik(d *TraefikData) ([]byte, error) {
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "traefik.yml.tmpl", d); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// TraefikFileName は TRAEFIK_DYNAMIC_DIR に置くファイルの名前。
func TraefikFileName(netboxID string) string { return "tenant-" + netboxID + ".yml" }

// StackConfig は描画済みの compose から読み取った構成（reconfigure の巻き戻しに使う）。
type StackConfig struct {
	Plugins    []string
	MCPEnabled bool
}

// parseComposeConfig は描画済みの compose から netbox の NAAS_PLUGINS と、MCP サーバーの有無を取り出す。
func parseComposeConfig(b []byte) (*StackConfig, error) {
	var doc struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("compose: %w", err)
	}
	nb, ok := doc.Services["netbox"]
	if !ok {
		return nil, fmt.Errorf("compose: no netbox service")
	}
	raw, ok := nb.Environment["NAAS_PLUGINS"]
	if !ok {
		return nil, fmt.Errorf("compose: NAAS_PLUGINS not found")
	}
	out := &StackConfig{Plugins: []string{}}
	for _, k := range strings.Split(raw, ",") {
		if k = strings.TrimSpace(k); k != "" {
			out.Plugins = append(out.Plugins, k)
		}
	}
	_, out.MCPEnabled = doc.Services[MCPService]
	return out, nil
}

// valkeyBytes は compose の書き方（48m）を valkey の書き方（48mb。m だけだと 1000 単位になる）にする。
func valkeyBytes(v string) string {
	if v == "" {
		return ""
	}
	switch v[len(v)-1] {
	case 'k', 'm', 'g':
		return v + "b"
	}
	return v
}
