package haasportal_test

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
)

// nodeID は見本の office-vpn の端末の ID を名前から引く。
func nodeID(t *testing.T, e env, name string) string {
	t.Helper()
	var id string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for _, n := range hs.Nodes {
			if n.Name == name {
				id = n.ID
			}
		}
	})
	if id == "" {
		t.Fatalf("no node %s", name)
	}
	return id
}

func approvedOf(e env, id string) []string {
	var out []string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for _, n := range hs.Nodes {
			if n.ID == id {
				out = slices.Clone(n.ApprovedRoutes)
			}
		}
	})
	return out
}

// row は表の 1 行（data-node と、あれば data-route で探す）の HTML を返す。
func row(t *testing.T, body, node, route string) string {
	t.Helper()
	pat := `(?s)<tr data-node="` + regexp.QuoteMeta(node) + `"[^>]*>.*?</tr>`
	if route != "" {
		pat = `(?s)<tr data-route="` + regexp.QuoteMeta(route) + `" data-node="` + regexp.QuoteMeta(node) + `"[^>]*>.*?</tr>`
	}
	m := regexp.MustCompile(pat).FindString(body)
	if m == "" {
		t.Fatalf("no row %s %s", node, route)
	}
	return m
}

func routeCalls(e env) []map[string]any {
	var out []map[string]any
	for _, c := range e.h.CallsTo("/routes") {
		if c.Method == http.MethodPost {
			out = append(out, c.Body)
		}
	}
	return out
}

// 経路のタブは、承認待ち、サブネットルーター（経路ごと）、出口ノード（端末ごと）を状態つきで出す。
func TestRoutesTabStates(t *testing.T) {
	e := loggedIn(t)
	b := e.c.Get(inst(office, "/routes")).Expect(t, 200).Body
	for _, c := range []struct{ node, route, state, extra string }{
		{"office-router", "10.20.0.0/24", "active", "取り消す"},
		{"office-router-2", "10.20.0.0/24", "standby", "office-router が中継しています"},
		{"office-router", "10.30.0.0/24", "pending", "承認する"},
		{"home-gw", "192.168.10.0/24", "active", ""},
		{"home-gw", "192.168.20.0/24", "unadvertised", "承認済み（端末が広告していない）"},
		{"old-gw", "10.40.0.0/24", "offline", "led-bad"},
	} {
		rw := row(t, b, c.node, c.route)
		if !strings.Contains(rw, `data-state="`+c.state+`"`) || !strings.Contains(rw, c.extra) {
			t.Errorf("%s %s: %s", c.node, c.route, rw)
		}
	}
	// 出口ノードは 1 行で、0.0.0.0/0 と ::/0 を一緒に送る
	exits := regexp.MustCompile(`(?s)data-testid="route-exits".*?</table>`).FindString(b)
	for node, state := range map[string]string{"home-gw": "active", "lab-exit": "pending"} {
		rw := row(t, exits, node, "")
		if !strings.Contains(rw, `data-state="`+state+`"`) || !strings.Contains(rw, `name="route" value="0.0.0.0/0"`) || !strings.Contains(rw, `name="route" value="::/0"`) {
			t.Errorf("exit %s: %s", node, rw)
		}
	}
	// 承認待ちは 2 件（サブネット 1、出口ノード 1）。タブの見出しにも件数を出す
	pend := regexp.MustCompile(`(?s)data-testid="routes-pending".*?</section>`).FindString(b)
	if strings.Count(pend, `name="item"`) != 2 || !strings.Contains(pend, `value="`+nodeID(t, e, "office-router")+` 10.30.0.0/24"`) {
		t.Errorf("pending: %s", pend)
	}
	for _, p := range []string{"", "/users", "/nodes", "/routes", "/keys", "/acl"} {
		e.c.Get(inst(office, p)).Expect(t, 200).Contains(t, `data-testid="tab-count"`, `title="承認待ち 2 件"`)
	}
	// 承認待ちが無ければ件数を出さない。経路が無ければ、つなぎ方を開いた形で出す
	hr := e.c.Get(inst(home, "/routes")).Expect(t, 200)
	hr.Contains(t, `data-testid="routes-empty"`, `data-testid="route-howto" open`)
	hr.NotContains(t, `data-testid="tab-count"`, `data-testid="routes-pending"`)
	// 端末の一覧の印と、端末の詳細
	nodes := e.c.Get(inst(office, "/nodes")).Expect(t, 200).Body
	if rw := row(t, nodes, "home-gw", ""); !strings.Contains(rw, "サブネット") || !strings.Contains(rw, "出口ノード") || strings.Contains(rw, "承認待ち") ||
		!strings.Contains(rw, `href="/instances/`+office+`/routes"`) {
		t.Errorf("marks home-gw: %s", rw)
	}
	if rw := row(t, nodes, "lab-exit", ""); !strings.Contains(rw, "承認待ち 1") || strings.Contains(rw, ">出口ノード<") {
		t.Errorf("marks lab-exit: %s", rw)
	}
	np := e.c.Get(inst(office, "/nodes/"+nodeID(t, e, "office-router-2"))).Expect(t, 200)
	np.Contains(t, `data-testid="node-routes"`, `data-state="standby"`, `name="back" value="node"`, "出口ノードとしては広告していません")
}

// 承認と取り消しは、読み直してから差分だけを当てる。古い画面から送っても、ほかの承認は消えない。
func TestRouteChangeReadModifyWrite(t *testing.T) {
	e := loggedIn(t)
	router := nodeID(t, e, "office-router")
	tok := e.c.CSRF(inst(office, "/routes"))
	// 画面を開いたあとに、ほかの人が別の経路を承認した（広告していない経路も、取り消すまで残す）
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for _, n := range hs.Nodes {
			if n.ID == router {
				n.ApprovedRoutes = append(n.ApprovedRoutes, "172.31.0.0/16")
			}
		}
	})
	r := e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}, "back": {"routes"}}).
		Expect(t, http.StatusSeeOther)
	if r.Location != inst(office, "/routes") {
		t.Errorf("location %q", r.Location)
	}
	e.c.Get(r.Location).Contains(t, `data-flash="hs_node_routes_approved"`, "10.30.0.0/24 を承認しました")
	if got := strings.Join(approvedOf(e, router), ","); got != "10.20.0.0/24,172.31.0.0/16,10.30.0.0/24" {
		t.Errorf("approved: %s", got)
	}
	// 取り消しも、ほかを残す。戻る先の指定が無ければ端末の画面へ
	r = e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"10.20.0.0/24"}}).Expect(t, http.StatusSeeOther)
	if r.Location != inst(office, "/nodes/"+router) {
		t.Errorf("location %q", r.Location)
	}
	e.c.Get(r.Location).Contains(t, "10.20.0.0/24 の承認を取り消しました")
	if got := strings.Join(approvedOf(e, router), ","); got != "172.31.0.0/16,10.30.0.0/24" {
		t.Errorf("approved after unapprove: %s", got)
	}
	// 広告していない承認済みの経路は、取り消せる
	e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"172.31.0.0/16"}}).Expect(t, http.StatusSeeOther)
	if got := strings.Join(approvedOf(e, router), ","); got != "10.30.0.0/24" {
		t.Errorf("approved after unapprove unadvertised: %s", got)
	}
	// 同じ操作をもう一度送っても（承認済みをまた承認）、haas-control には書かない
	before := len(routeCalls(e))
	e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}}).Expect(t, http.StatusSeeOther)
	if len(routeCalls(e)) != before {
		t.Error("wrote an unchanged list")
	}
	// 記録に、承認・取り消しの別と経路が残る
	logs := e.logs.String()
	for _, w := range []string{`"msg":"hs_node_routes"`, `"op":"approve","routes":["10.30.0.0/24"]`, `"op":"unapprove","routes":["10.20.0.0/24"]`} {
		if !strings.Contains(logs, w) {
			t.Errorf("logs lack %s", w)
		}
	}
}

// 出口ノードは、片方を送っても対の両方を承認・取り消しする。
func TestExitNodeIsApprovedAsPair(t *testing.T) {
	e := loggedIn(t)
	labExit, homeGW := nodeID(t, e, "lab-exit"), nodeID(t, e, "home-gw")
	tok := e.c.CSRF(inst(office, "/routes"))
	r := e.c.Post(inst(office, "/nodes/"+labExit+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"0.0.0.0/0"}, "back": {"routes"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, `data-flash="hs_node_exit_approved"`, "lab-exit を出口ノードとして承認しました")
	calls := routeCalls(e)
	if b := calls[len(calls)-1]["routes"].([]any); len(b) != 2 || b[0] != "0.0.0.0/0" || b[1] != "::/0" {
		t.Errorf("exit approve body: %v", b)
	}
	e.c.Post(inst(office, "/nodes/"+homeGW+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"::/0"}}).Expect(t, http.StatusSeeOther)
	if got := strings.Join(approvedOf(e, homeGW), ","); got != "192.168.10.0/24,192.168.20.0/24" {
		t.Errorf("home-gw after exit unapprove: %s", got)
	}
	e.c.Get(inst(office, "/nodes/"+homeGW)).Contains(t, "home-gw の出口ノードの承認を取り消しました")
}

// 端末の広告にも承認にも無い経路、形の正しくない経路、知らない操作は 400 で、haas-control に書かない。
func TestRouteChangeRejectsUnknownRoutes(t *testing.T) {
	e := loggedIn(t)
	router := nodeID(t, e, "office-router")
	tok := e.c.CSRF(inst(office, "/routes"))
	p := inst(office, "/nodes/"+router+"/routes")
	for _, c := range []struct {
		v    url.Values
		code string
	}{
		{url.Values{"op": {"approve"}, "route": {"10.99.0.0/24"}, "back": {"routes"}}, "route_unknown"},
		{url.Values{"op": {"approve"}, "route": {"0.0.0.0/0"}}, "route_unknown"}, // ほかの端末の出口ノードの経路
		{url.Values{"op": {"approve"}, "route": {"10.30.0.1/24"}}, "route_invalid"},
		{url.Values{"op": {"approve"}}, "route_invalid"},
		{url.Values{"op": {"replace"}, "route": {"10.30.0.0/24"}}, "route_invalid"},
	} {
		c.v.Set("csrf", tok)
		e.c.Post(p, c.v).Expect(t, http.StatusBadRequest).Contains(t, `data-code="`+c.code+`"`, "画面を読み直して", `data-testid="tabs"`)
	}
	if n := len(routeCalls(e)); n != 0 {
		t.Errorf("haas-control written %d times", n)
	}
	// 戻る先が経路のタブなら、経路のタブにエラーを出す
	e.c.Post(p, url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.99.0.0/24"}, "back": {"routes"}}).
		Expect(t, http.StatusBadRequest).Contains(t, `data-testid="routes-subnets-panel"`)
	// 無い端末は 404
	e.c.Post(inst(office, "/nodes/999/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}}).Expect(t, http.StatusNotFound)
}

// haas-control のエラーは、ほかの操作と同じくフォームの上に出す。
func TestRouteChangeControlErrors(t *testing.T) {
	e := loggedIn(t)
	router := nodeID(t, e, "office-router")
	tok := e.c.CSRF(inst(office, "/routes"))
	p := inst(office, "/nodes/"+router+"/routes")
	v := url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}, "back": {"routes"}}
	e.h.Mu(func() {
		e.h.FailNext["POST /v1/instances/:id/hs/nodes/:node/routes"] = fakeupstream.FakeError{Status: 422, Code: "upstream_rejected"}
	})
	e.c.Post(p, v).Expect(t, http.StatusUnprocessableEntity).Contains(t, `data-code="upstream_rejected"`, "Headscale がこの操作を受け付けませんでした")
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/nodes/:node"] = fakeupstream.FakeError{Status: 502, Code: "upstream_unavailable"}
	})
	e.c.Post(p, v).Expect(t, http.StatusBadGateway).Contains(t, `data-code="upstream_unavailable"`)
	if got := strings.Join(approvedOf(e, router), ","); got != "10.20.0.0/24" {
		t.Errorf("approved: %s", got)
	}
	// 変更中なら操作せずに概要へ戻す
	e.h.Mu(func() { e.h.Instances[office].Status = "updating" })
	r := e.c.Post(p, v).Expect(t, http.StatusSeeOther)
	if r.Location != inst(office, "") {
		t.Errorf("location %q", r.Location)
	}
	e.c.Get(inst(office, "/routes")).Expect(t, http.StatusSeeOther)
}

// 「すべて承認する」は、画面に出ていた承認待ちを端末ごとに順に承認する。
func TestApproveAllRoutes(t *testing.T) {
	e := loggedIn(t)
	router, labExit := nodeID(t, e, "office-router"), nodeID(t, e, "lab-exit")
	page := inst(office, "/routes")
	tok := e.c.CSRF(page)
	b := e.c.Get(page).Body
	var items []string
	for _, m := range regexp.MustCompile(`name="item" value="([^"]+)"`).FindAllStringSubmatch(b, -1) {
		items = append(items, m[1])
	}
	r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": items}).Expect(t, http.StatusSeeOther)
	after := e.c.Get(r.Location).Expect(t, 200)
	after.Contains(t, "承認待ちを 2 件承認しました")
	after.NotContains(t, `data-testid="routes-pending"`, `data-testid="tab-count"`)
	if got := strings.Join(approvedOf(e, router), ","); got != "10.20.0.0/24,10.30.0.0/24" {
		t.Errorf("router: %s", got)
	}
	if got := strings.Join(approvedOf(e, labExit), ","); got != "0.0.0.0/0,::/0" {
		t.Errorf("lab-exit: %s", got)
	}
}

func TestApproveAllRoutesStopsAndTellsProgress(t *testing.T) {
	e := loggedIn(t)
	router, labExit, homeGW := nodeID(t, e, "office-router"), nodeID(t, e, "lab-exit"), nodeID(t, e, "home-gw")
	page := inst(office, "/routes")
	tok := e.c.CSRF(page)
	// 1 つでも端末に無い経路があれば、何も変えずに 400
	e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": {router + " 10.30.0.0/24", labExit + " 10.99.0.0/24"}}).
		Expect(t, http.StatusBadRequest).Contains(t, `data-code="route_unknown"`)
	e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": {"bogus"}}).Expect(t, http.StatusBadRequest).Contains(t, `data-code="route_invalid"`)
	e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}}).Expect(t, http.StatusBadRequest)
	if n := len(routeCalls(e)); n != 0 {
		t.Errorf("written %d times", n)
	}
	// 1 台目（office-router）は書く、2 台目（lab-exit）で Headscale が断る、3 台目（home-gw）は手を付けない
	e.h.Mu(func() {
		e.h.FailNext["POST /v1/instances/:id/hs/nodes/:node/routes"] = fakeupstream.FakeError{Status: 422, Code: "upstream_rejected", Skip: 1}
	})
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for _, n := range hs.Nodes {
			if n.ID == homeGW {
				n.AvailableRoutes = append(n.AvailableRoutes, "192.168.30.0/24")
			}
		}
	})
	r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": {router + " 10.30.0.0/24", labExit + " 0.0.0.0/0", homeGW + " 192.168.30.0/24"}}).
		Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, `data-code="upstream_rejected"`, "すべては承認できませんでした。",
		"承認しました：office-router の 10.30.0.0/24", "承認できませんでした：lab-exit の出口ノード", "まだ承認していません：home-gw")
	if got := strings.Join(approvedOf(e, router), ","); got != "10.20.0.0/24,10.30.0.0/24" {
		t.Errorf("router: %s", got)
	}
	if got := approvedOf(e, labExit); len(got) != 0 {
		t.Errorf("lab-exit: %v", got)
	}
	if slices.Contains(approvedOf(e, homeGW), "192.168.30.0/24") {
		t.Error("home-gw was approved after the failure")
	}
}

// 権限と CSRF：ほかの人のインスタンスは 404、CSRF の無い POST は 403 で、どちらも haas-control を呼ばない。
func TestRoutesPermissionAndCSRF(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF(inst(home, "/routes"))
	e.c.Get(inst(others, "/routes")).Expect(t, http.StatusNotFound)
	e.c.Post(inst(others, "/routes/approve-all"), url.Values{"csrf": {tok}, "item": {"1 10.0.0.0/24"}}).Expect(t, http.StatusNotFound)
	e.c.Post(inst(others, "/nodes/1/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.0.0.0/24"}}).Expect(t, http.StatusNotFound)
	before := len(e.h.CallsTo("/hs/"))
	router := nodeID(t, e, "office-router")
	for _, v := range []url.Values{{"op": {"approve"}, "route": {"10.30.0.0/24"}}, {"csrf": {"forged"}, "op": {"approve"}, "route": {"10.30.0.0/24"}}} {
		e.c.Post(inst(office, "/nodes/"+router+"/routes"), v).Expect(t, http.StatusForbidden)
		e.c.Post(inst(office, "/routes/approve-all"), url.Values{"csrf": v["csrf"], "item": {router + " 10.30.0.0/24"}}).Expect(t, http.StatusForbidden)
	}
	if n := len(e.h.CallsTo("/hs/")); n != before {
		t.Errorf("haas-control called %d times", n-before)
	}
	for _, c := range e.h.CallsTo(others) {
		if strings.Contains(c.Path, "/hs/") {
			t.Errorf("haas-control was asked about others: %s", c)
		}
	}
}

// nodeListCalls は端末の一覧（GET …/hs/nodes）を haas-control に問い合わせた回数。
func nodeListCalls(e env) int {
	n := 0
	for _, c := range e.h.CallsTo("/hs/nodes") {
		if c.Method == http.MethodGet && strings.HasSuffix(c.Path, "/hs/nodes") {
			n++
		}
	}
	return n
}

func setNode(e env, id string, mod func(n *fakeupstream.HSNode)) {
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for _, n := range hs.Nodes {
			if n.ID == id {
				mod(n)
			}
		}
	})
}

// タブの見出しの件数のために、Headscale の遅さや失敗で画面を待たせない。件数は数秒覚え、承認・取り消しで捨てる。
func TestRouteTabCountDoesNotBlockPages(t *testing.T) {
	e := loggedIn(t)
	// 遅いとき：短い期限で諦め、件数を出さずに画面を出す
	e.h.Mu(func() { e.h.Delay = map[string]time.Duration{"GET /v1/instances/:id/hs/nodes": 4 * time.Second} })
	for _, p := range []string{"", "/keys"} {
		start := time.Now()
		r := e.c.Get(inst(office, p)).Expect(t, 200)
		r.NotContains(t, `data-testid="tab-count"`)
		r.Contains(t, `data-tab="routes"`)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s took %s", p, d)
		}
	}
	e.h.Mu(func() { e.h.Delay = nil })
	// 失敗したとき：件数を出さないだけ（失敗は覚えない）
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/nodes"] = fakeupstream.FakeError{Status: 502, Code: "upstream_unavailable"}
	})
	e.c.Get(inst(office, "/acl")).Expect(t, 200).NotContains(t, `data-testid="tab-count"`)
	// 成功したら覚えて、続けて開いたタブでは問い合わせない
	before := nodeListCalls(e)
	e.c.Get(inst(office, "")).Expect(t, 200).Contains(t, `title="承認待ち 2 件"`)
	e.c.Get(inst(office, "/keys")).Expect(t, 200).Contains(t, `title="承認待ち 2 件"`)
	e.c.Get(inst(office, "/dns")).Expect(t, 200).Contains(t, `title="承認待ち 2 件"`)
	if n := nodeListCalls(e) - before; n != 1 {
		t.Errorf("node list read %d times for 3 pages", n)
	}
	// もともと一覧を読む画面は、その結果を使い回す（1 画面で 1 回）
	before = nodeListCalls(e)
	e.c.Get(inst(office, "/nodes")).Expect(t, 200)
	e.c.Get(inst(office, "/routes")).Expect(t, 200)
	if n := nodeListCalls(e) - before; n != 2 {
		t.Errorf("node list read %d times for 2 pages", n)
	}
	// 承認したら覚えた件数を捨てる
	tok := e.c.CSRF(inst(office, "/keys"))
	e.c.Post(inst(office, "/nodes/"+nodeID(t, e, "office-router")+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(inst(office, "/keys")).Expect(t, 200).Contains(t, `title="承認待ち 1 件"`)
	// 他人のインスタンスの件数は、覚えたものも含めて出ない（持ち主の確認で先に 404）
	e.c.Get(inst(others, "/keys")).Expect(t, http.StatusNotFound).NotContains(t, `data-testid="tab-count"`)
}

// 変えるものが無かったときは「すでに」と知らせ、haas-control に書かない。
func TestRouteChangeUnchangedSaysAlready(t *testing.T) {
	e := loggedIn(t)
	router, homeGW := nodeID(t, e, "office-router"), nodeID(t, e, "home-gw")
	tok := e.c.CSRF(inst(office, "/routes"))
	for _, c := range []struct {
		nid, op, route, code, text string
	}{
		{router, "approve", "10.20.0.0/24", "hs_node_routes_already_approved", "10.20.0.0/24 はすでに承認されています"},
		{router, "unapprove", "10.30.0.0/24", "hs_node_routes_already_unapproved", "10.30.0.0/24 の承認はすでに取り消されています"},
		{homeGW, "approve", "0.0.0.0/0", "hs_node_exit_already_approved", "home-gw はすでに出口ノードとして承認されています"},
	} {
		r := e.c.Post(inst(office, "/nodes/"+c.nid+"/routes"), url.Values{"csrf": {tok}, "op": {c.op}, "route": {c.route}}).Expect(t, http.StatusSeeOther)
		e.c.Get(r.Location).Contains(t, `data-flash="`+c.code+`"`, c.text)
	}
	if n := len(routeCalls(e)); n != 0 {
		t.Errorf("written %d times", n)
	}
	// 出口ノードの承認を 2 回取り消すと、2 回目は「すでに」
	for range 2 {
		e.c.Post(inst(office, "/nodes/"+homeGW+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"0.0.0.0/0"}}).Expect(t, http.StatusSeeOther)
	}
	e.c.Get(inst(office, "/nodes/"+homeGW)).Contains(t, "home-gw の出口ノードの承認はすでに取り消されています")
}

// IPv6 の経路も同じように承認・取り消しでき、承認済みの一覧は正しい形にそろえて送る。
func TestRouteChangeIPv6AndCanonicalList(t *testing.T) {
	e := loggedIn(t)
	homeGW, router := nodeID(t, e, "home-gw"), nodeID(t, e, "office-router")
	setNode(e, homeGW, func(n *fakeupstream.HSNode) { n.AvailableRoutes = append(n.AvailableRoutes, "fd00:10::/64") })
	tok := e.c.CSRF(inst(office, "/routes"))
	b := e.c.Get(inst(office, "/routes")).Body
	if rw := row(t, b, "home-gw", "fd00:10::/64"); !strings.Contains(rw, `data-state="pending"`) {
		t.Errorf("ipv6 row: %s", rw)
	}
	r := e.c.Post(inst(office, "/nodes/"+homeGW+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"FD00:10::/64"}, "back": {"routes"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "fd00:10::/64 を承認しました")
	if !slices.Contains(approvedOf(e, homeGW), "fd00:10::/64") {
		t.Errorf("approved: %v", approvedOf(e, homeGW))
	}
	e.c.Post(inst(office, "/nodes/"+homeGW+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"fd00:10::/64"}}).Expect(t, http.StatusSeeOther)
	if got := strings.Join(approvedOf(e, homeGW), ","); got != "0.0.0.0/0,::/0,192.168.10.0/24,192.168.20.0/24" {
		t.Errorf("after unapprove: %s", got)
	}
	// ホスト部のある書き方は、そろえてから送る
	setNode(e, router, func(n *fakeupstream.HSNode) { n.ApprovedRoutes = []string{"10.20.0.1/24"} })
	e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}}).Expect(t, http.StatusSeeOther)
	calls := routeCalls(e)
	if b := calls[len(calls)-1]["routes"].([]any); len(b) != 2 || b[0] != "10.20.0.0/24" || b[1] != "10.30.0.0/24" {
		t.Errorf("canonical body: %v", b)
	}
	// 読めない値が混ざっていたら、除いて送らずに止める
	before := len(routeCalls(e))
	setNode(e, router, func(n *fakeupstream.HSNode) { n.ApprovedRoutes = []string{"10.20.0.0/24", "bogus"} })
	e.c.Post(inst(office, "/nodes/"+router+"/routes"), url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {"10.20.0.0/24"}, "back": {"routes"}}).
		Expect(t, http.StatusUnprocessableEntity).Contains(t, `data-code="route_approved_invalid"`, "（bogus）")
	if len(routeCalls(e)) != before {
		t.Error("wrote a list with an unreadable route dropped")
	}
	e.c.Get(inst(office, "/routes")).Expect(t, 200)
}

// 「すべて承認する」の件数は、画面の「N 件」と同じ数え方（サブネットは経路ごと、出口ノードは端末ごと）。
func TestApproveAllCountsLikeTheScreen(t *testing.T) {
	e := loggedIn(t)
	setNode(e, nodeID(t, e, "office-router"), func(n *fakeupstream.HSNode) { n.AvailableRoutes = append(n.AvailableRoutes, "10.31.0.0/24") })
	page := inst(office, "/routes")
	tok := e.c.CSRF(page)
	b := e.c.Get(page).Expect(t, 200)
	b.Contains(t, `title="承認待ち 3 件"`, `3 件</span>`)
	r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": pendingItems(b.Body)}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "承認待ちを 3 件承認しました")
}

func pendingItems(body string) []string {
	var items []string
	for _, m := range regexp.MustCompile(`name="item" value="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		items = append(items, m[1])
	}
	return items
}

// 1 回に処理するのは 20 台まで。残りは「まだ承認していません」に回し、もう一度押すと続きを承認する。
// 途中で 429 や 404、停止中が返ったときも、済んだところを伝える。
func TestApproveAllBatchesAndStops(t *testing.T) {
	e := loggedIn(t)
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		for i := range 21 {
			hs.AddNode(fakeupstream.HSNode{Name: fmt.Sprintf("edge-%02d", i), Online: true, AvailableRoutes: []string{fmt.Sprintf("10.100.%d.0/24", i)}})
		}
	})
	page := inst(office, "/routes")
	tok := e.c.CSRF(page)
	items := pendingItems(e.c.Get(page).Body)
	if len(items) != 23 {
		t.Fatalf("items: %d", len(items))
	}
	r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": items}).Expect(t, http.StatusOK)
	r.Contains(t, `data-code="route_batch_limit"`, "20 台の端末まで", "まだ承認していません：edge-20、lab-exit、office-router")
	if n := len(routeCalls(e)); n != 20 {
		t.Errorf("written %d times", n)
	}
	// もう一度押すと続き（画面に残った 3 件）を承認する
	items = pendingItems(r.Body)
	if len(items) != 3 {
		t.Fatalf("left: %v", items)
	}
	r = e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": items}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "承認待ちを 3 件承認しました")
}

func TestApproveAllProgressOnErrors(t *testing.T) {
	for _, c := range []struct {
		name, route string
		fail        fakeupstream.FakeError
		status      int
		wants       []string
	}{
		{"429", "POST /v1/instances/:id/hs/nodes/:node/routes", fakeupstream.FakeError{Status: 429, Code: "too_many_requests", Skip: 1}, http.StatusTooManyRequests,
			[]string{`data-code="too_many_requests"`, "承認しました：lab-exit の出口ノード", "承認できませんでした：office-router の 10.30.0.0/24", "まだ承認していません：edge-00"}},
		{"404", "GET /v1/instances/:id/hs/nodes/:node", fakeupstream.FakeError{Status: 404, Code: "not_found", Skip: 1}, http.StatusNotFound,
			[]string{`data-code="not_found"`, "端末が見つかりませんでした", "承認しました：lab-exit の出口ノード", "承認できませんでした：office-router の 10.30.0.0/24", "まだ承認していません：edge-00"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := loggedIn(t)
			e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
				hs.AddNode(fakeupstream.HSNode{Name: "edge-00", Online: true, AvailableRoutes: []string{"10.100.0.0/24"}})
			})
			page := inst(office, "/routes")
			tok := e.c.CSRF(page)
			items := pendingItems(e.c.Get(page).Body) // edge-00、lab-exit、office-router の順
			// 済んだものが先に来るよう、lab-exit を先頭にする
			slices.SortStableFunc(items, func(a, b string) int {
				rank := func(s string) int {
					switch {
					case strings.Contains(s, "0.0.0.0/0") || strings.Contains(s, "::/0"):
						return 0
					case strings.Contains(s, "10.30.0.0/24"):
						return 1
					}
					return 2
				}
				return rank(a) - rank(b)
			})
			e.h.Mu(func() { e.h.FailNext[c.route] = c.fail })
			r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": items}).Expect(t, c.status)
			r.Contains(t, append(c.wants, "すべては承認できませんでした。")...)
			if got := approvedOf(e, nodeID(t, e, "lab-exit")); len(got) != 2 {
				t.Errorf("lab-exit: %v", got)
			}
		})
	}
	// 途中で稼働中でなくなったら、概要へ戻し、済んだ件数を添える
	e := loggedIn(t)
	page := inst(office, "/routes")
	tok := e.c.CSRF(page)
	items := pendingItems(e.c.Get(page).Body)
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/nodes/:node"] = fakeupstream.FakeError{Status: 409, Code: "not_running", Skip: 1}
	})
	r := e.c.Post(page+"/approve-all", url.Values{"csrf": {tok}, "item": items}).Expect(t, http.StatusSeeOther)
	if r.Location != inst(office, "") {
		t.Errorf("location %q", r.Location)
	}
	e.c.Get(r.Location).Contains(t, `data-flash="hs_node_routes_approve_stopped"`, "承認待ちを 1 件承認したところで止まりました")
}
