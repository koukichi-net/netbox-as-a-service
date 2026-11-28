package validate

import (
	"strings"
	"testing"
)

func TestRecipient(t *testing.T) {
	good := map[string]string{"Taro.Yamada+naas@Example.CO.jp": "taro.yamada+naas@example.co.jp", " a@b.example ": "a@b.example"}
	for in, want := range good {
		if got, msg := Recipient(in); msg != "" || got != want {
			t.Errorf("%q: %q %q", in, got, msg)
		}
	}
	for _, bad := range []string{"", "a", "a@", "@b.com", "a b@c.com", "a@b..com", "a@-b.com", "山田@example.com", "a@example.com\x00", "\"x\"@example.com", "a@localhost", "Evil <a@example.com>"} {
		if _, msg := Recipient(bad); msg == "" {
			t.Errorf("%q が通った", bad)
		}
	}
}

func TestUnsafeRune(t *testing.T) {
	for _, r := range []rune{'\r', '\n', '\t', 0, 0x7f, '\u0085', 0x9b, '\u2028', '\u2029'} {
		if !UnsafeRune(r) {
			t.Errorf("%U が通った", r)
		}
	}
	for _, r := range []rune{' ', 'a', 'あ', '　', '−'} {
		if UnsafeRune(r) {
			t.Errorf("%U が弾かれた", r)
		}
	}
	if !HasUnsafe("a\u2028b") || HasUnsafe("山田 太郎") {
		t.Fatal("HasUnsafe")
	}
}

func TestParseHostPatterns(t *testing.T) {
	ps, err := ParseHostPatterns(" naas.iikanzi.com , naas.iikanzi.com:8443,*.NAAS.iikanzi.com,id.localhost:8080,127.0.0.1:18080,")
	if err != nil {
		t.Fatal(err)
	}
	want := []HostPattern{
		{Host: "naas.iikanzi.com"},
		{Host: "naas.iikanzi.com", Port: "8443"},
		{Host: "naas.iikanzi.com", Wildcard: true},
		{Host: "id.localhost", Port: "8080"},
		{Host: "127.0.0.1", Port: "18080"},
	}
	if len(ps) != len(want) {
		t.Fatalf("%+v", ps)
	}
	for i := range want {
		if ps[i] != want[i] {
			t.Errorf("%d: %+v（期待 %+v）", i, ps[i], want[i])
		}
	}
	for _, bad := range []string{"", " , ", "*", "*.com", "a.*.example.com", "https://naas.iikanzi.com", "naas.iikanzi.com/x", "naas.iikanzi.com:0", "naas.iikanzi.com:99999", "naas.iikanzi.com:08443", "[::1]:8080", "user@naas.iikanzi.com", "-bad.example.com"} {
		if _, err := ParseHostPatterns(bad); err == nil {
			t.Errorf("%q が通った", bad)
		}
	}
}

func TestURLPolicy(t *testing.T) {
	hosts, err := ParseHostPatterns("naas.iikanzi.com,naas.iikanzi.com:8443,*.naas.iikanzi.com,id.localhost:8080")
	if err != nil {
		t.Fatal(err)
	}
	p := &URLPolicy{Hosts: hosts}
	ok := []string{
		"https://naas.iikanzi.com/verify?token=abc",
		"https://NAAS.iikanzi.com/",
		"https://naas.iikanzi.com:443/x",
		"http://naas.iikanzi.com/x",
		"https://naas.iikanzi.com:8443/instances/1",
		"https://lab-01.naas.iikanzi.com",
		"http://id.localhost:8080/verify?token=x",
	}
	for _, u := range ok {
		if msg := p.Check(u); msg != "" {
			t.Errorf("%s: %s", u, msg)
		}
	}
	ng := []string{
		"https://evil.example.com/",
		"https://naas.iikanzi.com.evil.example.com/",
		"https://evilnaas.iikanzi.com/",
		"https://a.b.naas.iikanzi.com/",  // ワイルドカードはラベル 1 つ分だけ
		"https://iikanzi.com/",           // 親ドメイン
		"https://naas.iikanzi.com:9443/", // 一覧にないポート
		"https://lab-01.naas.iikanzi.com:8443/",
		"http://id.localhost/verify",     // ポート指定のある項目は既定のポートに合わない
		"https://user@naas.iikanzi.com/", // userinfo
		"https://naas.iikanzi.com@evil.example.com/",
		"javascript:alert(1)",
		"ftp://naas.iikanzi.com/",
		"/relative",
		"https://naas.iikanzi.com/a b",
		"https://naas.iikanzi.com/\\evil",
	}
	for _, u := range ng {
		if msg := p.Check(u); msg == "" {
			t.Errorf("%s が通った", u)
		}
	}
	p.RequireHTTPS = true
	if msg := p.Check("http://naas.iikanzi.com/x"); !strings.Contains(msg, "https") {
		t.Errorf("REQUIRE_HTTPS_URLS で http が通った: %q", msg)
	}
	if msg := p.Check("https://naas.iikanzi.com/x"); msg != "" {
		t.Error(msg)
	}
	var none *URLPolicy
	if none.Check("https://naas.iikanzi.com/") == "" {
		t.Error("ポリシーがないときは通さない")
	}
}
