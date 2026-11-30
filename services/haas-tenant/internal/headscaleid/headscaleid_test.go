package headscaleid

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"abc", ""},
		{"ab", ReasonInvalidFormat},   // 2 文字
		{"a1b", ""},                   // 3 文字ちょうど
		{"123", ""},                   // 数字だけでもよい
		{strings.Repeat("a", 30), ""}, // 30 文字ちょうど
		{strings.Repeat("a", 31), ReasonInvalidFormat}, // 31 文字
		{"a-b", ""},
		{"my-net-box", ""},
		{"-ab", ReasonInvalidFormat},
		{"ab-", ReasonInvalidFormat},
		{"a--b", ReasonInvalidFormat},
		{"a_b", ReasonInvalidFormat},
		{"a.b", ReasonInvalidFormat},
		{"ABC", ReasonInvalidFormat}, // Check は正規化済みを前提とする
		{"日本語です", ReasonInvalidFormat},
		{"", ReasonInvalidFormat},
		{"a b", ReasonInvalidFormat},
		{"www", ReasonReserved},
		{"ns1", ReasonReserved},
		{"localhost", ReasonReserved},
		{"netbox", ReasonReserved},
		{"netbox1", ""},
		{"haas", ReasonReserved},
		{"headscale", ReasonReserved},
		{"tailscale", ReasonReserved},
		{"derp", ReasonReserved},
		{"controlplane", ReasonReserved},
		{"my-headscale", ""},
		{"admins", ""},
	}
	for _, c := range cases {
		if got := Check(c.in); got != c.want {
			t.Errorf("Check(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestAllReservedWords(t *testing.T) {
	words := []string{"www", "admin", "api", "app", "portal", "mail", "smtp", "mx", "ns", "ns1", "ns2",
		"traefik", "status", "static", "assets", "auth", "login", "naas", "netbox", "root",
		"support", "help", "docs", "test", "localhost",
		"haas", "headscale", "tailscale", "derp", "controlplane"}
	for _, w := range words {
		// 2 文字の予約語（mx、ns）は長さの規則で先に弾かれる
		got := Check(w)
		if len(w) < MinLen {
			if got != ReasonInvalidFormat {
				t.Errorf("Check(%q) = %q, want invalid_format", w, got)
			}
			continue
		}
		if got != ReasonReserved {
			t.Errorf("Check(%q) = %q, want reserved", w, got)
		}
		if !IsReserved(w) {
			t.Errorf("IsReserved(%q) = false", w)
		}
	}
	if len(reserved) != len(words) {
		t.Errorf("予約語の数 = %d, want %d", len(reserved), len(words))
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize("  My-Tailnet "); got != "my-tailnet" {
		t.Errorf("Normalize = %q", got)
	}
	if got := Check(Normalize("WWW")); got != ReasonReserved {
		t.Errorf("Check(Normalize(WWW)) = %q", got)
	}
}
