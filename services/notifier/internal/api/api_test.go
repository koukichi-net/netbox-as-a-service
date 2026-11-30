package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/validate"
)

type memStore struct {
	byKey map[string]*store.Message
	saved []store.NewMessage
}

func (s *memStore) Enqueue(ctx context.Context, m store.NewMessage) (*store.Message, bool, error) {
	if e, ok := s.byKey[m.IdempotencyKey]; ok {
		return e, false, nil
	}
	e := &store.Message{ID: m.ID, IdempotencyKey: m.IdempotencyKey, Template: m.Template, To: m.To, Subject: m.Subject, Data: m.Data, Status: "queued"}
	s.byKey[m.IdempotencyKey] = e
	s.saved = append(s.saved, m)
	return e, true, nil
}
func (s *memStore) List(ctx context.Context, status string, page, perPage int) ([]*store.Message, int, error) {
	var out []*store.Message
	for _, m := range s.byKey {
		out = append(out, m)
	}
	return out, len(out), nil
}
func (s *memStore) Ping(ctx context.Context) error { return nil }
func (s *memStore) Retry(ctx context.Context, id string) error {
	for _, m := range s.byKey {
		if m.ID != id {
			continue
		}
		switch {
		case m.Status != "failed":
			return store.ErrNotFailed
		case m.Data == nil:
			return store.ErrDataPurged
		}
		m.Status, m.Attempts = "queued", 0
		return nil
	}
	return store.ErrNotFound
}

func newServer(t *testing.T) (*memStore, http.Handler) {
	r, err := render.New()
	if err != nil {
		t.Fatal(err)
	}
	hosts, err := validate.ParseHostPatterns("naas.example.com,*.naas.example.com")
	if err != nil {
		t.Fatal(err)
	}
	// HaaS の一覧は、HaaS のポータル、テナント、管理者ポータル（NaaS と共通）だけ
	haasHosts, err := validate.ParseHostPatterns("haas.example.com,*.haas.example.com,naas.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	st := &memStore{byKey: map[string]*store.Message{}}
	return st, (&Server{
		Store: st, Renderer: r, Token: "secret", ReadOnlyToken: "readonly",
		URLs:     &validate.URLPolicy{Hosts: hosts, RequireHTTPS: true},
		HaaSURLs: &validate.URLPolicy{Hosts: haasHosts, RequireHTTPS: true},
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}).Handler()
}

// URL の許可リストは製品ごと。NaaS と auth のテンプレートには HaaS のホストを通さず、
// HaaS のテンプレートには HaaS の一覧（HaaS のホストと管理者ポータル）だけを通す
func TestURLPolicyPerProduct(t *testing.T) {
	_, h := newServer(t)
	post := func(key, template, data string) int {
		rec, _ := do(h, "POST", "/v1/messages", "secret",
			`{"template":"`+template+`","to":"taro@example.com","data":`+data+`,"idempotency_key":"`+key+`"}`)
		return rec.Code
	}
	for _, c := range []struct {
		name, template, data string
		want                 int
	}{
		{"NaaS に NaaS のホスト", "verify_email", `{"name":"山田","verify_url":"https://naas.example.com/verify?t=1"}`, 202},
		{"NaaS に HaaS のテナント", "verify_email", `{"name":"山田","verify_url":"https://acme.haas.example.com/oidc/callback"}`, 422},
		{"NaaS に HaaS のポータル", "instance_ready", `{"name":"山田","netbox_id":"lab-01","url":"https://haas.example.com","admin_username":"a","admin_password":"b"}`, 422},
		{"HaaS に HaaS のテナント", "haas_instance_ready", `{"name":"山田","headscale_id":"acme","url":"https://acme.haas.example.com"}`, 202},
		{"HaaS に NaaS のテナント", "haas_instance_ready", `{"name":"山田","headscale_id":"acme","url":"https://lab-01.naas.example.com"}`, 422},
		{"HaaS に NaaS の利用者ポータル", "haas_instance_expiring",
			`{"name":"山田","headscale_id":"acme","url":"https://acme.haas.example.com","expires_at":"2027年1月27日","days_left":10,"portal_url":"https://naas.example.com/instances/x"}`, 422},
		{"HaaS に管理者ポータル（共通）", "haas_admin_new_request",
			`{"headscale_id":"acme","requester_email":"taro@example.com","admin_url":"https://naas.example.com:8443/haas/instances/x"}`, 202},
	} {
		if got := post(strings.ReplaceAll(c.template, "_", "-")+"-"+fmt.Sprint(c.want)+"-"+fmt.Sprint(len(c.data)), c.template, c.data); got != c.want {
			t.Errorf("%s: %d（期待 %d）", c.name, got, c.want)
		}
	}
}

func do(h http.Handler, method, path, token, body string) (*httptest.ResponseRecorder, map[string]any) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

const okBody = `{"template":"instance_deleted","to":"Taro@Example.com","data":{"name":"山田","netbox_id":"lab-01"},"idempotency_key":"k1"}`

func TestAuth(t *testing.T) {
	_, h := newServer(t)
	for _, tok := range []string{"", "wrong"} {
		rec, out := do(h, "POST", "/v1/messages", tok, okBody)
		if rec.Code != 401 || out["error"].(map[string]any)["code"] != "unauthorized" {
			t.Fatalf("%q: %d %v", tok, rec.Code, out)
		}
	}
	if rec, _ := do(h, "GET", "/v1/messages", "", ""); rec.Code != 401 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(h, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(h, "GET", "/readyz", "", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestCreateAndIdempotency(t *testing.T) {
	st, h := newServer(t)
	rec, out := do(h, "POST", "/v1/messages", "secret", okBody)
	if rec.Code != 202 || out["id"] == "" {
		t.Fatalf("%d %v", rec.Code, out)
	}
	id := out["id"]
	if st.saved[0].To != "taro@example.com" {
		t.Fatalf("宛先は小文字にそろえる: %q", st.saved[0].To)
	}
	if st.saved[0].Subject != "NetBox を削除しました（lab-01）" {
		t.Fatalf("件名: %q", st.saved[0].Subject)
	}
	rec, out = do(h, "POST", "/v1/messages", "secret", okBody)
	if rec.Code != 202 || out["id"] != id || len(st.saved) != 1 {
		t.Fatalf("同じ key は同じ id を返し、積み直さない: %d %v %d", rec.Code, out, len(st.saved))
	}
	other := strings.Replace(okBody, "Taro@Example.com", "jiro@example.com", 1)
	rec, out = do(h, "POST", "/v1/messages", "secret", other)
	if rec.Code != 409 {
		t.Fatalf("宛先が違えば 409: %d %v", rec.Code, out)
	}
}

func TestValidation(t *testing.T) {
	_, h := newServer(t)
	cases := []struct {
		name, body, field string
	}{
		{"data の欠落", `{"template":"instance_ready","to":"a@example.com","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "data.admin_password"},
		{"未知のテンプレート", `{"template":"spam","to":"a@example.com","data":{},"idempotency_key":"x"}`, "template"},
		{"宛先の改行", `{"template":"instance_deleted","to":"a@example.com\r\nBcc: v@example.net","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"宛先の LF", `{"template":"instance_deleted","to":"a@example.com\nBcc: v@example.net","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"複数の宛先", `{"template":"instance_deleted","to":"a@example.com, b@example.com","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"表示名付き", `{"template":"instance_deleted","to":"Evil <a@example.com>","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"ドメインなし", `{"template":"instance_deleted","to":"a@localhost","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"宛先なし", `{"template":"instance_deleted","data":{"name":"a","netbox_id":"b"},"idempotency_key":"x"}`, "to"},
		{"件名への注入", `{"template":"instance_deleted","to":"a@example.com","data":{"name":"a","netbox_id":"b\r\nBcc: v@example.net"},"idempotency_key":"x"}`, "data.netbox_id"},
		{"key の制御文字", `{"template":"instance_deleted","to":"a@example.com","data":{"name":"a","netbox_id":"b"},"idempotency_key":"a\nb"}`, "idempotency_key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec, out := do(h, "POST", "/v1/messages", "secret", c.body)
			if rec.Code != 422 {
				t.Fatalf("%d %v", rec.Code, out)
			}
			e := out["error"].(map[string]any)
			if e["code"] != "validation_failed" {
				t.Fatal(e)
			}
			if _, ok := e["fields"].(map[string]any)[c.field]; !ok {
				t.Fatalf("%s がない: %v", c.field, e["fields"])
			}
		})
	}
	if rec, _ := do(h, "POST", "/v1/messages", "secret", "{"); rec.Code != 400 {
		t.Fatal(rec.Code)
	}
}

func TestListHidesBody(t *testing.T) {
	_, h := newServer(t)
	if rec, out := do(h, "POST", "/v1/messages", "secret", `{"template":"instance_ready","to":"a@example.com","data":{"name":"a","netbox_id":"b","url":"https://b.naas.example.com","admin_username":"admin","admin_password":"TopSecret-123"},"idempotency_key":"r1"}`); rec.Code != 202 {
		t.Fatal(rec.Code, out)
	}
	rec, out := do(h, "GET", "/v1/messages?page=1&per_page=10", "secret", "")
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if strings.Contains(rec.Body.String(), "TopSecret") || strings.Contains(rec.Body.String(), `"data"`) {
		t.Fatalf("一覧に data が出ている: %s", rec.Body.String())
	}
	if out["total"].(float64) != 1 || out["page"].(float64) != 1 || out["per_page"].(float64) != 10 {
		t.Fatal(out)
	}
	item := out["items"].([]any)[0].(map[string]any)
	for _, k := range []string{"id", "template", "to", "subject", "status", "attempts", "created_at"} {
		if _, ok := item[k]; !ok {
			t.Errorf("%s がない", k)
		}
	}
	if rec, _ := do(h, "GET", "/v1/messages?status=bogus", "secret", ""); rec.Code != 422 {
		t.Fatal(rec.Code)
	}
	if rec, _ := do(h, "GET", "/v1/messages?per_page=1000", "secret", ""); rec.Code != 422 {
		t.Fatal(rec.Code)
	}
}

func TestListPageLimits(t *testing.T) {
	_, h := newServer(t)
	for _, q := range []string{"page=0", "page=-1", "page=x", "page=100001", "page=9223372036854775807", "page=99999999999999999999", "per_page=0"} {
		if rec, out := do(h, "GET", "/v1/messages?"+q, "secret", ""); rec.Code != 422 {
			t.Errorf("%s: %d %v", q, rec.Code, out)
		}
	}
	if rec, _ := do(h, "GET", "/v1/messages?page=100000&per_page=200", "secret", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}

func TestReadOnlyToken(t *testing.T) {
	st, h := newServer(t)
	if rec, _ := do(h, "GET", "/v1/messages", "readonly", ""); rec.Code != 200 {
		t.Fatalf("参照用のトークンで一覧が読める: %d", rec.Code)
	}
	rec, out := do(h, "POST", "/v1/messages", "readonly", okBody)
	if rec.Code != 403 || out["error"].(map[string]any)["code"] != "forbidden" || len(st.saved) != 0 {
		t.Fatalf("参照用のトークンでは送れない: %d %v", rec.Code, out)
	}
	if rec, _ := do(h, "POST", "/v1/messages/01JABCDEFGHJKMNPQRSTVWXYZ0/retry", "readonly", ""); rec.Code != 403 {
		t.Fatalf("参照用のトークンでは再送できない: %d", rec.Code)
	}
	if rec, _ := do(h, "GET", "/v1/messages", "readonlyx", ""); rec.Code != 401 {
		t.Fatal(rec.Code)
	}
}

func TestReadOnlyTokenUnset(t *testing.T) {
	r, _ := render.New()
	h := (&Server{Store: &memStore{byKey: map[string]*store.Message{}}, Renderer: r, Token: "secret",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}).Handler()
	// 未設定（空）のトークンで通ってしまわないこと
	req := httptest.NewRequest("GET", "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatal(rec.Code)
	}
}

func TestRetry(t *testing.T) {
	st, h := newServer(t)
	add := func(id, status string, data map[string]string) {
		st.byKey[id] = &store.Message{ID: id, IdempotencyKey: id, Status: status, Data: data, Attempts: 7}
	}
	add("01JAAAAAAAAAAAAAAAAAAAAAA1", "failed", map[string]string{"name": "a"})
	add("01JAAAAAAAAAAAAAAAAAAAAAA2", "failed", nil)
	add("01JAAAAAAAAAAAAAAAAAAAAAA3", "sent", nil)
	rec, out := do(h, "POST", "/v1/messages/01JAAAAAAAAAAAAAAAAAAAAAA1/retry", "secret", "")
	if rec.Code != 202 || out["status"] != "queued" || st.byKey["01JAAAAAAAAAAAAAAAAAAAAAA1"].Status != "queued" {
		t.Fatalf("%d %v", rec.Code, out)
	}
	cases := map[string]struct {
		code  int
		ecode string
	}{
		"01JAAAAAAAAAAAAAAAAAAAAAA2": {409, "data_purged"},
		"01JAAAAAAAAAAAAAAAAAAAAAA3": {409, "not_failed"},
		"01JAAAAAAAAAAAAAAAAAAAAAA1": {409, "not_failed"}, // 戻したあとは queued
		"01JAAAAAAAAAAAAAAAAAAAAAA9": {404, "not_found"},
		"not-a-ulid":                 {404, "not_found"},
	}
	for id, want := range cases {
		rec, out := do(h, "POST", "/v1/messages/"+id+"/retry", "secret", "")
		if rec.Code != want.code || out["error"].(map[string]any)["code"] != want.ecode {
			t.Errorf("%s: %d %v", id, rec.Code, out)
		}
	}
	if rec, _ := do(h, "POST", "/v1/messages/01JAAAAAAAAAAAAAAAAAAAAAA2/retry", "", ""); rec.Code != 401 {
		t.Fatal(rec.Code)
	}
}

func TestURLHosts(t *testing.T) {
	_, h := newServer(t)
	body := func(u string) string {
		return `{"template":"verify_email","to":"a@example.com","data":{"name":"a","verify_url":"` + u + `"},"idempotency_key":"` + u + `"}`
	}
	if rec, out := do(h, "POST", "/v1/messages", "secret", body("https://naas.example.com/verify?token=x")); rec.Code != 202 {
		t.Fatal(rec.Code, out)
	}
	for _, u := range []string{"https://evil.example.org/verify", "http://naas.example.com/verify", "https://naas.example.com.evil.example.org/"} {
		rec, out := do(h, "POST", "/v1/messages", "secret", body(u))
		if rec.Code != 422 {
			t.Errorf("%s: %d %v", u, rec.Code, out)
			continue
		}
		if _, ok := out["error"].(map[string]any)["fields"].(map[string]any)["data.verify_url"]; !ok {
			t.Errorf("%s: %v", u, out)
		}
	}
}
