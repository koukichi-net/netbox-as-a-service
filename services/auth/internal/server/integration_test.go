//go:build integration

// 実 MySQL を使う結合テスト。make test-integration で MySQL 8.4 のコンテナを立てて実行する。
// 接続先は AUTH_TEST_MYSQL_DSN（例 root:pw@tcp(127.0.0.1:18706)/）。テストごとに DB を作って消す。
// サーバーは httptest で実際に待ち受け、OIDC の利用側は coreos/go-oidc と golang.org/x/oauth2 で確かめる。
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/oklog/ulid/v2"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/password"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
)

const (
	itToken   = "it-internal-token"
	itAdmin   = "it-admin-token"
	itReturn  = "http://portal.localhost:9/"
	itRPBase  = "http://127.0.0.1:9"
	itBrand   = "結合テスト ID"
	itSecretA = "it-secret-app-0123456789abcdef0123456789"
	itSecretB = "it-secret-admin-0123456789abcdef01234567"
	itSecretS = "it-secret-short-0123456789abcdef01234567"
	itMaster  = "it-master-key-0123456789abcdef0123456789"
	// itHiddenOrigin は、ほかのクライアントの画面に出てはいけないクライアント（本番の管理者ポータルにあたる）のオリジン
	itHiddenOrigin = "https://hidden-admin.example:8443"
	goodPW         = "correct horse battery"
)

// itLimits は結合テストの既定の回数の上限。ほかの試験の邪魔にならないよう大きくしておく
// （上限そのものは TestRateLimits で小さくして確かめる）。
var itLimits = config.RateLimits{Window: 10 * time.Minute, LoginPerIP: 10000, AuthorizePerIP: 10000, MailPerIP: 10000,
	LoginPerEmail: 10000, MailPerEmail: 10000}

var fastParams = password.Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32}

// ---- 偽の時計 ----

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// ---- 偽の notifier ----

type fakeNotifier struct {
	srv      *httptest.Server
	mu       sync.Mutex
	messages []notify.Message
	keys     map[string]bool
	authErrs atomic.Int32
}

func newFakeNotifier(t *testing.T) *fakeNotifier {
	f := &fakeNotifier{keys: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+itToken {
			f.authErrs.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var m notify.Message
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if !f.keys[m.IdempotencyKey] {
			f.keys[m.IdempotencyKey] = true
			f.messages = append(f.messages, m)
		}
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"id":"01HZZZZZZZZZZZZZZZZZZZZZZZ"}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeNotifier) all() []notify.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]notify.Message(nil), f.messages...)
}

func (f *fakeNotifier) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = nil
}

// ---- テスト環境 ----

type env struct {
	t        *testing.T
	db       *sql.DB
	st       *store.Store
	srv      *Server
	ts       *httptest.Server
	adminTS  *httptest.Server // 管理 API の待ち受け
	issuer   string
	clock    *fakeClock
	notifier *fakeNotifier
	hasher   *password.Hasher
	reg      *clients.Registry
	keyring  *crypt.Keyring
	atRest   *crypt.AEAD
	keys     *oidcop.KeySet
	logs     *bytes.Buffer
	logMu    *sync.Mutex
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func rootDSN(t *testing.T) string {
	dsn := os.Getenv("AUTH_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("AUTH_TEST_MYSQL_DSN が未設定のため結合テストを飛ばします（make test-integration で実行）")
	}
	return dsn
}

// emptyDB はテスト専用の空の DB を作る。
func emptyDB(t *testing.T) *sql.DB {
	t.Helper()
	root := rootDSN(t)
	admin, err := sql.Open("mysql", root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	b := make([]byte, 6)
	rand.Read(b)
	name := "naas_auth_it_" + hex.EncodeToString(b)
	if _, err := admin.Exec("CREATE DATABASE " + name + " CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP DATABASE IF EXISTS " + name) })
	cfg, err := mysql.ParseDSN(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DBName = name
	db, err := store.Open(cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newDB(t *testing.T) *sql.DB {
	t.Helper()
	db := emptyDB(t)
	if err := store.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func writeClients(t *testing.T) *clients.Registry {
	t.Helper()
	dir := t.TempDir()
	for name, v := range map[string]string{"a": itSecretA, "b": itSecretB, "s": itSecretS} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	src := fmt.Sprintf(`clients:
  - id: app
    name: テストのアプリ
    secret_file: a
    redirect_uris: ["%[1]s/cb"]
    post_logout_redirect_uris: ["%[1]s/bye"]
  - id: admin
    name: テストの管理画面
    secret_file: b
    redirect_uris: ["%[1]s/admin/cb"]
    post_logout_redirect_uris: ["%[1]s/admin/login"]
    required_group: naas-admin
    access_token_ttl: 8h
  - id: short
    name: 短いトークン
    secret_file: s
    redirect_uris: ["%[1]s/short/cb"]
    access_token_ttl: 5m
  - id: hidden
    name: 隠れた管理画面
    secret_file: b
    redirect_uris: ["%[2]s/auth/callback"]
    post_logout_redirect_uris: ["%[2]s/login"]
    required_group: naas-admin
`, itRPBase, itHiddenOrigin)
	p := filepath.Join(dir, "clients.yaml")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := clients.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newEnv(t *testing.T, edit ...func(*Options)) *env {
	t.Helper()
	t.Parallel()
	return newEnvOn(t, newDB(t), nil, edit...)
}

// newEnvOn は db の上にサーバーを立てる。share があれば時計と notifier を共有する（再起動の確認用）。
// edit でサーバーの設定を変えられる。
func newEnvOn(t *testing.T, db *sql.DB, share *env, edit ...func(*Options)) *env {
	t.Helper()
	e := &env{t: t, db: db, st: store.New(db), hasher: password.NewHasher(fastParams, 4), logs: &bytes.Buffer{}, logMu: &sync.Mutex{}}
	if share != nil {
		e.clock, e.notifier = share.clock, share.notifier
	} else {
		e.clock = &fakeClock{t: time.Now().UTC().Truncate(time.Second)}
		e.notifier = newFakeNotifier(t)
	}
	e.reg = writeClients(t)
	ctx := context.Background()
	newID := func() string { return newULID() }
	var err error
	if e.keyring, err = crypt.New([]byte(itMaster)); err != nil {
		t.Fatal(err)
	}
	if e.atRest, err = e.keyring.AEAD(crypt.InfoDBAtRest); err != nil {
		t.Fatal(err)
	}
	if e.keys, err = oidcop.LoadKeys(ctx, e.st, e.atRest, newID, time.Now()); err != nil {
		t.Fatal(err)
	}
	nc := notify.NewClient(e.notifier.srv.URL, itToken)
	nc.Backoff = time.Millisecond
	e.ts = httptest.NewUnstartedServer(nil)
	// WebAuthn の RP ID には IP アドレスを使えないので、localhost で呼ぶ
	_, port, _ := strings.Cut(e.ts.Listener.Addr().String(), ":")
	e.issuer = "http://localhost:" + port
	log := slog.New(slog.NewJSONHandler(lockedWriter{e.logMu, e.logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	o := Options{
		Store: e.st, Hasher: e.hasher, Notifier: nc, Clients: e.reg, Keys: e.keys,
		AdminAPIToken: itAdmin, Issuer: e.issuer, BrandName: itBrand, DefaultReturnURL: itReturn,
		Keyring: e.keyring, AdminGroup: "naas-admin", RateLimits: itLimits, Logger: log, Now: e.clock.Now, NewID: newID,
	}
	for _, f := range edit {
		f(&o)
	}
	e.srv, err = New(o)
	if err != nil {
		t.Fatal(err)
	}
	e.ts.Config.Handler = e.srv.Handler()
	e.ts.Start()
	t.Cleanup(e.ts.Close)
	e.adminTS = httptest.NewServer(e.srv.AdminHandler())
	t.Cleanup(e.adminTS.Close)
	t.Cleanup(e.srv.WaitBackground)
	return e
}

func (e *env) logText() string {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	return e.logs.String()
}

func (e *env) messages() []notify.Message {
	e.srv.WaitBackground()
	return e.notifier.all()
}

func (e *env) messagesTo(to, template string) []notify.Message {
	var out []notify.Message
	for _, m := range e.messages() {
		if m.To == to && m.Template == template {
			out = append(out, m)
		}
	}
	return out
}

// createUser は利用者を直接作る（確認済み・グループ付き）。
func (e *env) createUser(email, pw, name string, verified bool, groups ...string) store.User {
	e.t.Helper()
	ctx := context.Background()
	h, err := e.hasher.Hash(ctx, pw)
	if err != nil {
		e.t.Fatal(err)
	}
	now := e.clock.Now()
	u := store.User{ID: newULID(), Email: email, DisplayName: name, PasswordHash: h, CreatedAt: now, UpdatedAt: now}
	if verified {
		u.EmailVerifiedAt = &now
	}
	if err := e.st.CreateUser(ctx, u, nil); err != nil {
		e.t.Fatal(err)
	}
	if len(groups) > 0 {
		if err := e.st.AddUserToGroups(ctx, u.ID, groups, now, newULID); err != nil {
			e.t.Fatal(err)
		}
	}
	return u
}

// ---- 管理 API ----

type resp struct {
	status int
	header http.Header
	raw    []byte
	body   map[string]any
}

func (r resp) errCode() string {
	if m, ok := r.body["error"].(map[string]any); ok {
		s, _ := m["code"].(string)
		return s
	}
	return ""
}

func (r resp) obj(key string) map[string]any {
	m, _ := r.body[key].(map[string]any)
	return m
}

func (e *env) api(method, path string, body any) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, e.adminTS.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+itAdmin)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	r := resp{status: res.StatusCode, header: res.Header}
	r.raw, _ = io.ReadAll(res.Body)
	if len(r.raw) > 0 {
		if err := json.Unmarshal(r.raw, &r.body); err != nil {
			e.t.Fatalf("%s %s: JSON ではない応答: %q", method, path, r.raw)
		}
	}
	return r
}

// ---- ブラウザー ----

type browser struct {
	e   *env
	jar *cookiejar.Jar
	c   *http.Client
}

type page struct {
	status int
	loc    string
	header http.Header
	body   string
}

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{e: e, jar: jar, c: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       15 * time.Second,
	}}
}

func (b *browser) abs(p string) string {
	if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
		return p
	}
	return b.e.issuer + p
}

func (b *browser) do(req *http.Request) page {
	b.e.t.Helper()
	res, err := b.c.Do(req)
	if err != nil {
		b.e.t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return page{status: res.StatusCode, loc: res.Header.Get("Location"), header: res.Header, body: string(raw)}
}

func (b *browser) get(p string) page {
	b.e.t.Helper()
	req, _ := http.NewRequest("GET", b.abs(p), nil)
	return b.do(req)
}

func (b *browser) cookie(name string) string {
	u, _ := url.Parse(b.e.issuer)
	for _, c := range b.jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// csrf はフォームに入れるトークンを返す。Cookie がなければ画面を開いて受け取る。
func (b *browser) csrf() string {
	if b.cookie("iid_csrf") == "" {
		b.get("/login")
	}
	return b.e.srv.csrfMAC(b.cookie("iid_csrf"))
}

func (b *browser) post(p string, v url.Values) page {
	b.e.t.Helper()
	if v == nil {
		v = url.Values{}
	}
	if v.Get("csrf") == "" {
		v.Set("csrf", b.csrf())
	}
	req, _ := http.NewRequest("POST", b.abs(p), strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.e.issuer)
	return b.do(req)
}

func (b *browser) postJSON(p string, body any) resp {
	b.e.t.Helper()
	j, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", b.abs(p), bytes.NewReader(j))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", b.csrf())
	pg := b.do(req)
	r := resp{status: pg.status, header: pg.header, raw: []byte(pg.body)}
	_ = json.Unmarshal(r.raw, &r.body)
	return r
}

// follow は auth の中の転送をたどり、auth の外への転送か、転送でない応答で止まる。
func (b *browser) follow(pg page) page {
	b.e.t.Helper()
	for i := 0; i < 10 && pg.loc != "" && pg.status >= 300 && pg.status < 400; i++ {
		next := b.abs(pg.loc)
		if !strings.HasPrefix(next, b.e.issuer+"/") {
			return pg
		}
		pg = b.get(next)
	}
	return pg
}

func (b *browser) login(email, pw string) page {
	b.e.t.Helper()
	return b.follow(b.post("/login", url.Values{"email": {email}, "password": {pw}}))
}

func expectStatus(t *testing.T, pg page, status int, contains ...string) {
	t.Helper()
	if pg.status != status {
		t.Fatalf("status %d（期待 %d） loc=%q body=%s", pg.status, status, pg.loc, truncate(pg.body, 2000))
	}
	for _, c := range contains {
		if !strings.Contains(pg.body, c) {
			t.Fatalf("本文に %q がありません: %s", c, truncate(pg.body, 2000))
		}
	}
}

func tokenFromURL(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("URL にトークンがありません: %s", raw)
	}
	return tok
}

func newULID() string { return ulid.Make().String() }
