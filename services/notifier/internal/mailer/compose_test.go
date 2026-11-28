package mailer

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func sample() *Message {
	return &Message{
		From:      &mail.Address{Name: "NetBox as a Service", Address: "naas-admin@iikanzi.com"},
		To:        "taro@example.com",
		Subject:   "NetBox の準備ができました（lab-01）。初期パスワードとログインの方法をお知らせします",
		Text:      "山田 太郎 様\n\n本文です。\n.\n先頭がドットの行\n" + strings.Repeat("長い行", 100) + "\n",
		HTML:      "<!DOCTYPE html>\n<html><body><p>山田 太郎 様</p></body></html>\n",
		MessageID: "01jabcdefghjkmnpqrstvwxyz0@iikanzi.com",
		Date:      time.Date(2026, 11, 28, 3, 4, 5, 0, time.UTC),
		Template:  "instance_ready",
	}
}

func TestComposeRoundTrip(t *testing.T) {
	m := sample()
	raw, err := m.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	checkLines(t, raw)

	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	h := msg.Header
	dec := new(mime.WordDecoder)
	subj, err := dec.DecodeHeader(h.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	if subj != m.Subject {
		t.Fatalf("件名が戻らない: %q", subj)
	}
	from, err := mail.ParseAddress(h.Get("From"))
	if err != nil || from.Name != "NetBox as a Service" || from.Address != "naas-admin@iikanzi.com" {
		t.Fatalf("From が不正: %v %v", from, err)
	}
	if h.Get("To") != "taro@example.com" {
		t.Fatalf("To: %q", h.Get("To"))
	}
	if h.Get("X-NaaS-Template") != "instance_ready" {
		t.Fatalf("X-NaaS-Template: %q", h.Get("X-NaaS-Template"))
	}
	if d, err := h.Date(); err != nil || !d.Equal(m.Date) {
		t.Fatalf("Date: %v %v", d, err)
	}
	if h.Get("Message-ID") != "<01jabcdefghjkmnpqrstvwxyz0@iikanzi.com>" {
		t.Fatalf("Message-ID: %q", h.Get("Message-ID"))
	}
	if h.Get("MIME-Version") != "1.0" {
		t.Fatal("MIME-Version がない")
	}
	if h.Get("Reply-To") != "" {
		t.Fatal("指定していない Reply-To がある")
	}
	mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || mt != "multipart/alternative" {
		t.Fatalf("Content-Type: %q %v", h.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	want := []struct{ ctype, body string }{
		{"text/plain", m.Text},
		{"text/html", m.HTML},
	}
	for i, w := range want {
		p, err := mr.NextRawPart()
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		ct, cp, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if ct != w.ctype || strings.ToUpper(cp["charset"]) != "UTF-8" {
			t.Fatalf("part %d の Content-Type: %q", i, p.Header.Get("Content-Type"))
		}
		if p.Header.Get("Content-Transfer-Encoding") != "base64" {
			t.Fatalf("part %d の符号化: %q", i, p.Header.Get("Content-Transfer-Encoding"))
		}
		b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != strings.ReplaceAll(w.body, "\n", "\r\n") {
			t.Fatalf("part %d の本文が戻らない: %q", i, b)
		}
	}
	if _, err := mr.NextRawPart(); !errors.Is(err, io.EOF) {
		t.Fatalf("part は 2 つのはず: %v", err)
	}
}

// checkLines は、すべての行が CRLF で終わり 78 文字以内であることを確かめる。
func checkLines(t *testing.T, raw []byte) {
	t.Helper()
	if !bytes.HasSuffix(raw, []byte("\r\n")) {
		t.Fatal("最後が CRLF でない")
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i + 1, data[:i+1], nil
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	n := 0
	for sc.Scan() {
		line := sc.Bytes()
		n++
		if !bytes.HasSuffix(line, []byte("\r\n")) {
			t.Fatalf("%d 行目が CRLF で終わらない: %q", n, line)
		}
		body := line[:len(line)-2]
		if bytes.ContainsAny(body, "\r\n") {
			t.Fatalf("%d 行目に裸の CR か LF がある: %q", n, line)
		}
		if len(body) > 78 {
			t.Fatalf("%d 行目が長すぎる（%d 文字）: %q", n, len(body), body)
		}
		for _, c := range body {
			if c > 0x7e {
				t.Fatalf("%d 行目に 8 ビット文字がある", n)
			}
		}
	}
}

func TestEncodeHeaderText(t *testing.T) {
	dec := new(mime.WordDecoder)
	for _, s := range []string{
		"短い件名",
		"Hello",
		strings.Repeat("日本語の長い件名", 20),
		"絵🙂文字と ASCII mixed テキスト" + strings.Repeat("あ", 50),
	} {
		enc := EncodeHeaderText(s, len("Subject: "))
		lines := strings.Split("Subject: "+enc, "\r\n")
		for i, l := range lines {
			if len(l) > 76 {
				t.Errorf("%d 行目が 76 文字を超える: %q", i, l)
			}
			if i > 0 && !strings.HasPrefix(l, " ") {
				t.Errorf("継続行が空白で始まらない: %q", l)
			}
		}
		for _, w := range strings.Fields(enc) {
			if len(w) > 75 {
				t.Errorf("encoded-word が 75 文字を超える: %q", w)
			}
		}
		got, err := dec.DecodeHeader(strings.ReplaceAll(enc, "\r\n", ""))
		if err != nil || got != s {
			t.Errorf("戻らない: %q -> %q (%v)", s, got, err)
		}
	}
}

func TestFormatAddress(t *testing.T) {
	cases := []struct {
		in   mail.Address
		want string
	}{
		{mail.Address{Address: "a@example.com"}, "a@example.com"},
		{mail.Address{Name: "NetBox as a Service", Address: "a@example.com"}, "NetBox as a Service <a@example.com>"},
		{mail.Address{Name: "NaaS (dev)", Address: "a@example.com"}, `"NaaS (dev)" <a@example.com>`},
	}
	for _, c := range cases {
		if got := FormatAddress(&c.in); got != c.want {
			t.Errorf("%v: %q", c.in, got)
		}
	}
	// 日本語の表示名は RFC 2047 で符号化され、読み戻せる
	a := &mail.Address{Name: "ネットボックス運用チーム", Address: "naas-admin@iikanzi.com"}
	got := FormatAddress(a)
	if !strings.Contains(got, "=?UTF-8?B?") {
		t.Fatalf("符号化されていない: %q", got)
	}
	back, err := mail.ParseAddress(strings.ReplaceAll(got, "\r\n", ""))
	if err != nil || back.Name != a.Name || back.Address != a.Address {
		t.Fatalf("読み戻せない: %v %v", back, err)
	}
}

func TestHeaderInjectionRejected(t *testing.T) {
	for name, mutate := range map[string]func(*Message){
		"To":         func(m *Message) { m.To = "a@example.com\r\nBcc: victim@example.net" },
		"To の LF":    func(m *Message) { m.To = "a@example.com\nBcc: victim@example.net" },
		"Subject":    func(m *Message) { m.Subject = "件名\r\nBcc: victim@example.net" },
		"From の表示名":  func(m *Message) { m.From = &mail.Address{Name: "x\r\nBcc: v@example.net", Address: "a@example.com"} },
		"Message-ID": func(m *Message) { m.MessageID = "x@y\r\nX: y" },
	} {
		t.Run(name, func(t *testing.T) {
			m := sample()
			mutate(m)
			if _, err := m.Bytes(); !errors.Is(err, ErrHeaderInjection) {
				t.Fatalf("拒否されていない: %v", err)
			}
		})
	}
}

func TestBoundaryIsUnique(t *testing.T) {
	a, _ := newBoundary()
	b, _ := newBoundary()
	if a == b || !strings.HasPrefix(a, "=_") || len(a) > 70 {
		t.Fatalf("boundary: %q %q", a, b)
	}
}
