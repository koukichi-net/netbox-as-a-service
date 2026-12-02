// Package adminportal は管理者ポータルの画面。
package adminportal

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

const perPage = 50

type App struct {
	*web.Server
	Tenant   *api.Tenant
	Auth     *api.AuthAdmin
	Notifier *api.Notifier
	// HaaS があれば、HaaS の画面（/haas/）と製品の切り替えを出す（haas.go）。
	HaaS *HaaS
}

func New(srv *web.Server, tenant *api.Tenant, auth *api.AuthAdmin, notifier *api.Notifier) *App {
	return &App{Server: srv, Tenant: tenant, Auth: auth, Notifier: notifier}
}

// ReadyCheck は /readyz で使う確認（auth（OIDC と管理 API）、tenant、notifier に届くこと）。
func ReadyCheck(oidc *oidcrp.Client, auth *api.AuthAdmin, tenant *api.Tenant, notifier *api.Notifier) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return errors.Join(oidc.Ping(ctx), auth.Ping(ctx), tenant.Ping(ctx), notifier.Ping(ctx))
	}
}

// Handler は経路を登録する。既定ではログインと naas-admin のグループが要り（web.Server の RequiredGroup）、
// 例外（ログイン、callback、ログアウト、healthz、静的ファイル）だけを Public で明示する。
// Traefik の forwardAuth が呼ぶ認可の経路（traefik.go）は、画面の共通の処理（セッションの読み込みと Cookie の
// 書き換え、アクセスログ、span）を通さずに、その前で受ける。
func (a *App) Handler() http.Handler { return a.withTraefikAuthz(a.router().Handler()) }

// Routes は登録した経路を返す（試験で全経路を回すのに使う）。
func (a *App) Routes() []web.Route { return a.router().Routes() }

func (a *App) router() *web.Router {
	rt := a.NewRouter()
	rt.Public("GET /login", a.Login)
	rt.Public("GET /auth/callback", a.Callback)
	rt.Public("GET /logout", a.logoutForm)
	rt.Public("POST /logout", a.Logout())

	rt.Handle("GET /{$}", a.queue)
	rt.Handle("GET /instances", a.instances)
	rt.Handle("GET /instances/status", a.instancesStatus)
	rt.Handle("GET /instances/{id}", a.instance)
	rt.Handle("GET /instances/{id}/status", a.instanceStatus)
	rt.Handle("POST /instances/{id}/approve", a.approve)
	rt.Handle("POST /instances/{id}/reject", a.reject)
	rt.Handle("POST /instances/{id}/retry", a.retry)
	rt.Handle("POST /instances/{id}/delete", a.delete)
	rt.Handle("POST /instances/{id}/extend", a.extend)
	// 再起動は確認の画面を挟む。管理者はどのインスタンスでも、間隔をあけずに再起動できる
	rt.Handle("GET /instances/{id}/restart", a.restart, web.Fresh())
	rt.Handle("POST /instances/{id}/restart", a.restart)
	rt.Handle("GET /jobs", a.jobsQueue)
	rt.Handle("GET /jobs/status", a.jobsQueueStatus)
	rt.Handle("GET /jobs/{id}", a.job)
	rt.Handle("GET /jobs/{id}/logs/status", a.jobLogStatus)
	rt.Handle("GET /users", a.users)
	rt.Handle("POST /users/{id}/disabled", a.setDisabled)
	rt.Handle("POST /users/{id}/admin", a.setAdmin)
	rt.Handle("GET /plugins", a.plugins)
	rt.Handle("GET /mail", a.mail)
	a.haasRoutes(rt)
	return rt
}

func viewer(r *http.Request) *web.Viewer { return web.ViewerFrom(r.Context()) }

// page は左の一覧に出す件数を添えた Page を作る。
// HaaS を使うときは製品の切り替えも足す。利用者とメールの画面（両方の製品で共通）は、最後に見た製品の左の帯を出す。
func (a *App) page(w http.ResponseWriter, r *http.Request, title, nav string) (*web.Page, *api.Stats) {
	p := a.NewPage(w, r, title, nav)
	st, err := a.Tenant.Stats(r.Context())
	if err != nil {
		a.Logger.Warn("stats", "err", err)
		st = &api.Stats{ByStatus: map[string]int{}}
	} else {
		if st.ByStatus == nil {
			st.ByStatus = map[string]int{}
		}
		p.Counts = st.ByStatus
	}
	if a.HaaS != nil {
		cur := web.ProductNaaS
		switch nav {
		case "users", "mail", "":
			if a.Pref(r, productPref) == web.ProductHaaS {
				cur = web.ProductHaaS
			}
		default:
			a.SetPref(w, productPref, web.ProductNaaS)
		}
		hc := a.haasCounts(r)
		p.Products = a.productLinks(r, cur, st.ByStatus, hc)
		if cur == web.ProductHaaS {
			p.Product, p.Counts = web.ProductHaaS, hc
		}
	}
	return p, st
}

// --- ログアウト ---

func (a *App) logoutForm(w http.ResponseWriter, r *http.Request) {
	if viewer(r) == nil {
		web.Redirect(w, r, "/login")
		return
	}
	p, _ := a.page(w, r, "ログアウト", "")
	a.Render(w, r, http.StatusOK, "logout", p)
}

// --- 承認待ち ---

type tally struct {
	Status string
	Count  int
}

// queueMax は承認待ちの画面に並べる件数の上限。超えた分は件数だけを出す。
const queueMax = 100

func (a *App) queue(w http.ResponseWriter, r *http.Request) {
	// 古い申請から順に取る（tenant の sort=created_at_asc）。
	list, err := a.Tenant.ListInstances(r.Context(), api.InstanceQuery{Status: api.StatusPending, Sort: api.SortCreatedAsc, PerPage: queueMax})
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	catalog, _ := a.Tenant.Plugins(r.Context())
	p, st := a.page(w, r, "承認待ち", "queue")
	b := st.ByStatus
	p.Data = map[string]any{
		"Items":    list.Items,
		"Total":    list.Total,
		"More":     max(list.Total-len(list.Items), 0),
		"Plugins":  catalog,
		"Capacity": st.Capacity,
		"Full":     st.Capacity.Max > 0 && st.Capacity.Used >= st.Capacity.Max,
		"Queue":    st.Queue,
		"Tally": []tally{
			{api.StatusRunning, b[api.StatusRunning]},
			{api.StatusProvisioning, b[api.StatusApproved] + b[api.StatusProvisioning]},
			{api.StatusUpdating, b[api.StatusUpdating]},
			{api.StatusDeleting, b[api.StatusDeleting]},
			{api.StatusFailed, b[api.StatusFailed]},
		},
	}
	a.Render(w, r, http.StatusOK, "queue", p)
}

// --- インスタンス ---

var filterStatuses = []string{
	api.StatusPending, api.StatusApproved, api.StatusProvisioning, api.StatusRunning,
	api.StatusUpdating, api.StatusFailed, api.StatusRejected, api.StatusDeleting, api.StatusDeleted,
}

func (a *App) listInstances(r *http.Request) (*api.List[api.Instance], string, string, int, error) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	status := r.URL.Query().Get("status")
	if !slices.Contains(filterStatuses, status) {
		status = ""
	}
	page := web.PageParam(r)
	list, err := a.Tenant.ListInstances(r.Context(), api.InstanceQuery{Status: status, Q: q, Page: page, PerPage: perPage})
	return list, q, status, page, err
}

func (a *App) instances(w http.ResponseWriter, r *http.Request) {
	list, q, status, page, err := a.listInstances(r)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, _ := a.page(w, r, "インスタンス", "instances")
	p.Data = map[string]any{
		"Items": list.Items, "Total": list.Total, "Q": q, "Status": status,
		"Statuses": filterStatuses,
		"Pager":    web.NewPager("/instances", r.URL.Query(), page, list.Total, perPage),
	}
	if slices.ContainsFunc(list.Items, func(i api.Instance) bool { return web.IsBusy(i.Status) }) {
		p.PollURL = "/instances/status?" + r.URL.RawQuery
		p.PollSig = web.PollSig(list.Items)
	}
	a.Render(w, r, http.StatusOK, "instances", p)
}

func (a *App) instancesStatus(w http.ResponseWriter, r *http.Request) {
	list, _, _, _, err := a.listInstances(r)
	if err != nil {
		a.Logger.Warn("instances status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, list.Items)
}

func (a *App) renderInstance(w http.ResponseWriter, r *http.Request, status int, inst *api.Instance, f *web.Form) {
	events, err := a.Tenant.Events(r.Context(), inst.ID)
	if err != nil {
		a.Logger.Warn("events", "err", err)
	}
	// 新しい順に並べる。
	slices.SortStableFunc(events, func(x, y api.Event) int { return y.CreatedAt.Compare(x.CreatedAt) })
	p, st := a.page(w, r, inst.NetboxID, "instances")
	data := a.InstancePage(p, inst, f)
	data["Events"] = events
	data["Full"] = st.Capacity.Max > 0 && st.Capacity.Used >= st.Capacity.Max
	data["Queue"] = st.Queue
	data["JobHistory"] = a.jobHistory(r, a.Tenant, *inst, "/jobs/")
	a.Render(w, r, status, "instance", p)
}

func (a *App) instance(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	a.renderInstance(w, r, http.StatusOK, inst, nil)
}

func (a *App) instanceStatus(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.Logger.Warn("instance status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, []api.Instance{*inst})
}

// back は操作のあとに戻る先。フォームの back が安全なら使う。
func back(r *http.Request, def string) string {
	if b := web.SafeNext(r.PostFormValue("back")); b != "" {
		return b
	}
	return def
}

// afterAction は tenant の結果に応じてお知らせを出して戻る。
func (a *App) afterAction(w http.ResponseWriter, r *http.Request, err error, okCode, arg, to string) {
	switch {
	case err == nil:
		a.SetFlash(w, okCode, arg)
	case api.CodeOf(err) == "invalid_state", api.CodeOf(err) == "capacity_exceeded", api.CodeOf(err) == "extend_not_available":
		a.SetFlash(w, api.CodeOf(err), "")
	default:
		a.UpstreamError(w, r, err)
		return
	}
	web.Redirect(w, r, to)
}

func (a *App) target(w http.ResponseWriter, r *http.Request) (*api.Instance, bool) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return nil, false
	}
	return inst, true
}

func (a *App) approve(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	err := a.Tenant.Approve(r.Context(), inst.ID, viewer(r).ID)
	a.afterAction(w, r, err, "approved", inst.NetboxID, back(r, "/instances/"+inst.ID))
}

func (a *App) reject(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	to := back(r, "/instances/"+inst.ID)
	reason := strings.TrimSpace(r.PostFormValue("reason"))
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		a.SetFlash(w, "reason_required", "")
		web.Redirect(w, r, to)
		return
	}
	err := a.Tenant.Reject(r.Context(), inst.ID, viewer(r).ID, reason)
	a.afterAction(w, r, err, "rejected", inst.NetboxID, to)
}

func (a *App) retry(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	err := a.Tenant.Retry(r.Context(), inst.ID, viewer(r).ID)
	a.afterAction(w, r, err, "retried", inst.NetboxID, "/instances/"+inst.ID)
}

func (a *App) delete(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "delete"
	if strings.TrimSpace(f.Get("confirm")) != inst.NetboxID {
		f.Fail("confirm", "入力した値が NetBox ID と一致しません")
		a.renderInstance(w, r, http.StatusUnprocessableEntity, inst, f)
		return
	}
	_, err := a.Tenant.DeleteInstance(r.Context(), inst.ID, viewer(r).ID, api.RoleAdmin)
	a.afterAction(w, r, err, "deleting", inst.NetboxID, "/instances/"+inst.ID)
}

// extend は有効期限を延ばす（管理者はいつでも延ばせる）。
func (a *App) extend(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	got, err := a.Tenant.Extend(r.Context(), inst.ID, viewer(r).ID, api.RoleAdmin)
	if err == nil {
		a.FlashExtended(w, got)
		web.Redirect(w, r, "/instances/"+inst.ID)
		return
	}
	a.afterAction(w, r, err, "", "", "/instances/"+inst.ID)
}

// restart は再起動の確認の画面（GET）と再起動（POST）。管理者はどのインスタンスでも再起動できる
// （管理者として送るので、tenant は前の再起動からの間隔を確かめない）。
func (a *App) restart(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.target(w, r)
	if !ok {
		return
	}
	a.ServeRestart(w, r, web.RestartTarget{
		Inst: *inst, Base: "/instances/" + inst.ID, Admin: true,
		Page: func() *web.Page { p, _ := a.page(w, r, inst.NetboxID, "instances"); return p },
		Restart: func(ctx context.Context) error {
			_, err := a.Tenant.Restart(ctx, inst.ID, viewer(r).ID, api.RoleAdmin)
			return err
		},
	})
}

// --- 利用者 ---

func (a *App) users(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	group := r.URL.Query().Get("group")
	if group != web.AdminGroup {
		group = ""
	}
	page := web.PageParam(r)
	list, err := a.Auth.ListUsers(r.Context(), q, group, page, perPage)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	admins, err := a.enabledAdmins(r.Context())
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	lastAdmin := ""
	if len(admins) == 1 {
		lastAdmin = admins[0]
	}
	p, _ := a.page(w, r, "利用者", "users")
	p.Data = map[string]any{
		"Items": list.Items, "Total": list.Total, "Q": q, "Group": group,
		"LastAdmin": lastAdmin,
		"Back":      r.URL.RequestURI(),
		"Pager":     web.NewPager("/users", r.URL.Query(), page, list.Total, perPage),
	}
	a.Render(w, r, http.StatusOK, "users", p)
}

// enabledAdmins は有効な管理者（naas-admin で、メール確認済みで、無効にされていない人）の ID を返す。
// auth の「最後の管理者」の数え方（design.md 12 章「権限」）と同じにする。
func (a *App) enabledAdmins(ctx context.Context) ([]string, error) {
	var ids []string
	for page := 1; page <= 50; page++ {
		list, err := a.Auth.ListUsers(ctx, "", web.AdminGroup, page, 200)
		if err != nil {
			return nil, err
		}
		for _, u := range list.Items {
			if !u.Disabled && u.EmailVerified && u.InGroup(web.AdminGroup) {
				ids = append(ids, u.ID)
			}
		}
		if len(list.Items) == 0 || page*200 >= list.Total {
			break
		}
	}
	return ids, nil
}

// guardLastAdmin は、対象が有効な管理者のうち最後の 1 人なら断る（お知らせを出して true を返す）。
// auth も 409 last_admin で止める（authError でお知らせにする）が、要求を送る前に分かるものはここで断る。
func (a *App) guardLastAdmin(w http.ResponseWriter, r *http.Request, target *api.User, to string) bool {
	if !target.InGroup(web.AdminGroup) || target.Disabled || !target.EmailVerified {
		return false
	}
	admins, err := a.enabledAdmins(r.Context())
	if err != nil {
		a.UpstreamError(w, r, err)
		return true
	}
	if len(admins) <= 1 {
		a.SetFlash(w, "last_admin", "")
		web.Redirect(w, r, to)
		return true
	}
	return false
}

func (a *App) setDisabled(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	to := back(r, "/users")
	if id == viewer(r).ID {
		a.SetFlash(w, "self_disable", "")
		web.Redirect(w, r, to)
		return
	}
	disabled := r.PostFormValue("disabled") == "true"
	if disabled {
		target, err := a.Auth.GetUser(r.Context(), id)
		if err != nil {
			a.UpstreamError(w, r, err)
			return
		}
		if a.guardLastAdmin(w, r, target, to) {
			return
		}
	}
	if _, err := a.Auth.SetDisabled(r.Context(), id, disabled); err != nil {
		a.authError(w, r, err, to)
		return
	}
	if disabled {
		a.SetFlash(w, "user_disabled", "")
	} else {
		a.SetFlash(w, "user_enabled", "")
	}
	web.Redirect(w, r, to)
}

// authError は auth の管理 API のエラーを画面に返す。最後の管理者を守る 409 last_admin はお知らせにする。
func (a *App) authError(w http.ResponseWriter, r *http.Request, err error, to string) {
	if api.CodeOf(err) == "last_admin" {
		a.SetFlash(w, "last_admin", "")
		web.Redirect(w, r, to)
		return
	}
	a.UpstreamError(w, r, err)
}

// setAdmin は naas-admin への出し入れ。ほかのグループはそのまま残す。
func (a *App) setAdmin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	to := back(r, "/users")
	grant := r.PostFormValue("admin") == "true"
	if !grant && id == viewer(r).ID {
		a.SetFlash(w, "self_revoke", "")
		web.Redirect(w, r, to)
		return
	}
	target, err := a.Auth.GetUser(r.Context(), id)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	if !grant && a.guardLastAdmin(w, r, target, to) {
		return
	}
	groups := []string{}
	for _, g := range target.Groups {
		if g != web.AdminGroup {
			groups = append(groups, g)
		}
	}
	if grant {
		groups = append(groups, web.AdminGroup)
	}
	if _, err := a.Auth.SetGroups(r.Context(), id, groups); err != nil {
		a.authError(w, r, err, to)
		return
	}
	if grant {
		a.SetFlash(w, "admin_granted", "")
	} else {
		a.SetFlash(w, "admin_revoked", "")
	}
	web.Redirect(w, r, to)
}

// --- プラグイン・メール ---

func (a *App) plugins(w http.ResponseWriter, r *http.Request) {
	items, err := a.Tenant.Plugins(r.Context())
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, _ := a.page(w, r, "プラグイン", "plugins")
	p.Data = map[string]any{"Items": items}
	a.Render(w, r, http.StatusOK, "plugins", p)
}

func (a *App) mail(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	if status != "queued" && status != "sent" && status != "failed" {
		status = ""
	}
	page := web.PageParam(r)
	list, err := a.Notifier.ListMessages(r.Context(), status, page, perPage)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p, _ := a.page(w, r, "メール", "mail")
	p.Data = map[string]any{
		"Items": list.Items, "Total": list.Total, "Status": status,
		"Pager": web.NewPager("/mail", r.URL.Query(), page, list.Total, perPage),
	}
	a.Render(w, r, http.StatusOK, "mail", p)
}
