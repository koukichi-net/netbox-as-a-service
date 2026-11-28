package mailer

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeSMTP は最低限の SMTP サーバー。rcptCode で RCPT TO への応答を決める。
func fakeSMTP(t *testing.T, rcptCode int, got chan<- string) (string, int) {
	return fakeSMTPWith(t, map[string]string{"RCPT": strconv.Itoa(rcptCode) + " rcpt"}, got)
}

// fakeSMTPWith は段階ごと（greeting、EHLO、MAIL、RCPT、DATA、END（本文の終わり））の応答を差し替えられる SMTP サーバー。
func fakeSMTPWith(t *testing.T, resp map[string]string, got chan<- string) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				w := func(s string) { c.Write([]byte(s + "\r\n")) }
				or := func(stage, def string) string {
					if v, ok := resp[stage]; ok {
						return v
					}
					return def
				}
				w(or("greeting", "220 fake ESMTP"))
				var data strings.Builder
				inData := false
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if inData {
						if line == ".\r\n" {
							inData = false
							got <- data.String()
							w(or("END", "250 ok"))
							continue
						}
						data.WriteString(line)
						continue
					}
					cmd := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(cmd, "EHLO"):
						if v, ok := resp["EHLO"]; ok {
							w(v)
							continue
						}
						w("250-fake")
						w("250 8BITMIME")
					case strings.HasPrefix(cmd, "HELO"):
						w(or("EHLO", "250 fake"))
					case strings.HasPrefix(cmd, "MAIL FROM:"):
						got <- "MAIL " + strings.TrimSpace(line[10:])
						w(or("MAIL", "250 ok"))
					case strings.HasPrefix(cmd, "RCPT TO:"):
						w(or("RCPT", "250 ok"))
					case cmd == "DATA":
						v := or("DATA", "354 go")
						inData = strings.HasPrefix(v, "354")
						w(v)
					case cmd == "QUIT":
						w("221 bye")
						return
					default:
						w("250 ok")
					}
				}
			}(c)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func TestSendDelivers(t *testing.T) {
	got := make(chan string, 4)
	host, port := fakeSMTP(t, 250, got)
	cfg := SMTPConfig{Host: host, Port: port, TLS: "may", HeloName: "test", Timeout: 5 * time.Second}
	if err := Send(context.Background(), cfg, "bounce@naas.iikanzi.com", "a@example.com", []byte("Subject: x\r\n\r\nbody\r\n.dot\r\n")); err != nil {
		t.Fatal(err)
	}
	if m := <-got; !strings.Contains(m, "<bounce@naas.iikanzi.com>") {
		t.Fatalf("MAIL FROM: %q", m)
	}
	if d := <-got; !strings.Contains(d, "\r\n..dot\r\n") {
		t.Fatalf("ドットの重ね書きがない: %q", d)
	}
}

func TestSendPermanentAndTransient(t *testing.T) {
	got := make(chan string, 4)
	host, port := fakeSMTP(t, 550, got)
	cfg := SMTPConfig{Host: host, Port: port, TLS: "may", HeloName: "test", Timeout: 5 * time.Second}
	err := Send(context.Background(), cfg, "a@example.com", "b@example.com", []byte("x\r\n"))
	if !IsPermanent(err) {
		t.Fatalf("550 は恒久的な失敗: %v", err)
	}
	host, port = fakeSMTP(t, 451, got)
	cfg.Host, cfg.Port = host, port
	err = Send(context.Background(), cfg, "a@example.com", "b@example.com", []byte("x\r\n"))
	if err == nil || IsPermanent(err) {
		t.Fatalf("451 は一時的な失敗: %v", err)
	}
	// 待ち受けのないポート
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	p := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg.Port = p
	err = Send(context.Background(), cfg, "a@example.com", "b@example.com", []byte("x\r\n"))
	if err == nil || IsPermanent(err) {
		t.Fatalf("接続できないのは一時的な失敗: %v", err)
	}
}

func TestSendVerifyRequiresTLS(t *testing.T) {
	got := make(chan string, 4)
	host, port := fakeSMTP(t, 250, got)
	cfg := SMTPConfig{Host: host, Port: port, TLS: "verify", HeloName: "test", Timeout: 5 * time.Second}
	if err := Send(context.Background(), cfg, "a@example.com", "b@example.com", []byte("x\r\n")); err == nil {
		t.Fatal("STARTTLS のない相手には送らない")
	}
}

// 中継先の 5xx のうち、恒久的な失敗として扱うのは宛先や内容が原因のものだけ。
func TestSendClassify5xx(t *testing.T) {
	cases := []struct {
		name      string
		resp      map[string]string
		permanent bool
	}{
		{"RCPT 5.1.1（宛先がない）", map[string]string{"RCPT": "550 5.1.1 <b@example.com>: Recipient address rejected: User unknown"}, true},
		{"RCPT 5.1.3（宛先の形式）", map[string]string{"RCPT": "501 5.1.3 Bad recipient address syntax"}, true},
		{"RCPT 拡張ステータスなし", map[string]string{"RCPT": "550 no such user"}, true},
		{"RCPT 5.7.1（中継の拒否）", map[string]string{"RCPT": "554 5.7.1 <b@example.com>: Relay access denied"}, false},
		{"RCPT 5.4.4（経路）", map[string]string{"RCPT": "554 5.4.4 unable to route"}, false},
		{"DATA の後 5.6.0（内容）", map[string]string{"END": "554 5.6.0 message content rejected"}, true},
		{"DATA の後 5.7.1（ポリシー）", map[string]string{"END": "550 5.7.1 rejected by policy"}, false},
		{"DATA コマンド 5.7.1", map[string]string{"DATA": "554 5.7.1 no valid recipients"}, false},
		{"MAIL FROM の 5xx", map[string]string{"MAIL": "553 5.1.8 Sender address rejected"}, false},
		{"MAIL FROM の 5.7.1", map[string]string{"MAIL": "550 5.7.1 Client host rejected: Access denied"}, false},
		{"EHLO の 5xx", map[string]string{"EHLO": "550 5.7.1 go away"}, false},
		{"接続時の 554", map[string]string{"greeting": "554 5.3.2 service not available"}, false},
		{"RCPT 4xx", map[string]string{"RCPT": "451 4.3.0 try later"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := make(chan string, 4)
			host, port := fakeSMTPWith(t, c.resp, got)
			cfg := SMTPConfig{Host: host, Port: port, TLS: "may", HeloName: "test", Timeout: 5 * time.Second}
			err := Send(context.Background(), cfg, "a@example.com", "b@example.com", []byte("x\r\n"))
			if err == nil {
				t.Fatal("失敗するはず")
			}
			if IsPermanent(err) != c.permanent {
				t.Fatalf("permanent=%v（期待 %v）: %v", IsPermanent(err), c.permanent, err)
			}
		})
	}
}

func TestEnhancedStatus(t *testing.T) {
	for msg, want := range map[string][2]int{"5.7.1 Relay access denied": {7, 1}, "5.1.10 x": {1, 10}, "5.7.1": {7, 1}} {
		s, d, ok := enhancedStatus(msg)
		if !ok || s != want[0] || d != want[1] {
			t.Errorf("%q: %d %d %v", msg, s, d, ok)
		}
	}
	for _, msg := range []string{"Relay access denied 5.7.1", "4.7.1 later", "5.7.1x", ""} {
		if _, _, ok := enhancedStatus(msg); ok {
			t.Errorf("%q を拡張ステータスと読んだ", msg)
		}
	}
}
