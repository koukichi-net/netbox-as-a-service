package web

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// 段階の始まりと終わり、警告、エラーは、色のほかに文字の印でも見分けられる。コンテナの行には印を付けない。
func TestLogLinesMarks(t *testing.T) {
	ts := time.Date(2026, 12, 1, 1, 2, 3, 456e6, time.UTC)
	in := []api.JobLogLine{
		{Seq: 1, TS: ts, Stage: "image", Stream: "step", Level: "info", Message: "stage image を始める"},
		{Seq: 2, TS: ts, Stage: "image", Stream: "step", Source: "compose", Level: "info", Message: "netbox Pulled"},
		{Seq: 3, TS: ts, Stage: "image", Stream: "step", Level: "info", Message: "stage image が終わった（12.3 秒）"},
		{Seq: 4, TS: ts, Stage: "up", Stream: "step", Level: "warn", Message: "stage up を始める"},
		{Seq: 5, TS: ts, Stage: "up", Stream: "step", Level: "error", Message: "boom"},
		{Seq: 6, TS: ts, Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "error", Message: "stage x を始める"},
		{Seq: 7, TS: ts, Stage: "up", Stream: "step", Level: "info", Message: "stage を始める"},
		{Seq: 8, TS: ts, Stage: "job", Stream: "step", Level: "info", Message: "ジョブを始める（provision、1 回目の試行）"},
		{Seq: 9, TS: ts, Stage: "job", Stream: "step", Level: "info", Message: "ジョブが終わった（12.0 秒）"},
		{Seq: 10, TS: ts, Stage: "job", Stream: "step", Level: "error", Message: "ジョブが失敗した（12.0 秒、再試行する）"},
		// compose の出力やコンテナの行は、段階の記録と同じ文でも印を付けない（stream=step で source が空の行だけ）
		{Seq: 11, TS: ts, Stage: "up", Stream: "step", Source: "compose", Level: "info", Message: "stage up を始める"},
		{Seq: 12, TS: ts, Stage: "up", Stream: "container", Source: "netbox", Level: "info", Message: "ジョブが終わった（1.0 秒）"},
		{Seq: 13, TS: ts, Stage: "up", Stream: "step", Source: "compose", Level: "warn", Message: "warning"},
	}
	want := []struct{ kind, tag string }{{"start", "開始"}, {"", ""}, {"end", "終了"}, {"warn", "警告"}, {"error", "エラー"}, {"", ""}, {"", ""},
		{"start", "開始"}, {"end", "終了"}, {"error", "エラー"}, {"", ""}, {"", ""}, {"warn", "警告"}}
	got := LogLines(in, 0)
	for i, w := range want {
		if got[i].Kind != w.kind || got[i].Tag != w.tag {
			t.Errorf("line %d: %q %q, want %q %q", i+1, got[i].Kind, got[i].Tag, w.kind, w.tag)
		}
	}
	if got[0].Time != "10:02:03" || !got[5].Container || got[1].Container || got[5].Source != "netbox" {
		t.Errorf("fields: %+v %+v", got[0], got[5])
	}
}

func TestJobDurationAndStatus(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(3*time.Minute + 4*time.Second)
	if got := JobDuration(api.Job{StartedAt: &start, FinishedAt: &end}, time.Time{}); got != "3 分 4 秒" {
		t.Errorf("finished: %q", got)
	}
	if got := JobDuration(api.Job{StartedAt: &start}, start.Add(12*time.Second)); got != "12 秒" {
		t.Errorf("running: %q", got)
	}
	if got := JobDuration(api.Job{StartedAt: &start}, start.Add(2*time.Hour+5*time.Minute)); got != "2 時間 5 分" {
		t.Errorf("hours: %q", got)
	}
	if got := JobDuration(api.Job{}, start); got != "—" {
		t.Errorf("queued: %q", got)
	}
	for s, want := range map[string]string{"queued": "順番待ち", "running": "実行中", "succeeded": "完了", "failed": "失敗"} {
		if JobStatus(s).Label != want {
			t.Errorf("%s: %s", s, JobStatus(s).Label)
		}
	}
	if !JobStatus("running").Busy || JobStatus("failed").Tone != "bad" {
		t.Error("tone")
	}
	jobs := []api.Job{{ID: "a", Status: "succeeded"}, {ID: "b", Status: "queued"}, {ID: "c", Status: "running"}}
	if c := CurrentJob(jobs); c == nil || c.ID != "b" {
		t.Errorf("current: %+v", c)
	}
	if CurrentJob(jobs[:1]) != nil {
		t.Error("no current job expected")
	}
}

func TestFmtNum(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 5001: "5,001", 1234567: "1,234,567", -1200: "-1,200"} {
		if got := fmtNum(n); got != want {
			t.Errorf("%d: %q", n, got)
		}
	}
}

// 画面の JS が使う項目の名前（app.js の logLine と setupJobLog）。
func TestLogLineJSONNames(t *testing.T) {
	var b strings.Builder
	rec := &recorder{h: http.Header{}, b: &b}
	WriteJobLogPoll(rec, &api.JobLogs{Job: api.Job{Status: "running", Attempts: 2}, Lines: []api.JobLogLine{{Seq: 1, Attempt: 2, Message: "<b>x</b>"}}, NextAfter: 1}, 1, time.Now())
	for _, k := range []string{`"job":`, `"label":`, `"tone":`, `"done":`, `"finished":`, `"duration":`, `"lines":`, `"seq":1`, `"time":`,
		`"stage":`, `"source":`, `"message":"\u003cb\u003ex\u003c/b\u003e"`, `"container":`, `"kind":`, `"tag":`, `"next_after":1`, `"more":false`, `"attempt":2`, `"new_attempt":true`, `"attempts":"2 回目"`} {
		if !strings.Contains(b.String(), k) {
			t.Errorf("missing %s in %s", k, b.String())
		}
	}
}

type recorder struct {
	h http.Header
	b *strings.Builder
}

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) Write(p []byte) (int, error) { return r.b.Write(p) }
func (r *recorder) WriteHeader(int)             {}

// 実行の番号が変わる行に区切りを入れる。最初の行には付けない。続きは画面に出ている最後の行の番号から数える。
func TestLogLinesAttempts(t *testing.T) {
	mk := func(attempts ...int) []api.JobLogLine {
		out := make([]api.JobLogLine, len(attempts))
		for i, a := range attempts {
			out[i] = api.JobLogLine{Seq: int64(i + 1), Attempt: a, Stream: "step"}
		}
		return out
	}
	marks := func(v []LogLine) string {
		var b strings.Builder
		for _, l := range v {
			if l.NewAttempt {
				b.WriteString("|")
			}
			b.WriteString(strconv.Itoa(l.Attempt))
		}
		return b.String()
	}
	for _, c := range []struct {
		in   []int
		prev int
		want string
	}{
		{[]int{1, 1, 1}, 0, "111"},
		{[]int{1, 1, 2, 2, 3}, 0, "11|22|3"},
		{[]int{2, 2}, 0, "22"}, // 最初の行には付けない（番号は再試行の回数と別なので、2 から始まっても区切らない）
		{[]int{2, 2, 4}, 2, "22|4"},
		{[]int{3}, 2, "|3"},
		{[]int{1, 1}, 1, "11"},
		{[]int{0, 0}, 0, "00"}, // 実行の番号を持たない行（古い tenant）には区切りを出さない
		{[]int{1, 0, 1}, 0, "101"},
	} {
		if got := marks(LogLines(mk(c.in...), c.prev)); got != c.want {
			t.Errorf("%v prev=%d: %q, want %q", c.in, c.prev, got, c.want)
		}
	}
	if LastAttempt(mk(1, 2, 0), 0) != 2 || LastAttempt(nil, 3) != 3 {
		t.Error("LastAttempt")
	}
	if attemptsLabel(api.Job{Attempts: 0}) != "まだ始まっていません" || attemptsLabel(api.Job{Attempts: 2}) != "2 回目" {
		t.Error("attemptsLabel")
	}
}
