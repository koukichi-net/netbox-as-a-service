package adminportal

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// 構築ジョブのログ（docs/job-log-design.md 5 章）。NaaS は /jobs/{id}、HaaS は /haas/jobs/{id}。
// 続きは …/logs/status?after=<seq> で JSON を返す（/status で終わる GET なので span を作らない）。

// jobSource はジョブとログを読む相手（NaaS の tenant と haas-tenant。形は同じ）。
type jobSource interface {
	JobLogs(ctx context.Context, id string, after int64, limit int) (*api.JobLogs, error)
	InstanceJobs(ctx context.Context, id string, limit int) ([]api.Job, error)
}

// jobHistoryMax はインスタンスの詳細に出すジョブの件数。
const jobHistoryMax = 20

// jobLogMaxPages は、ログの画面を開いたときに読む回数の上限（1 回 api.JobLogPage 行まで。tenant は本文の合計 1MiB でも
// 打ち切る）。上限は試行ごとに 5001 行なので、再試行したジョブはこれを超えることがある。残りは画面の JS が続けて読む。
const jobLogMaxPages = 12

// loadJobLogs はジョブと、いまあるログの行をすべて読む。
func loadJobLogs(ctx context.Context, src jobSource, id string) (*api.JobLogs, error) {
	logs, err := src.JobLogs(ctx, id, 0, api.JobLogPage)
	if err != nil {
		return nil, err
	}
	for range jobLogMaxPages - 1 {
		if !logs.More {
			break
		}
		next, err := src.JobLogs(ctx, id, logs.NextAfter, api.JobLogPage)
		if err != nil {
			return nil, err
		}
		logs.Job, logs.More = next.Job, next.More
		logs.Lines = append(logs.Lines, next.Lines...)
		if next.NextAfter > logs.NextAfter {
			logs.NextAfter = next.NextAfter
		}
	}
	return logs, nil
}

// jobHistory はインスタンスの詳細に出すジョブの一覧（新しい順）。読めなければ記録して、画面にその旨を出す。
func (a *App) jobHistory(r *http.Request, src jobSource, inst api.Instance, base string) map[string]any {
	jobs, err := src.InstanceJobs(r.Context(), inst.ID, jobHistoryMax)
	if err != nil {
		a.Logger.Warn("instance jobs", "err", err)
	}
	h := map[string]any{"Jobs": jobs, "Err": err != nil, "Base": base, "Current": web.CurrentJob(jobs), "Full": len(jobs) >= jobHistoryMax}
	if inst.Status == api.StatusFailed {
		for i := range jobs {
			if jobs[i].Status == api.JobFailed {
				h["Failed"] = &jobs[i]
				break
			}
		}
	}
	return h
}

// renderJob はログの画面を出す。instURL はインスタンスの詳細の URL、inst はリンクに出すインスタンス（読めなければ nil）。
func (a *App) renderJob(w http.ResponseWriter, r *http.Request, p *web.Page, logs *api.JobLogs, inst *api.Instance, instURL, statusURL string) {
	now := a.CurrentTime()
	p.Title = web.JobTypeLabel(logs.Job.Type) + "のログ"
	if inst != nil {
		p.Title += "（" + inst.FQDN + "）"
	}
	p.Data = map[string]any{
		"Job": logs.Job, "View": web.NewJobView(logs.Job, now), "Lines": web.LogLines(logs.Lines, 0), "Count": len(logs.Lines),
		"After": logs.NextAfter, "Attempt": web.LastAttempt(logs.Lines, 0), "More": logs.More,
		// 動いているあいだと、読み切れなかった行が残っているあいだは、画面の JS が続きを読む
		"Follow":   !logs.Job.Done() || logs.More,
		"Instance": inst, "InstanceURL": instURL, "StatusURL": statusURL,
	}
	a.Render(w, r, http.StatusOK, "job", p)
}

// maxAfter は ?after= に受け付ける最大の値（tenant の seq の範囲。これを超える値は tenant に渡さない）。
const maxAfter = 1<<31 - 1

// afterParam は ?after= を読む。数でないか負なら 0（最初から読み直す）。maxAfter を超えたら ok が偽。
func afterParam(r *http.Request) (n int64, ok bool) {
	n, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) && !strings.HasPrefix(r.URL.Query().Get("after"), "-") {
			return 0, false
		}
		return 0, true
	}
	if n < 0 {
		return 0, true
	}
	return n, n <= maxAfter
}

// attemptParam は ?attempt=（画面に出ている最後の行の実行の番号）を読む（不正なら 0）。
func attemptParam(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("attempt"))
	if err != nil || n < 0 || n > 1000 {
		return 0
	}
	return n
}

// writeJobLogPoll はログの続きを JSON で返す。
func (a *App) writeJobLogPoll(w http.ResponseWriter, r *http.Request, src jobSource) {
	after, ok := afterParam(r)
	if !ok {
		// 画面の JS は 4xx を受けたら読み直しをやめる
		web.WriteJSONError(w, http.StatusBadRequest, "invalid_after", "after が大きすぎます")
		return
	}
	logs, err := src.JobLogs(r.Context(), r.PathValue("id"), after, api.JobLogPage)
	if err != nil {
		a.Logger.Warn("job logs status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WriteJobLogPoll(w, logs, attemptParam(r), a.CurrentTime())
}

// --- NaaS ---

func (a *App) job(w http.ResponseWriter, r *http.Request) {
	logs, err := loadJobLogs(r.Context(), a.Tenant, r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	inst, err := a.Tenant.GetInstance(r.Context(), logs.Job.InstanceID)
	if err != nil {
		a.Logger.Warn("job instance", "err", err)
		inst = nil
	}
	p, _ := a.page(w, r, "", "instances")
	a.renderJob(w, r, p, logs, inst, "/instances/"+logs.Job.InstanceID, "/jobs/"+logs.Job.ID+"/logs/status")
}

func (a *App) jobLogStatus(w http.ResponseWriter, r *http.Request) { a.writeJobLogPoll(w, r, a.Tenant) }

// --- NaaS の順番待ち（HaaS の /haas/jobs と同じ形） ---

// queueItems は構築・変更・削除の処理中と順番待ちのインスタンスを、処理の順に並べる（処理中を先に、残りは順番の位置で）。
func (a *App) queueItems(r *http.Request) ([]api.Instance, error) {
	list, err := a.Tenant.ListInstances(r.Context(), api.InstanceQuery{
		Status:  strings.Join([]string{api.StatusApproved, api.StatusProvisioning, api.StatusUpdating, api.StatusDeleting}, ","),
		Sort:    api.SortCreatedAsc,
		PerPage: 200,
	})
	if err != nil {
		return nil, err
	}
	items := list.Items
	sort.SliceStable(items, func(x, y int) bool { return web.Queued(items[x]) < web.Queued(items[y]) })
	return items, nil
}

func (a *App) jobsQueue(w http.ResponseWriter, r *http.Request) {
	items, err := a.queueItems(r)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, st := a.page(w, r, "順番待ち", "jobs")
	p.Data = map[string]any{"Items": items, "Queue": st.Queue, "Total": len(items), "Latest": a.latestJobs(r, a.Tenant, items)}
	if len(items) > 0 {
		p.PollURL, p.PollSig = "/jobs/status", web.PollSig(items)
	}
	a.Render(w, r, http.StatusOK, "jobs", p)
}

func (a *App) jobsQueueStatus(w http.ResponseWriter, r *http.Request) {
	items, err := a.queueItems(r)
	if err != nil {
		a.Logger.Warn("jobs status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, items)
}

// --- HaaS ---

func (a *App) haasJob(w http.ResponseWriter, r *http.Request) {
	logs, err := loadJobLogs(r.Context(), a.HaaS.Tenant, r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	var inst *api.Instance
	if hi, err := a.HaaS.Tenant.GetInstance(r.Context(), logs.Job.InstanceID); err == nil {
		inst = &hi.Instance
	} else {
		a.Logger.Warn("haas job instance", "err", err)
	}
	p, _ := a.haasPage(w, r, "", "haas-instances")
	a.renderJob(w, r, p, logs, inst, "/haas/instances/"+logs.Job.InstanceID, "/haas/jobs/"+logs.Job.ID+"/logs/status")
}

func (a *App) haasJobLogStatus(w http.ResponseWriter, r *http.Request) {
	a.writeJobLogPoll(w, r, a.HaaS.Tenant)
}

// latestJobsMax は、順番待ちの画面でログへのリンクを付ける件数の上限（1 件ごとに tenant を呼ぶため）。
// latestJobsParallel は同時に呼ぶ数の上限、latestJobTimeout は 1 件を待つ時間の上限。
const (
	latestJobsMax      = 20
	latestJobsParallel = 4
	latestJobTimeout   = 3 * time.Second
)

// latestJobs はインスタンスごとの最新のジョブ（順番待ちの画面からログの画面へのリンクに使う）。読めなかったものは入れない。
// 要求が取り消されたら（画面を閉じた、など）、それ以上は呼ばず、取り消しによる失敗は記録しない。
func (a *App) latestJobs(r *http.Request, src jobSource, items []api.Instance) map[string]*api.Job {
	out := map[string]*api.Job{}
	n := min(len(items), latestJobsMax)
	if n == 0 {
		return out
	}
	// 並べて呼ぶ全体を 1 つの span にする（1 件ごとの呼び出しは、その子の client span になる）
	ctx, span := telemetry.StartSpan(r.Context(), "jobs.fetch_latest", attribute.Int("instance.count", n))
	defer span.End()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, latestJobsParallel)
	for _, it := range items[:n] {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(id string) {
			defer func() { <-sem; wg.Done() }()
			c, cancel := context.WithTimeout(ctx, latestJobTimeout)
			defer cancel()
			jobs, err := src.InstanceJobs(c, id, 1)
			if err != nil {
				if ctx.Err() == nil {
					a.Logger.Warn("instance jobs", "instance", id, "err", err)
				}
				return
			}
			if len(jobs) > 0 {
				mu.Lock()
				out[id] = &jobs[0]
				mu.Unlock()
			}
		}(it.ID)
	}
	wg.Wait()
	return out
}
