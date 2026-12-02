package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) getenv { return func(k string) string { return m[k] } }

// 試験用の鍵（16 進 64 文字）
const hexKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

// base は必須の項目だけを入れた環境変数。extra で足す・上書きする（値が "-" なら消す）。
func base(extra map[string]string) map[string]string {
	m := map[string]string{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "BASE_DOMAIN": "d", "DATA_KEY_FILE": "/run/secrets/key"}
	for k, v := range extra {
		if v == "-" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	return m
}

func TestLoad(t *testing.T) {
	files := map[string]string{"/run/secrets/token": "s3cret\n", "/run/secrets/key": hexKey + "\n", "/run/secrets/short": "abc"}
	read := func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("not found")
	}
	c, err := load(envOf(map[string]string{
		"DB_DSN":                       "u:p@tcp(db:3306)/haas_tenant",
		"INTERNAL_API_TOKEN_FILE":      "/run/secrets/token",
		"PROVISIONER_API_TOKEN":        "p",
		"USER_PORTAL_API_TOKEN":        "u",
		"ADMIN_PORTAL_API_TOKEN":       "a",
		"CONTROL_API_TOKEN":            "c",
		"MAX_TOTAL_INSTANCES":          "40",
		"MAX_RUNNING_JOBS":             "3",
		"INSTANCE_TTL_DAYS":            "90",
		"EXTEND_DAYS":                  "15",
		"EXTEND_WINDOW_DAYS":           "7",
		"EXPIRY_CHECK_INTERVAL":        "1m",
		"JOB_LOG_RETENTION_DAYS":       "7",
		"USER_PORTAL_URL":              "https://haas.example.com/",
		"BASE_DOMAIN":                  "Haas.Example.com.",
		"NOTIFIER_URL":                 "http://notifier:8080/",
		"PUBLIC_PORT":                  "8080",
		"PUBLIC_SCHEME":                "HTTP",
		"MAX_INSTANCES_PER_USER":       "5",
		"ADMIN_NOTIFY_EMAIL":           " Ops@Example.com ",
		"DATA_KEY_FILE":                "/run/secrets/key",
		"TENANT_INTERNAL_URL_TEMPLATE": "http://hs-%s:8080",
		"TRAEFIK_TENANT_EDGE_IP":       "198.18.21.2",
		"OIDC_ALLOW_HTTP_ISSUER":       "true",
		"SETTINGS_MIN_INTERVAL":        "0",
		"RESTART_COOLDOWN_SECONDS":     "60",
	}), read)
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalAPIToken != "s3cret" || c.BaseDomain != "haas.example.com" || c.NotifierURL != "http://notifier:8080" ||
		c.PublicScheme != "http" || c.MaxInstancesPerUser != 5 || c.AdminNotifyEmail != "ops@example.com" ||
		c.ProvisionerAPIToken != "p" || c.UserPortalAPIToken != "u" || c.AdminPortalAPIToken != "a" || c.ControlAPIToken != "c" ||
		c.MaxTotalInstances != 40 || c.MaxRunningJobs != 3 ||
		c.InstanceTTLDays != 90 || c.ExtendDays != 15 || c.ExtendWindowDays != 7 || c.ExpiryCheckInterval != time.Minute ||
		c.UserPortalURL != "https://haas.example.com" || len(c.DataKey) != 32 || c.DataKey[31] != 0x1f ||
		c.TenantInternalURLTemplate != "http://hs-%s:8080" || len(c.TrustedProxies) != 1 || c.TrustedProxies[0] != "198.18.21.2/32" ||
		!c.AllowHTTPIssuer || c.SettingsMinInterval != 0 || c.JobLogRetentionDays != 7 || c.RestartCooldown != time.Minute {
		t.Errorf("設定が違う: %+v", c)
	}
	if w := c.SharedTokens(); len(w) != 0 {
		t.Errorf("SharedTokens = %v", w)
	}

	// 既定値
	c, err = load(envOf(base(map[string]string{
		"ADMIN_PORTAL_API_TOKEN": "-", "ADMIN_PORTAL_API_TOKEN_FILE": "/run/secrets/token", "CONTROL_API_TOKEN": "s3cret",
	})), read)
	if err != nil || c.PublicScheme != "https" || c.MaxInstancesPerUser != 3 || c.MaxTotalInstances != 50 || c.MaxRunningJobs != 1 || c.ListenAddr != ":8080" ||
		c.InstanceTTLDays != 60 || c.ExtendDays != 30 || c.ExtendWindowDays != 10 || c.ExpiryCheckInterval != 5*time.Minute || c.UserPortalURL != "" ||
		c.TenantInternalURLTemplate != "http://haas-t-%s-headscale:8080" || c.TrustedProxies[0] != "198.18.20.2/32" || c.AllowHTTPIssuer ||
		c.SettingsMinInterval != 30*time.Second || c.JobLogRetentionDays != 30 || c.RestartCooldown != 300*time.Second {
		t.Errorf("既定値が違う: %+v %v", c, err)
	}
	if w := c.SharedTokens(); len(w) != 1 || w[0] != "ADMIN_PORTAL_API_TOKEN=CONTROL_API_TOKEN" {
		t.Errorf("同じ値のトークンを検出しない: %v", w)
	}
	// control のトークンだけでも起動できる
	if _, err := load(envOf(base(map[string]string{"ADMIN_PORTAL_API_TOKEN": "-", "CONTROL_API_TOKEN": "c"})), read); err != nil {
		t.Errorf("control のトークンだけで起動できない: %v", err)
	}

	for name, env := range map[string]map[string]string{
		"受け口のトークンが 1 つもない":                          base(map[string]string{"ADMIN_PORTAL_API_TOKEN": "-", "INTERNAL_API_TOKEN": "t"}),
		"NOTIFIER_URL があるのに INTERNAL_API_TOKEN がない": base(map[string]string{"NOTIFIER_URL": "http://n"}),
		"MAX_TOTAL_INSTANCES が負":                    base(map[string]string{"MAX_TOTAL_INSTANCES": "-1"}),
		"MAX_RUNNING_JOBS が 0":                      base(map[string]string{"MAX_RUNNING_JOBS": "0"}),
		"EXTEND_DAYS が 0":                           base(map[string]string{"EXTEND_DAYS": "0"}),
		"EXTEND_WINDOW_DAYS が TTL 以上":               base(map[string]string{"EXTEND_WINDOW_DAYS": "60"}),
		"EXPIRY_CHECK_INTERVAL が不正":                 base(map[string]string{"EXPIRY_CHECK_INTERVAL": "soon"}),
		"JOB_LOG_RETENTION_DAYS が 0":                base(map[string]string{"JOB_LOG_RETENTION_DAYS": "0"}),
		"DATA_KEY_FILE がない":                         base(map[string]string{"DATA_KEY_FILE": "-"}),
		"DATA_KEY_FILE が読めない":                       base(map[string]string{"DATA_KEY_FILE": "/nope"}),
		"DATA_KEY_FILE が短い":                         base(map[string]string{"DATA_KEY_FILE": "/run/secrets/short"}),
		"TENANT_INTERNAL_URL_TEMPLATE に %s がない":     base(map[string]string{"TENANT_INTERNAL_URL_TEMPLATE": "http://hs:8080"}),
		"TENANT_INTERNAL_URL_TEMPLATE が URL でない":    base(map[string]string{"TENANT_INTERNAL_URL_TEMPLATE": "hs-%s"}),
		"TRAEFIK_TENANT_EDGE_IP が不正":                base(map[string]string{"TRAEFIK_TENANT_EDGE_IP": "traefik"}),
		"OIDC_ALLOW_HTTP_ISSUER が不正":                base(map[string]string{"OIDC_ALLOW_HTTP_ISSUER": "yes"}),
		"SETTINGS_MIN_INTERVAL が不正":                 base(map[string]string{"SETTINGS_MIN_INTERVAL": "soon"}),
		"SETTINGS_MIN_INTERVAL が負":                  base(map[string]string{"SETTINGS_MIN_INTERVAL": "-1s"}),
		"RESTART_COOLDOWN_SECONDS が負":               base(map[string]string{"RESTART_COOLDOWN_SECONDS": "-1"}),
		"RESTART_COOLDOWN_SECONDS が秒の整数でない":         base(map[string]string{"RESTART_COOLDOWN_SECONDS": "5m"}),
		"BASE_DOMAIN がない":                           base(map[string]string{"BASE_DOMAIN": "-"}),
	} {
		if _, err := load(envOf(env), read); err == nil {
			t.Errorf("%s: エラーにならない: %v", name, env)
		}
	}
	// 鍵のエラー文に鍵の中身を出さない
	files["/run/secrets/bad"] = "zz" + strings.Repeat("x", 61)
	if _, err := load(envOf(base(map[string]string{"DATA_KEY_FILE": "/run/secrets/bad"})), read); err == nil || strings.Contains(err.Error(), "xxxx") {
		t.Errorf("鍵のエラー: %v", err)
	}

	if _, err := load(envOf(map[string]string{"PUBLIC_SCHEME": "ftp", "PUBLIC_PORT": "x"}), read); err == nil {
		t.Error("不正な設定でエラーにならない")
	}
	if _, err := load(envOf(base(map[string]string{"ADMIN_PORTAL_API_TOKEN": "-", "ADMIN_PORTAL_API_TOKEN_FILE": "/nope"})), read); err == nil {
		t.Error("読めない _FILE でエラーにならない")
	}
}
