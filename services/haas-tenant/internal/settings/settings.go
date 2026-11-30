// Package settings は、利用者が変えられる Headscale の設定（settings。haas-design.md 4 章）の
// 形、既定値、検査と、Headscale 0.29.8 の config.yaml の書式との変換を扱う。
//
// Headscale の設定の書式を知っているのはこのパッケージだけにする。provisioner は書式を知らず、
// ここで作った user_config の上に運営の固定値（haas-design.md 3.2）を重ねるだけ。
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/textutil"
)

// HeadscaleVersion はこのパッケージが合わせている Headscale の版（キー名の一次情報は v0.29.8 の
// config-example.yaml と hscontrol/types/config.go）。
const HeadscaleVersion = "0.29.8"

// 個数と長さの上限
const (
	MaxJSONBytes        = 256 << 10 // settings の JSON 全体
	MaxConfigYAMLBytes  = 256 << 10 // 取り込む config.yaml
	MaxExtraRecords     = 500
	MaxDomainLen        = 253
	MaxGlobalNS         = 32
	MaxSplitDomains     = 256
	MaxSplitNS          = 16
	MaxSearchDomains    = 64
	MaxScope            = 32
	MaxScopeLen         = 128
	MaxAllowedEntries   = 1000
	MaxAllowedEntryLen  = 256
	MaxExtraParams      = 32
	MaxExtraParamKeyLen = 128
	MaxExtraParamValLen = 1024
	MaxIssuerLen        = 2048
	MaxClientIDLen      = 1024
	MaxClientSecretLen  = 4096
	MaxNameserverURLLen = 2048
)

// MinEphemeralInactivityTimeout より長くないと Headscale が起動を拒む（keepalive の 60 秒 + 余裕）。
const MinEphemeralInactivityTimeout = 65 * time.Second

// 値の候補
const (
	AllocationSequential = "sequential"
	AllocationRandom     = "random"
	PKCES256             = "S256"
	PKCEPlain            = "plain"
)

type Settings struct {
	DNS      DNS      `json:"dns"`
	OIDC     OIDC     `json:"oidc"`
	Node     Node     `json:"node"`
	Prefixes Prefixes `json:"prefixes"`
	Taildrop Taildrop `json:"taildrop"`

	// dupSplit は Normalize で見つけた、そろえると重なる split のドメイン（Validate が誤りにする）
	dupSplit []string
}

type DNS struct {
	MagicDNS         bool          `json:"magic_dns"`
	BaseDomain       string        `json:"base_domain"`
	OverrideLocalDNS bool          `json:"override_local_dns"`
	Nameservers      Nameservers   `json:"nameservers"`
	SearchDomains    []string      `json:"search_domains"`
	ExtraRecords     []ExtraRecord `json:"extra_records"`
}

type Nameservers struct {
	Global []string            `json:"global"`
	Split  map[string][]string `json:"split"`
}

type ExtraRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

type OIDC struct {
	Enabled  bool   `json:"enabled"`
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	// ClientSecretSet は読み出し専用（DB にクライアントシークレットがあるか）。入力の値は無視する
	ClientSecretSet bool `json:"client_secret_set"`
	// ClientSecret は書き込み専用。Parse が取り出して空にするので、応答や DB の settings には入らない
	ClientSecret          *string           `json:"client_secret,omitempty"`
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

type Node struct {
	Expiry                     string `json:"expiry"`
	EphemeralInactivityTimeout string `json:"ephemeral_inactivity_timeout"`
}

type Prefixes struct {
	Allocation string `json:"allocation"`
}

type Taildrop struct {
	Enabled bool `json:"enabled"`
}

// DefaultBaseDomain は base_domain の既定値（<headscale_id>.tailnet.internal）。headscale_id が分からなければ空。
func DefaultBaseDomain(headscaleID string) string {
	if headscaleID == "" {
		return ""
	}
	return headscaleID + ".tailnet.internal"
}

// Defaults は既定値（haas-design.md 4.1 の例の値。split と extra_records は例なので既定は空）。
func Defaults(headscaleID string) Settings {
	return Settings{
		DNS: DNS{
			MagicDNS:         true,
			BaseDomain:       DefaultBaseDomain(headscaleID),
			OverrideLocalDNS: false,
			Nameservers:      Nameservers{Global: []string{"1.1.1.1"}, Split: map[string][]string{}},
			SearchDomains:    []string{},
			ExtraRecords:     []ExtraRecord{},
		},
		OIDC: OIDC{
			Scope:                 []string{"openid", "profile", "email"},
			AllowedDomains:        []string{},
			AllowedUsers:          []string{},
			AllowedGroups:         []string{},
			PKCE:                  PKCE{Enabled: true, Method: PKCES256},
			EmailVerifiedRequired: true,
			ExtraParams:           map[string]string{},
		},
		Node:     Node{Expiry: "0", EphemeralInactivityTimeout: "30m"},
		Prefixes: Prefixes{Allocation: AllocationSequential},
		Taildrop: Taildrop{Enabled: true},
	}
}

// Errors は検査の誤り（項目のパス → 文）。パスは settings の中のもの（例 "dns.base_domain"、"dns.extra_records[3].value"）。
type Errors map[string]string

func (e Errors) Error() string {
	keys := make([]string, 0, len(e))
	for k := range e {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(k + ": " + e[k])
	}
	return b.String()
}

// Prefixed は各パスの前に prefix（例 "settings"）を "." でつないだ写しを返す（パスが空なら prefix だけ）。
func (e Errors) Prefixed(prefix string) map[string]string {
	out := make(map[string]string, len(e))
	for k, v := range e {
		if k == "" {
			out[prefix] = v
		} else {
			out[prefix+"."+k] = v
		}
	}
	return out
}

// Parse は JSON の settings を読む。省いた項目は既定値にする（PUT は全体を置き換える）。
// 知らない項目は誤りにする。oidc.client_secret は取り出して返し（送られなければ nil）、Settings からは消す。
// 空文字のクライアントシークレットは「送られなかった」と同じに扱う（画面の空欄で今の値を消さないため）。
func Parse(raw []byte, headscaleID string) (Settings, *string, error) {
	s := Defaults(headscaleID)
	if len(raw) > MaxJSONBytes {
		return s, nil, Errors{"": fmt.Sprintf("settings が大きすぎます（%d KiB まで）", MaxJSONBytes>>10)}
	}
	if t := bytes.TrimSpace(raw); len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return s, nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Defaults(headscaleID), nil, Errors{"": "settings を解釈できません: " + jsonErrorText(err)}
	}
	if dec.More() {
		return Defaults(headscaleID), nil, Errors{"": "settings の後ろに余計なものがあります"}
	}
	secret := s.OIDC.ClientSecret
	s.OIDC.ClientSecret = nil
	s.OIDC.ClientSecretSet = false
	if secret != nil && *secret == "" {
		secret = nil
	}
	s.Normalize(headscaleID)
	return s, secret, nil
}

// jsonErrorText は encoding/json のエラーを、値を含めずに短くする（値に秘密が入っていることがあるため）。
func jsonErrorText(err error) string {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		return fmt.Sprintf("%s の型が違います（%s が必要です）", te.Field, te.Type.String())
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Sprintf("JSON の書式の誤り（%d バイト目）", se.Offset)
	}
	msg := err.Error()
	if strings.HasPrefix(msg, "json: unknown field ") {
		return "知らない項目です: " + strings.TrimPrefix(msg, "json: unknown field ")
	}
	return "JSON を解釈できません"
}

// Normalize は空の一覧を [] に、空の値を既定値にそろえ、ドメイン名を小文字にする。
func (s *Settings) Normalize(headscaleID string) {
	d := &s.DNS
	d.BaseDomain = normDomain(d.BaseDomain)
	if d.BaseDomain == "" {
		d.BaseDomain = DefaultBaseDomain(headscaleID)
	}
	d.Nameservers.Global = trimAll(d.Nameservers.Global)
	// 大文字小文字や末尾の . だけが違うドメインは、そろえると同じキーになる。どちらを残すかが地図の順で
	// 変わらないよう、元のキーの順に見て最初のものを残し、重複は検査で断る
	split := make(map[string][]string, len(d.Nameservers.Split))
	s.dupSplit = nil
	for _, k := range sortedKeys(d.Nameservers.Split) {
		nk := normDomain(k)
		if _, dup := split[nk]; dup {
			s.dupSplit = append(s.dupSplit, nk)
			continue
		}
		split[nk] = trimAll(d.Nameservers.Split[k])
	}
	d.Nameservers.Split = split
	d.SearchDomains = nonNil(d.SearchDomains)
	for i, v := range d.SearchDomains {
		d.SearchDomains[i] = normDomain(v)
	}
	if d.ExtraRecords == nil {
		d.ExtraRecords = []ExtraRecord{}
	}
	for i := range d.ExtraRecords {
		r := &d.ExtraRecords[i]
		r.Name = normDomain(r.Name)
		r.Type = strings.ToUpper(strings.TrimSpace(r.Type))
		r.Value = strings.TrimSpace(r.Value)
	}

	o := &s.OIDC
	o.Issuer = strings.TrimSpace(o.Issuer)
	o.ClientID = strings.TrimSpace(o.ClientID)
	o.Scope = trimAll(o.Scope)
	o.AllowedDomains = trimAll(o.AllowedDomains)
	for i, v := range o.AllowedDomains {
		o.AllowedDomains[i] = normDomain(v)
	}
	o.AllowedUsers = trimAll(o.AllowedUsers)
	o.AllowedGroups = trimAll(o.AllowedGroups)
	if o.ExtraParams == nil {
		o.ExtraParams = map[string]string{}
	}
	o.PKCE.Method = strings.TrimSpace(o.PKCE.Method)
	if o.PKCE.Method == "" {
		o.PKCE.Method = PKCES256
	}

	s.Node.Expiry = strings.TrimSpace(s.Node.Expiry)
	if s.Node.Expiry == "" {
		s.Node.Expiry = "0"
	}
	s.Node.EphemeralInactivityTimeout = strings.TrimSpace(s.Node.EphemeralInactivityTimeout)
	if s.Node.EphemeralInactivityTimeout == "" {
		s.Node.EphemeralInactivityTimeout = "30m"
	}
	s.Prefixes.Allocation = strings.ToLower(strings.TrimSpace(s.Prefixes.Allocation))
	if s.Prefixes.Allocation == "" {
		s.Prefixes.Allocation = AllocationSequential
	}
}

func normDomain(s string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
}

func nonNil(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func trimAll(xs []string) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = strings.TrimSpace(x)
	}
	return out
}

// ValidateOptions は検査に使う、settings の外の情報。
type ValidateOptions struct {
	// ServerHost は server_url のホスト名（<headscale_id>.<BASE_DOMAIN>）。空なら base_domain との比較を飛ばす（取り込みで ID が分からないとき）
	ServerHost string
	// AllowHTTPIssuer は oidc.issuer に http を許す（開発だけ）
	AllowHTTPIssuer bool
	// SecretSet は、クライアントシークレットが（今回送られたか、DB に）あるか。OIDC を有効にするときに要る
	SecretSet bool
}

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// validDomain は DNS の名前の形（小文字の英数字とハイフンのラベルを . でつないだもの、253 文字まで）かどうか。
func validDomain(s string) bool {
	if s == "" || len(s) > MaxDomainLen {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if !labelRE.MatchString(l) {
			return false
		}
	}
	return true
}

var hasControl = textutil.HasControl

func validText(s string, max int) bool {
	return utf8.ValidString(s) && len(s) <= max && !hasControl(s)
}

// validNameserver は Headscale が受けるネームサーバーの形（IP アドレスか、DoH の https URL）かどうか。
func validNameserver(s string) bool {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Zone() == ""
	}
	if len(s) > MaxNameserverURLLen || hasControl(s) {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Fragment == "" && !strings.Contains(s, "#")
}

var promDurationRE = regexp.MustCompile(`^(([0-9]+)y)?(([0-9]+)w)?(([0-9]+)d)?(([0-9]+)h)?(([0-9]+)m)?(([0-9]+)s)?(([0-9]+)ms)?$`)

// ParseNodeExpiry は node.expiry を Headscale 0.29.8 と同じ規則で読む。Headscale は "0" を「期限なし」とし、
// それ以外を prometheus の model.ParseDuration（単位は y w d h m s ms。小数は不可）で読む。
// Headscale は読めない値を黙って「期限なし」にするので、ここで誤りにする。
func ParseNodeExpiry(s string) (time.Duration, error) {
	if s == "0" {
		return 0, nil
	}
	if s == "" || !promDurationRE.MatchString(s) {
		return 0, errors.New("形式")
	}
	m := promDurationRE.FindStringSubmatch(s)
	units := []struct {
		idx int
		d   time.Duration
	}{
		{2, 365 * 24 * time.Hour}, {4, 7 * 24 * time.Hour}, {6, 24 * time.Hour},
		{8, time.Hour}, {10, time.Minute}, {12, time.Second}, {14, time.Millisecond},
	}
	var total time.Duration
	const maxDur = time.Duration(1<<63 - 1)
	for _, u := range units {
		if m[u.idx] == "" {
			continue
		}
		n, err := strconv.ParseInt(m[u.idx], 10, 64)
		if err != nil || n > int64(maxDur/u.d) {
			return 0, errors.New("範囲")
		}
		add := time.Duration(n) * u.d
		if total > maxDur-add {
			return 0, errors.New("範囲")
		}
		total += add
	}
	return total, nil
}

// Validate は settings を検査する（Normalize の後に呼ぶ）。誤りが無ければ nil。
func (s *Settings) Validate(o ValidateOptions) Errors {
	errs := Errors{}
	s.validateDNS(o, errs)
	s.validateOIDC(o, errs)
	s.validateNode(errs)
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// validateDNS は dns を検査する。
func (s *Settings) validateDNS(o ValidateOptions, errs Errors) {
	d := &s.DNS
	if msg := checkBaseDomain(d.BaseDomain, o.ServerHost); msg != "" {
		errs["dns.base_domain"] = msg
	}
	if len(d.Nameservers.Global) > MaxGlobalNS {
		errs["dns.nameservers.global"] = fmt.Sprintf("%d 個までにしてください", MaxGlobalNS)
	} else {
		checkNameservers("dns.nameservers.global", d.Nameservers.Global, errs)
	}
	if d.OverrideLocalDNS && len(d.Nameservers.Global) == 0 {
		errs["dns.nameservers.global"] = "override_local_dns を有効にするときは 1 つ以上必要です"
	}
	s.validateSplit(errs)
	if len(d.SearchDomains) > MaxSearchDomains {
		errs["dns.search_domains"] = fmt.Sprintf("%d 個までにしてください", MaxSearchDomains)
	} else {
		for i, v := range d.SearchDomains {
			if !validDomain(v) {
				errs[fmt.Sprintf("dns.search_domains[%d]", i)] = "ドメイン名の形にしてください"
			}
		}
	}
	if len(d.ExtraRecords) > MaxExtraRecords {
		errs["dns.extra_records"] = fmt.Sprintf("%d 件までにしてください", MaxExtraRecords)
		return
	}
	for i, r := range d.ExtraRecords {
		checkExtraRecord(fmt.Sprintf("dns.extra_records[%d]", i), r, errs)
	}
}

// checkBaseDomain は base_domain を確かめる。Headscale は server_url のホスト名と同じ名前やその親ドメインを
// 拒むので、それに子ドメインを足して断る。serverHost が空（取り込みで ID が分からない）なら比較を飛ばし、空の値も許す。
func checkBaseDomain(base, serverHost string) string {
	switch {
	case base == "" && serverHost == "":
		return "" // 既定値に任せる
	case !validDomain(base):
		return "DNS の名前の形にしてください（小文字の英数字とハイフン、253 文字まで）"
	case serverHost == "":
		return ""
	case base == serverHost:
		return "Headscale の URL のホスト名と同じ名前は使えません"
	case strings.HasSuffix(serverHost, "."+base):
		return "Headscale の URL のホスト名の親ドメインは使えません（" + serverHost + " に届かなくなります）"
	case strings.HasSuffix(base, "."+serverHost):
		return "Headscale の URL のホスト名の子ドメインは使えません"
	}
	return ""
}

func checkNameservers(path string, servers []string, errs Errors) {
	for i, ns := range servers {
		if !validNameserver(ns) {
			errs[fmt.Sprintf("%s[%d]", path, i)] = "IP アドレスか、DoH の https の URL にしてください"
		}
	}
}

// validateSplit は dns.nameservers.split を検査する。
func (s *Settings) validateSplit(errs Errors) {
	split := s.DNS.Nameservers.Split
	if len(s.dupSplit) > 0 {
		errs["dns.nameservers.split"] = "大文字と小文字や末尾の . だけが違うドメインが重なっています: " + truncate(strings.Join(s.dupSplit, ", "), 160)
		return
	}
	if len(split) > MaxSplitDomains {
		errs["dns.nameservers.split"] = fmt.Sprintf("%d 個までにしてください", MaxSplitDomains)
		return
	}
	for _, dom := range sortedKeys(split) {
		servers := split[dom]
		key := "dns.nameservers.split." + dom
		switch {
		case !validDomain(dom):
			errs["dns.nameservers.split"] = "ドメイン名の形にしてください: " + truncate(dom, 80)
		case len(servers) == 0:
			errs[key] = "ネームサーバーを 1 つ以上指定してください"
		case len(servers) > MaxSplitNS:
			errs[key] = fmt.Sprintf("%d 個までにしてください", MaxSplitNS)
		default:
			checkNameservers(key, servers, errs)
		}
	}
}

func checkExtraRecord(p string, r ExtraRecord, errs Errors) {
	if !validDomain(r.Name) {
		errs[p+".name"] = "DNS の名前の形にしてください（253 文字まで）"
	}
	a, err := netip.ParseAddr(r.Value)
	switch r.Type {
	case "A":
		if err != nil || !a.Is4() {
			errs[p+".value"] = "IPv4 アドレスにしてください"
		}
	case "AAAA":
		if err != nil || !a.Is6() || a.Is4In6() || a.Zone() != "" {
			errs[p+".value"] = "IPv6 アドレスにしてください"
		}
	default:
		errs[p+".type"] = "A か AAAA にしてください"
	}
}

// validateOIDC は oidc を検査する。発行元・クライアント ID・シークレットが要るのは有効にするときだけ。
func (s *Settings) validateOIDC(o ValidateOptions, errs Errors) {
	oc := &s.OIDC
	if oc.Issuer != "" || oc.Enabled {
		if msg := checkIssuer(oc.Issuer, o.AllowHTTPIssuer); msg != "" {
			errs["oidc.issuer"] = msg
		}
	}
	if !validText(oc.ClientID, MaxClientIDLen) {
		errs["oidc.client_id"] = fmt.Sprintf("%d バイトまでの文字にしてください（改行などは不可）", MaxClientIDLen)
	} else if oc.Enabled && oc.ClientID == "" {
		errs["oidc.client_id"] = "OIDC を有効にするときは必須です"
	}
	if oc.Enabled && !o.SecretSet {
		errs["oidc.client_secret"] = "OIDC を有効にするときは必須です"
	}
	switch {
	case len(oc.Scope) > MaxScope:
		errs["oidc.scope"] = fmt.Sprintf("%d 個までにしてください", MaxScope)
	case !contains(oc.Scope, "openid"):
		errs["oidc.scope"] = "openid を含めてください"
	default:
		for i, v := range oc.Scope {
			if v == "" || len(v) > MaxScopeLen || strings.ContainsAny(v, " \"\\") || hasControl(v) {
				errs[fmt.Sprintf("oidc.scope[%d]", i)] = "空白を含まない 128 バイトまでの文字にしてください"
			}
		}
	}
	checkList("oidc.allowed_domains", oc.AllowedDomains, validDomain, "ドメイン名の形にしてください", errs)
	checkList("oidc.allowed_users", oc.AllowedUsers, func(v string) bool {
		local, dom, ok := strings.Cut(v, "@")
		return ok && local != "" && dom != "" && !strings.ContainsAny(v, " ")
	}, "メールアドレスの形にしてください", errs)
	checkList("oidc.allowed_groups", oc.AllowedGroups, nil, "256 バイトまでの文字にしてください（改行などは不可）", errs)
	if oc.PKCE.Method != PKCES256 && oc.PKCE.Method != PKCEPlain {
		errs["oidc.pkce.method"] = "S256 か plain にしてください"
	}
	if len(oc.ExtraParams) > MaxExtraParams {
		errs["oidc.extra_params"] = fmt.Sprintf("%d 個までにしてください", MaxExtraParams)
		return
	}
	for _, k := range sortedKeys(oc.ExtraParams) {
		if !extraParamKeyRE.MatchString(k) {
			// Headscale（viper）はキーを小文字にして読むので、大文字のキーは送られる名前が変わる
			errs["oidc.extra_params"] = "キーは小文字の英数字と _ . - の 128 文字までにしてください: " + truncate(k, 80)
			continue
		}
		if !validText(oc.ExtraParams[k], MaxExtraParamValLen) {
			errs["oidc.extra_params."+k] = fmt.Sprintf("%d バイトまでの文字にしてください（改行などは不可）", MaxExtraParamValLen)
		}
	}
}

// checkList は allowed_* の一覧（個数、長さ、形）を確かめる。ok が nil なら形は見ない。
func checkList(name string, xs []string, ok func(string) bool, msg string, errs Errors) {
	if len(xs) > MaxAllowedEntries {
		errs[name] = fmt.Sprintf("%d 個までにしてください", MaxAllowedEntries)
		return
	}
	for i, v := range xs {
		if v == "" || !validText(v, MaxAllowedEntryLen) || (ok != nil && !ok(v)) {
			errs[fmt.Sprintf("%s[%d]", name, i)] = msg
		}
	}
}

// validateNode は node・prefixes を検査する。
func (s *Settings) validateNode(errs Errors) {
	if _, err := ParseNodeExpiry(s.Node.Expiry); err != nil {
		errs["node.expiry"] = "\"0\"（期限なし）か、期間（例 180d、720h、1h30m。単位は y w d h m s ms、小数は不可）にしてください"
	}
	if t, err := time.ParseDuration(s.Node.EphemeralInactivityTimeout); err != nil {
		errs["node.ephemeral_inactivity_timeout"] = "期間（例 30m、1h）にしてください"
	} else if t <= MinEphemeralInactivityTimeout {
		errs["node.ephemeral_inactivity_timeout"] = "65 秒より長くしてください"
	}
	if s.Prefixes.Allocation != AllocationSequential && s.Prefixes.Allocation != AllocationRandom {
		errs["prefixes.allocation"] = "sequential か random にしてください"
	}
}

var extraParamKeyRE = regexp.MustCompile(`^[a-z0-9_.\-]{1,128}$`)

func checkIssuer(issuer string, allowHTTP bool) string {
	if issuer == "" {
		return "OIDC を有効にするときは必須です"
	}
	if len(issuer) > MaxIssuerLen || hasControl(issuer) {
		return fmt.Sprintf("%d バイトまでの URL にしてください", MaxIssuerLen)
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "URL の形にしてください（例 https://id.example.com）"
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return "https の URL にしてください"
	}
	if u.User != nil {
		return "ユーザー名やパスワードを含めないでください"
	}
	if u.Fragment != "" || strings.Contains(issuer, "#") {
		return "# を含めないでください"
	}
	return ""
}

// ValidateSecret はクライアントシークレットの形を確かめる。
func ValidateSecret(secret string) Errors {
	if !validText(secret, MaxClientSecretLen) {
		return Errors{"oidc.client_secret": fmt.Sprintf("%d バイトまでの文字にしてください（改行などは不可）", MaxClientSecretLen)}
	}
	return nil
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// ChangedSections は a と b で違う上位の項目（dns、oidc、node、prefixes、taildrop）を返す（履歴に残す）。
func ChangedSections(a, b Settings) []string {
	var out []string
	pairs := []struct {
		name string
		x, y any
	}{
		{"dns", a.DNS, b.DNS}, {"oidc", a.OIDC, b.OIDC}, {"node", a.Node, b.Node},
		{"prefixes", a.Prefixes, b.Prefixes}, {"taildrop", a.Taildrop, b.Taildrop},
	}
	for _, p := range pairs {
		x, _ := json.Marshal(p.x)
		y, _ := json.Marshal(p.y)
		if !bytes.Equal(x, y) {
			out = append(out, p.name)
		}
	}
	return out
}
