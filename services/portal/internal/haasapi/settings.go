package haasapi

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Doc は haas-tenant の settings（haas-design.md 4.1）をそのままの形で持つ。
// PUT は settings の全体を送る（省いた項目は既定値に戻る）ので、portal が知らない項目があっても消さないよう、
// 読んだ JSON に画面で変えた節だけを重ねて送り返す（Doc.With）。
type Doc map[string]any

// Settings は settings を画面で使う形に読んだもの。
type Settings struct {
	DNS      DNS      `json:"dns"`
	OIDC     OIDC     `json:"oidc"`
	Node     NodeCfg  `json:"node"`
	Prefixes Prefixes `json:"prefixes"`
	Taildrop Taildrop `json:"taildrop"`
}

type DNS struct {
	MagicDNS         bool        `json:"magic_dns"`
	BaseDomain       string      `json:"base_domain"`
	OverrideLocalDNS bool        `json:"override_local_dns"`
	Nameservers      Nameservers `json:"nameservers"`
	SearchDomains    []string    `json:"search_domains"`
	ExtraRecords     []DNSRecord `json:"extra_records"`
}

type Nameservers struct {
	Global []string            `json:"global"`
	Split  map[string][]string `json:"split"`
}

type DNSRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// OIDC は OIDC 連携の設定。ClientSecret は書き込み専用（PUT のときだけ送る。空なら送らず、今の値を残す）。
type OIDC struct {
	Enabled               bool              `json:"enabled"`
	Issuer                string            `json:"issuer"`
	ClientID              string            `json:"client_id"`
	ClientSecret          string            `json:"client_secret,omitempty"`
	ClientSecretSet       bool              `json:"client_secret_set"`
	Scope                 []string          `json:"scope"`
	AllowedDomains        []string          `json:"allowed_domains"`
	AllowedUsers          []string          `json:"allowed_users"`
	AllowedGroups         []string          `json:"allowed_groups"`
	PKCE                  PKCE              `json:"pkce"`
	EmailVerifiedRequired bool              `json:"email_verified_required"`
	UseExpiryFromToken    bool              `json:"use_expiry_from_token"`
	ExtraParams           map[string]string `json:"extra_params"`
}

type PKCE struct {
	Enabled bool   `json:"enabled"`
	Method  string `json:"method"`
}

type NodeCfg struct {
	Expiry                     string `json:"expiry"`
	EphemeralInactivityTimeout string `json:"ephemeral_inactivity_timeout"`
}

type Prefixes struct {
	Allocation string `json:"allocation"`
}

type Taildrop struct {
	Enabled bool `json:"enabled"`
}

// Typed は画面で使う形に読む。読めない項目は既定の空の値になる。
func (d Doc) Typed() Settings {
	var s Settings
	b, err := json.Marshal(d)
	if err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// With は section（"dns" や "oidc"）に v の項目を重ねた新しい Doc を返す。section の中の portal が知らない項目は残す。
func (d Doc) With(section string, v any) (Doc, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var nv map[string]any
	if err := json.Unmarshal(b, &nv); err != nil {
		return nil, fmt.Errorf("section %s: %w", section, err)
	}
	out := Doc{}
	for k, val := range d {
		out[k] = val
	}
	merged := map[string]any{}
	if old, ok := d[section].(map[string]any); ok {
		for k, val := range old {
			merged[k] = val
		}
	}
	for k, val := range nv {
		merged[k] = val
	}
	out[section] = merged
	return out, nil
}

// forPut は PUT で送る形にする（読み出し専用の client_secret_set を外す）。
func (d Doc) forPut() Doc {
	out := Doc{}
	for k, v := range d {
		out[k] = v
	}
	if o, ok := d["oidc"].(map[string]any); ok {
		c := map[string]any{}
		for k, v := range o {
			if k != "client_secret_set" {
				c[k] = v
			}
		}
		out["oidc"] = c
	}
	return out
}

// DefaultSettings は haas-design.md 4.1 の既定値（申請の画面で、取り込んだ設定のうち既定から変わる項目を出すのに使う）。
// base_domain の既定は <headscale_id>.tailnet.internal（ID が決まっていなければ空）。
func DefaultSettings(headscaleID string) Doc {
	base := ""
	if headscaleID != "" {
		base = headscaleID + ".tailnet.internal"
	}
	return Doc{
		"dns": map[string]any{
			"magic_dns": true, "base_domain": base, "override_local_dns": false,
			"nameservers":    map[string]any{"global": []any{"1.1.1.1"}, "split": map[string]any{}},
			"search_domains": []any{}, "extra_records": []any{},
		},
		"oidc": map[string]any{
			"enabled": false, "issuer": "", "client_id": "", "client_secret_set": false,
			"scope":           []any{"openid", "profile", "email"},
			"allowed_domains": []any{}, "allowed_users": []any{}, "allowed_groups": []any{},
			"pkce":                    map[string]any{"enabled": true, "method": "S256"},
			"email_verified_required": true, "use_expiry_from_token": false, "extra_params": map[string]any{},
		},
		"node":     map[string]any{"expiry": "0", "ephemeral_inactivity_timeout": "30m"},
		"prefixes": map[string]any{"allocation": "sequential"},
		"taildrop": map[string]any{"enabled": true},
	}
}

// Change は 2 つの settings の違いの 1 行（Path は "dns.base_domain" の形）。
type Change struct {
	Path   string
	Before string
	After  string
}

// Diff は before から after への違いを、項目の名前の順に返す。中身の分からない項目も、JSON の文字にして比べる。
// クライアントシークレットそのもの（client_secret）は値を出さない。
func Diff(before, after Doc) []Change {
	a, b := map[string]string{}, map[string]string{}
	flatten("", map[string]any(before), a)
	flatten("", map[string]any(after), b)
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var out []Change
	for k := range keys {
		if strings.HasSuffix(k, "client_secret_set") {
			continue
		}
		if a[k] != b[k] {
			c := Change{Path: k, Before: a[k], After: b[k]}
			if strings.HasSuffix(k, "client_secret") {
				c.Before, c.After = maskSecret(a[k]), maskSecret(b[k])
			}
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func maskSecret(v string) string {
	if v == "" {
		return ""
	}
	return "（設定あり）"
}

// flatten は入れ子の map を「a.b.c」の名前にほどく。配列と、中身が文字列だけの map は 1 つの値にまとめる。
func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		// 分割 DNS（nameservers.split）や extra_params のような「名前 → 値」の表は、1 つの値にまとめる。
		if prefix != "" && isLeafTable(prefix) {
			out[prefix] = tableString(t)
			return
		}
		for k, val := range t {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			flatten(p, val, out)
		}
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			parts = append(parts, scalar(x))
		}
		out[prefix] = strings.Join(parts, ", ")
	default:
		out[prefix] = scalar(t)
	}
}

func isLeafTable(path string) bool {
	return strings.HasSuffix(path, "nameservers.split") || strings.HasSuffix(path, "extra_params")
}

func tableString(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" → "+scalarList(m[k]))
	}
	return strings.Join(parts, "; ")
}

func scalarList(v any) string {
	if xs, ok := v.([]any); ok {
		parts := make([]string, 0, len(xs))
		for _, x := range xs {
			parts = append(parts, scalar(x))
		}
		return strings.Join(parts, ", ")
	}
	return scalar(v)
}

func scalar(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "true"
		}
		return "false"
	case map[string]any:
		if t["type"] != nil && t["name"] != nil {
			// 追加のレコード
			return fmt.Sprintf("%v %v %v", t["name"], t["type"], t["value"])
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}
