package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/db"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/secretbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
)

var testTokens = Tokens{Provisioner: "ptok", UserPortal: "utok", AdminPortal: "atok", Control: "ctok"}

// DB を使わない経路だけを試す（DB を使う経路は internal/integration）。
// DB はつながらない宛先にしておく（readyz の失敗を試すため）。
func newTestHandler(t *testing.T, tokens Tokens) http.Handler {
	d, err := db.Open("u:p@tcp(127.0.0.1:1)/x?timeout=500ms")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	box, err := secretbox.New(make([]byte, secretbox.KeyLen))
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(d, box, service.Config{BaseDomain: "haas.example.test"})
	return New(svc, tokens, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func doBody(h http.Handler, method, path, auth, body string) (*httptest.ResponseRecorder, map[string]any) {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func do(h http.Handler, method, path, auth string) (*httptest.ResponseRecorder, map[string]any) {
	return doBody(h, method, path, auth, "")
}

func code(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestAuth(t *testing.T) {
	h := newTestHandler(t, testTokens)
	for _, auth := range []string{"", "Bearer wrong", "atok", "bearer atok", "Bearer atok ", "Bearer "} {
		rec, out := do(h, "GET", "/v1/headscale-ids/abc/availability", auth)
		if rec.Code != 401 || code(out) != "unauthorized" {
			t.Errorf("auth %q: %d %v", auth, rec.Code, out)
		}
	}
	rec, out := do(h, "GET", "/v1/headscale-ids/ROOT/availability", "Bearer atok")
	if rec.Code != 200 || out["reason"] != "reserved" {
		t.Fatalf("availability: %d %v", rec.Code, out)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec, _ := do(h, "GET", "/healthz", ""); rec.Code != 200 {
		t.Errorf("healthz に認証が要る: %d", rec.Code)
	}
}

// トークンごとに通す経路（DB に届く前に決まるものだけ）
func TestTokenRoutes(t *testing.T) {
	h := newTestHandler(t, testTokens)
	cases := []struct {
		method, path, tok, body string
		want                    int
		code                    string
	}{
		{"GET", "/v1/plugins", "atok", "", 404, "not_found"}, // NaaS のプラグインの経路は無い
		{"GET", "/v1/headscale-ids/ROOT/availability", "utok", "", 200, ""},
		{"GET", "/v1/headscale-ids/ROOT/availability", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/headscale-ids/ROOT/availability", "ctok", "", 403, "forbidden"},
		{"GET", "/v1/netbox-ids/abc/availability", "atok", "", 404, "not_found"},
		{"POST", "/v1/jobs/claim", "ctok", `{"worker_id":"w"}`, 403, "forbidden"},
		{"POST", "/v1/jobs/claim", "utok", `{"worker_id":"w"}`, 403, "forbidden"},
		{"POST", "/v1/jobs/claim", "atok", `{"worker_id":"w"}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/heartbeat", "atok", `{}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/release", "utok", `{}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/heartbeat", "ptok", `{"worker_id":"w"}`, 422, "validation_failed"}, // lease_id がない
		{"POST", "/v1/instances/x/approve", "utok", `{"actor_id":"u1"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/reject", "utok", `{"actor_id":"u1"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/retry", "utok", `{"actor_id":"u1"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/approve", "ptok", `{"actor_id":"a"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/approve", "atok", `{"actor_id":"a","actor_role":"user"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/approve", "atok", `{}`, 422, "validation_failed"},
		{"POST", "/v1/instances/x/approve", "atok", `{"actor_id":"` + strings.Repeat("a", 65) + `"}`, 422, "validation_failed"},
		{"GET", "/v1/instances/x/events", "utok", "", 403, "forbidden"},
		{"GET", "/v1/stats", "utok", "", 403, "forbidden"},
		{"GET", "/v1/stats", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/instances", "utok", "", 422, "validation_failed"}, // owner_id が必須
		{"GET", "/v1/instances", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/instances?owner_id=u1&sort=name", "utok", "", 422, "validation_failed"},
		{"GET", "/v1/instances?sort=created_at", "atok", "", 422, "validation_failed"},
		{"DELETE", "/v1/instances/x", "utok", `{"actor_id":"u1","actor_role":"admin"}`, 403, "forbidden"},
		{"DELETE", "/v1/instances/x?actor_id=u1&actor_role=admin", "utok", "", 403, "forbidden"},
		{"PUT", "/v1/instances/x/settings", "utok", `{"actor_id":"u1","actor_role":"admin","settings":{}}`, 403, "forbidden"},
		{"PUT", "/v1/instances/x/settings", "ptok", `{"actor_id":"u1","actor_role":"user","settings":{}}`, 403, "forbidden"},
		{"PUT", "/v1/instances/x/settings", "ctok", `{"actor_id":"u1","actor_role":"user","settings":{}}`, 403, "forbidden"},
		{"PUT", "/v1/instances/x/settings", "utok", `{"actor_id":"u1","actor_role":"user"}`, 422, "validation_failed"}, // settings がない
		{"GET", "/v1/instances/x/settings", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/settings", "ctok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/settings?actor_id=u1&actor_role=admin", "utok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/config", "ctok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/config?actor_id=u1&actor_role=admin", "utok", "", 403, "forbidden"},
		// admin-portal 以外のトークンの読み出しは actor_id と actor_role=user が必須
		{"GET", "/v1/instances/x/settings", "utok", "", 422, "validation_failed"},
		{"GET", "/v1/instances/x/settings?actor_id=u1", "utok", "", 422, "validation_failed"},
		{"GET", "/v1/instances/x/settings?actor_role=user", "utok", "", 422, "validation_failed"},
		{"GET", "/v1/instances/x/config", "utok", "", 422, "validation_failed"},
		{"GET", "/v1/instances/x/config?actor_id=u1&actor_role=root", "utok", "", 422, "validation_failed"},
		// 修復の reconfigure
		{"POST", "/v1/instances/x/reconfigure", "ptok", `{"actor_id":"u1","actor_role":"user"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/reconfigure", "ctok", `{"actor_id":"u1","actor_role":"user"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/reconfigure", "utok", `{"actor_id":"u1","actor_role":"admin"}`, 403, "forbidden"},
		{"POST", "/v1/settings/import", "ptok", `{"config_yaml":"dns: {}"}`, 403, "forbidden"},
		{"POST", "/v1/settings/import", "ctok", `{"config_yaml":"dns: {}"}`, 403, "forbidden"},
		{"POST", "/v1/settings/import", "utok", `{"config_yaml":""}`, 422, "validation_failed"},
		// control は haas-control のトークンだけ
		{"GET", "/v1/instances/x/control?actor_id=u1&actor_role=user", "atok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/control?actor_id=u1&actor_role=user", "utok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/control?actor_id=u1&actor_role=user", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/control", "ctok", "", 422, "validation_failed"}, // actor_id が必須
		{"POST", "/v1/instances/x/approve", "ctok", `{"actor_id":"a"}`, 403, "forbidden"},
		{"GET", "/v1/instances?owner_id=u1", "ctok", "", 403, "forbidden"},
		{"POST", "/v1/instances", "ptok", `{}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/extend", "ptok", `{"actor_id":"u1"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/extend", "utok", `{"actor_id":"u1"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/extend", "utok", `{"actor_id":"u1","actor_role":"admin"}`, 403, "forbidden"},
		// 再起動：provisioner のトークンでは呼べない。user-portal のトークンで admin を名乗れない。役割と actor_id は必須（DB を見る前に断る）
		{"POST", "/v1/instances/x/restart", "ptok", `{"actor_id":"u1","actor_role":"user"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/restart", "utok", `{"actor_id":"u1","actor_role":"admin"}`, 403, "forbidden"},
		{"POST", "/v1/instances/x/restart?actor_id=u1&actor_role=admin", "utok", "", 403, "forbidden"},
		{"POST", "/v1/instances/x/restart", "utok", `{"actor_id":"u1"}`, 422, "validation_failed"},
		{"POST", "/v1/instances/x/restart", "atok", `{"actor_id":"a1"}`, 422, "validation_failed"},
		{"POST", "/v1/instances/x/restart", "utok", `{"actor_role":"user"}`, 422, "validation_failed"},
		{"POST", "/v1/instances/x/restart", "atok", `{"actor_id":"a1","actor_role":"root"}`, 422, "validation_failed"},
		{"GET", "/v1/instances/x/restart", "atok", "", 404, "not_found"}, // POST だけ
		{"POST", "/v1/instances/x/restart", "ctok", `{"actor_id":"u1","actor_role":"user"}`, 403, "forbidden"},
		// ジョブのログ：書くのは haas-provisioner だけ、読むのは admin-portal だけ
		{"POST", "/v1/jobs/x/logs", "utok", `{}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/logs", "atok", `{}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/logs", "ctok", `{}`, 403, "forbidden"},
		{"POST", "/v1/jobs/x/logs", "ptok", `{"worker_id":"w","lines":[]}`, 422, "validation_failed"}, // lease_id がない
		{"POST", "/v1/jobs/x/logs", "ptok", `{"worker_id":"w","lease_id":"l","lines":[{"stream":"stdout"}]}`, 422, "validation_failed"},
		{"GET", "/v1/jobs/x/logs", "utok", "", 403, "forbidden"},
		{"GET", "/v1/jobs/x/logs", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/jobs/x/logs", "ctok", "", 403, "forbidden"},
		{"GET", "/v1/jobs/x/logs?after=-1", "atok", "", 422, "validation_failed"},
		{"GET", "/v1/jobs/x/logs?after=x", "atok", "", 422, "validation_failed"},
		{"GET", "/v1/jobs/x/logs?limit=0", "atok", "", 422, "validation_failed"},
		{"GET", "/v1/jobs/x/logs?limit=1001", "atok", "", 422, "validation_failed"},
		{"GET", "/v1/instances/x/jobs", "utok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/jobs", "ptok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/jobs", "ctok", "", 403, "forbidden"},
		{"GET", "/v1/instances/x/jobs?limit=201", "atok", "", 422, "validation_failed"},
	}
	for _, c := range cases {
		rec, out := doBody(h, c.method, c.path, "Bearer "+c.tok, c.body)
		if rec.Code != c.want || (c.code != "" && code(out) != c.code) {
			t.Errorf("%s %s (%s): %d %v, want %d %s", c.method, c.path, c.tok, rec.Code, out, c.want, c.code)
		}
	}
}

// 同じ値のトークンには両方の権限が付く（開発環境で 1 つの値を使い回す場合）
func TestSharedTokenValue(t *testing.T) {
	h := newTestHandler(t, Tokens{Provisioner: "same", UserPortal: "same", AdminPortal: "same"})
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/v1/instances/x/approve", `{"actor_id":"a","actor_role":"user"}`}, // 403 は役割の検査（トークンでは通る）
		{"POST", "/v1/jobs/x/heartbeat", `{"worker_id":"w"}`},
		{"GET", "/v1/instances", ""},
	} {
		rec, out := doBody(h, c.method, c.path, "Bearer same", c.body)
		if code(out) == "unauthorized" || (rec.Code == 403 && c.path != "/v1/instances/x/approve") {
			t.Errorf("%s %s: %d %v", c.method, c.path, rec.Code, out)
		}
	}
	// 片方だけのトークン
	h = newTestHandler(t, Tokens{AdminPortal: "a"})
	if rec, _ := do(h, "GET", "/v1/stats", "Bearer "); rec.Code != 401 {
		t.Errorf("空のトークンが通った: %d", rec.Code)
	}
}

func TestDecodeErrors(t *testing.T) {
	h := newTestHandler(t, testTokens)
	big := `{"note":"` + strings.Repeat("a", 1<<20) + `"}`
	if rec, out := doBody(h, "POST", "/v1/instances", "Bearer atok", big); rec.Code != 413 || code(out) != "body_too_large" {
		t.Errorf("大きすぎる本文: %d %v", rec.Code, out)
	}
	if rec, out := doBody(h, "POST", "/v1/instances", "Bearer atok", `{"x":`); rec.Code != 400 || code(out) != "invalid_json" {
		t.Errorf("壊れた JSON: %d %v", rec.Code, out)
	}
}

// ログの送信の大きさの上限（256KiB、200 行）。DB に届く前に 413 を返す
func TestLogPostLimits(t *testing.T) {
	h := newTestHandler(t, testTokens)
	line := `{"stage":"up","stream":"step","message":"m"}`
	lines := strings.TrimSuffix(strings.Repeat(line+",", 201), ",")
	body := `{"worker_id":"w","lease_id":"l","lines":[` + lines + `]}`
	if rec, out := doBody(h, "POST", "/v1/jobs/x/logs", "Bearer ptok", body); rec.Code != 413 || code(out) != "too_many_lines" {
		t.Errorf("201 行: %d %v", rec.Code, out)
	}
	big := `{"worker_id":"w","lease_id":"l","lines":[{"stream":"step","message":"` + strings.Repeat("a", 256<<10) + `"}]}`
	if rec, out := doBody(h, "POST", "/v1/jobs/x/logs", "Bearer ptok", big); rec.Code != 413 || code(out) != "body_too_large" {
		t.Errorf("256KiB を超える本文: %d %v", rec.Code, out)
	}
}

func TestReadyzHidesDBError(t *testing.T) {
	h := newTestHandler(t, testTokens)
	rec, out := do(h, "GET", "/readyz", "")
	if rec.Code != 503 || out["status"] != "unavailable" {
		t.Fatalf("readyz: %d %v", rec.Code, out)
	}
	if b := rec.Body.String(); strings.Contains(b, "127.0.0.1") || strings.Contains(b, "dial") || len(out) != 1 {
		t.Errorf("DB のエラー文を返している: %s", b)
	}
}

func TestAvailabilityWithoutDB(t *testing.T) {
	h := newTestHandler(t, testTokens)
	// 形式と予約語の検査は DB を見ずに答える
	for path, want := range map[string]string{
		"/v1/headscale-ids/a_b/availability":       "invalid_format",
		"/v1/headscale-ids/ROOT/availability":      "reserved",
		"/v1/headscale-ids/Tailscale/availability": "reserved",
	} {
		rec, out := do(h, "GET", path, "Bearer utok")
		if rec.Code != 200 || out["available"] != false || out["reason"] != want {
			t.Errorf("%s: %d %v", path, rec.Code, out)
		}
	}
}

func TestNotFound(t *testing.T) {
	h := newTestHandler(t, testTokens)
	rec, out := do(h, "GET", "/v2/nothing", "Bearer atok")
	if rec.Code != 404 || code(out) != "not_found" {
		t.Fatalf("%d %v", rec.Code, out)
	}
}
