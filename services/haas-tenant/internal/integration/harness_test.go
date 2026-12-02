//go:build integration

// Package integration は実 MySQL 8.4 を使う結合試験。
// HAAS_TENANT_TEST_DSN（例 root:pw@tcp(127.0.0.1:18221)/）を指定して `go test -tags integration` で動かす。
// 試験ごとに新しいデータベースを作り、終わったら消す。
package integration

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/db"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/httpapi"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/secretbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
)

// token は tenant が notifier を呼ぶときのトークン。受け口のトークンは呼び出し元ごとに別にする
const (
	token    = "test-internal-token"
	provTok  = "test-provisioner-token"
	userTok  = "test-user-portal-token"
	adminTok = "test-admin-portal-token"
	ctrlTok  = "test-control-token"
)

// syncBuffer はログを溜める（並行に書かれるので排他する）。シークレットがログに出ないことを確かめるのに使う。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type obj = map[string]any

// fakeClock は実時間に任意のずれを足す時計（ロック期限切れを待たずに試すため）。
type fakeClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.offset)
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.offset += d
	c.mu.Unlock()
}

// fakeNotifier は notifier の POST /v1/messages の偽物。
type fakeNotifier struct {
	mu       sync.Mutex
	msgs     []outbox.Message
	failNext int // この回数だけ 500 を返す
	calls    int
	srv      *httptest.Server
}

func newFakeNotifier(t *testing.T) *fakeNotifier {
	n := &fakeNotifier{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var m outbox.Message
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		n.calls++
		if n.failNext > 0 {
			n.failNext--
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		for _, x := range n.msgs {
			if x.IdempotencyKey == m.IdempotencyKey {
				w.WriteHeader(http.StatusAccepted)
				fmt.Fprint(w, `{"id":"dup"}`)
				return
			}
		}
		n.msgs = append(n.msgs, m)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"id":"x"}`)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *fakeNotifier) messages() []outbox.Message {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]outbox.Message(nil), n.msgs...)
}

func (n *fakeNotifier) byTemplate(tpl string) []outbox.Message {
	var out []outbox.Message
	for _, m := range n.messages() {
		if m.Template == tpl {
			out = append(out, m)
		}
	}
	return out
}

type env struct {
	t        *testing.T
	db       *sql.DB
	svc      *service.Service
	srv      *httptest.Server
	clock    *fakeClock
	notifier *fakeNotifier
	disp     *outbox.Dispatcher
	logs     *syncBuffer // サービスのログ（debug 以上をすべて）
	box      *secretbox.Box
}

type envOpts struct {
	maxPerUser  int
	maxTotal    int
	maxRunning  int    // 0 なら 100（同時実行の上限を試さない試験のため）
	notifierURL string // 空なら偽の notifier を使う
	failNext    int
	allowHTTP   bool          // oidc.issuer に http を許す
	minInterval time.Duration // SETTINGS_MIN_INTERVAL（0 なら制限しない）

	// restartCooldown は RESTART_COOLDOWN_SECONDS（0 なら制限しない）
	restartCooldown time.Duration
}

func rootDSN(t *testing.T) string {
	dsn := os.Getenv("HAAS_TENANT_TEST_DSN")
	if dsn == "" {
		t.Skip("HAAS_TENANT_TEST_DSN がないため結合試験を飛ばします")
	}
	return dsn
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	cfg, err := mysql.ParseDSN(rootDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4)
	rand.Read(b)
	dbName := "haas_tenant_it_" + hex.EncodeToString(b)

	admin, err := db.Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("CREATE DATABASE " + dbName + " CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	cfg.DBName = dbName
	d, err := db.Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		d.Close()
		admin.Exec("DROP DATABASE " + dbName)
		admin.Close()
	})
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	// 二度目のマイグレーションは何もしない
	if err := db.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}

	key := make([]byte, secretbox.KeyLen)
	rand.Read(key)
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	var logOut io.Writer = logs
	if testing.Verbose() && os.Getenv("HAAS_TENANT_TEST_LOG") != "" {
		logOut = io.MultiWriter(logs, os.Stderr)
	}
	log := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e := &env{t: t, db: d, clock: &fakeClock{}, logs: logs, box: box}
	notifierURL := o.notifierURL
	if notifierURL == "" {
		e.notifier = newFakeNotifier(t)
		e.notifier.failNext = o.failNext
		notifierURL = e.notifier.srv.URL
	}
	e.disp = outbox.NewDispatcher(d, &outbox.Client{BaseURL: notifierURL, Token: token, HTTP: &http.Client{Timeout: 2 * time.Second}}, e.clock.Now, log)
	e.disp.Interval = 100 * time.Millisecond
	done := make(chan struct{})
	go func() { e.disp.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	max := o.maxPerUser
	if max == 0 {
		max = 3
	}
	e.svc = service.New(d, box, service.Config{
		BaseDomain:                "haas.example.test",
		PublicScheme:              "http",
		PublicPort:                "8080",
		MaxInstancesPerUser:       max,
		MaxTotalInstances:         o.maxTotal,
		MaxRunningJobs:            cmp.Or(o.maxRunning, 100),
		UserPortalURL:             "https://haas.example.test",
		AdminNotifyEmail:          "ops@example.test",
		AdminPortalURL:            "https://admin.example.test:8443",
		MailEnabled:               true,
		TenantInternalURLTemplate: "http://haas-t-%s-headscale:8080",
		TrustedProxies:            []string{"198.18.20.2/32"},
		AllowHTTPIssuer:           o.allowHTTP,
		SettingsMinInterval:       o.minInterval,
		RestartCooldown:           o.restartCooldown,
	}, service.WithClock(e.clock.Now), service.WithKicker(e.disp), service.WithLogger(log))
	e.srv = httptest.NewServer(httpapi.New(e.svc, httpapi.Tokens{Provisioner: provTok, UserPortal: userTok, AdminPortal: adminTok, Control: ctrlTok}, log))
	t.Cleanup(e.srv.Close)
	return e
}

// callAs は tok（空なら認証なし）で呼ぶ。
func (e *env) callAs(tok, method, path string, body any) (int, obj) {
	e.t.Helper()
	code, raw := e.rawAs(tok, method, path, body)
	var out obj
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			e.t.Fatalf("%s %s: JSON でない応答 %d: %s", method, path, code, raw)
		}
	}
	return code, out
}

// responses はこれまでの応答の本文をすべて溜めたもの（シークレットが応答に出ないことを確かめるのに使う）。
var responses syncBuffer

// rawAs は tok で呼び、状態コードと本文をそのまま返す。
func (e *env) rawAs(tok, method, path string, body any) (int, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// ジョブの claim（user_config に平文のシークレットが入る）と control（API キーが入る）は、出てよい応答なので溜めない
	if !strings.HasPrefix(path, "/v1/jobs/claim") && !strings.Contains(path, "/control") {
		responses.Write(raw)
		responses.Write([]byte("\n"))
	}
	return resp.StatusCode, raw
}

// getResp は tok で GET し、状態コードと応答ヘッダーを返す（本文は溜めない）。
func (e *env) getResp(tok, path string) (int, http.Header) {
	e.t.Helper()
	req, err := http.NewRequest("GET", e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header
}

// rawWithType は GET の状態コードと Content-Type。
func (e *env) rawWithType(tok, path string) (int, string) {
	e.t.Helper()
	code, h := e.getResp(tok, path)
	return code, h.Get("Content-Type")
}

// postHeader は tok で JSON を POST し、状態コードと応答ヘッダー name の値を返す（本文は溜めない）。
func (e *env) postHeader(tok, path string, body any, name string) (int, string) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", e.srv.URL+path, bytes.NewReader(b))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get(name)
}

// rawHeader は GET の状態コードと Cache-Control。
func (e *env) rawHeader(tok, path string) (int, string) {
	e.t.Helper()
	code, h := e.getResp(tok, path)
	return code, h.Get("Cache-Control")
}

// call はジョブの経路なら provisioner の、それ以外は admin-portal のトークンで呼ぶ。
func (e *env) call(method, path string, body any) (int, obj) {
	e.t.Helper()
	tok := adminTok
	if strings.HasPrefix(path, "/v1/jobs/") {
		tok = provTok
	}
	return e.callAs(tok, method, path, body)
}

// must は期待した状態コードでなければ止める。
func (e *env) must(want int, method, path string, body any) obj {
	e.t.Helper()
	got, out := e.call(method, path, body)
	if got != want {
		e.t.Fatalf("%s %s: status %d, want %d: %v", method, path, got, want, out)
	}
	return out
}

func errCode(o obj) string {
	if o == nil {
		return ""
	}
	if e, ok := o["error"].(obj); ok {
		s, _ := e["code"].(string)
		return s
	}
	return ""
}

// expectErr は状態コードとエラーコードを確かめる。
func (e *env) expectErr(status int, code, method, path string, body any) obj {
	e.t.Helper()
	got, out := e.call(method, path, body)
	if got != status || errCode(out) != code {
		e.t.Fatalf("%s %s: got %d %q, want %d %q: %v", method, path, got, errCode(out), status, code, out)
	}
	return out
}

func (e *env) create(owner, headscaleID string) obj {
	e.t.Helper()
	return e.createWith(owner, headscaleID, nil)
}

// createWith は settings を付けて申請する（nil なら付けない）。
func (e *env) createWith(owner, headscaleID string, settings obj) obj {
	e.t.Helper()
	body := obj{
		"owner_id": owner, "owner_email": strings.ToUpper(owner) + "@Example.test", "owner_name": "利用者 " + owner,
		"headscale_id": headscaleID, "note": "試験",
	}
	if settings != nil {
		body["settings"] = settings
	}
	out := e.must(201, "POST", "/v1/instances", body)
	return out["instance"].(obj)
}

// putSettings は利用者として settings を保存する（running のときだけ通る）。
func (e *env) putSettings(id, owner string, settings obj) obj {
	e.t.Helper()
	return e.must(200, "PUT", "/v1/instances/"+id+"/settings", user(owner, obj{"settings": settings}))
}

// changeSeq は changedSettings が毎回違う中身を返すための番号。
var changeSeq atomic.Int64

// changedSettings は、呼ぶたびに中身が変わる settings（中身が同じ PUT はジョブを積まないので、変更を試す試験で使う）。
func changedSettings() obj {
	return obj{"dns": obj{"search_domains": []string{fmt.Sprintf("s%d.example", changeSeq.Add(1))}}}
}

// getSettings は settings を読む。
func (e *env) getSettings(id string) obj {
	e.t.Helper()
	return e.must(200, "GET", "/v1/instances/"+id+"/settings", nil)["settings"].(obj)
}

func (e *env) instance(id string) obj {
	e.t.Helper()
	return e.must(200, "GET", "/v1/instances/"+id, nil)["instance"].(obj)
}

func (e *env) status(id string) string {
	e.t.Helper()
	return e.instance(id)["status"].(string)
}

func (e *env) approve(id string) obj {
	e.t.Helper()
	return e.must(200, "POST", "/v1/instances/"+id+"/approve", obj{"actor_id": "admin1"})["instance"].(obj)
}

// claim はジョブを 1 件取る。取れなければ nil。
func (e *env) claim(worker string) obj {
	e.t.Helper()
	code, out := e.call("POST", "/v1/jobs/claim", obj{"worker_id": worker})
	switch code {
	case 204:
		return nil
	case 200:
		return out["job"].(obj)
	}
	e.t.Fatalf("claim: %d %v", code, out)
	return nil
}

func (e *env) mustClaim(worker, wantType string) obj {
	e.t.Helper()
	j := e.claim(worker)
	if j == nil {
		e.t.Fatalf("claim: ジョブが取れない（%s を期待）", wantType)
	}
	if j["type"] != wantType {
		e.t.Fatalf("claim: type %v, want %s", j["type"], wantType)
	}
	return j
}

// report はジョブの報告の本文（worker_id と、claim の応答の lease_id）に extra を足したもの。
func report(j obj, worker string, extra obj) obj {
	b := obj{"worker_id": worker, "lease_id": j["lease_id"]}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func jobPath(j obj, op string) string { return "/v1/jobs/" + j["id"].(string) + "/" + op }

func (e *env) complete(j obj, worker, version string) (int, obj) {
	e.t.Helper()
	return e.call("POST", jobPath(j, "complete"), report(j, worker, obj{"result": obj{"headscale_version": version}}))
}

func (e *env) mustComplete(j obj, version string) {
	e.t.Helper()
	if code, out := e.complete(j, "w1", version); code != 204 {
		e.t.Fatalf("complete: %d %v", code, out)
	}
}

func (e *env) failJob(j obj, worker, msg string, retryable bool) (int, obj) {
	e.t.Helper()
	return e.call("POST", jobPath(j, "fail"), report(j, worker, obj{"error": msg, "retryable": retryable}))
}

func (e *env) heartbeat(j obj, worker string) (int, obj) {
	e.t.Helper()
	return e.call("POST", jobPath(j, "heartbeat"), report(j, worker, nil))
}

// user は利用者の操作者、admin は管理者の操作者の本文
func user(id string, extra obj) obj  { return actor(id, "user", extra) }
func admin(id string, extra obj) obj { return actor(id, "admin", extra) }

func actor(id, role string, extra obj) obj {
	b := obj{"actor_id": id, "actor_role": role}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func (e *env) eventTypes(id string) []string {
	e.t.Helper()
	out := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)
	var types []string
	for _, it := range out["items"].([]any) {
		types = append(types, it.(obj)["type"].(string))
	}
	return types
}

// waitFor は条件が満たされるまで待つ。tick があれば毎回呼ぶ（時計を進めるなど）。
func waitFor(t *testing.T, what string, cond func() bool, tick func()) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if tick != nil {
			tick()
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("待っても %s にならない", what)
}

func num(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// dig は入れ子の obj から値を取り出す（例 dig(j, "instance", "user_config", "dns")）。途中が無ければ nil。
func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(obj)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// noSecrets は、シークレットの値がログと（claim と control を除く）応答に出ていないことを確かめる。
func (e *env) noSecrets(secrets ...string) {
	e.t.Helper()
	logs := e.logs.String()
	resp := responses.String()
	// 何も溜まっていなければ確かめたことにならない
	if !strings.Contains(logs, `"msg":"request"`) || len(resp) == 0 {
		e.t.Fatalf("ログか応答が溜まっていない（logs %d バイト、応答 %d バイト）", len(logs), len(resp))
	}
	for _, s := range secrets {
		if strings.Contains(logs, s) {
			e.t.Errorf("ログにシークレット %.6s… が出ている", s)
		}
		if strings.Contains(resp, s) {
			e.t.Errorf("応答にシークレット %.6s… が出ている", s)
		}
	}
}
