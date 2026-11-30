package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) getenv { return func(k string) string { return m[k] } }

func readOf(files map[string]string) func(string) ([]byte, error) {
	return func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("not found")
	}
}

func TestLoad(t *testing.T) {
	read := readOf(map[string]string{"/run/secrets/control": "ctl\n", "/run/secrets/user": "u\r\n"})
	c, err := load(envOf(map[string]string{
		"USER_PORTAL_API_TOKEN_FILE":           "/run/secrets/user",
		"ADMIN_PORTAL_API_TOKEN":               "a",
		"TENANT_URL":                           "http://haas-tenant:8080/",
		"CONTROL_API_TOKEN_FILE":               "/run/secrets/control",
		"AUTH_CACHE_TTL":                       "10s",
		"TENANT_TIMEOUT":                       "2s",
		"UPSTREAM_TIMEOUT":                     "20s",
		"RATE_LIMIT_PER_MINUTE":                "60",
		"RATE_LIMIT_BURST":                     "5",
		"UPSTREAM_MAX_CONCURRENT":              "8",
		"UPSTREAM_MAX_CONCURRENT_PER_INSTANCE": "2",
	}), read)
	if err != nil {
		t.Fatal(err)
	}
	if c.UserPortalAPIToken != "u" || c.AdminPortalAPIToken != "a" || c.TenantURL != "http://haas-tenant:8080" || c.ControlAPIToken != "ctl" ||
		c.AuthCacheTTL != 10*time.Second || c.TenantTimeout != 2*time.Second || c.UpstreamTimeout != 20*time.Second ||
		c.RateLimitPerMinute != 60 || c.RateLimitBurst != 5 || c.ListenAddr != ":8080" ||
		c.UpstreamMaxConcurrent != 8 || c.UpstreamMaxConcurrentPerInstance != 2 {
		t.Errorf("設定が違う: %+v", c)
	}
	if w := c.SharedTokens(); len(w) != 0 {
		t.Errorf("SharedTokens = %v", w)
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := load(envOf(map[string]string{
		"USER_PORTAL_API_TOKEN": "same", "ADMIN_PORTAL_API_TOKEN": "same", "CONTROL_API_TOKEN": "c", "TENANT_URL": "https://t.example",
	}), readOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.AuthCacheTTL != 30*time.Second || c.TenantTimeout != 5*time.Second || c.UpstreamTimeout != 15*time.Second ||
		c.RateLimitPerMinute != 300 || c.RateLimitBurst != 60 || c.UpstreamMaxConcurrent != 16 || c.UpstreamMaxConcurrentPerInstance != 4 {
		t.Errorf("既定値が違う: %+v", c)
	}
	// 受け口の 2 つが同じ値なら警告だけ
	if w := c.SharedTokens(); len(w) != 1 || w[0] != "USER_PORTAL_API_TOKEN=ADMIN_PORTAL_API_TOKEN" {
		t.Errorf("SharedTokens = %v", w)
	}
	// 0 は「覚えない」「上限なし」
	c, err = load(envOf(map[string]string{
		"ADMIN_PORTAL_API_TOKEN": "a", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://t", "AUTH_CACHE_TTL": "0s",
		"RATE_LIMIT_PER_MINUTE": "0", "RATE_LIMIT_BURST": "0",
	}), readOf(nil))
	if err != nil || c.AuthCacheTTL != 0 || c.RateLimitPerMinute != 0 {
		t.Errorf("0 の扱いが違う: %+v %v", c, err)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"必須がない", map[string]string{}, []string{"TENANT_URL", "CONTROL_API_TOKEN", "USER_PORTAL_API_TOKEN と ADMIN_PORTAL_API_TOKEN"}},
		{"URL の形", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "ftp://x"}, []string{"TENANT_URL は"}},
		{"URL に利用者情報", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://a:b@x"}, []string{"TENANT_URL は"}},
		{"キャッシュは 30 秒まで", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "AUTH_CACHE_TTL": "31s"}, []string{"AUTH_CACHE_TTL"}},
		{"時間の形", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "UPSTREAM_TIMEOUT": "abc"}, []string{"UPSTREAM_TIMEOUT"}},
		{"回数", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "RATE_LIMIT_PER_MINUTE": "-1"}, []string{"RATE_LIMIT_PER_MINUTE"}},
		{"バースト", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "RATE_LIMIT_BURST": "0"}, []string{"RATE_LIMIT_BURST"}},
		{"受け口と control のトークンが同じ", map[string]string{"USER_PORTAL_API_TOKEN": "same", "CONTROL_API_TOKEN": "same", "TENANT_URL": "http://x"}, []string{"別の値にしてください"}},
		{"管理のトークンと control のトークンが同じ", map[string]string{"ADMIN_PORTAL_API_TOKEN": "same", "CONTROL_API_TOKEN_FILE": "/f", "TENANT_URL": "http://x"}, []string{"別の値にしてください"}},
		{"同時に呼ぶ数", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "UPSTREAM_MAX_CONCURRENT": "0"}, []string{"UPSTREAM_MAX_CONCURRENT は 1 以上"}},
		{"インスタンスごとの同時に呼ぶ数", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN": "c", "TENANT_URL": "http://x", "UPSTREAM_MAX_CONCURRENT_PER_INSTANCE": "x"}, []string{"UPSTREAM_MAX_CONCURRENT_PER_INSTANCE"}},
		{"_FILE が読めない", map[string]string{"USER_PORTAL_API_TOKEN": "u", "CONTROL_API_TOKEN_FILE": "/nope", "TENANT_URL": "http://x"}, []string{"CONTROL_API_TOKEN_FILE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := load(envOf(tc.env), readOf(map[string]string{"/f": "same\n"}))
			if err == nil {
				t.Fatal("エラーになるはず")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("%q を含まない: %v", w, err)
				}
			}
		})
	}
}
