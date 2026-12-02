package adminportal_test

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
)

// 管理者はどのインスタンスでも、前の再起動からの間隔に関係なく再起動できる。tenant には管理者として送る。
func TestAdminRestart(t *testing.T) {
	e := admin(t)
	page := "/instances/" + running // 佐藤さんのもの
	e.c.Get(page).Expect(t, 200).Contains(t, `data-testid="restart-panel"`, `href="/instances/`+running+`/restart"`)
	r := e.c.Get(page+"/restart").Expect(t, 200)
	r.Contains(t, "NetBox を再起動する", `data-testid="restart-confirm"`, "数分のあいだ、NetBox は使えません。", `action="/instances/`+running+`/restart"`)

	// 利用者が再起動した直後でも断られない
	e.f.MarkRestarted(running, time.Now())
	e.f.Mu(func() { e.f.Advance = time.Nanosecond })
	r = e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if r.Location != page {
		t.Errorf("location: %q", r.Location)
	}
	calls := e.f.CallsTo("/v1/instances/" + running + "/restart")
	if len(calls) != 1 || calls[0].Caller != fakeupstream.CallerTenantAdmin || calls[0].Body["actor_role"] != "admin" || calls[0].Body["actor_id"] != adminID {
		t.Fatalf("restart calls: %v", calls)
	}
	ev := e.f.Events[running]
	if last := ev[len(ev)-1]; last.Type != "restart_requested" || last.ActorRole != "admin" {
		t.Errorf("event: %+v", last)
	}

	// 終わると稼働中に戻り、履歴とジョブに「再起動」が出る。ジョブのログの画面も出る（見本の順番待ちは飛ばす）
	e.f.Mu(func() { e.f.Instances[running].QueuePosition = 0 })
	d := e.c.Get(page).Expect(t, 200)
	d.Contains(t, `data-flash="restarting"`, "再起動を始めました", "再起動の受付", "再起動完了")
	var jobID string
	e.f.Mu(func() {
		for id, j := range e.f.Jobs {
			if j.InstanceID == running && j.Type == "restart" {
				jobID = id
			}
		}
	})
	if jobID == "" {
		t.Fatal("no restart job")
	}
	d.Contains(t, `href="/jobs/`+jobID+`"`)
	j := e.c.Get("/jobs/"+jobID).Expect(t, 200)
	j.Contains(t, "再起動のログ", `data-job-status="succeeded"`, "stage restart を始める", "lab-tokyo")
	if got := e.f.Instance(running).Status; got != "running" {
		t.Errorf("status: %s", got)
	}
}

// 失敗した再起動の文と、再試行で再起動をやり直すこと。
func TestAdminRestartFailedAndRetry(t *testing.T) {
	e := admin(t)
	page := "/instances/" + running
	e.f.Mu(func() {
		it := e.f.Instances[running]
		it.Status, it.FailedJobType, it.LastError = "failed", "restart", "netbox did not become healthy within 15m0s"
	})
	r := e.c.Get(page).Expect(t, 200)
	r.Contains(t, `data-job="restart"`, "再起動に失敗しました", "再試行すると再起動をやり直します", "再起動の受付")
	r.NotContains(t, `data-testid="restart-panel"`)
	e.c.Get(page+"/restart").Expect(t, http.StatusSeeOther)
	e.c.PostForm(page, page+"/retry", nil).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(running).Status; got != "updating" {
		t.Errorf("status after retry: %s", got)
	}
	if n := len(e.f.CallsTo("/v1/instances/" + running + "/restart")); n != 0 {
		t.Errorf("restart was called: %d", n)
	}
	// 利用者ポータルの順番待ちなどの一覧の文にも再起動が入る
	e.c.Get("/jobs").Expect(t, 200).Contains(t, "構築・変更・再起動・削除は 1 件ずつ順に行います。")
}

func TestAdminRestartErrors(t *testing.T) {
	e := admin(t)
	page := "/instances/" + running
	e.c.Get("/instances/nope/restart").Expect(t, http.StatusNotFound)
	tok := e.c.CSRF(page)
	e.c.Post("/instances/nope/restart", url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound)
	e.c.Post(page+"/restart", url.Values{}).Expect(t, http.StatusForbidden)
	e.c.Post(page+"/restart", url.Values{"csrf": {"forged"}}).Expect(t, http.StatusForbidden)
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusServiceUnavailable, Code: "unavailable"}
	})
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusBadGateway)
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusConflict, Code: "invalid_state"}
	})
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	e.c.Get(page).Contains(t, `data-flash="invalid_state"`)
	if got := e.f.Instance(running).Status; got != "running" {
		t.Errorf("status: %s", got)
	}
	// 管理者の権限が要ることは TestEveryRouteRequiresAdmin（すべての経路を回す）で確かめる
}

// HaaS：管理者はどの Headscale でも再起動でき、ジョブのログも出る。
func TestHaaSAdminRestart(t *testing.T) {
	e := setupHaaS(t, true)
	id := fakeupstream.HOffice
	page := "/haas/instances/" + id
	e.c.Get(page).Expect(t, 200).Contains(t, `data-testid="restart-panel"`, `href="/haas/instances/`+id+`/restart"`)
	r := e.c.Get(page+"/restart").Expect(t, 200)
	r.Contains(t, "Headscale を再起動する", "すでにつながっている端末どうしの通信は続きます", `action="/haas/instances/`+id+`/restart"`,
		`href="/haas/instances/`+id+`"`, `data-product="haas" aria-current="true"`)
	r.NotContains(t, "ほかのタブは開けません")

	e.h.MarkRestarted(id, time.Now())
	e.h.Mu(func() { e.h.Advance = time.Nanosecond })
	r = e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if r.Location != page {
		t.Errorf("location: %q", r.Location)
	}
	calls := e.h.CallsTo("/v1/instances/" + id + "/restart")
	if len(calls) != 1 || calls[0].Caller != fakeupstream.CallerHaaSAdmin || calls[0].Body["actor_role"] != "admin" {
		t.Fatalf("restart calls: %v", calls)
	}
	for _, c := range e.f.CallsTo("/restart") {
		t.Errorf("NaaS tenant got %s", c)
	}
	e.h.Mu(func() { e.h.Instances[id].QueuePosition = 0 })
	d := e.c.Get(page).Expect(t, 200)
	d.Contains(t, `data-flash="restarting"`, "再起動の受付", "再起動完了")
	var jobID string
	e.h.Mu(func() {
		for jid, j := range e.h.Jobs {
			if j.InstanceID == id && j.Type == "restart" {
				jobID = jid
			}
		}
	})
	if jobID == "" {
		t.Fatal("no restart job")
	}
	e.c.Get("/haas/jobs/"+jobID).Expect(t, 200).Contains(t, "再起動のログ", "office-vpn", `<span class="log-src">headscale</span>`)
	// 稼働中でなければ戻す
	e.c.Get("/haas/instances/"+fakeupstream.HEdge+"/restart").Expect(t, http.StatusSeeOther)
}

// 再起動の途中は、詳細、一覧、順番待ちの画面で「再起動」と出す（active_job_type=restart）。変更のものは「変更」のまま。
func TestAdminShowsRestartingStatus(t *testing.T) {
	e := admin(t)
	page := "/instances/" + running
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	e.c.Get(page).Expect(t, 200).Contains(t, "再起動の順番待ち", "再起動の順番を待っています")
	e.c.Get("/instances").Expect(t, 200).Contains(t, "再起動の順番待ち", "変更の順番待ち")
	e.c.Get("/jobs").Expect(t, 200).Contains(t, "再起動の順番待ち", "変更の順番待ち")
	e.f.Mu(func() { e.f.Instances[running].QueuePosition = 0 })
	e.c.Get(page).Expect(t, 200).Contains(t, "再起動中")

	h := setupHaaS(t, true)
	hpage := "/haas/instances/" + fakeupstream.HOffice
	h.c.PostForm(hpage+"/restart", hpage+"/restart", nil).Expect(t, http.StatusSeeOther)
	h.c.Get(hpage).Expect(t, 200).Contains(t, "再起動の順番待ち")
	h.c.Get("/haas/jobs").Expect(t, 200).Contains(t, "再起動の順番待ち")
}
