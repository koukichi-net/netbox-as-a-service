package stack

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"
)

var update = flag.Bool("update", false, "ゴールデンファイルを書き直す")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (go test -update で作る): %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("%s が一致しない\n--- got ---\n%s", name, got)
	}
}

func testParams() Params {
	return Params{
		NetboxID:    "acme-net",
		FQDN:        "acme-net.naas.example.com",
		PublicURL:   "https://acme-net.naas.example.com",
		Image:       "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		EdgeNetwork: "naas_tenant-edge",
		Plugins:     []string{"netbox_bgp", "netbox_dns"},
		Subnet:      "198.18.0.16/28",
		Netbox:      Limits{Mem: "1024m", MemReservation: "320m", CPUs: "1.0", Pids: 512},
		Worker:      Limits{Mem: "512m", MemReservation: "192m", MemSwap: "1g", CPUs: "0.5", Pids: 512},
		Postgres:    Limits{Mem: "256m", MemReservation: "64m", CPUs: "0.5", Pids: 256},
		Redis:       Limits{Mem: "96m", CPUs: "0.25", Pids: 128},
		Tuning: Tuning{WebWorkers: 1, WebThreads: 2, MallocArenaMax: 2,
			PgSharedBuffers: "32MB", PgMaxConnections: 30, PgWorkMem: "2MB", PgMaintenanceWorkMem: "32MB",
			RedisMaxMemory: "48m", RedisMaxMemoryPolicy: "volatile-lru"},
		MCPEnabled:      true,
		MCP:             Limits{Mem: "192m", MemReservation: "96m", CPUs: "0.25", Pids: 64},
		MCPTrustedProxy: "198.18.16.2",
	}
}

func TestRenderComposeBackpressure(t *testing.T) {
	p := testParams()
	p.Tuning.WebBackpressure = 512
	d, err := NewComposeData(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RenderCompose(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "    GRANIAN_BACKPRESSURE: \"512\"\n") {
		t.Errorf("GRANIAN_BACKPRESSURE is not rendered:\n%s", got)
	}
}

// NetBox の Cookie の Secure は、公開 URL が https のときだけ付ける（開発の http で付けるとログインできない）
func TestRenderComposeSecureCookies(t *testing.T) {
	for _, tc := range []struct {
		url  string
		want bool
	}{{"https://acme-net.naas.example.com", true}, {"http://acme-net.naas.localhost:8080", false}} {
		p := testParams()
		p.PublicURL = tc.url
		d, err := NewComposeData(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := RenderCompose(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"SESSION_COOKIE_SECURE", "CSRF_COOKIE_SECURE"} {
			has := strings.Contains(string(got), "    "+k+": \"true\"\n")
			if has != tc.want {
				t.Errorf("%s: %s = %v（期待 %v）", tc.url, k, has, tc.want)
			}
		}
	}
}

func TestRenderComposeGolden(t *testing.T) {
	d, err := NewComposeData(testParams())
	if err != nil {
		t.Fatal(err)
	}
	got, err := RenderCompose(d)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "compose.golden.yaml", got)

	// YAML として読めて、要の値が入っていること
	var doc struct {
		Name     string `yaml:"name"`
		Services map[string]struct {
			Image       string            `yaml:"image"`
			Environment map[string]string `yaml:"environment"`
			EnvFile     []string          `yaml:"env_file"`
			Volumes     []string          `yaml:"volumes"`
			Networks    map[string]struct {
				Aliases []string `yaml:"aliases"`
			} `yaml:"networks"`
			MemLimit    string            `yaml:"mem_limit"`
			MemReserve  string            `yaml:"mem_reservation"`
			CPUs        string            `yaml:"cpus"`
			PidsLimit   int               `yaml:"pids_limit"`
			SecurityOpt []string          `yaml:"security_opt"`
			CapDrop     []string          `yaml:"cap_drop"`
			Labels      map[string]string `yaml:"labels"`
			Command     []string          `yaml:"command"`
			Restart     string            `yaml:"restart"`
			User        string            `yaml:"user"`
			ReadOnly    bool              `yaml:"read_only"`
			Logging     struct {
				Driver  string            `yaml:"driver"`
				Options map[string]string `yaml:"options"`
			} `yaml:"logging"`
		} `yaml:"services"`
		Networks map[string]struct {
			Name     string            `yaml:"name"`
			External bool              `yaml:"external"`
			Labels   map[string]string `yaml:"labels"`
			IPAM     struct {
				Config []struct {
					Subnet string `yaml:"subnet"`
				} `yaml:"config"`
			} `yaml:"ipam"`
		} `yaml:"networks"`
	}
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatalf("compose is not valid YAML: %v", err)
	}
	if doc.Name != "naas-t-acme-net" {
		t.Errorf("name = %q", doc.Name)
	}
	if len(doc.Services) != 5 {
		t.Errorf("services = %d, want 5", len(doc.Services))
	}
	nb := doc.Services["netbox"]
	if got := nb.Networks["edge"].Aliases; len(got) != 1 || got[0] != "naas-t-acme-net-netbox" {
		t.Errorf("edge alias = %v", got)
	}
	// テナントの網では netbox に別名を付けない（付けると、テナントの中から自分の公開 URL が netbox コンテナに解決される）
	if got := nb.Networks["default"].Aliases; len(got) != 0 {
		t.Errorf("default alias must not be set: %v", got)
	}
	// MCP サーバーは http://netbox:8080/ で呼ぶので、ALLOWED_HOSTS に netbox を入れる
	if nb.Environment["ALLOWED_HOSTS"] != "acme-net.naas.example.com netbox" {
		t.Errorf("ALLOWED_HOSTS = %q", nb.Environment["ALLOWED_HOSTS"])
	}
	mcp := doc.Services["mcp"]
	if got := mcp.Networks["edge"].Aliases; len(got) != 1 || got[0] != "naas-t-acme-net-mcp" {
		t.Errorf("mcp edge alias = %v", got)
	}
	if _, ok := mcp.Networks["default"]; !ok {
		t.Errorf("mcp must join the tenant network: %v", mcp.Networks)
	}
	if mcp.Image != MCPImage || mcp.User != "10001:10001" || !mcp.ReadOnly || mcp.MemLimit != "192m" || mcp.PidsLimit != 64 {
		t.Errorf("mcp = %+v", mcp)
	}
	if mcp.Environment["NETBOX_URL"] != "http://netbox:8080/" || mcp.Environment["FORWARDED_ALLOW_IPS"] != "198.18.16.2" ||
		mcp.Environment["TOKEN_PASSTHROUGH"] != "true" ||
		mcp.Environment["TRANSPORT"] != "http" || mcp.Environment["PORT"] != "8000" || mcp.Environment["FASTMCP_CHECK_FOR_UPDATES"] != "off" {
		t.Errorf("mcp env = %v", mcp.Environment)
	}
	// MCP サーバーには NetBox のトークンを持たせない（利用者のトークンをそのまま渡す）
	for _, k := range []string{"NETBOX_TOKEN", "MCP_AUTH_TOKEN"} {
		if _, ok := mcp.Environment[k]; ok {
			t.Errorf("mcp must not have %s", k)
		}
	}
	if len(mcp.EnvFile) != 0 {
		t.Errorf("mcp must not read secrets: %v", mcp.EnvFile)
	}
	if nb.Environment["NAAS_PLUGINS"] != "netbox_bgp,netbox_dns" {
		t.Errorf("NAAS_PLUGINS = %q", nb.Environment["NAAS_PLUGINS"])
	}
	// プラグインの設定はイメージに焼き込んだカタログが正本なので、compose では渡さない
	if _, ok := nb.Environment["NAAS_PLUGINS_CONFIG"]; ok {
		t.Error("NAAS_PLUGINS_CONFIG must not be rendered")
	}
	if nb.Environment["GRANIAN_WORKERS"] != "1" || nb.Environment["GRANIAN_BLOCKING_THREADS"] != "2" || nb.Environment["MALLOC_ARENA_MAX"] != "2" {
		t.Errorf("tuning env = %v", nb.Environment)
	}
	// backpressure は接続の数を絞るので、既定では渡さない（Granian の既定に任せる）
	if _, ok := nb.Environment["GRANIAN_BACKPRESSURE"]; ok {
		t.Errorf("GRANIAN_BACKPRESSURE must not be rendered by default: %v", nb.Environment)
	}
	if pg := doc.Services["postgres"]; !strings.Contains(strings.Join(pg.Command, " "), "-c shared_buffers=32MB -c max_connections=30") {
		t.Errorf("postgres command = %v", pg.Command)
	}
	if rd := doc.Services["redis"]; !strings.Contains(strings.Join(rd.Command, " "), "--maxmemory 48mb --maxmemory-policy volatile-lru") {
		t.Errorf("redis command = %v", rd.Command)
	}
	if def := doc.Networks["default"]; len(def.IPAM.Config) != 1 || def.IPAM.Config[0].Subnet != "198.18.0.16/28" || def.Labels["io.naas.tenant"] != "acme-net" {
		t.Errorf("default network = %+v", def)
	}
	if nb.Environment["ALLOWED_HOSTS"] != "acme-net.naas.example.com netbox" || nb.Environment["CSRF_TRUSTED_ORIGINS"] != "https://acme-net.naas.example.com" {
		t.Errorf("hosts = %q / %q", nb.Environment["ALLOWED_HOSTS"], nb.Environment["CSRF_TRUSTED_ORIGINS"])
	}
	for name, s := range doc.Services {
		if s.Restart != "unless-stopped" {
			t.Errorf("%s: restart = %q", name, s.Restart)
		}
		// 全サービスに資源の上限と権限の制限があること
		if s.MemLimit == "" || s.CPUs == "" || s.PidsLimit <= 0 {
			t.Errorf("%s: limits mem=%q cpus=%q pids=%d", name, s.MemLimit, s.CPUs, s.PidsLimit)
		}
		if len(s.SecurityOpt) != 1 || s.SecurityOpt[0] != "no-new-privileges:true" {
			t.Errorf("%s: security_opt = %v", name, s.SecurityOpt)
		}
		if len(s.CapDrop) != 1 || s.CapDrop[0] != "ALL" {
			t.Errorf("%s: cap_drop = %v", name, s.CapDrop)
		}
		if s.Labels["io.naas.tenant"] != "acme-net" {
			t.Errorf("%s: labels = %v", name, s.Labels)
		}
		if strings.Contains(s.Image, ":") && !strings.Contains(s.Image, "@sha256:") && !strings.HasPrefix(s.Image, "sha256:") {
			t.Errorf("%s: image is not pinned by digest: %q", name, s.Image)
		}
		if s.Logging.Driver != "json-file" || s.Logging.Options["max-size"] == "" {
			t.Errorf("%s: logging = %+v", name, s.Logging)
		}
		if _, ok := s.Networks["edge"]; ok && name != "netbox" && name != "mcp" {
			t.Errorf("%s must not join the edge network", name)
		}
		for _, v := range s.Volumes {
			// バインドマウント（ホストのパス）を使っていないこと
			if strings.HasPrefix(v, "/") || strings.HasPrefix(v, ".") || strings.HasPrefix(v, "~") {
				t.Errorf("%s: bind mount %q", name, v)
			}
		}
		for _, f := range s.EnvFile {
			if strings.Contains(f, "/") {
				t.Errorf("%s: env_file must be relative to the project dir: %q", name, f)
			}
		}
		for k, v := range s.Environment {
			if strings.Contains(k, "PASSWORD") || k == "SECRET_KEY" || strings.Contains(k, "PEPPER") {
				t.Errorf("%s: secret %s=%q must be in env_file", name, k, v)
			}
		}
	}
	if e := doc.Networks["edge"]; !e.External || e.Name != "naas_tenant-edge" {
		t.Errorf("edge network = %+v", e)
	}
}

func TestRenderComposeDeterministic(t *testing.T) {
	render := func() string {
		d, err := NewComposeData(testParams())
		if err != nil {
			t.Fatal(err)
		}
		b, err := RenderCompose(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	first := render()
	for range 20 {
		if render() != first {
			t.Fatal("同じ入力から違う compose ができた（不要な作り直しの原因になる）")
		}
	}
}

func TestRenderComposeNoPluginsLegacyNetwork(t *testing.T) {
	p := testParams()
	p.Plugins = nil
	p.Subnet = "" // この仕組みより前に作ったテナント
	p.Tuning.RedisMaxMemory = ""
	p.Tuning.MallocArenaMax = 0
	p.Worker.MemSwap = ""
	p.MCPEnabled = false
	p.MCP = Limits{} // 無効なら上限は要らない
	d, err := NewComposeData(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := RenderCompose(d)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `NAAS_PLUGINS: ""`) {
		t.Errorf("unexpected plugin env:\n%s", s)
	}
	// 網は作り直さないよう、ラベルもアドレスも付けない
	if !strings.Contains(s, "  default: {}\n") || strings.Contains(s, "ipam") || strings.Contains(s, "subnet") {
		t.Errorf("legacy network must stay as is:\n%s", s)
	}
	if strings.Contains(s, "maxmemory") || strings.Contains(s, "MALLOC_ARENA_MAX") || strings.Contains(s, "memswap_limit") {
		t.Errorf("optional settings must be omitted:\n%s", s)
	}
	if strings.Contains(s, "  mcp:\n") || strings.Contains(s, "netbox-mcp-server") {
		t.Errorf("mcp must not be rendered when disabled:\n%s", s)
	}
	// ALLOWED_HOSTS の netbox は MCP サーバーの有無にかかわらず入れる（付け外しで netbox を作り直さない）
	if !strings.Contains(s, `ALLOWED_HOSTS: "acme-net.naas.example.com netbox"`) {
		t.Errorf("ALLOWED_HOSTS must include netbox even without mcp:\n%s", s)
	}
	got, err := parseComposeConfig(b)
	if err != nil || len(got.Plugins) != 0 || got.MCPEnabled {
		t.Errorf("parseComposeConfig = %+v, %v", got, err)
	}
}

func TestParseComposeConfig(t *testing.T) {
	d, _ := NewComposeData(testParams())
	b, _ := RenderCompose(d)
	got, err := parseComposeConfig(b)
	if err != nil || strings.Join(got.Plugins, ",") != "netbox_bgp,netbox_dns" || !got.MCPEnabled {
		t.Fatalf("got %+v %v", got, err)
	}
	if _, err := parseComposeConfig([]byte("services: {}\n")); err == nil {
		t.Error("expected error without netbox")
	}
}

func TestComposeDataRejectsBadInput(t *testing.T) {
	for name, mod := range map[string]func(*Params){
		"plugin key": func(p *Params) { p.Plugins = []string{"bad-key"} },
		"subnet":     func(p *Params) { p.Subnet = "not-a-subnet" },
		"limits":     func(p *Params) { p.Redis.Pids = 0 },
		"tuning":     func(p *Params) { p.Tuning.WebWorkers = 0 },
		"mcp limits": func(p *Params) { p.MCP.Mem = "" },
		"mcp proxy":  func(p *Params) { p.MCPTrustedProxy = "" },
	} {
		p := testParams()
		mod(&p)
		if _, err := NewComposeData(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// q と cq は YAML の二重引用符の文字列を作る。読み戻すと元の値になること（cq は $ を $$ にする）。
func TestQuoteRoundTrip(t *testing.T) {
	for _, v := range []string{"plain", "line1\nline2", `quote " inside`, `back\slash`, "sep\u2028line", "tab\tend", "colon: x", "# hash", "$HOME and $$"} {
		for name, f := range map[string]func(any) (string, error){"q": yamlQuote, "cq": composeQuote} {
			quoted, err := f(v)
			if err != nil {
				t.Fatal(err)
			}
			var back struct {
				V string `yaml:"v"`
			}
			if err := yaml.Unmarshal([]byte("v: "+quoted+"\n"), &back); err != nil {
				t.Fatalf("%s(%q) = %s is not valid YAML: %v", name, v, quoted, err)
			}
			want := v
			if name == "cq" {
				want = strings.ReplaceAll(v, "$", "$$")
			}
			if back.V != want {
				t.Errorf("%s(%q): round trip gave %q, want %q", name, v, back.V, want)
			}
			if strings.ContainsAny(quoted, "\n\u2028") {
				t.Errorf("%s(%q) = %q contains a raw line break", name, v, quoted)
			}
		}
	}
}

func TestValkeyBytes(t *testing.T) {
	for in, want := range map[string]string{"48m": "48mb", "1g": "1gb", "512k": "512kb", "100": "100", "": ""} {
		if got := valkeyBytes(in); got != want {
			t.Errorf("valkeyBytes(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAllocateSubnet(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	pool := netip.MustParsePrefix("198.18.0.0/26") // /28 が 4 つ
	var got []string
	for _, id := range []string{"t-a", "t-b", "t-c"} {
		sub, err := s.AllocateSubnet(id, pool)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, sub)
	}
	if strings.Join(got, " ") != "198.18.0.0/28 198.18.0.16/28 198.18.0.32/28" {
		t.Fatalf("allocated %v", got)
	}
	// 同じテナントは同じアドレス
	if sub, _ := s.AllocateSubnet("t-b", pool); sub != "198.18.0.16/28" {
		t.Errorf("re-allocation = %s", sub)
	}
	// 解放した穴は先頭から埋める
	if err := s.Remove("t-a"); err != nil {
		t.Fatal(err)
	}
	if sub, _ := s.AllocateSubnet("t-d", pool); sub != "198.18.0.0/28" {
		t.Errorf("reuse = %s", sub)
	}
	if sub, _ := s.AllocateSubnet("t-e", pool); sub != "198.18.0.48/28" {
		t.Errorf("last = %s", sub)
	}
	if _, err := s.AllocateSubnet("t-f", pool); !errors.Is(err, ErrPoolExhausted) {
		t.Errorf("exhausted: %v", err)
	}
	// 同時に割り当てても重ならない
	s2 := &Store{Root: t.TempDir()}
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			sub, err := s2.AllocateSubnet(fmt.Sprintf("par-%d", i), netip.MustParsePrefix("198.18.0.0/20"))
			mu.Lock()
			defer mu.Unlock()
			if err != nil || seen[sub] {
				t.Errorf("parallel allocation: %s %v", sub, err)
			}
			seen[sub] = true
		})
	}
	wg.Wait()
}

func TestImageRecord(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if _, err := s.LoadImage("acme-net"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing record: %v", err)
	}
	r := &ImageRecord{ID: "sha256:abc", Tag: "naas-netbox:4.7.6-0123456789ab"}
	if err := s.SaveImage("acme-net", r); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadImage("acme-net")
	if err != nil || got.Ref() != "sha256:abc" || got.Display() != "naas-netbox:4.7.6-0123456789ab" {
		t.Fatalf("got %+v %v", got, err)
	}
	if (&ImageRecord{ID: "sha256:x"}).Display() != "sha256:x" {
		t.Error("Display without tag should be the id")
	}
}

func TestRenderTraefikGolden(t *testing.T) {
	for _, tc := range []struct {
		name string
		ep   string
		tls  bool
		mcp  bool
	}{
		{"traefik-tls.golden.yml", "websecure", true, true},
		{"traefik-plain.golden.yml", "web", false, false},
		{"traefik-plain-mcp.golden.yml", "web", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := NewTraefikData(TraefikParams{NetboxID: "acme-net", FQDN: "acme-net.naas.example.com", Entrypoint: tc.ep, TLS: tc.tls, MCPEnabled: tc.mcp})
			if err != nil {
				t.Fatal(err)
			}
			got, err := RenderTraefik(d)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, tc.name, got)
			var doc struct {
				HTTP struct {
					Routers map[string]struct {
						Rule        string   `yaml:"rule"`
						Middlewares []string `yaml:"middlewares"`
						Service     string   `yaml:"service"`
					} `yaml:"routers"`
					Services map[string]any `yaml:"services"`
				} `yaml:"http"`
			}
			if err := yaml.Unmarshal(got, &doc); err != nil {
				t.Fatalf("invalid YAML: %v", err)
			}
			// NetBox 本体のルーターは /mcp を除く（MCP サーバーが無いテナントでは Traefik の 404 になる）
			main := doc.HTTP.Routers["tenant-acme-net"]
			if !strings.Contains(main.Rule, "!(Path(`/mcp`) || PathPrefix(`/mcp/`))") {
				t.Errorf("main rule = %q", main.Rule)
			}
			mcp, ok := doc.HTTP.Routers["tenant-acme-net_mcp"]
			wantRouters := 1
			if tc.mcp {
				wantRouters = 2
			}
			if ok != tc.mcp || len(doc.HTTP.Routers) != wantRouters {
				t.Errorf("mcp router present = %v, want %v", ok, tc.mcp)
			}
			if tc.mcp && (len(mcp.Middlewares) != 1 || mcp.Middlewares[0] != "tenant-mcp@file" || mcp.Service != "tenant-acme-net_mcp") {
				t.Errorf("mcp router = %+v", mcp)
			}
		})
	}
}

func TestValidateNetboxID(t *testing.T) {
	ok := []string{"abc", "acme-net", "a1-b2-c3", "ptest-1", strings.Repeat("a", 30)}
	bad := []string{
		"", "ab", strings.Repeat("a", 31), "-abc", "abc-", "a--b", "ABC", "a_b", "a.b",
		"../etc", "a/b", "abc\n", "abc def", "abc;rm", "$(id)", "abc`x`", "ａｂｃ", "abc\x00",
	}
	for _, id := range ok {
		if err := ValidateNetboxID(id); err != nil {
			t.Errorf("%q should be valid: %v", id, err)
		}
	}
	for _, id := range bad {
		if err := ValidateNetboxID(id); err == nil {
			t.Errorf("%q should be invalid", id)
		}
	}
	// 検査に通らない ID ではファイル名もテンプレートも作らない
	s := &Store{Root: t.TempDir()}
	if _, err := s.Dir("../x"); err == nil {
		t.Error("Store.Dir accepted a path traversal")
	}
	if err := WriteTraefik(t.TempDir(), "../x", []byte("x")); err == nil {
		t.Error("WriteTraefik accepted a path traversal")
	}
	if _, err := NewComposeData(Params{NetboxID: "a/b"}); err == nil {
		t.Error("NewComposeData accepted an invalid id")
	}
}

func TestSecrets(t *testing.T) {
	a, err := NewSecrets()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewSecrets()
	if a.PostgresPassword == b.PostgresPassword || a.SecretKey == b.SecretKey {
		t.Error("secrets are not random")
	}
	if len(a.SecretKey) < 50 || len(a.APITokenPepper) < 50 || len(a.PostgresPassword) < 32 || len(a.RedisPassword) < 32 {
		t.Errorf("secrets too short: %+v", a)
	}
	for _, v := range a.Values() {
		for _, r := range v {
			if !strings.ContainsRune(alnum, r) {
				t.Fatalf("secret contains %q (英数字だけにする)", r)
			}
		}
	}
	for range 200 {
		p, err := NewAdminPassword()
		if err != nil {
			t.Fatal(err)
		}
		if len(p) != 20 || !strings.ContainsAny(p, readableUpper) || !strings.ContainsAny(p, readableLower) || !strings.ContainsAny(p, readableDigit) {
			t.Fatalf("weak admin password %q", p)
		}
		if strings.ContainsAny(p, "0O1lI") {
			t.Fatalf("ambiguous character in %q", p)
		}
	}
}

func TestEnvFiles(t *testing.T) {
	s, _ := NewSecrets()
	files := EnvFiles(s)
	nb := string(files["netbox.env"])
	for _, want := range []string{"DB_PASSWORD=" + s.PostgresPassword, "REDIS_PASSWORD=" + s.RedisPassword, "REDIS_CACHE_PASSWORD=" + s.RedisPassword, "SECRET_KEY=" + s.SecretKey, "API_TOKEN_PEPPER_1=" + s.APITokenPepper} {
		if !strings.Contains(nb, want+"\n") {
			t.Errorf("netbox.env lacks %s", strings.SplitN(want, "=", 2)[0])
		}
	}
	if strings.Contains(string(files["postgres.env"]), s.SecretKey) || strings.Contains(string(files["redis.env"]), s.PostgresPassword) {
		t.Error("env files leak secrets to other services")
	}
}

func TestStoreIdempotent(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	a, created, err := s.EnsureSecrets("acme-net")
	if err != nil || !created {
		t.Fatalf("first EnsureSecrets: created=%v err=%v", created, err)
	}
	b, created, err := s.EnsureSecrets("acme-net")
	if err != nil || created {
		t.Fatalf("second EnsureSecrets: created=%v err=%v", created, err)
	}
	if *a != *b {
		t.Error("secrets changed on the second call")
	}
	adm1, err := s.EnsureAdmin("acme-net")
	if err != nil {
		t.Fatal(err)
	}
	adm2, _ := s.EnsureAdmin("acme-net")
	if adm1.Password == "" || adm1.Password != adm2.Password {
		t.Error("admin password changed on the second call")
	}

	dir, _ := s.Dir("acme-net")
	path, err := s.WriteStack("acme-net", []byte("name: x\n"), EnvFiles(a))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.yaml", "netbox.env", "postgres.env", "redis.env", "secrets.json", "admin.json"} {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 600", name, st.Mode().Perm())
		}
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %o", st.Mode().Perm())
	}
	if p, _ := s.ComposePath("acme-net"); p != path {
		t.Errorf("ComposePath = %q", p)
	}
	// 一時ファイルが残っていないこと
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file left: %s", e.Name())
		}
	}
	if err := s.Remove("acme-net"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("acme-net"); err != nil {
		t.Errorf("second Remove: %v", err)
	}
	if ok, _ := s.Exists("acme-net"); ok {
		t.Error("state still exists")
	}
}

func TestTraefikWriteRemove(t *testing.T) {
	dir := t.TempDir()
	if err := WriteTraefik(dir, "acme-net", []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := WriteTraefik(dir, "acme-net", []byte("b")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "tenant-acme-net.yml"))
	if string(b) != "b" {
		t.Errorf("content = %q", b)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("unexpected files: %v", entries)
	}
	if err := RemoveTraefik(dir, "acme-net"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTraefik(dir, "acme-net"); err != nil {
		t.Errorf("second remove: %v", err)
	}
}
