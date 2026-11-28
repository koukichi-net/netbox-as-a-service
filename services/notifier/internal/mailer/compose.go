// Package mailer はメールを組み立て（RFC 5322 / 2045 / 2047）、SMTP で送る。
package mailer

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
)

type Message struct {
	From      *mail.Address
	To        string
	Subject   string
	Text      string
	HTML      string
	MessageID string // 山かっこを含まない "local@domain"
	Date      time.Time
	// Template はテンプレート名。X-NaaS-Template ヘッダーに入れ、受け手側（試験や運用）で種類を見分けられるようにする
	Template string
}

// ErrHeaderInjection はヘッダーに入れる値に改行などが含まれていたことを表す。
var ErrHeaderInjection = errors.New("ヘッダーに入れる値に改行や制御文字が含まれています")

const lineLen = 76

// Bytes は multipart/alternative（text/plain と text/html）のメールを CRLF 改行で組み立てる。
func (m *Message) Bytes() ([]byte, error) {
	if m.From == nil || m.To == "" || m.MessageID == "" {
		return nil, errors.New("From、To、Message-ID は必須です")
	}
	for _, v := range []string{m.From.Name, m.From.Address, m.To, m.Subject, m.MessageID, m.Template} {
		if validate.HasUnsafe(v) {
			return nil, ErrHeaderInjection
		}
	}
	if _, err := mail.ParseAddress(m.To); err != nil {
		return nil, fmt.Errorf("宛先が不正です: %w", err)
	}
	date := m.Date
	if date.IsZero() {
		date = time.Now()
	}
	boundary, err := newBoundary()
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	header(&b, "Date", date.UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"))
	header(&b, "From", FormatAddress(m.From))
	header(&b, "To", m.To)
	b.WriteString("Subject: " + EncodeHeaderText(m.Subject, len("Subject: ")) + "\r\n")
	header(&b, "Message-ID", "<"+m.MessageID+">")
	header(&b, "MIME-Version", "1.0")
	// 自動送信であることを示し、自動応答を返させない（RFC 3834）
	header(&b, "Auto-Submitted", "auto-generated")
	if m.Template != "" {
		header(&b, "X-NaaS-Template", m.Template)
	}
	// 78 文字を超えないよう、パラメーターの前で折り返す
	header(&b, "Content-Type", "multipart/alternative;\r\n boundary=\""+boundary+"\"")
	b.WriteString("\r\n")
	b.WriteString("This is a multi-part message in MIME format.\r\n")

	part(&b, boundary, "text/plain; charset=UTF-8", m.Text)
	part(&b, boundary, "text/html; charset=UTF-8", m.HTML)
	b.WriteString("\r\n--" + boundary + "--\r\n")
	return b.Bytes(), nil
}

func header(b *bytes.Buffer, name, value string) {
	b.WriteString(name + ": " + value + "\r\n")
}

func part(b *bytes.Buffer, boundary, ctype, body string) {
	b.WriteString("\r\n--" + boundary + "\r\n")
	b.WriteString("Content-Type: " + ctype + "\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	// 本文の改行も CRLF にそろえてから符号化する（text/* の正規形）
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\n", "\r\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > lineLen {
		b.WriteString(enc[:lineLen] + "\r\n")
		enc = enc[lineLen:]
	}
	if enc != "" {
		b.WriteString(enc + "\r\n")
	}
}

func newBoundary() (string, error) {
	var r [15]byte
	if _, err := rand.Read(r[:]); err != nil {
		return "", err
	}
	// "=_" は base64 にも quoted-printable にも現れないので本文と衝突しない
	return "=_naas_" + hex.EncodeToString(r[:]), nil
}

func isPlainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// atext は RFC 5322 の atom に使える文字（空白を含め、phrase としてそのまま書ける文字）。
func isPhraseSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte(" !#$%&'*+-/=?^_`{|}~", c) >= 0:
		default:
			return false
		}
	}
	return !strings.HasPrefix(s, " ") && !strings.HasSuffix(s, " ")
}

// FormatAddress は表示名を必要に応じて RFC 2047 で符号化してアドレスを書く。
func FormatAddress(a *mail.Address) string {
	if a.Name == "" {
		return a.Address
	}
	var name string
	switch {
	case isPhraseSafe(a.Name):
		name = a.Name
	case isPlainASCII(a.Name):
		name = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(a.Name) + `"`
	default:
		name = EncodeHeaderText(a.Name, len("From: "))
	}
	return name + " <" + a.Address + ">"
}

// EncodeHeaderText は非 ASCII を含む値を RFC 2047 の B 符号化で書く。
// 1 つの encoded-word は 75 文字以内、1 行は 76 文字以内に収め、行をまたぐときは CRLF + 空白で折り返す。
// prefix は同じ行の手前にある文字数（"Subject: " など）。
func EncodeHeaderText(s string, prefix int) string {
	if isPlainASCII(s) && prefix+len(s) <= 78 {
		return s
	}
	const head, tail = "=?UTF-8?B?", "?="
	// 1 行目は prefix の分だけ短くする。base64 は 3 バイトで 4 文字。
	maxBytes := func(avail int) int {
		n := (avail - len(head) - len(tail)) / 4 * 3
		if n < 3 {
			n = 3
		}
		return n
	}
	var words []string
	avail := 76 - prefix
	for len(s) > 0 {
		limit := maxBytes(avail)
		n := 0
		for n < len(s) {
			_, size := utf8.DecodeRuneInString(s[n:])
			if n+size > limit {
				break
			}
			n += size
		}
		if n == 0 { // 念のため（1 文字が上限を超えることはない）
			_, n = utf8.DecodeRuneInString(s)
		}
		words = append(words, head+base64.StdEncoding.EncodeToString([]byte(s[:n]))+tail)
		s = s[n:]
		avail = 76 - 1 // 継続行は先頭の空白 1 文字
	}
	return strings.Join(words, "\r\n ")
}
