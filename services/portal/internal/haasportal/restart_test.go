package haasportal_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasportal"
)

func haasRestartCalls(h *fakeupstream.HaaS) int {
	n := 0
	for _, c := range h.CallLog() {
		if strings.HasSuffix(c, "/restart") {
			n++
		}
	}
	return n
}

// 他人の Headscale は、確認の画面も送信も 404 にし、haas-tenant の restart を呼ばない。
func TestRestartOthersInstanceIs404(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances")
	for _, id := range []string{others, "does-not-exist"} {
		e.c.Get(inst(id, "/restart")).Expect(t, http.StatusNotFound).NotContains(t, "noc-tailnet", `data-testid="restart-confirm"`)
		e.c.Post(inst(id, "/restart"), url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound).NotContains(t, "noc-tailnet")
	}
	if n := haasRestartCalls(e.h); n != 0 {
		t.Errorf("haas-tenant restart was called %d times for someone else's instance", n)
	}
}

// NaaS の ID（佐藤さんの NetBox）を HaaS の利用者ポータルに送っても 404 で、restart はどちらにも送らない。
func TestRestartNaaSIDIs404(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances")
	for _, id := range []string{"01JINST00000000000LABTOKYO", "01JINST0000000000000NOCHQX"} {
		e.c.Get(inst(id, "/restart")).Expect(t, http.StatusNotFound).NotContains(t, `data-testid="restart-confirm"`, "lab-tokyo")
		e.c.Post(inst(id, "/restart"), url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound)
	}
	if n := haasRestartCalls(e.h); n != 0 {
		t.Errorf("haas-tenant restart was called %d times", n)
	}
	for _, c := range e.f.CallLog() {
		if strings.HasSuffix(c, "/restart") {
			t.Errorf("NaaS tenant was called: %s", c)
		}
	}
}

func TestRestartRequiresLoginAndCSRF(t *testing.T) {
	anon := setup(t)
	r := anon.c.Get(inst(office, "/restart"))
	if r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
		t.Errorf("GET without login: %d %q", r.Status, r.Location)
	}
	r = anon.c.Post(inst(office, "/restart"), url.Values{"csrf": {"x"}})
	if r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
		t.Errorf("POST without login: %d %q", r.Status, r.Location)
	}

	e := loggedIn(t)
	e.c.Post(inst(office, "/restart"), url.Values{}).Expect(t, http.StatusForbidden)
	e.c.Post(inst(office, "/restart"), url.Values{"csrf": {"forged"}}).Expect(t, http.StatusForbidden)
	if n := haasRestartCalls(anon.h) + haasRestartCalls(e.h); n != 0 {
		t.Errorf("haas-tenant restart was called: %d", n)
	}
}

func TestRestartFlow(t *testing.T) {
	e := loggedIn(t)
	page := inst(office, "")
	e.c.Get(page).Expect(t, 200).Contains(t, `data-testid="restart-panel"`, `href="/instances/`+office+`/restart"`)

	r := e.c.Get(page+"/restart").Expect(t, 200)
	r.Contains(t, "Headscale を再起動する", `data-testid="restart-confirm"`,
		"端末を新しくつなぐことはできません", "すでにつながっている端末どうしの通信は続きます",
		"ユーザー、端末、キー、設定は消えません。", "終わるまで、ほかのタブは開けません。",
		`action="/instances/`+office+`/restart"`)
	r.NotContains(t, "NetBox", "確認のため")

	r = e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if r.Location != page {
		t.Errorf("location: %q", r.Location)
	}
	calls := e.h.CallsTo("/v1/instances/" + office + "/restart")
	if len(calls) != 1 {
		t.Fatalf("restart calls: %v", calls)
	}
	if c := calls[0]; c.Caller != fakeupstream.CallerHaaSUser || c.Body["actor_id"] != satoID || c.Body["actor_role"] != "user" {
		t.Errorf("restart call: %s %v", c, c.Body)
	}
	d := e.c.Get(page).Expect(t, 200)
	d.Contains(t, `data-flash="restarting"`, "再起動を始めました", `data-testid="updating"`, `data-job="restart"`, "再起動の順番待ち",
		"前の処理が終わると、Headscale を再起動します。", "タブは再起動が終わると開けます。", `data-poll-url="/instances/`+office+`/status"`)
	d.NotContains(t, "変更の順番", "設定の変更を始めます")
	e.c.Get("/instances").Expect(t, 200).Contains(t, "再起動の順番待ち")
	e.h.Mu(func() { e.h.Instances[office].QueuePosition = 0 })
	e.c.Get(page).Expect(t, 200).Contains(t, "再起動中", "Headscale を再起動しています。")
	d.NotContains(t, `data-testid="restart-panel"`)
	// 変更中はタブを開けない（これまでどおり）
	e.c.Get(inst(office, "/users")).Expect(t, http.StatusSeeOther)
}

func TestRestartNotRunningAndErrors(t *testing.T) {
	e := loggedIn(t)
	for _, id := range []string{edge, test} {
		r := e.c.Get(inst(id, "/restart")).Expect(t, http.StatusSeeOther)
		if r.Location != inst(id, "") {
			t.Errorf("%s: %q", id, r.Location)
		}
		e.c.PostForm(inst(id, ""), inst(id, "/restart"), nil).Expect(t, http.StatusSeeOther)
		e.c.Get(inst(id, "")).Contains(t, `data-flash="invalid_state"`)
	}
	if n := haasRestartCalls(e.h); n != 0 {
		t.Errorf("haas-tenant restart was called for instances that are not running: %d", n)
	}

	// 429：あと何分（切り上げ）
	e.h.MarkRestarted(office, time.Now().Add(-239*time.Second))
	e.c.PostForm(inst(office, "/restart"), inst(office, "/restart"), nil).Expect(t, http.StatusTooManyRequests).
		Contains(t, "あと 2 分ほどで再起動できます", `data-code="restart_cooldown"`, "Headscale を再起動する")
	// 409
	e.h.Mu(func() {
		e.h.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusConflict, Code: "invalid_state"}
	})
	e.c.PostForm(inst(office, "/restart"), inst(office, "/restart"), nil).Expect(t, http.StatusSeeOther)
	e.c.Get(inst(office, "")).Contains(t, `data-flash="invalid_state"`)
	// haas-tenant に届かない
	e.h.Mu(func() {
		e.h.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusServiceUnavailable, Code: "unavailable"}
	})
	e.c.PostForm(inst(office, "/restart"), inst(office, "/restart"), nil).Expect(t, http.StatusBadGateway)
	if got := e.h.Instance(office).Status; got != "running" {
		t.Errorf("status: %s", got)
	}
}

func TestRestartRoutesAreRegistered(t *testing.T) {
	seen := map[string]bool{}
	for _, rt := range haasportal.New(setup(t).portal.Server, nil, nil).Routes() {
		seen[rt.Pattern] = !rt.Public
	}
	for _, p := range []string{"GET /instances/{id}/restart", "POST /instances/{id}/restart"} {
		if !seen[p] {
			t.Errorf("%s is not registered behind login", p)
		}
	}
}
