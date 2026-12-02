// Package config は環境変数から設定を読む。秘密の値は <名前>_FILE でも渡せる。
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr string
	DBDSN      string
	// tenant の受け口で受け付けるトークン（呼び出し元ごと。design.md 5 章）。
	// 少なくとも 1 つは必須。設定しなかった呼び出し元からの要求は 401 になる。
	ProvisionerAPIToken string
	UserPortalAPIToken  string
	AdminPortalAPIToken string
	// tenant が notifier を呼ぶときに付けるトークン。受け口では使わない。NOTIFIER_URL があるときだけ必須
	InternalAPIToken    string
	NotifierURL         string
	BaseDomain          string
	PublicScheme        string
	PublicPort          string
	PluginCatalogFile   string
	MaxInstancesPerUser int
	MaxTotalInstances   int // 0 は無制限
	MaxRunningJobs      int // 同時に running にできるジョブの数（全ワーカーの合計。1 以上）
	InstanceTTLDays     int // 有効期限の日数（最初の構築の完了から）
	ExtendDays          int // 1 回の延長で延びる日数
	ExtendWindowDays    int // 所有者が延長できるのは残りがこの日数以下のとき
	ExpiryCheckInterval time.Duration
	JobLogRetentionDays int    // ジョブが終わってからログを残す日数（片付けは EXPIRY_CHECK_INTERVAL ごと）
	UserPortalURL       string // 期限の通知メールに載せるポータルの URL（省略可）
	AdminNotifyEmail    string
	AdminPortalURL      string
	// RestartCooldown は、利用者の再起動を同じインスタンスで受け付ける最短の間隔（RESTART_COOLDOWN_SECONDS。既定 300 秒、0 で制限なし。管理者には掛けない）
	RestartCooldown time.Duration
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
		DBDSN:               required("DB_DSN"),
		ProvisionerAPIToken: get("PROVISIONER_API_TOKEN"),
		UserPortalAPIToken:  get("USER_PORTAL_API_TOKEN"),
		AdminPortalAPIToken: get("ADMIN_PORTAL_API_TOKEN"),
		InternalAPIToken:    get("INTERNAL_API_TOKEN"),
		NotifierURL:         strings.TrimRight(get("NOTIFIER_URL"), "/"),
		BaseDomain:          strings.ToLower(strings.Trim(required("BASE_DOMAIN"), ".")),
		PublicScheme:        strings.ToLower(get("PUBLIC_SCHEME")),
		PublicPort:          get("PUBLIC_PORT"),
		PluginCatalogFile:   required("PLUGIN_CATALOG_FILE"),
		AdminNotifyEmail:    strings.ToLower(strings.TrimSpace(get("ADMIN_NOTIFY_EMAIL"))),
		AdminPortalURL:      strings.TrimRight(get("ADMIN_PORTAL_URL"), "/"),
	}
	if c.PublicScheme == "" {
		c.PublicScheme = "https"
	}
	if c.PublicScheme != "http" && c.PublicScheme != "https" {
		errs = append(errs, fmt.Errorf("PUBLIC_SCHEME は http か https です: %q", c.PublicScheme))
	}
	if c.PublicPort != "" {
		if n, err := strconv.Atoi(c.PublicPort); err != nil || n < 1 || n > 65535 {
			errs = append(errs, fmt.Errorf("PUBLIC_PORT が不正です: %q", c.PublicPort))
		}
	}
	if c.ProvisionerAPIToken == "" && c.UserPortalAPIToken == "" && c.AdminPortalAPIToken == "" {
		errs = append(errs, errors.New("PROVISIONER_API_TOKEN、USER_PORTAL_API_TOKEN、ADMIN_PORTAL_API_TOKEN のどれも設定されていません"))
	}
	if c.NotifierURL != "" && c.InternalAPIToken == "" {
		errs = append(errs, errors.New("NOTIFIER_URL があるときは INTERNAL_API_TOKEN が必要です"))
	}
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
	c.MaxInstancesPerUser = nonNegative("MAX_INSTANCES_PER_USER", 3)
	c.RestartCooldown = time.Duration(nonNegative("RESTART_COOLDOWN_SECONDS", 300)) * time.Second
	c.MaxTotalInstances = nonNegative("MAX_TOTAL_INSTANCES", 0)
	positive := func(name string, def int) int {
		n := nonNegative(name, def)
		if n < 1 {
			errs = append(errs, fmt.Errorf("%s は 1 以上にしてください", name))
		}
		return n
	}
	c.MaxRunningJobs = positive("MAX_RUNNING_JOBS", 1)
	c.InstanceTTLDays = positive("INSTANCE_TTL_DAYS", 60)
	c.ExtendDays = positive("EXTEND_DAYS", 30)
	c.ExtendWindowDays = positive("EXTEND_WINDOW_DAYS", 10)
	c.JobLogRetentionDays = positive("JOB_LOG_RETENTION_DAYS", 30)
	if c.ExtendWindowDays >= c.InstanceTTLDays {
		errs = append(errs, errors.New("EXTEND_WINDOW_DAYS は INSTANCE_TTL_DAYS より小さくしてください"))
	}
	c.ExpiryCheckInterval = 5 * time.Minute
	if v := get("EXPIRY_CHECK_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			errs = append(errs, fmt.Errorf("EXPIRY_CHECK_INTERVAL が不正です（例 5m）: %q", v))
		} else {
			c.ExpiryCheckInterval = d
		}
	}
	c.UserPortalURL = strings.TrimRight(get("USER_PORTAL_URL"), "/")
	return c, errors.Join(errs...)
}

// SharedTokens は、受け口のトークンのうち同じ値が設定されている組を返す（起動時の警告に使う）。
// 同じ値のトークンには両方の権限が付くので、呼び出し元ごとの経路の制限が効かない。
func (c Config) SharedTokens() []string {
	named := []struct{ name, v string }{
		{"PROVISIONER_API_TOKEN", c.ProvisionerAPIToken},
		{"USER_PORTAL_API_TOKEN", c.UserPortalAPIToken},
		{"ADMIN_PORTAL_API_TOKEN", c.AdminPortalAPIToken},
	}
	var out []string
	for i := range named {
		for j := i + 1; j < len(named); j++ {
			if named[i].v != "" && named[i].v == named[j].v {
				out = append(out, named[i].name+"="+named[j].name)
			}
		}
	}
	return out
}
