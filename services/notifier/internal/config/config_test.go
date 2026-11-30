package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var allVars = []string{
	"LISTEN_ADDR", "DB_DSN", "DB_DSN_FILE", "INTERNAL_API_TOKEN", "INTERNAL_API_TOKEN_FILE",
	"READONLY_API_TOKEN", "READONLY_API_TOKEN_FILE", "ALLOWED_URL_HOSTS", "HAAS_ALLOWED_URL_HOSTS", "REQUIRE_HTTPS_URLS",
	"SMTP_HOST", "SMTP_PORT", "SMTP_TLS", "SMTP_HELO_NAME", "SMTP_TIMEOUT", "POLL_INTERVAL", "RETRY_INTERVALS",
	"MAIL_FROM", "HAAS_MAIL_FROM", "MAIL_ENVELOPE_FROM", "FAILED_DATA_RETENTION", "MESSAGE_RETENTION",
}

// setEnv は必須の値をそろえ、over で上書きする（空文字は未設定の扱い）。
func setEnv(t *testing.T, over map[string]string) {
	t.Helper()
	base := map[string]string{
		"DB_DSN":             "u:p@tcp(db:3306)/naas_notify",
		"INTERNAL_API_TOKEN": "internal",
		"SMTP_HOST":          "mailserver",
		"MAIL_FROM":          "NetBox as a Service <naas-admin@iikanzi.com>",
		"ALLOWED_URL_HOSTS":  "naas.iikanzi.com,naas.iikanzi.com:8443,*.naas.iikanzi.com",
	}
	for k, v := range over {
		base[k] = v
	}
	for _, k := range allVars {
		t.Setenv(k, base[k])
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, nil)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.SMTPPort != 25 || c.SMTPTLS != "may" || c.SMTPTimeout != 60*time.Second || c.PollInterval != 2*time.Second {
		t.Fatalf("%+v", c)
	}
	if c.MailEnvelopeFrom != "naas-admin@iikanzi.com" {
		t.Fatalf("エンベロープ From の既定は MAIL_FROM のアドレス: %q", c.MailEnvelopeFrom)
	}
	if c.HaaSMailFrom == nil || c.HaaSMailFrom.Name != "Headscale as a Service" || c.HaaSMailFrom.Address != "haas-admin@iikanzi.com" {
		t.Fatalf("HAAS_MAIL_FROM の既定: %+v", c.HaaSMailFrom)
	}
	// HAAS_ALLOWED_URL_HOSTS がなければ、HaaS のテンプレートの URL はどれも通らない（注意を出して起動はする）
	if c.HaaSURLPolicy == nil || len(c.HaaSURLPolicy.Hosts) != 0 || c.HaaSURLPolicy.Check("https://naas.iikanzi.com/") == "" {
		t.Fatalf("HaaS の URL の既定: %+v", c.HaaSURLPolicy)
	}
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "HAAS_ALLOWED_URL_HOSTS") {
		t.Fatalf("注意: %v", c.Warnings)
	}
	if c.FailedDataRetention != 24*time.Hour || c.MessageRetention != 90*24*time.Hour {
		t.Fatalf("保存期間: %v %v", c.FailedDataRetention, c.MessageRetention)
	}
	if len(c.URLPolicy.Hosts) != 3 || c.URLPolicy.RequireHTTPS {
		t.Fatalf("%+v", c.URLPolicy)
	}
	if c.ReadOnlyAPIToken != "" || len(c.RetryIntervals) != 6 {
		t.Fatalf("%+v", c)
	}
}

func TestLoadValues(t *testing.T) {
	dir := t.TempDir()
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	setEnv(t, map[string]string{
		"DB_DSN": "", "DB_DSN_FILE": write("dsn", "u:p@tcp(db:3306)/x\n"),
		"INTERNAL_API_TOKEN": "", "INTERNAL_API_TOKEN_FILE": write("tok", "full-token\r\n"),
		"READONLY_API_TOKEN_FILE": write("ro", "ro-token\n"),
		"REQUIRE_HTTPS_URLS":      "true",
		"SMTP_PORT":               "1025", "SMTP_TIMEOUT": "30s",
		"MAIL_ENVELOPE_FROM":     "bounce@naas.iikanzi.com",
		"HAAS_MAIL_FROM":         "HaaS 運営 <haas@example.com>",
		"HAAS_ALLOWED_URL_HOSTS": "haas.iikanzi.com,*.haas.iikanzi.com,naas.iikanzi.com:8443",
		"RETRY_INTERVALS":        "1s, 2s",
		"FAILED_DATA_RETENTION":  "48h", "MESSAGE_RETENTION": "30d",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBDSN != "u:p@tcp(db:3306)/x" || c.InternalAPIToken != "full-token" || c.ReadOnlyAPIToken != "ro-token" {
		t.Fatalf("_FILE の読み込み（末尾の改行を落とす）: %q %q %q", c.DBDSN, c.InternalAPIToken, c.ReadOnlyAPIToken)
	}
	if !c.URLPolicy.RequireHTTPS || c.SMTPPort != 1025 || c.SMTPTimeout != 30*time.Second {
		t.Fatalf("%+v", c)
	}
	if c.MailEnvelopeFrom != "bounce@naas.iikanzi.com" || len(c.RetryIntervals) != 2 || c.RetryIntervals[1] != 2*time.Second {
		t.Fatalf("%+v", c)
	}
	if c.FailedDataRetention != 48*time.Hour || c.MessageRetention != 30*24*time.Hour {
		t.Fatalf("%v %v", c.FailedDataRetention, c.MessageRetention)
	}
	if c.HaaSMailFrom.Name != "HaaS 運営" || c.HaaSMailFrom.Address != "haas@example.com" {
		t.Fatalf("HAAS_MAIL_FROM: %+v", c.HaaSMailFrom)
	}
	// 製品ごとの URL の一覧。https の要否は共通
	if !c.HaaSURLPolicy.RequireHTTPS || len(c.HaaSURLPolicy.Hosts) != 3 {
		t.Fatalf("HaaS の URL: %+v", c.HaaSURLPolicy)
	}
	if c.HaaSURLPolicy.Check("https://x.haas.iikanzi.com/") != "" || c.URLPolicy.Check("https://x.haas.iikanzi.com/") == "" {
		t.Fatal("HaaS のホストは HaaS の一覧にだけある")
	}
	// HAAS_MAIL_FROM のドメインが MAIL_FROM と違うので注意が出る（起動は止めない）
	if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "DKIM") {
		t.Fatalf("注意: %v", c.Warnings)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name string
		over map[string]string
		want string
	}{
		{"DB_DSN がない", map[string]string{"DB_DSN": ""}, "DB_DSN"},
		{"_FILE が読めない", map[string]string{"INTERNAL_API_TOKEN": "", "INTERNAL_API_TOKEN_FILE": "/nonexistent/x"}, "INTERNAL_API_TOKEN_FILE"},
		{"トークンがない", map[string]string{"INTERNAL_API_TOKEN": ""}, "INTERNAL_API_TOKEN"},
		{"参照用のトークンが同じ", map[string]string{"READONLY_API_TOKEN": "internal"}, "READONLY_API_TOKEN"},
		{"ALLOWED_URL_HOSTS がない", map[string]string{"ALLOWED_URL_HOSTS": ""}, "ALLOWED_URL_HOSTS"},
		{"ALLOWED_URL_HOSTS が空白だけ", map[string]string{"ALLOWED_URL_HOSTS": " , "}, "ALLOWED_URL_HOSTS"},
		{"ALLOWED_URL_HOSTS にスキーム", map[string]string{"ALLOWED_URL_HOSTS": "https://naas.iikanzi.com"}, "ALLOWED_URL_HOSTS"},
		{"広すぎるワイルドカード", map[string]string{"ALLOWED_URL_HOSTS": "*.com"}, "ALLOWED_URL_HOSTS"},
		{"REQUIRE_HTTPS_URLS", map[string]string{"REQUIRE_HTTPS_URLS": "maybe"}, "REQUIRE_HTTPS_URLS"},
		{"SMTP_HOST がない", map[string]string{"SMTP_HOST": ""}, "SMTP_HOST"},
		{"SMTP_PORT", map[string]string{"SMTP_PORT": "70000"}, "SMTP_PORT"},
		{"SMTP_TLS", map[string]string{"SMTP_TLS": "always"}, "SMTP_TLS"},
		{"SMTP_TIMEOUT の形", map[string]string{"SMTP_TIMEOUT": "60"}, "SMTP_TIMEOUT"},
		{"SMTP_TIMEOUT が 0", map[string]string{"SMTP_TIMEOUT": "0s"}, "SMTP_TIMEOUT"},
		{"SMTP_TIMEOUT が lease に近い", map[string]string{"SMTP_TIMEOUT": "9m1s"}, "lease"},
		{"POLL_INTERVAL", map[string]string{"POLL_INTERVAL": "-1s"}, "POLL_INTERVAL"},
		{"RETRY_INTERVALS", map[string]string{"RETRY_INTERVALS": "1m,,5m"}, "RETRY_INTERVALS"},
		{"MAIL_FROM がない", map[string]string{"MAIL_FROM": ""}, "MAIL_FROM"},
		{"MAIL_FROM にドメインがない", map[string]string{"MAIL_FROM": "naas-admin"}, "MAIL_FROM"},
		{"MAIL_ENVELOPE_FROM", map[string]string{"MAIL_ENVELOPE_FROM": "bounce"}, "MAIL_ENVELOPE_FROM"},
		{"HAAS_MAIL_FROM にドメインがない", map[string]string{"HAAS_MAIL_FROM": "haas-admin"}, "HAAS_MAIL_FROM"},
		{"HAAS_ALLOWED_URL_HOSTS にスキーム", map[string]string{"HAAS_ALLOWED_URL_HOSTS": "https://haas.iikanzi.com"}, "HAAS_ALLOWED_URL_HOSTS"},
		{"HAAS_MAIL_FROM に改行", map[string]string{"HAAS_MAIL_FROM": "a <x@iikanzi.com>\nBcc: y@example.com"}, "HAAS_MAIL_FROM"},
		{"FAILED_DATA_RETENTION", map[string]string{"FAILED_DATA_RETENTION": "1y"}, "FAILED_DATA_RETENTION"},
		{"MESSAGE_RETENTION が 0", map[string]string{"MESSAGE_RETENTION": "0d"}, "MESSAGE_RETENTION"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			setEnv(t, c.over)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%q を含むエラーになるはず: %v", c.want, err)
			}
		})
	}
	// 9 分ちょうどは通る
	setEnv(t, map[string]string{"SMTP_TIMEOUT": "9m"})
	if _, err := Load(); err != nil {
		t.Fatal(err)
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"90d": 90 * 24 * time.Hour, "1d": 24 * time.Hour, "24h": 24 * time.Hour, "1h30m": 90 * time.Minute} {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"d", "1.5d", "-1d", "x", "99999d"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("%q が通った", in)
		}
	}
}
