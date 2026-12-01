package mailer

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"regexp"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/telemetry"
)

type SMTPConfig struct {
	Host     string
	Port     int
	TLS      string // may: 相手が STARTTLS に対応していれば使う（証明書は検証しない） / verify: STARTTLS 必須で証明書も検証 / none
	HeloName string
	Timeout  time.Duration
}

// PermanentError は再送しても結果が変わらない失敗（宛先の誤りなど）。
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

func IsPermanent(err error) bool {
	var p *PermanentError
	return errors.As(err, &p)
}

// Send は 1 通を 1 宛先に送る。
func Send(ctx context.Context, cfg SMTPConfig, from, to string, msg []byte) (err error) {
	// SMTP の送信を子の span にする（宛先や本文は載せない）
	ctx, span := telemetry.StartClientSpan(ctx, "smtp send", attribute.String("peer.service", "smtp"))
	defer func() { telemetry.End(span, err) }()
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{}
	// 名前の解決と TCP の接続を span にする（宛先のホスト名やアドレスは載せない）
	_, dspan := telemetry.StartSpan(ctx, "smtp.connect")
	conn, err := d.DialContext(ctx, "tcp", addr)
	telemetry.End(dspan, err)
	if err != nil {
		return fmt.Errorf("SMTP に接続できません: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()
		return classify("接続", err)
	}
	defer c.Close()
	if err := c.Hello(cfg.HeloName); err != nil {
		return classify("EHLO", err)
	}
	if cfg.TLS != "none" {
		if ok, _ := c.Extension("STARTTLS"); ok {
			tc := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
			if cfg.TLS == "may" {
				// 内部網の中継先は自己署名の証明書が普通なので、Postfix の "may" と同じく検証しない
				tc.InsecureSkipVerify = true
			}
			// TLS の握手（鍵の交換と、verify なら証明書の検証）を span にする
			_, tspan := telemetry.StartSpan(ctx, "smtp.starttls", attribute.String("smtp.tls_mode", cfg.TLS))
			err := c.StartTLS(tc)
			telemetry.End(tspan, err)
			if err != nil {
				return classify("STARTTLS", err)
			}
		} else if cfg.TLS == "verify" {
			return errors.New("SMTP サーバーが STARTTLS に対応していません")
		}
	}
	if err := c.Mail(from); err != nil {
		return classify("MAIL FROM", err)
	}
	if err := c.Rcpt(to); err != nil {
		return classify("RCPT TO", err)
	}
	w, err := c.Data()
	if err != nil {
		return classify("DATA", err)
	}
	if _, err := w.Write(msg); err != nil {
		return classify("DATA", err)
	}
	if err := w.Close(); err != nil {
		return classify("DATA", err)
	}
	// QUIT の失敗は送信の成否に関係しない
	_ = c.Quit()
	return nil
}

// classify は SMTP の応答を、恒久的な失敗（PermanentError）か一時的な失敗かに分ける。
//
// 中継先は自前の mailserver なので、5xx でも設定の誤り（RELAY_NETWORKS の漏れなど）で起きることが多い。
// そのため、恒久的な失敗とみなすのは、RCPT TO と DATA で、メッセージや宛先そのものが原因の 5xx だけにする。
//   - 接続・EHLO・STARTTLS・MAIL FROM の段階の 5xx は、中継先の状態や設定によるものとして再送する
//   - 拡張ステータス 5.7.x（ポリシーによる拒否。Relay access denied など）と 5.4.x（経路の問題）は再送する
//   - RCPT TO / DATA のそれ以外の 5xx（5.1.x の宛先の誤り、5.6.x の内容の誤りなど。拡張ステータスがないものを含む）は恒久的
func classify(stage string, err error) error {
	wrapped := fmt.Errorf("%s: %w", stage, err)
	var te *textproto.Error
	if !errors.As(err, &te) || te.Code < 500 || te.Code >= 600 {
		return wrapped
	}
	if stage != "RCPT TO" && stage != "DATA" {
		return wrapped
	}
	if subj, _, ok := enhancedStatus(te.Msg); ok && (subj == 7 || subj == 4) {
		return wrapped
	}
	return &PermanentError{Err: wrapped}
}

// enhancedStatus は応答の文の先頭にある拡張ステータス（RFC 3463、例 "5.7.1"）の subject と detail を返す。
func enhancedStatus(msg string) (subject, detail int, ok bool) {
	m := enhancedRe.FindStringSubmatch(msg)
	if m == nil {
		return 0, 0, false
	}
	subject, _ = strconv.Atoi(m[1])
	detail, _ = strconv.Atoi(m[2])
	return subject, detail, true
}

var enhancedRe = regexp.MustCompile(`^5\.(\d{1,3})\.(\d{1,3})(?:\s|$)`)
