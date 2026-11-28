package config

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func base() map[string]string {
	return map[string]string{
		"PUBLIC_URL": "https://naas.example.test", "TENANT_URL": "http://tenant:8080", "TENANT_API_TOKEN": "t",
		"OIDC_ISSUER": "https://id.example.test", "OIDC_INTERNAL_URL": "http://auth:8080", "OIDC_CLIENT_ID": "naas-user-portal",
		"OIDC_CLIENT_SECRET": "s", "SESSION_KEY": strings.Repeat("k", 32), "BASE_DOMAIN": "naas.example.test",
	}
}

func load(admin bool, env map[string]string, files map[string]string) (*Config, error) {
	return LoadFrom(admin, func(k string) string { return env[k] }, func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	})
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(false, base(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !c.CookieSecure || c.OIDCRedirectURL != "https://naas.example.test/auth/callback" || c.ListenAddr != ":8080" {
		t.Errorf("%+v", c)
	}
}

func TestLoadFilesAndErrors(t *testing.T) {
	env := base()
	delete(env, "SESSION_KEY")
	env["SESSION_KEY_FILE"] = "/run/secrets/k"
	c, err := load(false, env, map[string]string{"/run/secrets/k": strings.Repeat("x", 40) + "\n"})
	if err != nil || len(c.SessionKey) != 40 {
		t.Fatalf("file: %v", err)
	}
	env["SESSION_KEY"] = "both"
	if _, err := load(false, env, map[string]string{"/run/secrets/k": "x"}); err == nil || !strings.Contains(err.Error(), "両方") {
		t.Errorf("both: %v", err)
	}
	env = base()
	env["SESSION_KEY"] = "short"
	if _, err := load(false, env, nil); err == nil || !strings.Contains(err.Error(), "32") {
		t.Errorf("short key: %v", err)
	}
	env = base()
	delete(env, "TENANT_API_TOKEN")
	if _, err := load(false, env, nil); err == nil || !strings.Contains(err.Error(), "TENANT_API_TOKEN") {
		t.Errorf("missing: %v", err)
	}
	// admin-portal は auth の管理 API と notifier の設定が要る
	_, err = load(true, base(), nil)
	for _, k := range []string{"AUTH_ADMIN_URL", "AUTH_ADMIN_TOKEN", "NOTIFIER_URL", "NOTIFIER_API_TOKEN"} {
		if err == nil || !strings.Contains(err.Error(), k) {
			t.Errorf("admin without %s: %v", k, err)
		}
	}
	env = base()
	env["PUBLIC_URL"] = "http://naas.localhost:8080"
	env["COOKIE_SECURE"] = "true"
	if _, err := load(false, env, nil); err == nil {
		t.Error("COOKIE_SECURE with http")
	}
	env["COOKIE_SECURE"] = ""
	if c, err := load(false, env, nil); err != nil || c.CookieSecure {
		t.Errorf("http default: %v %+v", err, c)
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Error("unexpected")
	}
}

// https の PUBLIC_URL で COOKIE_SECURE=false にすると __Host- が外れるので、起動させない（auth と同じ）。
func TestCookieSecureFalseWithHTTPS(t *testing.T) {
	env := base()
	for _, v := range []string{"false", "0", "FALSE"} {
		env["COOKIE_SECURE"] = v
		_, err := load(false, env, nil)
		if err == nil || !strings.Contains(err.Error(), "COOKIE_SECURE=false") {
			t.Errorf("COOKIE_SECURE=%s with https: %v", v, err)
		}
	}
	env["COOKIE_SECURE"] = "true"
	if c, err := load(false, env, nil); err != nil || !c.CookieSecure {
		t.Errorf("COOKIE_SECURE=true with https: %v", err)
	}
}

func TestDeprecatedWarnings(t *testing.T) {
	env := base()
	env["INTERNAL_API_TOKEN"] = "x"
	env["AUTH_ADMIN_TOKEN"] = "y"
	c, err := load(false, env, nil)
	if err != nil || len(c.Warnings) != 2 {
		t.Errorf("warnings: %v %v", err, c.Warnings)
	}
	// 日数は tenant の値を使うので、残っていたら知らせるだけ（起動は止めない）
	env = base()
	env["EXTEND_DAYS"] = "30"
	env["INSTANCE_TTL_DAYS"] = "x"
	c, err = load(false, env, nil)
	if err != nil || len(c.Warnings) != 2 || !strings.Contains(c.Warnings[0], "tenant") {
		t.Errorf("day warnings: %v %v", err, c.Warnings)
	}
}
