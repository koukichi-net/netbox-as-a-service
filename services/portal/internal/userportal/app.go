// Package userportal は利用者ポータルの画面。
package userportal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

type App struct {
	*web.Server
	Tenant *api.Tenant
}

func New(srv *web.Server, tenant *api.Tenant) *App {
	return &App{Server: srv, Tenant: tenant}
}

// ReadyCheck は /readyz で使う確認（auth と tenant に届くこと）。
func ReadyCheck(oidc *oidcrp.Client, tenant *api.Tenant) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return errors.Join(oidc.Ping(ctx), tenant.Ping(ctx))
	}
}

// Handler は経路を登録する。既定ではログインが要り、例外（トップ、ログイン、callback、ログアウト、
// auth へ移った画面への転送、healthz、静的ファイル）だけを Public で明示する。
func (a *App) Handler() http.Handler { return a.router().Handler() }

// Routes は登録した経路を返す（試験で全経路を回すのに使う）。
func (a *App) Routes() []web.Route { return a.router().Routes() }

func (a *App) router() *web.Router {
	rt := a.NewRouter()
	rt.Public("GET /{$}", a.home)
	rt.Public("GET /login", a.Login)
	rt.Public("GET /auth/callback", a.Callback)
	rt.Public("GET /logout", a.logoutForm)
	rt.Public("POST /logout", a.Logout())
	// 登録とアカウントの画面は auth に移った。古いリンクは auth へ送る。
	for _, p := range []string{"/signup", "/account", "/forgot"} {
		rt.Public("GET "+p, a.toAuth(p))
	}

	rt.Handle("GET /instances", a.instances)
	rt.Handle("GET /instances/status", a.instancesStatus)
	// 申請の画面は、開いた時点でログイン切れに気づけるよう userinfo を毎回確かめる。
	// ログインが切れた状態で申請を送ったときは、入力を預かってログイン後のこの画面に戻す。
	rt.Handle("GET /instances/new", a.newForm, web.Fresh())
	rt.Handle("POST /instances/new", a.create, web.KeepForm(newFormFields...))
	rt.Handle("GET /instances/{id}", a.instance)
	rt.Handle("GET /instances/{id}/status", a.instanceStatus)
	rt.Handle("POST /instances/{id}/plugins", a.setPlugins)
	rt.Handle("POST /instances/{id}/delete", a.delete)
	rt.Handle("POST /instances/{id}/extend", a.extend)
	// 再起動は確認の画面を挟む（GET で出し、POST で始める）。どちらも自分のインスタンスだけ（owned）
	rt.Handle("GET /instances/{id}/restart", a.restart, web.Fresh())
	rt.Handle("POST /instances/{id}/restart", a.restart)
	rt.Handle("GET /api/netbox-ids/{id}", a.availability)
	return rt
}

func viewer(r *http.Request) *web.Viewer { return web.ViewerFrom(r.Context()) }

func (a *App) toAuth(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		web.Redirect(w, r, a.OIDC.Issuer()+path)
	}
}

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	p := a.NewPage(w, r, "", "home")
	a.Render(w, r, http.StatusOK, "home", p)
}

func (a *App) logoutForm(w http.ResponseWriter, r *http.Request) {
	if viewer(r) == nil {
		web.Redirect(w, r, "/")
		return
	}
	a.Render(w, r, http.StatusOK, "logout", a.NewPage(w, r, "ログアウト", "auth"))
}

// --- インスタンス ---

// myInstances は自分のインスタンスだけを返す（tenant の絞り込みに加えて、ここでも確かめる）。
func (a *App) myInstances(r *http.Request) ([]api.Instance, error) {
	v := viewer(r)
	list, err := a.Tenant.ListInstances(r.Context(), api.InstanceQuery{OwnerID: v.ID, PerPage: 100})
	if err != nil {
		return nil, err
	}
	out := list.Items[:0]
	for _, it := range list.Items {
		if it.OwnerID == v.ID && it.Status != api.StatusDeleted {
			out = append(out, it)
		}
	}
	return out, nil
}

func (a *App) instances(w http.ResponseWriter, r *http.Request) {
	items, err := a.myInstances(r)
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p := a.NewPage(w, r, "インスタンス", "instances")
	p.Data = map[string]any{"Items": items}
	if slices.ContainsFunc(items, func(i api.Instance) bool { return web.IsBusy(i.Status) }) {
		p.PollURL, p.PollSig = "/instances/status", web.PollSig(items)
	}
	a.Render(w, r, http.StatusOK, "instances", p)
}

func (a *App) instancesStatus(w http.ResponseWriter, r *http.Request) {
	items, err := a.myInstances(r)
	if err != nil {
		a.Logger.Warn("instances status", "err", err)
		web.WritePollError(w, err)
		return
	}
	web.WritePoll(w, items)
}

// owned は自分のインスタンスを取る。他人のもの、存在しないもの、削除済みは 404 にする。
func (a *App) owned(w http.ResponseWriter, r *http.Request) (*api.Instance, bool) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return nil, false
	}
	if inst.OwnerID != viewer(r).ID || inst.Status == api.StatusDeleted {
		a.RenderError(w, r, http.StatusNotFound)
		return nil, false
	}
	return inst, true
}

func (a *App) renderInstance(w http.ResponseWriter, r *http.Request, status int, inst *api.Instance, f *web.Form) {
	catalog, err := a.Tenant.Plugins(r.Context())
	if err != nil {
		a.Logger.Warn("plugins", "err", err)
	}
	p := a.NewPage(w, r, inst.NetboxID, "instances")
	data := a.InstancePage(p, inst, f)
	// MCP サーバーの付け外しも同じフォームなので、選べるプラグインが無くても（一覧が取れなくても）変更の画面を出す。
	// そのときはプラグインのチェックボックスを出さず、送信でもプラグインを変えない（setPlugins）
	canEdit := inst.Status == api.StatusRunning
	data["Plugins"], data["CanEditPlugins"], data["PluginsUnavailable"] = catalog, canEdit, err != nil
	// MCP サーバーのチェック：送り直した画面なら送った値、そうでなければ今の値
	if posted := f != nil && f.Name == "plugins"; posted {
		data["MCPChecked"] = f.Has("mcp", "on")
	} else {
		data["MCPChecked"] = inst.MCPEnabled
	}
	if canEdit {
		p.Form.Show("plugins")
	}
	a.Render(w, r, status, "instance", p)
}

func (a *App) instance(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	// 期限切れで削除されたものだけは、削除済みでも本人には理由を見せる。
	if inst.OwnerID != viewer(r).ID || (inst.Status == api.StatusDeleted && !web.ExpiredDeletion(*inst)) {
		a.RenderError(w, r, http.StatusNotFound)
		return
	}
	a.renderInstance(w, r, http.StatusOK, inst, nil)
}

// extend は有効期限を延ばす。延長できる時期かどうかは tenant が決める。
func (a *App) extend(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	back := "/instances/" + inst.ID
	got, err := a.Tenant.Extend(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	switch {
	case err == nil:
		a.FlashExtended(w, got)
	case api.CodeOf(err) == "extend_not_available", api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, api.CodeOf(err), "")
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
		return
	default:
		a.UpstreamError(w, r, err)
		return
	}
	web.Redirect(w, r, back)
}

// restart は再起動の確認の画面（GET）と再起動（POST）。先に owned で持ち主を確かめ、他人のもの・見つからないものは
// ここで 404 にする（tenant の restart は呼ばない）。tenant には利用者として送る（tenant も持ち主と、前の再起動からの間隔を確かめる）。
func (a *App) restart(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	a.ServeRestart(w, r, web.RestartTarget{
		Inst: *inst, Base: "/instances/" + inst.ID,
		Page: func() *web.Page { return a.NewPage(w, r, inst.NetboxID, "instances") },
		Restart: func(ctx context.Context) error {
			_, err := a.Tenant.Restart(ctx, inst.ID, viewer(r).ID, api.RoleUser)
			return err
		},
	})
}

// instanceStatus は詳細の画面の状態の取り直し。削除が終わったもの（期限切れを除く）、
// 他人のもの、見つからないものは一覧へ戻す。tenant は削除済みの行も 200（status=deleted）で返す。
func (a *App) instanceStatus(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil && !api.IsNotFound(err) {
		a.Logger.Warn("instance status", "err", err)
		web.WritePollError(w, err)
		return
	}
	if err != nil || inst.OwnerID != viewer(r).ID || (inst.Status == api.StatusDeleted && !web.ExpiredDeletion(*inst)) {
		web.WritePollRedirect(w, "/instances")
		return
	}
	web.WritePoll(w, []api.Instance{*inst})
}

func (a *App) newForm(w http.ResponseWriter, r *http.Request) {
	catalog, err := a.Tenant.Plugins(r.Context())
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	p := a.NewPage(w, r, "NetBox を申請する", "instances")
	// ログインが切れて送れなかった入力があれば、初期値として戻す（検査は送信のときに行う）。
	if d := a.PopDraft(w, r); d != nil {
		p.Form = web.NewForm(d)
	} else {
		// MCP サーバーは既定で有効（外せる）
		p.Form.Values.Set("mcp", "on")
	}
	p.Form.Show(newFormFields...)
	p.Data = map[string]any{"Plugins": catalog}
	a.Render(w, r, http.StatusOK, "instance_new", p)
}

// newFormFields は申請の画面が項目のそばにエラーを出せる項目（ほかの項目のエラーは画面の上にまとめて出す）。
var newFormFields = []string{"netbox_id", "plugins", "mcp", "note"}

// pickPlugins は一覧にあるキーだけを、一覧の順に返す。
func pickPlugins(f *web.Form, catalog []api.Plugin) []string {
	chosen := f.Values["plugins"]
	out := []string{}
	for _, p := range catalog {
		if slices.Contains(chosen, p.Key) {
			out = append(out, p.Key)
		}
	}
	if len(out) != len(uniq(chosen)) {
		f.Fail("plugins", "一覧にないプラグインが含まれています。画面を開き直してください")
	}
	return out
}

func uniq(xs []string) []string {
	m := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !m[x] {
			m[x] = true
			out = append(out, x)
		}
	}
	return out
}

func (a *App) create(w http.ResponseWriter, r *http.Request) {
	v := viewer(r)
	catalog, err := a.Tenant.Plugins(r.Context())
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	f := web.NewForm(r.PostForm).Show(newFormFields...)
	id := strings.ToLower(strings.TrimSpace(f.Get("netbox_id")))
	f.Values.Set("netbox_id", id)
	if reason := web.NetboxIDProblem(id); reason != "" {
		f.Fail("netbox_id", web.NetboxIDMessage(reason))
	}
	plugins := pickPlugins(f, catalog)
	note := strings.TrimSpace(f.Get("note"))
	if utf8.RuneCountInString(note) > 500 {
		f.Fail("note", "500 文字以内にしてください")
	}
	if f.OK() {
		inst, err := a.Tenant.CreateInstance(r.Context(), api.CreateInstanceInput{
			OwnerID: v.ID, OwnerEmail: v.Email, OwnerName: v.DisplayName,
			NetboxID: id, Plugins: plugins, MCPEnabled: f.Has("mcp", "on"), Note: note,
		})
		if err == nil {
			a.SetFlash(w, "requested", inst.NetboxID)
			web.Redirect(w, r, "/instances/"+inst.ID)
			return
		}
		web.ApplyAPIError(f, err)
	}
	p := a.NewPage(w, r, "NetBox を申請する", "instances")
	p.Form = f
	p.Data = map[string]any{"Plugins": catalog}
	a.Render(w, r, http.StatusUnprocessableEntity, "instance_new", p)
}

func (a *App) setPlugins(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	back := "/instances/" + inst.ID
	if inst.Status != api.StatusRunning {
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, back)
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "plugins"
	// プラグインは、画面にチェックボックスを出していて（plugins_shown）、いまも一覧が取れるときだけ送る。
	// それ以外は送らず、入っているプラグインを今のままにして MCP サーバーだけを変える
	// （チェックボックスの無いフォームから空の組み合わせを送ると、入っているプラグインが全部外れてしまう）
	var plugins []string
	if f.Get("plugins_shown") != "" {
		catalog, err := a.Tenant.Plugins(r.Context())
		if err != nil {
			a.UpstreamError(w, r, err)
			return
		}
		if len(catalog) > 0 {
			plugins = pickPlugins(f, catalog)
		}
	}
	mcp := f.Has("mcp", "on")
	if f.OK() {
		err := a.Tenant.SetPluginsAndMCP(r.Context(), inst.ID, viewer(r).ID, api.RoleUser, plugins, mcp)
		switch {
		case err == nil:
			a.SetFlash(w, changeFlash(inst, plugins, mcp), "")
			web.Redirect(w, r, back)
			return
		case api.CodeOf(err) == "invalid_state":
			a.SetFlash(w, "invalid_state", "")
			web.Redirect(w, r, back)
			return
		case api.IsNotFound(err):
			a.RenderError(w, r, http.StatusNotFound)
			return
		}
		web.ApplyAPIError(f, err)
	}
	a.renderInstance(w, r, http.StatusUnprocessableEntity, inst, f)
}

// changeFlash は、変えたものに合わせたお知らせのコード（plugins が nil ならプラグインは変えていない）。
func changeFlash(inst *api.Instance, plugins []string, mcp bool) string {
	pluginsChanged := plugins != nil && !sameSet(plugins, inst.Plugins)
	mcpChanged := mcp != inst.MCPEnabled
	switch {
	case pluginsChanged && !mcpChanged:
		return "plugins_updated"
	case mcpChanged && !pluginsChanged:
		return "mcp_updated"
	}
	return "config_updated"
}

func sameSet(a, b []string) bool {
	x, y := uniq(a), uniq(b)
	if len(x) != len(y) {
		return false
	}
	for _, v := range x {
		if !slices.Contains(y, v) {
			return false
		}
	}
	return true
}

func (a *App) delete(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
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
	withdraw := inst.Status == api.StatusPending || inst.Status == api.StatusRejected
	_, err := a.Tenant.DeleteInstance(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	switch {
	case err == nil:
		if withdraw {
			a.SetFlash(w, "withdrawn", inst.NetboxID)
		} else {
			a.SetFlash(w, "deleting", inst.NetboxID)
		}
		web.Redirect(w, r, "/instances")
	case api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
	default:
		a.UpstreamError(w, r, err)
	}
}

// availability は申請画面から呼ぶ空き確認。tenant を呼ぶ前に規則を確かめる。
func (a *App) availability(w http.ResponseWriter, r *http.Request) {
	id := strings.ToLower(strings.TrimSpace(r.PathValue("id")))
	resp := map[string]any{"netbox_id": id, "fqdn": id + "." + a.BaseDomain}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if reason := web.NetboxIDProblem(id); reason != "" {
		if reason == "empty" {
			reason = "invalid_format"
		}
		resp["available"], resp["reason"] = false, reason
	} else {
		av, err := a.Tenant.Availability(r.Context(), id)
		if err != nil {
			a.Logger.Warn("availability", "err", err)
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": api.CodeUnavailable}})
			return
		}
		resp["available"], resp["reason"] = av.Available, av.Reason
	}
	if s, _ := resp["reason"].(string); s != "" {
		resp["message"] = web.NetboxIDMessage(s)
	}
	_ = json.NewEncoder(w).Encode(resp)
}
