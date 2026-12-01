package joblog

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestRedactKnownValues(t *testing.T) {
	r := NewRedactor()
	r.Add("s3cretValue42", "abc", "", "p@ss w\"rd/1")
	cases := map[string]string{
		"DB_PASSWORD is s3cretValue42 here": "DB_PASSWORD is *** here",
		"twice s3cretValue42s3cretValue42":  "twice ******",
		"short abc stays":                   "short abc stays",
		`json {"v":"p@ss w\"rd/1"}`:         `json {"v":"***"}`,
		"query x=p%40ss+w%22rd%2F1":         "query x=***",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
	// 改行で分かれた値は、行ごとに渡せば伏せない（行をまたいで探さない）
	for _, line := range strings.Split("s3cret\nValue42", "\n") {
		if got := r.Redact(line); got != line {
			t.Errorf("a part of a value should not be masked: %q -> %q", line, got)
		}
	}
	// 後から足した値も効く
	r.Add("laterAddedValue")
	if got := r.Redact("x laterAddedValue y"); got != "x *** y" {
		t.Errorf("later value: %q", got)
	}
}

func TestRedactLongerValueFirst(t *testing.T) {
	r := NewRedactor()
	r.Add("abcd", "abcdefgh")
	if got := r.Redact("abcdefgh abcd"); got != "*** ***" {
		t.Errorf("got %q", got)
	}
}

func TestRedactPatterns(t *testing.T) {
	r := NewRedactor()
	cases := map[string]string{
		"key hskey-api-ABCDEFGHIJKL-" + strings.Repeat("x", 64): "key hskey-api-***",
		"preauth hskey-auth-Zx_9-abc":                           "preauth hskey-auth-***",
		"token nbt_abcDEF123.xyz789 used":                       "token nbt_*** used",
		"Authorization: Bearer abc.def-ghi":                     "Authorization: Bearer ***",
		"authorization: Token 0123456789abcdef0123456789abcdef": "authorization: Token ***",
		"the token expired":                                     "the token expired",
		"login password=hunter22 ok":                            "login password=*** ok",
		"REDIS_PASSWORD=abcd1234":                               "REDIS_PASSWORD=***",
		`{"client_secret":"abc def"}`:                           `{"client_secret":***}`,
		"client_secret: xyz123":                                 "client_secret: ***",
		"dsn postgres://netbox:pa55word@postgres:5432/netbox":   "dsn postgres://netbox:***@postgres:5432/netbox",
		"redis://:pa55@redis:6379/0":                            "redis://:***@redis:6379/0",
		"noise privkey:0123456789abcdef":                        "noise privkey:***",
		"password authentication failed for user":               "password authentication failed for user",
		"https://example.com/path@x":                            "https://example.com/path@x",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
		// もう一度掛けても変わらない
		if got := r.Redact(r.Redact(in)); got != r.Redact(in) {
			t.Errorf("not idempotent for %q: %q", in, got)
		}
	}
}

func TestRedactControlAndLength(t *testing.T) {
	r := NewRedactor()
	if got := r.Redact("\x1b[31mred\x1b[0m\tok\x07\x00\x1b]0;title\x07!\rafter cr\r"); got != "red ok! after cr" {
		t.Errorf("control: %q", got)
	}
	if got := r.Redact("bad \xff utf8"); got != "bad � utf8" {
		t.Errorf("utf8: %q", got)
	}
	// ANSI で値を割っても伏せる（取り除いてから探す）
	r.Add("secretvalue")
	if got := r.Redact("x secret\x1b[0mvalue y"); got != "x *** y" {
		t.Errorf("ansi split: %q", got)
	}
	long := strings.Repeat("あ", 1000) // 3000 バイト
	got := r.Redact(long)
	if len(got) > MaxLineBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate: len=%d valid=%v", len(got), utf8.ValidString(got))
	}
	// 切る前に伏せる（値の一部が残らない）
	r.Add("zzzzSECRETzzzz")
	got = r.Redact(strings.Repeat("a", MaxLineBytes-8) + "zzzzSECRETzzzz")
	if strings.Contains(got, "zzzz") {
		t.Errorf("partial secret left: %q", got[len(got)-20:])
	}
}

func TestSecretStrings(t *testing.T) {
	cfg := map[string]any{
		"server_url": "https://x",
		"oidc": map[string]any{
			"client_id":             "id",
			"client_secret":         "the-secret",
			"use_expiry_from_token": true,
			"extra_params":          map[string]any{"api_token": "tok-123"},
		},
		"noise": map[any]any{"private_key_path": "/var/lib/headscale/noise_private.key", "private_key": "pk-value"},
		"list":  []any{map[string]any{"password": "pw-1"}},
	}
	got := strings.Join(SecretStrings(cfg), ",")
	if got != "pk-value,pw-1,the-secret,tok-123" {
		t.Errorf("SecretStrings = %s", got)
	}
}

// 利用者の値は 8 文字以上だけを登録し、外から来た行（RedactAll）にだけ掛ける。運営側の値はどちらにも掛ける。
func TestRedactUserValues(t *testing.T) {
	r := NewRedactor()
	r.AddUser("wait_healthy", "short7x")
	r.Add("operator-secret")
	if got := r.Redact("stage wait_healthy を始める operator-secret"); got != "stage wait_healthy を始める ***" {
		t.Errorf("Redact = %q", got)
	}
	if got := r.RedactAll("container says wait_healthy short7x operator-secret"); got != "container says *** short7x ***" {
		t.Errorf("RedactAll = %q", got)
	}
}

// エスケープされた形、base64、改行を含む値も伏せる。
func TestRedactEscapedForms(t *testing.T) {
	r := NewRedactor()
	v := `a&b"c'd$e\f`
	r.Add(v, "first-line\nsecond-line")
	b64 := base64.StdEncoding.EncodeToString([]byte(v))
	cases := map[string]string{
		`json {"s":"a\u0026b\"c'd$e\\f"}`:  `json {"s":"***"}`,
		`json-raw {"s":"a&b\"c'd$e\\f"}`:   `json-raw {"s":"***"}`,
		`sh 'a&b"c'\''d$e\f'`:              `sh '***'`,
		`sh "a&b\"c'd\$e\\f"`:              `sh "***"`,
		"html a&amp;b&#34;c&#39;d$e\\f":    "html ***",
		"url a%26b%22c%27d%24e%5Cf":        "url ***",
		"b64 " + b64:                       "b64 ***",
		"multi first-line and second-line": "multi *** and ***",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

// 表示の向きを変える文字や C1 の CSI を間に挟んだ秘密も伏せる（tenant が取り除くと元の値に戻るため、先に取り除く）。
func TestRedactBidiAndC1(t *testing.T) {
	r := NewRedactor()
	r.Add("abcdefgh")
	cases := map[string]string{
		"x abc\u202edefgh y":       "x *** y",
		"x abcd\u2066efgh y":       "x *** y",
		"x abc\u009b31mdefgh y":    "x *** y",
		"x abc\x1bPdcs\x1b\\defgh": "x ***",
		"tabs\t\t\tcollapse":       "tabs collapse",
	}
	for in, want := range cases {
		if got := r.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}
