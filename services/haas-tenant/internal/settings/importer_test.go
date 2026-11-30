package settings

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func ignoredMap(xs []Ignored) map[string]string {
	m := map[string]string{}
	for _, x := range xs {
		m[x.Key] = x.Reason
	}
	return m
}

// Headscale 0.29.8 の config-example.yaml（testdata に写したもの）をそのまま取り込める
func TestImportExampleConfig(t *testing.T) {
	src, err := os.ReadFile("testdata/config-example-0.29.8.yaml")
	if err != nil {
		t.Fatal(err)
	}
	res, errs := Import(src, "box", opts())
	if errs != nil {
		t.Fatalf("Import: %v", errs)
	}
	s := res.Settings
	// 例の値が写る（override_local_dns は例では true）
	if !s.DNS.MagicDNS || s.DNS.BaseDomain != "example.com" || !s.DNS.OverrideLocalDNS ||
		!reflect.DeepEqual(s.DNS.Nameservers.Global, []string{"1.1.1.1", "1.0.0.1", "2606:4700:4700::1111", "2606:4700:4700::1001"}) ||
		s.Node.Expiry != "0" || s.Node.EphemeralInactivityTimeout != "30m" || s.Prefixes.Allocation != "sequential" || !s.Taildrop.Enabled {
		t.Fatalf("取り込んだ値が違う: %+v", s)
	}
	// 例の oidc はコメントなので無効のまま
	if s.OIDC.Enabled {
		t.Error("OIDC が有効になった")
	}
	got := ignoredMap(res.Ignored)
	want := map[string]string{
		"server_url": ReasonFixed, "listen_addr": ReasonFixed, "metrics_listen_addr": ReasonFixed, "grpc_listen_addr": ReasonFixed,
		"grpc_allow_insecure": ReasonFixed, "trusted_proxies": ReasonFixed, "noise": ReasonFixed, "prefixes.v4": ReasonFixed,
		"prefixes.v6": ReasonFixed, "derp": ReasonFixed, "disable_check_updates": ReasonFixed, "node.routes": ReasonFixed,
		"database": ReasonFixed, "acme_url": ReasonFixed, "acme_email": ReasonFixed, "tls_letsencrypt_hostname": ReasonFixed,
		"tls_letsencrypt_cache_dir": ReasonFixed, "tls_letsencrypt_challenge_type": ReasonFixed, "tls_letsencrypt_listen": ReasonFixed,
		"tls_cert_path": ReasonFixed, "tls_key_path": ReasonFixed, "log": ReasonFixed, "policy": ReasonFixed,
		"unix_socket": ReasonFixed, "unix_socket_permission": ReasonFixed, "logtail": ReasonFixed, "auto_update": ReasonFixed,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ignored が違う\n got %v\nwant %v", got, want)
	}
	for _, x := range res.Ignored {
		if x.Message == "" {
			t.Errorf("%s に説明がない", x.Key)
		}
	}
}

func TestImportMapping(t *testing.T) {
	src := `
DNS:
  magic_dns: false
  base_domain: Corp.Tailnet.Internal
  override_local_dns: true
  nameservers:
    global: [9.9.9.9, "https://dns.nextdns.io/abc"]
    split:
      corp.example.com: [10.0.0.53]
      lab.example.com: 10.0.1.53
  search_domains: [corp.example.com]
  extra_records:
    - name: nas.corp.tailnet.internal
      type: A
      value: 100.64.0.5
    - {name: v6.corp.tailnet.internal, type: AAAA, value: "fd7a:115c:a1e0::5"}
  extra_records_path: /var/lib/headscale/extra.json
  use_username_in_magic_dns: true
oidc:
  only_start_if_oidc_is_available: false
  issuer: https://id.example.com
  client_id: headscale
  client_secret: very-secret-value
  client_secret_path: /run/secret
  scope: openid profile
  allowed_domains: [example.com]
  allowed_users: [alice@example.com]
  allowed_groups: [/admins]
  pkce:
    enabled: true
    method: plain
  email_verified_required: false
  use_expiry_from_token: true
  extra_params:
    Domain_Hint: example.com
  expiry: 180d
  strip_email_domain: true
node:
  expiry: 180d
  ephemeral:
    inactivity_timeout: 2h
prefixes:
  allocation: random
taildrop:
  enabled: false
randomize_client_port: true
acl_policy_path: /etc/headscale/acl.hujson
policy:
  mode: file
  path: /etc/headscale/acl.hujson
tuning:
  batcher_workers: 4
my_custom_key: 1
oidc_extra: x
`
	res, errs := Import([]byte(src), "box", opts())
	if errs != nil {
		t.Fatalf("Import: %v", errs)
	}
	s := res.Settings
	want := Defaults("box")
	want.DNS = DNS{
		MagicDNS: false, BaseDomain: "corp.tailnet.internal", OverrideLocalDNS: true,
		Nameservers:   Nameservers{Global: []string{"9.9.9.9", "https://dns.nextdns.io/abc"}, Split: map[string][]string{"corp.example.com": {"10.0.0.53"}, "lab.example.com": {"10.0.1.53"}}},
		SearchDomains: []string{"corp.example.com"},
		ExtraRecords: []ExtraRecord{{Name: "nas.corp.tailnet.internal", Type: "A", Value: "100.64.0.5"},
			{Name: "v6.corp.tailnet.internal", Type: "AAAA", Value: "fd7a:115c:a1e0::5"}},
	}
	want.OIDC = OIDC{
		Enabled: false, Issuer: "https://id.example.com", ClientID: "headscale", Scope: []string{"openid", "profile"},
		AllowedDomains: []string{"example.com"}, AllowedUsers: []string{"alice@example.com"}, AllowedGroups: []string{"/admins"},
		PKCE: PKCE{Enabled: true, Method: "plain"}, EmailVerifiedRequired: false, UseExpiryFromToken: true,
		ExtraParams: map[string]string{"domain_hint": "example.com"},
	}
	want.Node = Node{Expiry: "180d", EphemeralInactivityTimeout: "2h"}
	want.Prefixes.Allocation = "random"
	want.Taildrop.Enabled = false
	if !reflect.DeepEqual(s, want) {
		g, _ := json.Marshal(s)
		w, _ := json.Marshal(want)
		t.Fatalf("取り込んだ値が違う\n got %s\nwant %s", g, w)
	}
	got := ignoredMap(res.Ignored)
	wantIgn := map[string]string{
		"dns.extra_records_path": ReasonFixed, "dns.use_username_in_magic_dns": ReasonUnsupported,
		"oidc.only_start_if_oidc_is_available": ReasonFixed, "oidc.client_secret": ReasonSecret,
		"oidc.client_secret_path": ReasonFixed, "oidc.expiry": ReasonUnsupported, "oidc.strip_email_domain": ReasonUnsupported,
		"randomize_client_port": ReasonUnsupported, "acl_policy_path": ReasonUnsupported, "policy": ReasonFixed,
		"tuning": ReasonFixed, "my_custom_key": ReasonUnknown, "oidc_extra": ReasonUnknown,
	}
	if !reflect.DeepEqual(got, wantIgn) {
		t.Fatalf("ignored が違う\n got %v\nwant %v", got, wantIgn)
	}
	// 応答にシークレットを出さない
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "very-secret-value") {
		t.Fatalf("取り込みの結果にシークレットが出る: %s", b)
	}
}

func TestImportLegacyAndEdge(t *testing.T) {
	// 古い ephemeral_node_inactivity_timeout は、新しい名前が無いときだけ使う（0.29.8 も警告つきで読む）
	res, errs := Import([]byte("ephemeral_node_inactivity_timeout: 10m\n"), "box", opts())
	if errs != nil || res.Settings.Node.EphemeralInactivityTimeout != "10m" || len(res.Ignored) != 0 {
		t.Fatalf("古い名前: %+v %v", res, errs)
	}
	res, errs = Import([]byte("ephemeral_node_inactivity_timeout: 10m\nnode:\n  ephemeral:\n    inactivity_timeout: 20m\n"), "box", opts())
	if errs != nil || res.Settings.Node.EphemeralInactivityTimeout != "20m" {
		t.Fatalf("新しい名前を優先しない: %+v %v", res, errs)
	}
	// 数だけの値（node.expiry: 0）、空の地図（oidc:）
	res, errs = Import([]byte("node:\n  expiry: 0\noidc:\nx: [1.1.1.1]\ndns:\n  nameservers:\n    global: [1.1.1.1]\n"), "box", opts())
	if errs != nil || res.Settings.Node.Expiry != "0" || !reflect.DeepEqual(res.Settings.DNS.Nameservers.Global, []string{"1.1.1.1"}) {
		t.Fatalf("数・空の地図: %+v %v", res, errs)
	}
	// oidc: が空なら OIDC の案内は出さない
	if _, ok := ignoredMap(res.Ignored)["oidc"]; ok {
		t.Errorf("空の oidc で案内が出た: %v", res.Ignored)
	}
	if ignoredMap(res.Ignored)["x"] != ReasonUnknown {
		t.Errorf("知らないキー: %v", res.Ignored)
	}
	// ID が分からなければ base_domain は空（保存のときに既定値になる）
	res, errs = Import([]byte("taildrop:\n  enabled: false\n"), "", ValidateOptions{})
	if errs != nil || res.Settings.DNS.BaseDomain != "" || res.Settings.Taildrop.Enabled {
		t.Fatalf("ID なし: %+v %v", res, errs)
	}
	if res.Ignored == nil {
		t.Error("ignored が null")
	}
}

func TestImportErrors(t *testing.T) {
	for name, c := range map[string]struct {
		src  string
		path string
	}{
		"空":          {"", "config_yaml"},
		"コメントだけ":     {"# nothing\n", "config_yaml"},
		"壊れた YAML":   {"dns: [\n", "config_yaml"},
		"一番上が並び":     {"- a\n- b\n", "config_yaml"},
		"真偽値でない":     {"dns:\n  magic_dns: maybe\n", "config_yaml.dns.magic_dns"},
		"地図に並び":      {"dns:\n  base_domain: [a]\n", "config_yaml.dns.base_domain"},
		"split が並び":  {"dns:\n  nameservers:\n    split: [a]\n", "config_yaml.dns.nameservers.split"},
		"レコードの余計なキー": {"dns:\n  extra_records:\n    - {name: a.b, type: A, value: 1.2.3.4, ttl: 3}\n", "config_yaml.dns.extra_records[0]"},
		"値の検査":       {"dns:\n  base_domain: box.haas.example.test\n", "settings.dns.base_domain"},
		"OIDC の検査":   {"oidc:\n  issuer: http://id.example.com\n  client_id: c\n", "settings.oidc.issuer"},
		"期間の検査":      {"node:\n  ephemeral:\n    inactivity_timeout: 60s\n", "settings.node.ephemeral_inactivity_timeout"},
	} {
		_, errs := Import([]byte(c.src), "box", opts())
		if _, ok := errs[c.path]; !ok {
			t.Errorf("%s: %s が誤りにならない: %v", name, c.path, errs)
		}
	}
	big := strings.Repeat("# "+strings.Repeat("x", 100)+"\n", MaxConfigYAMLBytes/100)
	if _, errs := Import([]byte(big), "box", opts()); errs["config_yaml"] == "" {
		t.Error("大きすぎる設定ファイルが通った")
	}
	// YAML の誤りの文にシークレットを出さない
	_, errs := Import([]byte("oidc:\n  client_secret: \"never-show\n"), "box", opts())
	if errs == nil || strings.Contains(errs.Error(), "never-show") {
		t.Errorf("誤りの文: %v", errs)
	}
	// 別名を何重にも重ねた YAML（billion laughs）は、アンカーを含むので断る
	bomb := "a: &a [x,x,x,x,x,x,x,x,x]\nb: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a]\nc: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b]\n" +
		"d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c]\ne: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d]\nf: &f [*e,*e,*e,*e,*e,*e,*e,*e,*e]\n" +
		"dns:\n  search_domains: *f\n"
	if _, errs := Import([]byte(bomb), "box", opts()); errs == nil {
		t.Error("別名の爆弾が通った")
	}
}

// 書き出した config.yaml を取り込むと、同じ settings に戻る（往復）
func TestExportImportRoundTrip(t *testing.T) {
	s, _ := mustParse(t, `{"dns":{"magic_dns":true,"base_domain":"acme.tailnet.internal","override_local_dns":true,
		"nameservers":{"global":["1.1.1.1","2606:4700:4700::1111"],"split":{"corp.example.com":["10.0.0.53"],"b.example":["10.0.0.1","10.0.0.2"]}},
		"search_domains":["corp.example.com"],"extra_records":[{"name":"nas.acme.tailnet.internal","type":"A","value":"100.64.0.5"}]},
		"oidc":{"enabled":true,"issuer":"https://id.example.com","client_id":"cid","client_secret":"s3cr3t","scope":["openid","email"],
		"allowed_domains":["example.com"],"allowed_users":["a@example.com"],"allowed_groups":["/g"],"pkce":{"enabled":false,"method":"plain"},
		"email_verified_required":false,"use_expiry_from_token":true,"extra_params":{"prompt":"login","domain_hint":"example.com"}},
		"node":{"expiry":"180d","ephemeral_inactivity_timeout":"1h"},"prefixes":{"allocation":"random"},"taildrop":{"enabled":false}}`)
	out, err := s.Export("box", Fixed{ServerURL: "https://box.haas.example.test", TrustedProxies: []string{"198.18.20.2/32"}})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if strings.Contains(text, "s3cr3t") || !strings.Contains(text, "client_secret: '"+RedactedSecret+"'") && !strings.Contains(text, `client_secret: "`+RedactedSecret+`"`) {
		t.Fatalf("シークレットを伏せていない:\n%s", text)
	}
	for _, want := range []string{
		"server_url: https://box.haas.example.test\n", "listen_addr: 0.0.0.0:8080\n", `metrics_listen_addr: ""`,
		"  - 198.18.20.2/32\n", "  private_key_path: /var/lib/headscale/noise_private.key\n", "  mode: database\n",
		"    enabled: false\n", "  - https://controlplane.tailscale.com/derpmap/default\n", "disable_check_updates: true\n",
		"  only_start_if_oidc_is_available: true\n", "  type: sqlite\n", "    write_ahead_log: true\n", "  format: json\n",
		"unix_socket_permission: \"0770\"\n", "logtail:\n  enabled: false\n", "  expiry: 180d\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("書き出しに %q がない:\n%s", want, text)
		}
	}
	if !strings.HasPrefix(text, "# Headscale as a Service が box のために書き出した設定") {
		t.Errorf("先頭の説明がない:\n%.200s", text)
	}
	// 生の YAML としても読める
	var m map[string]any
	if err := yaml.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["node"].(map[string]any)["expiry"] != "180d" || m["unix_socket_permission"] != "0770" {
		t.Errorf("型が変わった: %v %v", m["node"], m["unix_socket_permission"])
	}

	res, errs := Import(out, "box", opts())
	if errs != nil {
		t.Fatalf("書き出したものを取り込めない: %v\n%s", errs, text)
	}
	// 取り込みはシークレットを持たないので OIDC は無効の下書きになる。それ以外は同じ
	if res.Settings.OIDC.Enabled {
		t.Fatal("取り込みで OIDC が有効になった")
	}
	back := res.Settings
	back.OIDC.Enabled = s.OIDC.Enabled
	if !reflect.DeepEqual(back, s) {
		g, _ := json.Marshal(back)
		w, _ := json.Marshal(s)
		t.Fatalf("往復で変わった\n got %s\nwant %s", g, w)
	}
	// 取り込まなかったキーは運営の固定値と、伏せたシークレットだけ
	var keys []string
	for _, x := range res.Ignored {
		if x.Reason != ReasonFixed && x.Reason != ReasonSecret {
			keys = append(keys, x.Key+"="+x.Reason)
		}
	}
	sort.Strings(keys)
	if len(keys) != 0 {
		t.Errorf("固定以外の理由で落ちたキー: %v", keys)
	}
	if ignoredMap(res.Ignored)["oidc.client_secret"] != ReasonSecret {
		t.Error("伏せたシークレットを secret として返さない")
	}
	if _, ok := ignoredMap(res.Ignored)["oidc"]; ok {
		t.Error("シークレットの案内が 2 件ある")
	}

	// OIDC が無効なら oidc は only_start_if_oidc_is_available だけ
	d := Defaults("box")
	out, err = d.Export("box", Fixed{ServerURL: "http://box.haas.localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "oidc:\n  only_start_if_oidc_is_available: true\nlogtail:") || strings.Contains(string(out), "issuer") {
		t.Errorf("無効な OIDC の書き出し:\n%s", out)
	}
	res, errs = Import(out, "box", opts())
	if errs != nil || !reflect.DeepEqual(res.Settings, d) {
		t.Fatalf("既定値の往復: %v %+v", errs, res)
	}
}

// OIDC を含む設定ファイルは、OIDC を無効にした下書きにし、シークレットを入れて有効にする案内を 1 件返す
func TestImportOIDCDisabled(t *testing.T) {
	for name, c := range map[string]struct {
		src string
		key string
	}{
		"シークレットあり": {"oidc:\n  issuer: https://id.example.com\n  client_id: c\n  client_secret: s\n", "oidc.client_secret"},
		"シークレットなし": {"oidc:\n  issuer: https://id.example.com\n  client_id: c\n", "oidc"},
		"発行元だけ":    {"oidc:\n  issuer: https://id.example.com\n", "oidc"},
	} {
		res, errs := Import([]byte(c.src), "box", opts())
		if errs != nil {
			t.Fatalf("%s: %v", name, errs)
		}
		if res.Settings.OIDC.Enabled || res.Settings.OIDC.Issuer != "https://id.example.com" {
			t.Errorf("%s: OIDC: %+v", name, res.Settings.OIDC)
		}
		var hits []Ignored
		for _, x := range res.Ignored {
			if x.Reason == ReasonSecret {
				hits = append(hits, x)
			}
		}
		if len(hits) != 1 || hits[0].Key != c.key || !strings.Contains(hits[0].Message, "OIDC のタブ") {
			t.Errorf("%s: 案内: %+v", name, hits)
		}
		// 下書きは、シークレットが無くても保存の検査（OIDC 無効）に通る
		if errs := res.Settings.Validate(ValidateOptions{ServerHost: host}); errs != nil {
			t.Errorf("%s: 下書きが保存の検査に通らない: %v", name, errs)
		}
	}
	// OIDC の項目が無ければ案内しない
	res, _ := Import([]byte("taildrop:\n  enabled: true\n"), "box", opts())
	for _, x := range res.Ignored {
		if x.Reason == ReasonSecret {
			t.Errorf("OIDC が無いのに案内が出た: %v", x)
		}
	}
}

// アンカー・エイリアス・マージキー・重複したキー・多すぎる要素は断る（展開でメモリを使い果たさない）
func TestImportRejectsAliasesAndDuplicates(t *testing.T) {
	// レビューで 128m のコンテナを落とした形：大きな並びのアンカーを split の下で何度も参照する
	var b strings.Builder
	b.WriteString("x: &l [")
	for i := range 15000 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("1")
	}
	b.WriteString("]\ndns:\n  nameservers:\n    split:\n")
	for i := 0; b.Len() < 62<<10; i++ {
		fmt.Fprintf(&b, "      a%d: *l\n", i)
	}
	attack := []byte(b.String())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, errs := Import(attack, "box", opts())
	runtime.ReadMemStats(&after)
	if !strings.Contains(errs["config_yaml"], "アンカーとエイリアス") {
		t.Fatalf("エイリアスの入力: %v", errs)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Errorf("エイリアスの入力で %d MiB 確保した", got>>20)
	}

	for name, c := range map[string]struct{ src, want string }{
		"アンカーだけ":           {"dns:\n  search_domains: &s [a.example]\n", "アンカーとエイリアス"},
		"エイリアス":            {"a: &x 1\ntaildrop:\n  enabled: *x\n", "アンカーとエイリアス"},
		"マージキー":            {"base: &b {magic_dns: true}\ndns:\n  <<: *b\n", "アンカーとエイリアス"},
		"アンカーの無いマージキー":     {"dns:\n  <<: {magic_dns: true}\n", "マージキー"},
		"重複したキー":           {"dns:\n  magic_dns: true\n  magic_dns: false\n", "重複"},
		"大文字だけ違う重複":        {"dns:\n  base_domain: a.example\nDNS:\n  magic_dns: false\n", "重複"},
		"split の重複":        {"dns:\n  nameservers:\n    split:\n      Corp.example.com: [10.0.0.1]\n      corp.example.com: [10.0.0.2]\n", "重複"},
		"extra_params の重複": {"oidc:\n  extra_params:\n    hint: a\n    HINT: b\n", "重複"},
	} {
		_, errs := Import([]byte(c.src), "box", opts())
		if !strings.Contains(errs["config_yaml"], c.want) {
			t.Errorf("%s: %v", name, errs)
		}
	}
	// 重複の誤りに値を出さない（キーと行番号だけ）
	_, errs = Import([]byte("oidc:\n  client_secret: never-show-1\n  client_secret: never-show-2\n"), "box", opts())
	if errs == nil || strings.Contains(errs.Error(), "never-show") || !strings.Contains(errs["config_yaml"], "3 行目") {
		t.Errorf("重複の誤りの文: %v", errs)
	}

	// 大きさの上限の中でも、要素が多すぎれば断る（木を歩く前に止める）
	many := "dns:\n  search_domains: [" + strings.TrimSuffix(strings.Repeat("a,", MaxConfigYAMLNodes), ",") + "]\n"
	if len(many) > MaxConfigYAMLBytes {
		t.Fatal("試験の入力が大きすぎる")
	}
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, errs = Import([]byte(many), "box", opts())
	runtime.ReadMemStats(&after)
	if !strings.Contains(errs["config_yaml"], "多すぎます") {
		t.Errorf("要素の多い入力: %v", errs)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Errorf("要素の多い入力で %d MiB 確保した", got>>20)
	}
}

// 書き出しの固定のキーと値は、haas-provisioner が実際に書く config.yaml（golden の写し）と同じ
func TestExportMatchesProvisioner(t *testing.T) {
	raw, err := os.ReadFile("testdata/provisioner-config.golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var golden map[string]any
	if err := yaml.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	s := Defaults("acme-net")
	out, err := s.Export("acme-net", Fixed{ServerURL: golden["server_url"].(string), TrustedProxies: []string{"198.18.20.2/32"}})
	if err != nil {
		t.Fatal(err)
	}
	var exported map[string]any
	if err := yaml.Unmarshal(out, &exported); err != nil {
		t.Fatal(err)
	}
	// 利用者の設定の部分を除いて比べる（oidc は運営が固定する only_start_if_oidc_is_available だけを残す）
	fixedOnly := func(m map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			switch k {
			case "dns", "node", "taildrop":
				continue
			case "prefixes":
				p := map[string]any{}
				for pk, pv := range v.(map[string]any) {
					if pk != "allocation" {
						p[pk] = pv
					}
				}
				out[k] = p
			case "oidc":
				out[k] = map[string]any{"only_start_if_oidc_is_available": v.(map[string]any)["only_start_if_oidc_is_available"]}
			default:
				out[k] = v
			}
		}
		return out
	}
	g, e := fixedOnly(golden), fixedOnly(exported)
	if !reflect.DeepEqual(g, e) {
		gb, _ := json.MarshalIndent(g, "", " ")
		eb, _ := json.MarshalIndent(e, "", " ")
		t.Fatalf("固定のキーと値が provisioner と違う\nprovisioner %s\n書き出し %s", gb, eb)
	}
}
