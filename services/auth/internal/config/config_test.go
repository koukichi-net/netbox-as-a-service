package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) Getenv { return func(k string) string { return m[k] } }

func noFile(string) ([]byte, error) { return nil, errors.New("読めません") }

func base() map[string]string {
	return map[string]string{
		"DB_DSN":             "u:p@tcp(db:3306)/naas_auth",
		"INTERNAL_API_TOKEN": "dummy-token",
		"ADMIN_API_TOKEN":    "dummy-admin-token",
		"NOTIFIER_URL":       "http://notifier:8080/",
		"PUBLIC_URL":         "https://ID.example.com/",
		"OIDC_CLIENTS_FILE":  "/etc/auth/clients.yaml",
		"MASTER_KEY":         "dummy-master-key-0123456789abcdef0123",
	}
}

func TestLoadOK(t *testing.T) {
	c, err := LoadFrom(env(base()), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if c.NotifierURL != "http://notifier:8080" {
		t.Errorf("末尾の / が取れていません: %q", c.NotifierURL)
	}
	if c.Issuer() != "https://id.example.com" {
		t.Errorf("issuer: %q", c.Issuer())
	}
	if c.BrandName != DefaultBrandName {
		t.Errorf("BRAND_NAME の既定値: %q", c.BrandName)
	}
	if !c.CookieSecure {
		t.Error("https なら COOKIE_SECURE の既定は true のはず")
	}
	if len(c.BootstrapAdminGroups) != 1 || c.BootstrapAdminGroups[0] != "naas-admin" {
		t.Errorf("BOOTSTRAP_ADMIN_GROUPS の既定: %v", c.BootstrapAdminGroups)
	}
	if c.DefaultReturnURL != "" {
		t.Errorf("DEFAULT_RETURN_URL の既定は空: %q", c.DefaultReturnURL)
	}
	if c.AdminListenAddr != ":8081" || len(c.TrustedProxies) != 0 || c.RateLimits != DefaultRateLimits {
		t.Errorf("既定値: %q %v %+v", c.AdminListenAddr, c.TrustedProxies, c.RateLimits)
	}
	if string(c.MasterKey) != "dummy-master-key-0123456789abcdef0123" {
		t.Errorf("MASTER_KEY: %q", c.MasterKey)
	}
}

func TestLoadListenProxiesAndLimits(t *testing.T) {
	m := base()
	m["ADMIN_LISTEN_ADDR"] = "127.0.0.1:9081"
	m["TRUSTED_PROXIES"] = "198.18.18.0/24, 10.1.2.3/32,fd00::/8"
	m["RATE_LIMIT_WINDOW"] = "5m"
	m["RATE_LIMIT_LOGIN_PER_IP"] = "0"
	m["RATE_LIMIT_MAIL_PER_EMAIL"] = "2"
	c, err := LoadFrom(env(m), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminListenAddr != "127.0.0.1:9081" || len(c.TrustedProxies) != 3 || c.TrustedProxies[0].String() != "198.18.18.0/24" {
		t.Errorf("%q %v", c.AdminListenAddr, c.TrustedProxies)
	}
	if c.RateLimits.Window != 5*time.Minute || c.RateLimits.LoginPerIP != 0 || c.RateLimits.MailPerEmail != 2 ||
		c.RateLimits.AuthorizePerIP != DefaultRateLimits.AuthorizePerIP {
		t.Errorf("%+v", c.RateLimits)
	}
}

func TestLoadDevDefaults(t *testing.T) {
	m := base()
	m["PUBLIC_URL"] = "http://id.localhost:8080"
	m["BRAND_NAME"] = "テスト ID"
	m["DEFAULT_RETURN_URL"] = "http://naas.localhost:8080/"
	m["BOOTSTRAP_ADMIN_GROUPS"] = "naas-admin, ops"
	c, err := LoadFrom(env(m), noFile)
	if err != nil {
		t.Fatal(err)
	}
	if c.CookieSecure {
		t.Error("http なら COOKIE_SECURE の既定は false のはず")
	}
	if c.BrandName != "テスト ID" || c.DefaultReturnURL != "http://naas.localhost:8080/" {
		t.Errorf("%+v", c)
	}
	if strings.Join(c.BootstrapAdminGroups, ",") != "naas-admin,ops" {
		t.Errorf("groups: %v", c.BootstrapAdminGroups)
	}
}

func TestLoadMissingRequired(t *testing.T) {
	_, err := LoadFrom(env(map[string]string{}), noFile)
	if err == nil {
		t.Fatal("エラーになるはず")
	}
	for _, k := range []string{"DB_DSN", "INTERNAL_API_TOKEN", "ADMIN_API_TOKEN", "NOTIFIER_URL", "PUBLIC_URL", "OIDC_CLIENTS_FILE", "MASTER_KEY"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("%s が足りないことが報告されていません: %v", k, err)
		}
	}
}

func TestLoadFileVariant(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	if err := os.WriteFile(p, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := base()
	delete(m, "INTERNAL_API_TOKEN")
	m["INTERNAL_API_TOKEN_FILE"] = p
	m["BOOTSTRAP_ADMIN_EMAIL"] = "admin@example.com"
	m["BOOTSTRAP_ADMIN_PASSWORD_FILE"] = p
	p2 := filepath.Join(dir, "admin")
	if err := os.WriteFile(p2, []byte("admin-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	delete(m, "ADMIN_API_TOKEN")
	m["ADMIN_API_TOKEN_FILE"] = p2
	c, err := LoadFrom(env(m), os.ReadFile)
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalAPIToken != "from-file" || c.BootstrapAdminPassword != "from-file" || c.AdminAPIToken != "admin-from-file" {
		t.Errorf("_FILE の値が使われていません: %+v", c)
	}
}

func TestLoadBothSet(t *testing.T) {
	m := base()
	m["DB_DSN_FILE"] = "/nonexistent"
	if _, err := LoadFrom(env(m), os.ReadFile); err == nil || !strings.Contains(err.Error(), "両方") {
		t.Fatalf("両方設定はエラーのはず: %v", err)
	}
}

func TestLoadFileUnreadable(t *testing.T) {
	m := base()
	delete(m, "DB_DSN")
	m["DB_DSN_FILE"] = "/nonexistent"
	if _, err := LoadFrom(env(m), os.ReadFile); err == nil {
		t.Fatal("読めないファイルはエラーのはず")
	}
}

func TestLoadInvalidValues(t *testing.T) {
	cases := map[string][2]string{
		"相対の PUBLIC_URL":     {"PUBLIC_URL", "id.example.com"},
		"パス付きの PUBLIC_URL":   {"PUBLIC_URL", "https://example.com/id"},
		"クエリ付きの PUBLIC_URL":  {"PUBLIC_URL", "https://example.com?x=1"},
		"NOTIFIER_URL の形式":   {"NOTIFIER_URL", "notifier:8080"},
		"DEFAULT_RETURN_URL": {"DEFAULT_RETURN_URL", "/relative"},
		"COOKIE_SECURE":      {"COOKIE_SECURE", "maybe"},
		"グループ名":              {"BOOTSTRAP_ADMIN_GROUPS", "Naas Admin"},
		"空のグループ":             {"BOOTSTRAP_ADMIN_GROUPS", " , "},
		"短い MASTER_KEY":      {"MASTER_KEY", strings.Repeat("k", 31)},
		"ADMIN_LISTEN_ADDR":  {"ADMIN_LISTEN_ADDR", "8081"},
		"TRUSTED_PROXIES":    {"TRUSTED_PROXIES", "10.0.0.0/33"},
		"RATE_LIMIT_WINDOW":  {"RATE_LIMIT_WINDOW", "10s"},
		"負の上限":               {"RATE_LIMIT_MAIL_PER_IP", "-1"},
		"https で Secure なし":  {"COOKIE_SECURE", "false"},
	}
	for name, kv := range cases {
		m := base()
		m[kv[0]] = kv[1]
		if _, err := LoadFrom(env(m), noFile); err == nil {
			t.Errorf("%s: エラーになるはず", name)
		}
	}
}

func TestLoadBootstrapPair(t *testing.T) {
	m := base()
	m["BOOTSTRAP_ADMIN_EMAIL"] = "admin@example.com"
	if _, err := LoadFrom(env(m), noFile); err == nil {
		t.Fatal("片方だけの設定はエラーのはず")
	}
}

func TestBootstrapPasswordFileUnreadable(t *testing.T) {
	m := base()
	m["BOOTSTRAP_ADMIN_EMAIL"] = "admin@example.com"
	m["BOOTSTRAP_ADMIN_PASSWORD_FILE"] = "/nonexistent/admin_password"
	_, err := LoadFrom(env(m), os.ReadFile)
	if err == nil || !strings.Contains(err.Error(), "BOOTSTRAP_ADMIN_PASSWORD_FILE を読めません") || !strings.Contains(err.Error(), "/nonexistent/admin_password") {
		t.Fatalf("読めない理由をそのまま出すはず: %v", err)
	}
}

func TestCookieSecureExplicit(t *testing.T) {
	m := base()
	m["PUBLIC_URL"] = "http://id.localhost:8080"
	m["COOKIE_SECURE"] = "false"
	c, err := LoadFrom(env(m), noFile)
	if err != nil || c.CookieSecure {
		t.Fatalf("明示した false が使われていません: %v %+v", err, c)
	}
}
