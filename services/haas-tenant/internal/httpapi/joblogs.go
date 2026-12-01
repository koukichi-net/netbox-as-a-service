package httpapi

// 構築ジョブのログの経路（docs/job-log-design.md 3 章）。NaaS の tenant と HaaS の haas-tenant に同じ中身で置く
// （import のモジュールのパスだけが違う。ルートの make check-shared で確かめる）。

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
)

// isLogPost は POST /v1/jobs/{id}/logs かどうか。
func isLogPost(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/jobs/") && strings.HasSuffix(r.URL.Path, "/logs")
}

// writeJSONText は writeJSON と同じだが、< > & を \u003c などに置き換えない（ログの本文が 1 文字 6 バイトに膨らまないように。
// 受け取る側は本文を文字として表示する）。
func writeJSONText(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// listJobs は GET /v1/instances/{id}/jobs。ジョブを新しい順に返す。
func (a *API) listJobs(w http.ResponseWriter, r *http.Request) {
	fields := map[string]string{}
	limit := intParam(r, "limit", service.DefaultJobsLimit, 1, service.MaxJobsLimit, fields)
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	items, err := a.svc.ListInstanceJobs(r.Context(), r.PathValue("id"), limit)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

type logsBody struct {
	WorkerID string            `json:"worker_id"`
	LeaseID  string            `json:"lease_id"`
	Lines    []service.LogLine `json:"lines"`
}

// appendLogs は POST /v1/jobs/{id}/logs。本文が 256KiB を超えるか、行が 200 を超えたら 413。成功は 204。
func (a *API) appendLogs(w http.ResponseWriter, r *http.Request) {
	var b logsBody
	if !decodeMax(w, r, &b, service.MaxLogBodyBytes) {
		return
	}
	if len(b.Lines) > service.MaxLogLinesPerRequest {
		writeError(w, http.StatusRequestEntityTooLarge, "too_many_lines",
			"1 回に送れる行は "+strconv.Itoa(service.MaxLogLinesPerRequest)+" までです", nil)
		return
	}
	err := a.svc.AppendJobLogs(r.Context(), r.PathValue("id"), service.JobReport{WorkerID: b.WorkerID, LeaseID: b.LeaseID}, b.Lines)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// jobLogs は GET /v1/jobs/{id}/logs?after=&limit=。seq が after より大きい行を limit 行まで返す
// （message の合計が 1MiB を超える手前で打ち切る）。
func (a *API) jobLogs(w http.ResponseWriter, r *http.Request) {
	fields := map[string]string{}
	after := intParam(r, "after", 0, 0, math.MaxInt32, fields)
	limit := intParam(r, "limit", service.DefaultLogLimit, 1, service.MaxLogLimit, fields)
	if len(fields) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "入力に誤りがあります", fields)
		return
	}
	out, err := a.svc.GetJobLogs(r.Context(), r.PathValue("id"), int64(after), limit)
	if err != nil {
		a.respondError(w, r, err)
		return
	}
	writeJSONText(w, http.StatusOK, out)
}
