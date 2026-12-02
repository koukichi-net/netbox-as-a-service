package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// SiteConfig は site-portal（ドメインの頂点の入口）の設定。ログインも秘密も持たない。
type SiteConfig struct {
	ListenAddr string
	// PublicURL は自分の公開 URL（https://iikanzi.com。末尾の / なし）。画面の名前（ホスト名）と、
	// https なら HSTS を付けるかどうかに使う。
	PublicURL string
	// リンク先（どれも末尾の / なし）。値は運営が決める環境変数だけから作り、要求の Host などからは作らない。
	NaaSURL string // USER_PORTAL_URL（NaaS の利用者ポータル）
	HaaSURL string // HAAS_USER_PORTAL_URL（HaaS の利用者ポータル）
	IDURL   string // ID_URL（ID 基盤。アカウントの画面は IDURL + "/account"）
	// SupportEmail は画面の下に出す問い合わせ先（省略可）。
	SupportEmail string
	// Secure は PUBLIC_URL が https のとき真（HSTS を付ける。リンク先もすべて https に限る）。
	Secure bool
}

// AccountURL は ID 基盤のアカウントの画面（auth の GET /account。未ログインならログインへ送られる）。
func (c *SiteConfig) AccountURL() string { return c.IDURL + "/account" }

// LoadSite は site-portal の環境変数を読む。
func LoadSite() (*SiteConfig, error) { return LoadSiteFrom(os.Getenv) }

// LoadSiteFrom は与えられた関数で環境変数を読む（テスト用）。
//
// URL の決まり：http(s) の絶対 URL で、ホストがあり、利用者名・パス・クエリー・フラグメントを持たない
// （末尾の / は外す）。PUBLIC_URL が https なら、リンク先も https に限る（本番）。http を使えるのは
// PUBLIC_URL が http のとき（開発）だけ。
func LoadSiteFrom(getenv func(string) string) (*SiteConfig, error) {
	var errs []error
	var missing []string
	get := func(key string) string {
		v := strings.TrimSpace(getenv(key))
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	c := &SiteConfig{
		ListenAddr:   strings.TrimSpace(getenv("LISTEN_ADDR")),
		PublicURL:    get("PUBLIC_URL"),
		NaaSURL:      get("USER_PORTAL_URL"),
		HaaSURL:      get("HAAS_USER_PORTAL_URL"),
		IDURL:        get("ID_URL"),
		SupportEmail: strings.TrimSpace(getenv("SUPPORT_EMAIL")),
	}
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	if len(missing) > 0 {
		return nil, errors.New("必須の環境変数がありません: " + strings.Join(missing, ", "))
	}
	check := func(key, val string) (string, *url.URL) {
		p, err := url.Parse(val)
		switch {
		case err != nil || !p.IsAbs() || p.Host == "" || p.Opaque != "":
			errs = append(errs, fmt.Errorf("%s は http(s):// で始まる絶対 URL にしてください", key))
		case p.Scheme != "http" && p.Scheme != "https":
			errs = append(errs, fmt.Errorf("%s は http(s):// で始まる絶対 URL にしてください", key))
		case p.User != nil || p.RawQuery != "" || p.ForceQuery || p.Fragment != "" || strings.Contains(val, "#"):
			errs = append(errs, fmt.Errorf("%s には利用者名、クエリー、フラグメントを付けないでください", key))
		case p.Path != "" && p.Path != "/":
			errs = append(errs, fmt.Errorf("%s にはパスを付けないでください（例 https://naas.iikanzi.com）", key))
		default:
			return strings.TrimRight(val, "/"), p
		}
		return "", nil
	}
	var public *url.URL
	c.PublicURL, public = check("PUBLIC_URL", c.PublicURL)
	c.Secure = public != nil && public.Scheme == "https"
	for _, l := range []struct {
		key string
		val *string
	}{{"USER_PORTAL_URL", &c.NaaSURL}, {"HAAS_USER_PORTAL_URL", &c.HaaSURL}, {"ID_URL", &c.IDURL}} {
		v, p := check(l.key, *l.val)
		*l.val = v
		if p != nil && c.Secure && p.Scheme != "https" {
			errs = append(errs, fmt.Errorf("PUBLIC_URL が https のときは %s も https にしてください", l.key))
		}
	}
	if c.SupportEmail != "" && (strings.ContainsAny(c.SupportEmail, " \t\r\n<>\"'") || !strings.Contains(c.SupportEmail, "@")) {
		errs = append(errs, errors.New("SUPPORT_EMAIL はメールアドレスにしてください"))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}
