package haasportal

import (
	"net/netip"
	"slices"
	"sort"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
)

// 経路（サブネットルーターと出口ノード）の見え方（haas-design.md 6.1）。
// haas-control の端末の項目だけから決める：
//   - available_routes：端末が広告している経路
//   - approved_routes：承認した経路（広告をやめても、取り消すまで残る）
//   - subnet_routes：いまその端末が実際に中継している経路（Headscale が同じ経路の端末から 1 台を選ぶ）
// 出口ノードの 0.0.0.0/0 と ::/0 は対にして 1 つとして扱う。

const (
	exitV4 = "0.0.0.0/0"
	exitV6 = "::/0"
)

func isExit(r string) bool { return r == exitV4 || r == exitV6 }

// exitPair は出口ノードの経路の対の相手。
func exitPair(r string) string {
	if r == exitV4 {
		return exitV6
	}
	return exitV4
}

// routeState は経路の状態の表示。Key は画面の data-state と試験で使う。Order は表の中の並び（中継しているものを先に）。
type routeState struct {
	Key, Label, Tone string
	Order            int
}

var (
	stateActive       = routeState{"active", "有効", "ok", 0}
	stateStandby      = routeState{"standby", "待機", "off", 1}
	stateOffline      = routeState{"offline", "オフライン", "off", 2}
	statePending      = routeState{"pending", "承認待ち", "wait", 3}
	stateUnadvertised = routeState{"unadvertised", "承認済み（端末が広告していない）", "off", 4}
)

// routeNode は経路の表の端末の欄。Online は失効していないオンラインの端末。
type routeNode struct {
	ID, Name string
	Online   bool
}

// subnetRow はサブネットの表の 1 行（ある経路を、ある端末が出す）。
type subnetRow struct {
	Prefix string
	Node   routeNode
	State  routeState
	// Note は状態の補足（待機なら、いま中継している端末）。
	Note string
	// First は経路のまとまりの最初の行、Joined は同じ経路の行が後に続くこと。Routers はその経路を出す端末の数。
	First, Joined bool
	Routers       int
}

// Routes は操作のフォームで送る経路。
func (s subnetRow) Routes() []string { return []string{s.Prefix} }

// exitRow は出口ノードの表の 1 行（端末ごと）。Routes は対象の経路（0.0.0.0/0、::/0 のうち、広告か承認にあるもの）。
type exitRow struct {
	Node   routeNode
	Routes []string
	State  routeState
}

// pendingItem は承認待ちの 1 件（サブネットは経路ごと、出口ノードは端末ごと）。
type pendingItem struct {
	Node   routeNode
	Exit   bool
	Routes []string
}

// Value は「すべて承認する」で送る値（"<端末の ID> <経路>"。出口ノードは対のどちらか 1 つ）。
func (p pendingItem) Value() string { return p.Node.ID + " " + p.Routes[0] }

// routeOverview は tailnet 全体の経路。
type routeOverview struct {
	Pending []pendingItem
	Subnets []subnetRow
	Exits   []exitRow
}

// Empty は、どの端末も経路を広告も承認もしていないこと。
func (o routeOverview) Empty() bool { return len(o.Subnets) == 0 && len(o.Exits) == 0 }

// nodeOnline は、端末がつながっていて、失効していないか。
func nodeOnline(n haasapi.Node, now time.Time) bool {
	if n.Expired || haasapi.Valid(n.Expiry) && !now.Before(*n.Expiry) {
		return false
	}
	return n.Online
}

// knownRoutes は端末の広告と承認にある経路（重複を除き、CIDR の正しい形にそろえる。読めないものは除く）。
func knownRoutes(n haasapi.Node) []string {
	var out []string
	for _, r := range append(slices.Clone(n.AvailableRoutes), n.ApprovedRoutes...) {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			continue
		}
		if s := p.Masked().String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// hasRoute は rs に r があるか（書き方の違い（ホスト部）をそろえて比べる）。
func hasRoute(rs []string, r string) bool {
	for _, x := range rs {
		if canonRoute(x) == r {
			return true
		}
	}
	return false
}

func canonRoute(r string) string {
	if p, err := netip.ParsePrefix(r); err == nil {
		return p.Masked().String()
	}
	return r
}

// subnetState は、ある端末のある経路（出口ノードでないもの）の状態を決める。
//   - 広告していて未承認 → 承認待ち
//   - 承認していて広告していない → 承認済み（端末が広告していない）
//   - 承認と広告の両方があり、subnet_routes にある → 有効（この端末が中継している）
//   - 端末がオフライン（失効を含む）→ オフライン
//   - それ以外 → 待機（同じ経路を別の端末が中継している。Headscale がまだ選んでいないときも、中継していないのでこれにする）
func subnetState(n haasapi.Node, r string, online bool) routeState {
	adv, ok := hasRoute(n.AvailableRoutes, r), hasRoute(n.ApprovedRoutes, r)
	switch {
	case adv && !ok:
		return statePending
	case !adv:
		return stateUnadvertised
	case hasRoute(n.SubnetRoutes, r):
		return stateActive
	case !online:
		return stateOffline
	}
	return stateStandby
}

// exitState は出口ノードの状態を決める（対のどちらかでも未承認なら承認待ち）。
// 出口ノードは同じ経路を複数の端末が出せる（使う側が選ぶ）ので、待機は無い。
func exitState(n haasapi.Node, online bool) routeState {
	var adv, ok bool
	for _, r := range []string{exitV4, exitV6} {
		a := hasRoute(n.AvailableRoutes, r)
		if a && !hasRoute(n.ApprovedRoutes, r) {
			return statePending
		}
		adv = adv || a
		ok = ok || hasRoute(n.ApprovedRoutes, r)
	}
	switch {
	case !adv && ok:
		return stateUnadvertised
	case !online:
		return stateOffline
	}
	return stateActive
}

// routesOf は端末の一覧から tailnet 全体の経路を組み立てる。
func routesOf(nodes []haasapi.Node, now time.Time) routeOverview {
	var o routeOverview
	// いま経路を中継している端末（経路ごと）
	serving := map[string][]string{}
	for _, n := range nodes {
		for _, r := range n.SubnetRoutes {
			if r = canonRoute(r); !isExit(r) {
				serving[r] = append(serving[r], n.Name)
			}
		}
	}
	groups := map[string][]subnetRow{}
	for _, n := range nodes {
		rn := routeNode{ID: n.ID.String(), Name: n.Name, Online: nodeOnline(n, now)}
		known := knownRoutes(n)
		var exits []string
		for _, r := range []string{exitV4, exitV6} {
			if slices.Contains(known, r) {
				exits = append(exits, r)
			}
		}
		for _, r := range known {
			if isExit(r) {
				continue
			}
			row := subnetRow{Prefix: r, Node: rn, State: subnetState(n, r, rn.Online)}
			switch row.State.Key {
			case "standby":
				if others := slices.DeleteFunc(slices.Clone(serving[r]), func(s string) bool { return s == n.Name }); len(others) > 0 {
					row.Note = others[0] + " が中継しています"
				}
			case "offline":
				// 同じ経路を中継する端末がほかに無ければ、この経路はいま届かない
				if len(serving[r]) == 0 {
					row.State.Tone = "bad"
				}
			case "pending":
				o.Pending = append(o.Pending, pendingItem{Node: rn, Routes: []string{r}})
			}
			groups[r] = append(groups[r], row)
		}
		if len(exits) > 0 {
			row := exitRow{Node: rn, Routes: exits, State: exitState(n, rn.Online)}
			o.Exits = append(o.Exits, row)
			if row.State.Key == "pending" {
				o.Pending = append(o.Pending, pendingItem{Node: rn, Exit: true, Routes: exits})
			}
		}
	}
	prefixes := make([]string, 0, len(groups))
	for p := range groups {
		prefixes = append(prefixes, p)
	}
	sort.Slice(prefixes, func(i, j int) bool { return lessPrefix(prefixes[i], prefixes[j]) })
	for _, p := range prefixes {
		rows := groups[p]
		sort.SliceStable(rows, func(i, j int) bool {
			if a, b := rows[i].State.Order, rows[j].State.Order; a != b {
				return a < b
			}
			return rows[i].Node.Name < rows[j].Node.Name
		})
		for i := range rows {
			rows[i].First, rows[i].Joined, rows[i].Routers = i == 0, i < len(rows)-1, len(rows)
		}
		o.Subnets = append(o.Subnets, rows...)
	}
	sort.SliceStable(o.Exits, func(i, j int) bool {
		if a, b := o.Exits[i].State.Order, o.Exits[j].State.Order; a != b {
			return a < b
		}
		return o.Exits[i].Node.Name < o.Exits[j].Node.Name
	})
	sort.SliceStable(o.Pending, func(i, j int) bool {
		a, b := o.Pending[i], o.Pending[j]
		if a.Node.Name != b.Node.Name {
			return a.Node.Name < b.Node.Name
		}
		if a.Exit != b.Exit {
			return !a.Exit
		}
		return lessPrefix(a.Routes[0], b.Routes[0])
	})
	return o
}

// forNode は 1 台の端末の分だけを残す（端末の詳細の画面用。待機などの判定は全体で済ませてある）。
func (o routeOverview) forNode(id string) routeOverview {
	var out routeOverview
	for _, s := range o.Subnets {
		if s.Node.ID == id {
			s.First, s.Joined = true, false
			out.Subnets = append(out.Subnets, s)
		}
	}
	for _, e := range o.Exits {
		if e.Node.ID == id {
			out.Exits = append(out.Exits, e)
		}
	}
	for _, p := range o.Pending {
		if p.Node.ID == id {
			out.Pending = append(out.Pending, p)
		}
	}
	return out
}

// lessPrefix は経路の並び（IPv4 を先に、アドレスの小さい順、短い接頭辞を先に）。
func lessPrefix(a, b string) bool {
	pa, ea := netip.ParsePrefix(a)
	pb, eb := netip.ParsePrefix(b)
	if ea != nil || eb != nil {
		return a < b
	}
	if pa.Addr().Is4() != pb.Addr().Is4() {
		return pa.Addr().Is4()
	}
	if c := pa.Addr().Compare(pb.Addr()); c != 0 {
		return c < 0
	}
	return pa.Bits() < pb.Bits()
}

// routeMarks は端末の一覧の印（承認済みのサブネット・出口ノード、承認待ちの件数）。
type routeMarks struct {
	Subnet, Exit bool
	Pending      int
}

func marksOf(n haasapi.Node) routeMarks {
	var m routeMarks
	exitPending := false
	for _, r := range knownRoutes(n) {
		adv, ok := hasRoute(n.AvailableRoutes, r), hasRoute(n.ApprovedRoutes, r)
		switch {
		case isExit(r) && ok:
			m.Exit = true
		case isExit(r) && adv:
			exitPending = true
		case ok:
			m.Subnet = true
		case adv:
			m.Pending++
		}
	}
	if exitPending {
		m.Pending++
	}
	return m
}

// pendingCount は tailnet 全体の承認待ちの件数（タブの見出しに出す）。
func pendingCount(nodes []haasapi.Node) int {
	n := 0
	for _, nd := range nodes {
		n += marksOf(nd).Pending
	}
	return n
}
