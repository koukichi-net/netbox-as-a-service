package fakeupstream

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func postAs(t *testing.T, h http.Handler, token, path string, body map[string]any) (int, http.Header, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, w.Header(), m
}

// 偽の restart は tenant と同じ順に確かめる：持ち主（404）→ 稼働中か（409）→ 利用者だけ前の再起動からの間隔（429）。
func TestFakeRestart(t *testing.T) {
	f := New(Tokens{TenantUser: "u", TenantAdmin: "a"}, "example.test", "")
	f.Seed()
	h := NewHaaS(HaaSTokens{User: "hu", Admin: "ha"}, "example.test")
	h.Seed()
	for _, c := range []struct {
		name               string
		h                  http.Handler
		user, admin        string
		running, notRun    string
		others             string
		mark               func(string, time.Time)
		status, restartJob func(id string) string
	}{
		{"naas", f, "u", "a", "01JINST00000000000LABTOKYO", "01JINST00000000000EDGELABX", "01JINST0000000000000NOCHQX", f.MarkRestarted,
			func(id string) string { return f.Instance(id).Status },
			func(id string) string { return f.restartJobOf(id) }},
		{"haas", h, "hu", "ha", HOffice, HOld, HOthers, h.MarkRestarted,
			func(id string) string { return h.Instance(id).Status },
			func(id string) string { return h.restartJobOf(id) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			user := map[string]any{"actor_id": SatoID, "actor_role": "user"}
			path := func(id string) string { return "/v1/instances/" + id + "/restart" }
			if code, _, m := postAs(t, c.h, c.user, path(c.others), user); code != 404 {
				t.Errorf("others: %d %v", code, m)
			}
			if code, _, _ := postAs(t, c.h, c.user, path("nope"), user); code != 404 {
				t.Errorf("missing: %d", code)
			}
			if code, _, m := postAs(t, c.h, c.user, path(c.notRun), user); code != 409 {
				t.Errorf("not running: %d %v", code, m)
			}
			if code, _, _ := postAs(t, c.h, c.user, path(c.running), map[string]any{"actor_id": SatoID, "actor_role": "admin"}); code != 403 {
				t.Errorf("user token as admin: %d", code)
			}
			c.mark(c.running, time.Now().Add(-100*time.Second))
			code, hdr, m := postAs(t, c.h, c.user, path(c.running), user)
			e, _ := m["error"].(map[string]any)
			if code != 429 || e["code"] != "restart_cooldown" || e["retry_after_seconds"] != float64(200) || hdr.Get("Retry-After") != "200" {
				t.Errorf("cooldown: %d %v %q", code, m, hdr.Get("Retry-After"))
			}
			// 管理者には間隔が効かない
			code, _, m = postAs(t, c.h, c.admin, path(c.running), map[string]any{"actor_id": AdminID, "actor_role": "admin"})
			in, _ := m["instance"].(map[string]any)
			if code != 200 || in["status"] != "updating" || c.status(c.running) != "updating" {
				t.Errorf("admin: %d %v", code, m)
			}
			if c.restartJob(c.running) == "" {
				t.Error("no restart job was queued")
			}
		})
	}
}

func (f *Fake) restartJobOf(id string) (out string) {
	f.Mu(func() {
		for jid, j := range f.Jobs {
			if j.InstanceID == id && j.Type == "restart" {
				out = jid
			}
		}
	})
	return out
}

func (h *HaaS) restartJobOf(id string) (out string) {
	h.Mu(func() {
		for jid, j := range h.Jobs {
			if j.InstanceID == id && j.Type == "restart" {
				out = jid
			}
		}
	})
	return out
}
