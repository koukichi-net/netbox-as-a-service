// Package config は環境変数から設定を読む。秘密の値は *_FILE でも渡せる。
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// MinSessionKeyLen は SESSION_KEY に求める最小の長さ（バイト）。
const MinSessionKeyLen = 32

type Config struct {
	ListenAddr string
	// PublicURL は自分の公開 URL（末尾の / なし）。ログアウト後の戻り先などに使う。
	PublicURL string
	TenantURL string
	// TenantAPIToken は tenant を呼ぶときのトークン（user-portal と admin-portal で別の値）。
	TenantAPIToken string

	OIDCIssuer       string
	OIDCInternalURL  string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCRedirectURL  string
	SessionKey       []byte

	// admin-portal だけが使う。
	AuthAdminURL     string
	AuthAdminToken   string
	NotifierURL      string
	NotifierAPIToken string

	// ControlURL と ControlAPIToken は haas-control（haas-user-portal だけが使う。トークンは haas-tenant 用とは別の値）。
	ControlURL      string
	ControlAPIToken string

	// admin-portal の HaaS の画面（HAAS_TENANT_URL が無ければ HaaS の画面を出さない）。
	// haas-control のトークンは haas-tenant 用とは別の値（HAAS_CONTROL_URL があれば必須）。
	HaaSTenantURL       string
	HaaSTenantAPIToken  string
	HaaSControlURL      string
	HaaSControlAPIToken string

	CookieSecure bool
	BaseDomain   string
	// SupportEmail は失敗時の案内に出す連絡先（省略可）。
	SupportEmail string
	// Warnings は起動時にログへ出す注意（廃止した環境変数が残っているなど）。
	Warnings []string
}

// どのバイナリの設定か。
type kind int

const (
	kindUser kind = iota
	kindAdmin
	kindHaaSUser
)

// Load は環境変数を読む。admin は admin-portal のときだけ真にする。
func Load(admin bool) (*Config, error) {
	return LoadFrom(admin, os.Getenv, os.ReadFile)
}

// LoadFrom は与えられた関数で環境変数を読む（テスト用）。
func LoadFrom(admin bool, getenv func(string) string, readFile func(string) ([]byte, error)) (*Config, error) {
	if admin {
		return loadKind(kindAdmin, getenv, readFile)
	}
	return loadKind(kindUser, getenv, readFile)
}

// LoadHaaSUser は haas-user-portal の環境変数を読む。user-portal と同じ名前の変数に加え、CONTROL_URL と
// CONTROL_API_TOKEN（_FILE 可）が要る（TENANT_URL と TENANT_API_TOKEN は haas-tenant を指す）。
func LoadHaaSUser() (*Config, error) { return LoadHaaSUserFrom(os.Getenv, os.ReadFile) }

// LoadHaaSUserFrom は与えられた関数で環境変数を読む（テスト用）。
func LoadHaaSUserFrom(getenv func(string) string, readFile func(string) ([]byte, error)) (*Config, error) {
	return loadKind(kindHaaSUser, getenv, readFile)
}

func loadKind(k kind, getenv func(string) string, readFile func(string) ([]byte, error)) (*Config, error) {
	admin := k == kindAdmin
	var errs []error
	var missing []string
	get := func(key string, required bool) string {
		v := strings.TrimSpace(getenv(key))
		if required && v == "" {
			missing = append(missing, key)
		}
		return v
	}
	secret := func(key string, required bool) string {
		v, p := getenv(key), getenv(key+"_FILE")
		if v != "" && p != "" {
			errs = append(errs, fmt.Errorf("%s と %s_FILE が両方設定されています", key, key))
			return ""
		}
		if p != "" {
			b, err := readFile(p)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s_FILE: %w", key, err))
				return ""
			}
			v = string(b)
		}
		v = strings.TrimSpace(v)
		if required && v == "" {
			missing = append(missing, key)
		}
		return v
	}
	trim := func(s string) string { return strings.TrimRight(s, "/") }

	c := &Config{
		ListenAddr:      get("LISTEN_ADDR", false),
		PublicURL:       trim(get("PUBLIC_URL", true)),
		TenantURL:       trim(get("TENANT_URL", true)),
		TenantAPIToken:  secret("TENANT_API_TOKEN", true),
		OIDCIssuer:      trim(get("OIDC_ISSUER", true)),
		OIDCInternalURL: trim(get("OIDC_INTERNAL_URL", false)),
		OIDCClientID:    get("OIDC_CLIENT_ID", true),
		OIDCRedirectURL: get("OIDC_REDIRECT_URL", false),
		BaseDomain:      get("BASE_DOMAIN", true),
		SupportEmail:    get("SUPPORT_EMAIL", false),
	}
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	c.OIDCClientSecret = secret("OIDC_CLIENT_SECRET", true)
	if key := secret("SESSION_KEY", true); key != "" {
		if len(key) < MinSessionKeyLen {
			errs = append(errs, fmt.Errorf("SESSION_KEY は %d バイト以上にしてください（例 openssl rand -base64 48）", MinSessionKeyLen))
		}
		c.SessionKey = []byte(key)
	}
	if admin {
		c.AuthAdminURL = trim(get("AUTH_ADMIN_URL", true))
		c.AuthAdminToken = secret("AUTH_ADMIN_TOKEN", true)
		c.NotifierURL = trim(get("NOTIFIER_URL", true))
		c.NotifierAPIToken = secret("NOTIFIER_API_TOKEN", true)
		// HaaS の画面は任意。URL があればトークンも要る（無ければ HaaS の画面を出さず、NaaS だけで動く）。
		c.HaaSTenantURL = trim(get("HAAS_TENANT_URL", false))
		c.HaaSTenantAPIToken = secret("HAAS_TENANT_API_TOKEN", c.HaaSTenantURL != "")
		c.HaaSControlURL = trim(get("HAAS_CONTROL_URL", false))
		c.HaaSControlAPIToken = secret("HAAS_CONTROL_API_TOKEN", c.HaaSTenantURL != "" && c.HaaSControlURL != "")
		if c.HaaSTenantURL == "" {
			if c.HaaSTenantAPIToken != "" || c.HaaSControlURL != "" || c.HaaSControlAPIToken != "" {
				c.Warnings = append(c.Warnings, "HAAS_TENANT_URL が無いため、HaaS の画面は出しません（HAAS_TENANT_API_TOKEN、HAAS_CONTROL_URL、HAAS_CONTROL_API_TOKEN は使いません）")
			}
			c.HaaSTenantAPIToken, c.HaaSControlURL, c.HaaSControlAPIToken = "", "", ""
		}
		if c.HaaSControlURL == "" {
			c.HaaSControlAPIToken = ""
		}
		if c.HaaSControlAPIToken != "" && c.HaaSControlAPIToken == c.HaaSTenantAPIToken {
			c.Warnings = append(c.Warnings, "HAAS_CONTROL_API_TOKEN が HAAS_TENANT_API_TOKEN と同じ値です。別の値にしてください")
		}
	}
	if k == kindHaaSUser {
		c.ControlURL = trim(get("CONTROL_URL", true))
		c.ControlAPIToken = secret("CONTROL_API_TOKEN", true)
		if c.ControlAPIToken != "" && c.ControlAPIToken == c.TenantAPIToken {
			c.Warnings = append(c.Warnings, "CONTROL_API_TOKEN が TENANT_API_TOKEN と同じ値です。別の値にしてください")
		}
	}
	for _, old := range []string{"INTERNAL_API_TOKEN", "INTERNAL_API_TOKEN_FILE", "AUTH_URL"} {
		if getenv(old) != "" {
			c.Warnings = append(c.Warnings, old+" は廃止しました。この値は使いません")
		}
	}
	// 有効期限の日数は、tenant がインスタンスごとに返す値（extend_days など）を使う。
	for _, old := range []string{"INSTANCE_TTL_DAYS", "EXTEND_DAYS", "EXTEND_WINDOW_DAYS"} {
		if getenv(old) != "" {
			c.Warnings = append(c.Warnings, old+" は portal では使いません（日数は tenant の値を表示します）。渡さないでください")
		}
	}
	if !admin {
		name := "user-portal"
		if k == kindHaaSUser {
			name = "haas-user-portal"
		}
		for _, key := range []string{"AUTH_ADMIN_TOKEN", "AUTH_ADMIN_TOKEN_FILE", "NOTIFIER_API_TOKEN", "NOTIFIER_API_TOKEN_FILE",
			"HAAS_TENANT_API_TOKEN", "HAAS_TENANT_API_TOKEN_FILE", "HAAS_CONTROL_API_TOKEN", "HAAS_CONTROL_API_TOKEN_FILE"} {
			if getenv(key) != "" {
				c.Warnings = append(c.Warnings, key+" は "+name+" では使いません。渡さないでください")
			}
		}
	}

	if c.OIDCInternalURL == "" {
		c.OIDCInternalURL = c.OIDCIssuer
	}
	if c.OIDCRedirectURL == "" && c.PublicURL != "" {
		c.OIDCRedirectURL = c.PublicURL + "/auth/callback"
	}
	var public *url.URL
	for _, u := range []struct {
		key, val string
	}{{"PUBLIC_URL", c.PublicURL}, {"TENANT_URL", c.TenantURL}, {"OIDC_ISSUER", c.OIDCIssuer},
		{"OIDC_INTERNAL_URL", c.OIDCInternalURL}, {"OIDC_REDIRECT_URL", c.OIDCRedirectURL},
		{"AUTH_ADMIN_URL", c.AuthAdminURL}, {"NOTIFIER_URL", c.NotifierURL}, {"CONTROL_URL", c.ControlURL},
		{"HAAS_TENANT_URL", c.HaaSTenantURL}, {"HAAS_CONTROL_URL", c.HaaSControlURL}} {
		if u.val == "" {
			continue
		}
		p, err := url.Parse(u.val)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			errs = append(errs, fmt.Errorf("%s は http(s):// で始まる URL にしてください", u.key))
			continue
		}
		if u.key == "PUBLIC_URL" {
			if p.Path != "" || p.RawQuery != "" {
				errs = append(errs, errors.New("PUBLIC_URL にはパスやクエリを付けないでください（例 https://naas.iikanzi.com）"))
			}
			public = p
		}
	}
	if v := get("COOKIE_SECURE", false); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("COOKIE_SECURE: %w", err))
		}
		c.CookieSecure = b
	} else {
		c.CookieSecure = public != nil && public.Scheme == "https"
	}
	if c.CookieSecure && public != nil && public.Scheme != "https" {
		errs = append(errs, errors.New("COOKIE_SECURE=true のときは PUBLIC_URL を https にしてください"))
	}
	// https で COOKIE_SECURE=false にすると Cookie 名から __Host- が外れ、同じ登録ドメインのテナントから
	// Cookie を押し込めるようになる（auth と同じく起動しない）。
	if !c.CookieSecure && public != nil && public.Scheme == "https" {
		errs = append(errs, errors.New("PUBLIC_URL が https のときは COOKIE_SECURE=false にできません"))
	}
	if len(missing) > 0 {
		errs = append([]error{errors.New("必須の環境変数がありません: " + strings.Join(missing, ", "))}, errs...)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}
