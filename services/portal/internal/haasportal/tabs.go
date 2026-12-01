package haasportal

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// タブの画面の流れ：
//   - どの画面も、先に haas-tenant で自分のインスタンスであることを確かめてから haas-control を呼ぶ（他人のものは 404）
//   - タブは稼働中のときだけ開ける。稼働中でなければ概要へ戻す（POST ならお知らせを出す）
//   - 操作が通ったら、お知らせを出して同じタブへ戻す。入力の誤りは、入力を残したまま同じ画面にエラーを出す（run）
//   - 作ったキーは、作成の応答の画面にだけ出す（お知らせの Cookie にもログにも入れない。読み直すと消える）
//   - 運営用の API キーが無効（operator_key_rejected）なら、タブに「接続を直す」を出す（repair）

// tabTarget は稼働中の自分のインスタンスを取る。
func (a *App) tabTarget(w http.ResponseWriter, r *http.Request) (*haasapi.Instance, bool) {
	inst, ok := a.owned(w, r)
	if !ok {
		return nil, false
	}
	if inst.Status != api.StatusRunning {
		if r.Method == http.MethodPost {
			a.SetFlash(w, "invalid_state", "")
		}
		web.Redirect(w, r, "/instances/"+inst.ID)
		return nil, false
	}
	return inst, true
}

// renderTab はタブの画面を出す。data は画面ごとの値（instancePage の値に足す）。
func (a *App) renderTab(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, tab, name string, data map[string]any, f *web.Form) {
	a.Render(w, r, status, name, a.tabPage(w, r, inst, tab, data, f))
}

func (a *App) tabPage(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, tab string, data map[string]any, f *web.Form) *web.Page {
	p := a.NewPage(w, r, tabLabel(tab)+" · "+inst.HeadscaleID, "instances")
	d := a.instancePage(p, inst, tab, f)
	for k, v := range data {
		d[k] = v
	}
	if f != nil && f.Code == haasapi.CodeOperatorKeyRejected {
		d["OperatorKeyRejected"] = true
	}
	a.markRouteTab(r, inst, d)
	return p
}

func unreachable(code string) bool {
	return code == haasapi.CodeUpstreamUnavailable || code == haasapi.CodeTenantUnavailable || code == api.CodeUnavailable
}

// loadFailed は haas-control から読めなかったときの扱い。届かないとき、運営用のキーが無効なときは、タブの画面に知らせを出す。
func (a *App) loadFailed(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, tab, name string, err error) {
	switch code := api.CodeOf(err); {
	case code == haasapi.CodeNotRunning:
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
	case code == haasapi.CodeOperatorKeyRejected:
		a.Logger.Warn("haas-control: operator key rejected", "path", r.URL.Path)
		a.renderTab(w, r, http.StatusBadGateway, inst, tab, name, map[string]any{"Unavailable": true, "OperatorKeyRejected": true}, nil)
	case unreachable(code):
		a.Logger.Warn("haas-control", "path", r.URL.Path, "err", err)
		a.renderTab(w, r, http.StatusBadGateway, inst, tab, name, map[string]any{"Unavailable": true, "UnavailableText": upstreamReason(err)}, nil)
	default:
		a.UpstreamError(w, r, err)
	}
}

// postError は haas-control の操作のエラー。フォームに写したら false（呼び出し元が画面を出し直す）、応答を書いたら true。
func (a *App) postError(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, f *web.Form, err error) bool {
	switch {
	case errors.Is(err, errConfirm):
		return false
	case api.CodeOf(err) == haasapi.CodeNotRunning:
		a.SetFlash(w, "invalid_state", "")
		web.Redirect(w, r, "/instances/"+inst.ID)
		return true
	case api.IsNotFound(err):
		a.RenderError(w, r, http.StatusNotFound)
		return true
	case applyControlError(f, err):
		if f.Code == haasapi.CodeUpstreamUnavailable || f.Code == haasapi.CodeOperatorKeyRejected {
			a.Logger.Warn("haas-control", "path", r.URL.Path, "code", f.Code)
		}
		return false
	}
	a.UpstreamError(w, r, err)
	return true
}

// formStatus は、出し直す画面の状態コード（つながらなかったときは 502、回数の上限は 429、入力の誤りは 422）。
func formStatus(f *web.Form) int {
	switch f.Code {
	case haasapi.CodeUpstreamUnavailable, haasapi.CodeOperatorKeyRejected:
		return http.StatusBadGateway
	case haasapi.CodeTooManyRequests:
		return http.StatusTooManyRequests
	}
	return http.StatusUnprocessableEntity
}

func back(inst *haasapi.Instance, rest string) string { return "/instances/" + inst.ID + rest }

// action はタブの中の 1 つの操作。check は入力を確かめ（誤りは f に書く）、haas-control を呼ぶ関数を返す。
type action struct {
	form  string // フォームの名前（同じ画面のどのフォームにエラーを出すか）
	check func(f *web.Form) func(inst *haasapi.Instance) error
	flash string
	// next は、通ったあとに移る先（インスタンスの下のパス）。
	next string
	// again は、通らなかったときに出し直す画面。
	again func(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form)
}

// run は操作の共通の流れ（稼働中の自分のインスタンス → 入力の検査 → haas-control → お知らせと移動、または出し直し）。
func (a *App) run(w http.ResponseWriter, r *http.Request, act action) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = act.form
	do := act.check(f)
	if f.OK() {
		err := do(inst)
		if err == nil {
			a.SetFlash(w, act.flash, "")
			web.Redirect(w, r, back(inst, act.next))
			return
		}
		if a.postError(w, r, inst, f, err) {
			return
		}
	}
	act.again(w, r, formStatus(f), inst, f)
}

// find は xs から match に合う最初のものを返す（無ければ nil）。
func find[T any](xs []T, match func(T) bool) *T {
	for i := range xs {
		if match(xs[i]) {
			return &xs[i]
		}
	}
	return nil
}

// findOne は一覧を読んで 1 件を探す（haas-control に 1 件を取る経路が無いもの）。無ければ 404 のエラーを返す。
func findOne[T any](load func() ([]T, error), match func(T) bool) (*T, error) {
	xs, err := load()
	if err != nil {
		return nil, err
	}
	if v := find(xs, match); v != nil {
		return v, nil
	}
	return nil, &api.Error{Status: http.StatusNotFound, Code: "not_found"}
}

// --- ユーザー ---

var userNameRe = regexp.MustCompile(`^[a-z][a-z0-9._@-]{1,62}$`)

const userNameRule = "英小文字で始め、英小文字・数字と . _ @ - で 2〜63 文字にしてください"

// checkUserName は新しいユーザー名を確かめる（誤りは field に書く）。
func checkUserName(f *web.Form, field, emptyMsg string) string {
	name := strings.TrimSpace(f.Get(field))
	f.Values.Set(field, name)
	switch {
	case name == "":
		f.Fail(field, emptyMsg)
	case !userNameRe.MatchString(name):
		f.Fail(field, userNameRule)
	}
	return name
}

func (a *App) userByID(ctx context.Context, inst *haasapi.Instance, act haasapi.Actor, uid string) (*haasapi.User, error) {
	return findOne(func() ([]haasapi.User, error) { return a.Control.Users(ctx, inst.ID, act) },
		func(u haasapi.User) bool { return u.ID.String() == uid })
}

func (a *App) users(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderUsers(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderUsers(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	users, err := a.Control.Users(r.Context(), inst.ID, actor(r))
	if err != nil {
		a.loadFailed(w, r, inst, "users", "tab_users", err)
		return
	}
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	if err != nil {
		a.Logger.Warn("nodes", "err", err) // 端末の数は出せなくても一覧は出す
	}
	if f == nil {
		f = web.NewForm(nil)
	}
	f.Show("name", "display_name", "email")
	data := map[string]any{"Users": userViews(users, nodes), "NodesKnown": err == nil}
	data[nodesKey] = nodes
	if err != nil {
		data[nodesKey] = nodesUnknown{}
	}
	a.renderTab(w, r, status, inst, "users", "tab_users", data, f)
}

func (a *App) createUser(w http.ResponseWriter, r *http.Request) {
	a.run(w, r, action{form: "create", flash: "hs_user_created", next: "/users", again: a.renderUsers,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			name := checkUserName(f, "name", "名前を入力してください")
			display := strings.TrimSpace(f.Get("display_name"))
			email := strings.TrimSpace(f.Get("email"))
			if utf8.RuneCountInString(display) > 100 {
				f.Fail("display_name", "100 文字以内にしてください")
			}
			if email != "" && (len(email) > 254 || !strings.Contains(email, "@")) {
				f.Fail("email", "メールアドレスの形にしてください")
			}
			return func(inst *haasapi.Instance) error {
				_, err := a.Control.CreateUser(r.Context(), inst.ID, actor(r), haasapi.NewUser{Name: name, DisplayName: display, Email: email})
				return err
			}
		}})
}

func (a *App) user(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderUser(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderUser(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	u, err := a.userByID(r.Context(), inst, actor(r), r.PathValue("uid"))
	if err != nil {
		a.loadFailed(w, r, inst, "users", "tab_user", err)
		return
	}
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	if err != nil {
		a.Logger.Warn("nodes", "err", err)
	}
	var mine []haasapi.Node
	for _, n := range nodes {
		if n.UserID() == u.ID {
			mine = append(mine, n)
		}
	}
	if f == nil {
		f = web.NewForm(nil)
	}
	f.Show("new_name", "confirm")
	a.renderTab(w, r, status, inst, "users", "tab_user", map[string]any{
		"User": u, "UserNodes": nodeViews(mine, a.now()), "NodesKnown": err == nil,
	}, f)
}

func (a *App) renameUser(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	a.run(w, r, action{form: "rename", flash: "hs_user_renamed", next: "/users/" + uid, again: a.renderUser,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			name := checkUserName(f, "new_name", "新しい名前を入力してください")
			return func(inst *haasapi.Instance) error {
				return a.Control.RenameUser(r.Context(), inst.ID, actor(r), uid, name)
			}
		}})
}

// deleteUser は、打ち込んだ名前がそのユーザーの名前と一致するときだけ削除する。
func (a *App) deleteUser(w http.ResponseWriter, r *http.Request) {
	a.run(w, r, action{form: "delete", flash: "hs_user_deleted", next: "/users", again: a.renderUser,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			return func(inst *haasapi.Instance) error {
				u, err := a.userByID(r.Context(), inst, actor(r), r.PathValue("uid"))
				if err != nil {
					return err
				}
				if strings.TrimSpace(f.Get("confirm")) != u.Name {
					return confirmMismatch(f, "入力した値がユーザーの名前と一致しません")
				}
				return a.Control.DeleteUser(r.Context(), inst.ID, actor(r), u.ID.String())
			}
		}})
}

// errConfirm は、確認の入力が違うので操作を止めたこと（誤りはフォームに書いてある）。
var errConfirm = errors.New("confirmation mismatch")

// confirmMismatch は、確認の入力が違うことをフォームに書き、操作を止めるエラーを返す。
func confirmMismatch(f *web.Form, msg string) error {
	f.Fail("confirm", msg)
	return errConfirm
}

// --- 端末 ---

var (
	nodeNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	tagRe      = regexp.MustCompile(`^tag:[a-z][a-z0-9-]{0,62}$`)
	authIDRe   = regexp.MustCompile(`^[A-Za-z0-9:_-]{8,128}$`)
)

const (
	nodeNameRule = "小文字の英数字とハイフンで、63 文字までにしてください（先頭と末尾は英数字）"
	tagRule      = "タグは tag: で始め、続きは英小文字で始まる英小文字・数字・ハイフンにしてください（例 tag:server）"
)

// checkTags はタグの欄を確かめて、タグの一覧を返す。
func checkTags(f *web.Form) []string {
	tags := splitWords(f.Get("tags"))
	for _, t := range tags {
		if !tagRe.MatchString(t) {
			f.Fail("tags", tagRule)
		}
	}
	return tags
}

func (a *App) nodes(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderNodes(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderNodes(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	if err == nil {
		var users []haasapi.User
		if users, err = a.Control.Users(r.Context(), inst.ID, actor(r)); err == nil {
			if f == nil {
				f = web.NewForm(nil)
			}
			f.Show("user_id", "auth_id")
			a.renderTab(w, r, status, inst, "nodes", "tab_nodes", map[string]any{"Nodes": nodeViews(nodes, a.now()), "Users": users, nodesKey: nodes}, f)
			return
		}
	}
	a.loadFailed(w, r, inst, "nodes", "tab_nodes", err)
}

// authIDOf は登録の ID を取り出す。端末に表示された URL（…/register/<ID>）をそのまま貼っても受け付ける。
func authIDOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "/register/"); i >= 0 {
		s = s[i+len("/register/"):]
	}
	return strings.Trim(s, "/ ")
}

func (a *App) registerNode(w http.ResponseWriter, r *http.Request) {
	a.run(w, r, action{form: "register", flash: "hs_node_registered", next: "/nodes", again: a.renderNodes,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			uid := strings.TrimSpace(f.Get("user_id"))
			auth := authIDOf(f.Get("auth_id"))
			f.Values.Set("auth_id", auth)
			if uid == "" {
				f.Fail("user_id", "端末を持たせるユーザーを選んでください")
			}
			switch {
			case auth == "":
				f.Fail("auth_id", "登録の ID を入力してください")
			case !authIDRe.MatchString(auth):
				f.Fail("auth_id", "登録の ID の形ではありません。端末に表示された URL の最後の部分を貼り付けてください")
			}
			return func(inst *haasapi.Instance) error {
				_, err := a.Control.RegisterNode(r.Context(), inst.ID, actor(r), uid, auth)
				return err
			}
		}})
}

func (a *App) node(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderNode(w, r, http.StatusOK, inst, nil)
	}
}

// renderNode は端末の詳細を出す。経路の状態（待機など）はほかの端末と比べて決めるので、一覧を読んで探す。
func (a *App) renderNode(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	nid := r.PathValue("nid")
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	var n *haasapi.Node
	if err == nil {
		if n = find(nodes, func(n haasapi.Node) bool { return n.ID.String() == nid }); n == nil {
			err = &api.Error{Status: http.StatusNotFound, Code: "not_found"}
		}
	}
	if err != nil {
		a.loadFailed(w, r, inst, "nodes", "tab_node", err)
		return
	}
	if f == nil {
		f = web.NewForm(nil)
	}
	f.Show("new_name", "tags", "confirm")
	a.renderTab(w, r, status, inst, "nodes", "tab_node", map[string]any{
		"Node": nodeViewOf(*n, a.now()), "Routes": routesOf(nodes, a.now()).forNode(nid), nodesKey: nodes,
	}, f)
}

// nodeAction は端末の 1 つの操作。終わったら端末の画面へ戻る。
func (a *App) nodeAction(w http.ResponseWriter, r *http.Request, form, flash string, check func(f *web.Form, nid string) func(*haasapi.Instance) error) {
	nid := r.PathValue("nid")
	a.run(w, r, action{form: form, flash: flash, next: "/nodes/" + nid, again: a.renderNode,
		check: func(f *web.Form) func(*haasapi.Instance) error { return check(f, nid) }})
}

func (a *App) renameNode(w http.ResponseWriter, r *http.Request) {
	a.nodeAction(w, r, "rename", "hs_node_renamed", func(f *web.Form, nid string) func(*haasapi.Instance) error {
		name := strings.TrimSpace(f.Get("new_name"))
		f.Values.Set("new_name", name)
		switch {
		case name == "":
			f.Fail("new_name", "新しい名前を入力してください")
		case !nodeNameRe.MatchString(name):
			f.Fail("new_name", nodeNameRule)
		}
		return func(inst *haasapi.Instance) error {
			return a.Control.RenameNode(r.Context(), inst.ID, actor(r), nid, name)
		}
	})
}

func (a *App) setNodeTags(w http.ResponseWriter, r *http.Request) {
	a.nodeAction(w, r, "tags", "hs_node_tags", func(f *web.Form, nid string) func(*haasapi.Instance) error {
		tags := checkTags(f)
		return func(inst *haasapi.Instance) error {
			return a.Control.SetNodeTags(r.Context(), inst.ID, actor(r), nid, tags)
		}
	})
}

// expireNode は、打ち込んだ名前がその端末の名前と一致するときだけ失効させる。
func (a *App) expireNode(w http.ResponseWriter, r *http.Request) {
	a.nodeAction(w, r, "expire", "hs_node_expired", func(f *web.Form, nid string) func(*haasapi.Instance) error {
		return func(inst *haasapi.Instance) error {
			n, err := a.Control.Node(r.Context(), inst.ID, actor(r), nid)
			if err != nil {
				return err
			}
			if strings.TrimSpace(f.Get("confirm")) != n.Name {
				return confirmMismatch(f, "入力した値が端末の名前と一致しません")
			}
			return a.Control.ExpireNode(r.Context(), inst.ID, actor(r), nid)
		}
	})
}

// deleteNode は、打ち込んだ名前がその端末の名前と一致するときだけ削除する。
func (a *App) deleteNode(w http.ResponseWriter, r *http.Request) {
	a.run(w, r, action{form: "delete", flash: "hs_node_deleted", next: "/nodes", again: a.renderNode,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			return func(inst *haasapi.Instance) error {
				n, err := a.Control.Node(r.Context(), inst.ID, actor(r), r.PathValue("nid"))
				if err != nil {
					return err
				}
				if strings.TrimSpace(f.Get("confirm")) != n.Name {
					return confirmMismatch(f, "入力した値が端末の名前と一致しません")
				}
				return a.Control.DeleteNode(r.Context(), inst.ID, actor(r), n.ID.String())
			}
		}})
}

// --- 事前認証キーと API キー ---

// createdKey は作ったばかりのキー（作成の応答の画面にだけ出す）。
type createdKey struct {
	Key     string
	Command string
}

// keyTab は事前認証キーと API キーのタブの違い。
type keyTab struct {
	tab, tmpl  string
	expiries   []option
	defaultExp string
	// load は一覧の画面の値（Keys と、事前認証キーなら Users）を読む。
	load func(r *http.Request, inst *haasapi.Instance) (map[string]any, error)
}

func (a *App) preKeyTab() keyTab {
	return keyTab{tab: "keys", tmpl: "tab_keys", expiries: preKeyExpiries, defaultExp: defaultPreKeyExpiry,
		load: func(r *http.Request, inst *haasapi.Instance) (map[string]any, error) {
			keys, err := a.Control.PreAuthKeys(r.Context(), inst.ID, actor(r))
			if err != nil {
				return nil, err
			}
			users, err := a.Control.Users(r.Context(), inst.ID, actor(r))
			if err != nil {
				return nil, err
			}
			return map[string]any{"Keys": preKeyViews(keys, a.now()), "Users": users}, nil
		}}
}

func (a *App) apiKeyTab() keyTab {
	return keyTab{tab: "apikeys", tmpl: "tab_apikeys", expiries: apiKeyExpiries, defaultExp: defaultAPIKeyExpiry,
		load: func(r *http.Request, inst *haasapi.Instance) (map[string]any, error) {
			keys, err := a.Control.APIKeys(r.Context(), inst.ID, actor(r))
			if err != nil {
				return nil, err
			}
			return map[string]any{"Keys": apiKeyViews(keys, a.now())}, nil
		}}
}

// renderKeyTab はキーの一覧の画面を出す。created があれば、一覧が読めなくても作ったキーは必ず出す。
func (a *App) renderKeyTab(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, kt keyTab, f *web.Form, created *createdKey) {
	data, err := kt.load(r, inst)
	if err != nil {
		if created == nil {
			a.loadFailed(w, r, inst, kt.tab, kt.tmpl, err)
			return
		}
		a.Logger.Warn("haas-control: list after create", "path", r.URL.Path, "code", api.CodeOf(err))
		data = map[string]any{"ListFailed": true}
	}
	if f == nil {
		f = web.NewForm(nil)
		f.Values.Set("expiration", kt.defaultExp)
		if users, _ := data["Users"].([]haasapi.User); len(users) == 1 {
			f.Values.Set("user_id", users[0].ID.String())
		}
	}
	f.Show("user_id", "expiration", "tags")
	data["Expiries"], data["Created"] = kt.expiries, created
	p := a.tabPage(w, r, inst, kt.tab, data, f)
	if created != nil {
		// 読み直したときに作成の POST を送り直さず、キーの無い一覧を開くようにする
		p.ReplaceURL = back(inst, "/"+kt.tab)
	}
	a.Render(w, r, status, kt.tmpl, p)
}

func (a *App) keys(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderKeyTab(w, r, http.StatusOK, inst, a.preKeyTab(), nil, nil)
	}
}

func (a *App) apiKeys(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderKeyTab(w, r, http.StatusOK, inst, a.apiKeyTab(), nil, nil)
	}
}

// createKeyIn はキーを作る共通の流れ。make は入力を確かめ、作る関数を返す（作ったキーの本体と使い方の例を返す）。
func (a *App) createKeyIn(w http.ResponseWriter, r *http.Request, kt keyTab,
	make func(f *web.Form, inst *haasapi.Instance) func() (*createdKey, error)) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "create"
	do := make(f, inst)
	if f.OK() {
		created, err := do()
		if err == nil {
			a.renderKeyTab(w, r, http.StatusOK, inst, kt, nil, created)
			return
		}
		if a.postError(w, r, inst, f, err) {
			return
		}
	}
	a.renderKeyTab(w, r, formStatus(f), inst, kt, f, nil)
}

func (a *App) createKey(w http.ResponseWriter, r *http.Request) {
	a.createKeyIn(w, r, a.preKeyTab(), func(f *web.Form, inst *haasapi.Instance) func() (*createdKey, error) {
		uid := strings.TrimSpace(f.Get("user_id"))
		tags := checkTags(f)
		if uid == "" && len(tags) == 0 {
			f.Fail("user_id", "ユーザーを選ぶか、タグを指定してください")
		}
		ttl, ok := pickExpiry(f.Get("expiration"), preKeyExpiries)
		if !ok {
			f.Fail("expiration", "期限を選んでください")
		}
		return func() (*createdKey, error) {
			k, err := a.Control.CreatePreAuthKey(r.Context(), inst.ID, actor(r), haasapi.NewPreAuthKey{
				UserID: uid, Reusable: f.Has("reusable", "on"), Ephemeral: f.Has("ephemeral", "on"),
				Expiration: a.now().Add(ttl), Tags: tags,
			})
			if err != nil {
				return nil, err
			}
			return &createdKey{Key: k.Key, Command: "tailscale up \\\n  --login-server " + inst.URL + " \\\n  --authkey " + k.Key}, nil
		}
	})
}

func (a *App) createAPIKey(w http.ResponseWriter, r *http.Request) {
	a.createKeyIn(w, r, a.apiKeyTab(), func(f *web.Form, inst *haasapi.Instance) func() (*createdKey, error) {
		ttl, ok := pickExpiry(f.Get("expiration"), apiKeyExpiries)
		if !ok {
			f.Fail("expiration", "期限を選んでください")
		}
		return func() (*createdKey, error) {
			k, err := a.Control.CreateAPIKey(r.Context(), inst.ID, actor(r), a.now().Add(ttl))
			if err != nil {
				return nil, err
			}
			return &createdKey{Key: k.Key, Command: `curl -H "Authorization: Bearer ` + k.Key + `" ` + inst.URL + "/api/v1/node"}, nil
		}
	})
}

// findPreKey と findAPIKey は一覧からキーを探す（haas-control に 1 件を取る経路は無い）。一覧に出ないキーは 404。

func (a *App) findPreKey(r *http.Request, inst *haasapi.Instance) (*haasapi.PreAuthKey, error) {
	return findOne(func() ([]haasapi.PreAuthKey, error) { return a.Control.PreAuthKeys(r.Context(), inst.ID, actor(r)) },
		func(k haasapi.PreAuthKey) bool { return k.ID.String() == r.PathValue("kid") })
}

func (a *App) findAPIKey(r *http.Request, inst *haasapi.Instance) (*haasapi.APIKey, error) {
	return findOne(func() ([]haasapi.APIKey, error) { return a.Control.APIKeys(r.Context(), inst.ID, actor(r)) },
		func(k haasapi.APIKey) bool { return k.Prefix == r.PathValue("prefix") })
}

func (a *App) key(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderKey(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderKey(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	k, err := a.findPreKey(r, inst)
	if err != nil {
		a.loadFailed(w, r, inst, "keys", "tab_key", err)
		return
	}
	a.renderTab(w, r, status, inst, "keys", "tab_key", map[string]any{"Key": preKeyViews([]haasapi.PreAuthKey{*k}, a.now())[0]}, f)
}

func (a *App) apiKey(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderAPIKey(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderAPIKey(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	k, err := a.findAPIKey(r, inst)
	if err != nil {
		a.loadFailed(w, r, inst, "apikeys", "tab_apikey", err)
		return
	}
	a.renderTab(w, r, status, inst, "apikeys", "tab_apikey", map[string]any{"Key": apiKeyViews([]haasapi.APIKey{*k}, a.now())[0]}, f)
}

// 事前認証キーと API キーの失効と削除。どれも、打ち込んだ値（キーの ID、API キーの接頭辞）が一致するときだけ行う。

// keyConfirmed は確認の入力が want（キーの ID か API キーの接頭辞。what はその名前）と一致するかを確かめる。違えばフォームに書いて止める。
func keyConfirmed(f *web.Form, want, what string) error {
	if strings.TrimSpace(f.Get("confirm")) != want {
		return confirmMismatch(f, "入力した値が"+what+"と一致しません")
	}
	return nil
}

func (a *App) preKeyAction(w http.ResponseWriter, r *http.Request, form, flash string,
	call func(ctx context.Context, id string, act haasapi.Actor, kid string) error) {
	kid := r.PathValue("kid")
	a.run(w, r, action{form: form, flash: flash, next: "/keys", again: a.renderKey,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			return func(inst *haasapi.Instance) error {
				if err := keyConfirmed(f, kid, "キーの ID "); err != nil {
					return err
				}
				return call(r.Context(), inst.ID, actor(r), kid)
			}
		}})
}

func (a *App) expireKey(w http.ResponseWriter, r *http.Request) {
	a.preKeyAction(w, r, "expire", "hs_key_expired", a.Control.ExpirePreAuthKey)
}

func (a *App) deleteKey(w http.ResponseWriter, r *http.Request) {
	a.preKeyAction(w, r, "delete", "hs_key_deleted", a.Control.DeletePreAuthKey)
}

// apiKeyAction は API キーの失効と削除。一覧に出ないキー（運営用のキーなど）は、haas-control に送らずに 404 にする。
func (a *App) apiKeyAction(w http.ResponseWriter, r *http.Request, form, flash string,
	call func(ctx context.Context, id string, act haasapi.Actor, prefix string) error) {
	prefix := r.PathValue("prefix")
	a.run(w, r, action{form: form, flash: flash, next: "/apikeys", again: a.renderAPIKey,
		check: func(f *web.Form) func(*haasapi.Instance) error {
			return func(inst *haasapi.Instance) error {
				if _, err := a.findAPIKey(r, inst); err != nil {
					return err
				}
				if err := keyConfirmed(f, prefix, " API キーの接頭辞"); err != nil {
					return err
				}
				return call(r.Context(), inst.ID, actor(r), prefix)
			}
		}})
}

func (a *App) expireAPIKey(w http.ResponseWriter, r *http.Request) {
	a.apiKeyAction(w, r, "expire", "hs_apikey_expired", a.Control.ExpireAPIKey)
}

func (a *App) deleteAPIKey(w http.ResponseWriter, r *http.Request) {
	a.apiKeyAction(w, r, "delete", "hs_apikey_deleted", a.Control.DeleteAPIKey)
}
