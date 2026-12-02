package fakeupstream

// 構築ジョブとそのログの偽物（docs/job-log-design.md 3.2、3.4）。tenant と haas-tenant で同じ形なので、
// Fake と HaaS が JobBook を 1 つずつ持つ。
//
//	GET /v1/jobs/{id}/logs?after=&limit=   ジョブとログの行（管理者ポータルのトークンだけ）
//	GET /v1/instances/{id}/jobs?limit=     インスタンスのジョブの一覧（新しい順。管理者ポータルのトークンだけ）

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// LogLine はログの 1 行（tenant の job_logs）。
type LogLine struct {
	Seq     int64
	Attempt int // その行を受けた時点の試行の回数（0 なら足すときにジョブの Attempts）
	TS      time.Time
	Stage   string
	Stream  string // step / container
	Source  string
	Level   string // info / warn / error
	Message string
}

// MarshalJSON は tenant と同じく < と & をエスケープしない。
func (l LogLine) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(map[string]any{
		"seq": l.Seq, "attempt": l.Attempt, "ts": l.TS.UTC().Format("2006-01-02T15:04:05.000Z07:00"), "stage": l.Stage, "stream": l.Stream,
		"source": l.Source, "level": l.Level, "message": l.Message,
	})
	return bytes.TrimRight(b.Bytes(), "\n"), err
}

// Job は構築・変更・削除のジョブ。
type Job struct {
	ID         string
	InstanceID string
	Type       string // provision / reconfigure / destroy
	Status     string // queued / running / succeeded / failed
	Attempts   int
	CreatedAt  time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
	Lines      []LogLine
	// LiveEvery が 0 でなければ、動いているあいだ LiveEvery ごとに LiveGen の行を 1 つずつ足す（読まれたときに数える）。
	// LiveMax 行に達したら足すのをやめる（状態は変えない。終えるときは FinishJob を使う）。
	LiveEvery time.Duration
	LiveMax   int
	LiveGen   func(n int, at time.Time) LogLine
	liveFrom  time.Time
	liveBase  int
}

func (j *Job) MarshalJSON() ([]byte, error) {
	ts := func(t *time.Time) any {
		if t == nil {
			return nil
		}
		return t.UTC().Format(time.RFC3339)
	}
	return json.Marshal(map[string]any{
		"id": j.ID, "type": j.Type, "status": j.Status, "instance_id": j.InstanceID, "attempts": j.Attempts,
		"created_at": j.CreatedAt.UTC().Format(time.RFC3339), "started_at": ts(j.StartedAt), "finished_at": ts(j.FinishedAt),
	})
}

// JobBook はジョブの置き場。持ち主（Fake か HaaS）のロックを取ったまま使う。
type JobBook map[string]*Job

// add はジョブを足す（行の seq を 1 から振り直す）。
func (b JobBook) add(j Job, now time.Time) *Job {
	for i := range j.Lines {
		j.Lines[i].Seq = int64(i + 1)
		if j.Lines[i].Attempt == 0 {
			j.Lines[i].Attempt = max(j.Attempts, 1)
		}
	}
	if j.LiveEvery > 0 {
		j.liveFrom, j.liveBase = now, len(j.Lines)
	}
	b[j.ID] = &j
	return &j
}

// grow は動いているジョブに、時間のたったぶんの行を足す。
func (b JobBook) grow(now time.Time) {
	for _, j := range b {
		if j.LiveEvery <= 0 || j.Status != "running" || j.LiveGen == nil {
			continue
		}
		want := j.liveBase + int(now.Sub(j.liveFrom)/j.LiveEvery)
		if j.LiveMax > 0 {
			want = min(want, j.LiveMax)
		}
		for len(j.Lines) < want {
			n := len(j.Lines) + 1
			l := j.LiveGen(n, j.liveFrom.Add(time.Duration(n-j.liveBase)*j.LiveEvery))
			l.Seq = int64(n)
			if l.Attempt == 0 {
				l.Attempt = max(j.Attempts, 1)
			}
			j.Lines = append(j.Lines, l)
		}
	}
}

// appendLines はジョブの行を足す（seq は続きから振る）。
func (b JobBook) appendLines(id string, lines ...LogLine) {
	j := b[id]
	for _, l := range lines {
		l.Seq = int64(len(j.Lines) + 1)
		if l.Attempt == 0 {
			l.Attempt = max(j.Attempts, 1)
		}
		if l.TS.IsZero() {
			l.TS = time.Now().UTC()
		}
		j.Lines = append(j.Lines, l)
	}
}

// finish はジョブを終える（succeeded か failed）。
func (b JobBook) finish(id, status string, now time.Time) {
	j := b[id]
	j.Status, j.LiveEvery = status, 0
	t := now.UTC()
	j.FinishedAt = &t
}

// finishRestart は再起動のジョブ（restart の要求で積んだもの）を、lines の行を付けて成功で終える。
// id のジョブが無ければ（やり直しで積み直したときなど）何もしない。
func (b JobBook) finishRestart(id string, lines []LogLine, now time.Time) {
	j, ok := b[id]
	if !ok {
		return
	}
	start := now.UTC().Add(-lines[len(lines)-1].TS.Sub(lines[0].TS))
	j.StartedAt, j.Attempts = &start, 1
	b.appendLines(id, lines...)
	b.finish(id, "succeeded", now)
}

// restartScript は再起動のジョブの見本の行（provisioner の restart と同じく、段階 restart と wait_healthy）。
// prefix は compose のプロジェクト名、services は止めて起動し直すサービス（起動の順）、src と ready は起動したことを示すコンテナの行。
func restartScript(end time.Time, prefix string, services []string, src, ready string) []LogLine {
	s := newScript(end.Add(-20 * time.Second))
	s.jobStart("restart", 1)
	s.begin(0, "restart")
	for i := len(services) - 1; i >= 0; i-- {
		s.compose(800*time.Millisecond, "restart", "Container "+prefix+"-"+services[i]+"-1  Stopped")
	}
	for _, sv := range services {
		s.compose(400*time.Millisecond, "restart", "Container "+prefix+"-"+sv+"-1  Started")
	}
	s.end(100*time.Millisecond, "restart", 5.2)
	s.begin(0, "wait_healthy").
		container(6*time.Second, "wait_healthy", src, ready).
		end(100*time.Millisecond, "wait_healthy", 6.1).
		jobEnd(10*time.Millisecond, 11.4)
	for i := range s.lines {
		s.lines[i].TS = s.lines[i].TS.UTC()
	}
	return s.lines
}

// serveLogs は GET /v1/jobs/{id}/logs。after と limit の検査は tenant と同じ（3.4）。
func (b JobBook) serveLogs(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	after, limit := int64(0), 500
	fields := map[string]string{}
	if v := q.Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			fields["after"] = "0 以上の整数を指定してください"
		}
		after = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			fields["limit"] = "1〜1000 の整数を指定してください"
		}
		limit = n
	}
	if len(fields) > 0 {
		writeErr(w, 422, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	j, ok := b[id]
	if !ok {
		writeErr(w, 404, "not_found", "ジョブが見つかりません", nil)
		return
	}
	// tenant と同じく、行数（limit）のほかに本文の合計 1MiB でも打ち切る（1 行目は必ず返す）
	lines := []LogLine{}
	more, size := false, 0
	for _, l := range j.Lines {
		if l.Seq <= after {
			continue
		}
		if len(lines) == limit || (len(lines) > 0 && size+len(l.Message) > MaxLogBytes) {
			more = true
			break
		}
		size += len(l.Message)
		lines = append(lines, l)
	}
	next := after
	if len(lines) > 0 {
		next = lines[len(lines)-1].Seq
	}
	// tenant と同じく < と & をエスケープしない（画面が文字として出すことを、エスケープに頼らずに確かめる）
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"job": j, "lines": lines, "next_after": next, "more": more})
}

// MaxLogBytes は GET /v1/jobs/{id}/logs が 1 回に返す本文の合計の上限（tenant と同じ 1MiB）。
const MaxLogBytes = 1 << 20

// serveInstanceJobs は GET /v1/instances/{id}/jobs（新しい順。limit は既定 50、上限 200）。
func (b JobBook) serveInstanceJobs(w http.ResponseWriter, r *http.Request, id string) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			writeErr(w, 422, "validation_failed", "入力に誤りがあります", map[string]string{"limit": "1〜200 の整数を指定してください"})
			return
		}
		limit = n
	}
	items := []*Job{}
	for _, j := range b {
		if j.InstanceID == id {
			items = append(items, j)
		}
	}
	sort.Slice(items, func(x, y int) bool {
		if !items[x].CreatedAt.Equal(items[y].CreatedAt) {
			return items[x].CreatedAt.After(items[y].CreatedAt)
		}
		return items[x].ID > items[y].ID
	})
	if len(items) > limit {
		items = items[:limit]
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// --- Fake と HaaS の操作（テストと devmock 用。ロックを取る） ---

// AddJob はジョブを足す。
func (f *Fake) AddJob(j Job) *Job {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Jobs.add(j, time.Now())
}

// AppendJobLog はジョブの行を足す（動いている途中で増える様子を試験で作る）。
func (f *Fake) AppendJobLog(id string, lines ...LogLine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Jobs.appendLines(id, lines...)
}

// FinishJob はジョブを終える。
func (f *Fake) FinishJob(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Jobs.finish(id, status, time.Now())
}

func (h *HaaS) AddJob(j Job) *Job {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.Jobs.add(j, time.Now())
}

func (h *HaaS) AppendJobLog(id string, lines ...LogLine) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Jobs.appendLines(id, lines...)
}

func (h *HaaS) FinishJob(id, status string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.Jobs.finish(id, status, time.Now())
}

// --- 見本のログ ---

// logScript は見本のログを時刻の順に組み立てる。
type logScript struct {
	t       time.Time
	attempt int
	lines   []LogLine
}

func newScript(start time.Time) *logScript { return &logScript{t: start, attempt: 1} }

func (s *logScript) add(d time.Duration, l LogLine) *logScript {
	s.t = s.t.Add(d)
	l.TS = s.t
	l.Attempt = s.attempt
	if l.Level == "" {
		l.Level = "info"
	}
	s.lines = append(s.lines, l)
	return s
}

// step は provisioner 自身の記録。
func (s *logScript) step(d time.Duration, stage, level, msg string) *logScript {
	return s.add(d, LogLine{Stage: stage, Stream: "step", Level: level, Message: msg})
}

// compose は docker compose の出力。
func (s *logScript) compose(d time.Duration, stage, msg string) *logScript {
	return s.add(d, LogLine{Stage: stage, Stream: "step", Source: "compose", Message: msg})
}

// container はテナントのコンテナのログ。
func (s *logScript) container(d time.Duration, stage, src, msg string) *logScript {
	return s.add(d, LogLine{Stage: stage, Stream: "container", Source: src, Message: msg})
}

// begin と end は段階の始まりと終わり（provisioner の書き方に合わせる）。
func (s *logScript) begin(d time.Duration, stage string) *logScript {
	return s.step(d, stage, "info", "stage "+stage+" を始める")
}

func (s *logScript) end(d time.Duration, stage string, took float64) *logScript {
	return s.step(d, stage, "info", fmt.Sprintf("stage %s が終わった（%.1f 秒）", stage, took))
}

// jobStart と jobEnd はジョブ全体の始まりと終わり（stage は job）。
func (s *logScript) jobStart(typ string, attempt int) *logScript {
	s.attempt = attempt
	return s.step(0, "job", "info", fmt.Sprintf("ジョブを始める（%s、%d 回目の試行）", typ, attempt))
}

func (s *logScript) jobEnd(d time.Duration, took float64) *logScript {
	return s.step(d, "job", "info", fmt.Sprintf("ジョブが終わった（%.1f 秒）", took))
}

// netboxMigrations は NetBox の起動中のマイグレーションの行（動いているジョブで増やす行に使う）。
var netboxMigrations = []string{
	"circuits", "core", "dcim", "extras", "ipam", "tenancy", "users", "virtualization", "vpn", "wireless",
}

// netboxLiveLine は構築中の NetBox が出す n 行目のログ。
func netboxLiveLine(n int, at time.Time) LogLine {
	l := LogLine{TS: at, Stage: "wait_healthy", Stream: "container", Source: "netbox", Level: "info"}
	switch {
	case n%17 == 0:
		l.Source, l.Message = "postgres", fmt.Sprintf("%s UTC [%d] LOG:  checkpoint complete: wrote %d buffers (0.%d%%)", at.UTC().Format("2006-01-02 15:04:05.000"), 27, 40+n%90, n%10)
	case n%23 == 0:
		l.Source, l.Message = "redis", fmt.Sprintf("1:M %s * %d changes in 60 seconds. Saving...", at.UTC().Format("02 Jan 2006 15:04:05.000"), n%40+1)
	default:
		app := netboxMigrations[n%len(netboxMigrations)]
		l.Message = fmt.Sprintf("  Applying %s.%04d_auto_%d... OK", app, n%200+1, 20240000+n)
	}
	return l
}

// headscaleLiveLine は構築中の Headscale が出す n 行目のログ。
func headscaleLiveLine(n int, at time.Time) LogLine {
	l := LogLine{TS: at, Stage: "wait_healthy", Stream: "container", Source: "headscale", Level: "info"}
	switch n % 4 {
	case 0:
		l.Message = at.UTC().Format(time.RFC3339) + " INF Waiting for DERP map to be fetched attempt=" + strconv.Itoa(n/4+1)
	case 1:
		l.Message = at.UTC().Format(time.RFC3339) + " DBG Checking database migrations version=" + strconv.Itoa(n)
	case 2:
		l.Message = at.UTC().Format(time.RFC3339) + " INF Health check: grpc listener not ready"
	default:
		l.Message = at.UTC().Format(time.RFC3339) + " DBG Polling for policy changes path=/etc/headscale/acl.hujson"
	}
	return l
}

// hostileLines は HTML や属性として解釈されてはいけない行と、長い行（画面が文字として出すことを確かめる）。
func hostileLines(s *logScript, stage, src string) {
	s.container(time.Second, stage, src, `<!DOCTYPE html><html><head><title>Server Error</title></head>`)
	s.container(10*time.Millisecond, stage, src, `<script>alert("xss")</script>`)
	s.container(10*time.Millisecond, stage, src, `<img src=x onerror="alert(document.cookie)"> "quoted" & 'single' </span></li></ol>`)
	long := "Traceback: " + repeatTo("File \"/opt/netbox/netbox/netbox/settings.py\", line 42, in <module> raise ImproperlyConfigured(...) ", 1990)
	s.container(10*time.Millisecond, stage, src, long)
}

func repeatTo(unit string, n int) string {
	out := make([]byte, 0, n)
	for len(out) < n {
		out = append(out, unit...)
	}
	return string(out[:n])
}

// bigLines は上限（5000 行）まで達したログ。最後の行は tenant が足す上限の行（seq 5001）。
func bigLines(s *logScript, src string) {
	s.jobStart("provision", 1)
	s.begin(0, "image").compose(time.Second, "image", "Image ready").end(time.Second, "image", 1.2)
	s.begin(0, "up").compose(2*time.Second, "up", "Container started").end(time.Second, "up", 3.1)
	s.begin(0, "wait_healthy")
	for len(s.lines) < 5000 {
		n := len(s.lines)
		s.container(50*time.Millisecond, "wait_healthy", src, fmt.Sprintf("debug: worker heartbeat seq=%d queue=default jobs=%d", n, n%7))
	}
	s.step(10*time.Millisecond, "wait_healthy", "warn", "ログの上限（5000 行）に達したので、以降は記録しない")
}
