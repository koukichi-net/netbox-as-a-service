package config

import (
	"errors"
	"testing"
	"time"
)

func envOf(m map[string]string) getenv { return func(k string) string { return m[k] } }

func TestLoad(t *testing.T) {
	files := map[string]string{"/run/secrets/token": "s3cret\n"}
	read := func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("not found")
	}
	c, err := load(envOf(map[string]string{
		"DB_DSN":                   "u:p@tcp(db:3306)/naas_tenant",
		"INTERNAL_API_TOKEN_FILE":  "/run/secrets/token",
		"PROVISIONER_API_TOKEN":    "p",
		"USER_PORTAL_API_TOKEN":    "u",
		"ADMIN_PORTAL_API_TOKEN":   "a",
		"MAX_TOTAL_INSTANCES":      "40",
		"MAX_RUNNING_JOBS":         "3",
		"INSTANCE_TTL_DAYS":        "90",
		"EXTEND_DAYS":              "15",
		"EXTEND_WINDOW_DAYS":       "7",
		"EXPIRY_CHECK_INTERVAL":    "1m",
		"JOB_LOG_RETENTION_DAYS":   "7",
		"RESTART_COOLDOWN_SECONDS": "0",
		"USER_PORTAL_URL":          "https://naas.example.com/",
		"BASE_DOMAIN":              "Naas.Example.com.",
		"PLUGIN_CATALOG_FILE":      "/etc/naas/catalog.yaml",
		"NOTIFIER_URL":             "http://notifier:8080/",
		"PUBLIC_PORT":              "8080",
		"PUBLIC_SCHEME":            "HTTP",
		"MAX_INSTANCES_PER_USER":   "5",
		"ADMIN_NOTIFY_EMAIL":       " Ops@Example.com ",
	}), read)
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalAPIToken != "s3cret" || c.BaseDomain != "naas.example.com" || c.NotifierURL != "http://notifier:8080" ||
		c.PublicScheme != "http" || c.MaxInstancesPerUser != 5 || c.AdminNotifyEmail != "ops@example.com" ||
		c.ProvisionerAPIToken != "p" || c.UserPortalAPIToken != "u" || c.AdminPortalAPIToken != "a" || c.MaxTotalInstances != 40 || c.MaxRunningJobs != 3 ||
		c.InstanceTTLDays != 90 || c.ExtendDays != 15 || c.ExtendWindowDays != 7 || c.ExpiryCheckInterval != time.Minute ||
		c.UserPortalURL != "https://naas.example.com" || c.JobLogRetentionDays != 7 || c.RestartCooldown != 0 {
		t.Errorf("設定が違う: %+v", c)
	}
	if w := c.SharedTokens(); len(w) != 0 {
		t.Errorf("SharedTokens = %v", w)
	}

	c, err = load(envOf(map[string]string{
		"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN_FILE": "/run/secrets/token", "USER_PORTAL_API_TOKEN": "s3cret",
		"BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f",
	}), read)
	if err != nil || c.PublicScheme != "https" || c.MaxInstancesPerUser != 3 || c.MaxTotalInstances != 0 || c.MaxRunningJobs != 1 || c.ListenAddr != ":8080" ||
		c.InstanceTTLDays != 60 || c.ExtendDays != 30 || c.ExtendWindowDays != 10 || c.ExpiryCheckInterval != 5*time.Minute || c.UserPortalURL != "" ||
		c.JobLogRetentionDays != 30 || c.RestartCooldown != 300*time.Second {
		t.Errorf("既定値が違う: %+v %v", c, err)
	}
	if w := c.SharedTokens(); len(w) != 1 || w[0] != "USER_PORTAL_API_TOKEN=ADMIN_PORTAL_API_TOKEN" {
		t.Errorf("同じ値のトークンを検出しない: %v", w)
	}

	// 受け口のトークンが 1 つもない、NOTIFIER_URL があるのに INTERNAL_API_TOKEN がない
	for _, env := range []map[string]string{
		{"DB_DSN": "x", "INTERNAL_API_TOKEN": "t", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "NOTIFIER_URL": "http://n", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "MAX_TOTAL_INSTANCES": "-1", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "MAX_RUNNING_JOBS": "0", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "EXTEND_DAYS": "0", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "EXTEND_WINDOW_DAYS": "60", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "EXPIRY_CHECK_INTERVAL": "soon", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "JOB_LOG_RETENTION_DAYS": "0", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "RESTART_COOLDOWN_SECONDS": "-1", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
		{"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN": "a", "RESTART_COOLDOWN_SECONDS": "5m", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f"},
	} {
		if _, err := load(envOf(env), read); err == nil {
			t.Errorf("エラーにならない: %v", env)
		}
	}

	if _, err := load(envOf(map[string]string{"PUBLIC_SCHEME": "ftp", "PUBLIC_PORT": "x"}), read); err == nil {
		t.Error("不正な設定でエラーにならない")
	}
	if _, err := load(envOf(map[string]string{
		"DB_DSN": "x", "ADMIN_PORTAL_API_TOKEN_FILE": "/nope", "BASE_DOMAIN": "d", "PLUGIN_CATALOG_FILE": "f",
	}), read); err == nil {
		t.Error("読めない _FILE でエラーにならない")
	}
}
