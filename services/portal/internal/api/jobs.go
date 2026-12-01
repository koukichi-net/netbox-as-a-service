package api

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// 構築ジョブとそのログ（docs/job-log-design.md 3.2、3.4）。管理者ポータルのトークンだけで読める。

// ジョブの状態（Job.Status）。
const (
	JobQueued    = "queued"
	JobRunning   = "running"
	JobSucceeded = "succeeded"
	JobFailed    = "failed"
)

// Job は構築・変更・削除のジョブ。StartedAt は最初に取り出された時刻、FinishedAt は succeeded か failed になった時刻。
type Job struct {
	ID         string     `json:"id"`
	Type       string     `json:"type"`
	Status     string     `json:"status"`
	InstanceID string     `json:"instance_id"`
	CreatedAt  time.Time  `json:"created_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Attempts   int        `json:"attempts"`
}

// Done はジョブが終わったか（succeeded か failed）。
func (j Job) Done() bool { return j.Status == JobSucceeded || j.Status == JobFailed }

// ログの行の種類（JobLogLine.Stream）と重さ（Level）。
const (
	StreamStep      = "step"
	StreamContainer = "container"
	LevelInfo       = "info"
	LevelWarn       = "warn"
	LevelError      = "error"
)

// JobLogLine はログの 1 行。Seq はジョブの中の通し番号（1 から）。Attempt はその行を受けた実行の番号（claim のたびに
// 増え、中断して取り直しても戻らない。Job.Attempts とは別の数になりうる。5000 行の上限は実行ごとに数える）。
type JobLogLine struct {
	Seq     int64     `json:"seq"`
	Attempt int       `json:"attempt"`
	TS      time.Time `json:"ts"`
	Stage   string    `json:"stage"`
	Stream  string    `json:"stream"`
	Source  string    `json:"source"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

// JobLogs は GET /v1/jobs/{id}/logs の応答。NextAfter は返した最後の行の seq（行が無ければ after のまま）、
// More はその後ろにまだ行があるか。
type JobLogs struct {
	Job       Job          `json:"job"`
	Lines     []JobLogLine `json:"lines"`
	NextAfter int64        `json:"next_after"`
	More      bool         `json:"more"`
}

// JobLogPage は 1 回に読む行の数。tenant は行数（limit。上限 1000）のほかに、本文の合計 1MiB でも打ち切って
// more=true を返す。1 行は 2000 バイトまでなので、500 行なら本文は 1MB 以下で、JSON のエスケープ（" と \）で
// 倍になっても、クライアントが読む上限（4MiB）に収まる。
const JobLogPage = 500

// JobLogPath は GET /v1/jobs/{id}/logs のパス（haas-tenant も同じ形）。
func JobLogPath(id string, after int64, limit int) string {
	q := url.Values{}
	q.Set("after", strconv.FormatInt(max(after, 0), 10))
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return "/v1/jobs/" + url.PathEscape(id) + "/logs?" + q.Encode()
}

// InstanceJobsPath は GET /v1/instances/{id}/jobs のパス（新しい順。limit を省くと tenant の既定 50）。
func InstanceJobsPath(id string, limit int) string {
	return "/v1/instances/" + url.PathEscape(id) + "/jobs" + query("limit", itoa(limit))
}

// JobLogs はジョブとログの行（seq が after より大きいもの、limit 行まで）を読む。
func (t *Tenant) JobLogs(ctx context.Context, id string, after int64, limit int) (*JobLogs, error) {
	var out JobLogs
	if err := t.do(ctx, http.MethodGet, JobLogPath(id, after, limit), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// InstanceJobs はインスタンスのジョブの一覧（新しい順）。
func (t *Tenant) InstanceJobs(ctx context.Context, id string, limit int) ([]Job, error) {
	var out struct {
		Items []Job `json:"items"`
	}
	if err := t.do(ctx, http.MethodGet, InstanceJobsPath(id, limit), nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}
