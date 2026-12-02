package userportal_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
)

// restartCalls は tenant に送った restart の数。
func restartCalls(f *fakeupstream.Fake) int { return callCount(f, "/restart") }

// 他人のインスタンスは、確認の画面も送信も 404 にし、tenant の restart を呼ばない（いちばん大事な決まり）。
func TestRestartOthersInstanceIs404(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances")
	for _, id := range []string{othersID, "does-not-exist"} {
		e.c.Get("/instances/"+id+"/restart").Expect(t, http.StatusNotFound).NotContains(t, "noc-hq", `data-testid="restart-confirm"`)
		e.c.Post("/instances/"+id+"/restart", url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound).NotContains(t, "noc-hq")
	}
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("tenant restart was called %d times for someone else's instance", n)
	}
	if got := e.f.Instance(othersID).Status; got != "running" {
		t.Errorf("other owner's instance: %s", got)
	}
	// 詳細の画面が 404 なので、再起動の入口も出ない
	e.c.Get("/instances/"+othersID).Expect(t, http.StatusNotFound).NotContains(t, `data-testid="restart-link"`)
}

// HaaS の ID（佐藤さんの Headscale）を NaaS の利用者ポータルに送っても 404 で、restart は呼ばない。
func TestRestartHaaSIDIs404(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances")
	for _, id := range []string{fakeupstream.HOffice, fakeupstream.HOthers} {
		e.c.Get("/instances/"+id+"/restart").Expect(t, http.StatusNotFound).NotContains(t, `data-testid="restart-confirm"`)
		e.c.Post("/instances/"+id+"/restart", url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound)
	}
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("tenant restart was called %d times", n)
	}
}

func TestRestartRequiresLogin(t *testing.T) {
	e := setup(t)
	r := e.c.Get("/instances/" + running + "/restart")
	if r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
		t.Errorf("GET: %d %q, want a redirect to /login", r.Status, r.Location)
	}
	r = e.c.Post("/instances/"+running+"/restart", url.Values{"csrf": {"x"}})
	if r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
		t.Errorf("POST: %d %q, want a redirect to /login", r.Status, r.Location)
	}
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("tenant restart was called without login: %d", n)
	}
}

func TestRestartRequiresCSRF(t *testing.T) {
	e := loggedIn(t)
	path := "/instances/" + running + "/restart"
	e.c.Post(path, url.Values{}).Expect(t, http.StatusForbidden)
	e.c.Post(path, url.Values{"csrf": {"forged"}}).Expect(t, http.StatusForbidden)
	// 別のセッションのトークンも通らない
	other := tu.NewClient(t, e.portal.URL)
	other.MustLogin(fakeupstream.TanakaID)
	e.c.Post(path, url.Values{"csrf": {other.CSRF("/instances")}}).Expect(t, http.StatusForbidden)
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("tenant restart was called despite CSRF failure: %d", n)
	}
	if got := e.f.Instance(running).Status; got != "running" {
		t.Errorf("status: %s", got)
	}
}

func TestRestartFlow(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running

	// 稼働中の詳細に入口がある
	e.c.Get(page).Expect(t, 200).Contains(t, `data-testid="restart-panel"`, `href="/instances/`+running+`/restart"`)

	// 確認の画面：起きることを書き、送り先は自分のインスタンス
	r := e.c.Get(page+"/restart").Expect(t, 200)
	r.Contains(t, "NetBox を再起動する", `data-testid="restart-confirm"`, "lab-tokyo.",
		"数分のあいだ、NetBox は使えません。", "データは消えません。",
		`action="/instances/`+running+`/restart"`, `name="csrf"`, `href="/instances/`+running+`"`)
	r.NotContains(t, "確認のため", "Headscale", `data-testid="form-message"`)
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("opening the confirmation called tenant restart: %d", n)
	}

	// 送ると tenant に利用者として送り、詳細へ戻って「再起動を始めました」を出す
	r = e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if r.Location != page {
		t.Errorf("location: %q", r.Location)
	}
	calls := e.f.CallsTo("/v1/instances/" + running + "/restart")
	if len(calls) != 1 {
		t.Fatalf("restart calls: %v", calls)
	}
	if c := calls[0]; c.Caller != fakeupstream.CallerTenantUser || c.Body["actor_id"] != satoID || c.Body["actor_role"] != "user" {
		t.Errorf("restart call: %s %v", c, c.Body)
	}
	if got := e.f.Instance(running).Status; got != "updating" {
		t.Errorf("status: %s", got)
	}
	// 変更中の表示（状態の取り直しを含む）はそのまま動く
	d := e.c.Get(page).Expect(t, 200)
	// 再起動のジョブ（active_job_type=restart）なので、状態と順番待ちと文を再起動のものにする
	d.Contains(t, `data-flash="restarting"`, "再起動を始めました", `data-job="restart"`, "再起動の順番待ち", "再起動の順番を待っています",
		"前の処理が終わると、NetBox を再起動します。", `data-poll-url="/instances/`+running+`/status"`)
	d.NotContains(t, "変更の順番", "プラグインや MCP サーバーの変更を")
	// 一覧も同じ
	e.c.Get("/instances").Expect(t, 200).Contains(t, "再起動の順番待ち")
	// 順番が来たら「再起動中」
	e.f.Mu(func() { e.f.Instances[running].QueuePosition = 0 })
	d = e.c.Get(page).Expect(t, 200)
	d.Contains(t, "再起動中", "NetBox を再起動しています。")
	d.NotContains(t, "変更中", "順番")
	d.NotContains(t, `data-testid="restart-panel"`)
	e.c.GetJSON(page+"/status").Expect(t, 200).Contains(t, "updating")
}

// 稼働中でないものは、確認の画面も送信も tenant を呼ばずに詳細へ戻す（409 と同じお知らせ）。
func TestRestartNotRunning(t *testing.T) {
	e := loggedIn(t)
	for _, id := range []string{failed, "01JINST000000000000HOMENET", "01JINST00000000000COREWNET"} {
		page := "/instances/" + id
		e.c.Get(page).Expect(t, 200).NotContains(t, `data-testid="restart-panel"`)
		r := e.c.Get(page+"/restart").Expect(t, http.StatusSeeOther)
		if r.Location != page {
			t.Errorf("%s: location %q", id, r.Location)
		}
		e.c.Get(page).Contains(t, `data-flash="invalid_state"`)
		e.c.PostForm(page, page+"/restart", nil).Expect(t, http.StatusSeeOther)
		e.c.Get(page).Contains(t, `data-flash="invalid_state"`)
	}
	if n := restartCalls(e.f); n != 0 {
		t.Errorf("tenant restart was called for instances that are not running: %d", n)
	}
}

// tenant が 409（画面を開いたあとに状態が変わった）を返したら、詳細へ戻してお知らせを出す。
func TestRestartConflict(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusConflict, Code: "invalid_state"}
	})
	r := e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if r.Location != page {
		t.Errorf("location: %q", r.Location)
	}
	e.c.Get(page).Contains(t, `data-flash="invalid_state"`, "いまの状態ではこの操作はできません")
}

// 前の再起動から 300 秒たっていなければ、確認の画面に「あと N 分ほど」（切り上げ）を出す。
func TestRestartCooldown(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	cases := []struct {
		ago  time.Duration
		want string
	}{
		{10 * time.Second, "あと 5 分ほどで再起動できます"},  // 残り 290 秒
		{239 * time.Second, "あと 2 分ほどで再起動できます"}, // 残り 61 秒
		{241 * time.Second, "あと 1 分ほどで再起動できます"}, // 残り 59 秒
		{299 * time.Second, "あと 1 分ほどで再起動できます"}, // 残り 1 秒
	}
	for _, tc := range cases {
		e.f.MarkRestarted(running, time.Now().Add(-tc.ago))
		r := e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusTooManyRequests)
		r.Contains(t, tc.want, `data-code="restart_cooldown"`, `data-testid="restart-confirm"`, `action="/instances/`+running+`/restart"`)
		if got := e.f.Instance(running).Status; got != "running" {
			t.Fatalf("status after 429: %s", got)
		}
	}
	// 待つ秒数が分からない 429 でも、確認の画面で待つように伝える
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusTooManyRequests, Code: "restart_cooldown"}
	})
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusTooManyRequests).
		Contains(t, "少し待ってから、もう一度お試しください", `data-code="restart_cooldown"`)

	// 間隔があけば再起動できる
	e.f.MarkRestarted(running, time.Now().Add(-301*time.Second))
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(running).Status; got != "updating" {
		t.Errorf("status: %s", got)
	}
}

func TestRestartUpstreamErrors(t *testing.T) {
	e := loggedIn(t)
	page := "/instances/" + running
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusServiceUnavailable, Code: "unavailable"}
	})
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusBadGateway).Contains(t, "一時的に表示できません")
	// 持ち主を確かめたあとに tenant が 404 を返しても 404
	e.f.Mu(func() {
		e.f.FailNext["POST /v1/instances/:id/restart"] = fakeupstream.FakeError{Status: http.StatusNotFound, Code: "not_found"}
	})
	e.c.PostForm(page+"/restart", page+"/restart", nil).Expect(t, http.StatusNotFound)
	// 確認の画面を開くときに tenant に届かなければ 502
	e.f.Mu(func() {
		e.f.FailNext["GET /v1/instances/:id"] = fakeupstream.FakeError{Status: http.StatusServiceUnavailable, Code: "unavailable"}
	})
	e.c.Get(page+"/restart").Expect(t, http.StatusBadGateway)
	if got := e.f.Instance(running).Status; got != "running" {
		t.Errorf("status: %s", got)
	}
}
