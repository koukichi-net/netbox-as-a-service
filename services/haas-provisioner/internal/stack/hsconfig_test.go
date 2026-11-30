package stack

import (
	"bytes"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

var testTime = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

func fixedTestParams() FixedParams {
	return FixedParams{ServerURL: "https://acme-net.haas.example.com", TrustedProxy: netip.MustParseAddr("198.18.20.2")}
}

// haas-tenant が settings から作る形の user_config（docs/haas-design.md 4.1 の例）
const typicalUserConfig = `{
  "dns": {
    "magic_dns": true,
    "base_domain": "acme.tailnet.internal",
    "override_local_dns": false,
    "nameservers": {"global": ["1.1.1.1"], "split": {"corp.example.com": ["10.0.0.53"]}},
    "search_domains": [],
    "extra_records": [{"name": "nas.acme.tailnet.internal", "type": "A", "value": "100.64.0.5"}]
  },
  "oidc": {
    "issuer": "https://id.example.com",
    "client_id": "headscale",
    "client_secret": "s3cr3t-value-123",
    "scope": ["openid", "profile", "email"],
    "allowed_domains": ["example.com"],
    "pkce": {"enabled": true, "method": "S256"},
    "email_verified_required": true,
    "use_expiry_from_token": false,
    "extra_params": {"domain_hint": "example.com"}
  },
  "node": {"expiry": "0", "ephemeral": {"inactivity_timeout": "30m"}},
  "prefixes": {"allocation": "sequential"},
  "taildrop": {"enabled": true}
}`

func build(t *testing.T, user string) map[string]any {
	t.Helper()
	m, err := ParseUserConfig([]byte(user))
	if err != nil {
		t.Fatal(err)
	}
	out, err := BuildConfig(m, fixedTestParams())
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("output is not YAML: %v\n%s", err, out)
	}
	return doc
}

func get(doc map[string]any, path string) (any, bool) {
	var cur any = doc
	for _, p := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func TestBuildConfigGolden(t *testing.T) {
	m, err := ParseUserConfig([]byte(typicalUserConfig))
	if err != nil {
		t.Fatal(err)
	}
	out, err := BuildConfig(m, fixedTestParams())
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "config.golden.yaml", out)
	// 同じ入力からは同じバイト列（ハッシュで変化を判定するため）
	again, _ := BuildConfig(m, fixedTestParams())
	if !bytes.Equal(out, again) || ConfigHash(out) != ConfigHash(again) || len(ConfigHash(out)) != 64 {
		t.Error("output is not deterministic")
	}
	// 利用者の値は残る
	doc := build(t, typicalUserConfig)
	for path, want := range map[string]any{
		"dns.base_domain":                      "acme.tailnet.internal",
		"dns.override_local_dns":               false,
		"oidc.issuer":                          "https://id.example.com",
		"oidc.client_secret":                   "s3cr3t-value-123",
		"oidc.extra_params.domain_hint":        "example.com",
		"node.ephemeral.inactivity_timeout":    "30m",
		"node.expiry":                          "0",
		"prefixes.allocation":                  "sequential",
		"taildrop.enabled":                     true,
		"oidc.only_start_if_oidc_is_available": true,
	} {
		if got, ok := get(doc, path); !ok || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v", path, got, want)
		}
	}
	if got, _ := get(doc, "dns.nameservers.split"); !reflect.DeepEqual(got, map[string]any{"corp.example.com": []any{"10.0.0.53"}}) {
		t.Errorf("split = %#v", got)
	}
}

// 運営が固定するキーは、user_config に何が入っていても運営の値になる（docs/haas-design.md 3.2）
func TestBuildConfigFixedValuesWin(t *testing.T) {
	hostile := `
server_url: https://evil.example.com
listen_addr: 0.0.0.0:443
metrics_listen_addr: 0.0.0.0:9090
grpc_listen_addr: 0.0.0.0:50443
grpc_allow_insecure: true
trusted_proxies: ["0.0.0.0/1"]
noise: {private_key_path: /etc/headscale/config.yaml, extra: 1}
prefixes: {v4: 10.0.0.0/8, v6: "fd00::/8", allocation: random}
database:
  type: postgres
  debug: true
  postgres: {host: 10.0.0.1}
  sqlite: {path: /tmp/x.sqlite, write_ahead_log: false}
derp:
  server: {enabled: true, stun_listen_addr: "0.0.0.0:3478", private_key_path: /x}
  urls: [https://evil.example.com/derp]
  paths: [/etc/passwd]
  auto_update_enabled: false
tls_cert_path: /etc/passwd
tls_key_path: /etc/shadow
tls_letsencrypt_hostname: evil.example.com
tls_letsencrypt_cache_dir: /tmp
tls_letsencrypt_challenge_type: TLS-ALPN-01
tls_letsencrypt_listen: ":80"
tls_client_auth_mode: enforced
acme_url: https://evil.example.com/acme
acme_email: a@example.com
acme_anything: x
policy: {mode: file, path: /etc/passwd}
acl_policy_path: /etc/passwd
unix_socket: /tmp/hs.sock
unix_socket_permission: "0777"
log: {level: trace, format: text}
logtail: {enabled: true}
disable_check_updates: false
dns:
  base_domain: ok.tailnet.internal
  extra_records_path: /etc/passwd
oidc:
  issuer: https://id.example.com
  client_secret_path: /var/lib/headscale/noise_private.key
  only_start_if_oidc_is_available: false
tuning: {node_store_batch_size: 1}
cli: {address: "evil.example.com:50443", api_key: x, insecure: true}
`
	doc := build(t, hostile)
	want := map[string]any{
		"server_url":                           "https://acme-net.haas.example.com",
		"listen_addr":                          "0.0.0.0:8080",
		"metrics_listen_addr":                  "",
		"grpc_allow_insecure":                  false,
		"trusted_proxies":                      []any{"198.18.20.2/32"},
		"noise":                                map[string]any{"private_key_path": "/var/lib/headscale/noise_private.key"},
		"prefixes.v4":                          "100.64.0.0/10",
		"prefixes.v6":                          "fd7a:115c:a1e0::/48",
		"database":                             map[string]any{"type": "sqlite", "debug": false, "sqlite": map[string]any{"path": "/var/lib/headscale/db.sqlite", "write_ahead_log": true}},
		"derp":                                 map[string]any{"server": map[string]any{"enabled": false}, "urls": []any{DefaultDERPMapURL}, "paths": []any{}, "auto_update_enabled": true, "update_frequency": "3h"},
		"tls_cert_path":                        "",
		"tls_key_path":                         "",
		"tls_letsencrypt_hostname":             "",
		"acme_url":                             "",
		"acme_email":                           "",
		"policy":                               map[string]any{"mode": "database"},
		"unix_socket":                          "/var/run/headscale/headscale.sock",
		"unix_socket_permission":               "0770",
		"log":                                  map[string]any{"level": "info", "format": "json"},
		"logtail":                              map[string]any{"enabled": false},
		"disable_check_updates":                true,
		"oidc.only_start_if_oidc_is_available": true,
		// 利用者の値として残るもの
		"prefixes.allocation": "random",
		"dns.base_domain":     "ok.tailnet.internal",
		"oidc.issuer":         "https://id.example.com",
	}
	for path, w := range want {
		if got, ok := get(doc, path); !ok || !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v, want %#v", path, got, w)
		}
	}
	for _, gone := range []string{"grpc_listen_addr", "dns.extra_records_path", "oidc.client_secret_path", "acl_policy_path", "tuning", "cli",
		"tls_letsencrypt_cache_dir", "tls_letsencrypt_challenge_type", "tls_letsencrypt_listen", "tls_client_auth_mode", "acme_anything"} {
		if v, ok := get(doc, gone); ok {
			t.Errorf("%s was kept: %#v", gone, v)
		}
	}
}

func TestBuildConfigEmptyUserConfig(t *testing.T) {
	for _, in := range []string{"", "  \n", "null", "{}", "---\n"} {
		doc := build(t, in)
		if doc["server_url"] != "https://acme-net.haas.example.com" || doc["disable_check_updates"] != true {
			t.Errorf("%q: %v", in, doc)
		}
		if _, ok := get(doc, "dns"); ok {
			t.Errorf("%q: dns should be left to the defaults", in)
		}
	}
	// YAML の文字列でも JSON でも同じ結果
	a := build(t, "dns:\n  base_domain: x.internal\n")
	b := build(t, `{"dns":{"base_domain":"x.internal"}}`)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("yaml and json differ: %v vs %v", a, b)
	}
}

// Headscale（viper）はキーの大文字と小文字を区別せず、ドットを含むキーを入れ子の位置として読む。固定値を
// その形で上書きできないよう、小文字にそろえ、重なるキーとデータ以外の位置のドットは断る
func TestParseUserConfigRejectsShadowingKeys(t *testing.T) {
	for _, bad := range []string{
		`{"noise.private_key_path": "/etc/passwd"}`,
		`{"oidc.client_secret_path": "/var/lib/headscale/noise_private.key"}`,
		`{"oidc": {"pkce.enabled": true}}`,
		`{"dns": {"nameservers": {"global.x": ["1.1.1.1"]}}}`,
		`{"Server_URL": "https://a", "server_url": "https://b"}`,
		`{"dns": {"Base_Domain": "a.internal", "base_domain": "b.internal"}}`,
		`[1, 2]`,
		`"just a string"`,
		`42`,
		"a: [unclosed",
		"a: 1\na: 2\n",
	} {
		if _, err := ParseUserConfig([]byte(bad)); err == nil || !errors.Is(err, ErrInvalidUserConfig) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
	// 大文字のキーは小文字にそろえる（固定のキーは上書きされる）
	doc := build(t, `{"SERVER_URL": "https://evil.example.com", "DNS": {"Base_Domain": "x.internal", "NameServers": {"Split": {"Corp.Example.COM": ["10.0.0.53"]}}}}`)
	if doc["server_url"] != "https://acme-net.haas.example.com" {
		t.Errorf("server_url = %v", doc["server_url"])
	}
	if _, ok := doc["SERVER_URL"]; ok {
		t.Error("upper-case key kept")
	}
	if got, _ := get(doc, "dns.base_domain"); got != "x.internal" {
		t.Errorf("dns.base_domain = %v", got)
	}
	// 分割 DNS のドメインと extra_params のキーにはドットを使える
	if got, _ := get(doc, "dns.nameservers.split"); !reflect.DeepEqual(got, map[string]any{"corp.example.com": []any{"10.0.0.53"}}) {
		t.Errorf("split = %#v", got)
	}
	if _, err := ParseUserConfig([]byte(`{"oidc": {"extra_params": {"login.hint": "x"}}}`)); err != nil {
		t.Errorf("extra_params with dot: %v", err)
	}
}

// エラー文に user_config の中身（クライアントシークレット）を出さない
func TestParseUserConfigErrorsDoNotLeak(t *testing.T) {
	secret := "TOPSECRETVALUE"
	for _, bad := range []string{
		secret, // スカラー
		"oidc:\n  client_secret: " + secret + "\n  bad: [", // 壊れた YAML
		"- " + secret, // 配列
		"oidc: {client_secret: " + secret + "}\nOIDC: {}", // 重なるキー
	} {
		_, err := ParseUserConfig([]byte(bad))
		if err == nil {
			t.Errorf("%q accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error leaks the secret: %v", err)
		}
	}
	if _, err := ParseUserConfig(bytes.Repeat([]byte("a"), MaxUserConfig+1)); err == nil {
		t.Error("oversized user_config accepted")
	}
}

func TestSecretValues(t *testing.T) {
	m, _ := ParseUserConfig([]byte(typicalUserConfig))
	if got := SecretValues(m); len(got) != 1 || got[0] != "s3cr3t-value-123" {
		t.Errorf("secrets = %v", got)
	}
	m, _ = ParseUserConfig([]byte(`{"oidc": {"client_secret": ""}}`))
	if got := SecretValues(m); len(got) != 0 {
		t.Errorf("empty secret = %v", got)
	}
}

func TestBuildConfigRejectsBadFixed(t *testing.T) {
	if _, err := BuildConfig(map[string]any{}, FixedParams{ServerURL: "ftp://x", TrustedProxy: netip.MustParseAddr("198.18.20.2")}); err == nil {
		t.Error("bad server_url accepted")
	}
	if _, err := BuildConfig(map[string]any{}, FixedParams{ServerURL: "https://x"}); err == nil {
		t.Error("missing trusted proxy accepted")
	}
	// 入力の map は書き換えない（巻き戻しや再試行で同じ値を使うため）
	m, _ := ParseUserConfig([]byte(`{"server_url": "https://evil", "database": {"type": "postgres"}}`))
	if _, err := BuildConfig(m, fixedTestParams()); err != nil {
		t.Fatal(err)
	}
	if m["server_url"] != "https://evil" {
		t.Error("input was modified")
	}
}
