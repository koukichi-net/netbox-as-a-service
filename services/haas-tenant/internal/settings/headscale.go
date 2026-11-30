package settings

import (
	"bytes"
	"fmt"

	"go.yaml.in/yaml/v3"
)

// kv と omap は、キーの順序を保つ地図（書き出す config.yaml を config-example.yaml と同じ順に並べるため）。
type kv struct {
	K string
	V any
}

type omap []kv

// toAny は omap を入れ子の map[string]any にする（ジョブの JSON に入れるため）。
func toAny(v any) any {
	switch x := v.(type) {
	case omap:
		m := make(map[string]any, len(x))
		for _, e := range x {
			m[e.K] = toAny(e.V)
		}
		return m
	case []omap:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toAny(e)
		}
		return out
	}
	return v
}

// toNode は omap を YAML のノードにする（キーの順序を保つ）。
func toNode(v any) (*yaml.Node, error) {
	switch x := v.(type) {
	case omap:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, e := range x {
			val, err := toNode(e.V)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.K}, val)
		}
		return n, nil
	case []omap:
		n := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, e := range x {
			c, err := toNode(e)
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, c)
		}
		return n, nil
	case map[string][]string:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range sortedKeys(x) {
			c, err := toNode(x[k])
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, c)
		}
		return n, nil
	case map[string]string:
		n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range sortedKeys(x) {
			c, err := toNode(x[k])
			if err != nil {
				return nil, err
			}
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, c)
		}
		return n, nil
	}
	n := &yaml.Node{}
	if err := n.Encode(v); err != nil {
		return nil, err
	}
	return n, nil
}

func (s Settings) dnsMap() omap {
	d := s.DNS
	records := make([]omap, len(d.ExtraRecords))
	for i, r := range d.ExtraRecords {
		records[i] = omap{{"name", r.Name}, {"type", r.Type}, {"value", r.Value}}
	}
	split := map[string][]string{}
	for k, v := range d.Nameservers.Split {
		split[k] = append([]string{}, v...)
	}
	return omap{
		{"magic_dns", d.MagicDNS},
		{"base_domain", d.BaseDomain},
		{"override_local_dns", d.OverrideLocalDNS},
		{"nameservers", omap{{"global", append([]string{}, d.Nameservers.Global...)}, {"split", split}}},
		{"search_domains", append([]string{}, d.SearchDomains...)},
		{"extra_records", records},
	}
}

// oidcMap は OIDC を有効にしたときの oidc の中身。secret は平文で入る（ジョブ用）か、伏せ字（書き出し用）。
func (s Settings) oidcMap(secret string) omap {
	o := s.OIDC
	params := map[string]string{}
	for k, v := range o.ExtraParams {
		params[k] = v
	}
	return omap{
		{"issuer", o.Issuer},
		{"client_id", o.ClientID},
		{"client_secret", secret},
		{"use_expiry_from_token", o.UseExpiryFromToken},
		{"scope", append([]string{}, o.Scope...)},
		{"email_verified_required", o.EmailVerifiedRequired},
		{"extra_params", params},
		{"allowed_domains", append([]string{}, o.AllowedDomains...)},
		{"allowed_users", append([]string{}, o.AllowedUsers...)},
		{"allowed_groups", append([]string{}, o.AllowedGroups...)},
		{"pkce", omap{{"enabled", o.PKCE.Enabled}, {"method", o.PKCE.Method}}},
	}
}

func (s Settings) userConfig(secret string) omap {
	out := omap{
		{"prefixes", omap{{"allocation", s.Prefixes.Allocation}}},
		{"node", omap{
			{"expiry", s.Node.Expiry},
			{"ephemeral", omap{{"inactivity_timeout", s.Node.EphemeralInactivityTimeout}}},
		}},
		{"dns", s.dnsMap()},
	}
	// Headscale は oidc.issuer があるときだけ OIDC を使う（oidc.enabled というキーは無い）。無効なら oidc を書かない
	if s.OIDC.Enabled {
		out = append(out, kv{"oidc", s.oidcMap(secret)})
	}
	out = append(out, kv{"taildrop", omap{{"enabled", s.Taildrop.Enabled}}})
	return out
}

// UserConfig はジョブで provisioner に渡す user_config（Headscale 0.29.8 のキーの形）。
// OIDC が有効なら oidc.client_secret に平文のシークレットが入るので、ジョブの応答以外に出さないこと。
// provisioner はこの上に運営の固定値（haas-design.md 3.2）を重ねる。
func (s Settings) UserConfig(secret string) map[string]any {
	return toAny(s.userConfig(secret)).(map[string]any)
}

// Fixed は運営が固定する値のうち、テナントごと・配備ごとに変わるもの（書き出しに使う）。
type Fixed struct {
	ServerURL      string
	TrustedProxies []string // 例 198.18.20.2/32
}

// RedactedSecret は書き出しでクライアントシークレットの代わりに入れる値。
const RedactedSecret = "********"

// Export は settings を Headscale 0.29.8 の config.yaml の書式に戻す（haas-design.md 4.2）。
// 運営が固定するキー（3.2）も実際に provisioner が重ねる値で入れ、クライアントシークレットは伏せる。
// 固定のキーと値は haas-provisioner の stack の config.golden.yaml と同じにする（TestExportMatchesProvisioner）。
// provisioner は grpc_listen_addr、cli、空の値の tls_cert_path・tls_key_path・tls_letsencrypt_hostname・acme_url・acme_email
// 以外の tls_*・acme_* を書かないので、ここでも書かない。
func (s Settings) Export(headscaleID string, f Fixed) ([]byte, error) {
	trusted := append([]string{}, f.TrustedProxies...)
	oidc := omap{{"only_start_if_oidc_is_available", true}}
	if s.OIDC.Enabled {
		oidc = append(oidc, s.oidcMap(RedactedSecret)...)
	}
	doc := omap{
		{"server_url", f.ServerURL},
		{"listen_addr", "0.0.0.0:8080"},
		{"metrics_listen_addr", ""},
		{"grpc_allow_insecure", false},
		{"trusted_proxies", trusted},
		{"noise", omap{{"private_key_path", "/var/lib/headscale/noise_private.key"}}},
		{"prefixes", omap{
			{"v4", "100.64.0.0/10"},
			{"v6", "fd7a:115c:a1e0::/48"},
			{"allocation", s.Prefixes.Allocation},
		}},
		{"derp", omap{
			{"server", omap{{"enabled", false}}},
			{"urls", []string{"https://controlplane.tailscale.com/derpmap/default"}},
			{"paths", []string{}},
			{"auto_update_enabled", true},
			{"update_frequency", "3h"},
		}},
		{"disable_check_updates", true},
		{"node", omap{
			{"expiry", s.Node.Expiry},
			{"ephemeral", omap{{"inactivity_timeout", s.Node.EphemeralInactivityTimeout}}},
		}},
		{"database", omap{
			{"type", "sqlite"},
			{"debug", false},
			{"sqlite", omap{{"path", "/var/lib/headscale/db.sqlite"}, {"write_ahead_log", true}}},
		}},
		{"acme_url", ""},
		{"acme_email", ""},
		{"tls_letsencrypt_hostname", ""},
		{"tls_cert_path", ""},
		{"tls_key_path", ""},
		{"log", omap{{"level", "info"}, {"format", "json"}}},
		{"policy", omap{{"mode", "database"}}},
		{"dns", s.dnsMap()},
		{"unix_socket", "/var/run/headscale/headscale.sock"},
		{"unix_socket_permission", "0770"},
		{"oidc", oidc},
		{"logtail", omap{{"enabled", false}}},
		{"taildrop", omap{{"enabled", s.Taildrop.Enabled}}},
	}
	root, err := toNode(doc)
	if err != nil {
		return nil, err
	}
	root.HeadComment = fmt.Sprintf("Headscale as a Service が %s のために書き出した設定（Headscale %s の書式）。\n"+
		"運営が固定している値も入っています。取り込みで反映されるのは DNS、OIDC、node、prefixes.allocation、taildrop だけです。\n"+
		"OIDC のクライアントシークレットは伏せています。", headscaleID, HeadscaleVersion)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
