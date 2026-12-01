package haasportal

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// 経路のタブと、経路の承認・取り消し（haas-design.md 6.1）。
// 操作は「この端末のこの経路を承認する／取り消す」という差分で受け、haas-control から今の端末を読み直してから、
// 承認する経路の一覧を作り直して送る（読んで、変えて、書く）。古い画面から送っても、ほかの承認を消さない。

// errRouteUnknown は、送られた経路がその端末の広告にも承認にも無いこと（古い画面か、作った値）。
var errRouteUnknown = errors.New("route is neither advertised nor approved")

// approvedInvalidError は、端末の承認済みの経路に CIDR として読めない値があること。
// その値を黙って除いて送ると承認が消えるので、変えずに止める。
type approvedInvalidError struct{ value string }

func (e *approvedInvalidError) Error() string { return "approved route is not a CIDR: " + e.value }

const (
	routeOpApprove   = "approve"
	routeOpUnapprove = "unapprove"

	// maxApproveNodes は「すべて承認する」で 1 回に処理する端末の数（端末ごとに haas-control を 2 回呼ぶので、
	// haas-control の回数の上限に当たらない数にする）。残りは、もう一度押すと続きを承認する。
	maxApproveNodes = 20
	// maxApproveItems は「すべて承認する」で受け付ける項目の数。
	maxApproveItems = 256
)

func (a *App) routes(w http.ResponseWriter, r *http.Request) {
	if inst, ok := a.tabTarget(w, r); ok {
		a.renderRoutes(w, r, http.StatusOK, inst, nil)
	}
}

func (a *App) renderRoutes(w http.ResponseWriter, r *http.Request, status int, inst *haasapi.Instance, f *web.Form) {
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	if err != nil {
		a.loadFailed(w, r, inst, "routes", "tab_routes", err)
		return
	}
	a.renderTab(w, r, status, inst, "routes", "tab_routes", map[string]any{"Routes": routesOf(nodes, a.now()), nodesKey: nodes}, f)
}

// parseRoutes は送られた経路を CIDR の正しい形にそろえる。読めないもの、ホスト部が 0 でないものがあれば false。
func parseRoutes(vals []string) ([]string, bool) {
	var out []string
	for _, v := range vals {
		p, err := netip.ParsePrefix(strings.TrimSpace(v))
		if err != nil || p != p.Masked() {
			return nil, false
		}
		if s := p.String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, len(out) > 0 && len(out) <= 16
}

// canonApproved は承認済みの経路を CIDR の正しい形にそろえる（重複は除く）。読めない値があればエラー。
func canonApproved(rs []string) ([]string, error) {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		p, err := netip.ParsePrefix(strings.TrimSpace(r))
		if err != nil {
			return nil, &approvedInvalidError{value: r}
		}
		if s := p.Masked().String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

// withExitPairs は、出口ノードの経路があれば、端末にある対の相手を足す（承認も取り消しも 2 つ一緒。
// 片方しか無ければ、あるものだけ）。known はその端末の knownRoutes。
func withExitPairs(routes, known []string) []string {
	out := slices.Clone(routes)
	for _, rt := range routes {
		if p := exitPair(rt); isExit(rt) && slices.Contains(known, p) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// routeChange は 1 台の端末への承認・取り消しの結果（記録とお知らせに使う）。
type routeChange struct {
	Node    string   // 端末の名前
	Routes  []string // 対象にした経路（出口ノードは対を足したあと）
	Changed bool     // 承認の一覧が変わったか（同じなら haas-control に送らない）
}

// Exit は対象が出口ノードの経路だけか。
func (c routeChange) Exit() bool {
	return len(c.Routes) > 0 && !slices.ContainsFunc(c.Routes, func(r string) bool { return !isExit(r) })
}

// planRouteChange は、端末の今の状態に op を当てたあとの承認の一覧を作る（haas-control は呼ばない）。
// routes は parseRoutes を通したもの。端末の広告にも承認にも無い経路があれば errRouteUnknown。
func planRouteChange(n haasapi.Node, op string, routes []string) (routeChange, []string, error) {
	ch := routeChange{Node: n.Name}
	known := knownRoutes(n)
	for _, rt := range routes {
		if !slices.Contains(known, rt) {
			return ch, nil, errRouteUnknown
		}
	}
	ch.Routes = withExitPairs(routes, known)
	approved, err := canonApproved(n.ApprovedRoutes)
	if err != nil {
		return ch, nil, err
	}
	var next []string
	switch op {
	case routeOpApprove:
		next = slices.Clone(approved)
		for _, rt := range ch.Routes {
			// 承認するのは広告している経路だけ（広告していない承認済みの経路は、すでに一覧にある）
			if hasRoute(n.AvailableRoutes, rt) && !slices.Contains(next, rt) {
				next = append(next, rt)
			}
		}
	default:
		// 取り消すものだけを除く。広告していない承認済みの経路も、取り消すまで残す
		next = slices.DeleteFunc(slices.Clone(approved), func(rt string) bool { return slices.Contains(ch.Routes, rt) })
	}
	ch.Changed = !slices.Equal(next, approved)
	return ch, next, nil
}

// changeRoutes は 1 台の端末の承認を読み直してから変える（変わらなければ書かない）。
func (a *App) changeRoutes(ctx context.Context, inst *haasapi.Instance, act haasapi.Actor, nid, op string, routes []string) (routeChange, error) {
	n, err := a.Control.Node(ctx, inst.ID, act, nid)
	if err != nil {
		return routeChange{}, err
	}
	ch, next, err := planRouteChange(*n, op, routes)
	if err != nil || !ch.Changed {
		return ch, err
	}
	a.routeCounts.forget(inst.ID)
	if err := a.Control.SetNodeRoutes(ctx, inst.ID, act, nid, next); err != nil {
		ch.Changed = false
		return ch, err
	}
	return ch, nil
}

// logRouteChange は承認・取り消しを記録する（お知らせの hs_node_routes_* と同じ区別。経路は秘密ではない）。
func (a *App) logRouteChange(r *http.Request, inst *haasapi.Instance, nid, op string, ch routeChange) {
	a.Logger.InfoContext(r.Context(), "hs_node_routes", "instance", inst.ID, "node", nid, "op", op,
		"routes", ch.Routes, "exit", ch.Exit(), "changed", ch.Changed)
}

// routeFlash は承認・取り消しのあとのお知らせ（コードと、添える経路か端末の名前）。変わらなかったときは「すでに」の文にする。
func routeFlash(op string, ch routeChange) (string, string) {
	kind, arg := "routes", ""
	if ch.Exit() {
		kind, arg = "exit", ch.Node
	} else if len(ch.Routes) == 1 {
		arg = ch.Routes[0]
	}
	verb := "approved"
	if op == routeOpUnapprove {
		verb = "unapproved"
	}
	if !ch.Changed {
		verb = "already_" + verb
	}
	return "hs_node_" + kind + "_" + verb, arg
}

// failRoutes は、送られた経路が正しくないとき（400）の文をフォームに書く。
func failRoutes(f *web.Form, err error) {
	f.Code = "route_unknown"
	f.Message = "広告も承認もされていない経路が含まれています。画面を読み直してから、もう一度お試しください"
	if err == nil {
		f.Code, f.Message = "route_invalid", "経路の指定が正しくありません。画面を読み直してから、もう一度お試しください"
	}
}

// routeErrorToForm は承認・取り消しのエラーをフォームに写す。応答を書いたら false（停止中、上流の想定外のエラー）。
func (a *App) routeErrorToForm(w http.ResponseWriter, r *http.Request, inst *haasapi.Instance, f *web.Form, err error) bool {
	var bad *approvedInvalidError
	switch {
	case errors.Is(err, errRouteUnknown):
		failRoutes(f, err)
	case errors.As(err, &bad):
		f.Code = "route_approved_invalid"
		f.Message = "この端末の承認済みの経路に、CIDR の形でない値（" + bad.value + "）があるため、変更しませんでした。運営にお知らせください"
	case api.IsNotFound(err):
		f.Code, f.Message = "not_found", "端末が見つかりませんでした。削除されたかもしれません"
	default:
		return !a.postError(w, r, inst, f, err)
	}
	return true
}

// routeErrorStatus は、routeErrorToForm で写したエラーの画面の状態コード。
func routeErrorStatus(f *web.Form) int {
	switch f.Code {
	case "route_unknown", "route_invalid":
		return http.StatusBadRequest
	case "not_found":
		return http.StatusNotFound
	}
	return formStatus(f)
}

// changeNodeRoutes は 1 台の端末の経路を承認する・取り消す（POST /instances/{id}/nodes/{nid}/routes）。
// 本文は op（approve / unapprove）、route（1 つ以上）、back（routes なら経路のタブへ、ほかは端末の画面へ戻る）。
func (a *App) changeNodeRoutes(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	nid := r.PathValue("nid")
	f := web.NewForm(r.PostForm)
	f.Name = "routes"
	next, again := "/nodes/"+nid, a.renderNode
	if f.Get("back") == "routes" {
		next, again = "/routes", a.renderRoutes
	}
	op := f.Get("op")
	routes, valid := parseRoutes(f.Values["route"])
	if !valid || (op != routeOpApprove && op != routeOpUnapprove) {
		failRoutes(f, nil)
		again(w, r, http.StatusBadRequest, inst, f)
		return
	}
	ch, err := a.changeRoutes(r.Context(), inst, actor(r), nid, op, routes)
	if err == nil {
		a.logRouteChange(r, inst, nid, op, ch)
		code, arg := routeFlash(op, ch)
		a.SetFlash(w, code, arg)
		web.Redirect(w, r, back(inst, next))
		return
	}
	if api.IsNotFound(err) {
		// 端末そのものが無い（消えた、作った ID）
		a.RenderError(w, r, http.StatusNotFound)
		return
	}
	if a.routeErrorToForm(w, r, inst, f, err) {
		again(w, r, routeErrorStatus(f), inst, f)
	}
}

// approveTarget は「すべて承認する」の 1 台分。Items は画面の「N 件」と同じ数え方の件数
// （サブネットは経路ごと、出口ノードは端末ごとに 1 件）。
type approveTarget struct {
	nid, name string
	routes    []string
	items     int
}

// label は進み具合の表示で端末と経路を示す文（office-router の 10.30.0.0/24、lab-exit の出口ノード）。
func (t approveTarget) label() string {
	var parts []string
	exit := false
	for _, rt := range t.routes {
		if isExit(rt) {
			exit = true
		} else {
			parts = append(parts, rt)
		}
	}
	switch {
	case len(parts) == 0:
		return t.name + " の出口ノード"
	case exit:
		parts = append(parts, "出口ノード")
	}
	return t.name + " の " + strings.Join(parts, "、")
}

// parseApproveItems は「すべて承認する」の item（「<端末の ID> <経路>」）を端末ごとにまとめる（送られた順）。
func parseApproveItems(items []string) ([]approveTarget, bool) {
	if len(items) == 0 || len(items) > maxApproveItems {
		return nil, false
	}
	var out []approveTarget
	for _, it := range items {
		nid, rt, _ := strings.Cut(strings.TrimSpace(it), " ")
		routes, valid := parseRoutes([]string{rt})
		if nid == "" || !valid {
			return nil, false
		}
		i := slices.IndexFunc(out, func(t approveTarget) bool { return t.nid == nid })
		if i < 0 {
			out = append(out, approveTarget{nid: nid})
			i = len(out) - 1
		}
		if !slices.Contains(out[i].routes, routes[0]) {
			out[i].routes = append(out[i].routes, routes[0])
		}
	}
	return out, true
}

// checkApproveTargets は、まとめた端末をいまの一覧と照らし合わせる。消えた端末、広告も承認もしていない経路があれば
// errRouteUnknown（何も変えない）。もう承認待ちでない端末は除き、残りに名前と件数を入れて返す。
func checkApproveTargets(targets []approveTarget, nodes []haasapi.Node) ([]approveTarget, error) {
	var out []approveTarget
	for _, t := range targets {
		n := find(nodes, func(n haasapi.Node) bool { return n.ID.String() == t.nid })
		if n == nil {
			return nil, errRouteUnknown
		}
		known := knownRoutes(*n)
		if slices.ContainsFunc(t.routes, func(rt string) bool { return !slices.Contains(known, rt) }) {
			return nil, errRouteUnknown
		}
		t.name = n.Name
		exit := false
		for _, rt := range withExitPairs(t.routes, known) {
			if !hasRoute(n.AvailableRoutes, rt) || hasRoute(n.ApprovedRoutes, rt) {
				continue
			}
			if isExit(rt) {
				exit = true
			} else {
				t.items++
			}
		}
		if exit {
			t.items++
		}
		if t.items > 0 {
			out = append(out, t)
		}
	}
	return out, nil
}

// approveProgress は「すべて承認する」がどこまで済んだかの文（済んだもの、止まったもの、まだのもの）。
func approveProgress(done []approveTarget, stop *approveTarget, rest []approveTarget) []string {
	labels := func(ts []approveTarget, name bool) string {
		s := make([]string, 0, len(ts))
		for _, t := range ts {
			if name {
				s = append(s, t.name)
			} else {
				s = append(s, t.label())
			}
		}
		return strings.Join(s, "、")
	}
	var out []string
	if len(done) > 0 {
		out = append(out, "承認しました："+labels(done, false))
	}
	if stop != nil {
		out = append(out, "承認できませんでした："+stop.label())
	}
	if len(rest) > 0 {
		out = append(out, "まだ承認していません："+labels(rest, true))
	}
	return out
}

func itemsOf(ts []approveTarget) int {
	n := 0
	for _, t := range ts {
		n += t.items
	}
	return n
}

// approveAllRoutes は、画面に出ていた承認待ちをすべて承認する（POST /instances/{id}/routes/approve-all）。
// 送る前にすべてを確かめ（1 つでも正しくなければ何もしないで 400）、端末ごとに読んで、変えて、書く。
// 1 回に処理するのは maxApproveNodes 台まで。途中で止まったときや残りがあるときは、どこまで済んだかを画面に出す。
func (a *App) approveAllRoutes(w http.ResponseWriter, r *http.Request) {
	inst, ok := a.tabTarget(w, r)
	if !ok {
		return
	}
	f := web.NewForm(r.PostForm)
	f.Name = "routes"
	targets, valid := parseApproveItems(f.Values["item"])
	if !valid {
		failRoutes(f, nil)
		a.renderRoutes(w, r, http.StatusBadRequest, inst, f)
		return
	}
	nodes, err := a.Control.Nodes(r.Context(), inst.ID, actor(r))
	if err != nil {
		if !a.postError(w, r, inst, f, err) {
			a.renderRoutes(w, r, formStatus(f), inst, f)
		}
		return
	}
	if targets, err = checkApproveTargets(targets, nodes); err != nil {
		failRoutes(f, err)
		a.renderRoutes(w, r, http.StatusBadRequest, inst, f)
		return
	}
	batch, later := targets, []approveTarget(nil)
	if len(batch) > maxApproveNodes {
		batch, later = targets[:maxApproveNodes], targets[maxApproveNodes:]
	}
	var done []approveTarget
	for i, t := range batch {
		ch, err := a.changeRoutes(r.Context(), inst, actor(r), t.nid, routeOpApprove, t.routes)
		if err == nil {
			a.logRouteChange(r, inst, t.nid, routeOpApprove, ch)
			done = append(done, t)
			continue
		}
		if api.CodeOf(err) == haasapi.CodeNotRunning && len(done) > 0 {
			// 停止中になった。概要へ戻すお知らせに、済んだ件数を添える
			a.SetFlash(w, "hs_node_routes_approve_stopped", strconv.Itoa(itemsOf(done)))
			web.Redirect(w, r, back(inst, ""))
			return
		}
		if !a.routeErrorToForm(w, r, inst, f, err) {
			return
		}
		f.Details = append(approveProgress(done, &batch[i], append(slices.Clone(batch[i+1:]), later...)), f.Details...)
		f.Message = "すべては承認できませんでした。" + f.Message
		a.renderRoutes(w, r, routeErrorStatus(f), inst, f)
		return
	}
	if len(later) > 0 {
		f.Code = "route_batch_limit"
		f.Message = "一度に承認できるのは " + strconv.Itoa(maxApproveNodes) + " 台の端末までです。続きは「すべて承認する」をもう一度押すと承認します"
		f.Details = approveProgress(done, nil, later)
		a.renderRoutes(w, r, http.StatusOK, inst, f)
		return
	}
	a.SetFlash(w, "hs_node_routes_approved_all", strconv.Itoa(itemsOf(done)))
	web.Redirect(w, r, back(inst, "/routes"))
}

// --- 経路のタブの見出しの件数 ---

const (
	// nodesKey は、画面のために読んだ端末の一覧を data に入れるときの名前（タブの件数に使い回す）。
	nodesKey = "AllNodes"
	// routeCountTimeout は、件数のためだけに端末の一覧を読むときの期限（Headscale が遅くても画面を待たせない）。
	routeCountTimeout = 1500 * time.Millisecond
	// routeCountTTL は、件数を覚えておく時間（タブを移るたびに haas-control を呼ばない）。
	routeCountTTL = 5 * time.Second
)

// nodesUnknown は、画面のために端末の一覧を読もうとして失敗したこと（件数のために読み直さない）。
type nodesUnknown struct{}

// routeCountCache はインスタンスごとの承認待ちの件数。持ち主の確認を通ったあとでだけ読み書きする。
type routeCountCache struct {
	mu sync.Mutex
	m  map[string]routeCount
}

type routeCount struct {
	n  int
	at time.Time
}

func (c *routeCountCache) get(id string, now time.Time) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[id]
	if !ok || now.Sub(v.at) >= routeCountTTL || now.Before(v.at) {
		return 0, false
	}
	return v.n, true
}

func (c *routeCountCache) put(id string, n int, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]routeCount{}
	}
	// 古いものを掃除する（インスタンスの数は少ないので、書くたびに回してよい）
	for k, v := range c.m {
		if now.Sub(v.at) >= routeCountTTL {
			delete(c.m, k)
		}
	}
	c.m[id] = routeCount{n: n, at: now}
}

func (c *routeCountCache) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, id)
}

// markRouteTab は、承認待ちがあれば経路のタブの見出しに件数を出す。その画面が端末の一覧を読んでいれば使い回し、
// 読んでいなければ、覚えた件数か、短い期限で読んだ一覧を使う。読めなければ件数を出さない（画面はそのまま出す）。
func (a *App) markRouteTab(r *http.Request, inst *haasapi.Instance, d map[string]any) {
	if inst.Status != api.StatusRunning || d["Unavailable"] == true {
		return
	}
	tabs, _ := d["Tabs"].([]tabLink)
	if len(tabs) == 0 {
		return
	}
	now := a.now()
	var n int
	switch v := d[nodesKey].(type) {
	case []haasapi.Node:
		n = pendingCount(v)
		a.routeCounts.put(inst.ID, n, now)
	case nodesUnknown:
		return
	default:
		c, ok := a.routeCounts.get(inst.ID, now)
		if !ok {
			ctx, cancel := context.WithTimeout(r.Context(), routeCountTimeout)
			defer cancel()
			nodes, err := a.Control.Nodes(ctx, inst.ID, actor(r))
			if err != nil {
				a.Logger.Debug("nodes for the routes tab", "code", api.CodeOf(err))
				return
			}
			c = pendingCount(nodes)
			a.routeCounts.put(inst.ID, c, now)
		}
		n = c
	}
	for i := range tabs {
		if tabs[i].Key == "routes" {
			tabs[i].Count = n
		}
	}
}
