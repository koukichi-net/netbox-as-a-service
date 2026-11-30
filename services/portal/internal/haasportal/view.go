package haasportal

import (
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
)

// jst は表示に使う日本時間（web の表示と同じ固定の時差）。
var jst = time.FixedZone("JST", 9*60*60)

func fmtTime(t *time.Time) string {
	if !haasapi.Valid(t) {
		return "—"
	}
	return t.In(jst).Format("2006-01-02 15:04")
}

// tabLink はインスタンスの詳細のタブの 1 つ。
type tabLink struct {
	Key, Label, Href string
	Current          bool
	// Disabled は、いまは開けないタブ（構築中・変更中）。
	Disabled bool
}

var tabList = []struct{ key, label, path string }{
	{"overview", "概要", ""},
	{"users", "ユーザー", "/users"},
	{"nodes", "端末", "/nodes"},
	{"keys", "認証キー", "/keys"},
	{"acl", "ACL", "/acl"},
	{"dns", "DNS", "/dns"},
	{"oidc", "OIDC", "/oidc"},
	{"apikeys", "API キー", "/apikeys"},
	{"config", "設定ファイル", "/config"},
}

func tabLabel(key string) string {
	for _, t := range tabList {
		if t.key == key {
			return t.label
		}
	}
	return key
}

// tabsFor はタブの一覧。稼働中と変更中のときだけ出し、変更中は概要のほかを開けなくする（haas-design.md 6.1）。
func tabsFor(inst *haasapi.Instance, cur string) []tabLink {
	if inst.Status != api.StatusRunning && inst.Status != api.StatusUpdating {
		return nil
	}
	base := "/instances/" + inst.ID
	out := make([]tabLink, 0, len(tabList))
	for _, t := range tabList {
		out = append(out, tabLink{Key: t.key, Label: t.label, Href: base + t.path, Current: t.key == cur,
			Disabled: inst.Status != api.StatusRunning && t.key != "overview"})
	}
	return out
}

// userView はユーザーの一覧の 1 行。
type userView struct {
	haasapi.User
	Nodes int
}

func userViews(users []haasapi.User, nodes []haasapi.Node) []userView {
	out := make([]userView, 0, len(users))
	for _, u := range users {
		n := 0
		for _, nd := range nodes {
			if nd.UserID() == u.ID {
				n++
			}
		}
		out = append(out, userView{User: u, Nodes: n})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// nodeView は端末の表示。
type nodeView struct {
	haasapi.Node
	IPv4, IPv6 []string
	LastSeen   string
	Expiry     string
	Expired    bool
	// Pending は端末が広告しているが、まだ承認していない経路。
	Pending []string
}

func nodeViewOf(n haasapi.Node, now time.Time) nodeView {
	v := nodeView{Node: n, LastSeen: fmtTime(n.LastSeen), Expiry: "期限なし"}
	for _, ip := range n.IPAddresses {
		if a, err := netip.ParseAddr(ip); err == nil && a.Is6() {
			v.IPv6 = append(v.IPv6, ip)
		} else {
			v.IPv4 = append(v.IPv4, ip)
		}
	}
	v.Expired = n.Expired
	if haasapi.Valid(n.Expiry) {
		v.Expiry = fmtTime(n.Expiry)
		v.Expired = v.Expired || !now.Before(*n.Expiry)
	}
	for _, r := range n.AvailableRoutes {
		if !slices.Contains(n.ApprovedRoutes, r) {
			v.Pending = append(v.Pending, r)
		}
	}
	return v
}

func nodeViews(nodes []haasapi.Node, now time.Time) []nodeView {
	out := make([]nodeView, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeViewOf(n, now))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// keyState は事前認証キーと API キーの状態の表示。
type keyState struct {
	Label, Tone string
	Expired     bool
}

// preKeyView は事前認証キーの表示。
type preKeyView struct {
	haasapi.PreAuthKey
	State  keyState
	Expiry string
}

func preKeyState(k haasapi.PreAuthKey, now time.Time) keyState {
	switch {
	case k.Expired || haasapi.Valid(k.Expiration) && !now.Before(*k.Expiration):
		return keyState{"期限切れ", "off", true}
	case k.Used && !k.Reusable:
		return keyState{"使用済み", "off", false}
	}
	return keyState{"有効", "ok", false}
}

func preKeyViews(keys []haasapi.PreAuthKey, now time.Time) []preKeyView {
	out := make([]preKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, preKeyView{PreAuthKey: k, State: preKeyState(k, now), Expiry: fmtTime(k.Expiration)})
	}
	// 有効なものを先に、新しいものから
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].State.Tone != out[j].State.Tone {
			return out[i].State.Tone == "ok"
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// apiKeyView は API キーの表示。
type apiKeyView struct {
	haasapi.APIKey
	State    keyState
	Expiry   string
	LastSeen string
}

func apiKeyViews(keys []haasapi.APIKey, now time.Time) []apiKeyView {
	out := make([]apiKeyView, 0, len(keys))
	for _, k := range keys {
		st := keyState{"有効", "ok", false}
		if k.DisplayPrefix == "" {
			k.DisplayPrefix = k.Prefix
		}
		if k.Expired || haasapi.Valid(k.Expiration) && !now.Before(*k.Expiration) {
			st = keyState{"期限切れ", "off", true}
		}
		out = append(out, apiKeyView{APIKey: k, State: st, Expiry: fmtTime(k.Expiration), LastSeen: fmtTime(k.LastSeen)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].State.Tone != out[j].State.Tone {
			return out[i].State.Tone == "ok"
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// option は選択肢。
type option struct{ Value, Label string }

// 事前認証キーと API キーの期限の選択肢（値は Go の duration）。
var (
	preKeyExpiries = []option{{"1h", "1 時間"}, {"24h", "1 日"}, {"168h", "7 日"}, {"720h", "30 日"}, {"2160h", "90 日"}}
	apiKeyExpiries = []option{{"720h", "30 日"}, {"2160h", "90 日"}, {"8760h", "1 年"}}
)

const (
	defaultPreKeyExpiry = "24h"
	defaultAPIKeyExpiry = "2160h"
)

// pickExpiry は選択肢にある期限だけを受け付ける。
func pickExpiry(v string, opts []option) (time.Duration, bool) {
	for _, o := range opts {
		if o.Value == v {
			d, err := time.ParseDuration(v)
			return d, err == nil
		}
	}
	return 0, false
}

// splitWords は空白、カンマ、改行で区切った値を、重複を除いて並びのまま返す。
func splitWords(s string) []string {
	f := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == '、' || r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == '　'
	})
	out := []string{}
	for _, x := range f {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// splitLines は空でない行を返す（前後の空白は除く）。
func splitLines(s string) []string {
	out := []string{}
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
