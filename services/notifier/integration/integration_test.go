//go:build integration

// 結合テスト：実 MySQL 8.4 と Mailpit を使う。make test-integration で動かす。
package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/mailer"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/worker"
)

const (
	token         = "integration-token"
	readOnlyToken = "integration-readonly"
	envelopeFrom  = "bounce@naas.iikanzi.com"
)

var (
	dsn         = env("NT_DB_DSN", "naas_notify:notifypass@tcp(127.0.0.1:18406)/naas_notify")
	mailpitSMTP = env("NT_MAILPIT_SMTP", "127.0.0.1:18425")
	mailpitAPI  = env("NT_MAILPIT_API", "http://127.0.0.1:18480")
	from        = &mail.Address{Name: "NetBox as a Service", Address: "naas-admin@iikanzi.com"}
	haasFrom    = &mail.Address{Name: "Headscale as a Service", Address: "haas-admin@iikanzi.com"}
	urls        = func() *validate.URLPolicy {
		hosts, err := validate.ParseHostPatterns("naas.example.com,naas.example.com:8443,*.naas.example.com,id.example.com")
		if err != nil {
			panic(err)
		}
		return &validate.URLPolicy{Hosts: hosts, RequireHTTPS: true}
	}()
	// HaaS のテンプレートの URL の一覧（HaaS のポータル、テナント、管理者ポータル）
	haasURLs = func() *validate.URLPolicy {
		hosts, err := validate.ParseHostPatterns("haas.example.com,*.haas.example.com,naas.example.com:8443")
		if err != nil {
			panic(err)
		}
		return &validate.URLPolicy{Hosts: hosts, RequireHTTPS: true}
	}()
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func samples() map[string]map[string]any {
	return map[string]map[string]any{
		"verify_email":   {"name": "山田 太郎", "verify_url": "https://naas.example.com/verify?token=abc"},
		"password_reset": {"name": "山田 太郎", "reset_url": "https://naas.example.com/reset?token=def", "brand_name": "iikanzi ID"},
		"account_exists": {"login_url": "https://id.example.com/login", "reset_url": "https://id.example.com/forgot", "brand_name": "iikanzi ID"},
		"passkey_changed": {"name": "山田 太郎", "action": "removed", "passkey_name": "家の iPhone",
			"account_url": "https://id.example.com/account", "brand_name": "iikanzi ID"},
		"request_received":  {"name": "山田 太郎", "netbox_id": "lab-01", "fqdn": "lab-01.naas.example.com"},
		"admin_new_request": {"netbox_id": "lab-01", "requester_email": "taro@example.com", "admin_url": "https://naas.example.com:8443/instances/x"},
		"request_rejected":  {"name": "山田 太郎", "netbox_id": "lab-01", "reason": "用途を教えてください。"},
		"instance_ready": {"name": "山田 太郎", "netbox_id": "lab-01", "url": "https://lab-01.naas.example.com",
			"admin_username": "admin", "admin_password": "Xy7-pQ2r-Lm9s"},
		"instance_deleted": {"name": "山田 太郎", "netbox_id": "lab-01"},
		"instance_expiring": {"name": "山田 太郎", "netbox_id": "lab-01", "url": "https://lab-01.naas.example.com",
			"expires_at": "2027年1月27日", "days_left": 10, "portal_url": "https://naas.example.com/instances/x"},
		"instance_extended": {"name": "山田 太郎", "netbox_id": "lab-01", "expires_at": "2027年2月26日"},
		"instance_expired":  {"name": "山田 太郎", "netbox_id": "lab-01"},

		"haas_request_received":  {"name": "山田 太郎", "headscale_id": "acme-vpn", "fqdn": "acme-vpn.haas.example.com"},
		"haas_admin_new_request": {"headscale_id": "acme-vpn", "requester_email": "taro@example.com", "admin_url": "https://naas.example.com:8443/haas/instances/x"},
		"haas_request_rejected":  {"name": "山田 太郎", "headscale_id": "acme-vpn", "reason": "用途を教えてください。"},
		"haas_instance_ready": {"name": "山田 太郎", "headscale_id": "acme-vpn", "url": "https://acme-vpn.haas.example.com",
			"ttl_days": 60, "extend_days": 30, "extend_window_days": 10},
		"haas_instance_deleted": {"name": "山田 太郎", "headscale_id": "acme-vpn"},
		"haas_instance_expiring": {"name": "山田 太郎", "headscale_id": "acme-vpn", "url": "https://acme-vpn.haas.example.com",
			"expires_at": "2027年1月27日", "days_left": 10, "portal_url": "https://haas.example.com/instances/x"},
		"haas_instance_extended": {"name": "山田 太郎", "headscale_id": "acme-vpn", "expires_at": "2027年2月26日"},
		"haas_instance_expired":  {"name": "山田 太郎", "headscale_id": "acme-vpn"},
	}
}

// env は 1 つのテストの環境（API サーバーとワーカー）。
type harness struct {
	t     *testing.T
	st    *store.Store
	rnd   *render.Renderer
	srv   *httptest.Server
	wake  chan struct{}
	proxy *toggleProxy
}

func setup(t *testing.T) *harness {
	t.Helper()
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st := &store.Store{DB: db}
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM messages"); err != nil {
		t.Fatal(err)
	}
	mailpitDeleteAll(t)
	rnd, err := render.New()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, st: st, rnd: rnd, wake: make(chan struct{}, 1), proxy: newToggleProxy(t, mailpitSMTP)}
	h.srv = httptest.NewServer((&api.Server{Store: st, Renderer: rnd, Token: token, ReadOnlyToken: readOnlyToken, URLs: urls, HaaSURLs: haasURLs,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Wake: h.wake}).Handler())
	t.Cleanup(h.srv.Close)
	return h
}

// startWorkers は n 個のワーカーを動かす。すべて SMTP の手前のプロキシを経由する。
func (h *harness) startWorkers(n int, retry []time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	host, port, _ := net.SplitHostPort(h.proxy.addr())
	var p int
	fmt.Sscan(port, &p)
	cfg := mailer.SMTPConfig{Host: host, Port: p, TLS: "may", HeloName: "notifier-test", Timeout: 10 * time.Second}
	for i := 0; i < n; i++ {
		w := &worker.Worker{
			Queue: h.st, Renderer: h.rnd,
			Send: func(ctx context.Context, f, to string, msg []byte) error {
				return mailer.Send(ctx, cfg, f, to, msg)
			},
			From: from, EnvelopeFrom: envelopeFrom,
			ProductFrom: map[render.Product]*mail.Address{render.ProductHaaS: haasFrom},
			Retry:       retry, Poll: 100 * time.Millisecond,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		if i == 0 {
			w.Wake = h.wake
		}
		wg.Add(1)
		go func() { defer wg.Done(); w.Run(ctx) }()
	}
	h.t.Cleanup(func() { cancel(); wg.Wait() })
}

func (h *harness) post(template, to string, data map[string]any, key string) (int, map[string]any) {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{"template": template, "to": to, "data": data, "idempotency_key": key})
	return h.call("POST", "/v1/messages", token, body)
}

func (h *harness) call(method, path, tok string, body []byte) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

type row struct {
	status   string
	attempts int
	data     *string
	lastErr  *string
}

func (h *harness) row(id string) row {
	h.t.Helper()
	var r row
	if err := h.st.DB.QueryRow("SELECT status, attempts, data, last_error FROM messages WHERE id = ?", id).
		Scan(&r.status, &r.attempts, &r.data, &r.lastErr); err != nil {
		h.t.Fatal(err)
	}
	return r
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("待ちきれませんでした: %s", what)
}

// ---- Mailpit ----

type mpAddr struct{ Name, Address string }
type mpSummary struct {
	ID      string
	From    mpAddr
	To      []mpAddr
	Subject string
}
type mpMessage struct {
	ID         string
	From       mpAddr
	To         []mpAddr
	ReturnPath string
	Subject    string
	Text       string
	HTML       string
}

func mailpitDeleteAll(t *testing.T) {
	req, _ := http.NewRequest("DELETE", mailpitAPI+"/api/v1/messages", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func mailpitList(t *testing.T) []mpSummary {
	t.Helper()
	resp, err := http.Get(mailpitAPI + "/api/v1/messages?limit=500")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Messages []mpSummary }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Messages
}

func mailpitGet(t *testing.T, id string) mpMessage {
	t.Helper()
	resp, err := http.Get(mailpitAPI + "/api/v1/message/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m mpMessage
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ---- SMTP の手前に置く、切り替えできるプロキシ（SMTP が落ちている状態を作る） ----

type toggleProxy struct {
	ln      net.Listener
	target  string
	enabled atomic.Bool
}

func newToggleProxy(t *testing.T, target string) *toggleProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &toggleProxy{ln: ln, target: target}
	p.enabled.Store(true)
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if !p.enabled.Load() {
				c.Close() // 接続をすぐ切る（SMTP サーバーが応答しない状態）
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				u, err := net.Dial("tcp", p.target)
				if err != nil {
					return
				}
				defer u.Close()
				go io.Copy(u, c)
				io.Copy(c, u)
			}(c)
		}
	}()
	return p
}

func (p *toggleProxy) addr() string { return p.ln.Addr().String() }

// ---- テスト ----

func TestAllTemplatesDelivered(t *testing.T) {
	h := setup(t)
	h.startWorkers(1, []time.Duration{time.Second})
	ids := map[string]string{} // template -> id
	for name, data := range samples() {
		code, out := h.post(name, name+"@Example.com", data, "all-"+name)
		if code != 202 {
			t.Fatalf("%s: %d %v", name, code, out)
		}
		ids[name] = out["id"].(string)
	}
	waitFor(t, 30*time.Second, "全テンプレートの分が届く", func() bool { return len(mailpitList(t)) == len(samples()) })

	got := map[string]mpMessage{}
	for _, s := range mailpitList(t) {
		m := mailpitGet(t, s.ID)
		if len(m.To) != 1 {
			t.Fatalf("宛先: %v", m.To)
		}
		got[strings.TrimSuffix(m.To[0].Address, "@example.com")] = m
	}
	for name, data := range samples() {
		m, ok := got[name]
		if !ok {
			t.Fatalf("%s が届いていない", name)
		}
		policy := urls
		if render.ProductOf(name) == render.ProductHaaS {
			policy = haasURLs
		}
		clean, _ := render.Validate(name, data, policy)
		want, _ := h.rnd.Subject(name, clean)
		if m.Subject != want || !strings.ContainsAny(m.Subject, "のをが") {
			t.Errorf("%s の件名: %q（期待 %q）", name, m.Subject, want)
		}
		wantFrom := from
		if render.ProductOf(name) == render.ProductHaaS {
			wantFrom = haasFrom
		}
		if m.From.Address != wantFrom.Address || m.From.Name != wantFrom.Name {
			t.Errorf("%s の From: %+v", name, m.From)
		}
		if m.ReturnPath != envelopeFrom {
			t.Errorf("%s の Return-Path（エンベロープ From）: %q", name, m.ReturnPath)
		}
		for k, v := range clean {
			if k == "action" {
				continue
			}
			if !strings.Contains(m.Text, v) {
				t.Errorf("%s の text に %s がない", name, k)
			}
			if !strings.Contains(m.HTML, strings.ReplaceAll(v, "&", "&amp;")) {
				t.Errorf("%s の HTML に %s がない", name, k)
			}
		}
		if !strings.Contains(m.Text, "このメールは送信専用です") {
			t.Errorf("%s に送信専用の断り書きがない", name)
		}
		r := h.row(ids[name])
		if r.status != "sent" || r.data != nil {
			t.Errorf("%s: 送信後の行 status=%s data=%v", name, r.status, r.data)
		}
	}
	// 初期パスワードが DB のどこにも残っていない
	var n int
	h.st.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE CAST(data AS CHAR) LIKE '%Xy7-pQ2r%' OR subject LIKE '%Xy7-pQ2r%'").Scan(&n)
	if n != 0 {
		t.Fatal("初期パスワードが DB に残っている")
	}
}

func TestIdempotencyKey(t *testing.T) {
	h := setup(t)
	h.startWorkers(2, []time.Duration{time.Second})
	var wg sync.WaitGroup
	idc := make(chan string, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, out := h.post("instance_deleted", "dup@example.com", samples()["instance_deleted"], "same-key")
			if code != 202 {
				t.Errorf("%d %v", code, out)
				return
			}
			idc <- out["id"].(string)
		}()
	}
	wg.Wait()
	close(idc)
	ids := map[string]bool{}
	for id := range idc {
		ids[id] = true
	}
	if len(ids) != 1 {
		t.Fatalf("同じ key に別の id が返った: %v", ids)
	}
	waitFor(t, 15*time.Second, "1 通が届く", func() bool { return len(mailpitList(t)) >= 1 })
	time.Sleep(2 * time.Second)
	if n := len(mailpitList(t)); n != 1 {
		t.Fatalf("1 通だけのはず: %d", n)
	}
	// 送信後に同じ key で来ても送り直さない
	code, out := h.post("instance_deleted", "dup@example.com", samples()["instance_deleted"], "same-key")
	if code != 202 || !ids[out["id"].(string)] {
		t.Fatalf("%d %v", code, out)
	}
	time.Sleep(1500 * time.Millisecond)
	if n := len(mailpitList(t)); n != 1 {
		t.Fatalf("送り直された: %d", n)
	}
}

func TestRetryWhileSMTPDown(t *testing.T) {
	h := setup(t)
	h.proxy.enabled.Store(false)
	h.startWorkers(1, []time.Duration{300 * time.Millisecond, 600 * time.Millisecond, 900 * time.Millisecond, 5 * time.Second, 5 * time.Second, 5 * time.Second})
	code, out := h.post("instance_ready", "retry@example.com", samples()["instance_ready"], "retry-1")
	if code != 202 {
		t.Fatal(code, out)
	}
	id := out["id"].(string)
	waitFor(t, 15*time.Second, "3 回失敗する", func() bool { return h.row(id).attempts >= 3 })
	r := h.row(id)
	if r.status != "queued" || r.lastErr == nil || r.data == nil {
		t.Fatalf("失敗中は queued のまま data を保つ: %+v", r)
	}
	t.Logf("last_error: %s", *r.lastErr)
	if len(mailpitList(t)) != 0 {
		t.Fatal("届くはずがない")
	}
	// 一覧でも失敗の回数と理由が見える
	req, _ := http.NewRequest("GET", h.srv.URL+"/v1/messages?status=queued", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"last_error"`) || strings.Contains(string(b), "Xy7-pQ2r") || strings.Contains(string(b), `"data"`) {
		t.Fatalf("一覧: %s", b)
	}

	h.proxy.enabled.Store(true)
	waitFor(t, 20*time.Second, "SMTP が戻ったら届く", func() bool { return h.row(id).status == "sent" })
	r = h.row(id)
	if r.data != nil || r.attempts < 4 {
		t.Fatalf("送信後: %+v", r)
	}
	if n := len(mailpitList(t)); n != 1 {
		t.Fatalf("1 通のはず: %d", n)
	}
}

func TestGiveUpAfterRetries(t *testing.T) {
	h := setup(t)
	h.proxy.enabled.Store(false)
	h.startWorkers(1, []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond})
	_, out := h.post("instance_ready", "giveup@example.com", samples()["instance_ready"], "giveup-1")
	id := out["id"].(string)
	waitFor(t, 20*time.Second, "failed になる", func() bool { return h.row(id).status == "failed" })
	r := h.row(id)
	if r.attempts != 7 || r.data == nil {
		t.Fatalf("初回 + 再送 6 回で終わり、data は保存期間のあいだ残す: %+v", r)
	}

	// 参照用のトークンでは再送できない
	if code, out := h.call("POST", "/v1/messages/"+id+"/retry", readOnlyToken, nil); code != 403 {
		t.Fatalf("%d %v", code, out)
	}
	// SMTP が戻ったあと、管理用の API で再送すると届く
	h.proxy.enabled.Store(true)
	if code, out := h.call("POST", "/v1/messages/"+id+"/retry", token, nil); code != 202 || out["status"] != "queued" {
		t.Fatalf("%d %v", code, out)
	}
	waitFor(t, 20*time.Second, "再送で届く", func() bool { return h.row(id).status == "sent" })
	r = h.row(id)
	if r.data != nil || r.attempts != 1 {
		t.Fatalf("再送は回数を数え直し、送れたら data を消す: %+v", r)
	}
	if n := len(mailpitList(t)); n != 1 {
		t.Fatalf("1 通のはず: %d", n)
	}
	// sent になったものは再送できない
	if code, out := h.call("POST", "/v1/messages/"+id+"/retry", token, nil); code != 409 || out["error"].(map[string]any)["code"] != "not_failed" {
		t.Fatalf("%d %v", code, out)
	}
}

func TestConcurrentWorkersNoDuplicates(t *testing.T) {
	h := setup(t)
	h.startWorkers(4, []time.Duration{time.Second})
	const n = 30
	for i := 0; i < n; i++ {
		code, out := h.post("instance_deleted", fmt.Sprintf("c%02d@example.com", i), samples()["instance_deleted"], fmt.Sprintf("conc-%d", i))
		if code != 202 {
			t.Fatal(code, out)
		}
	}
	waitFor(t, 60*time.Second, "全部届く", func() bool { return len(mailpitList(t)) >= n })
	time.Sleep(2 * time.Second)
	list := mailpitList(t)
	seen := map[string]int{}
	for _, m := range list {
		seen[m.To[0].Address]++
	}
	if len(list) != n || len(seen) != n {
		t.Fatalf("重複か欠落: %d 通, 宛先 %d 種", len(list), len(seen))
	}
	var bad int
	h.st.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE status <> 'sent' OR attempts <> 1 OR data IS NOT NULL").Scan(&bad)
	if bad != 0 {
		t.Fatalf("1 回で送れていない行が %d ある", bad)
	}
}

// 恒久的な失敗（宛先の誤り）は再送しない。data は保存期間のあとで消え、その後は再送できない。
func TestFailedDataRetention(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	_, out := h.post("instance_ready", "keep@example.com", samples()["instance_ready"], "keep-1")
	id := out["id"].(string)
	m, err := h.st.Claim(ctx, time.Minute)
	if err != nil || m == nil || m.ID != id {
		t.Fatal(m, err)
	}
	if err := h.st.MarkFailed(ctx, id, m.Attempts, "RCPT TO: 550 5.1.1 user unknown"); err != nil {
		t.Fatal(err)
	}
	if r := h.row(id); r.status != "failed" || r.data == nil {
		t.Fatalf("failed にしても data はすぐには消さない: %+v", r)
	}
	// 保存期間の内側では消えない
	if n, err := h.st.PurgeFailedData(ctx, time.Hour); err != nil || n != 0 || h.row(id).data == nil {
		t.Fatalf("%d %v", n, err)
	}
	// failed になってから 25 時間たったことにする
	if _, err := h.st.DB.Exec("UPDATE messages SET failed_at = UTC_TIMESTAMP(6) - INTERVAL 25 HOUR WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if n, err := h.st.PurgeFailedData(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	r := h.row(id)
	if r.status != "failed" || r.data != nil {
		t.Fatalf("data だけを消す: %+v", r)
	}
	var n int
	h.st.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE CAST(data AS CHAR) LIKE '%Xy7-pQ2r%'").Scan(&n)
	if n != 0 {
		t.Fatal("初期パスワードが残っている")
	}
	code, out := h.call("POST", "/v1/messages/"+id+"/retry", token, nil)
	if code != 409 || out["error"].(map[string]any)["code"] != "data_purged" {
		t.Fatalf("data が消えたものは再送できない: %d %v", code, out)
	}
	if code, _ := h.call("POST", "/v1/messages/01JAAAAAAAAAAAAAAAAAAAAAA9/retry", token, nil); code != 404 {
		t.Fatal(code)
	}
}

// 送信中に lease が切れたら、別のワーカーが取り直す。遅れて終わった古いワーカーの更新は ErrLost になる。
func TestLeaseExpiryReclaim(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	_, out := h.post("instance_deleted", "lease@example.com", samples()["instance_deleted"], "lease-1")
	id := out["id"].(string)
	m1, err := h.st.Claim(ctx, 500*time.Millisecond)
	if err != nil || m1 == nil || m1.ID != id || m1.Attempts != 1 {
		t.Fatal(m1, err)
	}
	if m, err := h.st.Claim(ctx, 500*time.Millisecond); err != nil || m != nil {
		t.Fatalf("lease の間はほかのワーカーが取らない: %v %v", m, err)
	}
	time.Sleep(700 * time.Millisecond)
	m2, err := h.st.Claim(ctx, time.Minute)
	if err != nil || m2 == nil || m2.ID != id || m2.Attempts != 2 || m2.Data == nil {
		t.Fatalf("lease が切れたら取り直す: %+v %v", m2, err)
	}
	if err := h.st.MarkSent(ctx, id, m1.Attempts); !errors.Is(err, store.ErrLost) {
		t.Fatalf("古いワーカーの更新は ErrLost: %v", err)
	}
	if err := h.st.MarkRetry(ctx, id, m1.Attempts, "x", time.Second); !errors.Is(err, store.ErrLost) {
		t.Fatalf("古いワーカーの更新は ErrLost: %v", err)
	}
	if err := h.st.MarkSent(ctx, id, m2.Attempts); err != nil {
		t.Fatal(err)
	}
	if r := h.row(id); r.status != "sent" || r.attempts != 2 || r.data != nil {
		t.Fatalf("%+v", r)
	}
}

// MESSAGE_RETENTION を過ぎた sent / failed の行は消す。queued と新しい行は残す。
func TestDeleteOld(t *testing.T) {
	h := setup(t)
	ctx := context.Background()
	ids := map[string]string{}
	for _, k := range []string{"old-sent", "new-sent", "old-failed", "new-failed", "old-queued"} {
		_, out := h.post("instance_deleted", k+"@example.com", samples()["instance_deleted"], k)
		ids[k] = out["id"].(string)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := h.st.DB.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"old-sent", "new-sent"} {
		exec("UPDATE messages SET status = 'sent', data = NULL, sent_at = UTC_TIMESTAMP(6) WHERE id = ?", ids[k])
	}
	for _, k := range []string{"old-failed", "new-failed"} {
		exec("UPDATE messages SET status = 'failed', failed_at = UTC_TIMESTAMP(6) WHERE id = ?", ids[k])
	}
	exec("UPDATE messages SET sent_at = sent_at - INTERVAL 91 DAY WHERE id = ?", ids["old-sent"])
	exec("UPDATE messages SET failed_at = failed_at - INTERVAL 91 DAY WHERE id = ?", ids["old-failed"])
	exec("UPDATE messages SET created_at = created_at - INTERVAL 91 DAY WHERE id = ?", ids["old-queued"])
	n, err := h.st.DeleteOld(ctx, 90*24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	for k, id := range ids {
		var c int
		h.st.DB.QueryRow("SELECT COUNT(*) FROM messages WHERE id = ?", id).Scan(&c)
		if want := map[bool]int{true: 0, false: 1}[k == "old-sent" || k == "old-failed"]; c != want {
			t.Errorf("%s: 行数 %d（期待 %d）", k, c, want)
		}
	}
}

// 参照用のトークンでは一覧だけが読める。
func TestReadOnlyToken(t *testing.T) {
	h := setup(t)
	if code, out := h.call("GET", "/v1/messages", readOnlyToken, nil); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	body, _ := json.Marshal(map[string]any{"template": "instance_deleted", "to": "ro@example.com", "data": samples()["instance_deleted"], "idempotency_key": "ro-1"})
	if code, out := h.call("POST", "/v1/messages", readOnlyToken, body); code != 403 {
		t.Fatalf("%d %v", code, out)
	}
}
