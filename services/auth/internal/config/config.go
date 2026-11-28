// Package config は環境変数から設定を読み込む。
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
)

// DefaultBrandName は BRAND_NAME の既定値。
const DefaultBrandName = "iikanzi ID"

// DefaultAdminListenAddr は管理 API の待ち受けの既定値。
const DefaultAdminListenAddr = ":8081"

// PublicListenPort は公開側（画面と OIDC）の待ち受けのポート。
const PublicListenPort = "8080"

// RateLimits は公開側の未認証の経路の回数の上限（固定窓）。0 の項目は上限なし。
type RateLimits struct {
	Window         time.Duration
	LoginPerIP     int // POST /login、POST /passkeys/login/begin
	AuthorizePerIP int // /authorize
	MailPerIP      int // POST /signup、/forgot、/verify/resend
	LoginPerEmail  int // POST /login（宛先のメールアドレスごと）
	MailPerEmail   int // POST /signup、/forgot、/verify/resend（宛先のメールアドレスごと、3 つの合計）
}

// DefaultRateLimits は上限の既定値。
var DefaultRateLimits = RateLimits{
	Window:         10 * time.Minute,
	LoginPerIP:     60,
	AuthorizePerIP: 120,
	MailPerIP:      20,
	LoginPerEmail:  30,
	MailPerEmail:   5,
}

// GroupNameRe はグループ名の規則。
var GroupNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Config は auth サービスの設定。
type Config struct {
	DBDSN                  string
	InternalAPIToken       string // auth が notifier を呼ぶときに付ける
	AdminAPIToken          string // 管理 API（/v1/users など）が受け付ける Bearer。管理者ポータル専用
	NotifierURL            string
	PublicURL              *url.URL // issuer。パスなし
	OIDCClientsFile        string
	BrandName              string
	DefaultReturnURL       string // 空なら auth のアカウント設定
	CookieSecure           bool
	BootstrapAdminEmail    string
	BootstrapAdminPassword string
	BootstrapAdminGroups   []string
	MasterKey              []byte         // 32 バイト以上。用途ごとの鍵はここから HKDF で導く
	AdminListenAddr        string         // 管理 API（/v1/*）と /readyz の待ち受け
	TrustedProxies         []netip.Prefix // ここからの接続のときだけ X-Forwarded-For を信じる
	RateLimits             RateLimits
}

// Issuer は末尾のスラッシュなしの公開 URL を返す。
func (c *Config) Issuer() string { return strings.TrimRight(c.PublicURL.String(), "/") }

// Getenv は環境変数を読む関数の型。テストで差し替えられるようにする。
type Getenv func(string) string

// Lookup は NAME と NAME_FILE のどちらかから値を得る。両方あるときはエラーにする。
// NAME_FILE の中身は末尾の改行を取り除いて使う。
func Lookup(getenv Getenv, readFile func(string) ([]byte, error), name string) (string, error) {
	v := getenv(name)
	path := getenv(name + "_FILE")
	if path == "" {
		return v, nil
	}
	if v != "" {
		return "", fmt.Errorf("%s と %s_FILE が両方設定されています", name, name)
	}
	b, err := readFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE を読めません: %w", name, err)
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// Load は環境変数から設定を読む。
func Load() (*Config, error) {
	return LoadFrom(os.Getenv, os.ReadFile)
}

func parseHTTPURL(name, v string) (*url.URL, error) {
	p, err := url.Parse(v)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
		return nil, fmt.Errorf("%s は http(s):// で始まる URL にしてください", name)
	}
	return p, nil
}

// LoadFrom は与えられた関数で環境変数を読む。
func LoadFrom(getenv Getenv, readFile func(string) ([]byte, error)) (*Config, error) {
	var c Config
	var errs []error
	get := func(name string, required bool) string {
		v, err := Lookup(getenv, readFile, name)
		if err != nil {
			errs = append(errs, err)
			return ""
		}
		v = strings.TrimSpace(v)
		if required && v == "" {
			errs = append(errs, fmt.Errorf("%s が設定されていません", name))
		}
		return v
	}
	c.DBDSN = get("DB_DSN", true)
	c.InternalAPIToken = get("INTERNAL_API_TOKEN", true)
	c.AdminAPIToken = get("ADMIN_API_TOKEN", true)
	c.NotifierURL = strings.TrimRight(get("NOTIFIER_URL", true), "/")
	publicURL := strings.TrimRight(get("PUBLIC_URL", true), "/")
	c.OIDCClientsFile = get("OIDC_CLIENTS_FILE", true)
	c.BrandName = get("BRAND_NAME", false)
	if c.BrandName == "" {
		c.BrandName = DefaultBrandName
	}
	c.DefaultReturnURL = get("DEFAULT_RETURN_URL", false)
	cookieSecure := get("COOKIE_SECURE", false)
	c.BootstrapAdminEmail = get("BOOTSTRAP_ADMIN_EMAIL", false)
	// パスワードの前後の空白は値の一部として扱う（TrimSpace しない）
	if v, err := Lookup(getenv, readFile, "BOOTSTRAP_ADMIN_PASSWORD"); err != nil {
		errs = append(errs, err)
	} else {
		c.BootstrapAdminPassword = v
	}
	groups := get("BOOTSTRAP_ADMIN_GROUPS", false)
	if groups == "" {
		groups = "naas-admin"
	}
	if v, err := Lookup(getenv, readFile, "MASTER_KEY"); err != nil {
		errs = append(errs, err)
	} else if v == "" {
		errs = append(errs, errors.New("MASTER_KEY が設定されていません（例 openssl rand -base64 48）"))
	} else if len(v) < crypt.MinMasterKeyLen {
		errs = append(errs, fmt.Errorf("MASTER_KEY は %d バイト以上にしてください", crypt.MinMasterKeyLen))
	} else {
		c.MasterKey = []byte(v)
	}
	c.AdminListenAddr = get("ADMIN_LISTEN_ADDR", false)
	if c.AdminListenAddr == "" {
		c.AdminListenAddr = DefaultAdminListenAddr
	} else if _, port, err := net.SplitHostPort(c.AdminListenAddr); err != nil {
		errs = append(errs, fmt.Errorf("ADMIN_LISTEN_ADDR は host:port の形にしてください（例 :8081）: %q", c.AdminListenAddr))
	} else if port == PublicListenPort {
		errs = append(errs, errors.New("ADMIN_LISTEN_ADDR には公開側（:8080）と別のポートを指定してください"))
	}
	if v := get("TRUSTED_PROXIES", false); v != "" {
		for _, s := range strings.Split(v, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			p, err := netip.ParsePrefix(s)
			if err != nil {
				errs = append(errs, fmt.Errorf("TRUSTED_PROXIES の CIDR が正しくありません: %q", s))
				continue
			}
			c.TrustedProxies = append(c.TrustedProxies, p.Masked())
		}
	}
	c.RateLimits = DefaultRateLimits
	if v := get("RATE_LIMIT_WINDOW", false); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Minute || d > 24*time.Hour {
			errs = append(errs, errors.New("RATE_LIMIT_WINDOW は 1m〜24h の時間にしてください（例 10m）"))
		} else {
			c.RateLimits.Window = d
		}
	}
	for _, it := range []struct {
		name string
		dst  *int
	}{
		{"RATE_LIMIT_LOGIN_PER_IP", &c.RateLimits.LoginPerIP},
		{"RATE_LIMIT_AUTHORIZE_PER_IP", &c.RateLimits.AuthorizePerIP},
		{"RATE_LIMIT_MAIL_PER_IP", &c.RateLimits.MailPerIP},
		{"RATE_LIMIT_LOGIN_PER_EMAIL", &c.RateLimits.LoginPerEmail},
		{"RATE_LIMIT_MAIL_PER_EMAIL", &c.RateLimits.MailPerEmail},
	} {
		v := get(it.name, false)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			errs = append(errs, fmt.Errorf("%s は 0 以上の整数にしてください（0 で上限なし）", it.name))
			continue
		}
		*it.dst = n
	}

	if c.NotifierURL != "" {
		if _, err := parseHTTPURL("NOTIFIER_URL", c.NotifierURL); err != nil {
			errs = append(errs, err)
		}
	}
	if publicURL != "" {
		p, err := parseHTTPURL("PUBLIC_URL", publicURL)
		switch {
		case err != nil:
			errs = append(errs, err)
		case p.Path != "" || p.RawQuery != "" || p.Fragment != "" || p.User != nil:
			errs = append(errs, errors.New("PUBLIC_URL にはパスやクエリを付けないでください（例 https://id.iikanzi.com）"))
		default:
			p.Host = strings.ToLower(p.Host)
			c.PublicURL = p
		}
	}
	if c.DefaultReturnURL != "" {
		if _, err := parseHTTPURL("DEFAULT_RETURN_URL", c.DefaultReturnURL); err != nil {
			errs = append(errs, err)
		}
	}
	if cookieSecure == "" {
		c.CookieSecure = c.PublicURL != nil && c.PublicURL.Scheme == "https"
	} else if b, err := strconv.ParseBool(cookieSecure); err != nil {
		errs = append(errs, errors.New("COOKIE_SECURE は true か false にしてください"))
	} else {
		c.CookieSecure = b
		// https で配るのに Secure を外すと、Cookie が平文の経路に漏れ、__Host- も付かない
		if !b && c.PublicURL != nil && c.PublicURL.Scheme == "https" {
			errs = append(errs, errors.New("PUBLIC_URL が https のときは COOKIE_SECURE=false にできません"))
		}
	}
	for _, g := range strings.Split(groups, ",") {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if !GroupNameRe.MatchString(g) {
			errs = append(errs, fmt.Errorf("BOOTSTRAP_ADMIN_GROUPS のグループ名が正しくありません: %q", g))
			continue
		}
		c.BootstrapAdminGroups = append(c.BootstrapAdminGroups, g)
	}
	if c.AdminAPIToken != "" && c.AdminAPIToken == c.InternalAPIToken {
		errs = append(errs, errors.New("ADMIN_API_TOKEN には INTERNAL_API_TOKEN と別の値を設定してください"))
	}
	if len(c.BootstrapAdminGroups) == 0 {
		errs = append(errs, errors.New("BOOTSTRAP_ADMIN_GROUPS に 1 つ以上のグループを指定してください"))
	}
	if (c.BootstrapAdminEmail == "") != (c.BootstrapAdminPassword == "") {
		errs = append(errs, errors.New("BOOTSTRAP_ADMIN_EMAIL と BOOTSTRAP_ADMIN_PASSWORD は両方そろえて設定してください"))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return &c, nil
}
