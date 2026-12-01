package haasportal

import (
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
)

func testNode(id, name string, online bool, avail, approved, subnet []string) haasapi.Node {
	return haasapi.Node{ID: haasapi.ID(id), Name: name, Online: online, AvailableRoutes: avail, ApprovedRoutes: approved, SubnetRoutes: subnet}
}

func r(xs ...string) []string { return xs }

// 状態の判定：有効・待機・オフライン・承認待ち・広告なし。同じ経路は経路ごとにまとめて、中継しているものを先に並べる。
func TestSubnetStates(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	expired := testNode("7", "g-expired", true, r("10.3.0.0/24"), r("10.3.0.0/24"), nil)
	expired.Expiry = &past
	nodes := []haasapi.Node{
		testNode("1", "a-active", true, r("10.0.0.0/24"), r("10.0.0.0/24"), r("10.0.0.0/24")),
		testNode("2", "b-standby", true, r("10.0.0.0/24"), r("10.0.0.0/24"), nil),
		testNode("3", "c-down", false, r("10.9.0.0/24"), r("10.9.0.0/24"), nil),
		testNode("4", "d-down-backup", false, r("10.0.0.0/24"), r("10.0.0.0/24"), nil),
		testNode("5", "e-pending", true, r("10.1.0.0/24", "fd00:1::/64"), nil, nil),
		testNode("6", "f-gone", true, nil, r("10.2.0.0/24"), nil),
		expired,
	}
	o := routesOf(nodes, now)
	type want struct{ prefix, node, state, tone string }
	wants := []want{
		{"10.0.0.0/24", "a-active", "active", "ok"},
		{"10.0.0.0/24", "b-standby", "standby", "off"},
		{"10.0.0.0/24", "d-down-backup", "offline", "off"}, // ほかの端末が中継しているので、届かないわけではない
		{"10.1.0.0/24", "e-pending", "pending", "wait"},
		{"10.2.0.0/24", "f-gone", "unadvertised", "off"},
		{"10.3.0.0/24", "g-expired", "offline", "bad"},  // 失効した端末はオフライン扱い
		{"10.9.0.0/24", "c-down", "offline", "bad"},     // 中継する端末がほかに無い
		{"fd00:1::/64", "e-pending", "pending", "wait"}, // IPv6 は IPv4 のあと
	}
	if len(o.Subnets) != len(wants) {
		t.Fatalf("rows: %+v", o.Subnets)
	}
	for i, w := range wants {
		g := o.Subnets[i]
		if g.Prefix != w.prefix || g.Node.Name != w.node || g.State.Key != w.state || g.State.Tone != w.tone {
			t.Errorf("row %d: got %s %s %s %s, want %+v", i, g.Prefix, g.Node.Name, g.State.Key, g.State.Tone, w)
		}
	}
	// まとまりの印と、待機の補足
	if g := o.Subnets[0]; !g.First || !g.Joined || g.Routers != 3 {
		t.Errorf("group head: %+v", g)
	}
	if g := o.Subnets[1]; g.First || !g.Joined || g.Note != "a-active が中継しています" {
		t.Errorf("standby: %+v", g)
	}
	if g := o.Subnets[2]; g.First || g.Joined {
		t.Errorf("group tail: %+v", g)
	}
	if len(o.Pending) != 2 || pendingCount(nodes) != 2 || len(o.Exits) != 0 || o.Empty() {
		t.Errorf("pending %d / %d, exits %d", len(o.Pending), pendingCount(nodes), len(o.Exits))
	}
	if !routesOf(nil, now).Empty() || !routesOf([]haasapi.Node{testNode("1", "x", true, nil, nil, nil)}, now).Empty() {
		t.Error("no routes should be empty")
	}
	// 1 台の分だけ（端末の詳細）。待機の判定は全体のまま
	one := o.forNode("2")
	if len(one.Subnets) != 1 || one.Subnets[0].State.Key != "standby" || !one.Subnets[0].First || one.Subnets[0].Joined {
		t.Errorf("forNode: %+v", one)
	}
}

// 出口ノードは 0.0.0.0/0 と ::/0 を対にして 1 行にする。片方でも未承認なら承認待ち。
func TestExitNodePairs(t *testing.T) {
	now := time.Now()
	v4, v6 := exitV4, exitV6
	nodes := []haasapi.Node{
		testNode("1", "pending", true, r(v6, v4), nil, nil),
		testNode("2", "active", true, r(v4, v6), r(v4, v6), r(v4, v6)),
		testNode("3", "half-pending", true, r(v4, v6), r(v4), r(v4)),
		testNode("4", "only-v4", false, r(v4), r(v4), r(v4)),
		testNode("5", "gone", true, nil, r(v4, v6), nil),
		testNode("6", "mixed", true, r(v4, v6, "10.0.0.0/24"), r(v4, v6), r(v4, v6)),
	}
	o := routesOf(nodes, now)
	got := map[string]exitRow{}
	for _, e := range o.Exits {
		got[e.Node.Name] = e
	}
	for name, st := range map[string]string{"pending": "pending", "active": "active", "half-pending": "pending", "only-v4": "offline", "gone": "unadvertised", "mixed": "active"} {
		if got[name].State.Key != st {
			t.Errorf("%s: %s, want %s", name, got[name].State.Key, st)
		}
	}
	if rs := got["pending"].Routes; strings.Join(rs, ",") != v4+","+v6 {
		t.Errorf("pair order: %v", rs)
	}
	if rs := got["only-v4"].Routes; strings.Join(rs, ",") != v4 {
		t.Errorf("only v4: %v", rs)
	}
	// 出口ノードは端末ごとに 1 件。サブネットの経路は別に数える
	var exits, subnets int
	for _, p := range o.Pending {
		if p.Exit {
			exits++
		} else {
			subnets++
		}
	}
	if exits != 2 || subnets != 1 || pendingCount(nodes) != 3 {
		t.Errorf("pending exits %d subnets %d count %d", exits, subnets, pendingCount(nodes))
	}
	if len(o.Subnets) != 1 || o.Subnets[0].Prefix != "10.0.0.0/24" {
		t.Errorf("exit routes leaked into subnets: %+v", o.Subnets)
	}
	// 端末の一覧の印
	if m := marksOf(nodes[5]); !m.Exit || m.Subnet || m.Pending != 1 {
		t.Errorf("marks mixed: %+v", m)
	}
	if m := marksOf(nodes[0]); m.Exit || m.Pending != 1 {
		t.Errorf("marks pending exit: %+v", m)
	}
}

func TestParseRoutes(t *testing.T) {
	if got, ok := parseRoutes([]string{" 10.0.0.0/24", "10.0.0.0/24", "::/0"}); !ok || strings.Join(got, ",") != "10.0.0.0/24,::/0" {
		t.Errorf("got %v %v", got, ok)
	}
	for _, bad := range [][]string{nil, {""}, {"10.0.0.1/24"}, {"bogus"}, {"10.0.0.0/24", "x"}} {
		if _, ok := parseRoutes(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}
