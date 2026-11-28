// Package validate は入力値の検査を行う。
package validate

import (
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MinPasswordLen    = 12
	MaxPasswordLen    = 256
	MaxEmailLen       = 254
	MaxDisplayNameLen = 100
)

// Errors はフィールド名からエラーメッセージへの対応。
type Errors map[string]string

// Add はフィールドにまだエラーがなければ追加する。
func (e Errors) Add(field, msg string) {
	if _, ok := e[field]; !ok {
		e[field] = msg
	}
}

// NormalizeEmail は前後の空白を除き、小文字にそろえる。
func NormalizeEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// Email は正規化済みのメールアドレスを検査する。問題がなければ空文字を返す。
func Email(s string) string {
	if s == "" {
		return "メールアドレスを入力してください"
	}
	if len(s) > MaxEmailLen {
		return "メールアドレスが長すぎます"
	}
	a, err := mail.ParseAddress(s)
	// 「名前 <addr>」の形や、コメント付きの形は受け付けない
	if err != nil || a.Address != s || a.Name != "" {
		return "メールアドレスの形式が正しくありません"
	}
	at := strings.LastIndexByte(s, '@')
	local, domain := s[:at], s[at+1:]
	if local == "" || len(local) > 64 || strings.HasPrefix(local, "\"") {
		return "メールアドレスの形式が正しくありません"
	}
	// ドメインは少なくとも 1 つのドットを含み、IP リテラルは受け付けない
	if !strings.Contains(domain, ".") || strings.HasPrefix(domain, "[") ||
		strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") || strings.Contains(domain, "..") {
		return "メールアドレスの形式が正しくありません"
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "メールアドレスの形式が正しくありません"
		}
	}
	return ""
}

// Password はパスワードを検査する。問題がなければ空文字を返す。
func Password(s string) string {
	if !utf8.ValidString(s) {
		return "パスワードに使えない文字が含まれています"
	}
	n := utf8.RuneCountInString(s)
	if n < MinPasswordLen {
		return "パスワードは 12 文字以上にしてください"
	}
	if n > MaxPasswordLen {
		return "パスワードは 256 文字以下にしてください"
	}
	return ""
}

// NormalizeDisplayName は前後の空白を除く。
func NormalizeDisplayName(s string) string {
	return strings.TrimSpace(s)
}

// DisplayName は正規化済みの表示名を検査する。問題がなければ空文字を返す。
func DisplayName(s string) string {
	if s == "" {
		return "表示名を入力してください"
	}
	if !utf8.ValidString(s) {
		return "表示名に使えない文字が含まれています"
	}
	if utf8.RuneCountInString(s) > MaxDisplayNameLen {
		return "表示名は 100 文字以下にしてください"
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "表示名に制御文字は使えません"
		}
	}
	return ""
}
