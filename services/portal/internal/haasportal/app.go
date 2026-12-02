// Package haasportal は HaaS（Headscale as a Service）の利用者ポータルの画面（docs/haas-design.md 6.1）。
// 土台（セッション、CSRF、ルーター、OIDC、お知らせ、ログイン切れの扱い、部品、CSS）は internal/web を NaaS と共有し、
// トップ、申請、一覧、詳細、削除、延長の流れと言い回しは NaaS の利用者ポータル（internal/userportal）にそろえる。
package haasportal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasid"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

type App struct {
	*web.Server
	Tenant  *haasapi.Tenant
	Control *haasapi.Control
	// routeCounts は経路のタブの見出しに出す承認待ちの件数（インスタンスごとに数秒だけ覚える。routes_http.go）。
	routeCounts routeCountCache
}

func New(srv *web.Server, tenant *haasapi.Tenant, control *haasapi.Control) *App {
	return &App{Server: srv, Tenant: tenant, Control: control}
}

// ReadyCheck は /readyz で使う確認（auth、haas-tenant、haas-control に届くこと）。
func ReadyCheck(oidc *oidcrp.Client, tenant *haasapi.Tenant, control *haasapi.Control) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return errors.Join(oidc.Ping(ctx), tenant.Ping(ctx), control.Ping(ctx))
	}
}

// 大きなテキストを貼るフォームの本文の上限。設定ファイルは settings の上限（256KiB）に余裕を持たせ、
// ACL は haas-control の上限（512KiB）を、フォームの符号化（%XX）で膨らむ分も見て受け取れるようにする。
const (
	maxConfigForm = 1 << 20
	maxPolicyForm = 2 << 20
)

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
	for _, p := range []string{"/signup", "/account", "/forgot"} {
		rt.Public("GET "+p, a.toAuth(p))
	}

	rt.Handle("GET /instances", a.instances)
	rt.Handle("GET /instances/status", a.instancesStatus)
	rt.Handle("GET /instances/new", a.newForm, web.Fresh())
	rt.Handle("POST /instances/new", a.create, web.KeepForm(newFormFields...), web.MaxBody(maxConfigForm))
	rt.Handle("GET /instances/{id}", a.instance)
	rt.Handle("GET /instances/{id}/status", a.instanceStatus)
	rt.Handle("POST /instances/{id}/delete", a.delete)
	rt.Handle("POST /instances/{id}/extend", a.extend)
	// 再起動は確認の画面を挟む（GET で出し、POST で始める）。どちらも自分のインスタンスだけ（owned）
	rt.Handle("GET /instances/{id}/restart", a.restart, web.Fresh())
	rt.Handle("POST /instances/{id}/restart", a.restart)
	rt.Handle("GET /api/headscale-ids/{id}", a.availability)

	// 稼働中のインスタンスのタブ（tabs.go）。
	rt.Handle("GET /instances/{id}/users", a.users)
	rt.Handle("POST /instances/{id}/users", a.createUser)
	rt.Handle("GET /instances/{id}/users/{uid}", a.user)
	rt.Handle("POST /instances/{id}/users/{uid}/rename", a.renameUser)
	rt.Handle("POST /instances/{id}/users/{uid}/delete", a.deleteUser)
	rt.Handle("GET /instances/{id}/nodes", a.nodes)
	rt.Handle("POST /instances/{id}/nodes/register", a.registerNode)
	rt.Handle("GET /instances/{id}/nodes/{nid}", a.node)
	rt.Handle("POST /instances/{id}/nodes/{nid}/rename", a.renameNode)
	rt.Handle("POST /instances/{id}/nodes/{nid}/tags", a.setNodeTags)
	rt.Handle("POST /instances/{id}/nodes/{nid}/routes", a.changeNodeRoutes)
	rt.Handle("POST /instances/{id}/nodes/{nid}/expire", a.expireNode)
	rt.Handle("POST /instances/{id}/nodes/{nid}/delete", a.deleteNode)
	rt.Handle("GET /instances/{id}/routes", a.routes)
	rt.Handle("POST /instances/{id}/routes/approve-all", a.approveAllRoutes)
	rt.Handle("GET /instances/{id}/keys", a.keys)
	rt.Handle("POST /instances/{id}/keys", a.createKey)
	rt.Handle("GET /instances/{id}/keys/{kid}", a.key)
	rt.Handle("POST /instances/{id}/keys/{kid}/expire", a.expireKey)
	rt.Handle("POST /instances/{id}/keys/{kid}/delete", a.deleteKey)
	rt.Handle("GET /instances/{id}/acl", a.acl, web.Fresh())
	rt.Handle("POST /instances/{id}/acl", a.saveACL, web.MaxBody(maxPolicyForm))
	rt.Handle("GET /instances/{id}/dns", a.dns, web.Fresh())
	rt.Handle("POST /instances/{id}/dns", a.saveDNS)
	rt.Handle("GET /instances/{id}/oidc", a.oidc, web.Fresh())
	rt.Handle("POST /instances/{id}/oidc", a.saveOIDC)
	rt.Handle("GET /instances/{id}/apikeys", a.apiKeys)
	rt.Handle("POST /instances/{id}/apikeys", a.createAPIKey)
	rt.Handle("GET /instances/{id}/apikeys/{prefix}", a.apiKey)
	rt.Handle("POST /instances/{id}/apikeys/{prefix}/expire", a.expireAPIKey)
	rt.Handle("POST /instances/{id}/apikeys/{prefix}/delete", a.deleteAPIKey)
	rt.Handle("GET /instances/{id}/config", a.config, web.Fresh())
	rt.Handle("GET /instances/{id}/config.yaml", a.configDownload)
	rt.Handle("POST /instances/{id}/config/import", a.previewConfig, web.MaxBody(maxConfigForm))
	rt.Handle("POST /instances/{id}/config", a.saveConfig, web.MaxBody(maxConfigForm))
	// 運営用の API キーが無効になったときに、Headscale を作り直して接続を直す。
	rt.Handle("POST /instances/{id}/repair", a.repair)
	return rt
}

func viewer(r *http.Request) *web.Viewer { return web.ViewerFrom(r.Context()) }

// actor は haas-control に渡す操作者（自分の sub と user）。
func actor(r *http.Request) haasapi.Actor {
	return haasapi.Actor{ID: viewer(r).ID, Role: api.RoleUser}
}

func (a *App) toAuth(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { web.Redirect(w, r, a.OIDC.Issuer()+path) }
}

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	a.Render(w, r, http.StatusOK, "home", a.NewPage(w, r, "", "home"))
}

func (a *App) logoutForm(w http.ResponseWriter, r *http.Request) {
	if viewer(r) == nil {
		web.Redirect(w, r, "/")
		return
	}
	a.Render(w, r, http.StatusOK, "logout", a.NewPage(w, r, "ログアウト", "auth"))
}

// --- インスタンス ---

// myInstances は自分のインスタンスだけを返す（haas-tenant の絞り込みに加えて、ここでも確かめる）。
func (a *App) myInstances(r *http.Request) ([]haasapi.Instance, error) {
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
	if slices.ContainsFunc(items, func(i haasapi.Instance) bool { return web.IsBusy(i.Status) }) {
		p.PollURL, p.PollSig = "/instances/status", web.PollSig(haasapi.Commons(items))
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
	web.WritePoll(w, haasapi.Commons(items))
}

// owned は自分のインスタンスを取る。他人のもの、存在しないもの、削除済みは 404 にする。
func (a *App) owned(w http.ResponseWriter, r *http.Request) (*haasapi.Instance, bool) {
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

// instancePage は詳細の画面（概要とタブ）に共通の値を p に詰め、Data の map を返す。
func (a *App) instancePage(p *web.Page, inst *haasapi.Instance, tab string, f *web.Form) map[string]any {
	if f != nil {
		p.Form = f
	}
	canDelete := web.CanDelete(inst.Status)
	if canDelete {
		p.Form.Show("confirm")
	}
	data := map[string]any{
		"Instance": inst, "I": inst.Instance, "CanDelete": canDelete, "RolledBack": web.RolledBack(inst.Instance),
		"Tabs": tabsFor(inst, tab), "Tab": tab,
	}
	if web.IsBusy(inst.Status) {
		p.PollURL = "/instances/" + inst.ID + "/status"
		p.PollSig = web.PollSig([]api.Instance{inst.Instance})
	}
	p.Data = data
	return data
}

func (a *App) renderInstance(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	p := a.NewPage(w, r, inst.HeadscaleID, "instances")
	a.markRouteTab(r, inst, a.instancePage(p, inst, "overview", f))
	a.Render(w, r, status, "instance", p)
}

func (a *App) instance(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil {
		a.UpstreamError(w, r, err)
		return
	}
	// 期限切れで削除されたものだけは、削除済みでも本人には理由を見せる。
	if inst.OwnerID != viewer(r).ID || (inst.Status == api.StatusDeleted && !web.ExpiredDeletion(inst.Instance)) {
		a.RenderError(w, r, http.StatusNotFound)
		return
	}
	a.renderInstance(w, r, http.StatusOK, inst, nil)
}

// instanceStatus は詳細の画面の状態の取り直し。削除が終わったもの（期限切れを除く）、他人のもの、見つからないものは一覧へ戻す。
func (a *App) instanceStatus(w http.ResponseWriter, r *http.Request) {
	inst, err := a.Tenant.GetInstance(r.Context(), r.PathValue("id"))
	if err != nil && !api.IsNotFound(err) {
		a.Logger.Warn("instance status", "err", err)
		web.WritePollError(w, err)
		return
	}
	if err != nil || inst.OwnerID != viewer(r).ID || (inst.Status == api.StatusDeleted && !web.ExpiredDeletion(inst.Instance)) {
		web.WritePollRedirect(w, "/instances")
		return
	}
	web.WritePoll(w, []api.Instance{inst.Instance})
}

// restart は Headscale の再起動の確認の画面（GET）と再起動（POST）。先に owned で持ち主を確かめ、他人のもの・
// 見つからないものはここで 404 にする（haas-tenant の restart は呼ばない）。haas-tenant には利用者として送る
// （haas-tenant も持ち主と、前の再起動からの間隔を確かめる）。
func (a *App) restart(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	a.ServeRestart(w, r, web.RestartTarget{
		Inst: inst.Instance, Base: "/instances/" + inst.ID,
		Page: func() *web.Page { return a.NewPage(w, r, inst.HeadscaleID, "instances") },
		Restart: func(ctx context.Context) error {
			_, err := a.Tenant.Restart(ctx, inst.ID, viewer(r).ID, api.RoleUser)
			return err
		},
	})
}

// extend は有効期限を延ばす。延長できる時期かどうかは haas-tenant が決める。
func (a *App) extend(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	got, err := a.Tenant.Extend(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	switch {
	case err == nil:
		var gi *api.Instance
		if got != nil {
			gi = &got.Instance
		}
		a.FlashExtended(w, gi)
	case api.CodeOf(err) == "extend_not_available", api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, api.CodeOf(err), "")
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
		return
	default:
		a.UpstreamError(w, r, err)
		return
	}
	web.Redirect(w, r, "/instances/"+inst.ID)
}

func (a *App) delete(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.owned(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "delete"
	if strings.TrimSpace(f.Get("confirm")) != inst.HeadscaleID {
		f.Fail("confirm", "入力した値が Headscale ID と一致しません")
		a.renderInstance(w, r, http.StatusUnprocessableEntity, inst, f)
		return
	}
	withdraw := inst.Status == api.StatusPending || inst.Status == api.StatusRejected
	_, err := a.Tenant.DeleteInstance(r.Context(), inst.ID, viewer(r).ID, api.RoleUser)
	switch {
	case err == nil:
		if withdraw {
			a.SetFlash(w, "withdrawn", inst.HeadscaleID)
		} else {
			a.SetFlash(w, "deleting", inst.HeadscaleID)
		}
		web.Redirect(w, r, "/instances")
	case api.CodeOf(err) == "invalid_state":
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
	default:
		a.UpstreamError(w, r, err)
	}
}

// availability は申請画面から呼ぶ空き確認。haas-tenant を呼ぶ前に規則を確かめる。
func (a *App) availability(w http.ResponseWriter, r *http.Request) {
	id := haasid.Normalize(r.PathValue("id"))
	resp := map[string]any{"headscale_id": id, "fqdn": id + "." + a.BaseDomain}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if reason := idProblem(id); reason != "" {
		if reason == "empty" {
			reason = haasid.ReasonInvalidFormat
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
		resp["message"] = idMessage(s)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// --- 申請 ---

// newFormFields は申請の画面が項目のそばにエラーを出せる項目。ログインが切れたときに預かるのは headscale_id と note だけ
// （設定ファイルにはクライアントシークレットが入りうるので、Cookie に入れない）。
var newFormFields = []string{"headscale_id", "note"}

func (a *App) newForm(w http.ResponseWriter, r *http.Request) {
	p := a.NewPage(w, r, "Headscale を申請する", "instances")
	if d := a.PopDraft(w, r); d != nil {
		p.Form = web.NewForm(d)
	}
	p.Form.Show(append(newFormFields, "config_yaml")...)
	p.Data = map[string]any{}
	a.Render(w, r, http.StatusOK, "instance_new", p)
}

// importPreview は設定ファイルを取り込んだ結果の表示（申請の画面と設定ファイルのタブで使う）。
type importPreview struct {
	Changes []settingChange
	Ignored []ignoredKey
	// Same は、比べる相手と同じ内容（変わる項目が無い）か。
	Same bool
}

func (a *App) create(w http.ResponseWriter, r *http.Request) {
	f := web.NewForm(r.PostForm).Show(append(newFormFields, "config_yaml")...)
	id := haasid.Normalize(f.Get("headscale_id"))
	f.Values.Set("headscale_id", id)
	// シークレットは取り込まないので、送る前と画面に戻す前に伏せる
	f.Values.Set("config_yaml", maskConfigSecrets(f.Get("config_yaml")))
	data := map[string]any{}
	render := func(status int) {
		p := a.NewPage(w, r, "Headscale を申請する", "instances")
		p.Form, p.Data = f, data
		a.Render(w, r, status, "instance_new", p)
	}

	settings, ok := a.importForApplication(w, r, f, id, data)
	if !ok {
		return
	}
	// 「取り込む内容を確かめる」は下書きを見せるだけで、申請はしない。設定ファイルが空なら、確かめるものが無いので
	// 申請として扱う（ID の欄で Enter を押すと、フォームの最初のボタン（確かめる）が押されたことになるため）。
	if f.Get("action") == "preview" && strings.TrimSpace(f.Get("config_yaml")) != "" {
		status := http.StatusOK
		if !f.OK() {
			status = http.StatusUnprocessableEntity
		}
		render(status)
		return
	}
	if a.submitApplication(w, r, f, id, settings) {
		return
	}
	render(http.StatusUnprocessableEntity)
}

// importForApplication は申請の画面の設定ファイル（任意）を取り込み、下書きの表示を data に入れる。
// 誤りは f に書く。応答を書いたら false（取り込めなかった理由が入力の誤りでないとき）。
func (a *App) importForApplication(w http.ResponseWriter, r *http.Request, f *web.Form, id string, data map[string]any) (haasapi.Doc, bool) {
	yaml := f.Get("config_yaml")
	if strings.TrimSpace(yaml) == "" {
		return nil, true
	}
	res, err := a.Tenant.ImportConfig(r.Context(), yaml, id)
	if err != nil {
		if !applyImportError(f, err) {
			a.UpstreamError(w, r, err)
			return nil, false
		}
		return nil, true
	}
	settings := normalizeImported(res.Settings, id)
	data["Preview"] = previewOf(haasapi.DefaultSettings(id), settings, res.Ignored)
	return settings, true
}

// submitApplication は入力を確かめて申請する。申請できて応答を書いたら true（誤りは f に書いて false）。
func (a *App) submitApplication(w http.ResponseWriter, r *http.Request, f *web.Form, id string, settings haasapi.Doc) bool {
	note := strings.TrimSpace(f.Get("note"))
	if reason := idProblem(id); reason != "" {
		f.Fail("headscale_id", idMessage(reason))
	}
	if utf8.RuneCountInString(note) > 500 {
		f.Fail("note", "500 文字以内にしてください")
	}
	if !f.OK() {
		return false
	}
	v := viewer(r)
	inst, err := a.Tenant.CreateInstance(r.Context(), haasapi.CreateInput{
		OwnerID: v.ID, OwnerEmail: v.Email, OwnerName: v.DisplayName,
		HeadscaleID: id, Note: note, Settings: forCreate(settings),
	})
	if err != nil {
		applyCreateError(f, err)
		return false
	}
	a.SetFlash(w, "requested", inst.HeadscaleID)
	web.Redirect(w, r, "/instances/"+inst.ID)
	return true
}

// forCreate は申請で送る settings。取り込んでいなければ nil（haas-tenant の既定値になる）。
// ベースドメインが空なら送らず、haas-tenant の既定値（<headscale_id>.tailnet.internal）に任せる。
func forCreate(d haasapi.Doc) haasapi.Doc {
	if d == nil {
		return nil
	}
	if dns, ok := d["dns"].(map[string]any); ok {
		if bd, _ := dns["base_domain"].(string); bd == "" {
			c := map[string]any{}
			for k, v := range dns {
				if k != "base_domain" {
					c[k] = v
				}
			}
			d["dns"] = c
		}
	}
	return d
}
