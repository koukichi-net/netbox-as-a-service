package validate

import (
	"strings"
	"testing"
)

func TestEmail(t *testing.T) {
	ok := []string{"a@example.com", "first.last+tag@sub.example.co.jp", "x_y-z@example.org"}
	ng := []string{"", "a", "a@", "@example.com", "a@example", "a@@example.com", "a b@example.com",
		"Name <a@example.com>", "a@[127.0.0.1]", "a@example..com", "a@.example.com", "\"q\"@example.com",
		strings.Repeat("a", 65) + "@example.com", strings.Repeat("a", 250) + "@example.com", "a@example.com.",
		"a\n@example.com"}
	for _, s := range ok {
		if m := Email(s); m != "" {
			t.Errorf("%q は通るはず: %s", s, m)
		}
	}
	for _, s := range ng {
		if m := Email(s); m == "" {
			t.Errorf("%q は通らないはず", s)
		}
	}
}

func TestNormalizeEmail(t *testing.T) {
	if got := NormalizeEmail("  Foo.Bar@Example.COM "); got != "foo.bar@example.com" {
		t.Errorf("got %q", got)
	}
}

func TestPassword(t *testing.T) {
	cases := map[string]bool{
		"":             false,
		"12345678901":  false,
		"123456789012": true,
		"日本語のパスワード十二文字":                      true, // 文字数で数える
		"日本語十一文字のパスワ":                        false,
		strings.Repeat("a", 256):             true,
		strings.Repeat("a", 257):             false,
		"\xff\xfe" + strings.Repeat("a", 12): false,
	}
	for pw, want := range cases {
		if got := Password(pw) == ""; got != want {
			t.Errorf("%q: got %v want %v", pw, got, want)
		}
	}
}

func TestDisplayName(t *testing.T) {
	if DisplayName("") == "" {
		t.Error("空は不可")
	}
	if DisplayName("山田 太郎") != "" {
		t.Error("通るはず")
	}
	if DisplayName(strings.Repeat("あ", 100)) != "" {
		t.Error("100 文字は通るはず")
	}
	if DisplayName(strings.Repeat("あ", 101)) == "" {
		t.Error("101 文字は不可")
	}
	if DisplayName("tab\tname") == "" {
		t.Error("制御文字は不可")
	}
	if NormalizeDisplayName("  x  ") != "x" {
		t.Error("前後の空白を取るはず")
	}
}

func TestErrorsAddKeepsFirst(t *testing.T) {
	e := Errors{}
	e.Add("f", "1")
	e.Add("f", "2")
	if e["f"] != "1" {
		t.Error("最初のメッセージを残すはず")
	}
}
