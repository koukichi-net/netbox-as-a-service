package adminportal_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
)

const (
	osaka  = "01JINST000000000000DCOSAKA" // 構築中（ジョブが動いている）
	kobeID = "01JINST000000000000LABKOBE"
)

// jobPoll は …/logs/status の応答。
type jobPoll struct {
	Job struct {
		Status, Label, Tone, Finished, Duration, Attempts string
		Done                                              bool
	} `json:"job"`
	Lines []struct {
		Seq                                int64
		Time, Stage, Source, Message, Kind string
		Tag                                string
		Container                          bool
		Attempt                            int
		NewAttempt                         bool `json:"new_attempt"`
	} `json:"lines"`
	NextAfter int64 `json:"next_after"`
	Attempt   int   `json:"attempt"`
	More      bool  `json:"more"`
}

func pollJSON(t *testing.T, e env, path string) jobPoll {
	t.Helper()
	r := e.c.GetJSON(path).Expect(t, http.StatusOK)
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content-type %q", ct)
	}
	var p jobPoll
	if err := json.Unmarshal([]byte(r.Body), &p); err != nil {
		t.Fatalf("%s: %v %.200s", path, err, r.Body)
	}
	return p
}

// 終わったジョブ：段階の区切り、エラー、コンテナの行を出す。テナントのコンテナが出した HTML は文字として出す。
func TestJobLogPageEscapesAndMarksLines(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/jobs/"+fakeupstream.JobEdge).Expect(t, http.StatusOK)
	r.Contains(t, "構築のログ", `data-job-status="failed"`, "失敗", `href="/instances/`+failed+`"`, "edge-lab",
		`<span class="log-tag">開始</span>stage image を始める`, `<span class="log-tag">終了</span>stage image が終わった`,
		`class="log-line is-error"`, `<span class="log-tag">エラー</span>`, `class="log-line is-warn"`, `class="log-line is-container"`,
		`<span class="log-src">postgres</span>`, `id="show-container" checked`, `data-job-field="attempts">3 回目`, fakeupstream.JobEdge)
	// HTML として解釈させない（自動のエスケープ）
	r.Contains(t, `&lt;script&gt;alert(&#34;xss&#34;)&lt;/script&gt;`, `&lt;img src=x onerror=&#34;alert(document.cookie)&#34;&gt;`)
	r.NotContains(t, `<script>alert`, `<img src=x`, `</span></li></ol> `)
	// 終わったジョブは続きを読まない
	r.NotContains(t, "data-log-url", "data-poll-url")
	// 長い行もそのまま出す
	if !strings.Contains(r.Body, "Traceback: File") {
		t.Error("long line missing")
	}
}

// 動いているジョブ：画面は続きを読む経路を持ち、経路は after より後ろの行だけを返す。終わったら done になる。
func TestJobLogStatusFollowsRunningJob(t *testing.T) {
	e := admin(t)
	// 時間で行が増えないようにしてから数える
	e.f.Mu(func() { e.f.Jobs[fakeupstream.JobOsaka].LiveEvery = 0 })
	n := 0
	e.f.Mu(func() { n = len(e.f.Jobs[fakeupstream.JobOsaka].Lines) })
	page := "/jobs/" + fakeupstream.JobOsaka
	r := e.c.Get(page).Expect(t, http.StatusOK)
	r.Contains(t, `data-log-url="/jobs/`+fakeupstream.JobOsaka+`/logs/status"`, fmt.Sprintf(`data-log-after="%d"`, n), "実行中", "2 秒ごとに続きを読んでいます")
	r.NotContains(t, "data-poll-url") // 画面全体の読み直しはしない

	status := page + "/logs/status"
	p := pollJSON(t, e, fmt.Sprintf("%s?after=%d", status, n))
	if len(p.Lines) != 0 || p.NextAfter != int64(n) || p.More || p.Job.Done || p.Job.Status != "running" {
		t.Fatalf("no new lines: %+v", p)
	}
	e.f.AppendJobLog(fakeupstream.JobOsaka,
		fakeupstream.LogLine{Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "info", Message: `<script>alert(1)</script>`},
		fakeupstream.LogLine{Stage: "wait_healthy", Stream: "step", Level: "error", Message: "stage wait_healthy に失敗した"})
	raw := e.c.GetJSON(fmt.Sprintf("%s?after=%d", status, n)).Expect(t, http.StatusOK)
	// JSON の中でも < と > はエスケープされる（画面の JS は textContent で入れる）
	if strings.Contains(raw.Body, "<script>") || !strings.Contains(raw.Body, "\\u003cscript\\u003e") {
		t.Errorf("not escaped: %s", raw.Body)
	}
	p = pollJSON(t, e, fmt.Sprintf("%s?after=%d", status, n))
	if len(p.Lines) != 2 || p.NextAfter != int64(n+2) || p.Lines[0].Seq != int64(n+1) {
		t.Fatalf("lines: %+v", p)
	}
	if l := p.Lines[0]; !l.Container || l.Source != "netbox" || l.Message != `<script>alert(1)</script>` || l.Kind != "" {
		t.Errorf("container line: %+v", l)
	}
	if l := p.Lines[1]; l.Kind != "error" || l.Tag != "エラー" || l.Container {
		t.Errorf("error line: %+v", l)
	}
	// 1 回に読めないほど増えたら more（画面はすぐ続きを読む）
	many := make([]fakeupstream.LogLine, 1500)
	for i := range many {
		many[i] = fakeupstream.LogLine{Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "info", Message: fmt.Sprintf("line %d", i)}
	}
	e.f.AppendJobLog(fakeupstream.JobOsaka, many...)
	p = pollJSON(t, e, fmt.Sprintf("%s?after=%d", status, n+2))
	if len(p.Lines) != 500 || !p.More {
		t.Fatalf("paging: %d more=%v", len(p.Lines), p.More)
	}
	got := len(p.Lines)
	for p.More {
		p = pollJSON(t, e, fmt.Sprintf("%s?after=%d", status, p.NextAfter))
		got += len(p.Lines)
	}
	if got != 1500 {
		t.Fatalf("paging total: %d", got)
	}
	// 終わったら done（画面は止まる）
	e.f.FinishJob(fakeupstream.JobOsaka, "succeeded")
	p = pollJSON(t, e, fmt.Sprintf("%s?after=%d", status, p.NextAfter))
	if !p.Job.Done || p.Job.Label != "完了" || p.Job.Tone != "ok" || p.Job.Finished == "—" {
		t.Errorf("finished: %+v", p.Job)
	}
	// after が不正なら最初から
	p = pollJSON(t, e, status+"?after=abc")
	if len(p.Lines) != 500 || p.Lines[0].Seq != 1 {
		t.Errorf("bad after: %d %d", len(p.Lines), p.Lines[0].Seq)
	}
	// 読み直した画面は終わったジョブとして出す
	e.c.Get(page).Expect(t, http.StatusOK).NotContains(t, "data-log-url")
	// tenant には管理者ポータルのトークンだけで聞く
	for _, c := range e.f.CallsTo("/v1/jobs/") {
		if c.Caller != fakeupstream.CallerTenantAdmin || c.Method != http.MethodGet {
			t.Errorf("%s by %s", c, c.Caller)
		}
	}
}

// 5000 行（上限の行を入れて 5001 行）のジョブは、開いたときにすべて読んで描く。
func TestJobLogPageLoadsAllLines(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/jobs/"+fakeupstream.JobKobe).Expect(t, http.StatusOK)
	r.Contains(t, "5,001 行", "seq=4999 ", "ログの上限（5000 行）に達したので、以降は記録しない", `href="/instances/`+kobeID+`"`)
	if n := strings.Count(r.Body, `<li class="log-line`); n != 5001 {
		t.Errorf("lines rendered: %d", n)
	}
	var afters []string
	for _, c := range e.f.CallsTo("/v1/jobs/" + fakeupstream.JobKobe + "/logs") {
		afters = append(afters, c.Query)
	}
	if len(afters) != 11 || !strings.Contains(afters[0], "after=0") || !strings.Contains(afters[10], "after=5000") || !strings.Contains(afters[0], "limit=500") {
		t.Errorf("calls: %v", afters)
	}
}

func TestJobLogNotFound(t *testing.T) {
	e := admin(t)
	e.c.Get("/jobs/01JJOBNOPE").Expect(t, http.StatusNotFound)
	r := e.c.GetJSON("/jobs/01JJOBNOPE/logs/status").Expect(t, http.StatusNotFound)
	r.Contains(t, `"code":"not_found"`)
	// tenant が落ちていたら、続きの経路は 502（画面の JS はもう一度読む）
	e.f.Mu(func() {
		e.f.FailNext["GET /v1/jobs/:id/logs"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"}
	})
	e.c.GetJSON("/jobs/"+fakeupstream.JobOsaka+"/logs/status").Expect(t, http.StatusBadGateway)
	// 順番待ちのジョブは、行が無いことを出す
	e.c.Get("/jobs/"+fakeupstream.JobBranch).Expect(t, http.StatusOK).Contains(t, "順番待ち", "まだログはありません", `data-log-url=`)
	// インスタンスが読めなくても、ログは出す
	e.f.Mu(func() {
		e.f.FailNext["GET /v1/instances/:id"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"}
	})
	e.c.Get("/jobs/"+fakeupstream.JobEdge).Expect(t, http.StatusOK).Contains(t, `href="/instances/`+failed+`">`+failed)
}

// インスタンスの詳細：ジョブの履歴（新しい順）。動いているジョブは上に目立たせ、失敗したらそのログへの導線を出す。
func TestInstanceShowsJobHistory(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/instances/"+osaka).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="job-history"`, `data-testid="job-current"`, "構築のジョブが実行中です", `href="/jobs/`+fakeupstream.JobOsaka+`"`)
	r = e.c.Get("/instances/"+failed).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="failed-job-log"`, `href="/jobs/`+fakeupstream.JobEdge+`"`, "（3 回目）", "失敗したジョブのログを見る")
	r.NotContains(t, `data-testid="job-current"`)
	r = e.c.Get("/instances/"+running).Expect(t, http.StatusOK)
	r.Contains(t, `data-job-status="succeeded"`, "完了", `href="/jobs/`+fakeupstream.JobTokyo+`"`, "ログを見る")
	e.c.Get("/instances/"+"01JINST000000000000LABNARA").Expect(t, http.StatusOK).Contains(t, "ジョブはまだありません")
	e.c.Get("/instances/"+"01JINST0000000000BRANCH01A").Expect(t, http.StatusOK).Contains(t, "構築のジョブが順番を待っています")
	// 一覧が読めなくても、詳細は出す
	e.f.Mu(func() {
		e.f.FailNext["GET /v1/instances/:id/jobs"] = fakeupstream.FakeError{Status: 503, Code: "unavailable"}
	})
	e.c.Get("/instances/"+running).Expect(t, http.StatusOK).Contains(t, "ジョブの一覧を読めませんでした", "lab-tokyo")
	for _, c := range e.f.CallsTo("/v1/instances/" + running + "/jobs") {
		if c.Caller != fakeupstream.CallerTenantAdmin || !strings.Contains(c.Query, "limit=20") {
			t.Errorf("%s by %s ?%s", c, c.Caller, c.Query)
		}
	}
}

// HaaS：ログの画面、続き、詳細の履歴、順番待ちの画面からの導線。
func TestHaaSJobLogs(t *testing.T) {
	e := setupHaaS(t, true)
	r := e.c.Get("/haas/jobs/"+fakeupstream.HJobOld).Expect(t, http.StatusOK)
	r.Contains(t, "構築のログ", "old-mesh", `href="/haas/instances/`+fakeupstream.HOld+`"`, `&lt;script&gt;alert(&#34;xss&#34;)&lt;/script&gt;`,
		`<span class="log-src">headscale</span>`, `data-product="haas" aria-current="true"`)
	r.NotContains(t, `<script>alert`)
	e.h.Mu(func() { e.h.Jobs[fakeupstream.HJobEdge].LiveEvery = 0 })
	r = e.c.Get("/haas/jobs/"+fakeupstream.HJobEdge).Expect(t, http.StatusOK)
	r.Contains(t, `data-log-url="/haas/jobs/`+fakeupstream.HJobEdge+`/logs/status"`)
	e.h.AppendJobLog(fakeupstream.HJobEdge, fakeupstream.LogLine{Stage: "wait_healthy", Stream: "container", Source: "headscale", Level: "info", Message: "ready"})
	p := pollJSON(t, e.env, "/haas/jobs/"+fakeupstream.HJobEdge+"/logs/status?after=0")
	if len(p.Lines) == 0 || p.Lines[len(p.Lines)-1].Message != "ready" {
		t.Errorf("haas poll: %+v", p)
	}
	r = e.c.Get("/haas/instances/"+fakeupstream.HOffice).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="job-history"`, "変更", `href="/haas/jobs/`+fakeupstream.HJobOffice+`"`, `href="/haas/jobs/`+fakeupstream.HJobOffRe+`"`)
	if strings.Index(r.Body, fakeupstream.HJobOffRe) > strings.Index(r.Body, fakeupstream.HJobOffice) {
		t.Error("新しい順に並んでいない")
	}
	e.c.Get("/haas/instances/"+fakeupstream.HOld).Expect(t, http.StatusOK).Contains(t, `data-testid="failed-job-log"`, `href="/haas/jobs/`+fakeupstream.HJobOld+`"`)
	e.c.Get("/haas/jobs").Expect(t, http.StatusOK).Contains(t, `href="/haas/jobs/`+fakeupstream.HJobEdge+`"`, `href="/haas/jobs/`+fakeupstream.HJobQueue+`"`)
	e.c.Get("/haas/jobs/nope").Expect(t, http.StatusNotFound)
	// HaaS の操作は NaaS の tenant に送らない、haas-tenant には管理者ポータルのトークンで聞く
	for _, c := range e.f.CallsTo("/v1/jobs/") {
		t.Errorf("NaaS tenant got %s", c)
	}
	for _, c := range e.h.CallsTo("/jobs") {
		if c.Caller != fakeupstream.CallerHaaSAdmin {
			t.Errorf("%s by %s", c, c.Caller)
		}
	}
	// HaaS が無ければ経路も無い
	e2 := admin(t)
	e2.c.Get("/haas/jobs/"+fakeupstream.HJobOld).Expect(t, http.StatusNotFound)
	e2.c.GetJSON("/haas/jobs/"+fakeupstream.HJobOld+"/logs/status").Expect(t, http.StatusNotFound)
}

// ログの経路もログインが要る（管理者の権限が要ることは TestEveryRouteRequiresAdmin で、NaaS の経路を含めて確かめる）。
func TestJobRoutesRequireLogin(t *testing.T) {
	e := setupHaaS(t, true)
	anon := tu.NewClient(t, e.portal.URL)
	for _, p := range []string{"/jobs/" + fakeupstream.JobEdge, "/jobs/" + fakeupstream.JobEdge + "/logs/status",
		"/haas/jobs/" + fakeupstream.HJobOld, "/haas/jobs/" + fakeupstream.HJobOld + "/logs/status"} {
		if r := anon.Get(p); r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
			t.Errorf("%s: %d %q", p, r.Status, r.Location)
		}
	}
	for _, c := range e.f.CallsTo("/v1/jobs/") {
		t.Errorf("tenant was asked without login: %s", c)
	}
}

// < と & が多い長い行（JSON でも HTML でも膨らむ）でも、画面と続きを読み切れる。tenant と偽物は本文の合計 1MiB でも
// 打ち切り、ポータルは 1 回 500 行で読むので、クライアントの上限（4MiB）を超えない。
func TestJobLogLongHostileLines(t *testing.T) {
	e := admin(t)
	lines := make([]fakeupstream.LogLine, 1200)
	for i := range lines {
		lines[i] = fakeupstream.LogLine{Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "info",
			Message: fmt.Sprintf("%04d ", i) + strings.Repeat("<&\"", 665)}
	}
	e.f.AddJob(fakeupstream.Job{ID: "01JJOBHOSTILE", InstanceID: running, Type: "provision", Status: "running", Attempts: 1, Lines: lines})
	r := e.c.Get("/jobs/01JJOBHOSTILE").Expect(t, http.StatusOK)
	if n := strings.Count(r.Body, `<li class="log-line`); n != 1200 {
		t.Fatalf("rendered %d lines", n)
	}
	r.Contains(t, "1,200 行", "1199 &lt;&amp;&#34;&lt;&amp;", `data-log-after="1200"`)
	r.NotContains(t, "<&")
	after, got := int64(0), 0
	for range 10 {
		p := pollJSON(t, e, fmt.Sprintf("/jobs/01JJOBHOSTILE/logs/status?after=%d", after))
		got += len(p.Lines)
		after = p.NextAfter
		if !p.More {
			break
		}
	}
	if got != 1200 || after != 1200 {
		t.Errorf("poll read %d lines, after %d", got, after)
	}
}

// 開いたときに読み切れない（上限の回数を超える）ジョブは、残りを画面の JS が続けて読む。終わったジョブでも続きの経路を持つ。
func TestJobLogPageLeavesRestToScript(t *testing.T) {
	e := admin(t)
	lines := make([]fakeupstream.LogLine, 6300)
	for i := range lines {
		lines[i] = fakeupstream.LogLine{Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "info", Message: fmt.Sprintf("line %d", i+1)}
	}
	e.f.AddJob(fakeupstream.Job{ID: "01JJOBHUGE", InstanceID: running, Type: "provision", Status: "failed", Attempts: 2, Lines: lines})
	r := e.c.Get("/jobs/01JJOBHUGE").Expect(t, http.StatusOK)
	r.Contains(t, `data-log-url="/jobs/01JJOBHUGE/logs/status"`, `data-log-after="6000"`, "data-log-more", "6,000 行", "残りの行は JavaScript を有効にすると読み込みます")
	r.NotContains(t, ">line 6001<")
	p := pollJSON(t, e, "/jobs/01JJOBHUGE/logs/status?after=6000&attempt=2")
	if len(p.Lines) != 300 || p.More || !p.Job.Done || p.Lines[0].Message != "line 6001" {
		t.Errorf("rest: %d more=%v done=%v", len(p.Lines), p.More, p.Job.Done)
	}
}

// 実行の番号が変わるところに区切りを入れる（画面で描くときも、続きを足すときも）。上の試行の回数も差し替える。
func TestJobLogAttempts(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/jobs/"+fakeupstream.JobEdge).Expect(t, http.StatusOK)
	r.Contains(t, `<li class="log-attempt" data-attempt="2"><span>ここから次の実行</span></li>`, `<li class="log-attempt" data-attempt="3"><span>ここから次の実行</span></li>`)
	r.NotContains(t, `data-attempt="1"`, "試行 2 回目", "試行 3 回目")
	if n := strings.Count(r.Body, `class="log-attempt"`); n != 2 {
		t.Errorf("separators: %d", n)
	}
	if strings.Index(r.Body, `data-attempt="2"`) > strings.Index(r.Body, `data-attempt="3"`) {
		t.Error("区切りの順が違う")
	}
	// 1 回目だけのジョブには区切りを出さない
	e.c.Get("/jobs/"+fakeupstream.JobTokyo).Expect(t, http.StatusOK).NotContains(t, `class="log-attempt"`)
	// 順番待ちで、まだ始まっていない
	e.c.Get("/jobs/"+fakeupstream.JobBranch).Expect(t, http.StatusOK).Contains(t, `data-job-field="attempts">まだ始まっていません`)

	e.f.Mu(func() { e.f.Jobs[fakeupstream.JobOsaka].LiveEvery = 0 })
	var n int
	e.f.Mu(func() { n = len(e.f.Jobs[fakeupstream.JobOsaka].Lines) })
	e.c.Get("/jobs/"+fakeupstream.JobOsaka).Expect(t, http.StatusOK).Contains(t, `data-log-attempt="1"`, `data-job-field="attempts">1 回目`)
	// 再試行に入ると、試行の回数が増えた行が届く
	e.f.Mu(func() { e.f.Jobs[fakeupstream.JobOsaka].Attempts = 2 })
	e.f.AppendJobLog(fakeupstream.JobOsaka,
		fakeupstream.LogLine{Stage: "job", Stream: "step", Level: "info", Message: "ジョブを始める（provision、2 回目の試行）"},
		fakeupstream.LogLine{Stage: "job", Stream: "step", Level: "info", Message: "stage image を始める"})
	p := pollJSON(t, e, fmt.Sprintf("/jobs/%s/logs/status?after=%d&attempt=1", fakeupstream.JobOsaka, n))
	if len(p.Lines) != 2 || !p.Lines[0].NewAttempt || p.Lines[0].Attempt != 2 || p.Lines[1].NewAttempt || p.Attempt != 2 {
		t.Errorf("attempt lines: %+v attempt=%d", p.Lines, p.Attempt)
	}
	if p.Job.Attempts != "2 回目" {
		t.Errorf("job attempts %q", p.Job.Attempts)
	}
	// 画面が 2 回目まで出しているなら、同じ行に区切りは付けない
	p = pollJSON(t, e, fmt.Sprintf("/jobs/%s/logs/status?after=%d&attempt=2", fakeupstream.JobOsaka, n))
	if p.Lines[0].NewAttempt {
		t.Error("separator repeated")
	}
}

// after が tenant の seq の範囲を超えたら、tenant に渡さずに 400（画面の JS は 4xx で読み直しをやめる）。
func TestJobLogStatusRejectsHugeAfter(t *testing.T) {
	e := setupHaaS(t, true)
	for _, base := range []string{"/jobs/" + fakeupstream.JobOsaka, "/haas/jobs/" + fakeupstream.HJobEdge} {
		for _, v := range []string{"2147483648", "9223372036854775807", "99999999999999999999"} {
			r := e.c.GetJSON(base+"/logs/status?after="+v).Expect(t, http.StatusBadRequest)
			r.Contains(t, `"code":"invalid_after"`)
		}
		// 範囲の端はそのまま渡す
		e.c.GetJSON(base+"/logs/status?after=2147483647").Expect(t, http.StatusOK)
	}
	for _, c := range append(e.f.CallsTo("/v1/jobs/"), e.h.CallsTo("/v1/jobs/")...) {
		if strings.Contains(c.Query, "after=2147483648") || strings.Contains(c.Query, "after=9223") || strings.Contains(c.Query, "after=9999") {
			t.Errorf("tenant got %s?%s", c, c.Query)
		}
	}
	// 4xx を受けたら読み直しをやめる文言を画面が持つ
	e.c.Get("/jobs/"+fakeupstream.JobOsaka).Expect(t, http.StatusOK).Contains(t, `data-msg-stopped="続きを読めませんでした。画面を開き直してください。"`)
}

// NaaS の順番待ちの画面：処理中と順番待ちを処理の順に並べ、各行から最新のジョブのログへ行ける。
func TestNaaSJobsQueue(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/jobs").Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="jobs-table"`, "dc-osaka", "branch-01", `href="/jobs/`+fakeupstream.JobOsaka+`"`, `href="/jobs/`+fakeupstream.JobBranch+`"`,
		`data-poll-url="/jobs/status"`, `href="/jobs" aria-current="page"`)
	r.NotContains(t, "/haas/")
	if strings.Index(r.Body, "dc-osaka") > strings.Index(r.Body, "branch-01") {
		t.Error("処理中のものを先に並べていない")
	}
	e.c.GetJSON("/jobs/status").Expect(t, http.StatusOK).Contains(t, `"sig"`)
	// 左の帯に順番待ちを出す
	e.c.Get("/instances").Expect(t, http.StatusOK).Contains(t, `<a href="/jobs"><span>順番待ち</span></a>`)
	for _, c := range e.f.CallsTo("/v1/instances/") {
		if strings.HasSuffix(c.Path, "/jobs") && (c.Caller != fakeupstream.CallerTenantAdmin || !strings.Contains(c.Query, "limit=1")) {
			t.Errorf("%s by %s ?%s", c, c.Caller, c.Query)
		}
	}
}
