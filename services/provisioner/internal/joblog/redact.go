package joblog

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Mask は伏せた値の代わりに入れる文字列。
const Mask = "***"

// 伏せる値の長さの下限（文字数）。短い値をそのまま探すと、関係のない文字まで伏せてしまうため。
// 利用者が決める値（OIDC のクライアントシークレットなど）は、任意の語を伏せさせないよう、下限を上げる。
const (
	minSecretRunes     = 4
	minUserSecretRunes = 8
)

// Redactor は 1 行ずつ、制御文字を取り除き、知っている秘密の値と、形で分かる秘密を伏せ、長さを切る（docs/job-log-design.md 4 章）。
// 行をまたいで探さない（呼び出し側が 1 行ずつ渡す）。
//
// 値は 2 種類に分けて持つ。運営側の秘密（Add）はすべての行に、利用者が決める値（AddUser）は外から来た出力
// （RedactAll：コンテナと docker compose の出力、エラー文）にだけ掛ける。
type Redactor struct {
	mu      sync.RWMutex
	op      map[string]bool
	user    map[string]bool
	opRep   *strings.Replacer // nil なら運営側の値は無い
	userRep *strings.Replacer // nil なら利用者の値は無い
}

func NewRedactor() *Redactor { return &Redactor{op: map[string]bool{}, user: map[string]bool{}} }

// Add は運営側の秘密を登録する（4 文字以上）。そのままの形に加え、エスケープした形なども登録する（secretForms）。
func (r *Redactor) Add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if addForms(r.op, values, minSecretRunes) {
		r.opRep = newReplacer(r.op)
	}
}

// AddUser は利用者が決める秘密を登録する（8 文字以上）。
func (r *Redactor) AddUser(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if addForms(r.user, values, minUserSecretRunes) {
		r.userRep = newReplacer(r.user)
	}
}

func addForms(set map[string]bool, values []string, minRunes int) bool {
	changed := false
	for _, v := range values {
		if utf8.RuneCountInString(v) < minRunes {
			continue
		}
		for _, form := range secretForms(v) {
			if utf8.RuneCountInString(form) >= minRunes && !set[form] {
				set[form] = true
				changed = true
			}
		}
	}
	return changed
}

// newReplacer は長い値から先に探す置き換えを作る（ある値が別の値の一部のとき、長いほうを丸ごと伏せる）。
func newReplacer(set map[string]bool) *strings.Replacer {
	list := make([]string, 0, len(set))
	for v := range set {
		list = append(list, v)
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i]) != len(list[j]) {
			return len(list[i]) > len(list[j])
		}
		return list[i] < list[j]
	})
	pairs := make([]string, 0, 2*len(list))
	for _, v := range list {
		pairs = append(pairs, v, Mask)
	}
	return strings.NewReplacer(pairs...)
}

// secretForms は値が行に現れうる形。そのまま、制御文字を除いたもの、JSON の文字列の中身（& などを \u0026 にする形と、
// しない形）、Go の %q、シェルの単一引用符と二重引用符の中身、HTML のエスケープ、URL のエスケープ、base64。
// 改行を含む値は、行ごとの部分も登録する（行をまたいで探さないため）。ほかの形（値の一部、別の文字列と合わせて
// エンコードしたものなど）は探せない（docs/job-log-design.md 4 章の限界）。
func secretForms(v string) []string {
	forms := []string{v, sanitize(v)}
	if b, err := json.Marshal(v); err == nil && len(b) >= 2 {
		forms = append(forms, string(b[1:len(b)-1]))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) == nil {
		if b := bytes.TrimSpace(buf.Bytes()); len(b) >= 2 {
			forms = append(forms, string(b[1:len(b)-1]))
		}
	}
	if q := strconv.Quote(v); len(q) >= 2 {
		forms = append(forms, q[1:len(q)-1])
	}
	forms = append(forms,
		strings.ReplaceAll(v, "'", `'\''`),
		strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(v),
		html.EscapeString(v),
		url.QueryEscape(v), url.PathEscape(v),
		base64.StdEncoding.EncodeToString([]byte(v)), base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)),
	)
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if part != v {
			forms = append(forms, part, sanitize(part))
		}
	}
	return forms
}

// Redact は provisioner 自身が書いた 1 行を送ってよい形にする（運営側の値と、形で分かる秘密を伏せる）。
// 結果は MaxLineBytes バイト以下で、改行を含まない。
func (r *Redactor) Redact(s string) string { return r.redact(s, false) }

// RedactAll は外から来た 1 行（コンテナと docker compose の出力、エラー文）を送ってよい形にする（利用者の値も伏せる）。
func (r *Redactor) RedactAll(s string) string { return r.redact(s, true) }

func (r *Redactor) redact(s string, external bool) string {
	s = sanitize(s)
	r.mu.RLock()
	opRep, userRep := r.opRep, r.userRep
	r.mu.RUnlock()
	if opRep != nil {
		s = opRep.Replace(s)
	}
	if external && userRep != nil {
		s = userRep.Replace(s)
	}
	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return truncateBytes(strings.TrimRight(s, " "), MaxLineBytes)
}

// secretPatterns は形で分かる秘密。置き換えたあとの文字列にもう一度掛けても変わらないようにする。
var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// URL の利用者情報（scheme://user:pass@host）。user は残す
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s/@:]*:)[^\s/@]+@`), "${1}" + Mask + "@"},
	// Headscale のキー（hskey-api-…、hskey-auth-… など）と、Tailscale の秘密鍵（noise の鍵など）
	{regexp.MustCompile(`\b(hskey-[a-z]+-)[A-Za-z0-9_-]+`), "${1}" + Mask},
	{regexp.MustCompile(`\b((?:privkey|nlpriv):)[0-9A-Fa-f]+`), "${1}" + Mask},
	// NetBox の API トークン（v2）
	{regexp.MustCompile(`\b(nbt_)[A-Za-z0-9_.-]+`), "${1}" + Mask},
	// Authorization の値
	{regexp.MustCompile(`(?i)\b(bearer\s+)[^\s"',;]+`), "${1}" + Mask},
	{regexp.MustCompile(`(?i)\b((?:token|basic)\s+)[A-Za-z0-9._~+/=-]{16,}`), "${1}" + Mask},
	// password=…、secret: …、"client_secret":"…" など（名前に password、secret、token などを含むもの）
	// 引用符で囲んだ値は、閉じる引用符まで（引用符ごと）伏せる
	{regexp.MustCompile(`(?i)((?:password|passwd|pwd|secret|token|api[_-]?key|private[_-]?key)[A-Za-z0-9_.-]*["']?\s*[=:]\s*)("(?:[^"\\]|\\.)*"?|'[^']*'?|[^\s"',;&}]+)`), "${1}" + Mask},
}

// sanitize は 1 行を、tenant が画面に出す前に掛ける取り除き（tenant の textutil.CleanLine）と同じ形にする。伏せる前に掛けるので、
// 制御文字や表示の向きを変える文字を間に挟んだ秘密も伏せられる（tenant で取り除かれて元の値に戻ることがない）。
//   - ANSI のエスケープ（ESC [ … の CSI、C1 の CSI、ESC ] … の OSC、DCS など）は、列ごと除く
//   - タブと改行（\t \n \v \f \r）は空白 1 つにする（続いていれば 1 つにまとめる）
//   - そのほかの制御文字（C0、DEL、C1）と、表示の向きを変える文字（U+202E など）は除く。行と段落の区切り（U+2028、U+2029）も除く
//   - UTF-8 として正しくないバイトは U+FFFD にする
func sanitize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := false // 直前に、タブや改行を置き換えた空白を書いた
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == 0x1b:
			i = skipEscape(s, i+size)
			continue
		case r == 0x9b: // C1 の CSI
			i = skipCSI(s, i+size)
			continue
		case r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r':
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			i += size
			continue
		case r == utf8.RuneError && size == 1:
			b.WriteRune(utf8.RuneError)
		case unicode.IsControl(r) || isBidiControl(r) || r == 0x2028 || r == 0x2029:
			// 除く
		default:
			b.WriteRune(r)
		}
		lastSpace = false
		i += size
	}
	return b.String()
}

// isBidiControl は表示の向きを変える文字（U+061C、U+200E、U+200F、U+202A〜U+202E、U+2066〜U+2069）。
func isBidiControl(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

// skipEscape は ESC の次（i）から、エスケープの列の終わりの次の位置を返す。
func skipEscape(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch s[i] {
	case '[':
		return skipCSI(s, i+1)
	case ']', 'P', 'X', '^', '_':
		// OSC、DCS、SOS、PM、APC：BEL か ST（ESC \）まで
		for j := i + 1; j < len(s); j++ {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
		}
		return len(s)
	}
	// ESC ( B のような形：中間のバイト（0x20〜0x2F）が続き、最後の 1 バイト（0x30〜0x7E）で終わる
	j := i
	for j < len(s) && s[j] >= 0x20 && s[j] <= 0x2f {
		j++
	}
	if j < len(s) && s[j] >= 0x30 && s[j] <= 0x7e {
		j++
	}
	return j
}

// skipCSI は CSI の引数（0x20〜0x3F）を読み飛ばし、最後の 1 バイト（0x40〜0x7E）の次の位置を返す。
func skipCSI(s string, i int) int {
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x3f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		i++
	}
	return i
}

// truncateBytes は n バイト以下に切る（UTF-8 の途中で切らない。切ったら末尾に … を付ける）。
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ellipsis = "…"
	n -= len(ellipsis)
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + ellipsis
}

// secretKeyRe は、設定の中で値が秘密になるキーの名前。
var secretKeyRe = regexp.MustCompile(`(?i)(secret|password|passwd|token|api_?key|private_?key)`)

// SecretStrings は、設定（YAML や JSON を読んだ map）の中から、名前が秘密らしいキー（client_secret、password など）の
// 文字列の値を集める。ファイルのパスを取るキー（…_path、…_file）は除く。
func SecretStrings(v any) []string {
	var out []string
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				walk(k, e)
			}
		case map[any]any:
			for k, e := range x {
				if ks, ok := k.(string); ok {
					walk(ks, e)
				}
			}
		case []any:
			for _, e := range x {
				walk(key, e)
			}
		case string:
			lk := strings.ToLower(key)
			if x != "" && secretKeyRe.MatchString(lk) && !strings.HasSuffix(lk, "_path") && !strings.HasSuffix(lk, "_file") {
				out = append(out, x)
			}
		}
	}
	walk("", v)
	sort.Strings(out)
	return out
}
