//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/httpapi"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/tenant"
)

// 環境変数（make test-integration が渡す）
//
//	HAAS_CONTROL_TEST_HEADSCALE_URL  試験用の Headscale（ホストから見た URL）
//	HAAS_CONTROL_TEST_API_KEY        その Headscale の運営用の API キー（コンテナの中で作ったもの。ログに出さない）
//	HAAS_CONTROL_TEST_NETWORK        Tailscale のコンテナをつなぐ docker の網（空なら端末の試験を飛ばす）
//	HAAS_CONTROL_TEST_LOGIN_SERVER   網の中から見た Headscale の URL
//	HAAS_CONTROL_TEST_TS_IMAGE       Tailscale のイメージ
//	HAAS_CONTROL_TEST_PREFIX         作るコンテナの名前の頭
//	HAAS_CONTROL_TEST_HEADSCALE_CONTAINER  Headscale のコンテナの名前（運営用のキーの作り直しに使う。空なら飛ばす）
const (
	instID     = "01J9Q7W2D7M1V6G4X3T5R8N0PB"
	owner      = "user-1"
	userToken  = "it-user-portal-token"
	adminToken = "it-admin-portal-token"
	ctlToken   = "it-control-token"
)

type env struct {
	t        *testing.T
	srv      *httptest.Server
	hsURL    string
	opKey    string
	logs     *syncBuffer
	mu       sync.Mutex
	status   string
	network  string
	login    string
	tsImage  string
	prefix   string
	tenantN  int
	hsClient *http.Client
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

func setup(t *testing.T) *env {
	e := &env{
		t: t, hsURL: os.Getenv("HAAS_CONTROL_TEST_HEADSCALE_URL"), opKey: os.Getenv("HAAS_CONTROL_TEST_API_KEY"),
		network: os.Getenv("HAAS_CONTROL_TEST_NETWORK"), login: os.Getenv("HAAS_CONTROL_TEST_LOGIN_SERVER"),
		tsImage: os.Getenv("HAAS_CONTROL_TEST_TS_IMAGE"), prefix: os.Getenv("HAAS_CONTROL_TEST_PREFIX"),
		status: "running", logs: &syncBuffer{}, hsClient: &http.Client{Timeout: 10 * time.Second},
	}
	if e.hsURL == "" || e.opKey == "" {
		t.Skip("HAAS_CONTROL_TEST_HEADSCALE_URL と HAAS_CONTROL_TEST_API_KEY がないので飛ばします（make test-integration で回す）")
	}
	if e.prefix == "" {
		e.prefix = "haas-control-test"
	}
	// haas-tenant の偽物（持ち主は owner。状態は e.status）
	ten := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.tenantN++
		status, opKey := e.status, e.opKey
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Header.Get("Authorization") != "Bearer "+ctlToken:
			w.WriteHeader(401)
		case r.URL.Path != "/v1/instances/"+instID+"/control":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"見つかりません"}}`))
		case r.URL.Query().Get("actor_role") == "user" && r.URL.Query().Get("actor_id") != owner:
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"持ち主ではありません"}}`))
		case status != "running" && status != "updating":
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_state","message":"稼働中ではありません"}}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"headscale_id": "acme", "status": status, "base_url": e.hsURL, "api_key": opKey})
		}
	}))
	t.Cleanup(ten.Close)
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	// 状態の切り替えを試すので、権限の結果は覚えない
	authz := tenant.New(ten.URL, ctlToken, 5*time.Second, 0, nil)
	e.srv = httptest.NewServer(httpapi.New(authz, headscale.New(15*time.Second), httpapi.Tokens{UserPortal: userToken, AdminPortal: adminToken}, log, httpapi.Options{}))
	t.Cleanup(e.srv.Close)
	return e
}

type resp struct {
	status int
	raw    string
	body   map[string]any
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func (r resp) obj(k string) map[string]any {
	m, _ := r.body[k].(map[string]any)
	return m
}

func (r resp) items() []map[string]any {
	var out []map[string]any
	arr, _ := r.body["items"].([]any)
	for _, v := range arr {
		m, _ := v.(map[string]any)
		out = append(out, m)
	}
	return out
}

// call は haas-control を利用者（owner）として呼ぶ。GET と DELETE は問い合わせ、ほかは本文に操作者を入れる。
func (e *env) call(method, path string, body map[string]any) resp {
	return e.callAs(method, path, body, owner, "user", userToken)
}

func (e *env) callAs(method, path string, body map[string]any, actorID, role, token string) resp {
	e.t.Helper()
	u := e.srv.URL + "/v1/instances/" + instID + "/hs" + path
	var rd io.Reader
	if method == "GET" || method == "DELETE" {
		sep := "?"
		if strings.Contains(u, "?") {
			sep = "&"
		}
		u += sep + "actor_id=" + actorID + "&actor_role=" + role
	} else {
		if body == nil {
			body = map[string]any{}
		}
		body["actor_id"], body["actor_role"] = actorID, role
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, u, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	cl := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	r := resp{status: res.StatusCode, raw: string(raw)}
	_ = json.Unmarshal(raw, &r.body)
	return r
}

func (e *env) want(r resp, status int, what string) resp {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("%s: 状態コード %d（期待 %d）: %s", what, r.status, status, r.raw)
	}
	return r
}

// example は報告用に要求と応答を残す（-v で見る。キーの本体は伏せる）。
func (e *env) example(name string, r resp) {
	e.t.Helper()
	raw := r.raw
	raw = regexp.MustCompile(`(hskey-(?:auth|api)-[A-Za-z0-9_-]{12}-)[A-Za-z0-9_-]{20,}`).ReplaceAllString(raw, "${1}<伏せた>")
	e.t.Logf("例 %s → %d %s", name, r.status, strings.TrimSpace(raw))
}

func (e *env) setStatus(s string) {
	e.mu.Lock()
	e.status = s
	e.mu.Unlock()
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func strList(m map[string]any, k string) []string {
	var out []string
	arr, _ := m[k].([]any)
	for _, v := range arr {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func docker(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	return string(out), err
}

// startTailscale は Tailscale のクライアントのコンテナを試験用の網で動かす。authKey が空なら対話の登録（登録の ID が出る）になる。
func (e *env) startTailscale(name, hostname, authKey string, extraEnv ...string) {
	e.t.Helper()
	full := e.prefix + "-" + name
	_, _ = docker(e.t, "rm", "-f", full)
	args := []string{"run", "-d", "--name", full, "--network", e.network, "--label", "io.haas-control-test=1",
		"-e", "TS_USERSPACE=true", "-e", "TS_STATE_DIR=/tmp/ts", "-e", "TS_HOSTNAME=" + hostname,
		"-e", "TS_EXTRA_ARGS=--login-server=" + e.login}
	for _, kv := range extraEnv {
		args = append(args, "-e", kv)
	}
	if authKey != "" {
		// キーは環境変数で渡す（docker run の引数には値を書かない）
		args = append(args, "-e", "TS_AUTHKEY")
	}
	args = append(args, e.tsImage)
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "TS_AUTHKEY="+authKey)
	if out, err := cmd.CombinedOutput(); err != nil {
		e.t.Fatalf("Tailscale のコンテナを起動できません: %v: %s", err, out)
	}
	e.t.Cleanup(func() { _, _ = docker(e.t, "rm", "-f", full) })
}

func (e *env) waitFor(what string, timeout time.Duration, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Second)
	}
	e.t.Fatalf("%s を待ちましたが、%s たっても満たされません", what, timeout)
}

func (e *env) peers(name string) []string {
	out, err := docker(e.t, "exec", e.prefix+"-"+name, "tailscale", "status", "--json")
	if err != nil {
		return nil
	}
	var st struct {
		Peer map[string]struct {
			HostName string `json:"HostName"`
		} `json:"Peer"`
	}
	if json.Unmarshal([]byte(out), &st) != nil {
		return nil
	}
	var hs []string
	for _, p := range st.Peer {
		hs = append(hs, p.HostName)
	}
	return hs
}

func (e *env) findNode(hostname string) map[string]any {
	r := e.call("GET", "/nodes", nil)
	for _, n := range r.items() {
		if str(n, "hostname") == hostname {
			return n
		}
	}
	return nil
}

// 全経路を実物の Headscale に 1 回ずつ通す
func TestAllRoutesAgainstRealHeadscale(t *testing.T) {
	e := setup(t)
	future := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	// ---- ポリシー（端末より先に。タグの持ち主を決める） ----
	r := e.want(e.call("GET", "/policy", nil), 200, "まだないポリシー")
	e.example("GET /policy（未保存）", r)
	if r.body["stored"] != false || r.body["policy"] != "" {
		t.Errorf("未保存のポリシー: %s", r.raw)
	}
	for _, p := range []string{"", "  ", "{}", `{"tagOwners":{"tag:srv":["alice@"]}}`} {
		r = e.want(e.call("PUT", "/policy", map[string]any{"policy": p}), 422, fmt.Sprintf("全許可に落ちるポリシー %q", p))
	}
	e.example("PUT /policy（空）", r)
	r = e.want(e.call("POST", "/policy/check", map[string]any{"policy": "{bad"}), 422, "壊れたポリシーの確認")
	e.example("POST /policy/check（誤り）", r)
	if r.errCode() != "upstream_rejected" {
		t.Errorf("壊れたポリシー: %s", r.raw)
	}
	allowAll := "// 全員を許す\n{\n  \"tagOwners\": {\"tag:srv\": [\"alice@\"]},\n  \"acls\": [{\"action\": \"accept\", \"src\": [\"*\"], \"dst\": [\"*:*\"]}],\n}"
	r = e.want(e.call("POST", "/policy/check", map[string]any{"policy": allowAll}), 200, "ポリシーの確認")
	e.example("POST /policy/check", r)
	r = e.want(e.call("PUT", "/policy", map[string]any{"policy": allowAll}), 200, "ポリシーの保存")
	e.example("PUT /policy", r)
	r = e.want(e.call("GET", "/policy", nil), 200, "ポリシーの取得")
	e.example("GET /policy", r)
	if r.body["policy"] != allowAll || r.body["stored"] != true || r.body["updated_at"] == nil {
		t.Errorf("保存したポリシー: %s", r.raw)
	}

	// ---- ユーザー ----
	r = e.want(e.call("POST", "/users", map[string]any{"name": "alice", "display_name": "Alice", "email": "alice@example.com"}), 201, "ユーザーの作成")
	e.example("POST /users", r)
	alice := str(r.obj("user"), "id")
	r = e.want(e.call("POST", "/users", map[string]any{"name": "bob"}), 201, "2 人目")
	bob := str(r.obj("user"), "id")
	r = e.want(e.call("POST", "/users", map[string]any{"name": "alice"}), 422, "名前の重複")
	e.example("POST /users（重複）", r)
	r = e.want(e.call("POST", "/users", map[string]any{"name": "../x"}), 422, "名前の形")
	e.example("POST /users（名前の形）", r)
	r = e.want(e.call("POST", "/users/"+bob+"/rename", map[string]any{"new_name": "bob2"}), 200, "ユーザーの改名")
	e.example("POST /users/{uid}/rename", r)
	if str(r.obj("user"), "name") != "bob2" {
		t.Errorf("改名: %s", r.raw)
	}
	r = e.want(e.call("GET", "/users", nil), 200, "ユーザーの一覧")
	e.example("GET /users", r)
	if len(r.items()) != 2 {
		t.Errorf("ユーザーの一覧: %s", r.raw)
	}
	r = e.want(e.call("POST", "/users/99999/rename", map[string]any{"new_name": "zz"}), 404, "ないユーザーの改名")
	e.example("POST /users/99999/rename（ない）", r)

	// ---- 事前認証キー ----
	r = e.want(e.call("POST", "/preauthkeys", map[string]any{"user_id": alice, "reusable": true, "ephemeral": false, "expiration": future, "tags": []string{}}), 201, "事前認証キーの作成")
	e.example("POST /preauthkeys", r)
	pak := r.obj("pre_auth_key")
	authKey, pakID := str(pak, "key"), str(pak, "id")
	if !strings.HasPrefix(authKey, "hskey-auth-") || !strings.HasSuffix(str(pak, "key_prefix"), "-***") {
		t.Fatalf("作成したキー: %v", pak)
	}
	r = e.want(e.call("POST", "/preauthkeys", map[string]any{"expiration": future, "tags": []string{"tag:srv"}}), 201, "タグだけのキー")
	tagKeyID := str(r.obj("pre_auth_key"), "id")
	r = e.want(e.call("GET", "/preauthkeys", nil), 200, "事前認証キーの一覧")
	e.example("GET /preauthkeys", r)
	if strings.Contains(r.raw, authKey) || len(r.items()) != 2 {
		t.Errorf("一覧にキーの本体が出ている、または数が違う: %s", r.raw)
	}
	r = e.want(e.call("POST", "/preauthkeys", map[string]any{"user_id": alice, "expiration": "2020-01-01T00:00:00Z"}), 422, "過去の期限")
	e.example("POST /preauthkeys（過去の期限）", r)

	// ---- 端末（Tailscale のクライアント） ----
	if e.network == "" {
		t.Log("HAAS_CONTROL_TEST_NETWORK がないので端末の試験を飛ばします")
	} else {
		e.startTailscale("ts1", "ts-one", authKey, "TS_ROUTES=10.99.0.0/24")
		e.waitFor("ts-one の登録", 90*time.Second, func() bool {
			n := e.findNode("ts-one")
			return n != nil && n["online"] == true
		})
		r = e.want(e.call("GET", "/nodes", nil), 200, "端末の一覧")
		e.example("GET /nodes", r)
		n1 := e.findNode("ts-one")
		nid := str(n1, "id")
		if u, _ := n1["user"].(map[string]any); str(u, "id") != alice || strList(n1, "available_routes")[0] != "10.99.0.0/24" || len(strList(n1, "ip_addresses")) != 2 {
			t.Errorf("ts-one: %v", n1)
		}
		r = e.want(e.call("GET", "/nodes/"+nid, nil), 200, "端末の取得")
		e.example("GET /nodes/{nid}", r)
		r = e.want(e.call("POST", "/nodes/"+nid+"/rename", map[string]any{"new_name": "web-1"}), 200, "端末の改名")
		e.example("POST /nodes/{nid}/rename", r)
		if str(r.obj("node"), "name") != "web-1" || str(r.obj("node"), "hostname") != "ts-one" {
			t.Errorf("改名: %s", r.raw)
		}
		r = e.want(e.call("POST", "/nodes/"+nid+"/rename", map[string]any{"new_name": "Bad_Name"}), 422, "端末の名前の形")
		r = e.want(e.call("POST", "/nodes/"+nid+"/routes", map[string]any{"routes": []string{"10.99.0.0/24"}}), 200, "経路の承認")
		e.example("POST /nodes/{nid}/routes", r)
		if got := strList(r.obj("node"), "approved_routes"); len(got) != 1 || got[0] != "10.99.0.0/24" {
			t.Errorf("承認した経路: %s", r.raw)
		}

		// 対話の登録（登録の ID）
		e.startTailscale("ts2", "ts-two", "")
		re := regexp.MustCompile(`hskey-authreq-[A-Za-z0-9_-]{24}`)
		var authID string
		e.waitFor("ts-two の登録の ID", 60*time.Second, func() bool {
			out, _ := docker(t, "logs", e.prefix+"-ts2")
			authID = re.FindString(out)
			return authID != ""
		})
		r = e.want(e.call("POST", "/nodes/register", map[string]any{"user_id": alice, "auth_id": "hskey-authreq-AAAAAAAAAAAAAAAAAAAAAAAA"}), 404, "知らない登録の ID")
		e.example("POST /nodes/register（知らない ID）", r)
		r = e.want(e.call("POST", "/nodes/register", map[string]any{"user_id": alice, "auth_id": authID}), 200, "登録の ID での承認")
		e.example("POST /nodes/register", r)
		n2id := str(r.obj("node"), "id")
		e.waitFor("ts-two がつながる", 60*time.Second, func() bool {
			n := e.findNode("ts-two")
			return n != nil && n["online"] == true
		})

		// ACL が効くこと（端末から見える相手で確かめる）。acls が空の配列なら誰も見えず、全許可なら見える
		e.waitFor("全許可で ts-one から ts-two が見える", 30*time.Second, func() bool { return contains(e.peers("ts1"), "ts-two") })
		e.want(e.call("PUT", "/policy", map[string]any{"policy": `{"tagOwners":{"tag:srv":["alice@"]},"acls":[]}`}), 200, "すべて止めるポリシー")
		e.waitFor("すべて止めると ts-one から誰も見えない", 30*time.Second, func() bool { return len(e.peers("ts1")) == 0 })
		e.want(e.call("PUT", "/policy", map[string]any{"policy": allowAll}), 200, "全許可に戻す")
		e.waitFor("全許可に戻すと ts-two が見える", 30*time.Second, func() bool { return contains(e.peers("ts1"), "ts-two") })

		r = e.want(e.call("POST", "/nodes/"+nid+"/tags", map[string]any{"tags": []string{"tag:srv"}}), 200, "タグ")
		e.example("POST /nodes/{nid}/tags", r)
		if r.obj("node")["user"] != nil || strList(r.obj("node"), "tags")[0] != "tag:srv" {
			t.Errorf("タグを付けた端末: %s", r.raw)
		}
		r = e.want(e.call("POST", "/nodes/"+nid+"/tags", map[string]any{"tags": []string{"tag:nobody"}}), 422, "持ち主のいないタグ")
		e.example("POST /nodes/{nid}/tags（断り）", r)
		r = e.want(e.call("POST", "/nodes/"+n2id+"/expire", nil), 200, "端末の失効")
		e.example("POST /nodes/{nid}/expire", r)
		if r.obj("node")["expired"] != true {
			t.Errorf("失効: %s", r.raw)
		}
		r = e.want(e.call("DELETE", "/nodes/"+n2id, nil), 204, "端末の削除")
		r = e.want(e.call("GET", "/nodes/"+n2id, nil), 404, "削除した端末")
		e.example("GET /nodes/{nid}（ない）", r)
	}

	// ---- 事前認証キーの失効と削除 ----
	e.want(e.call("POST", "/preauthkeys/"+pakID+"/expire", nil), 204, "事前認証キーの失効")
	e.want(e.call("DELETE", "/preauthkeys/"+tagKeyID, nil), 204, "事前認証キーの削除")
	r = e.want(e.call("GET", "/preauthkeys", nil), 200, "事前認証キーの一覧（後）")
	for _, k := range r.items() {
		if str(k, "id") == pakID && k["expired"] != true {
			t.Errorf("失効していない: %v", k)
		}
		if str(k, "id") == tagKeyID {
			t.Errorf("削除されていない: %v", k)
		}
	}

	// ---- API キー ----
	opPrefix := headscale.APIKeyPrefix(e.opKey)
	r = e.want(e.call("GET", "/apikeys", nil), 200, "API キーの一覧")
	e.example("GET /apikeys（運営用のキーは出ない）", r)
	if strings.Contains(r.raw, opPrefix) {
		t.Errorf("運営用のキーが一覧に出た")
	}
	r = e.want(e.call("POST", "/apikeys", map[string]any{"expiration": future}), 201, "API キーの作成")
	e.example("POST /apikeys", r)
	ak := r.obj("api_key")
	userKey, userPrefix := str(ak, "key"), str(ak, "prefix")
	if !strings.HasPrefix(userKey, "hskey-api-"+userPrefix+"-") || str(ak, "id") == "" {
		t.Fatalf("作成した API キー: %v", ak)
	}
	// 作ったキーで Headscale を直接呼べる
	if st := e.hsStatus(userKey); st != 200 {
		t.Errorf("作ったキーで Headscale を呼べない: %d", st)
	}
	r = e.want(e.call("GET", "/apikeys", nil), 200, "API キーの一覧（後）")
	e.example("GET /apikeys", r)
	if len(r.items()) != 1 || str(r.items()[0], "prefix") != userPrefix {
		t.Errorf("一覧: %s", r.raw)
	}
	e.want(e.call("POST", "/apikeys/"+userPrefix+"/expire", nil), 204, "API キーの失効")
	if st := e.hsStatus(userKey); st != 401 {
		t.Errorf("失効したキーが使える: %d", st)
	}
	e.want(e.call("DELETE", "/apikeys/"+userPrefix, nil), 204, "API キーの削除")
	r = e.want(e.call("DELETE", "/apikeys/"+userPrefix, nil), 404, "削除した API キー")
	e.example("DELETE /apikeys/{prefix}（ない）", r)
	for _, m := range []string{"POST", "DELETE"} {
		path := "/apikeys/" + opPrefix
		if m == "POST" {
			path += "/expire"
		}
		r = e.want(e.call(m, path, nil), 404, "運営用のキーの "+m)
		r = e.want(e.callAs(m, path, nil, "admin-1", "admin", adminToken), 404, "管理者による運営用のキーの "+m)
	}
	e.example("DELETE /apikeys/{運営用の接頭辞}", r)
	if st := e.hsStatus(e.opKey); st != 200 {
		t.Errorf("運営用のキーが使えなくなった: %d", st)
	}

	// ---- 権限と状態 ----
	r = e.want(e.callAs("GET", "/users", nil, "intruder", "user", userToken), 403, "他人")
	e.example("GET /users（他人）", r)
	r = e.want(e.callAs("GET", "/users", nil, "admin-1", "admin", userToken), 403, "user のトークンで admin")
	e.example("GET /users（user のトークンで admin）", r)
	e.want(e.callAs("GET", "/users", nil, "admin-1", "admin", adminToken), 200, "管理者")
	e.setStatus("updating")
	r = e.want(e.call("GET", "/users", nil), 409, "updating")
	e.example("GET /users（updating）", r)
	e.setStatus("provisioning")
	r = e.want(e.call("GET", "/users", nil), 409, "provisioning")
	e.example("GET /users（provisioning）", r)
	e.setStatus("running")

	// ---- パスへの細工 ----
	for _, p := range []string{"/nodes/..%2F..%2Fapikey", "/users/1%2F..%2F..%2Fapikey", "/apikeys/..", "/nodes/http:%2F%2F169.254.169.254%2F"} {
		r := e.call("DELETE", p, nil)
		if r.status != 404 {
			t.Errorf("細工したパス %s: %d %s", p, r.status, r.raw)
		}
	}

	// ---- ユーザーの削除 ----
	r = e.want(e.call("DELETE", "/users/"+bob, nil), 204, "ユーザーの削除")
	if e.network != "" {
		// 端末の残るユーザーの削除（Headscale の振る舞いを記録する）
		r = e.call("DELETE", "/users/"+alice, nil)
		e.example("DELETE /users/{uid}（端末が残る）", r)
	}

	// ---- 運営用のキーを利用者が自分の API キーで失効させた場合 ----
	// haas-control では防げない（Headscale の API キーに権限の範囲が無い）。operator_key_rejected を返し、
	// 接続を直す（reconfigure で provisioner がキーを作り直す）と元に戻ることを確かめる
	r = e.want(e.call("POST", "/apikeys", map[string]any{"expiration": future}), 201, "利用者の API キー")
	attackerKey := str(r.obj("api_key"), "key")
	if st := e.hsDo("POST", "/api/v1/apikey/expire", attackerKey, `{"prefix":"`+opPrefix+`"}`); st != 200 {
		t.Fatalf("利用者のキーで運営用のキーを失効させられるはず（Headscale の仕様）: %d", st)
	}
	r = e.want(e.call("GET", "/users", nil), 502, "運営用のキーが失効したあと")
	e.example("GET /users（運営用のキーが無効）", r)
	if r.errCode() != "operator_key_rejected" {
		t.Errorf("operator_key_rejected のはず: %s", r.raw)
	}
	e.want(e.call("GET", "/nodes", nil), 502, "期間中")
	if n := strings.Count(e.logs.String(), "運営用の API キーを受け付けません"); n != 1 {
		t.Errorf("エラーのログは 1 回にまとめるはず: %d 回", n)
	}
	if hsc := os.Getenv("HAAS_CONTROL_TEST_HEADSCALE_CONTAINER"); hsc != "" {
		// reconfigure の代わりに、コンテナの中で運営用のキーを作り直して haas-tenant（の偽物）に持たせる
		out, err := exec.Command("docker", "exec", hsc, "headscale", "apikeys", "create", "--expiration", "1h").Output()
		if err != nil {
			t.Fatalf("運営用のキーを作り直せません: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		e.mu.Lock()
		e.opKey = strings.TrimSpace(lines[len(lines)-1])
		e.mu.Unlock()
		r = e.want(e.call("GET", "/users", nil), 200, "キーを作り直したあと（期間中でもすぐ戻る）")
		e.example("GET /users（キーを作り直したあと）", r)
	}

	// ---- ログに秘密が出ていない ----
	logs := e.logs.String()
	for _, s := range []string{e.opKey, authKey, userKey, attackerKey, "Bearer", "全員を許す"} {
		if s != "" && strings.Contains(logs, s) {
			t.Errorf("ログに秘密が出ている: %.16s…", s)
		}
	}
}

// hsStatus は、key で Headscale の GET /api/v1/user を直接呼んだときの状態コード。
func (e *env) hsStatus(key string) int { return e.hsDo("GET", "/api/v1/user", key, "") }

// hsDo は、key で Headscale を直接呼んだときの状態コード。
func (e *env) hsDo(method, path, key, body string) int {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, e.hsURL+path, rd)
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := e.hsClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if v == s {
			return true
		}
	}
	return false
}
