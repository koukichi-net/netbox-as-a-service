// Package config は環境変数から設定を読む。秘密の値は <名前>_FILE でも渡せる。
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// MaxAuthCacheTTL は権限の確認の結果を覚えておける最長の時間（haas-design.md 5.2）。
const MaxAuthCacheTTL = 30 * time.Second

type Config struct {
	ListenAddr string
	// haas-control の受け口で受け付けるトークン（呼び出し元ごと。haas-design.md 5.2）。
	// ポータル → haas-control 専用の値で、ポータルが haas-tenant に使うトークン（haas_user_portal_api_token など）とは別にする
	// （配備では haas_portal_control_user_token、haas_portal_control_admin_token）。
	// 少なくとも 1 つは必須。設定しなかった呼び出し元からの要求は 401 になる。
	UserPortalAPIToken  string
	AdminPortalAPIToken string
	// haas-tenant の /control を呼ぶときの宛先とトークン
	TenantURL       string
	ControlAPIToken string
	// 権限の確認の結果を覚えておく時間（0 なら覚えない。最長 30 秒）
	AuthCacheTTL time.Duration
	// haas-tenant と Headscale への要求の時間の上限
	TenantTimeout   time.Duration
	UpstreamTimeout time.Duration
	// 操作者（actor_role と actor_id の組）ごとの回数の上限。RateLimitPerMinute が 0 なら上限なし
	RateLimitPerMinute int
	RateLimitBurst     int
	// Headscale を同時に呼ぶ数の上限（全体とインスタンスごと）。応答を読む領域がこの数に比例する
	UpstreamMaxConcurrent            int
	UpstreamMaxConcurrentPerInstance int
}

type getenv func(string) string

func Load() (Config, error) { return load(os.Getenv, os.ReadFile) }

func load(env getenv, readFile func(string) ([]byte, error)) (Config, error) {
	var errs []error
	get := func(name string) string {
		if p := env(name + "_FILE"); p != "" {
			b, err := readFile(p)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s_FILE: %w", name, err))
				return ""
			}
			return strings.TrimRight(string(b), "\r\n")
		}
		return env(name)
	}
	required := func(name string) string {
		v := get(name)
		if v == "" {
			errs = append(errs, fmt.Errorf("%s が設定されていません", name))
		}
		return v
	}

	c := Config{
		ListenAddr:          ":8080",
		UserPortalAPIToken:  get("USER_PORTAL_API_TOKEN"),
		AdminPortalAPIToken: get("ADMIN_PORTAL_API_TOKEN"),
		TenantURL:           strings.TrimRight(required("TENANT_URL"), "/"),
		ControlAPIToken:     required("CONTROL_API_TOKEN"),
	}
	if c.UserPortalAPIToken == "" && c.AdminPortalAPIToken == "" {
		errs = append(errs, errors.New("USER_PORTAL_API_TOKEN と ADMIN_PORTAL_API_TOKEN のどちらも設定されていません"))
	}
	if c.TenantURL != "" {
		u, err := url.Parse(c.TenantURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, fmt.Errorf("TENANT_URL は http(s)://ホスト[:ポート] の形にしてください: %q", c.TenantURL))
		}
	}

	duration := func(name string, def, min, max time.Duration) time.Duration {
		v := get(name)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil || d < min || d > max {
			errs = append(errs, fmt.Errorf("%s は %s〜%s の時間で指定してください（例 10s）: %q", name, min, max, v))
			return def
		}
		return d
	}
	c.AuthCacheTTL = duration("AUTH_CACHE_TTL", MaxAuthCacheTTL, 0, MaxAuthCacheTTL)
	c.TenantTimeout = duration("TENANT_TIMEOUT", 5*time.Second, 100*time.Millisecond, time.Minute)
	c.UpstreamTimeout = duration("UPSTREAM_TIMEOUT", 15*time.Second, 100*time.Millisecond, 2*time.Minute)

	nonNegative := func(name string, def int) int {
		v := get(name)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			errs = append(errs, fmt.Errorf("%s が不正です: %q", name, v))
			return def
		}
		return n
	}
	c.RateLimitPerMinute = nonNegative("RATE_LIMIT_PER_MINUTE", 300)
	c.RateLimitBurst = nonNegative("RATE_LIMIT_BURST", 60)
	positive := func(name string, def int) int {
		n := nonNegative(name, def)
		if n < 1 {
			errs = append(errs, fmt.Errorf("%s は 1 以上にしてください", name))
			return def
		}
		return n
	}
	c.UpstreamMaxConcurrent = positive("UPSTREAM_MAX_CONCURRENT", 16)
	c.UpstreamMaxConcurrentPerInstance = positive("UPSTREAM_MAX_CONCURRENT_PER_INSTANCE", 4)
	// haas-tenant に送るトークンを受け口でも受け付けると、/control 用の値でポータルの権限が得られてしまう
	if c.ControlAPIToken != "" && (c.ControlAPIToken == c.UserPortalAPIToken || c.ControlAPIToken == c.AdminPortalAPIToken) {
		errs = append(errs, errors.New("CONTROL_API_TOKEN と USER_PORTAL_API_TOKEN か ADMIN_PORTAL_API_TOKEN に同じ値が設定されています。別の値にしてください"))
	}
	if c.RateLimitPerMinute > 0 && c.RateLimitBurst < 1 {
		errs = append(errs, errors.New("RATE_LIMIT_PER_MINUTE があるときは RATE_LIMIT_BURST を 1 以上にしてください"))
	}
	return c, errors.Join(errs...)
}

// SharedTokens は、受け口の 2 つのトークンが同じ値なら、その組を返す（起動時の警告に使う）。
// CONTROL_API_TOKEN と受け口のトークンが同じ値のときは、警告ではなく load がエラーにする。
func (c Config) SharedTokens() []string {
	if c.UserPortalAPIToken != "" && c.UserPortalAPIToken == c.AdminPortalAPIToken {
		return []string{"USER_PORTAL_API_TOKEN=ADMIN_PORTAL_API_TOKEN"}
	}
	return nil
}
