// Package config は環境変数から設定を読む。秘密の値は *_FILE でも渡せる。
package config

import (
	"errors"
	"fmt"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
)

type Config struct {
	ListenAddr       string
	DBDSN            string
	InternalAPIToken string
	// ReadOnlyAPIToken は一覧の取得だけができるトークン（管理者ポータル向け。省略可）
	ReadOnlyAPIToken string

	// URLPolicy は data の URL に許すホスト（ALLOWED_URL_HOSTS）と、https を必須にするか（REQUIRE_HTTPS_URLS）。
	// NaaS と auth のテンプレートに使う
	URLPolicy *validate.URLPolicy
	// HaaSURLPolicy は HaaS のテンプレート（haas_*）に使う（HAAS_ALLOWED_URL_HOSTS。https の要否は URLPolicy と同じ）。
	// 省略すると、HaaS のテンプレートの URL はどれも通らない
	HaaSURLPolicy *validate.URLPolicy

	// Warnings は起動を止めない設定の注意（main がログに出す）
	Warnings []string

	SMTPHost     string
	SMTPPort     int
	SMTPTLS      string // may（既定）/ verify / none
	SMTPHeloName string
	SMTPTimeout  time.Duration

	MailFrom *mail.Address
	// HaaSMailFrom は HaaS のテンプレート（haas_*）のヘッダーの From（HAAS_MAIL_FROM。省略時は DefaultHaaSMailFrom）
	HaaSMailFrom *mail.Address
	// MailEnvelopeFrom は SMTP の MAIL FROM（バウンスの宛先）。省略時は MAIL_FROM のアドレス。HaaS のメールも同じ値を使う
	MailEnvelopeFrom string

	PollInterval   time.Duration
	RetryIntervals []time.Duration

	// FailedDataRetention は failed にした行の data を残す期間（管理者が再送できる期間）
	FailedDataRetention time.Duration
	// MessageRetention は sent / failed の行を残す期間
	MessageRetention time.Duration
}

// DefaultHaaSMailFrom は HAAS_MAIL_FROM が省略されたときの HaaS のメールの差出人。
// DKIM は MAIL_DOMAIN（iikanzi.com）で署名するので、同じドメインのアドレスにする。
const DefaultHaaSMailFrom = "Headscale as a Service <haas-admin@iikanzi.com>"

// ClaimLease はワーカーが取り出した行を、ほかのワーカーが取らないようにしておく時間。
// 送信中に切れると別のワーカーが同じ行を取り直して二重に送るおそれがあるので、SMTP_TIMEOUT はこれより十分短くする。
const ClaimLease = 10 * time.Minute

// leaseMargin は SMTP_TIMEOUT のあとに DB を更新するための余裕。
const leaseMargin = time.Minute

// DefaultRetryIntervals は再送の間隔。6 回まで、間隔を広げながら再送する。
var DefaultRetryIntervals = []time.Duration{
	1 * time.Minute, 5 * time.Minute, 15 * time.Minute,
	1 * time.Hour, 3 * time.Hour, 6 * time.Hour,
}

func Load() (*Config, error) {
	var errs []error
	c := &Config{
		ListenAddr:     env("LISTEN_ADDR", ":8080"),
		SMTPHost:       os.Getenv("SMTP_HOST"),
		SMTPTLS:        env("SMTP_TLS", "may"),
		SMTPHeloName:   os.Getenv("SMTP_HELO_NAME"),
		RetryIntervals: DefaultRetryIntervals,
	}
	var err error
	if c.DBDSN, err = secret("DB_DSN"); err != nil {
		errs = append(errs, err)
	} else if c.DBDSN == "" {
		errs = append(errs, errors.New("DB_DSN が必要です"))
	}
	if c.InternalAPIToken, err = secret("INTERNAL_API_TOKEN"); err != nil {
		errs = append(errs, err)
	} else if c.InternalAPIToken == "" {
		errs = append(errs, errors.New("INTERNAL_API_TOKEN が必要です"))
	}
	if c.SMTPHost == "" {
		errs = append(errs, errors.New("SMTP_HOST が必要です"))
	}
	if c.SMTPPort, err = strconv.Atoi(env("SMTP_PORT", "25")); err != nil || c.SMTPPort <= 0 || c.SMTPPort > 65535 {
		errs = append(errs, errors.New("SMTP_PORT が不正です"))
	}
	switch c.SMTPTLS {
	case "may", "verify", "none":
	default:
		errs = append(errs, errors.New("SMTP_TLS は may / verify / none のどれかです"))
	}
	if c.SMTPHeloName == "" {
		c.SMTPHeloName, _ = os.Hostname()
		if c.SMTPHeloName == "" {
			c.SMTPHeloName = "localhost"
		}
	}
	if c.SMTPTimeout, err = time.ParseDuration(env("SMTP_TIMEOUT", "60s")); err != nil || c.SMTPTimeout <= 0 {
		errs = append(errs, errors.New("SMTP_TIMEOUT が不正です"))
	} else if c.SMTPTimeout > ClaimLease-leaseMargin {
		errs = append(errs, fmt.Errorf("SMTP_TIMEOUT は %s 以下にしてください（送信中に lease（%s）が切れると二重に送るおそれがあります）",
			ClaimLease-leaseMargin, ClaimLease))
	}
	if c.PollInterval, err = time.ParseDuration(env("POLL_INTERVAL", "2s")); err != nil || c.PollInterval <= 0 {
		errs = append(errs, errors.New("POLL_INTERVAL が不正です"))
	}
	if v := os.Getenv("RETRY_INTERVALS"); v != "" {
		c.RetryIntervals, err = ParseIntervals(v)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if c.ReadOnlyAPIToken, err = secret("READONLY_API_TOKEN"); err != nil {
		errs = append(errs, err)
	} else if c.ReadOnlyAPIToken != "" && c.ReadOnlyAPIToken == c.InternalAPIToken {
		errs = append(errs, errors.New("READONLY_API_TOKEN は INTERNAL_API_TOKEN と別の値にしてください"))
	}
	c.URLPolicy = &validate.URLPolicy{}
	if v := os.Getenv("ALLOWED_URL_HOSTS"); strings.TrimSpace(v) == "" {
		errs = append(errs, errors.New("ALLOWED_URL_HOSTS が必要です（例 naas.iikanzi.com,naas.iikanzi.com:8443,*.naas.iikanzi.com）"))
	} else if c.URLPolicy.Hosts, err = validate.ParseHostPatterns(v); err != nil {
		errs = append(errs, fmt.Errorf("ALLOWED_URL_HOSTS: %w", err))
	}
	if c.URLPolicy.RequireHTTPS, err = parseBool(env("REQUIRE_HTTPS_URLS", "false")); err != nil {
		errs = append(errs, errors.New("REQUIRE_HTTPS_URLS は true か false です"))
	}
	// HaaS のホスト（テナントの Headscale など）は NaaS と auth のテンプレートには許さない。製品ごとに別の一覧にする
	c.HaaSURLPolicy = &validate.URLPolicy{RequireHTTPS: c.URLPolicy.RequireHTTPS}
	if v := os.Getenv("HAAS_ALLOWED_URL_HOSTS"); strings.TrimSpace(v) == "" {
		c.Warnings = append(c.Warnings, "HAAS_ALLOWED_URL_HOSTS がないため、HaaS のテンプレートの URL はどれも受け付けません")
	} else if c.HaaSURLPolicy.Hosts, err = validate.ParseHostPatterns(v); err != nil {
		errs = append(errs, fmt.Errorf("HAAS_ALLOWED_URL_HOSTS: %w", err))
	}
	if c.FailedDataRetention, err = ParseDuration(env("FAILED_DATA_RETENTION", "24h")); err != nil || c.FailedDataRetention <= 0 {
		errs = append(errs, errors.New("FAILED_DATA_RETENTION が不正です（例 24h）"))
	}
	if c.MessageRetention, err = ParseDuration(env("MESSAGE_RETENTION", "90d")); err != nil || c.MessageRetention <= 0 {
		errs = append(errs, errors.New("MESSAGE_RETENTION が不正です（例 90d）"))
	}

	if c.MailFrom, err = ParseFrom(os.Getenv("MAIL_FROM")); err != nil {
		errs = append(errs, fmt.Errorf("MAIL_FROM: %w", err))
	}
	if c.HaaSMailFrom, err = ParseFrom(env("HAAS_MAIL_FROM", DefaultHaaSMailFrom)); err != nil {
		errs = append(errs, fmt.Errorf("HAAS_MAIL_FROM: %w", err))
	} else if c.MailFrom != nil && !strings.EqualFold(domainOf(c.MailFrom.Address), domainOf(c.HaaSMailFrom.Address)) {
		// mailserver は MAIL_DOMAIN の鍵で DKIM の署名をする。From のドメインが違うと DMARC で整合しない
		c.Warnings = append(c.Warnings, fmt.Sprintf(
			"HAAS_MAIL_FROM のドメイン（%s）が MAIL_FROM のドメイン（%s）と違います。DKIM の署名ドメインと合わず、届かないおそれがあります",
			domainOf(c.HaaSMailFrom.Address), domainOf(c.MailFrom.Address)))
	}
	if v := os.Getenv("MAIL_ENVELOPE_FROM"); v != "" {
		a, err := ParseFrom(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("MAIL_ENVELOPE_FROM: %w", err))
		} else {
			c.MailEnvelopeFrom = a.Address
		}
	} else if c.MailFrom != nil {
		c.MailEnvelopeFrom = c.MailFrom.Address
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// ParseFrom は「表示名 <addr>」か「addr」を読み、アドレスにドメインがあることを確かめる。
func ParseFrom(v string) (*mail.Address, error) {
	if v == "" {
		return nil, errors.New("値が空です")
	}
	if strings.ContainsAny(v, "\r\n") {
		return nil, errors.New("改行を含められません")
	}
	a, err := mail.ParseAddress(v)
	if err != nil {
		return nil, err
	}
	at := strings.LastIndexByte(a.Address, '@')
	if at <= 0 || at == len(a.Address)-1 {
		return nil, errors.New("アドレスにドメインがありません")
	}
	return a, nil
}

// domainOf はメールアドレスのドメインを返す（ParseFrom を通ったアドレスに使う）。
func domainOf(addr string) string {
	return addr[strings.LastIndexByte(addr, '@')+1:]
}

// ParseIntervals はカンマ区切りの間隔（例 "1m,5m,15m"）を読む。
func ParseIntervals(v string) ([]time.Duration, error) {
	var out []time.Duration
	for _, s := range strings.Split(v, ",") {
		d, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("RETRY_INTERVALS が不正です: %q", s)
		}
		out = append(out, d)
	}
	return out, nil
}

// ParseDuration は time.ParseDuration に加えて、日数の「90d」を受け付ける。
func ParseDuration(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if n, ok := strings.CutSuffix(v, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days < 0 || days > 3650 {
			return 0, fmt.Errorf("日数が不正です: %q", v)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(v)
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no", "":
		return false, nil
	}
	return false, errors.New("真偽値ではありません")
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func secret(name string) (string, error) {
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	path := os.Getenv(name + "_FILE")
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s_FILE を読めません: %w", name, err)
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}
