package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
)

// 構築ジョブのログの画面（管理者ポータル。docs/job-log-design.md 5 章）で使う表示の部品。

// JobStatus はジョブの状態の表示名と色。
func JobStatus(s string) StatusInfo {
	switch s {
	case api.JobQueued:
		return StatusInfo{"順番待ち", "wait", false}
	case api.JobRunning:
		return StatusInfo{"実行中", "busy", true}
	case api.JobSucceeded:
		return StatusInfo{"完了", "ok", false}
	case api.JobFailed:
		return StatusInfo{"失敗", "bad", false}
	}
	return StatusInfo{s, "off", false}
}

// JobTypeLabel はジョブの種類の表示名。
func JobTypeLabel(t string) string {
	switch t {
	case api.JobProvision:
		return "構築"
	case api.JobReconfigure:
		return "変更"
	case api.JobDestroy:
		return "削除"
	case api.JobRestart:
		return "再起動"
	}
	return t
}

// JobDuration はかかった時間（動いているあいだは now までの時間）。始まっていなければ「—」。
func JobDuration(j api.Job, now time.Time) string {
	if j.StartedAt == nil {
		return "—"
	}
	end := now
	if j.FinishedAt != nil {
		end = *j.FinishedAt
	}
	return fmtDuration(end.Sub(*j.StartedAt))
}

func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int(d.Round(time.Second) / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%d 秒", s)
	case s < 3600:
		return fmt.Sprintf("%d 分 %d 秒", s/60, s%60)
	default:
		return fmt.Sprintf("%d 時間 %d 分", s/3600, s%3600/60)
	}
}

// CurrentJob は一覧（新しい順）のうち、動いているか順番を待っているジョブ（無ければ nil）。
func CurrentJob(jobs []api.Job) *api.Job {
	for i := range jobs {
		if !jobs[i].Done() {
			return &jobs[i]
		}
	}
	return nil
}

// LogLine は画面に出すログの 1 行。サーバーで描くときも、続きを JSON で返すときも同じものを使う
// （画面の JavaScript は、この項目を textContent で入れる）。
type LogLine struct {
	Seq int64 `json:"seq"`
	// Attempt はその行を受けた実行の番号（claim のたびに増える）。NewAttempt が真なら、この行の前に「ここから次の実行」の
	// 区切りを入れる（番号は画面に出さない）。
	Attempt    int    `json:"attempt"`
	NewAttempt bool   `json:"new_attempt"`
	Time       string `json:"time"`
	Stage      string `json:"stage"`
	Source     string `json:"source"`
	Message    string `json:"message"`
	// Container はテナントのコンテナのログの行か（stream で見分ける。偽なら provisioner 自身の記録か compose の出力）。
	Container bool `json:"container"`
	// Kind は行の印（start：段階の始まり、end：段階の終わり、warn：警告、error：エラー。ふつうの行は空）。
	// Tag はその印の文字（色だけに頼らず見分けられるようにする）。
	Kind string `json:"kind"`
	Tag  string `json:"tag"`
}

// stageMark は provisioner の段階の記録（「stage image を始める」「stage image が終わった（12.3 秒）」）と、
// ジョブ全体の記録（「ジョブを始める（…）」「ジョブが終わった（…）」）を見分ける。
func stageMark(message string) string {
	switch {
	case strings.HasPrefix(message, "ジョブを始める"):
		return "start"
	case strings.HasPrefix(message, "ジョブが終わった"):
		return "end"
	}
	rest, ok := strings.CutPrefix(message, "stage ")
	if !ok {
		return ""
	}
	_, verb, ok := strings.Cut(rest, " ")
	if !ok {
		return ""
	}
	switch {
	case strings.HasPrefix(verb, "を始める"):
		return "start"
	case strings.HasPrefix(verb, "が終わった"):
		return "end"
	}
	return ""
}

var logTags = map[string]string{"start": "開始", "end": "終了", "warn": "警告", "error": "エラー"}

// LogLines は tenant の行を画面の行にする。時刻は日本時間の時:分:秒。
// prev は直前に出した行の実行の番号（最初から描くときは 0）。実行の番号が前の行から変わる行に区切りの印を付ける
// （最初の行には付けない）。番号は claim のたびに増え、再試行の回数（jobs.attempts）とは別の数になりうる。
func LogLines(lines []api.JobLogLine, prev int) []LogLine {
	out := make([]LogLine, 0, len(lines))
	for _, l := range lines {
		v := LogLine{Seq: l.Seq, Attempt: l.Attempt, Time: l.TS.In(jst).Format("15:04:05"), Stage: l.Stage, Source: l.Source,
			Message: l.Message, Container: l.Stream == api.StreamContainer}
		if l.Attempt > 0 && prev > 0 && l.Attempt != prev {
			v.NewAttempt = true
		}
		if l.Attempt > 0 {
			prev = l.Attempt
		}
		// 重さ（level）は provisioner の行（stream=step）だけが持つ。段階の始まりと終わりは、provisioner 自身の記録
		// （stream=step で source が空。compose の出力は source=compose）だけから見分ける
		if l.Stream == api.StreamStep {
			switch l.Level {
			case api.LevelError:
				v.Kind = "error"
			case api.LevelWarn:
				v.Kind = "warn"
			default:
				if l.Source == "" {
					v.Kind = stageMark(l.Message)
				}
			}
		}
		v.Tag = logTags[v.Kind]
		out = append(out, v)
	}
	return out
}

// LastAttempt は行の最後の実行の番号（行が無ければ prev）。
func LastAttempt(lines []api.JobLogLine, prev int) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Attempt > 0 {
			return lines[i].Attempt
		}
	}
	return prev
}

// JobView はログの画面の上に出すジョブの値。続きを返す JSON にも入れ、終わったときに画面の表示を差し替える。
type JobView struct {
	Status   string `json:"status"`
	Label    string `json:"label"`
	Tone     string `json:"tone"`
	Done     bool   `json:"done"`
	Created  string `json:"created"`
	Started  string `json:"started"`
	Finished string `json:"finished"`
	Duration string `json:"duration"`
	// Attempts はいまの試行の回数の表示（「3 回目」。まだ始まっていなければ「まだ始まっていません」）。
	Attempts string `json:"attempts"`
}

// NewJobView はジョブの表示用の値を作る。
func NewJobView(j api.Job, now time.Time) JobView {
	st := JobStatus(j.Status)
	return JobView{Status: j.Status, Label: st.Label, Tone: st.Tone, Done: j.Done(),
		Created: fmtSeconds(&j.CreatedAt), Started: fmtSeconds(j.StartedAt), Finished: fmtSeconds(j.FinishedAt), Duration: JobDuration(j, now), Attempts: attemptsLabel(j)}
}

func attemptsLabel(j api.Job) string {
	if j.Attempts < 1 {
		return "まだ始まっていません"
	}
	return fmt.Sprintf("%d 回目", j.Attempts)
}

func fmtSeconds(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.In(jst).Format("2006-01-02 15:04:05")
}

// WriteJobLogPoll はログの続き（{job, lines, next_after, attempt, more}）を JSON で返す。prev は画面に出ている最後の
// 行の実行の番号（区切りを入れる場所を決める）。attempt は返した最後の行の実行の番号で、次の要求の prev になる。
// < > & は \u003c などにエスケープする（画面は textContent で入れるが、念のため HTML として読めない形にする）。
func WriteJobLogPoll(w http.ResponseWriter, logs *api.JobLogs, prev int, now time.Time) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"job": NewJobView(logs.Job, now), "lines": LogLines(logs.Lines, prev), "next_after": logs.NextAfter,
		"attempt": LastAttempt(logs.Lines, prev), "more": logs.More,
	})
}
