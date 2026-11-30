package settings

import (
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"
)

// 取り込まなかったキーの理由（ignored[].reason）
const (
	ReasonFixed       = "fixed"       // 運営が値を固定している
	ReasonUnsupported = "unsupported" // Headscale 0.29 で使えなくなったキー
	ReasonUnknown     = "unknown"     // Headscale の設定に無いキー
	ReasonSecret      = "secret"      // シークレットは取り込まない（OIDC の画面で入れ直す）
)

// Ignored は取り込まなかったキー。
type Ignored struct {
	Key     string `json:"key"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// ImportResult は取り込みの結果（下書き。保存はしない）。
type ImportResult struct {
	Settings Settings  `json:"settings"`
	Ignored  []Ignored `json:"ignored"`
}

// fixedKeys は運営が固定するキー（haas-design.md 3.2 と、settings に無い Headscale 0.29.8 のキー）。
// 値が地図のキーは、その下を丸ごと固定として扱う。
var fixedKeys = map[string]string{
	"server_url":                           "公開 URL は運営が決めます",
	"listen_addr":                          "待ち受けは運営が固定しています",
	"metrics_listen_addr":                  "メトリクスは無効に固定しています",
	"grpc_listen_addr":                     "gRPC は運営が固定しています",
	"grpc_allow_insecure":                  "gRPC は運営が固定しています",
	"trusted_proxies":                      "運営の入口（Traefik）に固定しています",
	"noise":                                "鍵の置き場は運営が固定しています",
	"prefixes.v4":                          "IP アドレスの範囲は固定です",
	"prefixes.v6":                          "IP アドレスの範囲は固定です",
	"derp":                                 "中継（DERP）は Tailscale の公開 DERP に固定しています",
	"disable_check_updates":                "運営が固定しています",
	"node.routes":                          "運営が固定しています（既定値）",
	"database":                             "データベースは運営が固定しています",
	"acme_url":                             "TLS は運営の入口が終端します",
	"acme_email":                           "TLS は運営の入口が終端します",
	"tls_letsencrypt_hostname":             "TLS は運営の入口が終端します",
	"tls_letsencrypt_cache_dir":            "TLS は運営の入口が終端します",
	"tls_letsencrypt_challenge_type":       "TLS は運営の入口が終端します",
	"tls_letsencrypt_listen":               "TLS は運営の入口が終端します",
	"tls_cert_path":                        "TLS は運営の入口が終端します",
	"tls_key_path":                         "TLS は運営の入口が終端します",
	"log":                                  "ログの形式は運営が固定しています",
	"policy":                               "ACL はポータルの ACL の画面で貼ってください（policy は database に固定しています）",
	"dns.extra_records_path":               "ファイルは読めません。追加のレコードは dns.extra_records に書いてください",
	"unix_socket":                          "運営が固定しています",
	"unix_socket_permission":               "運営が固定しています",
	"oidc.only_start_if_oidc_is_available": "運営が true に固定しています",
	"oidc.client_secret_path":              "ファイルは読めません。シークレットは OIDC の画面で入れてください",
	"logtail":                              "運営が無効に固定しています",
	"auto_update":                          "運営が固定しています（既定値）",
	"tuning":                               "運営が固定しています（既定値）",
	"cli":                                  "CLI の設定は使いません",
}

// removedKeys は Headscale 0.29.8 が起動を拒むキー（hscontrol/types/config.go の validateServerConfig）。
var removedKeys = map[string]string{
	"acl_policy_path":               "Headscale 0.29 では使えません（policy.path に替わりました。ACL はポータルの ACL の画面で貼ってください）",
	"dns_config":                    "Headscale 0.29 では使えません（dns に替わりました）",
	"dns.use_username_in_magic_dns": "Headscale 0.29 では使えません",
	"oidc.strip_email_domain":       "Headscale 0.26 で削除されました",
	"oidc.map_legacy_users":         "Headscale 0.26 で削除されました",
	"oidc.expiry":                   "Headscale 0.29 では使えません（node.expiry に替わりました）",
	"randomize_client_port":         "Headscale 0.29 で削除されました（ACL の randomizeClientPort に移りました）",
}

// parentKeys は、下のキーを 1 つずつ見る地図。
var parentKeys = map[string]bool{
	"dns": true, "dns.nameservers": true, "oidc": true, "oidc.pkce": true,
	"node": true, "node.ephemeral": true, "prefixes": true, "taildrop": true,
}

type importer struct {
	s           Settings
	ignored     []Ignored
	errs        Errors
	seen        map[string]bool
	oidcSeen    bool // oidc の下の、settings に写すキーがあった
	legacyEphem *yaml.Node
}

// Import は利用者が貼った config.yaml を読み、settings に当たるキーだけを写した下書きを返す（haas-design.md 4.2）。
// 写さなかったキーは理由を付けて ignored に入れる。省いた項目は既定値（headscaleID が空なら base_domain は空のまま）。
// 返す Errors のパスは、YAML の誤りなら "config_yaml"・"config_yaml.<キー>"、値の検査なら "settings.<項目>"。
// oidc.client_secret は取り込まない（応答に出さないため）。シークレットが無いので OIDC は常に無効の下書きにし、
// OIDC の項目があれば「保存したあとシークレットを入れて有効にする」案内を ignored に secret として 1 件入れる。
//
// アンカー・エイリアス・マージキーと重複したキーを含む設定ファイルは断る（エイリアスを展開すると入力の何倍にも
// 膨らみうるため。重複したキーは Headscale が起動を拒むため）。木を歩く前にノードの数も確かめる。
func Import(src []byte, headscaleID string, o ValidateOptions) (*ImportResult, Errors) {
	if len(src) > MaxConfigYAMLBytes {
		return nil, Errors{"config_yaml": fmt.Sprintf("設定ファイルが大きすぎます（%d KiB まで）", MaxConfigYAMLBytes>>10)}
	}
	if strings.TrimSpace(string(src)) == "" {
		return nil, Errors{"config_yaml": "設定ファイルが空です"}
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, Errors{"config_yaml": "YAML を解釈できません: " + yamlErrorText(err)}
	}
	if msg := checkTree(&doc); msg != "" {
		return nil, Errors{"config_yaml": msg}
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, Errors{"config_yaml": "設定ファイルの一番上はキーと値の組（地図）にしてください"}
	}
	im := &importer{s: Defaults(headscaleID), errs: Errors{}, seen: map[string]bool{}}
	im.s.DNS.BaseDomain = ""
	im.walk(root, "")
	if im.legacyEphem != nil && !im.seen["node.ephemeral.inactivity_timeout"] {
		im.setDuration(im.legacyEphem, "ephemeral_node_inactivity_timeout", &im.s.Node.EphemeralInactivityTimeout)
	}
	if len(im.errs) > 0 {
		return nil, im.errs
	}
	// シークレットを取り込まないので、OIDC は無効の下書きにする（有効にしたまま保存するとシークレットが無くて断られる）
	im.s.OIDC.Enabled = false
	switch {
	case im.seen["oidc.client_secret"]:
		im.ignore("oidc.client_secret", ReasonSecret, oidcSecretMessage)
	case im.oidcSeen:
		im.ignore("oidc", ReasonSecret, oidcSecretMessage)
	}
	im.s.Normalize(headscaleID)
	if errs := im.s.Validate(o); len(errs) > 0 {
		return nil, Errors(errs.Prefixed("settings"))
	}
	if im.ignored == nil {
		im.ignored = []Ignored{}
	}
	return &ImportResult{Settings: im.s, Ignored: im.ignored}, nil
}

// yamlErrorText は YAML のエラー文から、値（秘密を含みうる）を除いて行番号などだけを残す。
func yamlErrorText(err error) string {
	var te *yaml.TypeError
	if errors.As(err, &te) {
		return "型の誤り"
	}
	msg := err.Error()
	// "yaml: line 3: mapping values are not allowed in this context" の形。値は含まれない
	if strings.HasPrefix(msg, "yaml: ") && len(msg) < 200 {
		return strings.TrimPrefix(msg, "yaml: ")
	}
	return "書式の誤り"
}

// oidcSecretMessage は、OIDC の項目を写したときの案内（ignored の secret）。
const oidcSecretMessage = "シークレットは取り込みません。保存したあと OIDC のタブでシークレットを入力し、有効にしてください"

// MaxConfigYAMLNodes は取り込む設定ファイルのノードの数の上限（config-example.yaml は約 200）。
const MaxConfigYAMLNodes = 20000

// checkTree は木を歩く前に、ノードの数、アンカー・エイリアス・マージキー、重複したキーを確かめる。
// 問題があれば利用者に見せる文を返す（値は含めない）。再帰はノードの数の上限までで止まる。
func checkTree(doc *yaml.Node) string {
	count := 0
	var visit func(n *yaml.Node) string
	visit = func(n *yaml.Node) string {
		count++
		if count > MaxConfigYAMLNodes {
			return fmt.Sprintf("設定ファイルの要素が多すぎます（%d 個まで）", MaxConfigYAMLNodes)
		}
		if n.Kind == yaml.AliasNode || n.Anchor != "" {
			return "アンカーとエイリアス（& と *）は使えません。値をそれぞれの場所に書いてください"
		}
		if n.Kind == yaml.MappingNode {
			seen := map[string]bool{}
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := n.Content[i]
				if k.Tag == "!!merge" || (k.Kind == yaml.ScalarNode && k.Value == "<<") {
					return "マージキー（<<）は使えません。値をそれぞれの場所に書いてください"
				}
				if k.Kind == yaml.ScalarNode {
					// Headscale（viper）はキーの大文字と小文字を区別しないので、それだけが違うキーも重複とみなす
					lk := strings.ToLower(k.Value)
					if seen[lk] {
						return fmt.Sprintf("%d 行目: キー %s が重複しています（Headscale は起動しません）", k.Line, truncate(k.Value, 80))
					}
					seen[lk] = true
				}
			}
		}
		for _, c := range n.Content {
			if msg := visit(c); msg != "" {
				return msg
			}
		}
		return ""
	}
	return visit(doc)
}

func isNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null"
}

func (im *importer) ignore(key, reason, msg string) {
	im.ignored = append(im.ignored, Ignored{Key: key, Reason: reason, Message: msg})
}

func (im *importer) walk(m *yaml.Node, prefix string) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		// Headscale（viper）はキーの大文字と小文字を区別しない
		key := strings.ToLower(k.Value)
		path := prefix + key
		if k.Kind != yaml.ScalarNode || key == "" {
			im.ignore(truncate(prefix+k.Value, 200), ReasonUnknown, "Headscale の設定に無いキーです")
			continue
		}
		if set, ok := leafSetters[path]; ok {
			im.seen[path] = true
			if strings.HasPrefix(path, "oidc.") {
				im.oidcSeen = true
			}
			if !isNull(v) {
				set(im, v, path)
			}
			continue
		}
		switch {
		case path == "oidc.client_secret":
			// 案内は Import の最後に 1 件だけ入れる
			im.seen[path] = true
		case path == "ephemeral_node_inactivity_timeout":
			// 0.29.8 でも読まれる古い名前（警告つき）。新しい名前が無いときだけ使う
			im.legacyEphem = v
		case removedKeys[path] != "":
			im.ignore(path, ReasonUnsupported, removedKeys[path])
		case fixedKeys[path] != "":
			im.ignore(path, ReasonFixed, fixedKeys[path])
		case parentKeys[path] && v.Kind == yaml.MappingNode:
			im.walk(v, path+".")
		case parentKeys[path] && isNull(v):
			// "oidc:" だけの空の地図
		default:
			im.ignore(truncate(path, 200), ReasonUnknown, "Headscale "+HeadscaleVersion+" の設定に無いキーです")
		}
	}
}

func (im *importer) fail(path, msg string) { im.errs["config_yaml."+path] = msg }

func (im *importer) scalar(v *yaml.Node, path string) (string, bool) {
	if v.Kind != yaml.ScalarNode {
		im.fail(path, "文字や数などの値にしてください")
		return "", false
	}
	return v.Value, true
}

func (im *importer) setBool(v *yaml.Node, path string, dst *bool) {
	s, ok := im.scalar(v, path)
	if !ok {
		return
	}
	switch strings.ToLower(s) {
	case "true":
		*dst = true
	case "false":
		*dst = false
	default:
		im.fail(path, "true か false にしてください")
	}
}

func (im *importer) setString(v *yaml.Node, path string, dst *string) {
	if s, ok := im.scalar(v, path); ok {
		*dst = s
	}
}

func (im *importer) setDuration(v *yaml.Node, path string, dst *string) {
	// Headscale は数だけの値も読む（node.expiry の 0 など）。文字にしてから settings の検査に任せる
	im.setString(v, path, dst)
}

// stringList は文字の並び。Headscale（viper の GetStringSlice）と同じく、1 つの文字なら空白で区切る。
func (im *importer) stringList(v *yaml.Node, path string) ([]string, bool) {
	switch v.Kind {
	case yaml.ScalarNode:
		return strings.Fields(v.Value), true
	case yaml.SequenceNode:
		out := make([]string, 0, len(v.Content))
		for _, c := range v.Content {
			if c.Kind != yaml.ScalarNode {
				im.fail(path, "文字の並びにしてください")
				return nil, false
			}
			out = append(out, c.Value)
		}
		return out, true
	}
	im.fail(path, "文字の並びにしてください")
	return nil, false
}

func (im *importer) setList(v *yaml.Node, path string, dst *[]string) {
	if xs, ok := im.stringList(v, path); ok {
		*dst = xs
	}
}

var leafSetters = map[string]func(im *importer, v *yaml.Node, path string){
	"dns.magic_dns":          func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.DNS.MagicDNS) },
	"dns.base_domain":        func(im *importer, v *yaml.Node, p string) { im.setString(v, p, &im.s.DNS.BaseDomain) },
	"dns.override_local_dns": func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.DNS.OverrideLocalDNS) },
	"dns.nameservers.global": func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.DNS.Nameservers.Global) },
	"dns.nameservers.split": func(im *importer, v *yaml.Node, p string) {
		if v.Kind != yaml.MappingNode {
			im.fail(p, "ドメインとネームサーバーの並びの地図にしてください")
			return
		}
		split := map[string][]string{}
		for i := 0; i+1 < len(v.Content); i += 2 {
			k, val := v.Content[i], v.Content[i+1]
			xs, ok := im.stringList(val, p+"."+k.Value)
			if !ok {
				return
			}
			split[k.Value] = xs
		}
		im.s.DNS.Nameservers.Split = split
	},
	"dns.search_domains": func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.DNS.SearchDomains) },
	"dns.extra_records": func(im *importer, v *yaml.Node, p string) {
		if v.Kind != yaml.SequenceNode {
			im.fail(p, "name・type・value の並びにしてください")
			return
		}
		recs := make([]ExtraRecord, 0, len(v.Content))
		for idx, c := range v.Content {
			ep := fmt.Sprintf("%s[%d]", p, idx)
			if c.Kind != yaml.MappingNode {
				im.fail(ep, "name・type・value の地図にしてください")
				return
			}
			var r ExtraRecord
			for i := 0; i+1 < len(c.Content); i += 2 {
				k, val := c.Content[i], c.Content[i+1]
				switch strings.ToLower(k.Value) {
				case "name":
					im.setString(val, ep+".name", &r.Name)
				case "type":
					im.setString(val, ep+".type", &r.Type)
				case "value":
					im.setString(val, ep+".value", &r.Value)
				default:
					im.fail(ep, "name・type・value 以外のキーは書けません: "+truncate(k.Value, 80))
				}
			}
			recs = append(recs, r)
		}
		im.s.DNS.ExtraRecords = recs
	},
	"oidc.issuer":                  func(im *importer, v *yaml.Node, p string) { im.setString(v, p, &im.s.OIDC.Issuer) },
	"oidc.client_id":               func(im *importer, v *yaml.Node, p string) { im.setString(v, p, &im.s.OIDC.ClientID) },
	"oidc.scope":                   func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.OIDC.Scope) },
	"oidc.allowed_domains":         func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.OIDC.AllowedDomains) },
	"oidc.allowed_users":           func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.OIDC.AllowedUsers) },
	"oidc.allowed_groups":          func(im *importer, v *yaml.Node, p string) { im.setList(v, p, &im.s.OIDC.AllowedGroups) },
	"oidc.pkce.enabled":            func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.OIDC.PKCE.Enabled) },
	"oidc.pkce.method":             func(im *importer, v *yaml.Node, p string) { im.setString(v, p, &im.s.OIDC.PKCE.Method) },
	"oidc.email_verified_required": func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.OIDC.EmailVerifiedRequired) },
	"oidc.use_expiry_from_token":   func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.OIDC.UseExpiryFromToken) },
	"oidc.extra_params": func(im *importer, v *yaml.Node, p string) {
		if v.Kind != yaml.MappingNode {
			im.fail(p, "キーと値の地図にしてください")
			return
		}
		params := map[string]string{}
		for i := 0; i+1 < len(v.Content); i += 2 {
			k, val := v.Content[i], v.Content[i+1]
			s, ok := im.scalar(val, p+"."+k.Value)
			if !ok {
				return
			}
			// viper はキーを小文字にして読む
			params[strings.ToLower(k.Value)] = s
		}
		im.s.OIDC.ExtraParams = params
	},
	"node.expiry": func(im *importer, v *yaml.Node, p string) { im.setDuration(v, p, &im.s.Node.Expiry) },
	"node.ephemeral.inactivity_timeout": func(im *importer, v *yaml.Node, p string) {
		im.setDuration(v, p, &im.s.Node.EphemeralInactivityTimeout)
	},
	"prefixes.allocation": func(im *importer, v *yaml.Node, p string) { im.setString(v, p, &im.s.Prefixes.Allocation) },
	"taildrop.enabled":    func(im *importer, v *yaml.Node, p string) { im.setBool(v, p, &im.s.Taildrop.Enabled) },
}
