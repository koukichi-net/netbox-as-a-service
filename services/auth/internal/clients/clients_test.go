package clients

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const goodSecret = "0123456789abcdef0123456789abcdef-secret"

func files(m map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := m[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("not found")
	}
}

const sample = `
clients:
  - id: naas-user-portal
    name: NetBox as a Service
    secret_file: /run/secrets/user
    redirect_uris: ["https://naas.iikanzi.com/auth/callback"]
    post_logout_redirect_uris: ["https://naas.iikanzi.com/"]
    required_group: ""
  - id: naas-admin-portal
    name: NaaS 管理
    secret_file: admin_secret
    redirect_uris: ["https://naas.iikanzi.com:8443/auth/callback", "http://naas.localhost:8081/auth/callback"]
    post_logout_redirect_uris: ["https://naas.iikanzi.com:8443/login"]
    required_group: naas-admin
    access_token_ttl: 8h
`

func TestParseOK(t *testing.T) {
	r, err := Parse([]byte(sample), "/etc/auth", files(map[string]string{
		"/run/secrets/user":      goodSecret + "\n",
		"/etc/auth/admin_secret": goodSecret + "2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	u, ok := r.Get("naas-user-portal")
	if !ok || u.Secret != goodSecret || u.AccessTokenTTL != DefaultAccessTokenTTL || u.RequiredGroup != "" {
		t.Fatalf("%+v", u)
	}
	a, _ := r.Get("naas-admin-portal")
	if a.AccessTokenTTL != 8*time.Hour || a.RequiredGroup != "naas-admin" || a.Secret != goodSecret+"2" {
		t.Fatalf("%+v", a)
	}
	if a.RedirectHost() != "naas.iikanzi.com:8443" {
		t.Errorf("host: %q", a.RedirectHost())
	}
	if _, ok := r.Get("nope"); ok {
		t.Error("未知のクライアントは見つからないはず")
	}
	for raw, want := range map[string]string{
		"https://naas.iikanzi.com:8443/auth/callback?x=1": "https://naas.iikanzi.com:8443",
		"http://naas.localhost:8081/":                     "http://naas.localhost:8081",
		"/account":                                        "",
		"":                                                "",
	} {
		if got := Origin(raw); got != want {
			t.Errorf("Origin(%q) = %q, want %q", raw, got, want)
		}
	}
	if !r.IsPostLogoutURI("https://naas.iikanzi.com/") || r.IsPostLogoutURI("https://evil.example/") {
		t.Error("IsPostLogoutURI")
	}
}

func TestParseErrors(t *testing.T) {
	sec := files(map[string]string{"/s": goodSecret, "/short": "short"})
	cases := map[string]string{
		"空":              `clients: []`,
		"未知の項目":          "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n    secret: x\n",
		"id の形式":         "clients:\n  - id: A B\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n",
		"id の重複":         "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n  - id: a\n    name: B\n    secret_file: /s\n    redirect_uris: [\"https://b.example/cb\"]\n",
		"name なし":        "clients:\n  - id: a\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n",
		"secret_file なし": "clients:\n  - id: a\n    name: A\n    redirect_uris: [\"https://a.example/cb\"]\n",
		"秘密が読めない":        "clients:\n  - id: a\n    name: A\n    secret_file: /missing\n    redirect_uris: [\"https://a.example/cb\"]\n",
		"秘密が短い":          "clients:\n  - id: a\n    name: A\n    secret_file: /short\n    redirect_uris: [\"https://a.example/cb\"]\n",
		"戻り先なし":          "clients:\n  - id: a\n    name: A\n    secret_file: /s\n",
		"http の戻り先":      "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"http://a.example/cb\"]\n",
		"相対の戻り先":         "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"/cb\"]\n",
		"フラグメント":         "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb#x\"]\n",
		"独自スキーム":         "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"app://cb\"]\n",
		"ログアウト後の戻り先":     "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n    post_logout_redirect_uris: [\"http://a.example/\"]\n",
		"グループ名":          "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n    required_group: Admins\n",
		"TTL の形式":        "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n    access_token_ttl: soon\n",
		"TTL が長すぎる":      "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"https://a.example/cb\"]\n    access_token_ttl: 48h\n",
		"YAML の誤り":       "clients: [",
	}
	for name, src := range cases {
		if _, err := Parse([]byte(src), "/", sec); err == nil {
			t.Errorf("%s: エラーになるはず", name)
		}
	}
}

func TestLocalhostHTTPAllowed(t *testing.T) {
	src := "clients:\n  - id: a\n    name: A\n    secret_file: /s\n    redirect_uris: [\"http://localhost:3000/cb\", \"http://127.0.0.1:9/cb\", \"http://naas.localhost:8080/cb\"]\n"
	if _, err := Parse([]byte(src), "/", files(map[string]string{"/s": goodSecret})); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sec"), []byte(goodSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "clients.yaml")
	src := "clients:\n  - id: a\n    name: A\n    secret_file: sec\n    redirect_uris: [\"https://a.example/cb\"]\n"
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := r.Get("a"); c.Secret != goodSecret {
		t.Errorf("相対パスの secret_file が読めていません")
	}
	if _, err := Load(filepath.Join(dir, "none.yaml")); err == nil {
		t.Error("ないファイルはエラー")
	}
}
