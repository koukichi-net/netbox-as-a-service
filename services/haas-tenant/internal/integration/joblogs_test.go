//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// logLine はログの 1 行の本文。
func logLine(stage, stream, source, level, msg string) obj {
	return obj{"ts": "2026-12-01T10:00:00.123456+09:00", "stage": stage, "stream": stream, "source": source, "level": level, "message": msg}
}

func (e *env) postLogs(j obj, worker string, lines ...obj) (int, obj) {
	e.t.Helper()
	if lines == nil {
		lines = []obj{}
	}
	return e.call("POST", jobPath(j, "logs"), report(j, worker, obj{"lines": lines}))
}

func (e *env) mustPostLogs(j obj, lines ...obj) {
	e.t.Helper()
	if code, out := e.postLogs(j, "w1", lines...); code != 204 {
		e.t.Fatalf("logs: %d %v", code, out)
	}
}

func (e *env) jobLogs(jobID, query string) obj {
	e.t.Helper()
	code, out := e.callAs(adminTok, "GET", "/v1/jobs/"+jobID+"/logs"+query, nil)
	if code != 200 {
		e.t.Fatalf("GET logs: %d %v", code, out)
	}
	return out
}

func (e *env) jobs(instanceID string) []any {
	e.t.Helper()
	return e.must(200, "GET", "/v1/instances/"+instanceID+"/jobs", nil)["items"].([]any)
}

func seqs(out obj) []int {
	var s []int
	for _, l := range out["lines"].([]any) {
		s = append(s, num(l.(obj)["seq"]))
	}
	return s
}

// ログを書いて読む。権限、409、上限、after、ジョブの一覧
func TestJobLogs(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "log-box")["id"].(string)
	if got := e.jobs(id); len(got) != 0 {
		t.Fatalf("承認前のジョブ: %v", got)
	}
	e.approve(id)
	items := e.jobs(id)
	if len(items) != 1 || items[0].(obj)["status"] != "queued" || items[0].(obj)["started_at"] != nil {
		t.Fatalf("承認後のジョブ: %v", items)
	}
	j := e.mustClaim("w1", "provision")
	jobID := j["id"].(string)
	got := e.jobs(id)[0].(obj)
	if got["id"] != jobID || got["type"] != "provision" || got["status"] != "running" || got["instance_id"] != id ||
		got["started_at"] == nil || got["finished_at"] != nil || num(got["attempts"]) != 1 || got["created_at"] == nil {
		t.Fatalf("取り出したジョブ: %v", got)
	}

	e.mustPostLogs(j)
	e.mustPostLogs(j,
		logLine("image", "step", "", "info", "stage image を始める"),
		logLine("up", "step", "compose", "", "\x1b[32m Container app  Started\x1b[0m\r\n"),
		logLine("wait_healthy", "container", "app", "error", "<script>alert(1)</script>"),
	)
	out := e.jobLogs(jobID, "")
	job := out["job"].(obj)
	if job["id"] != jobID || job["status"] != "running" || job["instance_id"] != id || job["type"] != "provision" ||
		job["finished_at"] != nil || num(job["attempts"]) != 1 {
		t.Fatalf("job: %v", job)
	}
	if fmt.Sprint(seqs(out)) != "[1 2 3]" || num(out["next_after"]) != 3 || out["more"] != false {
		t.Fatalf("lines: %v", out)
	}
	lines := out["lines"].([]any)
	l1, l2, l3 := lines[0].(obj), lines[1].(obj), lines[2].(obj)
	if l1["ts"] != "2026-12-01T01:00:00.123Z" || l1["stage"] != "image" || l1["stream"] != "step" || l1["source"] != "" || l1["level"] != "info" ||
		num(l1["attempt"]) != 1 {
		t.Errorf("1 行目: %v", l1)
	}
	if l2["message"] != " Container app  Started" || l2["level"] != "info" || l2["source"] != "compose" {
		t.Errorf("2 行目（制御文字を除く）: %q", l2["message"])
	}
	if l3["message"] != "<script>alert(1)</script>" || l3["level"] != "info" || l3["source"] != "app" {
		t.Errorf("3 行目（container は info）: %v", l3)
	}
	out = e.jobLogs(jobID, "?after=1&limit=1")
	if fmt.Sprint(seqs(out)) != "[2]" || num(out["next_after"]) != 2 || out["more"] != true {
		t.Errorf("after=1&limit=1: %v", out)
	}
	out = e.jobLogs(jobID, "?after=3")
	if len(out["lines"].([]any)) != 0 || num(out["next_after"]) != 3 || out["more"] != false {
		t.Errorf("after=3: %v", out)
	}

	// 権限と 404、409
	if code, out := e.callAs(userTok, "GET", "/v1/jobs/"+jobID+"/logs", nil); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("利用者ポータルのトークンで読めた: %d %v", code, out)
	}
	if code, out := e.callAs(userTok, "GET", "/v1/instances/"+id+"/jobs", nil); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("利用者ポータルのトークンでジョブの一覧が読めた: %d %v", code, out)
	}
	if code, out := e.callAs(adminTok, "GET", "/v1/jobs/nope/logs", nil); code != 404 || errCode(out) != "not_found" {
		t.Errorf("無いジョブ: %d %v", code, out)
	}
	e.expectErr(404, "not_found", "GET", "/v1/instances/nope/jobs", nil)
	e.expectErr(404, "not_found", "POST", "/v1/jobs/nope/logs", report(j, "w1", obj{"lines": []obj{}}))
	e.expectErr(409, "job_not_owned", "POST", jobPath(j, "logs"), obj{"worker_id": "w1", "lease_id": "0123456789abcdef0123456789abcdef", "lines": []obj{}})

	// 上限：5000 行まで。最初に超えたときだけ知らせの行（seq 5001）を足し、以降は足さない
	batch := make([]obj, 200)
	for i := range batch {
		batch[i] = logLine("up", "step", "compose", "info", "line")
	}
	for range 24 {
		e.mustPostLogs(j, batch...)
	}
	over := make([]obj, 200)
	for i := range over {
		over[i] = logLine("wait_healthy", "container", "app", "info", fmt.Sprintf("c%d", i))
	}
	e.mustPostLogs(j, over...)
	e.mustPostLogs(j, logLine("up", "step", "", "info", "捨てられる"))
	out = e.jobLogs(jobID, "?after=4995")
	if fmt.Sprint(seqs(out)) != "[4996 4997 4998 4999 5000 5001]" {
		t.Fatalf("上限のあたり: %v", seqs(out))
	}
	lines = out["lines"].([]any)
	if m := lines[4].(obj)["message"]; m != "c196" {
		t.Errorf("5000 行目: %v", m)
	}
	last := lines[5].(obj)
	if !strings.Contains(last["message"].(string), "上限") || last["level"] != "warn" || last["stream"] != "step" || last["stage"] != "wait_healthy" {
		t.Errorf("上限の知らせの行: %v", last)
	}
	var n int
	e.db.QueryRow("SELECT COUNT(*) FROM job_logs WHERE job_id = ?", jobID).Scan(&n)
	if n != 5001 {
		t.Errorf("行の数: %d", n)
	}
	out = e.jobLogs(jobID, "?limit=1000")
	if len(out["lines"].([]any)) != 1000 || num(out["next_after"]) != 1000 || out["more"] != true {
		t.Errorf("limit=1000: next_after %v more %v", out["next_after"], out["more"])
	}

	// 終わったジョブには書けない（heartbeat と同じ判定）
	e.mustComplete(j, "4.2.0")
	e.expectErr(409, "invalid_state", "POST", jobPath(j, "logs"), report(j, "w1", obj{"lines": []obj{logLine("x", "step", "", "info", "late")}}))
	got = e.jobs(id)[0].(obj)
	if got["status"] != "succeeded" || got["finished_at"] == nil {
		t.Errorf("終わったジョブ: %v", got)
	}
	if job := e.jobLogs(jobID, "?after=5001")["job"].(obj); job["status"] != "succeeded" || job["finished_at"] == nil {
		t.Errorf("終わったジョブ（ログの応答）: %v", job)
	}
}

// 同じジョブへの同時の書き込みでも、seq は 1 から抜けなく振られる
func TestJobLogsConcurrent(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "log-par")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	var wg sync.WaitGroup
	for g := range 5 {
		wg.Go(func() {
			for r := range 10 {
				lines := make([]obj, 10)
				for i := range lines {
					lines[i] = logLine("up", "step", "", "info", fmt.Sprintf("g%d-r%d-i%d", g, r, i))
				}
				if code, out := e.postLogs(j, "w1", lines...); code != 204 {
					t.Errorf("logs: %d %v", code, out)
				}
			}
		})
	}
	wg.Wait()
	out := e.jobLogs(j["id"].(string), "?limit=1000")
	seen := map[string]bool{}
	for i, l := range out["lines"].([]any) {
		l := l.(obj)
		if num(l["seq"]) != i+1 {
			t.Fatalf("seq が抜けている: %d 番目が %v", i+1, l["seq"])
		}
		seen[l["message"].(string)] = true
	}
	if len(seen) != 500 {
		t.Fatalf("行の数: %d", len(seen))
	}
	// 1 回の送信の行は続いて並ぶ
	for i, l := range out["lines"].([]any) {
		if i%10 == 0 {
			continue
		}
		prev := out["lines"].([]any)[i-1].(obj)["message"].(string)
		cur := l.(obj)["message"].(string)
		if prev[:strings.LastIndex(prev, "-")] != cur[:strings.LastIndex(cur, "-")] {
			t.Fatalf("1 回の送信の行が分かれた: %s の次に %s", prev, cur)
		}
	}
}

// started_at は最初に取り出した時刻、finished_at は succeeded か failed になった時刻
func TestJobTimes(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "time-box")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	started := e.jobs(id)[0].(obj)["started_at"]
	if code, out := e.failJob(j, "w1", "一時的な失敗", true); code != 204 {
		t.Fatalf("fail: %d %v", code, out)
	}
	got := e.jobs(id)[0].(obj)
	if got["status"] != "queued" || got["finished_at"] != nil || got["started_at"] != started {
		t.Fatalf("再試行を待つジョブ: %v", got)
	}
	e.clock.Advance(31 * time.Second)
	j = e.mustClaim("w1", "provision")
	got = e.jobs(id)[0].(obj)
	if got["started_at"] != started || num(got["attempts"]) != 2 {
		t.Fatalf("取り出し直したジョブ（started_at は変えない）: %v, 最初 %v", got, started)
	}
	if code, out := e.failJob(j, "w1", "直らない失敗", false); code != 204 {
		t.Fatalf("fail: %d %v", code, out)
	}
	got = e.jobs(id)[0].(obj)
	if got["status"] != "failed" || got["finished_at"] == nil {
		t.Fatalf("失敗したジョブ: %v", got)
	}
	// やり直しは新しいジョブ。一覧は新しい順
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	items := e.jobs(id)
	if len(items) != 2 || items[0].(obj)["status"] != "queued" || items[1].(obj)["id"] != j["id"] {
		t.Fatalf("やり直しのあとの一覧: %v", items)
	}
	if code, out := e.call("GET", "/v1/instances/"+id+"/jobs?limit=1", nil); code != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("limit=1: %d %v", code, out)
	}
}

// 終わってから JOB_LOG_RETENTION_DAYS（既定 30）日を過ぎたジョブのログだけを消す
func TestPurgeJobLogs(t *testing.T) {
	e := newEnv(t, envOpts{})
	ctx := context.Background()
	idA := e.create("u1", "purge-a")["id"].(string)
	e.approve(idA)
	ja := e.mustClaim("w1", "provision")
	// 1 回の DELETE で消す行の数（1000）を超える行を持たせる
	many := make([]obj, 200)
	for i := range many {
		many[i] = logLine("up", "step", "", "info", "a")
	}
	for range 13 {
		e.mustPostLogs(ja, many...)
	}
	e.mustComplete(ja, "4.2.0")

	e.clock.Advance(29 * 24 * time.Hour)
	// 29 日後に終わったジョブと、動いたままのジョブ
	idB := e.create("u2", "purge-b")["id"].(string)
	e.approve(idB)
	jb := e.mustClaim("w1", "provision")
	e.mustPostLogs(jb, logLine("up", "step", "", "info", "b"))
	e.mustComplete(jb, "4.2.0")
	idC := e.create("u3", "purge-c")["id"].(string)
	e.approve(idC)
	jc := e.mustClaim("w1", "provision")
	e.mustPostLogs(jc, logLine("up", "step", "", "info", "c"))

	if n, err := e.svc.PurgeJobLogs(ctx); err != nil || n != 0 {
		t.Fatalf("30 日より前: %d %v", n, err)
	}
	e.clock.Advance(2 * 24 * time.Hour)
	if n, err := e.svc.PurgeJobLogs(ctx); err != nil || n != 1 {
		t.Fatalf("31 日後の片付け: %d %v", n, err)
	}
	if out := e.jobLogs(ja["id"].(string), ""); len(out["lines"].([]any)) != 0 || out["job"].(obj)["id"] != ja["id"] {
		t.Errorf("消えていない、またはジョブが読めない: %v", out)
	}
	for _, j := range []obj{jb, jc} {
		if out := e.jobLogs(j["id"].(string), ""); len(out["lines"].([]any)) != 1 {
			t.Errorf("期間内のログが消えた: %v", out)
		}
	}
	if n, err := e.svc.PurgeJobLogs(ctx); err != nil || n != 0 {
		t.Errorf("2 回目の片付け: %d %v", n, err)
	}
}

// 行の上限は試行ごと。seq はジョブ全体で通し、行には試行の回数が付く
func TestJobLogsLimitPerAttempt(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "log-att")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	jobID := j["id"].(string)
	batch := make([]obj, 200)
	for i := range batch {
		batch[i] = logLine("up", "step", "compose", "info", "line")
	}
	fill := func(j obj) {
		for range 25 {
			e.mustPostLogs(j, batch...)
		}
		e.mustPostLogs(j, logLine("wait_healthy", "step", "", "info", "捨てられる"))
		e.mustPostLogs(j, logLine("wait_healthy", "step", "", "info", "これも捨てられる"))
	}
	fill(j)
	if code, out := e.failJob(j, "w1", "一時的な失敗", true); code != 204 {
		t.Fatalf("fail: %d %v", code, out)
	}
	e.clock.Advance(31 * time.Second)
	j = e.mustClaim("w1", "provision")
	if num(j["attempts"]) != 2 {
		t.Fatalf("取り出し直し: %v", j)
	}
	// 1 回目の試行が上限に達していても、2 回目の試行の行は記録する
	e.mustPostLogs(j, logLine("image", "step", "", "info", "2 回目の最初"))
	out := e.jobLogs(jobID, "?after=4999&limit=3")
	if fmt.Sprint(seqs(out)) != "[5000 5001 5002]" {
		t.Fatalf("試行のまたぎ: %v", seqs(out))
	}
	lines := out["lines"].([]any)
	for i, want := range []struct {
		attempt int
		msg     string
	}{{1, "line"}, {1, logLimit}, {2, "2 回目の最初"}} {
		l := lines[i].(obj)
		if num(l["attempt"]) != want.attempt || !strings.Contains(l["message"].(string), want.msg) {
			t.Errorf("%d 行目: %v, want attempt %d %q", i, l, want.attempt, want.msg)
		}
	}
	// 2 回目の試行も 5000 行で止まり、知らせの行を 1 つだけ足す
	for range 24 {
		e.mustPostLogs(j, batch...)
	}
	e.mustPostLogs(j, batch...) // 199 行だけ入り、知らせの行が付く
	e.mustPostLogs(j, batch...)
	var total, a2, notices int
	e.db.QueryRow("SELECT COUNT(*), SUM(attempt = 2), SUM(message LIKE '%上限%') FROM job_logs WHERE job_id = ?", jobID).Scan(&total, &a2, &notices)
	if total != 10002 || a2 != 5001 || notices != 2 {
		t.Errorf("行の数 %d、2 回目 %d、知らせ %d", total, a2, notices)
	}
	out = e.jobLogs(jobID, "?after=10000")
	if fmt.Sprint(seqs(out)) != "[10001 10002]" || num(out["lines"].([]any)[1].(obj)["attempt"]) != 2 {
		t.Errorf("最後: %v", out)
	}
}

// logLimit は上限の知らせの行に入る文字
const logLimit = "上限（5000 行）"

// rawLogs は GET /v1/jobs/{id}/logs の応答の本文をそのまま返す。
func (e *env) rawLogs(jobID, query string) []byte {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/jobs/"+jobID+"/logs"+query, nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		e.t.Fatalf("GET logs: %d %s", resp.StatusCode, b)
	}
	return b
}

// 応答は message の合計 1MiB の手前で打ち切り、続きは next_after から取れる。< と & はそのまま出す
func TestJobLogsResponseSize(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "log-big")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	jobID := j["id"].(string)
	msg := strings.Repeat("<&", 1000) // 2000 バイト
	// 送る側の JSON では < と & が 6 バイトになるので、256KiB に収まるよう 20 行ずつ送る
	batch := make([]obj, 20)
	for i := range batch {
		batch[i] = logLine("up", "container", "app", "info", msg)
	}
	for range 30 {
		e.mustPostLogs(j, batch...)
	}
	raw := e.rawLogs(jobID, "?limit=1000")
	if strings.Contains(string(raw), `\u003c`) || strings.Contains(string(raw), `\u0026`) {
		t.Errorf("< や & を置き換えている")
	}
	var out obj
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	// 2000 バイト × 524 行 = 1,048,000 ≦ 1MiB < 2000 × 525
	n := len(out["lines"].([]any))
	if n != 524 || num(out["next_after"]) != 524 || out["more"] != true {
		t.Fatalf("1 回目: %d 行 next_after %v more %v", n, out["next_after"], out["more"])
	}
	if len(raw) > 1<<20+200*1024 {
		t.Errorf("応答が大きすぎる: %d バイト", len(raw))
	}
	if m := out["lines"].([]any)[0].(obj)["message"]; m != msg {
		t.Errorf("本文が変わった: %.20v", m)
	}
	out = e.jobLogs(jobID, "?limit=1000&after=524")
	if fmt.Sprint(seqs(out)[0]) != "525" || len(out["lines"].([]any)) != 76 || num(out["next_after"]) != 600 || out["more"] != false {
		t.Fatalf("続き: %d 行 next_after %v more %v", len(out["lines"].([]any)), out["next_after"], out["more"])
	}
	// limit の行数のほうが先に来れば、そちらで区切る
	out = e.jobLogs(jobID, "?limit=10")
	if len(out["lines"].([]any)) != 10 || num(out["next_after"]) != 10 || out["more"] != true {
		t.Fatalf("limit=10: %v %v", out["next_after"], out["more"])
	}
}

// 片付けの問い合わせは jobs の finished_at の索引で、削除は主キーで引ける
func TestPurgeJobLogsUsesIndex(t *testing.T) {
	e := newEnv(t, envOpts{})
	explain := func(q string, args ...any) (possible, key string) {
		t.Helper()
		rows, err := e.db.Query("EXPLAIN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rows.Scan(ptrs...)
			var table string
			for i, c := range cols {
				v, _ := vals[i].([]byte)
				switch c {
				case "table":
					table = string(v)
				case "possible_keys":
					if table == "jobs" || table == "job_logs" {
						possible += string(v) + ";"
					}
				case "key":
					if table == "jobs" || table == "job_logs" {
						key += string(v) + ";"
					}
				}
			}
		}
		return possible, key
	}
	now := time.Now().UTC()
	if p, _ := explain(`SELECT id, finished_at FROM jobs WHERE finished_at >= ? AND finished_at < ?
		AND EXISTS (SELECT 1 FROM job_logs l WHERE l.job_id = jobs.id) ORDER BY finished_at, id LIMIT 100`, now.Add(-24*time.Hour), now); !strings.Contains(p, "idx_jobs_finished") {
		t.Errorf("候補の問い合わせで idx_jobs_finished を使えない: %s", p)
	}
	if p, _ := explain("DELETE FROM job_logs WHERE job_id = ? ORDER BY seq LIMIT 1000", "J"); !strings.Contains(p, "PRIMARY") {
		t.Errorf("削除で主キーを使えない: %s", p)
	}
	if p, _ := explain("SELECT COUNT(*) FROM job_logs WHERE job_id = ? AND attempt = ?", "J", 1); !strings.Contains(p, "idx_job_logs_attempt") {
		t.Errorf("試行ごとの数え上げで idx_job_logs_attempt を使えない: %s", p)
	}
}

// release で attempts が戻っても、ログの attempt（何回目の実行か）は戻らず、上限の枠も実行ごとに別になる
func TestJobLogsAfterRelease(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "log-rel")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	jobID := j["id"].(string)
	batch := make([]obj, 200)
	for i := range batch {
		batch[i] = logLine("up", "step", "compose", "info", "line")
	}
	for range 25 {
		e.mustPostLogs(j, batch...)
	}
	e.must(204, "POST", jobPath(j, "release"), report(j, "w1", nil))
	j = e.mustClaim("w2", "provision")
	if num(j["attempts"]) != 1 {
		t.Fatalf("release のあとの attempts: %v", j["attempts"])
	}
	// 1 回目の実行が 5000 行に達していても、再開後の行（最後のエラーなど）は残る
	if code, out := e.postLogs(j, "w2", logLine("up", "step", "", "error", "再開後のエラー")); code != 204 {
		t.Fatalf("logs: %d %v", code, out)
	}
	out := e.jobLogs(jobID, "?after=4999")
	lines := out["lines"].([]any)
	if fmt.Sprint(seqs(out)) != "[5000 5001]" || num(lines[0].(obj)["attempt"]) != 1 || num(lines[1].(obj)["attempt"]) != 2 ||
		lines[1].(obj)["message"] != "再開後のエラー" {
		t.Fatalf("再開後の行: %v", out)
	}
	// 画面の「N 回目」に使う attempts は今までどおり（release で戻る）
	if got := e.jobs(id)[0].(obj); num(got["attempts"]) != 1 || num(out["job"].(obj)["attempts"]) != 1 {
		t.Errorf("attempts: %v", got)
	}
}

// 時計が進んでから戻っても、片付けの下限が未来に残って消し漏れることはない
func TestPurgeJobLogsClockBack(t *testing.T) {
	e := newEnv(t, envOpts{})
	ctx := context.Background()
	e.clock.Advance(100 * 24 * time.Hour)
	if n, err := e.svc.PurgeJobLogs(ctx); err != nil || n != 0 {
		t.Fatalf("進んだ時計での片付け: %d %v", n, err)
	}
	e.clock.Advance(-100 * 24 * time.Hour)
	id := e.create("u1", "purge-back")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	e.mustPostLogs(j, logLine("up", "step", "", "info", "x"))
	e.mustComplete(j, "1.0.0")
	e.clock.Advance(31 * 24 * time.Hour)
	if n, err := e.svc.PurgeJobLogs(ctx); err != nil || n != 1 {
		t.Fatalf("時計が戻ったあとの片付け: %d %v", n, err)
	}
}
