package stack

import (
	"errors"
	"flag"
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

const testHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testParams() Params {
	return Params{
		HeadscaleID: "acme-net",
		Image:       "sha256:f549a444481d7ab0ad8b506a7ee43cadb00001a20fbaec34b56f8ccb136735e0",
		ConfigHash:  testHash,
		EdgeNetwork: "haas-tenant-edge",
		Subnet:      "198.18.32.16/28",
		StateVolume: "naas_haas-provisioner-state",
		Limits:      Limits{Mem: "128m", MemReservation: "32m", CPUs: "0.5", Pids: 128},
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

	// YAML として読め、名前とラベルがすべて haas で始まり、外部ボリュームは subpath で読み取り専用
	var doc struct {
		Name     string `yaml:"name"`
		Services map[string]struct {
			User     string            `yaml:"user"`
			ReadOnly bool              `yaml:"read_only"`
			CapDrop  []string          `yaml:"cap_drop"`
			Labels   map[string]string `yaml:"labels"`
			Volumes  []struct {
				Type     string `yaml:"type"`
				Source   string `yaml:"source"`
				Target   string `yaml:"target"`
				ReadOnly bool   `yaml:"read_only"`
				Volume   struct {
					Subpath string `yaml:"subpath"`
				} `yaml:"volume"`
			} `yaml:"volumes"`
			Networks map[string]struct {
				Aliases []string `yaml:"aliases"`
			} `yaml:"networks"`
		} `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
		Volumes  map[string]map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(got, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "haas-t-acme-net" || len(doc.Services) != 1 {
		t.Fatalf("name=%q services=%d", doc.Name, len(doc.Services))
	}
	hs := doc.Services["headscale"]
	if hs.User != "65532:65532" || !hs.ReadOnly || len(hs.CapDrop) != 1 || hs.CapDrop[0] != "ALL" ||
		hs.Labels["io.haas.tenant"] != "acme-net" || hs.Labels["io.haas.config-sha256"] != testHash {
		t.Errorf("headscale = %+v", hs)
	}
	if a := hs.Networks["edge"].Aliases; len(a) != 1 || a[0] != "haas-t-acme-net-headscale" {
		t.Errorf("aliases = %v", a)
	}
	cfgMount := hs.Volumes[0]
	if cfgMount.Source != "config" || cfgMount.Target != "/etc/headscale" || !cfgMount.ReadOnly || cfgMount.Volume.Subpath != "acme-net/config" {
		t.Errorf("config mount = %+v", cfgMount)
	}
	if doc.Volumes["config"]["name"] != "naas_haas-provisioner-state" || doc.Volumes["config"]["external"] != true {
		t.Errorf("state volume = %v", doc.Volumes["config"])
	}
	if doc.Networks["edge"]["name"] != "haas-tenant-edge" || doc.Networks["edge"]["external"] != true {
		t.Errorf("edge network = %v", doc.Networks["edge"])
	}
	// NaaS の名前とラベルを使わない
	if strings.Contains(string(got), "naas-t-") || strings.Contains(string(got), "io.naas") {
		t.Error("compose contains NaaS names")
	}
}

func TestRenderComposeEscapesAndSwap(t *testing.T) {
	p := testParams()
	p.Limits.MemSwap = "256m"
	p.Limits.MemReservation = ""
	d, err := NewComposeData(p)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := RenderCompose(d)
	if !strings.Contains(string(got), `memswap_limit: "256m"`) || strings.Contains(string(got), "mem_reservation") {
		t.Errorf("limits not rendered:\n%s", got)
	}
}

func TestNewComposeDataRejects(t *testing.T) {
	for name, mod := range map[string]func(*Params){
		"id":          func(p *Params) { p.HeadscaleID = "../evil" },
		"short id":    func(p *Params) { p.HeadscaleID = "ab" },
		"image":       func(p *Params) { p.Image = "evil image\nx: y" },
		"hash":        func(p *Params) { p.ConfigHash = "abc" },
		"network":     func(p *Params) { p.EdgeNetwork = "bad name" },
		"volume":      func(p *Params) { p.StateVolume = "" },
		"subnet":      func(p *Params) { p.Subnet = "198.18.32.1/28" },
		"subnet v6":   func(p *Params) { p.Subnet = "fd00::/120" },
		"no mem":      func(p *Params) { p.Limits.Mem = "" },
		"bad cpus":    func(p *Params) { p.Limits.CPUs = "half" },
		"no pids":     func(p *Params) { p.Limits.Pids = 0 },
		"bad reserve": func(p *Params) { p.Limits.MemReservation = "1.5g" },
	} {
		p := testParams()
		mod(&p)
		if _, err := NewComposeData(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRenderTraefikGolden(t *testing.T) {
	for _, tc := range []struct {
		name        string
		entrypoint  string
		tls         bool
		middlewares []string
	}{
		{"traefik-tls.golden.yml", "websecure", true, []string{"haas-tenant-headers@file"}},
		{"traefik-plain.golden.yml", "web", false, []string{"haas-tenant-headers@file", "haas-tenant-ratelimit@file"}},
		{"traefik-nomw.golden.yml", "web", false, nil},
	} {
		d, err := NewTraefikData(TraefikParams{HeadscaleID: "acme-net", FQDN: "acme-net.haas.example.com", Entrypoint: tc.entrypoint, TLS: tc.tls, Middlewares: tc.middlewares})
		if err != nil {
			t.Fatal(err)
		}
		got, err := RenderTraefik(d)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, tc.name, got)
		var doc map[string]any
		if err := yaml.Unmarshal(got, &doc); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	if _, err := NewTraefikData(TraefikParams{HeadscaleID: "acme-net", FQDN: "x", Middlewares: []string{"bad`name"}}); err == nil {
		t.Error("bad middleware accepted")
	}
	if _, err := NewTraefikData(TraefikParams{HeadscaleID: "Acme"}); err == nil {
		t.Error("bad id accepted")
	}
}

// 名前はすべて haas で始まり、NaaS（naas-t-<id>、tenant-<id>.yml、io.naas.tenant）とぶつからない
func TestNamesDoNotCollideWithNaaS(t *testing.T) {
	id := "acme"
	for _, got := range []string{ProjectName(id), EdgeAlias(id), RouterName(id), TraefikFileName(id), TenantLabel} {
		if !strings.HasPrefix(got, "haas-") && !strings.HasPrefix(got, "io.haas.") {
			t.Errorf("%q does not start with haas", got)
		}
	}
	if TraefikFileName(id) == "tenant-acme.yml" || ProjectName(id) == "naas-t-acme" {
		t.Error("collides with NaaS")
	}
}

func TestValidateHeadscaleID(t *testing.T) {
	for _, ok := range []string{"abc", "a-b-c", "a1b2", strings.Repeat("a", 30)} {
		if err := ValidateHeadscaleID(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "ab", "-abc", "abc-", "a--b", "ABC", "a_b", "a.b", "../x", strings.Repeat("a", 31)} {
		if err := ValidateHeadscaleID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestStoreConfigAndPermissions(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if err := s.WriteConfig("acme", []byte("server_url: x\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteCompose("acme", []byte("name: x\n")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveAPIKey("acme", &APIKeyRecord{Key: "k", Prefix: "p"}); err != nil {
		t.Fatal(err)
	}
	modes := map[string]os.FileMode{
		"acme":                    0o700 | fs.ModeDir,
		"acme/config":             0o711 | fs.ModeDir,
		"acme/config/config.yaml": 0o644,
		"acme/compose.yaml":       0o600,
		"acme/api_key.json":       0o600,
	}
	for rel, want := range modes {
		st, err := os.Stat(filepath.Join(s.Root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != want {
			t.Errorf("%s mode = %v, want %v", rel, st.Mode(), want)
		}
	}
	b, err := s.ReadConfig("acme")
	if err != nil || string(b) != "server_url: x\n" {
		t.Errorf("ReadConfig = %q %v", b, err)
	}
	if ok, _ := s.Exists("acme"); !ok {
		t.Error("Exists = false")
	}
	if ok, _ := s.Notified("acme"); ok {
		t.Error("Notified before save")
	}
	if err := s.SaveNotified("acme", testTime); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Notified("acme"); !ok || err != nil {
		t.Errorf("Notified = %v %v", ok, err)
	}
	r, err := s.LoadAPIKey("acme")
	if err != nil || r.Key != "k" {
		t.Errorf("LoadAPIKey = %+v %v", r, err)
	}
	if err := s.Remove("acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadAPIKey("acme"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after remove: %v", err)
	}
	if ok, _ := s.Exists("acme"); ok {
		t.Error("Exists after remove")
	}
	if _, err := s.Dir("../x"); err == nil {
		t.Error("invalid id accepted")
	}
}

func TestAllocateSubnet(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	pool := netip.MustParsePrefix("198.18.32.0/26") // /28 が 4 つ
	var mu sync.Mutex
	got := map[string]string{}
	var wg sync.WaitGroup
	for _, id := range []string{"aaa", "bbb", "ccc", "ddd"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sub, err := s.AllocateSubnet(id, pool)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			got[id] = sub
			mu.Unlock()
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, sub := range got {
		if seen[sub] {
			t.Errorf("duplicate subnet %s in %v", sub, got)
		}
		seen[sub] = true
	}
	// 記録済みなら同じものを返す
	if again, _ := s.AllocateSubnet("aaa", pool); again != got["aaa"] {
		t.Errorf("not stable: %s vs %s", again, got["aaa"])
	}
	if _, err := s.AllocateSubnet("eee", pool); !errors.Is(err, ErrPoolExhausted) {
		t.Errorf("exhausted: %v", err)
	}
	// 消すと空きに戻る
	s.Remove("bbb")
	if sub, err := s.AllocateSubnet("eee", pool); err != nil || sub != got["bbb"] {
		t.Errorf("reuse: %s %v", sub, err)
	}
}

func TestTraefikFileWriteRemove(t *testing.T) {
	dir := t.TempDir()
	// NaaS の同じ ID のファイルがあっても触らない
	os.WriteFile(filepath.Join(dir, "tenant-acme.yml"), []byte("naas"), 0o644)
	if err := WriteTraefik(dir, "acme", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTraefik(dir, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveTraefik(dir, "acme"); err != nil {
		t.Errorf("second remove: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "tenant-acme.yml" {
		t.Errorf("entries = %v", entries)
	}
}
