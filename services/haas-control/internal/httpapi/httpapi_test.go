package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/ratelimit"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/tenant"
)

const (
	instID     = "01J9Q7W2D7M1V6G4X3T5R8N0PB"
	owner      = "user-1"
	userToken  = "user-portal-token"
	adminToken = "admin-portal-token"
	ctlToken   = "control-token"
	// 運営用の API キー（接頭辞は OPERATORKEY1）
	opKey     = "hskey-api-OPERATORKEY1-operatorsecretoperatorsecretoperatorsecretoperatorsecret0123"
	authKey   = "hskey-auth-lg4BWNOFpBEf-2Bx-Vue2ruujbIElyzdnpK_9m7Q0l1TPkZe0P3yoDAwhRsC_Hk38DQKcZA6m-BY8"
	userAPIKy = "hskey-api-5mB-HsPx5ViP-usersecretusersecretusersecretusersecretusersecretusersecret01"
)

// 実物の Headscale 0.29.8 の応答から写した本文
const (
	hsUser  = `{"id":"1","name":"alice","createdAt":"2026-11-30T09:41:20.145569764Z","displayName":"Alice","email":"a@example.com","providerId":"","provider":"","profilePicUrl":""}`
	hsNode1 = `{"id":"1","machineKey":"mkey:c4","nodeKey":"nodekey:33","discoKey":"discokey:67","ipAddresses":["100.64.0.1","fd7a:115c:a1e0::1"],"name":"ts-one","user":` + hsUser +
		`,"lastSeen":"2026-11-30T09:41:55.652510918Z","expiry":null,"preAuthKey":null,"createdAt":"2026-11-30T09:41:52.071659250Z","registerMethod":"REGISTER_METHOD_AUTH_KEY","givenName":"one-renamed","online":true,"approvedRoutes":[],"availableRoutes":["10.99.0.0/24"],"subnetRoutes":[],"tags":[]}`
	hsNodeTagged = `{"id":"2","name":"ts-two","user":{"id":"2147455555","name":"tagged-devices"},"lastSeen":null,"expiry":"2020-01-01T00:00:00Z","createdAt":"2026-11-30T09:41:52Z","registerMethod":"REGISTER_METHOD_CLI","givenName":"ts-two","online":false,"approvedRoutes":null,"availableRoutes":null,"subnetRoutes":null,"tags":["tag:srv"]}`
	hsPAKList    = `{"preAuthKeys":[{"user":` + hsUser + `,"id":"1","key":"hskey-auth-lg4BWNOFpBEf-***","reusable":true,"ephemeral":false,"used":false,"expiration":"2030-01-01T00:00:00Z","createdAt":"2026-11-30T09:41:21.979939708Z","aclTags":[]},` +
		`{"user":null,"id":"2","key":"legacyplaintextkey0123456789","reusable":false,"ephemeral":true,"used":true,"expiration":"2020-01-01T00:00:00Z","createdAt":"2019-11-30T09:41:22Z","aclTags":["tag:srv"]}]}`
	hsAPIKeyList = `{"apiKeys":[{"id":"1","prefix":"hskey-api-OPERATORKEY1-***","expiration":"2036-11-30T10:41:19.866544763Z","createdAt":"2026-11-30T09:41:19.932424638Z","lastSeen":null},` +
		`{"id":"2","prefix":"hskey-api-5mB-HsPx5ViP-***","expiration":"2030-01-01T00:00:00Z","createdAt":"2026-11-30T09:42:20Z","lastSeen":"2026-11-30T09:43:00Z"},` +
		`{"id":"3","prefix":"abcdefg***","expiration":"2020-01-01T00:00:00Z","createdAt":"2019-01-01T00:00:00Z","lastSeen":null}]}`
)

type hsReq struct {
	Method, Path, Query, Body, Auth string
}

// fakeHS は Headscale の偽物。"METHOD /api/v1/..." ごとに返す状態コードと本文を決める。
type fakeHS struct {
	mu     sync.Mutex
	routes map[string]func(r *http.Request, body string) (int, string)
	calls  []hsReq
	srv    *httptest.Server
	// accept は受け付ける運営用のキー（空なら何も受け付けない＝キーが失効・削除された）
	accept string
	// hold が nil でなければ、要求ごとにここから受け取るまで応答を返さない（同時に呼ぶ数の試験）
	hold     chan struct{}
	inflight atomic.Int32
	peak     atomic.Int32
}

func newFakeHS(t *testing.T) *fakeHS {
	f := &fakeHS{routes: map[string]func(*http.Request, string) (int, string){}, accept: opKey}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, hsReq{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(b), r.Header.Get("Authorization")})
		h := f.routes[r.Method+" "+r.URL.EscapedPath()]
		accept, hold := f.accept, f.hold
		f.mu.Unlock()
		if hold != nil {
			n := f.inflight.Add(1)
			for {
				p := f.peak.Load()
				if n <= p || f.peak.CompareAndSwap(p, n) {
					break
				}
			}
			<-hold
			f.inflight.Add(-1)
		}
		if accept == "" || r.Header.Get("Authorization") != "Bearer "+accept {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Unauthorized"))
			return
		}
		if h == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":5,"message":"Not Found","details":[]}`))
			return
		}
		st, body := h(r, string(b))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHS) on(route string, st int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[route] = func(*http.Request, string) (int, string) { return st, body }
}

func (f *fakeHS) take() []hsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

type harness struct {
	t           *testing.T
	hs          *fakeHS
	srv         *httptest.Server
	logs        *syncBuffer
	tenantCalls atomic.Int32
	mu          sync.Mutex
	status      string
	tenantDown  bool
	now         time.Time
	// key は偽の haas-tenant が返す運営用のキー
	key string
}

func (h *harness) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *harness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newHarness(t *testing.T, limiter *ratelimit.Limiter) *harness {
	return newHarnessOpts(t, Options{Limiter: limiter})
}

func newHarnessOpts(t *testing.T, opts Options) *harness {
	h := &harness{t: t, hs: newFakeHS(t), logs: &syncBuffer{}, status: "running", now: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC), key: opKey}
	// haas-tenant の偽物：持ち主は owner。admin はどのインスタンスも操作できる
	ten := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.tenantCalls.Add(1)
		h.mu.Lock()
		status, down, key := h.status, h.tenantDown, h.key
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case down:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case r.Header.Get("Authorization") != "Bearer "+ctlToken:
			w.WriteHeader(http.StatusUnauthorized)
			return
		case r.URL.Path != "/v1/instances/"+instID+"/control":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"インスタンスが見つかりません"}}`))
			return
		case r.URL.Query().Get("actor_role") == "user" && r.URL.Query().Get("actor_id") != owner:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"持ち主ではありません"}}`))
			return
		case status != "running" && status != "updating":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_state","message":"稼働中ではありません"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"headscale_id": "acme", "status": status, "base_url": h.hs.srv.URL, "api_key": key})
	}))
	t.Cleanup(ten.Close)
	log := slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	authz := tenant.New(ten.URL, ctlToken, 2*time.Second, 30*time.Second, nil)
	opts.Now = h.clock
	api := New(authz, headscale.New(2*time.Second), Tokens{UserPortal: userToken, AdminPortal: adminToken}, log, opts)
	h.srv = httptest.NewServer(api)
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) setStatus(s string) {
	h.mu.Lock()
	h.status = s
	h.mu.Unlock()
}

type resp struct {
	status int
	header http.Header
	raw    string
	body   map[string]any
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (r resp) field(name string) string {
	e, _ := r.body["error"].(map[string]any)
	f, _ := e["fields"].(map[string]any)
	s, _ := f[name].(string)
	return s
}

// call は haas-control を呼ぶ。body が string ならそのまま、それ以外は JSON にする。
func (h *harness) call(method, path, token string, body any) resp {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, err := http.NewRequest(method, h.srv.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// テストの都合で、ServeMux の 301 をたどらないクライアントを使う
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	r := resp{status: res.StatusCode, header: res.Header, raw: string(raw)}
	_ = json.Unmarshal(raw, &r.body)
	return r
}

const base = "/v1/instances/" + instID + "/hs"
const asUser = "?actor_id=" + owner + "&actor_role=user"

func actor(m map[string]any) map[string]any {
	m["actor_id"] = owner
	m["actor_role"] = "user"
	return m
}

func mustJSON(t *testing.T, raw string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		t.Fatalf("JSON を読めません: %v: %s", err, raw)
	}
}

func TestHealth(t *testing.T) {
	h := newHarness(t, nil)
	if r := h.call("GET", "/healthz", "", nil); r.status != 200 {
		t.Errorf("healthz: %d", r.status)
	}
	if r := h.call("GET", "/readyz", "", nil); r.status != 503 {
		// 偽の haas-tenant は /healthz を持たない（404）ので unavailable
		t.Errorf("readyz: %d", r.status)
	}
}

func TestTokensAndActor(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)

	if r := h.call("GET", base+"/users"+asUser, "", nil); r.status != 401 || r.errCode() != "unauthorized" {
		t.Errorf("トークンなし: %d %s", r.status, r.raw)
	}
	if r := h.call("GET", base+"/users"+asUser, "wrong", nil); r.status != 401 {
		t.Errorf("違うトークン: %d", r.status)
	}
	if r := h.call("GET", base+"/users"+asUser, ctlToken, nil); r.status != 401 {
		t.Errorf("haas-tenant 用のトークンでは通さない: %d", r.status)
	}
	// user-portal のトークンでは admin を名乗れない
	if r := h.call("GET", base+"/users?actor_id=x&actor_role=admin", userToken, nil); r.status != 403 || r.errCode() != "forbidden" {
		t.Errorf("user トークンで admin: %d %s", r.status, r.raw)
	}
	if r := h.call("GET", base+"/users?actor_id=x&actor_role=admin", adminToken, nil); r.status != 200 {
		t.Errorf("admin トークンで admin: %d %s", r.status, r.raw)
	}
	if r := h.call("GET", base+"/users"+asUser, adminToken, nil); r.status != 200 {
		t.Errorf("admin トークンで user: %d %s", r.status, r.raw)
	}
	// 操作者の検査
	if r := h.call("GET", base+"/users", userToken, nil); r.status != 422 || r.field("actor_id") == "" || r.field("actor_role") == "" {
		t.Errorf("操作者なし: %d %s", r.status, r.raw)
	}
	if r := h.call("GET", base+"/users?actor_id=u&actor_role=owner", userToken, nil); r.status != 422 || r.field("actor_role") == "" {
		t.Errorf("役割の誤り: %d %s", r.status, r.raw)
	}
	if r := h.call("GET", base+"/users?actor_id="+strings.Repeat("a", 65)+"&actor_role=user", userToken, nil); r.status != 422 || r.field("actor_id") == "" {
		t.Errorf("長すぎる actor_id: %d %s", r.status, r.raw)
	}
	// 本文の操作者が問い合わせより優先される
	if r := h.call("POST", base+"/users"+"?actor_id=someone-else&actor_role=user", userToken, actor(map[string]any{"name": "!"})); r.status != 422 || r.field("name") == "" {
		t.Errorf("本文の操作者: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/users", userToken, `{"actor_id":`); r.status != 400 || r.errCode() != "invalid_json" {
		t.Errorf("壊れた JSON: %d %s", r.status, r.raw)
	}
}

func TestPermissions(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)

	r := h.call("GET", base+"/users?actor_id=intruder&actor_role=user", userToken, nil)
	if r.status != 403 || r.errCode() != "forbidden" {
		t.Errorf("他人: %d %s", r.status, r.raw)
	}
	r = h.call("POST", base+"/users", userToken, map[string]any{"actor_id": "intruder", "actor_role": "user", "name": "bob"})
	if r.status != 403 || r.errCode() != "forbidden" {
		t.Errorf("他人の作成: %d %s", r.status, r.raw)
	}
	r = h.call("GET", "/v1/instances/01J9Q7W2D7M1V6G4X3T5R8N0PC/hs/users"+asUser, userToken, nil)
	if r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("ないインスタンス: %d %s", r.status, r.raw)
	}
	for _, st := range []string{"provisioning", "failed", "deleting"} {
		h.setStatus(st)
		r = h.call("GET", base+"/users"+asUser, userToken, nil)
		if r.status != 409 || r.errCode() != "not_running" {
			t.Errorf("%s: %d %s", st, r.status, r.raw)
		}
	}
	// haas-tenant は updating を 200 で返すが、Headscale は再起動中なので 409
	h.setStatus("updating")
	r = h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 409 || r.errCode() != "not_running" || !strings.Contains(r.raw, "updating") {
		t.Errorf("updating: %d %s", r.status, r.raw)
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("権限がないときに Headscale を呼んだ: %+v", calls)
	}

	// haas-tenant に届かない
	h.mu.Lock()
	h.tenantDown = true
	h.mu.Unlock()
	r = h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 502 || r.errCode() != "tenant_unavailable" {
		t.Errorf("haas-tenant に届かない: %d %s", r.status, r.raw)
	}
}

func TestAuthCache(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	for range 3 {
		if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 200 {
			t.Fatalf("%d %s", r.status, r.raw)
		}
	}
	if n := h.tenantCalls.Load(); n != 1 {
		t.Errorf("30 秒以内は haas-tenant に 1 回だけ問い合わせるはず: %d", n)
	}
}

// 運営用のキーが Headscale に断られたとき（利用者が自分の API キーで失効・削除した場合など）
func TestOperatorKeyRejected(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 200 {
		t.Fatalf("%d %s", r.status, r.raw)
	}
	h.hs.take()
	tenantBefore := h.tenantCalls.Load()

	// キーが失効した：受け取り直しても同じキーなので operator_key_rejected
	h.hs.mu.Lock()
	h.hs.accept = ""
	h.hs.mu.Unlock()
	r := h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 502 || r.errCode() != "operator_key_rejected" {
		t.Fatalf("401: %d %s", r.status, r.raw)
	}
	if calls := h.hs.take(); len(calls) != 1 {
		t.Errorf("同じキーではやり直さないはず: %+v", calls)
	}
	if n := h.tenantCalls.Load() - tenantBefore; n != 1 {
		t.Errorf("401 のあとに haas-tenant から 1 回受け取り直すはず: %d", n)
	}
	// 30 秒のあいだは Headscale を呼ばずに operator_key_rejected を返す。ログは 1 回だけ
	for range 5 {
		r = h.call("GET", base+"/users"+asUser, userToken, nil)
		if r.status != 502 || r.errCode() != "operator_key_rejected" {
			t.Fatalf("期間中: %d %s", r.status, r.raw)
		}
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("期間中に Headscale を呼んだ: %+v", calls)
	}
	if n := strings.Count(h.logs.String(), "運営用の API キーを受け付けません"); n != 1 {
		t.Errorf("エラーのログは 1 回にまとめるはず: %d 回", n)
	}
	// 30 秒たつと 1 回だけ試し直す（まだ断られるので、また operator_key_rejected。ログも期間ごとに 1 回）
	h.advance(OperatorKeyRetryInterval + time.Second)
	r = h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 502 || r.errCode() != "operator_key_rejected" || len(h.hs.take()) != 1 {
		t.Errorf("期間のあと: %d %s", r.status, r.raw)
	}
	if n := strings.Count(h.logs.String(), "運営用の API キーを受け付けません"); n != 2 {
		t.Errorf("ログは期間ごとに 1 回: %d 回", n)
	}

	// 接続を直した（reconfigure でキーを作り直した）：期間中でも、新しいキーならすぐに呼ぶ
	const newKey = "hskey-api-NEWOPERATOR1-newsecretnewsecretnewsecretnewsecretnewsecretnewsecretnewsecret0"
	h.mu.Lock()
	h.key = newKey
	h.mu.Unlock()
	h.hs.mu.Lock()
	h.hs.accept = newKey
	h.hs.mu.Unlock()
	r = h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 200 {
		t.Fatalf("作り直したあと: %d %s", r.status, r.raw)
	}
	if calls := h.hs.take(); len(calls) != 1 || calls[0].Auth != "Bearer "+newKey {
		t.Errorf("新しいキーで呼ぶはず: %+v", calls)
	}
	if strings.Contains(h.logs.String(), "newsecret") || strings.Contains(h.logs.String(), "operatorsecret") {
		t.Error("ログにキーが出ている")
	}
}

// 覚えていた古いキーで 401 になったが、haas-tenant にはもう新しいキーがある：受け取り直して 1 回だけやり直す
func TestOperatorKeyRefreshed(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("POST /api/v1/user", 200, `{"user":`+hsUser+`}`)
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	h.call("GET", base+"/users"+asUser, userToken, nil) // 古いキーを覚えさせる
	h.hs.take()
	const newKey = "hskey-api-NEWOPERATOR1-newsecretnewsecretnewsecretnewsecretnewsecretnewsecretnewsecret0"
	h.mu.Lock()
	h.key = newKey
	h.mu.Unlock()
	h.hs.mu.Lock()
	h.hs.accept = newKey
	h.hs.mu.Unlock()
	r := h.call("POST", base+"/users", userToken, actor(map[string]any{"name": "alice"}))
	if r.status != 201 {
		t.Fatalf("受け取り直してやり直すはず: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	if len(calls) != 2 || calls[0].Auth != "Bearer "+opKey || calls[1].Auth != "Bearer "+newKey {
		t.Errorf("古いキーで 1 回、新しいキーで 1 回: %+v", calls)
	}
	// 受け取り直したとき running でなくなっていたら 409
	h.hs.mu.Lock()
	h.hs.accept = ""
	h.hs.mu.Unlock()
	h.setStatus("updating")
	h.mu.Lock()
	h.key = opKey
	h.mu.Unlock()
	// キャッシュには newKey の running が残っている
	r = h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 409 || r.errCode() != "not_running" {
		t.Errorf("受け取り直したら updating: %d %s", r.status, r.raw)
	}
}

// Headscale を同時に呼ぶ数を絞る（インスタンスごとの枠が埋まったら、待ちの時間のあと 429）
func TestConcurrencyLimit(t *testing.T) {
	h := newHarnessOpts(t, Options{MaxConcurrent: 3, MaxConcurrentPerInstance: 2, QueueWait: 300 * time.Millisecond})
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	h.call("GET", base+"/users"+asUser, userToken, nil) // 権限の結果を覚えさせる
	hold := make(chan struct{})
	h.hs.mu.Lock()
	h.hs.hold = hold
	h.hs.mu.Unlock()

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range 2 {
		wg.Go(func() { statuses[i] = h.call("GET", base+"/users"+asUser, userToken, nil).status })
	}
	deadline := time.Now().Add(5 * time.Second)
	for h.hs.inflight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	r := h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 429 || r.errCode() != "too_many_requests" || r.header.Get("Retry-After") == "" || time.Since(start) < 250*time.Millisecond {
		t.Errorf("枠が空かないとき: %d %s（%v）", r.status, r.raw, time.Since(start))
	}
	close(hold)
	wg.Wait()
	if statuses[0] != 200 || statuses[1] != 200 {
		t.Errorf("枠の中の要求: %v", statuses)
	}
	if p := h.hs.peak.Load(); p != 2 {
		t.Errorf("同時に Headscale に届いた数: %d（期待 2）", p)
	}
}

// 応答が大きすぎる Headscale は 502
func TestUpstreamTooLarge(t *testing.T) {
	h := newHarness(t, nil)
	big := `{"nodes":[` + strings.Repeat(hsNode1+",", headscale.MaxResponse/len(hsNode1)+1) + hsNode1 + `]}`
	h.hs.on("GET /api/v1/node", 200, big)
	r := h.call("GET", base+"/nodes"+asUser, userToken, nil)
	if r.status != 502 || r.errCode() != "upstream_unavailable" || !strings.Contains(r.raw, "大きすぎる") {
		t.Errorf("大きすぎる応答: %d %s", r.status, r.raw)
	}
}

func TestUsers(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 200, `{"users":[`+hsUser+`]}`)
	h.hs.on("POST /api/v1/user", 200, `{"user":`+hsUser+`}`)
	h.hs.on("POST /api/v1/user/1/rename/alice2", 200, `{"user":`+strings.Replace(hsUser, `"alice"`, `"alice2"`, 1)+`}`)
	h.hs.on("DELETE /api/v1/user/1", 200, `{}`)

	r := h.call("GET", base+"/users"+asUser, userToken, nil)
	var list struct {
		Items []userOut `json:"items"`
	}
	mustJSON(t, r.raw, &list)
	if r.status != 200 || len(list.Items) != 1 || list.Items[0].ID != "1" || list.Items[0].DisplayName != "Alice" ||
		*list.Items[0].CreatedAt != "2026-11-30T09:41:20Z" {
		t.Errorf("一覧: %d %s", r.status, r.raw)
	}

	r = h.call("POST", base+"/users", userToken, actor(map[string]any{"name": "alice", "display_name": "Alice", "email": "a@example.com"}))
	if r.status != 201 || r.body["user"] == nil {
		t.Errorf("作成: %d %s", r.status, r.raw)
	}
	// 新しい名前は new_name（name でも受け付ける）
	r = h.call("POST", base+"/users/1/rename", userToken, actor(map[string]any{"name": "alice2"}))
	if r.status != 200 || !strings.Contains(r.raw, `"name":"alice2"`) {
		t.Errorf("改名: %d %s", r.status, r.raw)
	}
	r = h.call("DELETE", base+"/users/1"+asUser, userToken, nil)
	if r.status != 204 {
		t.Errorf("削除: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	want := []hsReq{
		{Method: "GET", Path: "/api/v1/user"},
		{Method: "POST", Path: "/api/v1/user", Body: `{"displayName":"Alice","email":"a@example.com","name":"alice"}`},
		{Method: "POST", Path: "/api/v1/user/1/rename/alice2"},
		{Method: "DELETE", Path: "/api/v1/user/1"},
	}
	if len(calls) != len(want) {
		t.Fatalf("Headscale への要求: %+v", calls)
	}
	for i, w := range want {
		c := calls[i]
		if c.Method != w.Method || c.Path != w.Path || c.Body != w.Body || c.Auth != "Bearer "+opKey {
			t.Errorf("%d 番目の要求が違う: %+v", i, c)
		}
	}

	// 入力の誤りは Headscale に送らない
	for _, name := range []string{"", "a", "1abc", "a/b", "../x", "a@b@c", "名前", strings.Repeat("a", 64), "http://evil"} {
		r = h.call("POST", base+"/users", userToken, actor(map[string]any{"name": name}))
		if r.status != 422 || r.field("name") == "" {
			t.Errorf("名前 %q: %d %s", name, r.status, r.raw)
		}
	}
	r = h.call("POST", base+"/users", userToken, actor(map[string]any{"name": "bob", "email": "no-at"}))
	if r.status != 422 || r.field("email") == "" {
		t.Errorf("メール: %d %s", r.status, r.raw)
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("入力の誤りを Headscale に送った: %+v", calls)
	}

	// Headscale の断り
	h.hs.on("POST /api/v1/user", 500, `{"code":13,"message":"creating user: creating user: constraint failed: UNIQUE constraint failed: users.name (2067)","details":[]}`)
	r = h.call("POST", base+"/users", userToken, actor(map[string]any{"name": "alice"}))
	if r.status != 422 || r.errCode() != "upstream_rejected" || !strings.Contains(r.raw, "UNIQUE") {
		t.Errorf("重複: %d %s", r.status, r.raw)
	}
	h.hs.on("DELETE /api/v1/user/99", 500, `{"code":2,"message":"user not found","details":[]}`)
	r = h.call("DELETE", base+"/users/99"+asUser, userToken, nil)
	if r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("ないユーザー: %d %s", r.status, r.raw)
	}
}

func TestNodes(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/node", 200, `{"nodes":[`+hsNode1+`,`+hsNodeTagged+`]}`)
	h.hs.on("GET /api/v1/node/1", 200, `{"node":`+hsNode1+`}`)
	h.hs.on("POST /api/v1/node/1/rename/one-renamed", 200, `{"node":`+hsNode1+`}`)
	h.hs.on("POST /api/v1/node/1/tags", 200, `{"node":`+hsNodeTagged+`}`)
	h.hs.on("POST /api/v1/node/1/approve_routes", 200, `{"node":`+hsNode1+`}`)
	h.hs.on("POST /api/v1/node/1/expire", 200, `{"node":`+hsNode1+`}`)
	h.hs.on("DELETE /api/v1/node/1", 200, `{}`)
	h.hs.on("GET /api/v1/user", 200, `{"users":[`+hsUser+`]}`)
	h.hs.on("POST /api/v1/auth/register", 200, `{"node":`+hsNode1+`}`)

	r := h.call("GET", base+"/nodes"+asUser, userToken, nil)
	var list struct {
		Items []nodeOut `json:"items"`
	}
	mustJSON(t, r.raw, &list)
	if r.status != 200 || len(list.Items) != 2 {
		t.Fatalf("一覧: %d %s", r.status, r.raw)
	}
	n := list.Items[0]
	if n.ID != "1" || n.Name != "one-renamed" || n.Hostname != "ts-one" || n.User == nil || n.User.Name != "alice" || !n.Online ||
		n.Expiry != nil || n.Expired || n.RegisterMethod != "auth_key" || len(n.AvailableRoutes) != 1 || n.ApprovedRoutes == nil ||
		*n.LastSeen != "2026-11-30T09:41:55Z" || len(n.IPAddresses) != 2 {
		t.Errorf("端末 1: %+v", n)
	}
	n = list.Items[1]
	if n.User != nil || n.Tags[0] != "tag:srv" || !n.Expired || n.LastSeen != nil || n.RegisterMethod != "cli" || n.ApprovedRoutes == nil {
		t.Errorf("タグの付いた端末: %+v", n)
	}

	if r := h.call("GET", base+"/nodes/1"+asUser, userToken, nil); r.status != 200 || r.body["node"] == nil {
		t.Errorf("取得: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/1/rename", userToken, actor(map[string]any{"new_name": "one-renamed"})); r.status != 200 {
		t.Errorf("改名: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/1/tags", userToken, actor(map[string]any{"tags": []string{"tag:srv", "tag:srv"}})); r.status != 200 {
		t.Errorf("タグ: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/1/routes", userToken, actor(map[string]any{"routes": []string{"10.99.0.0/24", "0.0.0.0/0"}})); r.status != 200 {
		t.Errorf("経路: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/1/routes", userToken, actor(map[string]any{"routes": []string{}})); r.status != 200 {
		t.Errorf("経路の取り消し: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/1/expire", userToken, actor(map[string]any{})); r.status != 200 {
		t.Errorf("失効: %d %s", r.status, r.raw)
	}
	if r := h.call("DELETE", base+"/nodes/1"+asUser, userToken, nil); r.status != 204 {
		t.Errorf("削除: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/nodes/register", userToken, actor(map[string]any{"user_id": 1, "auth_id": "hskey-authreq-2Xf44MANHhweaQr8tPsMzYtn"})); r.status != 200 || r.body["node"] == nil {
		t.Errorf("登録: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	wantBodies := map[string]string{
		"POST /api/v1/node/1/tags":               `{"tags":["tag:srv"]}`,
		"POST /api/v1/auth/register":             `{"authId":"hskey-authreq-2Xf44MANHhweaQr8tPsMzYtn","user":"alice"}`,
		"POST /api/v1/node/1/expire":             ``,
		"POST /api/v1/node/1/rename/one-renamed": ``,
	}
	var routesBodies []string
	for _, c := range calls {
		k := c.Method + " " + c.Path
		if w, ok := wantBodies[k]; ok && c.Body != w {
			t.Errorf("%s の本文: %s", k, c.Body)
		}
		if k == "POST /api/v1/node/1/approve_routes" {
			routesBodies = append(routesBodies, c.Body)
		}
		if k == "GET /api/v1/user" && c.Query != "id=1" {
			t.Errorf("登録の前にユーザーを ID で引くはず: %+v", c)
		}
	}
	if len(routesBodies) != 2 || routesBodies[0] != `{"routes":["10.99.0.0/24","0.0.0.0/0"]}` || routesBodies[1] != `{"routes":[]}` {
		t.Errorf("経路の本文: %v", routesBodies)
	}

	// 入力の誤り
	bad := []struct {
		path  string
		body  map[string]any
		field string
	}{
		{"/nodes/1/rename", map[string]any{"new_name": "Bad_Name"}, "new_name"},
		{"/nodes/1/rename", map[string]any{"new_name": "-x"}, "new_name"},
		{"/nodes/1/rename", map[string]any{"new_name": "a/../b"}, "new_name"},
		{"/nodes/1/tags", map[string]any{"tags": []string{"srv"}}, "tags"},
		{"/nodes/1/tags", map[string]any{"tags": []string{"tag:Upper"}}, "tags"},
		{"/nodes/1/tags", map[string]any{"tags": []string{}}, "tags"},
		{"/nodes/1/tags", map[string]any{}, "tags"},
		{"/nodes/1/routes", map[string]any{"routes": []string{"bogus"}}, "routes"},
		{"/nodes/1/routes", map[string]any{"routes": []string{"10.99.0.1/24"}}, "routes"},
		{"/nodes/1/routes", map[string]any{}, "routes"},
		{"/users/1/rename", map[string]any{"new_name": "../x"}, "new_name"},
		{"/users/1/rename", map[string]any{}, "new_name"},
		{"/nodes/register", map[string]any{"user_id": "x", "auth_id": "hskey-authreq-2Xf44MANHhweaQr8tPsMzYtn"}, "user_id"},
		{"/nodes/register", map[string]any{"user_id": 1, "auth_id": "hskey-authreq-../../../../../../apikey"}, "auth_id"},
		{"/nodes/register", map[string]any{"user_id": 1, "auth_id": "http://evil/"}, "auth_id"},
	}
	for _, b := range bad {
		r := h.call("POST", base+b.path, userToken, actor(b.body))
		if r.status != 422 || r.field(b.field) == "" {
			t.Errorf("%s %v: %d %s", b.path, b.body, r.status, r.raw)
		}
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("入力の誤りを Headscale に送った: %+v", calls)
	}

	// 登録：ないユーザー
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	r = h.call("POST", base+"/nodes/register", userToken, actor(map[string]any{"user_id": "5", "auth_id": "hskey-authreq-2Xf44MANHhweaQr8tPsMzYtn"}))
	if r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("ないユーザーで登録: %d %s", r.status, r.raw)
	}
	// Headscale の断りと見つからない
	h.hs.on("GET /api/v1/node/7", 404, `{"code":5,"message":"node not found","details":[]}`)
	if r := h.call("GET", base+"/nodes/7"+asUser, userToken, nil); r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("ない端末: %d %s", r.status, r.raw)
	}
	h.hs.on("POST /api/v1/node/1/tags", 400, `{"code":3,"message":"requested tags [tag:x] are invalid or not permitted","details":[]}`)
	if r := h.call("POST", base+"/nodes/1/tags", userToken, actor(map[string]any{"tags": []string{"tag:x"}})); r.status != 422 || r.errCode() != "upstream_rejected" ||
		!strings.Contains(r.raw, "not permitted") {
		t.Errorf("タグの断り: %d %s", r.status, r.raw)
	}
}

func TestPreAuthKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/preauthkey", 200, hsPAKList)
	h.hs.on("POST /api/v1/preauthkey", 200, `{"preAuthKey":{"user":`+hsUser+`,"id":"3","key":"`+authKey+`","reusable":true,"ephemeral":false,"used":false,"expiration":"2030-01-01T00:00:00Z","createdAt":"2026-11-30T09:41:21.979939708Z","aclTags":[]}}`)
	h.hs.on("POST /api/v1/preauthkey/expire", 200, `{}`)
	h.hs.on("DELETE /api/v1/preauthkey", 200, `{}`)

	r := h.call("GET", base+"/preauthkeys"+asUser, userToken, nil)
	var list struct {
		Items []preAuthKeyOut `json:"items"`
	}
	mustJSON(t, r.raw, &list)
	if r.status != 200 || len(list.Items) != 2 {
		t.Fatalf("一覧: %d %s", r.status, r.raw)
	}
	if k := list.Items[0]; k.KeyPrefix != "hskey-auth-lg4BWNOFpBEf-***" || k.Key != "" || k.User.ID != "1" || k.Expired || !k.Reusable {
		t.Errorf("キー 1: %+v", k)
	}
	if k := list.Items[1]; k.KeyPrefix != "" || k.User != nil || !k.Expired || !k.Used || k.Tags[0] != "tag:srv" {
		t.Errorf("キー 2: %+v", k)
	}
	if strings.Contains(r.raw, "legacyplaintextkey") {
		t.Error("古い形のキーの本体を一覧に出した")
	}

	r = h.call("POST", base+"/preauthkeys", userToken, actor(map[string]any{"user_id": "1", "reusable": true, "expiration": "2030-01-01T09:00:00+09:00", "tags": []string{}}))
	var created struct {
		PreAuthKey preAuthKeyOut `json:"pre_auth_key"`
	}
	mustJSON(t, r.raw, &created)
	if r.status != 201 || created.PreAuthKey.Key != authKey || created.PreAuthKey.KeyPrefix != "hskey-auth-lg4BWNOFpBEf-***" || created.PreAuthKey.ID != "3" {
		t.Errorf("作成: %d %s", r.status, r.raw)
	}
	// タグだけのキー（持ち主なし）
	r = h.call("POST", base+"/preauthkeys", userToken, actor(map[string]any{"ephemeral": true, "expiration": "2027-01-01T00:00:00Z", "tags": []string{"tag:srv"}}))
	if r.status != 201 {
		t.Errorf("タグだけ: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/preauthkeys/3/expire", userToken, actor(map[string]any{})); r.status != 204 {
		t.Errorf("失効: %d %s", r.status, r.raw)
	}
	if r := h.call("DELETE", base+"/preauthkeys/3"+asUser, userToken, nil); r.status != 204 {
		t.Errorf("削除: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	want := []hsReq{
		{Method: "GET", Path: "/api/v1/preauthkey"},
		{Method: "POST", Path: "/api/v1/preauthkey", Body: `{"aclTags":[],"ephemeral":false,"expiration":"2030-01-01T00:00:00Z","reusable":true,"user":"1"}`},
		{Method: "POST", Path: "/api/v1/preauthkey", Body: `{"aclTags":["tag:srv"],"ephemeral":true,"expiration":"2027-01-01T00:00:00Z","reusable":false}`},
		{Method: "POST", Path: "/api/v1/preauthkey/expire", Body: `{"id":"3"}`},
		{Method: "DELETE", Path: "/api/v1/preauthkey", Query: "id=3"},
	}
	if len(calls) != len(want) {
		t.Fatalf("Headscale への要求: %+v", calls)
	}
	for i, w := range want {
		c := calls[i]
		if c.Method != w.Method || c.Path != w.Path || c.Body != w.Body || c.Query != w.Query {
			t.Errorf("%d 番目の要求が違う: %+v", i, c)
		}
	}

	bad := []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"expiration": "2030-01-01T00:00:00Z"}, "user_id"},
		{map[string]any{"user_id": "1"}, "expiration"},
		{map[string]any{"user_id": "1", "expiration": "2026-11-30T09:59:59Z"}, "expiration"},
		{map[string]any{"user_id": "1", "expiration": "2040-01-01T00:00:00Z"}, "expiration"},
		{map[string]any{"user_id": "1", "expiration": "tomorrow"}, "expiration"},
		{map[string]any{"user_id": "0", "expiration": "2030-01-01T00:00:00Z"}, "user_id"},
		{map[string]any{"user_id": "1/../2", "expiration": "2030-01-01T00:00:00Z"}, "user_id"},
		{map[string]any{"user_id": "1", "expiration": "2030-01-01T00:00:00Z", "tags": []string{"srv"}}, "tags"},
	}
	for _, b := range bad {
		r := h.call("POST", base+"/preauthkeys", userToken, actor(b.body))
		if r.status != 422 || r.field(b.field) == "" {
			t.Errorf("%v: %d %s", b.body, r.status, r.raw)
		}
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("入力の誤りを Headscale に送った: %+v", calls)
	}
}

func TestAPIKeys(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/apikey", 200, hsAPIKeyList)
	h.hs.on("POST /api/v1/apikey", 200, `{"apiKey":"`+userAPIKy+`"}`)
	h.hs.on("POST /api/v1/apikey/expire", 200, `{}`)
	h.hs.on("DELETE /api/v1/apikey/5mB-HsPx5ViP", 200, `{}`)

	r := h.call("GET", base+"/apikeys"+asUser, userToken, nil)
	var list struct {
		Items []apiKeyOut `json:"items"`
	}
	mustJSON(t, r.raw, &list)
	if r.status != 200 || len(list.Items) != 2 {
		t.Fatalf("一覧: %d %s", r.status, r.raw)
	}
	if strings.Contains(r.raw, "OPERATORKEY1") {
		t.Error("運営用のキーが一覧に出た")
	}
	if k := list.Items[0]; k.ID != "2" || k.Prefix != "5mB-HsPx5ViP" || k.DisplayPrefix != "hskey-api-5mB-HsPx5ViP-***" || k.Expired || *k.LastSeen != "2026-11-30T09:43:00Z" {
		t.Errorf("キー 2: %+v", k)
	}
	if k := list.Items[1]; k.Prefix != "abcdefg" || k.DisplayPrefix != "abcdefg***" || !k.Expired {
		t.Errorf("古い形のキー: %+v", k)
	}

	r = h.call("POST", base+"/apikeys", userToken, actor(map[string]any{"expiration": "2030-01-01T00:00:00Z"}))
	var created struct {
		APIKey apiKeyOut `json:"api_key"`
	}
	mustJSON(t, r.raw, &created)
	if r.status != 201 || created.APIKey.Key != userAPIKy || created.APIKey.ID != "2" || created.APIKey.Prefix != "5mB-HsPx5ViP" {
		t.Errorf("作成: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/apikeys/5mB-HsPx5ViP/expire", userToken, actor(map[string]any{})); r.status != 204 {
		t.Errorf("失効: %d %s", r.status, r.raw)
	}
	// 一覧の伏せた形でも受け付ける
	if r := h.call("DELETE", base+"/apikeys/hskey-api-5mB-HsPx5ViP-***"+asUser, userToken, nil); r.status != 204 {
		t.Errorf("削除: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	if len(calls) != 5 || calls[1].Body != `{"expiration":"2030-01-01T00:00:00Z"}` || calls[3].Body != `{"prefix":"5mB-HsPx5ViP"}` || calls[4].Path != "/api/v1/apikey/5mB-HsPx5ViP" {
		t.Errorf("Headscale への要求: %+v", calls)
	}

	// 運営用のキーは失効も削除もさせない（無いものとして 404）
	for _, p := range []string{"OPERATORKEY1", "hskey-api-OPERATORKEY1-***"} {
		if r := h.call("POST", base+"/apikeys/"+p+"/expire", userToken, actor(map[string]any{})); r.status != 404 {
			t.Errorf("運営用のキーの失効: %d %s", r.status, r.raw)
		}
		if r := h.call("DELETE", base+"/apikeys/"+p+asUser, userToken, nil); r.status != 404 {
			t.Errorf("運営用のキーの削除: %d %s", r.status, r.raw)
		}
	}
	// 管理者でも同じ
	if r := h.call("DELETE", base+"/apikeys/OPERATORKEY1?actor_id=admin-1&actor_role=admin", adminToken, nil); r.status != 404 {
		t.Errorf("管理者による運営用のキーの削除: %d %s", r.status, r.raw)
	}
	for _, p := range []string{"..", "short", "OPERATORKEY1%2F..", "a%2Fb%2Fc%2Fd%2Fe%2Ff"} {
		if r := h.call("DELETE", base+"/apikeys/"+p+asUser, userToken, nil); r.status != 404 {
			t.Errorf("接頭辞 %q: %d %s", p, r.status, r.raw)
		}
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("運営用のキーや不正な接頭辞で Headscale を呼んだ: %+v", calls)
	}
	h.hs.on("DELETE /api/v1/apikey/nonexist1234", 500, `{"code":2,"message":"record not found","details":[]}`)
	if r := h.call("DELETE", base+"/apikeys/nonexist1234"+asUser, userToken, nil); r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("ないキー: %d %s", r.status, r.raw)
	}
	if r := h.call("POST", base+"/apikeys", userToken, actor(map[string]any{"expiration": "2020-01-01T00:00:00Z"})); r.status != 422 || r.field("expiration") == "" {
		t.Errorf("過去の期限: %d %s", r.status, r.raw)
	}
}

func TestPolicy(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/policy", 500, `{"code":2,"message":"loading ACL from database: acl policy not found","details":[]}`)
	r := h.call("GET", base+"/policy"+asUser, userToken, nil)
	if r.status != 200 || r.raw != `{"policy":"","updated_at":null,"stored":false}`+"\n" {
		t.Errorf("まだないポリシー: %d %s", r.status, r.raw)
	}
	const pol = "// SECRET-POLICY-MARKER\n{\"acls\":[{\"action\":\"accept\",\"src\":[\"*\"],\"dst\":[\"*:*\"]}],}"
	saved := `{"policy":` + jsonString(pol) + `,"updatedAt":"2026-11-30T09:42:17.288805387Z"}`
	h.hs.on("GET /api/v1/policy", 200, saved)
	h.hs.on("PUT /api/v1/policy", 200, saved)
	h.hs.on("POST /api/v1/policy/check", 200, `{}`)
	h.hs.take()

	r = h.call("GET", base+"/policy"+asUser, userToken, nil)
	if r.status != 200 || r.body["policy"] != pol || r.body["updated_at"] != "2026-11-30T09:42:17Z" || r.body["stored"] != true {
		t.Errorf("取得: %d %s", r.status, r.raw)
	}
	r = h.call("POST", base+"/policy/check", userToken, actor(map[string]any{"policy": pol}))
	if r.status != 200 || r.body["valid"] != true {
		t.Errorf("確かめる: %d %s", r.status, r.raw)
	}
	r = h.call("PUT", base+"/policy", userToken, actor(map[string]any{"policy": pol}))
	if r.status != 200 || r.body["policy"] != pol {
		t.Errorf("保存: %d %s", r.status, r.raw)
	}
	calls := h.hs.take()
	if len(calls) != 4 || calls[2].Method != "POST" || calls[2].Path != "/api/v1/policy/check" || calls[3].Method != "PUT" ||
		calls[3].Body != `{"policy":`+jsonString(pol)+`}` {
		t.Errorf("保存の前に確かめるはず: %+v", calls)
	}

	// 空や全許可に落ちるポリシーは、Headscale に送らずに断る
	for _, p := range []string{"", "   \n\t", "{}", "// only comment\n{}", `{"acls": null}`, `{"groups":{"group:a":["alice@"]}}`} {
		for _, m := range []string{"PUT /policy", "POST /policy/check"} {
			method, path, _ := strings.Cut(m, " ")
			r := h.call(method, base+path, userToken, actor(map[string]any{"policy": p}))
			if r.status != 422 || r.errCode() != "validation_failed" || r.field("policy") == "" {
				t.Errorf("%s %q: %d %s", m, p, r.status, r.raw)
			}
		}
	}
	if r := h.call("PUT", base+"/policy", userToken, actor(map[string]any{})); r.status != 422 || r.field("policy") == "" {
		t.Errorf("policy なし: %d %s", r.status, r.raw)
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("空のポリシーを Headscale に送った: %+v", calls)
	}
	// すべて止める（acls が空の配列）と grants だけは通す
	for _, p := range []string{`{"acls": []}`, `{"grants":[{"src":["*"],"dst":["*"],"ip":["*"]}]}`} {
		if r := h.call("POST", base+"/policy/check", userToken, actor(map[string]any{"policy": p})); r.status != 200 {
			t.Errorf("%q: %d %s", p, r.status, r.raw)
		}
	}
	h.hs.take()

	// 確かめに通らなければ保存しない
	h.hs.on("POST /api/v1/policy/check", 400, `{"code":3,"message":"parsing policy: parsing HuJSON: hujson: line 1, column 2: invalid literal: bad","details":[]}`)
	r = h.call("PUT", base+"/policy", userToken, actor(map[string]any{"policy": "{bad"}))
	if r.status != 422 || r.errCode() != "upstream_rejected" || !strings.Contains(r.raw, "invalid literal") {
		t.Errorf("確かめに通らない: %d %s", r.status, r.raw)
	}
	calls = h.hs.take()
	if len(calls) != 1 || calls[0].Path != "/api/v1/policy/check" {
		t.Errorf("確かめに通らないのに保存した: %+v", calls)
	}

	// 大きさの上限
	big := `{"acls":[],"x":"` + strings.Repeat("a", MaxPolicyBytes) + `"}`
	if r := h.call("PUT", base+"/policy", userToken, actor(map[string]any{"policy": big})); r.status != 422 || r.field("policy") == "" {
		t.Errorf("512KiB を超えるポリシー: %d", r.status)
	}
	huge := `{"actor_id":"user-1","actor_role":"user","policy":"` + strings.Repeat("a", maxPolicyBody) + `"}`
	if r := h.call("PUT", base+"/policy", userToken, huge); r.status != 413 || r.errCode() != "body_too_large" {
		t.Errorf("大きすぎる本文: %d", r.status)
	}
	if r := h.call("POST", base+"/users", userToken, `{"name":"`+strings.Repeat("a", maxBody)+`"}`); r.status != 413 {
		t.Errorf("大きすぎる本文（ほかの経路は 64KiB）: %d", r.status)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// パスに細工をしても、別の経路や別の宛先に届かないこと
func TestPathTricks(t *testing.T) {
	h := newHarness(t, nil)
	paths := []struct{ method, path string }{
		{"GET", "/v1/instances/" + instID + "/hs/nodes/../users" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/..%2F..%2Fuser" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/1%2F..%2F2" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/http:%2F%2Fevil.example%2F" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/-1" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/01" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/99999999999999999999999" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/nodes/1%3Fx=1" + asUser},
		{"DELETE", "/v1/instances/" + instID + "/hs/users/1%23frag" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/./users" + asUser},
		{"GET", "/v1/instances/" + instID + "//hs/users" + asUser},
		{"GET", "/v1/instances/..%2F..%2Fadmin/hs/users" + asUser},
		{"GET", "/v1/instances/" + strings.ToLower(instID) + "/hs/users" + asUser},
		{"GET", "/v1/instances/" + instID + "x/hs/users" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/users/1" + asUser},
		{"GET", "/v1/instances/" + instID + "/hs/debug/node" + asUser},
		{"POST", "/v1/instances/" + instID + "/hs/node/backfillips" + asUser},
		{"DELETE", "/v1/instances/" + instID + "/hs/preauthkeys/1%2F..%2F..%2Fapikey%2FOPERATORKEY1" + asUser},
	}
	for _, p := range paths {
		r := h.call(p.method, p.path, userToken, nil)
		if r.status != 404 && r.status != 405 {
			t.Errorf("%s %s: %d %s", p.method, p.path, r.status, r.raw)
		}
	}
	if calls := h.hs.take(); len(calls) != 0 {
		t.Errorf("細工したパスで Headscale を呼んだ: %+v", calls)
	}
	if n := h.tenantCalls.Load(); n != 0 {
		t.Errorf("細工したパスで haas-tenant を呼んだ: %d", n)
	}
}

func TestUpstreamUnavailable(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("GET /api/v1/user", 502, `<html>bad gateway</html>`)
	if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 502 || r.errCode() != "upstream_unavailable" {
		t.Errorf("HTML の 502: %d %s", r.status, r.raw)
	}
	h.hs.on("GET /api/v1/user", 503, `{"code":14,"message":"unavailable","details":[]}`)
	if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 502 || r.errCode() != "upstream_unavailable" {
		t.Errorf("Unavailable: %d %s", r.status, r.raw)
	}
	h.hs.on("GET /api/v1/user", 200, `not json`)
	if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 502 || r.errCode() != "upstream_unavailable" {
		t.Errorf("読めない応答: %d %s", r.status, r.raw)
	}
	h.hs.srv.Close()
	if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 502 || r.errCode() != "upstream_unavailable" {
		t.Errorf("届かない: %d %s", r.status, r.raw)
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	h := newHarness(t, ratelimit.New(60, 2, func() time.Time { return now }))
	h.hs.on("GET /api/v1/user", 200, `{"users":[]}`)
	for i := range 2 {
		if r := h.call("GET", base+"/users"+asUser, userToken, nil); r.status != 200 {
			t.Fatalf("%d 回目: %d", i+1, r.status)
		}
	}
	r := h.call("GET", base+"/users"+asUser, userToken, nil)
	if r.status != 429 || r.errCode() != "too_many_requests" || r.header.Get("Retry-After") != "1" {
		t.Errorf("3 回目: %d %s %q", r.status, r.raw, r.header.Get("Retry-After"))
	}
	// 操作者ごとに数える
	if r := h.call("GET", base+"/users?actor_id=admin-1&actor_role=admin", adminToken, nil); r.status != 200 {
		t.Errorf("別の操作者: %d", r.status)
	}
}

// ログにキーの本体、Authorization、ポリシーの全文を出さないこと
func TestLogsHaveNoSecrets(t *testing.T) {
	h := newHarness(t, nil)
	h.hs.on("POST /api/v1/preauthkey", 200, `{"preAuthKey":{"id":"3","key":"`+authKey+`","expiration":"2030-01-01T00:00:00Z","aclTags":[]}}`)
	h.hs.on("POST /api/v1/apikey", 200, `{"apiKey":"`+userAPIKy+`"}`)
	h.hs.on("GET /api/v1/apikey", 200, hsAPIKeyList)
	h.hs.on("POST /api/v1/policy/check", 400, `{"code":3,"message":"SECRET-POLICY-MARKER is bad","details":[]}`)
	h.hs.on("GET /api/v1/node", 401, "Unauthorized")

	h.call("POST", base+"/preauthkeys", userToken, actor(map[string]any{"user_id": "1", "expiration": "2030-01-01T00:00:00Z"}))
	h.call("POST", base+"/apikeys", userToken, actor(map[string]any{"expiration": "2030-01-01T00:00:00Z"}))
	h.call("PUT", base+"/policy", userToken, actor(map[string]any{"policy": `{"acls":[], "x": "SECRET-POLICY-MARKER"}`}))
	h.call("GET", base+"/nodes"+asUser, userToken, nil)
	h.call("GET", base+"/users"+asUser, "wrong-token-SECRET", nil)

	logs := h.logs.String()
	if !strings.Contains(logs, `"msg":"request"`) {
		t.Fatalf("アクセスログがない: %s", logs)
	}
	for _, s := range []string{opKey, "operatorsecret", authKey, "2Bx-Vue2ruujbIElyzdnpK", userAPIKy, "usersecret", "Bearer", userToken, adminToken, ctlToken, "SECRET-POLICY-MARKER", "SECRET"} {
		if strings.Contains(logs, s) {
			t.Errorf("ログに %q が出ている", s)
		}
	}
}
