package adminportal

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// HaaS の画面（docs/haas-design.md 6.2）。HAAS_TENANT_URL を設定したときだけ /haas/ の下に経路を足し、
// 左の帯の上に製品の切り替えを出す。設定しなければ、NaaS の画面と経路はこれまでと同じ。

// HaaS は管理者ポータルが HaaS を扱うためのクライアント。Control は省ける（省くとユーザーと端末の数を出さない）。
type HaaS struct {
	Tenant  *haasapi.Tenant
	Control *haasapi.Control
}

// WithHaaS は HaaS の画面を有効にする。
func (a *App) WithHaaS(h *HaaS) *App {
	a.HaaS = h
	return a
}

const productPref = "product"

// productLinks は製品の切り替え（HaaS が無ければ nil）。承認待ちの件数を製品ごとに添える。
func (a *App) productLinks(r *http.Request, cur string, naas, haas map[string]int) []web.ProductLink {
	if a.HaaS == nil {
		return nil
	}
	return []web.ProductLink{
		{Key: web.ProductNaaS, Label: "NetBox", Href: "/", Pending: naas[api.StatusPending], Current: cur == web.ProductNaaS},
		{Key: web.ProductHaaS, Label: "Headscale", Href: "/haas/", Pending: haas[api.StatusPending], Current: cur == web.ProductHaaS},
	}
}

// haasCountsTimeout は、NaaS の画面で HaaS の承認待ちの件数を待つ時間（HaaS が遅くても NaaS の画面を遅らせない）。
const haasCountsTimeout = time.Second

// haasCounts は NaaS の画面の製品の切り替えに出す HaaS の件数。haasCountsTimeout で打ち切り、取れなければ nil（件数を出さない）。
func (a *App) haasCounts(r *http.Request) map[string]int {
	ctx, cancel := context.WithTimeout(r.Context(), haasCountsTimeout)
	defer cancel()
	st, err := a.HaaS.Tenant.Stats(ctx)
	if err != nil {
		a.Logger.Warn("haas stats", "err", err)
		return nil
	}
	return st.ByStatus
}

// haasStats は HaaS の画面の件数（読めなければ空）。
func (a *App) haasStats(r *http.Request) *api.Stats {
	st, err := a.HaaS.Tenant.Stats(r.Context())
	if err != nil {
		a.Logger.Warn("haas stats", "err", err)
		return &api.Stats{ByStatus: map[string]int{}}
	}
	if st.ByStatus == nil {
		st.ByStatus = map[string]int{}
	}
	return st
}

// haasPage は HaaS の画面の Page（左の帯の件数は HaaS のもの）。
func (a *App) haasPage(w http.ResponseWriter, r *http.Request, title, nav string) (*web.Page, *api.Stats) {
	p := a.NewPage(w, r, title, nav)
	hst := a.haasStats(r)
	var naas map[string]int
	if st, err := a.Tenant.Stats(r.Context()); err == nil {
		naas = st.ByStatus
	} else {
		a.Logger.Warn("stats", "err", err)
	}
	p.Product, p.Counts = web.ProductHaaS, hst.ByStatus
	p.Products = a.productLinks(r, web.ProductHaaS, naas, hst.ByStatus)
	a.SetPref(w, productPref, web.ProductHaaS)
	return p, hst
}

func (a *App) haasRoutes(rt *web.Router) {
	if a.HaaS == nil {
		return
	}
	rt.Handle("GET /haas/{$}", a.haasQueue)
	rt.Handle("GET /haas/instances", a.haasInstances)
	rt.Handle("GET /haas/instances/status", a.haasInstancesStatus)
	rt.Handle("GET /haas/instances/{id}", a.haasInstance)
	rt.Handle("GET /haas/instances/{id}/status", a.haasInstanceStatus)
	rt.Handle("POST /haas/instances/{id}/approve", a.haasApprove)
	rt.Handle("POST /haas/instances/{id}/reject", a.haasReject)
	rt.Handle("POST /haas/instances/{id}/retry", a.haasRetry)
	rt.Handle("POST /haas/instances/{id}/delete", a.haasDelete)
	rt.Handle("POST /haas/instances/{id}/extend", a.haasExtend)
	rt.Handle("POST /haas/instances/{id}/repair", a.haasRepair)
	rt.Handle("GET /haas/instances/{id}/restart", a.haasRestart, web.Fresh())
	rt.Handle("POST /haas/instances/{id}/restart", a.haasRestart)
	rt.Handle("GET /haas/jobs", a.haasJobs)
	rt.Handle("GET /haas/jobs/status", a.haasJobsStatus)
	rt.Handle("GET /haas/jobs/{id}", a.haasJob)
	rt.Handle("GET /haas/jobs/{id}/logs/status", a.haasJobLogStatus)
}

// --- 承認待ち ---

func (a *App) haasQueue(w http.ResponseWriter, r *http.Request) {
	list, err := a.HaaS.Tenant.ListInstances(r.Context(), api.InstanceQuery{Status: api.StatusPending, Sort: api.SortCreatedAsc, PerPage: queueMax})
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, st := a.haasPage(w, r, "承認待ち（Headscale）", "haas-queue")
	b := st.ByStatus
	p.Data = map[string]any{
		"Items": list.Items, "Total": list.Total, "More": max(list.Total-len(list.Items), 0),
		"Capacity": st.Capacity, "Full": st.Capacity.Max > 0 && st.Capacity.Used >= st.Capacity.Max, "Queue": st.Queue,
		"Tally": []tally{
			{api.StatusRunning, b[api.StatusRunning]},
			{api.StatusProvisioning, b[api.StatusApproved] + b[api.StatusProvisioning]},
			{api.StatusUpdating, b[api.StatusUpdating]},
			{api.StatusDeleting, b[api.StatusDeleting]},
			{api.StatusFailed, b[api.StatusFailed]},
		},
	}
	a.Render(w, r, http.StatusOK, "haas_queue", p)
}

// --- インスタンス ---

func (a *App) haasList(r *http.Request) (*api.List[haasapi.Instance], string, string, int, error) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	status := r.URL.Query().Get("status")
	if !slices.Contains(filterStatuses, status) {
		status = ""
	}
	page := web.PageParam(r)
	list, err := a.HaaS.Tenant.ListInstances(r.Context(), api.InstanceQuery{Status: status, Q: q, Page: page, PerPage: perPage})
	return list, q, status, page, err
}

func (a *App) haasInstances(w http.ResponseWriter, r *http.Request) {
	list, q, status, page, err := a.haasList(r)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, _ := a.haasPage(w, r, "インスタンス（Headscale）", "haas-instances")
	p.Data = map[string]any{
		"Items": list.Items, "Total": list.Total, "Q": q, "Status": status, "Statuses": filterStatuses,
		"Pager": web.NewPager("/haas/instances", r.URL.Query(), page, list.Total, perPage),
	}
	if slices.ContainsFunc(list.Items, func(i haasapi.Instance) bool { return web.IsBusy(i.Status) }) {
		p.PollURL = "/haas/instances/status?" + r.URL.RawQuery
		p.PollSig = web.PollSig(haasapi.Commons(list.Items))
	}
	a.Render(w, r, http.StatusOK, "haas_instances", p)
}

func (a *App) haasInstancesStatus(w http.ResponseWriter, r *http.Request) {
	list, _, _, _, err := a.haasList(r)
	if err != nil {
		a.Logger.Warn("haas instances status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, haasapi.Commons(list.Items))
}

// hsSummary は稼働中の Headscale のユーザーと端末の数（haas-control。読めなければ Known が false）。
// OperatorKeyRejected は、運営用の API キーが無効になっていて読めなかったか（「接続を直す」を目立たせる）。
type hsSummary struct {
	Known                bool
	OperatorKeyRejected  bool
	Users, Nodes, Online int
}

func (a *App) haasSummary(r *http.Request, inst *haasapi.Instance) *hsSummary {
	if a.HaaS.Control == nil || inst.Status != api.StatusRunning {
		return nil
	}
	act := haasapi.Actor{ID: viewer(r).ID, Role: api.RoleAdmin}
	users, err := a.HaaS.Control.Users(r.Context(), inst.ID, act)
	if err != nil {
		a.Logger.Warn("haas-control users", "err", err)
		return &hsSummary{OperatorKeyRejected: api.CodeOf(err) == haasapi.CodeOperatorKeyRejected}
	}
	nodes, err := a.HaaS.Control.Nodes(r.Context(), inst.ID, act)
	if err != nil {
		a.Logger.Warn("haas-control nodes", "err", err)
		return &hsSummary{}
	}
	s := &hsSummary{Known: true, Users: len(users), Nodes: len(nodes)}
	for _, n := range nodes {
		if n.Online {
			s.Online++
		}
	}
	return s
}

func (a *App) renderHaaSInstance(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	events, err := a.HaaS.Tenant.Events(r.Context(), inst.ID)
	if err != nil {
		a.Logger.Warn("haas events", "err", err)
	}
	slices.SortStableFunc(events, func(x, y api.Event) int { return y.CreatedAt.Compare(x.CreatedAt) })
	p, st := a.haasPage(w, r, inst.HeadscaleID, "haas-instances")
	if f != nil {
		p.Form = f
	}
	canDelete := web.CanDelete(inst.Status)
	if canDelete {
		p.Form.Show("confirm")
	}
	p.Data = map[string]any{
		"Instance": inst, "I": inst.Instance, "CanDelete": canDelete, "RolledBack": web.RolledBack(inst.Instance), "Base": "/haas",
		"Events": events, "Full": st.Capacity.Max > 0 && st.Capacity.Used >= st.Capacity.Max, "Queue": st.Queue,
		"Summary":    a.haasSummary(r, inst),
		"JobHistory": a.jobHistory(r, a.HaaS.Tenant, inst.Instance, "/haas/jobs/"),
	}
	if web.IsBusy(inst.Status) {
		p.PollURL = "/haas/instances/" + inst.ID + "/status"
		p.PollSig = web.PollSig([]api.Instance{inst.Instance})
	}
	a.Render(w, r, status, "haas_instance", p)
}

func (a *App) haasTarget(w http.ResponseWriter, r *http.Request) (*haasapi.Instance, bool) {
	inst, err := a.HaaS.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return nil, false
	}
	return inst, true
}

func (a *App) haasInstance(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	a.renderHaaSInstance(w, r, http.StatusOK, inst, nil)
}

func (a *App) haasInstanceStatus(w http.ResponseWriter, r *http.Request) {
	inst, err := a.HaaS.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.Logger.Warn("haas instance status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, []api.Instance{inst.Instance})
}

func (a *App) haasApprove(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	err := a.HaaS.Tenant.Approve(r.Context(), inst.ID, viewer(r).ID)
	a.afterAction(w, r, err, "approved", inst.HeadscaleID, back(r, "/haas/instances/"+inst.ID))
}

func (a *App) haasReject(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	to := back(r, "/haas/instances/"+inst.ID)
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		a.SetFlash(w, "reason_required", "")
		web.Redirect(w, r, to)
		return
	}
	err := a.HaaS.Tenant.Reject(r.Context(), inst.ID, viewer(r).ID, reason)
	a.afterAction(w, r, err, "rejected", inst.HeadscaleID, to)
}

func (a *App) haasRetry(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	err := a.HaaS.Tenant.Retry(r.Context(), inst.ID, viewer(r).ID)
	a.afterAction(w, r, err, "retried", inst.HeadscaleID, "/haas/instances/"+inst.ID)
}

func (a *App) haasDelete(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "delete"
	if strings.TrimSpace(f.Get("confirm")) != inst.HeadscaleID {
		f.Fail("confirm", "入力した値が Headscale ID と一致しません")
		a.renderHaaSInstance(w, r, http.StatusUnprocessableEntity, inst, f)
		return
	}
	_, err := a.HaaS.Tenant.DeleteInstance(r.Context(), inst.ID, viewer(r).ID, api.RoleAdmin)
	a.afterAction(w, r, err, "deleting", inst.HeadscaleID, "/haas/instances/"+inst.ID)
}

func (a *App) haasExtend(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	got, err := a.HaaS.Tenant.Extend(r.Context(), inst.ID, viewer(r).ID, api.RoleAdmin)
	if err == nil {
		a.FlashExtended(w, &got.Instance)
		web.Redirect(w, r, "/haas/instances/"+inst.ID)
		return
	}
	a.afterAction(w, r, err, "", "", "/haas/instances/"+inst.ID)
}

// haasRestart は Headscale の再起動の確認の画面（GET）と再起動（POST）。管理者はどのインスタンスでも再起動できる
// （管理者として送るので、haas-tenant は前の再起動からの間隔を確かめない）。
func (a *App) haasRestart(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	a.ServeRestart(w, r, web.RestartTarget{
		Inst: inst.Instance, Base: "/haas/instances/" + inst.ID, Admin: true,
		Page: func() *web.Page { p, _ := a.haasPage(w, r, inst.HeadscaleID, "haas-instances"); return p },
		Restart: func(ctx context.Context) error {
			_, err := a.HaaS.Tenant.Restart(ctx, inst.ID, viewer(r).ID, api.RoleAdmin)
			return err
		},
	})
}

// --- 順番待ち ---

// haasJobs は構築・変更・削除の処理中と順番待ちのインスタンスを、処理の順に並べる（構築は同時に 1 件）。
func (a *App) jobItems(r *http.Request) ([]haasapi.Instance, error) {
	list, err := a.HaaS.Tenant.ListInstances(r.Context(), api.InstanceQuery{
		Status:  strings.Join([]string{api.StatusApproved, api.StatusProvisioning, api.StatusUpdating, api.StatusDeleting}, ","),
		Sort:    api.SortCreatedAsc,
		PerPage: 200,
	})
	if err != nil {
		return nil, err
	}
	items := list.Items
	// 処理中（順番待ちでない）を先に、残りは順番の位置で並べる
	pos := func(i haasapi.Instance) int { return web.Queued(i.Instance) }
	sort.SliceStable(items, func(x, y int) bool { return pos(items[x]) < pos(items[y]) })
	return items, nil
}

func (a *App) haasJobsStatus(w http.ResponseWriter, r *http.Request) {
	items, err := a.jobItems(r)
	if err != nil {
		a.Logger.Warn("haas jobs status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, haasapi.Commons(items))
}

func (a *App) haasJobs(w http.ResponseWriter, r *http.Request) {
	items, err := a.jobItems(r)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, st := a.haasPage(w, r, "順番待ち（Headscale）", "haas-jobs")
	p.Data = map[string]any{"Items": items, "Queue": st.Queue, "Total": len(items), "Latest": a.latestJobs(r, a.HaaS.Tenant, haasapi.Commons(items))}
	if len(items) > 0 {
		p.PollURL, p.PollSig = "/haas/jobs/status", web.PollSig(haasapi.Commons(items))
	}
	a.Render(w, r, http.StatusOK, "haas_jobs", p)
}

// haasRepair は settings を変えずに Headscale を作り直す（運営用の API キーが無効になったときに接続を直す）。
func (a *App) haasRepair(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.haasTarget(w, r)
	if !ok {
		return
	}
	to := "/haas/instances/" + inst.ID
	_, err := a.HaaS.Tenant.Reconfigure(r.Context(), inst.ID, viewer(r).ID, api.RoleAdmin)
	switch {
	case err == nil:
		a.SetFlash(w, "hs_repair_requested", "")
	case api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, "invalid_state", "")
	case api.CodeOf(err) == haasapi.CodeTooManyRequests:
		if n := api.RetryAfterOf(err); n > 0 {
			a.SetFlash(w, "hs_too_many_wait", strconv.Itoa(n))
		} else {
			a.SetFlash(w, "hs_too_many", "")
		}
	default:
		a.UpstreamError(w, r, err)
		return
	}
	web.Redirect(w, r, to)
}
