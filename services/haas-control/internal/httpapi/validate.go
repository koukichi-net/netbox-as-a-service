package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tailscale/hujson"
)

var (
	// instanceIDRe は haas-tenant のインスタンスの ID（ULID。Crockford の base32 の大文字 26 文字）
	instanceIDRe = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	numIDRe      = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	// nodeNameRe は端末の名前（DNS のラベル。Headscale は小文字以外も ValidLabel で断る場合がある）
	nodeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// tagRe はタグ（tag: で始まり、名前は英小文字で始まって英小文字・数字・- だけ）
	tagRe = regexp.MustCompile(`^tag:[a-z][a-z0-9-]{0,62}$`)
	// authIDRe はクライアントに表示される登録の ID（hskey-authreq- と base64url の 24 文字）
	authIDRe = regexp.MustCompile(`^hskey-authreq-[A-Za-z0-9_-]{24}$`)
)

// 個数と期限の上限
const (
	maxTags        = 64
	maxRoutes      = 256
	maxKeyLifetime = 10 * 365 * 24 * time.Hour
)

func validInstanceID(s string) bool { return instanceIDRe.MatchString(s) }

// parseID は Headscale の数値の ID（1 以上の uint64 を 10 進で）を読む。
func parseID(s string) (uint64, bool) {
	if !numIDRe.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// flexID は JSON の本文の ID。文字列の数値（Headscale の形）でも数でも受け取る。
type flexID string

func (f *flexID) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if string(b) == "null" {
		*f = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexID(n.String())
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// validUserName は Headscale のユーザー名の規則（util.ValidateUsername）を ASCII に絞ったもの。
// 2〜63 文字、英字で始まり、英数字と . _ - と @（1 つまで）。空なら "" 以外の理由を返す。
func validUserName(s string) string {
	if s == "" {
		return "必須です"
	}
	if len(s) < 2 || len(s) > 63 {
		return "2〜63 文字にしてください"
	}
	if !(s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') {
		return "英字で始めてください"
	}
	at := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', ch == '.', ch == '_', ch == '-':
		case ch == '@':
			at++
			if at > 1 {
				return "@ は 1 つまでです"
			}
		default:
			return "英数字と . _ - @ だけを使ってください"
		}
	}
	return ""
}

func validDisplayName(s string) string {
	if utf8.RuneCountInString(s) > 100 || hasControl(s) || !utf8.ValidString(s) {
		return "100 文字までで、制御文字を含めないでください"
	}
	return ""
}

func validEmail(s string) string {
	if s == "" {
		return ""
	}
	local, domain, ok := strings.Cut(s, "@")
	if len(s) > 254 || !ok || local == "" || domain == "" || strings.Contains(domain, "@") ||
		strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "メールアドレスの形にしてください"
	}
	return ""
}

func validNodeName(s string) string {
	if s == "" {
		return "必須です"
	}
	if !nodeNameRe.MatchString(s) {
		return "英小文字・数字・- の 63 文字までにしてください（- で始めたり終えたりしない）"
	}
	return ""
}

// validTags はタグの一覧を確かめ、重複を除いて返す。
func validTags(tags []string) ([]string, string) {
	if len(tags) > maxTags {
		return nil, fmt.Sprintf("%d 個までにしてください", maxTags)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if !tagRe.MatchString(t) {
			return nil, fmt.Sprintf("タグは tag: で始め、名前は英小文字で始まる英小文字・数字・- にしてください: %q", truncate(t, 70))
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out, ""
}

// validRoutes は承認する経路（CIDR）を確かめ、重複を除いて返す。ホスト部が 0 でない書き方（10.0.0.1/24）は断る。
func validRoutes(routes []string) ([]string, string) {
	if len(routes) > maxRoutes {
		return nil, fmt.Sprintf("%d 個までにしてください", maxRoutes)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(routes))
	for _, s := range routes {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Sprintf("CIDR の形にしてください: %q", truncate(s, 60))
		}
		if p != p.Masked() {
			return nil, fmt.Sprintf("ネットワークのアドレスで書いてください（%s）: %q", p.Masked(), truncate(s, 60))
		}
		if !seen[p.String()] {
			seen[p.String()] = true
			out = append(out, p.String())
		}
	}
	return out, ""
}

// validExpiration は期限（RFC 3339）を確かめる。今より後で、10 年以内。
func validExpiration(s string, now time.Time) (time.Time, string) {
	if s == "" {
		return time.Time{}, "必須です"
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, "RFC 3339 の時刻にしてください（例 2030-01-01T00:00:00Z）"
	}
	if !t.After(now) {
		return time.Time{}, "今より後の時刻にしてください"
	}
	if t.After(now.Add(maxKeyLifetime)) {
		return time.Time{}, "10 年以内にしてください"
	}
	return t, ""
}

// validPolicy はポリシーを Headscale に渡す前に確かめる。
// 空（空白だけ）のポリシーと、acls も grants も無いポリシーは、Headscale では全許可になるので断る。
// HuJSON として読めないものはここでは断らず、Headscale の確かめ（policy/check）の文に任せる。
func validPolicy(p *string) string {
	if p == nil {
		return "必須です"
	}
	if len(*p) > MaxPolicyBytes {
		return fmt.Sprintf("%d KiB までにしてください", MaxPolicyBytes>>10)
	}
	if !utf8.ValidString(*p) {
		return "UTF-8 の文字列にしてください"
	}
	if strings.TrimSpace(*p) == "" {
		return "空のポリシーは保存できません（Headscale では全許可になります）"
	}
	v, err := hujson.Parse([]byte(*p))
	if err != nil {
		return ""
	}
	v.Standardize()
	var top map[string]json.RawMessage
	if err := json.Unmarshal(v.Pack(), &top); err != nil {
		return ""
	}
	has := func(k string) bool {
		raw, ok := top[k]
		return ok && strings.TrimSpace(string(raw)) != "null"
	}
	if !has("acls") && !has("grants") {
		return "acls か grants を書いてください（どちらも無いと Headscale では全許可になります。すべて止めるなら \"acls\": [] と書きます）"
	}
	return ""
}
