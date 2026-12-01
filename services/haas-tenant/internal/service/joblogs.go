package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/state"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/textutil"
)

// 構築ジョブのログ（docs/job-log-design.md 2〜3 章）。
const (
	MaxLogLinesPerRequest = 200       // 1 回の POST /v1/jobs/{id}/logs で受ける行の数
	MaxLogBodyBytes       = 256 << 10 // 同じく本文の大きさ
	MaxJobLogLines        = 5000      // 1 ジョブの 1 回の実行で記録する行の数（上限の知らせの行は別に 1 つ）
	maxLogMessageLen      = 2000      // バイト
	maxLogStageLen        = 32        // バイト
	maxLogSourceLen       = 64        // バイト

	DefaultLogLimit = 500
	MaxLogLimit     = 1000
	// MaxLogResponseBytes は GET /v1/jobs/{id}/logs の 1 回の応答に入れる message の合計の上限（最低 1 行は返す）
	MaxLogResponseBytes = 1 << 20
	DefaultJobsLimit    = 50
	MaxJobsLimit        = 200

	// DefaultJobLogRetentionDays はジョブが終わってからログを残す日数の既定（JOB_LOG_RETENTION_DAYS）
	DefaultJobLogRetentionDays = 30
)

// logLimitMessage は、1 回の実行の行が上限に達したときに 1 度だけ足す行の本文。
var logLimitMessage = fmt.Sprintf("ログの上限（%d 行）に達したので、以降は記録しない", MaxJobLogLines)

// MilliTimestamp は RFC 3339（UTC、ミリ秒まで）で JSON にする時刻（ログの行の ts）。
type MilliTimestamp struct{ time.Time }

func (t MilliTimestamp) MarshalJSON() ([]byte, error) {
	return json.Marshal(t.UTC().Format("2006-01-02T15:04:05.000Z07:00"))
}

// LogLine は provisioner（haas-provisioner）が送るログの 1 行。
type LogLine struct {
	TS      string `json:"ts"`
	Stage   string `json:"stage"`
	Stream  string `json:"stream"`
	Source  string `json:"source"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

// JobLogLine は管理者ポータルに返すログの 1 行。
type JobLogLine struct {
	Seq     int64          `json:"seq"`
	Attempt int            `json:"attempt"` // その行を受け取ったときの実行の回数（jobs.runs。release でも戻らない）
	TS      MilliTimestamp `json:"ts"`
	Stage   string         `json:"stage"`
	Stream  string         `json:"stream"`
	Source  string         `json:"source"`
	Level   string         `json:"level"`
	Message string         `json:"message"`
}

// JobInfo はジョブの一覧とログの応答の job。
type JobInfo struct {
	ID         string        `json:"id"`
	Type       state.JobType `json:"type"`
	Status     string        `json:"status"`
	InstanceID string        `json:"instance_id"`
	CreatedAt  Timestamp     `json:"created_at"`
	StartedAt  *Timestamp    `json:"started_at"`  // 最初に取り出された時刻（まだなら null）
	FinishedAt *Timestamp    `json:"finished_at"` // succeeded か failed になった時刻（それまでは null）
	Attempts   int           `json:"attempts"`
}

// JobLogs は GET /v1/jobs/{id}/logs の応答。
type JobLogs struct {
	Job       *JobInfo     `json:"job"`
	Lines     []JobLogLine `json:"lines"`
	NextAfter int64        `json:"next_after"`
	More      bool         `json:"more"`
}

// normalizeLogLines は送られた行を検査し、保存する形にする。制御文字を除き、長すぎるものは切る。
func (s *Service) normalizeLogLines(lines []LogLine) ([]JobLogLine, error) {
	fields := map[string]string{}
	now := s.Now().Truncate(time.Millisecond)
	out := make([]JobLogLine, 0, len(lines))
	for i, l := range lines {
		key := func(name string) string { return fmt.Sprintf("lines[%d].%s", i, name) }
		row := JobLogLine{
			Stage:   textutil.Truncate(textutil.CleanLine(l.Stage), maxLogStageLen),
			Source:  textutil.Truncate(textutil.CleanLine(l.Source), maxLogSourceLen),
			Message: textutil.Truncate(textutil.CleanLine(l.Message), maxLogMessageLen),
			Stream:  l.Stream,
			Level:   l.Level,
		}
		switch l.Stream {
		case "step", "container":
		default:
			fields[key("stream")] = "step か container を指定してください"
		}
		switch l.Level {
		case "":
			row.Level = "info"
		case "info", "warn", "error":
		default:
			fields[key("level")] = "info、warn、error のどれかを指定してください"
		}
		if l.Stream == "container" {
			row.Level = "info"
		}
		row.TS = MilliTimestamp{now}
		if v := strings.TrimSpace(l.TS); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil || t.UTC().Year() < 1970 || t.UTC().Year() > 9999 {
				fields[key("ts")] = "RFC 3339 の時刻にしてください"
			} else {
				row.TS = MilliTimestamp{t.UTC().Truncate(time.Millisecond)}
			}
		}
		out = append(out, row)
	}
	if len(fields) > 0 {
		return nil, errValidation(fields)
	}
	return out, nil
}

// AppendJobLogs はジョブのログを足す（POST /v1/jobs/{id}/logs）。リースの判定は heartbeat と同じで、
// lease_id が違えば 409 job_not_owned、running でなければ 409 invalid_state。
// ジョブの行ロックを取って seq を振るので、同じジョブへの書き込みは順に並び、読む側に抜けが見えない。
// 行にはそのときの実行の回数（jobs.runs。claim のたびに増え、release でも戻らない）を attempt として付ける。
// 実行ごとに MaxJobLogLines 行まで記録し、最初に超えたときだけ上限の知らせの行を足して、その実行ではそれ以降は
// 何も足さない（seq はジョブ全体で通し）。
func (s *Service) AppendJobLogs(ctx context.Context, jobID string, rep JobReport, lines []LogLine) error {
	if err := rep.check(); err != nil {
		return err
	}
	rows, err := s.normalizeLogLines(lines)
	if err != nil {
		return err
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var st string
		var lease sql.NullString
		var attempt int // 何回目の実行か（jobs.runs）
		err := tx.QueryRowContext(ctx, "SELECT status, lease_id, runs FROM jobs WHERE id = ? FOR UPDATE", jobID).Scan(&st, &lease, &attempt)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound("ジョブ")
		}
		if err != nil {
			return err
		}
		if lease.String != rep.LeaseID {
			return errJobNotOwned()
		}
		if st != "running" {
			return errJobNotRunning(st)
		}
		if len(rows) == 0 {
			return nil
		}
		var inAttempt int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM job_logs WHERE job_id = ? AND attempt = ?", jobID, attempt).Scan(&inAttempt); err != nil {
			return err
		}
		if inAttempt > MaxJobLogLines {
			return nil // この実行には上限の知らせの行まで足してある
		}
		keep := rows
		if room := MaxJobLogLines - inAttempt; len(keep) > room {
			dropped := keep[room]
			keep = append(keep[:room:room], JobLogLine{TS: dropped.TS, Stage: dropped.Stage, Stream: "step", Level: "warn", Message: logLimitMessage})
		}
		var last int64
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM job_logs WHERE job_id = ?", jobID).Scan(&last); err != nil {
			return err
		}
		var q strings.Builder
		q.WriteString("INSERT INTO job_logs (job_id, seq, attempt, ts, stage, stream, source, level, message) VALUES ")
		args := make([]any, 0, len(keep)*9)
		for i, r := range keep {
			if i > 0 {
				q.WriteString(", ")
			}
			q.WriteString("(?, ?, ?, ?, ?, ?, ?, ?, ?)")
			args = append(args, jobID, last+int64(i)+1, attempt, r.TS.Time, r.Stage, r.Stream, r.Source, r.Level, r.Message)
		}
		_, err = tx.ExecContext(ctx, q.String(), args...)
		return err
	})
}

const jobInfoCols = "id, type, status, instance_id, created_at, started_at, finished_at, attempts"

func scanJobInfo(sc scanner) (*JobInfo, error) {
	var j JobInfo
	var created time.Time
	var started, finished sql.NullTime
	if err := sc.Scan(&j.ID, &j.Type, &j.Status, &j.InstanceID, &created, &started, &finished, &j.Attempts); err != nil {
		return nil, err
	}
	j.CreatedAt = ts(created)
	if started.Valid {
		j.StartedAt = &Timestamp{started.Time}
	}
	if finished.Valid {
		j.FinishedAt = &Timestamp{finished.Time}
	}
	return &j, nil
}

// ListInstanceJobs はインスタンスのジョブを新しい順に limit 件返す（GET /v1/instances/{id}/jobs）。
func (s *Service) ListInstanceJobs(ctx context.Context, instanceID string, limit int) ([]JobInfo, error) {
	if limit <= 0 || limit > MaxJobsLimit {
		limit = DefaultJobsLimit
	}
	if _, err := s.getInstance(ctx, s.db, instanceID, false); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobInfoCols+` FROM jobs WHERE instance_id = ?
		ORDER BY created_at DESC, id DESC LIMIT ?`, instanceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []JobInfo{}
	for rows.Next() {
		j, err := scanJobInfo(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *j)
	}
	return items, rows.Err()
}

// GetJobLogs はジョブと、seq が after より大きい行を limit 行まで返す（GET /v1/jobs/{id}/logs）。
// message の合計が MaxLogResponseBytes を超える手前で打ち切り、more を真にする（最低 1 行は返す）。
func (s *Service) GetJobLogs(ctx context.Context, jobID string, after int64, limit int) (*JobLogs, error) {
	if limit <= 0 || limit > MaxLogLimit {
		limit = DefaultLogLimit
	}
	after = max(after, 0)
	j, err := scanJobInfo(s.db.QueryRowContext(ctx, "SELECT "+jobInfoCols+" FROM jobs WHERE id = ?", jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound("ジョブ")
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT seq, attempt, ts, stage, stream, source, level, message FROM job_logs
		WHERE job_id = ? AND seq > ? ORDER BY seq LIMIT ?`, jobID, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &JobLogs{Job: j, Lines: []JobLogLine{}, NextAfter: after}
	size := 0
	for rows.Next() {
		if len(out.Lines) == limit {
			out.More = true
			break
		}
		var l JobLogLine
		var t time.Time
		if err := rows.Scan(&l.Seq, &l.Attempt, &t, &l.Stage, &l.Stream, &l.Source, &l.Level, &l.Message); err != nil {
			return nil, err
		}
		if size += len(l.Message); size > MaxLogResponseBytes && len(out.Lines) > 0 {
			out.More = true
			break
		}
		l.TS = MilliTimestamp{t}
		out.Lines = append(out.Lines, l)
		out.NextAfter = l.Seq
	}
	return out, rows.Err()
}

// 片付けの区切り：1 回の問い合わせで見るジョブの数と、1 回の DELETE で消す行の数。
const (
	purgeJobLogsBatch  = 100
	purgeJobLogsDelete = 1000
)

// jobLogPurge は片付けの進み。done は前の回の cutoff で、それより前に終わったジョブのログは消し終えている
// （終わったジョブには書けないので、一度消し終えた範囲に行は増えない）。プロセスの中だけで持ち、起動し直したら最初から見る。
type jobLogPurge struct {
	mu   sync.Mutex
	done time.Time
}

// PurgeJobLogs は、終わってから JOB_LOG_RETENTION_DAYS 日を過ぎたジョブのログを消し、消したジョブの数を返す。
// インスタンスを消していても、期間内のログは残す。前の回の cutoff（消し終えた範囲の終わり）を下限にして、
// jobs の finished_at の索引の範囲で引く。途中でエラーになっても、それまでに消したジョブの数を返す。
func (s *Service) PurgeJobLogs(ctx context.Context) (int, error) {
	s.purge.mu.Lock()
	defer s.purge.mu.Unlock()
	cutoff := s.Now().Add(-time.Duration(s.cfg.JobLogRetentionDays) * day)
	from := s.purge.done
	// 時計が戻ると、前の回の cutoff が今の cutoff より後になる。その間に終わったジョブを取りこぼさないよう、最初から見る
	if from.IsZero() || from.After(cutoff) {
		from = time.Unix(0, 0).UTC()
	}
	total := 0
	for {
		ids, last, err := s.purgeCandidates(ctx, from, cutoff)
		if err != nil {
			return total, err
		}
		for _, id := range ids {
			if err := s.deleteJobLogs(ctx, id); err != nil {
				return total, err
			}
			total++
		}
		if len(ids) < purgeJobLogsBatch {
			s.purge.done = cutoff
			return total, nil
		}
		from = last // 同じ時刻のジョブが残っているかもしれないので、下限は含める（消したものは EXISTS で外れる）
	}
}

// purgeCandidates は finished_at が [from, cutoff) でログの残っているジョブを、古い順に purgeJobLogsBatch 件まで返す。
func (s *Service) purgeCandidates(ctx context.Context, from, cutoff time.Time) ([]string, time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, finished_at FROM jobs WHERE finished_at >= ? AND finished_at < ?
		AND EXISTS (SELECT 1 FROM job_logs l WHERE l.job_id = jobs.id) ORDER BY finished_at, id LIMIT ?`, from, cutoff, purgeJobLogsBatch)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer rows.Close()
	var ids []string
	var last time.Time
	for rows.Next() {
		var id string
		if err := rows.Scan(&id, &last); err != nil {
			return nil, time.Time{}, err
		}
		ids = append(ids, id)
	}
	return ids, last, rows.Err()
}

// deleteJobLogs はジョブのログを purgeJobLogsDelete 行ずつ消す（1 つの DELETE で大きなロックを長く持たない）。
func (s *Service) deleteJobLogs(ctx context.Context, jobID string) error {
	for {
		res, err := s.db.ExecContext(ctx, "DELETE FROM job_logs WHERE job_id = ? ORDER BY seq LIMIT ?", jobID, purgeJobLogsDelete)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n < purgeJobLogsDelete {
			return nil
		}
	}
}
