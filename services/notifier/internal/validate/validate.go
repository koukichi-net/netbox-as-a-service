// Package validate は API とテンプレートの両方で使う入力の検査をまとめる。
package validate

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// UnsafeRune は、ヘッダーへの注入や表示の崩れにつながる文字（制御文字と Unicode の行区切り・段落区切り）かどうかを返す。
// unicode.IsControl は C0、DEL、C1（U+0085 を含む）を含む。
func UnsafeRune(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// HasUnsafe は s に UnsafeRune の文字が含まれるかを返す。
func HasUnsafe(s string) bool {
	return strings.IndexFunc(s, UnsafeRune) >= 0
}

// Recipient はメールアドレスを 1 つだけ受け付け、小文字にそろえて返す。2 つ目の戻り値は誤りの説明（正しければ空）。
// 表示名付きの書き方や複数の宛先、改行は受け付けない（ヘッダーへの注入を防ぐ）。
func Recipient(v string) (string, string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", "必須です"
	}
	if len(v) > 254 {
		return "", "長すぎます"
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x21 || c > 0x7e {
			return "", "使えない文字（空白、改行、ASCII 以外）が含まれています"
		}
	}
	if strings.ContainsAny(v, "<>,;:\"()[]\\") {
		return "", "メールアドレスを 1 つだけ指定してください"
	}
	a, err := mail.ParseAddress(v)
	if err != nil || a.Name != "" || a.Address != v {
		return "", "メールアドレスの形式ではありません"
	}
	at := strings.LastIndexByte(v, '@')
	local, domain := v[:at], v[at+1:]
	if len(local) > 64 || !validDomain(domain, true) {
		return "", "メールアドレスの形式ではありません"
	}
	return strings.ToLower(v), ""
}

// validDomain はホスト名の形を確かめる。needDot が true ならラベルが 2 つ以上あることも求める。
func validDomain(d string, needDot bool) bool {
	if d == "" || len(d) > 253 || (needDot && !strings.Contains(d, ".")) {
		return false
	}
	for _, label := range strings.Split(d, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// HostPattern は ALLOWED_URL_HOSTS の 1 項目。
type HostPattern struct {
	Host     string // 小文字。Wildcard のときは "*." を除いた残り（例 naas.iikanzi.com）
	Wildcard bool   // "*.example.com"：ラベル 1 つ分のサブドメインに合う（example.com 自身には合わない）
	Port     string // 空なら、URL のスキームの既定のポート（http は 80、https は 443）だけに合う
}

// URLPolicy は data の URL に許すホストとスキーム。
type URLPolicy struct {
	Hosts        []HostPattern
	RequireHTTPS bool
}

// ParseHostPatterns はカンマ区切りの一覧（例 "naas.iikanzi.com,naas.iikanzi.com:8443,*.naas.iikanzi.com"）を読む。
func ParseHostPatterns(v string) ([]HostPattern, error) {
	var out []HostPattern
	for _, item := range strings.Split(v, ",") {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		p, err := parseHostPattern(item)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", item, err)
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, errors.New("ホストが 1 つもありません")
	}
	return out, nil
}

func parseHostPattern(item string) (HostPattern, error) {
	if strings.ContainsAny(item, "/[]@?#") || strings.Contains(item, "://") {
		return HostPattern{}, errors.New("ホスト名か「ホスト名:ポート」で指定してください（スキームやパス、IPv6 は書けません）")
	}
	var p HostPattern
	host := item
	if i := strings.LastIndexByte(item, ':'); i >= 0 {
		host, p.Port = item[:i], item[i+1:]
		n, err := strconv.Atoi(p.Port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p.Port {
			return HostPattern{}, errors.New("ポートが不正です")
		}
	}
	if rest, ok := strings.CutPrefix(host, "*."); ok {
		p.Wildcard, host = true, rest
		// "*.com" のような広すぎる指定を避けるため、残りにはラベルが 2 つ以上あることを求める
		if !validDomain(host, true) {
			return HostPattern{}, errors.New("ワイルドカードの後ろには 2 つ以上のラベルのドメインが必要です")
		}
	} else if strings.Contains(host, "*") || !(validDomain(host, false) || net.ParseIP(host).To4() != nil) {
		return HostPattern{}, errors.New("ホスト名が不正です（ワイルドカードは先頭の「*.」だけ）")
	}
	p.Host = host
	return p, nil
}

func defaultPort(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

func (p HostPattern) match(host, port, scheme string) bool {
	want := p.Port
	if want == "" {
		want = defaultPort(scheme)
	}
	if port == "" {
		port = defaultPort(scheme)
	}
	if port != want {
		return false
	}
	if !p.Wildcard {
		return host == p.Host
	}
	label, ok := strings.CutSuffix(host, "."+p.Host)
	return ok && label != "" && !strings.Contains(label, ".")
}

// Check は URL を検査し、誤りの説明を返す（正しければ空）。
// p が nil のときは、どのホストも許さない（設定漏れで何でも通ることを避ける）。
func (p *URLPolicy) Check(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" ||
		strings.ContainsAny(raw, " <>\"\\") {
		return "http か https の URL を指定してください"
	}
	if u.User != nil {
		return "URL にユーザー名やパスワードを含められません"
	}
	if p == nil {
		return "許可されていないホストです"
	}
	if p.RequireHTTPS && u.Scheme != "https" {
		return "https の URL を指定してください"
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	for _, hp := range p.Hosts {
		if hp.match(host, port, u.Scheme) {
			return ""
		}
	}
	return "許可されていないホストです"
}
