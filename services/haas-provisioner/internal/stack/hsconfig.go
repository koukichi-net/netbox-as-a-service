package stack

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// MaxUserConfig は job の user_config の大きさの上限（haas-tenant は settings 全体を 256KiB に抑える）。
const MaxUserConfig = 1 << 20

// Tailscale の公開 DERP の一覧（Headscale の既定）。組み込みの DERP は使わない（docs/haas-design.md 1 章）
const DefaultDERPMapURL = "https://controlplane.tailscale.com/derpmap/default"

// Headscale が扱える IP アドレスの範囲（Tailscale の CGNAT と ULA）。利用者には変えさせない（docs/haas-design.md 4.1）
const (
	PrefixV4 = "100.64.0.0/10"
	PrefixV6 = "fd7a:115c:a1e0::/48"
)

// Headscale のコンテナの中のパス
const (
	ConfigMountDir = "/etc/headscale"
	DataDir        = "/var/lib/headscale"
	SocketDir      = "/var/run/headscale"
)

// FixedParams は運営が固定する値のうち、テナントや環境で変わるもの。
type FixedParams struct {
	ServerURL    string     // https://<id>.<BASE_DOMAIN>（開発は http とポート付き）
	TrustedProxy netip.Addr // haas-tenant-edge での Traefik のアドレス
}

// operatorStrippedKeys は、運営が利用者の設定から必ず取り除くキー（ドットで区切った位置）。下の fixedValues で上書きするものに加え、
// ファイルのパスを取るキー（ホストやコンテナのファイルを読ませない）と、CLI の接続先（provisioner の healthcheck と
// apikeys create がつなぐ先を変えさせない）、待ち受けの既定に任せるキーを消す（docs/haas-design.md 3.2）。
var operatorStrippedKeys = []string{
	"grpc_listen_addr",               // 既定のまま（TLS が無いので、grpc_allow_insecure: false ならリモートの gRPC は起動しない）
	"dns.extra_records_path",         // ファイルを読ませない
	"oidc.client_secret_path",        // 同上（client_secret と同時に書くと起動しない）
	"acl_policy_path",                // policy.path の古い名前
	"tuning",                         // 運営が調整する
	"cli",                            // cli.address などで CLI の接続先を変えさせない
	"tls_letsencrypt_cache_dir",      // ACME は使わない（下で tls_letsencrypt_hostname を空にする）
	"tls_letsencrypt_challenge_type", // 空にすると起動しない（HTTP-01 か TLS-ALPN-01 だけ）ので既定に任せる
	"tls_letsencrypt_listen",
}

// fixedValues は利用者の設定の上に必ず重ねる値（docs/haas-design.md 3.2）。値が map のキーは、利用者の値を
// 混ぜずにその下を丸ごと置き換える（database、derp、noise、policy、log、logtail）。
func fixedValues(p FixedParams) map[string]any {
	return map[string]any{
		"server_url":          p.ServerURL,
		"listen_addr":         fmt.Sprintf("0.0.0.0:%d", HeadscalePort),
		"metrics_listen_addr": "", // 無効
		"grpc_allow_insecure": false,
		"trusted_proxies":     []any{netip.PrefixFrom(p.TrustedProxy, p.TrustedProxy.BitLen()).String()},
		"noise": map[string]any{
			"private_key_path": DataDir + "/noise_private.key",
		},
		"prefixes.v4": PrefixV4,
		"prefixes.v6": PrefixV6,
		"database": map[string]any{
			"type":  "sqlite",
			"debug": false,
			"sqlite": map[string]any{
				"path":            DataDir + "/db.sqlite",
				"write_ahead_log": true,
			},
		},
		"derp": map[string]any{
			"server":              map[string]any{"enabled": false},
			"urls":                []any{DefaultDERPMapURL},
			"paths":               []any{},
			"auto_update_enabled": true,
			"update_frequency":    "3h",
		},
		// TLS は Traefik が終端する
		"tls_cert_path":            "",
		"tls_key_path":             "",
		"tls_letsencrypt_hostname": "",
		"acme_url":                 "",
		"acme_email":               "",
		// ACL を API で書けるようにする（policy.path は使わない）
		"policy":                 map[string]any{"mode": "database"},
		"unix_socket":            SocketDir + "/headscale.sock",
		"unix_socket_permission": "0770",
		"log":                    map[string]any{"level": "info", "format": "json"},
		"logtail":                map[string]any{"enabled": false},
		// 起動のたびと CLI（healthcheck を含む）の実行のたびに GitHub へ版を確かめに行かせない
		"disable_check_updates": true,
		// OIDC の設定が誤っていたら起動に失敗させ、reconfigure を巻き戻す
		"oidc.only_start_if_oidc_is_available": true,
	}
}

// ErrInvalidUserConfig は user_config を読めないこと（再試行しても直らない）。
var ErrInvalidUserConfig = errors.New("invalid user_config")

var yamlLineRe = regexp.MustCompile(`line \d+`)

// ParseUserConfig は user_config（YAML か JSON のマッピング。空なら空の設定）を読む。
// エラー文には中身を入れない（クライアントシークレットが入っているため）。
func ParseUserConfig(raw []byte) (map[string]any, error) {
	if len(raw) > MaxUserConfig {
		return nil, fmt.Errorf("%w: larger than %d bytes", ErrInvalidUserConfig, MaxUserConfig)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		// yaml のエラー文は値の一部を引用することがあるので、行番号だけを残す
		where := strings.Join(yamlLineRe.FindAllString(err.Error(), 3), ", ")
		if where == "" {
			where = "parse error"
		}
		return nil, fmt.Errorf("%w: not valid YAML/JSON (%s)", ErrInvalidUserConfig, where)
	}
	if doc == nil {
		return map[string]any{}, nil
	}
	if _, ok := doc.(map[string]any); !ok {
		if _, ok := doc.(map[any]any); !ok {
			return nil, fmt.Errorf("%w: top level must be a mapping", ErrInvalidUserConfig)
		}
	}
	m, err := normalize(doc, "")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidUserConfig, err)
	}
	return m.(map[string]any), nil
}

// freeFormMaps は、キーが利用者のデータ（ドメイン名など）で、ドットを含んでよいマッピングの位置。
var freeFormMaps = map[string]bool{
	"dns.nameservers.split": true,
	"oidc.extra_params":     true,
}

// normalize は YAML のマッピングを map[string]any にそろえ、キーを小文字にする。Headscale が使う viper は
// キーの大文字と小文字を区別せず、ドットを含むキー（"noise.private_key_path" など）を入れ子の位置として読む。
// そのままでは固定値を上書きされるので、小文字にすると重なるキーと、データ以外の位置のドットを含むキーは断る。
func normalize(v any, path string) (any, error) {
	var entries map[string]any
	switch x := v.(type) {
	case map[string]any:
		entries = x
	case map[any]any:
		entries = make(map[string]any, len(x))
		for k, e := range x {
			entries[fmt.Sprint(k)] = e
		}
	case []any:
		for i, e := range x {
			n, err := normalize(e, path+"[]")
			if err != nil {
				return nil, err
			}
			x[i] = n
		}
		return x, nil
	default:
		return v, nil
	}
	out := make(map[string]any, len(entries))
	for k, e := range entries {
		lk := strings.ToLower(k)
		where := lk
		if path != "" {
			where = path + "." + lk
		}
		if strings.Contains(lk, ".") && !freeFormMaps[path] {
			return nil, fmt.Errorf("key %q must not contain a dot (use nested mappings)", where)
		}
		if _, dup := out[lk]; dup {
			return nil, fmt.Errorf("duplicate key %q (keys are case-insensitive)", where)
		}
		n, err := normalize(e, where)
		if err != nil {
			return nil, err
		}
		out[lk] = n
	}
	return out, nil
}

// BuildConfig は利用者の設定に運営の固定値を重ねた Headscale の config.yaml を返す。
// 同じ入力からは同じバイト列になる（キーは辞書順）ので、中身のハッシュで変化を判定できる。
func BuildConfig(user map[string]any, p FixedParams) ([]byte, error) {
	if !strings.HasPrefix(p.ServerURL, "https://") && !strings.HasPrefix(p.ServerURL, "http://") {
		return nil, fmt.Errorf("invalid server_url %q", p.ServerURL)
	}
	if !p.TrustedProxy.IsValid() {
		return nil, errors.New("trusted proxy address is required")
	}
	cfg := deepCopy(user).(map[string]any)
	for _, k := range operatorStrippedKeys {
		deletePath(cfg, k)
	}
	for k := range cfg {
		// TLS と ACME のキーはすべて運営の値にする（下で空を入れるもの以外は既定に任せる）
		if strings.HasPrefix(k, "tls_") || strings.HasPrefix(k, "acme_") {
			delete(cfg, k)
		}
	}
	fixed := fixedValues(p)
	keys := make([]string, 0, len(fixed))
	for k := range fixed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		setPath(cfg, k, fixed[k])
	}
	var buf bytes.Buffer
	buf.WriteString("# このファイルは haas-provisioner が作る。手で書き換えない（次の provision / reconfigure で上書きされる）。\n")
	buf.WriteString("# 利用者の設定（haas-tenant の settings）に、運営が固定する値（docs/haas-design.md 3.2）を重ねたもの。\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ConfigHash は config.yaml の中身の sha256（compose のラベルに入れる）。
func ConfigHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SecretValues は設定の中の秘密の値（伏せ字にするもの）を返す。今は OIDC のクライアントシークレットだけ。
func SecretValues(user map[string]any) []string {
	var out []string
	if oidc, ok := user["oidc"].(map[string]any); ok {
		if s, ok := oidc["client_secret"].(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// setPath は "a.b.c" の位置に値を入れる。途中がマッピングでなければマッピングで置き換える。
func setPath(m map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = deepCopy(v)
}

// deletePath は "a.b.c" の位置のキーを消す（無ければ何もしない）。
func deletePath(m map[string]any, path string) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, parts[len(parts)-1])
}

func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopy(e)
		}
		return out
	}
	return v
}
