package haasportal_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasportal"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/userportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

const (
	satoID = fakeupstream.SatoID
	office = fakeupstream.HOffice // 稼働中。ユーザー、端末、キー、ポリシーあり
	home   = fakeupstream.HHome   // 稼働中。空
	dev    = fakeupstream.HDev    // 稼働中。設定の変更を巻き戻した
	edge   = fakeupstream.HEdge   // 構築中
	test   = fakeupstream.HTest   // 変更中
	others = fakeupstream.HOthers // 田中さんのもの
)

// syncBuf はログを集める（作ったキーがログに出ないことを確かめる）。
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	f      *fakeupstream.Fake // auth（OIDC）
	h      *fakeupstream.HaaS // haas-tenant と haas-control
	c      *tu.Client
	portal *tu.Portal
	logs   *syncBuf
	hsURL  string // haas-tenant と haas-control の偽物の URL
}

func setupWith(t *testing.T, mod func(*web.Options)) env {
	t.Helper()
	f, up := tu.Upstream(t)
	h, hs := tu.HaaSUpstream(t)
	tenant := haasapi.NewTenant(hs.URL, tu.HaaSTokens.User, nil)
	control := haasapi.NewControl(hs.URL, tu.HaaSTokens.ControlUser, nil)
	logs := &syncBuf{}
	p := tu.StartHaaSPortal(t, f, up.URL, func(o *web.Options) {
		o.Logger = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		if mod != nil {
			mod(o)
		}
	}, func(s *web.Server) http.Handler {
		s.Ready = haasportal.ReadyCheck(s.OIDC, tenant, control)
		return haasportal.New(s, tenant, control).Handler()
	})
	return env{f: f, h: h, c: tu.NewClient(t, p.URL), portal: p, logs: logs, hsURL: hs.URL}
}

func setup(t *testing.T) env { return setupWith(t, nil) }

func loggedIn(t *testing.T) env {
	e := setup(t)
	e.c.MustLogin(satoID)
	return e
}

func inst(id, rest string) string { return "/instances/" + id + rest }

// 稼働中のインスタンスのすべての画面が出る。
func TestEveryPageRenders(t *testing.T) {
	e := loggedIn(t)
	var uid, nid, kid, prefix string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		uid, nid, kid = hs.Users[0].ID, hs.Nodes[2].ID, hs.PreAuthKeys[0].ID
		prefix = hs.APIKeys[1].Prefix
	})
	pages := map[string][]string{
		"/":                              {"Headscale as a Service"},
		"/instances":                     {"office-vpn", "home-lab"},
		"/instances/new":                 {`data-check-url="/api/headscale-ids/"`, "設定ファイルを取り込む"},
		inst(office, ""):                 {"--login-server https://office-vpn." + tu.HaaSBaseDomain, `data-testid="tabs"`},
		inst(office, "/users"):           {"ユーザーを追加する", "sato"},
		inst(office, "/users/"+uid):      {"名前を変える", "ユーザーを削除する"},
		inst(office, "/nodes"):           {"office-router", `data-testid="pending-routes"`, "承認待ち 1", "タグで登録"},
		inst(office, "/nodes/"+nid):      {`data-testid="node-routes"`, "10.30.0.0/24", "端末を削除する"},
		inst(office, "/routes"):          {`data-testid="routes-pending"`, "すべて承認する", "サブネットルーター", "出口ノード", "autoApprovers"},
		inst(home, "/routes"):            {`data-testid="routes-empty"`, "tailscale set --advertise-routes=192.0.2.0/24", "autogroup:internet"},
		inst(office, "/keys"):            {"認証キーを作る", "期限切れ"},
		inst(office, "/keys/"+kid):       {"失効させる"},
		inst(office, "/acl"):             {"tag:router", "確かめる"},
		inst(office, "/dns"):             {"office.tailnet.internal", "corp.example.com 10.20.0.53", "nas.office.tailnet.internal A 100.64.0.5"},
		inst(office, "/oidc"):            {"/oidc/callback", "まだ設定していません"},
		inst(office, "/apikeys"):         {"k3x9q2mzt7", "権限の範囲がありません"},
		inst(office, "/apikeys/"+prefix): {"失効させる"},
		inst(office, "/config"):          {"server_url: https://office-vpn.", "取り込む内容を確かめる"},
		inst(home, "/users"):             {`data-testid="users-empty"`},
		inst(home, "/nodes"):             {`data-testid="nodes-empty"`, "先に"},
		inst(home, "/acl"):               {`data-testid="acl-empty"`, "すべての端末どうしの通信を許可する"},
		inst(dev, ""):                    {`data-testid="rolled-back"`},
		inst(edge, ""):                   {"構築しています", `data-poll-url`},
		inst(test, ""):                   {`data-testid="updating"`, `aria-disabled="true"`, `data-testid="login-server"`, `data-testid="connect-updating"`, `class="tabs-wrap"`},
	}
	for path, wants := range pages {
		r := e.c.Get(path)
		if r.Status != http.StatusOK {
			t.Errorf("%s: status %d %.500s", path, r.Status, r.Body)
			continue
		}
		for _, w := range wants {
			if !strings.Contains(r.Body, w) {
				t.Errorf("%s: lacks %q", path, w)
			}
		}
	}
}

func TestCookiesAndLoginUseHaaSClient(t *testing.T) {
	e := setup(t)
	r := e.c.Get("/").Expect(t, 200)
	r.Contains(t, "Headscale as a Service", `href="/login"`)
	if sc := r.SetCookies(); sc != "" {
		t.Errorf("anonymous page set cookies: %s", sc)
	}
	l := e.c.Get("/login?next=/instances").Expect(t, http.StatusSeeOther)
	if !strings.Contains(l.Location, "client_id="+fakeupstream.HaaSUserClientID) || !strings.Contains(l.SetCookies(), "haas_login=") {
		t.Errorf("login: %q %s", l.Location, l.SetCookies())
	}
	cb := e.c.Authorize(mustParse(t, l.Location), satoID)
	r = e.c.Get(cb).Expect(t, http.StatusSeeOther)
	if !strings.Contains(r.SetCookies(), "haas_session=") || strings.Contains(r.SetCookies(), "naas_") {
		t.Errorf("cookies: %s", r.SetCookies())
	}
	e.c.Get("/instances").Expect(t, 200).Contains(t, "office-vpn")
	e.c.Get("/readyz").Expect(t, 200)
	// 古い画面は auth へ
	if r := e.c.Get("/signup"); r.Location != e.f.Issuer()+"/signup" {
		t.Errorf("signup: %q", r.Location)
	}
}

func TestSecureCookiesUseHostPrefix(t *testing.T) {
	e := setupWith(t, func(o *web.Options) { o.CookieSecure = true })
	r := e.c.Get("/login").Expect(t, http.StatusSeeOther)
	if !strings.Contains(r.SetCookies(), "__Host-haas_login=") {
		t.Errorf("cookie: %s", r.SetCookies())
	}
}

func TestInstancesShowOnlyOwn(t *testing.T) {
	e := loggedIn(t)
	r := e.c.Get("/instances").Expect(t, 200)
	r.Contains(t, "office-vpn", "edge-mesh", "branch-vpn", `data-poll-url="/instances/status"`)
	r.NotContains(t, "noc-tailnet", "lab-tail", "gone-mesh")
	e.c.GetJSON("/instances/status").Expect(t, 200).NotContains(t, others)
}

// 他人のインスタンスは、どの画面も 404 で、haas-control を一度も呼ばない。
// 他人のインスタンスは、{id} を含むすべての経路が 404 で、haas-control を一度も呼ばない。
func TestOthersInstanceIsInvisible(t *testing.T) {
	e := loggedIn(t)
	var uid string
	e.h.Headscale(others, func(hs *fakeupstream.Headscale) { uid = hs.Users[0].ID })
	tok := e.c.CSRF("/instances")
	n := 0
	for _, rt := range haasportal.New(e.portal.Server, nil, nil).Routes() {
		method, path, _ := strings.Cut(rt.Pattern, " ")
		// {id} がインスタンスの ID の経路だけ（/api/headscale-ids/{id} は空き確認で、インスタンスを指さない）
		if !strings.HasPrefix(path, "/instances/{id}") {
			continue
		}
		n++
		path = strings.NewReplacer("{id}", others, "{uid}", uid, "{nid}", "1", "{kid}", "1", "{prefix}", "x").Replace(path)
		var r tu.Resp
		if method == http.MethodPost {
			r = e.c.Post(path, url.Values{"csrf": {tok}, "name": {"x"}, "confirm": {"noc-tailnet"}, "policy": {"{}"}})
		} else {
			r = e.c.Get(path)
		}
		switch {
		case strings.HasSuffix(path, "/status"):
			// 状態の取り直しは、一覧へ戻す JSON（状態を漏らさない）
			if r.Status != http.StatusOK || !strings.Contains(r.Body, `"redirect":"/instances"`) || strings.Contains(r.Body, "running") {
				t.Errorf("%s: %d %s", rt.Pattern, r.Status, r.Body)
			}
		case r.Status != http.StatusNotFound || strings.Contains(r.Body, "noc-tailnet"):
			t.Errorf("%s: %d", rt.Pattern, r.Status)
		}
	}
	if n < 35 {
		t.Errorf("routes with {id}: %d", n)
	}
	if n := len(e.h.CallsTo("/hs/")); n != 0 {
		t.Errorf("haas-control was called %d times", n)
	}
	for _, c := range e.h.CallsTo(others) {
		if c.Method != http.MethodGet || strings.Contains(c.Path, "/settings") || strings.Contains(c.Path, "/config") {
			t.Errorf("haas-tenant was asked: %s", c)
		}
	}
}

// haas-tenant と haas-control には、それぞれ別のトークンで、本人と actor_role=user を付けて送る。
func TestTokenAndActor(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF(inst(office, "/users"))
	e.c.Post(inst(office, "/users"), url.Values{"csrf": {tok}, "name": {"newuser"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(inst(office, "/dns")).Expect(t, 200)
	e.c.Get(inst(office, "/config")).Expect(t, 200)
	e.h.Mu(func() {
		for _, c := range e.h.Calls {
			isControl := strings.Contains(c.Path, "/hs/")
			if want := map[bool]string{true: fakeupstream.CallerControlUser, false: fakeupstream.CallerHaaSUser}[isControl]; c.Caller != want {
				t.Errorf("caller %s, want %s: %s", c.Caller, want, c)
			}
			if isControl || strings.HasSuffix(c.Path, "/settings") || strings.HasSuffix(c.Path, "/config") {
				q, _ := url.ParseQuery(c.Query)
				role, id := q.Get("actor_role"), q.Get("actor_id")
				if c.Method == http.MethodPost || c.Method == http.MethodPut {
					role, _ = c.Body["actor_role"].(string)
					id, _ = c.Body["actor_id"].(string)
				}
				if role != "user" || id != satoID {
					t.Errorf("%s: actor %q %q", c, id, role)
				}
			}
			if c.Method == http.MethodGet && c.Path == "/v1/instances" && !strings.Contains(c.Query, "owner_id="+satoID) {
				t.Errorf("list without owner_id: %s", c.Query)
			}
		}
	})
	// haas-tenant のトークンでは haas-control を呼べない（逆も同じ）
	wrong := haasapi.NewControl(e.hsURL, tu.HaaSTokens.User, nil)
	if _, err := wrong.Users(t.Context(), office, haasapi.Actor{ID: satoID, Role: "user"}); api.CodeOf(err) != "unauthorized" {
		t.Errorf("tenant token on haas-control: %v", err)
	}
	wrongT := haasapi.NewTenant(e.hsURL, tu.HaaSTokens.ControlUser, nil)
	if _, err := wrongT.GetInstance(t.Context(), office); api.CodeOf(err) != "unauthorized" {
		t.Errorf("control token on haas-tenant: %v", err)
	}
}

func TestUsersCreateRenameDelete(t *testing.T) {
	e := loggedIn(t)
	page := inst(home, "/users")
	tok := e.c.CSRF(page)
	// 入力の誤りは項目のそばに出し、入力を残す
	r := e.c.Post(page, url.Values{"csrf": {tok}, "name": {"Bad Name"}, "display_name": {"表示"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "英小文字で始め", `value="Bad Name"`, `value="表示"`, `aria-invalid="true"`)
	r = e.c.Post(page, url.Values{"csrf": {tok}, "name": {"alice"}, "email": {"alice@example.com"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "ユーザーを作りました", "alice@example.com")
	// Headscale が断ったら、その文を見せる
	r = e.c.Post(page, url.Values{"csrf": {tok}, "name": {"alice"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, `data-code="upstream_rejected"`, "UNIQUE constraint failed")
	var uid string
	e.h.Headscale(home, func(hs *fakeupstream.Headscale) { uid = hs.Users[0].ID })
	up := inst(home, "/users/"+uid)
	e.c.Post(up+"/rename", url.Values{"csrf": {tok}, "new_name": {"bob"}}).Expect(t, http.StatusSeeOther)
	// 削除は名前を打ち込んで確かめる
	r = e.c.Post(up+"/delete", url.Values{"csrf": {tok}, "confirm": {"alice"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "ユーザーの名前と一致しません")
	e.c.Post(up+"/delete", url.Values{"csrf": {tok}, "confirm": {"bob"}}).Expect(t, http.StatusSeeOther)
	e.h.Headscale(home, func(hs *fakeupstream.Headscale) {
		if len(hs.Users) != 0 {
			t.Errorf("users: %d", len(hs.Users))
		}
	})
	// 端末の残るユーザーは Headscale が断る
	var sato string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { sato = hs.Users[0].ID })
	r = e.c.Post(inst(office, "/users/"+sato+"/delete"), url.Values{"csrf": {tok}, "confirm": {"sato"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "user not empty")
	e.c.Get(inst(office, "/users/999")).Expect(t, http.StatusNotFound)
}

func TestNodesOperations(t *testing.T) {
	e := loggedIn(t)
	var nid, lab string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { nid, lab = hs.Nodes[2].ID, hs.Users[1].ID })
	np := inst(office, "/nodes/"+nid)
	tok := e.c.CSRF(np)
	e.c.Post(np+"/rename", url.Values{"csrf": {tok}, "new_name": {"Bad_Name"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "英数字とハイフン")
	e.c.Post(np+"/rename", url.Values{"csrf": {tok}, "new_name": {"gw"}}).Expect(t, http.StatusSeeOther)
	e.c.Post(np+"/tags", url.Values{"csrf": {tok}, "tags": {"server"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "tag: で始め", `value="server"`)
	e.c.Post(np+"/tags", url.Values{"csrf": {tok}, "tags": {"tag:router, tag:gw"}}).Expect(t, http.StatusSeeOther)
	e.c.Post(np+"/routes", url.Values{"csrf": {tok}, "op": {"approve"}, "route": {"10.30.0.0/24"}}).Expect(t, http.StatusSeeOther)
	// 失効も名前を打ち込んで確かめる（違えば何もしない）
	e.c.Post(np+"/expire", url.Values{"csrf": {tok}, "confirm": {"office-router"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "端末の名前と一致しません")
	e.c.Post(np+"/expire", url.Values{"csrf": {tok}, "confirm": {"gw"}}).Expect(t, http.StatusSeeOther)
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		n := hs.Nodes[2]
		if n.Name != "gw" || strings.Join(n.Tags, ",") != "tag:router,tag:gw" || len(n.ApprovedRoutes) != 2 || n.Online {
			t.Errorf("node: %+v", n)
		}
	})
	// 経路を全部外す（最後の 1 つを取り消すと [] を送る）
	for _, rt := range []string{"10.20.0.0/24", "10.30.0.0/24"} {
		e.c.Post(np+"/routes", url.Values{"csrf": {tok}, "op": {"unapprove"}, "route": {rt}}).Expect(t, http.StatusSeeOther)
	}
	calls := e.h.CallsTo("/routes")
	if b := calls[len(calls)-1].Body["routes"]; b == nil || len(b.([]any)) != 0 {
		t.Errorf("routes body: %v", calls[len(calls)-1].Body)
	}
	e.c.Get(np).Expect(t, 200).Contains(t, `data-testid="node-name"`, "失効")
	// 削除は名前で確かめる
	e.c.Post(np+"/delete", url.Values{"csrf": {tok}, "confirm": {"office-router"}}).Expect(t, http.StatusUnprocessableEntity)
	e.c.Post(np+"/delete", url.Values{"csrf": {tok}, "confirm": {"gw"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(np).Expect(t, http.StatusNotFound)
	// 登録の ID（端末に出た URL をそのまま貼ってもよい）
	reg := inst(office, "/nodes/register")
	e.c.Post(reg, url.Values{"csrf": {tok}, "user_id": {lab}, "auth_id": {"x"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "登録の ID の形ではありません")
	r := e.c.Post(reg, url.Values{"csrf": {tok}, "user_id": {lab}, "auth_id": {"https://office-vpn.haas.example.test/register/AbCdEfGh12345678"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "端末を登録しました")
	if c := e.h.CallsTo("/nodes/register"); c[len(c)-1].Body["auth_id"] != "AbCdEfGh12345678" {
		t.Errorf("auth_id: %v", c[len(c)-1].Body)
	}
	e.c.Post(reg, url.Values{"csrf": {tok}, "user_id": {lab}, "auth_id": {"expired-0000000001"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "registration cache")
}

// 作ったキーは作成の応答の画面にだけ出し、Cookie、ログ、次の画面には出さない。
func TestKeysAreShownOnlyOnce(t *testing.T) {
	e := loggedIn(t)
	var lab string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { lab = hs.Users[1].ID })
	page := inst(office, "/keys")
	tok := e.c.CSRF(page)
	r := e.c.Post(page, url.Values{"csrf": {tok}, "user_id": {lab}, "expiration": {"168h"}, "reusable": {"on"}, "tags": {"tag:server"}}).Expect(t, http.StatusOK)
	var key string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { key = hs.PreAuthKeys[len(hs.PreAuthKeys)-1].Key })
	r.Contains(t, `data-testid="created-key"`, key, "--login-server https://office-vpn."+tu.HaaSBaseDomain+" \\\n  --authkey "+key,
		`data-replace-url="`+page+`"`)
	if r.Header.Get("Cache-Control") != "no-store" || strings.Contains(r.SetCookies(), key) {
		t.Errorf("headers: %v %s", r.Header.Get("Cache-Control"), r.SetCookies())
	}
	e.c.Get(page).Expect(t, 200).NotContains(t, key, `data-testid="created-key"`)
	if strings.Contains(e.logs.String(), key) {
		t.Error("key in logs")
	}
	var b map[string]any
	for _, c := range e.h.CallsTo("/preauthkeys") {
		if c.Method == http.MethodPost {
			b = c.Body
		}
	}
	if b["reusable"] != true || b["ephemeral"] != false || b["user_id"] != lab || b["expiration"] == nil {
		t.Errorf("body: %v", b)
	}
	// 入力の誤り
	e.c.Post(page, url.Values{"csrf": {tok}, "expiration": {"24h"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "ユーザーを選ぶか、タグを指定してください")
	e.c.Post(page, url.Values{"csrf": {tok}, "user_id": {lab}, "expiration": {"999h"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "期限を選んでください")
	// タグだけでも作れる
	e.c.Post(page, url.Values{"csrf": {tok}, "expiration": {"1h"}, "tags": {"tag:server"}}).Expect(t, http.StatusOK)

	// API キーも同じ
	ap := inst(office, "/apikeys")
	r = e.c.Post(ap, url.Values{"csrf": {tok}, "expiration": {"720h"}}).Expect(t, http.StatusOK)
	var akey string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { akey = hs.APIKeys[len(hs.APIKeys)-1].Key })
	r.Contains(t, akey, `data-replace-url="`+ap+`"`)
	e.c.Get(ap).Expect(t, 200).NotContains(t, akey)
	if strings.Contains(e.logs.String(), akey) {
		t.Error("api key in logs")
	}
}

func TestKeyExpireDelete(t *testing.T) {
	e := loggedIn(t)
	var kid, prefix, op string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) {
		kid, prefix, op = hs.PreAuthKeys[0].ID, hs.APIKeys[1].Prefix, hs.OperatorPrefix
	})
	tok := e.c.CSRF(inst(office, "/keys"))
	// 失効も削除も、キーの ID（API キーは接頭辞）を打ち込んで確かめる
	e.c.Get(inst(office, "/keys/"+kid)).Expect(t, 200).Contains(t, `data-confirm="`+kid+`"`, "btn-danger-outline")
	e.c.Post(inst(office, "/keys/"+kid+"/expire"), url.Values{"csrf": {tok}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "キーの ID と一致しません")
	e.c.Post(inst(office, "/keys/"+kid+"/expire"), url.Values{"csrf": {tok}, "confirm": {kid}}).Expect(t, http.StatusSeeOther)
	{
		g := e.c.Get(inst(office, "/keys/"+kid)).Expect(t, 200)
		g.Contains(t, "期限切れ")
		g.NotContains(t, "/expire\"")
	}
	e.c.Post(inst(office, "/keys/"+kid+"/delete"), url.Values{"csrf": {tok}, "confirm": {"x"}}).Expect(t, http.StatusUnprocessableEntity)
	e.c.Post(inst(office, "/keys/"+kid+"/delete"), url.Values{"csrf": {tok}, "confirm": {kid}}).Expect(t, http.StatusSeeOther)
	e.c.Get(inst(office, "/keys/"+kid)).Expect(t, http.StatusNotFound)
	e.c.Post(inst(office, "/apikeys/"+prefix+"/expire"), url.Values{"csrf": {tok}}).Expect(t, http.StatusUnprocessableEntity)
	e.c.Post(inst(office, "/apikeys/"+prefix+"/expire"), url.Values{"csrf": {tok}, "confirm": {prefix}}).Expect(t, http.StatusSeeOther)
	e.c.Post(inst(office, "/apikeys/"+prefix+"/delete"), url.Values{"csrf": {tok}, "confirm": {prefix}}).Expect(t, http.StatusSeeOther)
	// 運営用のキーは一覧に出ず、操作もできない
	e.c.Get(inst(office, "/apikeys")).Expect(t, 200).NotContains(t, op)
	e.c.Post(inst(office, "/apikeys/"+op+"/delete"), url.Values{"csrf": {tok}, "confirm": {op}}).Expect(t, http.StatusNotFound)
	if len(e.h.CallsTo("/apikeys/"+op)) != 0 {
		t.Error("operator key was sent to haas-control")
	}
}

func TestACL(t *testing.T) {
	e := loggedIn(t)
	page := inst(home, "/acl")
	tok := e.c.CSRF(page)
	// 確かめるだけなら保存しない
	good := `{"acls": [{"action": "accept", "src": ["*"], "dst": ["*:*"]},],}`
	e.c.Post(page, url.Values{"csrf": {tok}, "action": {"check"}, "policy": {good}}).Expect(t, http.StatusOK).Contains(t, `data-testid="acl-checked"`)
	e.h.Headscale(home, func(hs *fakeupstream.Headscale) {
		if hs.Policy != "" {
			t.Error("saved on check")
		}
	})
	// 構文の誤りは Headscale の文を見せ、入力を残す
	r := e.c.Post(page, url.Values{"csrf": {tok}, "action": {"save"}, "policy": {`{"acls": [`}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "ポリシーに誤りがあります", "hujson", "保存していません", "{&#34;acls&#34;: [")
	// 空と、acls も grants も無いものは断る
	e.c.Post(page, url.Values{"csrf": {tok}, "action": {"save"}, "policy": {"  "}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "空のポリシーは保存できません")
	e.c.Post(page, url.Values{"csrf": {tok}, "action": {"save"}, "policy": {`{"groups": {}}`}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "acls か grants")
	r = e.c.Post(page, url.Values{"csrf": {tok}, "action": {"save"}, "policy": {good}}).Expect(t, http.StatusSeeOther)
	{
		g := e.c.Get(r.Location).Expect(t, 200)
		g.Contains(t, "ACL を保存しました")
		g.NotContains(t, `data-testid="acl-empty"`)
	}
	// 大きなポリシー（64KiB 超）も受け取れる
	big := `{"acls": [{"action": "accept", "src": ["*"], "dst": ["*:*"]}], "hosts": {` + strings.Repeat(`"h": "100.64.0.1",`, 5000) + `"z": "100.64.0.2"}}`
	e.c.Post(page, url.Values{"csrf": {tok}, "action": {"check"}, "policy": {big}}).Expect(t, http.StatusOK)
	if strings.Contains(e.logs.String(), "tag:router") {
		t.Error("policy in logs")
	}
}

func TestDNSSavesWholeSettings(t *testing.T) {
	e := loggedIn(t)
	page := inst(office, "/dns")
	tok := e.c.CSRF(page)
	// 先に OIDC を設定しておき、DNS を保存しても消えないことを確かめる
	e.h.Mu(func() {
		o := e.h.Instances[office].Settings["oidc"].(map[string]any)
		o["enabled"], o["issuer"], o["client_id"] = true, "https://login.example.com", "hs"
		e.h.Instances[office].ClientSecret = "s3cret"
	})
	form := url.Values{"csrf": {tok}, "magic_dns": {"on"}, "base_domain": {"corp.tailnet.internal"}, "nameservers": {"1.1.1.1\n8.8.8.8"},
		"split": {"corp.example.com 10.20.0.53 10.20.0.54"}, "search_domains": {"corp.example.com"},
		"extra_records": {"nas.corp.tailnet.internal A 100.64.0.5\nv6.corp.tailnet.internal AAAA fd7a:115c:a1e0::5"}}
	r := e.c.Post(page, form).Expect(t, http.StatusSeeOther)
	if r.Location != inst(office, "") {
		t.Errorf("location %q", r.Location)
	}
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "設定の変更を受け付けました", `data-testid="updating"`)
	it := e.h.Instance(office)
	dns := it.Settings["dns"].(map[string]any)
	oidc := it.Settings["oidc"].(map[string]any)
	if it.Status != "updating" || dns["base_domain"] != "corp.tailnet.internal" || oidc["enabled"] != true || oidc["issuer"] != "https://login.example.com" || it.ClientSecret != "s3cret" {
		t.Errorf("settings: %s %v %v", it.Status, dns, oidc)
	}
	c := e.h.CallsTo("/settings")
	put := c[len(c)-1]
	s := put.Body["settings"].(map[string]any)
	if _, ok := s["oidc"].(map[string]any)["client_secret_set"]; ok {
		t.Error("client_secret_set was sent")
	}
	if _, ok := s["taildrop"]; !ok {
		t.Error("other sections were not sent")
	}
	// 変更中はタブを開けない
	if r := e.c.Get(page); r.Status != http.StatusSeeOther || r.Location != inst(office, "") {
		t.Errorf("tab while updating: %d %q", r.Status, r.Location)
	}
	r = e.c.Post(page, form)
	if r.Status != http.StatusSeeOther || !strings.Contains(e.c.Get(r.Location).Body, "いまの状態ではこの操作はできません") {
		t.Errorf("post while updating: %d", r.Status)
	}
}

func TestDNSErrors(t *testing.T) {
	e := loggedIn(t)
	page := inst(home, "/dns")
	tok := e.c.CSRF(page)
	r := e.c.Post(page, url.Values{"csrf": {tok}, "base_domain": {"bad domain"}, "nameservers": {"not-an-ip"}, "split": {"corp.example.com"},
		"extra_records": {"nas A fd7a::1"}, "override_local_dns": {"on"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "ドメイン名の形にしてください", "「not-an-ip」は IP アドレスではありません", "1 行目：「ドメイン ネームサーバー」", "1 行目：値は IPv4", `value="bad domain"`)
	// haas-tenant の検査の誤り（settings.<パス>）を、その欄に出す
	r = e.c.Post(page, url.Values{"csrf": {tok}, "base_domain": {"home-lab." + tu.HaaSBaseDomain}, "nameservers": {"1.1.1.1"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, `id="base_domain-error"`, "親や子のドメインにはできません")
	if e.h.Instance(home).Status != "running" {
		t.Error("saved despite errors")
	}
}

func TestOIDCSecretIsWriteOnly(t *testing.T) {
	e := loggedIn(t)
	e.h.Mu(func() { e.h.RateWindow = 0 }) // この試験では続けて保存する（30 秒の制限は別の試験で確かめる）
	page := inst(home, "/oidc")
	r := e.c.Get(page).Expect(t, 200)
	r.Contains(t, "https://home-lab."+tu.HaaSBaseDomain+"/oidc/callback", "まだ設定していません")
	tok := e.c.CSRF(page)
	// 有効にするのに、シークレットが無ければ断る。入力したシークレットは画面に戻さない
	r = e.c.Post(page, url.Values{"csrf": {tok}, "enabled": {"on"}, "issuer": {"http://login.example.com"}, "client_id": {"hs"},
		"client_secret": {"typed-secret"}, "scope": {"profile email"}, "pkce_method": {"S256"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "https:// で始まる URL", "openid を含めてください")
	r.NotContains(t, "typed-secret")
	r = e.c.Post(page, url.Values{"csrf": {tok}, "enabled": {"on"}, "issuer": {"https://login.example.com"}, "client_id": {"hs"},
		"scope": {"openid profile email"}, "pkce_method": {"S256"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "クライアントシークレットを入力してください")
	e.c.Post(page, url.Values{"csrf": {tok}, "enabled": {"on"}, "issuer": {"https://login.example.com"}, "client_id": {"hs"},
		"client_secret": {"typed-secret"}, "scope": {"openid profile email"}, "pkce": {"on"}, "pkce_method": {"S256"},
		"allowed_domains": {"example.com"}, "extra_params": {"prompt=select_account"}}).Expect(t, http.StatusSeeOther)
	if it := e.h.Instance(home); it.ClientSecret != "typed-secret" || it.Status != "updating" {
		t.Errorf("secret: %q %s", it.ClientSecret, it.Status)
	}
	if strings.Contains(e.logs.String(), "typed-secret") {
		t.Error("secret in logs")
	}
	// 設定済みなら、空のまま保存しても送らない（今の値が残る）
	e.h.Mu(func() { e.h.Instances[home].Status = "running" })
	{
		g := e.c.Get(page).Expect(t, 200)
		g.Contains(t, "設定済み（変えるときだけ入力）")
		g.NotContains(t, "typed-secret")
	}
	e.c.Post(page, url.Values{"csrf": {tok}, "enabled": {"on"}, "issuer": {"https://login.example.com"}, "client_id": {"hs2"},
		"scope": {"openid"}, "pkce_method": {"S256"}}).Expect(t, http.StatusSeeOther)
	c := e.h.CallsTo("/settings")
	if _, ok := c[len(c)-1].Body["settings"].(map[string]any)["oidc"].(map[string]any)["client_secret"]; ok {
		t.Error("empty secret was sent")
	}
	if e.h.Instance(home).ClientSecret != "typed-secret" {
		t.Error("secret was lost")
	}
}

const sampleYAML = `server_url: https://old.example.com
listen_addr: 0.0.0.0:443
dns:
  magic_dns: true
  base_domain: imported.tailnet.internal
  nameservers:
    global:
      - 9.9.9.9
  extra_records_path: /etc/headscale/records.json
oidc:
  issuer: https://login.example.com
  client_id: headscale
  client_secret: from-yaml-secret
policy:
  path: /etc/headscale/acl.hujson
foo: bar
`

func TestConfigImportAndExport(t *testing.T) {
	e := loggedIn(t)
	page := inst(home, "/config")
	r := e.c.Get(page).Expect(t, 200)
	r.Contains(t, "server_url: https://home-lab."+tu.HaaSBaseDomain, `data-testid="config-download"`)
	d := e.c.Get(inst(home, "/config.yaml")).Expect(t, 200)
	if !strings.Contains(d.Header.Get("Content-Disposition"), `filename="home-lab-config.yaml"`) || !strings.Contains(d.Body, "magic_dns: true") {
		t.Errorf("download: %v %.100s", d.Header, d.Body)
	}
	tok := e.c.CSRF(page)
	r = e.c.Post(inst(home, "/config/import"), url.Values{"csrf": {tok}, "config_yaml": {sampleYAML}}).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="import-preview"`, "imported.tailnet.internal", "9.9.9.9", `data-reason="fixed"`, `data-reason="unsupported"`,
		`data-reason="unknown"`, `data-reason="secret"`, "policy.path", `data-testid="secret-note"`, `data-testid="config-save"`)
	// シークレットは取り込まないので、値を伏せてから haas-tenant に送り、画面（入力欄と保存のフォームの hidden）にも戻さない
	if strings.Contains(r.Body, "from-yaml-secret") || !strings.Contains(r.Body, "client_secret: &#34;********&#34;") {
		t.Errorf("secret was echoed back: %v", strings.Contains(r.Body, "from-yaml-secret"))
	}
	r.Contains(t, `data-path="oidc.issuer"`, `data-reason="secret"`, "oidc.client_secret")
	for _, c := range e.h.CallsTo("/settings/import") {
		if strings.Contains(c.Body["config_yaml"].(string), "from-yaml-secret") {
			t.Error("secret was sent to haas-tenant")
		}
	}
	if e.h.Instance(home).Status != "running" {
		t.Error("import saved")
	}
	// YAML の誤り
	e.c.Post(inst(home, "/config/import"), url.Values{"csrf": {tok}, "config_yaml": {"dns:\n\tmagic_dns: true"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "タブは使えません")
	e.c.Post(inst(home, "/config/import"), url.Values{"csrf": {tok}, "config_yaml": {""}}).Expect(t, http.StatusUnprocessableEntity)
	// 保存
	r = e.c.Post(inst(home, "/config"), url.Values{"csrf": {tok}, "config_yaml": {sampleYAML}}).Expect(t, http.StatusSeeOther)
	it := e.h.Instance(home)
	// OIDC は無効の状態で取り込む（シークレットが無いので、有効のままだと保存の検査で必ず断られる）
	oidc := it.Settings["oidc"].(map[string]any)
	if it.Status != "updating" || it.Settings["dns"].(map[string]any)["base_domain"] != "imported.tailnet.internal" || it.ClientSecret != "" ||
		oidc["enabled"] != false || oidc["issuer"] != "https://login.example.com" {
		t.Errorf("saved: %s %v %v %q", it.Status, it.Settings["dns"], oidc, it.ClientSecret)
	}
	if c := e.h.CallsTo("/settings/import"); c[len(c)-1].Body["headscale_id"] != "home-lab" {
		t.Errorf("import body: %v", c[len(c)-1].Body)
	}
}

func TestApplication(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	// 空き確認
	j := e.c.GetJSON("/api/headscale-ids/derp").Expect(t, 200)
	j.Contains(t, `"reason":"reserved"`)
	e.c.GetJSON("/api/headscale-ids/office-vpn").Expect(t, 200).Contains(t, `"reason":"taken"`)
	e.c.GetJSON("/api/headscale-ids/new-mesh").Expect(t, 200).Contains(t, `"available":true`)
	// 取り込みの下書き（申請はしない）
	r := e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"preview"}, "headscale_id": {"new-mesh"}, "config_yaml": {sampleYAML}}).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="import-preview"`, "imported.tailnet.internal", `value="new-mesh"`)
	// 入力の誤り
	r = e.c.Post("/instances/new", url.Values{"csrf": {tok}, "headscale_id": {"tailscale"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "予約されています")
	r = e.c.Post("/instances/new", url.Values{"csrf": {tok}, "headscale_id": {"office-vpn"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, "この Headscale ID はすでに使われています")
	// 設定ファイルの中身の誤りは、設定ファイルの欄に出す
	r = e.c.Post("/instances/new", url.Values{"csrf": {tok}, "headscale_id": {"new-mesh"}, "config_yaml": {"dns:\n  base_domain: new-mesh." + tu.HaaSBaseDomain + "\n"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, `id="config_yaml-error"`, "ベースドメイン")
	// 申請（取り込んだ設定を送る）
	r = e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"create"}, "headscale_id": {"New-Mesh"}, "config_yaml": {sampleYAML}, "note": {"検証用"}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "new-mesh の申請を受け付けました")
	c := e.h.CallsTo("/v1/instances")
	var body map[string]any
	for _, x := range c {
		if x.Method == http.MethodPost && x.Path == "/v1/instances" {
			body = x.Body
		}
	}
	if body["headscale_id"] != "new-mesh" || body["owner_id"] != satoID || body["settings"] == nil {
		t.Errorf("create body: %v", body)
	}
	// 設定ファイルが無ければ settings を送らない（Enter で「確かめる」が押されても申請になる）
	e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"preview"}, "headscale_id": {"plain-mesh"}}).Expect(t, http.StatusSeeOther)
	for _, x := range e.h.CallsTo("/v1/instances") {
		if x.Method == http.MethodPost && x.Body["headscale_id"] == "plain-mesh" && x.Body["settings"] != nil {
			t.Error("settings sent without config")
		}
	}
}

func TestCSRFRejected(t *testing.T) {
	e := loggedIn(t)
	for _, p := range []string{inst(office, "/users"), inst(office, "/keys"), inst(office, "/acl"), inst(office, "/dns"), inst(office, "/apikeys")} {
		e.c.Post(p, url.Values{"name": {"x"}, "expiration": {"24h"}, "policy": {"{}"}}).Expect(t, http.StatusForbidden)
		e.c.Post(p, url.Values{"csrf": {"forged"}, "name": {"x"}}).Expect(t, http.StatusForbidden)
	}
	if n := len(e.h.CallsTo("/hs/")); n != 0 {
		t.Errorf("haas-control called %d times", n)
	}
	// 同じポータルでも、別の利用者のセッションの CSRF トークンは通らない（トークンはセッションに結びつけてある）
	other := tu.NewClient(t, e.portal.URL)
	other.MustLogin(fakeupstream.TanakaID)
	tok := other.CSRF("/instances")
	e.c.Post(inst(office, "/users"), url.Values{"csrf": {tok}, "name": {"x"}}).Expect(t, http.StatusForbidden)
}

// NaaS と HaaS の利用者ポータルは、同じ鍵を使っても、セッションの Cookie と CSRF トークンを互いに使えない
// （Cookie の名前と、暗号化と CSRF の鍵を導く用途の名前が製品ごとに違う）。
func TestSessionAndCSRFAreSeparatedByProduct(t *testing.T) {
	f, up := tu.Upstream(t)
	h, hs := tu.HaaSUpstream(t)
	_ = h
	naas := tu.StartPortal(t, f, up.URL, web.PortalUser, nil, func(s *web.Server) http.Handler {
		return userportal.New(s, api.NewTenant(up.URL, tu.Tokens.TenantUser, nil)).Handler()
	})
	// HaaS のポータルにも、わざと NaaS と同じセッションの鍵を使う
	haas := tu.StartHaaSPortal(t, f, up.URL, func(o *web.Options) { o.SessionKey = []byte(tu.SessionKeyV) }, func(s *web.Server) http.Handler {
		return haasportal.New(s, haasapi.NewTenant(hs.URL, tu.HaaSTokens.User, nil), haasapi.NewControl(hs.URL, tu.HaaSTokens.ControlUser, nil)).Handler()
	})
	nc := tu.NewClient(t, naas.URL)
	nc.MustLogin(satoID)
	naasSession := nc.Cookie("naas_session")
	naasCSRF := nc.CSRF("/instances")
	if naasSession == "" {
		t.Fatal("no NaaS session")
	}
	// NaaS のセッションの値を、HaaS の Cookie の名前で送っても、HaaS ではログインしていない扱い
	hc := tu.NewClient(t, haas.URL)
	u, _ := url.Parse(haas.URL)
	hc.HTTP.Jar.SetCookies(u, []*http.Cookie{{Name: "haas_session", Value: naasSession, Path: "/"}, {Name: "naas_session", Value: naasSession, Path: "/"}})
	r := hc.Get("/instances")
	if r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
		t.Errorf("NaaS session accepted by HaaS: %d %q", r.Status, r.Location)
	}
	// HaaS にログインしても、NaaS の CSRF トークンは通らない
	hc.MustLogin(satoID)
	hc.Post(inst(office, "/users"), url.Values{"csrf": {naasCSRF}, "name": {"x"}}).Expect(t, http.StatusForbidden)
	if haasCSRF := hc.CSRF("/instances"); haasCSRF == naasCSRF {
		t.Error("CSRF tokens are the same across products")
	}
}

// ログインが切れた状態の操作は行わず、ログインし直したあとの元の画面でお知らせを出す。
func TestExpiredSessionPosts(t *testing.T) {
	e := loggedIn(t)
	cases := []struct{ page, path string }{
		{inst(office, "/users"), inst(office, "/users")},
		{inst(office, "/keys"), inst(office, "/keys")},
		{inst(office, "/acl"), inst(office, "/acl")},
		{inst(office, "/dns"), inst(office, "/dns")},
	}
	for _, c := range cases {
		tok := e.c.CSRF(c.page)
		before := len(e.h.CallsTo("/hs/"))
		e.f.RevokeTokens(satoID)
		r := e.c.Submit(c.page, c.path, url.Values{"csrf": {tok}, "name": {"zed"}, "expiration": {"24h"}, "tags": {"tag:x"}, "policy": {`{"acls":[]}`},
			"base_domain": {"x.tailnet.internal"}}).Expect(t, http.StatusSeeOther)
		if r.Location != "/login?next="+url.QueryEscape(c.page) {
			t.Errorf("%s: location %q", c.path, r.Location)
		}
		if strings.Contains(r.SetCookies(), "haas_draft=") {
			t.Errorf("%s: draft saved", c.path)
		}
		if n := len(e.h.CallsTo("/hs/")); n != before {
			t.Errorf("%s: haas-control called while logged out", c.path)
		}
		e.c.Login(satoID, c.page)
		e.c.Get(c.page).Expect(t, 200).Contains(t, `data-flash="session_expired"`)
	}
	if e.h.Instance(office).Status != "running" {
		t.Error("settings changed while logged out")
	}
	// 申請は ID と連絡を預かって戻す（設定ファイルは預からない）。64KiB を超える設定ファイルを貼っていても戻す
	big := sampleYAML + "# " + strings.Repeat("x", 200<<10) + "\n"
	tok := e.c.CSRF("/instances/new")
	e.f.RevokeTokens(satoID)
	r := e.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "headscale_id": {"kept-mesh"}, "note": {"メモ"}, "config_yaml": {big}})
	if !strings.Contains(r.SetCookies(), "haas_draft=") || !strings.Contains(r.SetCookies(), "haas_flash=session_expired_draft_haas") {
		t.Fatalf("draft not saved: %s", r.SetCookies())
	}
	e.c.Login(satoID, "/instances/new")
	g := e.c.Get("/instances/new").Expect(t, 200)
	g.Contains(t, `value="kept-mesh"`, "メモ", `data-flash="session_expired_draft_haas"`, "設定ファイルは預からない")
	g.NotContains(t, "from-yaml-secret")

	// 本文が経路の上限を超えて読めなかったときは、何も預からず「戻しました」とも言わない
	tok = e.c.CSRF("/instances/new")
	e.f.RevokeTokens(satoID)
	huge := strings.Repeat("y", 2<<20)
	r = e.c.Submit("/instances/new", "/instances/new", url.Values{"csrf": {tok}, "headscale_id": {"lost-mesh"}, "config_yaml": {huge}})
	if strings.Contains(r.SetCookies(), "haas_draft=") || !strings.Contains(r.SetCookies(), "haas_flash=session_expired;") {
		t.Errorf("unreadable body: %s", r.SetCookies())
	}
}

func TestTabsStoppedUnlessRunning(t *testing.T) {
	e := loggedIn(t)
	for _, id := range []string{edge, test, fakeupstream.HBranch, fakeupstream.HOld} {
		for _, p := range []string{"/users", "/nodes", "/keys", "/acl", "/dns", "/oidc", "/apikeys", "/config"} {
			if r := e.c.Get(inst(id, p)); r.Status != http.StatusSeeOther || r.Location != inst(id, "") {
				t.Errorf("%s%s: %d %q", id, p, r.Status, r.Location)
			}
		}
	}
	e.c.Get(inst(edge, "")).Expect(t, 200).NotContains(t, `data-testid="tabs"`)
	e.c.Get(inst(test, "")).Expect(t, 200).Contains(t, `data-testid="tabs"`, `aria-disabled="true"`)
	if n := len(e.h.CallsTo("/hs/")); n != 0 {
		t.Errorf("haas-control called %d times", n)
	}
	// 状態が変わった直後に haas-control が not_running を返したら、概要へ戻す
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/users"] = fakeupstream.FakeError{Status: 409, Code: "not_running"}
	})
	r := e.c.Get(inst(office, "/users")).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "いまの状態ではこの操作はできません")
}

func TestHeadscaleUnreachable(t *testing.T) {
	e := loggedIn(t)
	e.h.Mu(func() { e.h.Unreachable[office] = true })
	for _, p := range []string{"/users", "/nodes", "/keys", "/acl", "/apikeys"} {
		e.c.Get(inst(office, p)).Expect(t, http.StatusBadGateway).Contains(t, `data-testid="hs-unavailable"`, `data-testid="tabs"`)
	}
	tok := e.c.CSRF(inst(office, ""))
	e.c.Post(inst(office, "/users"), url.Values{"csrf": {tok}, "name": {"zed"}}).Expect(t, http.StatusBadGateway)
}

func TestDeleteAndExtend(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF(inst(home, ""))
	e.c.Post(inst(home, "/delete"), url.Values{"csrf": {tok}, "confirm": {"nope"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "Headscale ID と一致しません")
	before := *e.h.Instance(home).ExpiresAt
	r := e.c.Post(inst(home, "/extend"), url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "有効期限を")
	if !e.h.Instance(home).ExpiresAt.After(before) {
		t.Error("not extended")
	}
	// 期限まで遠いものは延長できない
	r = e.c.Post(inst(office, "/extend"), url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "まだ延長できません")
	r = e.c.Post(inst(home, "/delete"), url.Values{"csrf": {tok}, "confirm": {"home-lab"}}).Expect(t, http.StatusSeeOther)
	if r.Location != "/instances" || e.h.Instance(home).Status != "deleting" {
		t.Errorf("delete: %q %s", r.Location, e.h.Instance(home).Status)
	}
	// 期限切れで削除されたものは理由を見せる
	e.c.Get(inst(fakeupstream.HGone, "")).Expect(t, 200).Contains(t, `data-testid="expired"`)
}

func TestEveryRouteRequiresLoginByDefault(t *testing.T) {
	e := setup(t)
	routes := haasportal.New(e.portal.Server, nil, nil).Routes()
	public := map[string]bool{
		"GET /healthz": true, "GET /readyz": true, "GET /static/": true, "GET /{$}": true, "GET /login": true,
		"GET /auth/callback": true, "GET /logout": true, "POST /logout": true,
		"GET /signup": true, "GET /account": true, "GET /forgot": true,
	}
	for _, rt := range routes {
		if rt.Public != public[rt.Pattern] {
			t.Errorf("%s: public=%v", rt.Pattern, rt.Public)
		}
		if rt.Public {
			continue
		}
		method, path, _ := strings.Cut(rt.Pattern, " ")
		for _, k := range []string{"{id}", "{uid}", "{nid}", "{kid}", "{prefix}"} {
			path = strings.ReplaceAll(path, k, "x")
		}
		var r tu.Resp
		if method == http.MethodPost {
			r = e.c.Post(path, url.Values{"csrf": {"x"}})
		} else {
			r = e.c.Get(path)
		}
		switch {
		case strings.HasPrefix(path, "/api/"):
			if r.Status != http.StatusUnauthorized {
				t.Errorf("%s: %d", rt.Pattern, r.Status)
			}
		case r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login"):
			t.Errorf("%s: %d %q", rt.Pattern, r.Status, r.Location)
		}
	}
	if len(routes) < 45 {
		t.Errorf("routes: %d", len(routes))
	}
	if n := len(e.h.CallLog()); n != 0 {
		t.Errorf("upstream called without login: %v", e.h.CallLog())
	}
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// OIDC を含む設定ファイルを取り込んでも、申請できる（OIDC は無効の状態で取り込み、その旨を案内する）。
// 偽の haas-tenant も実物と同じく、シークレットの無いまま OIDC を有効にした settings は断る。
func TestApplicationWithOIDCConfig(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	r := e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"preview"}, "headscale_id": {"oidc-mesh"}, "config_yaml": {sampleYAML}}).Expect(t, http.StatusOK)
	r.Contains(t, `data-testid="secret-note"`, "OIDC は無効の状態で取り込みます")
	r = e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"create"}, "headscale_id": {"oidc-mesh"}, "config_yaml": {sampleYAML}}).Expect(t, http.StatusSeeOther)
	var created fakeupstream.HInstance
	e.h.Mu(func() {
		for _, it := range e.h.Instances {
			if it.HeadscaleID == "oidc-mesh" {
				created = *it
			}
		}
	})
	if o := created.Settings["oidc"].(map[string]any); o["enabled"] != false || o["issuer"] != "https://login.example.com" {
		t.Errorf("oidc: %v", o)
	}
	// 偽物の検査：有効でシークレットが無ければ 422（fields は settings.oidc.client_secret）
	tenant := haasapi.NewTenant(e.hsURL, tu.HaaSTokens.User, nil)
	doc := haasapi.Doc{"oidc": map[string]any{"enabled": true, "issuer": "https://login.example.com", "client_id": "x"}}
	_, err := tenant.CreateInstance(t.Context(), haasapi.CreateInput{HeadscaleID: "bad-oidc", OwnerID: satoID, OwnerEmail: "a@example.net", OwnerName: "a", Settings: doc})
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Fields["settings.oidc.client_secret"] == "" {
		t.Errorf("create without secret: %v", err)
	}
	if _, err := tenant.PutSettings(t.Context(), home, satoID, "user", doc); api.CodeOf(err) != "validation_failed" {
		t.Errorf("put without secret: %v", err)
	}
}

func TestImportRejectsAnchorsAndDuplicates(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF(inst(home, "/config"))
	for _, y := range []string{"base: &b\n  magic_dns: true\ndns: *b\n", "dns:\n  <<: {}\n", "dns:\n  magic_dns: true\n  magic_dns: false\n"} {
		r := e.c.Post(inst(home, "/config/import"), url.Values{"csrf": {tok}, "config_yaml": {y}}).Expect(t, http.StatusUnprocessableEntity)
		r.Contains(t, `id="config_yaml-error"`)
	}
}

// 運営用の API キーが無効なら、タブに案内と「接続を直す」を出し、押すと settings を変えずに作り直す。
func TestOperatorKeyRejectedAndRepair(t *testing.T) {
	e := loggedIn(t)
	e.h.Mu(func() { e.h.OperatorKeyRejected[office] = true })
	for _, p := range []string{"/users", "/nodes", "/keys", "/acl", "/apikeys"} {
		r := e.c.Get(inst(office, p)).Expect(t, http.StatusBadGateway)
		r.Contains(t, `data-testid="operator-key-rejected"`, `action="/instances/`+office+`/repair"`, "数十秒")
		r.NotContains(t, `data-testid="hs-unavailable"`)
	}
	// 操作の POST でも同じ案内を出す（キーが作り直されるまで、すべての hs の経路が断る）
	tok := e.c.CSRF(inst(office, ""))
	r := e.c.Post(inst(office, "/users"), url.Values{"csrf": {tok}, "name": {"zed"}}).Expect(t, http.StatusBadGateway)
	r.Contains(t, `data-testid="operator-key-rejected"`)
	before := e.h.Instance(office).Settings
	r = e.c.Post(inst(office, "/repair"), url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "接続を直すため、Headscale を作り直しています", `data-testid="updating"`)
	it := e.h.Instance(office)
	if it.Status != "updating" || fmt.Sprint(it.Settings) != fmt.Sprint(before) || e.h.OperatorKeyRejected[office] {
		t.Errorf("repair: %s", it.Status)
	}
	var ev []fakeupstream.Event
	e.h.Mu(func() { ev = e.h.Events[office] })
	if last := ev[len(ev)-1]; last.Type != "repair_requested" || last.ActorRole != "user" || last.ActorID != satoID {
		t.Errorf("event: %+v", last)
	}
	// 稼働中でなければ受け付けない
	r = e.c.Post(inst(office, "/repair"), url.Values{"csrf": {tok}})
	e.c.Get(r.Location).Contains(t, "いまの状態ではこの操作はできません")
}

// 設定の変更と作り直しは、前の受け付けから 30 秒は断られる（待つ秒数を出す）。中身が今と同じなら再起動しない。
func TestSettingsRateLimitAndUnchanged(t *testing.T) {
	e := loggedIn(t)
	page := inst(home, "/dns")
	tok := e.c.CSRF(page)
	// 今と同じ内容で保存：ジョブを積まず、変更が無いことを知らせる
	form := url.Values{"csrf": {tok}, "magic_dns": {"on"}, "base_domain": {"home-lab.tailnet.internal"}, "nameservers": {"1.1.1.1"}}
	r := e.c.Post(page, form).Expect(t, http.StatusSeeOther)
	if r.Location != page || e.h.Instance(home).Status != "running" {
		t.Fatalf("unchanged: %q %s", r.Location, e.h.Instance(home).Status)
	}
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "いまの設定と同じため、変更はありません")
	// 変更を受け付けた直後の 2 回目は 429（終わったことにして running に戻しても、30 秒は断る）
	form.Set("nameservers", "9.9.9.9")
	e.c.Post(page, form).Expect(t, http.StatusSeeOther)
	e.h.Mu(func() { e.h.Instances[home].Status = "running"; e.h.Instances[home].QueuePosition = 0 })
	form.Set("nameservers", "8.8.8.8")
	r = e.c.Post(page, form).Expect(t, http.StatusTooManyRequests)
	r.Contains(t, `data-code="too_many_requests"`, "あと 30 秒ほど待ってから", `8.8.8.8`)
	r = e.c.Post(inst(home, "/repair"), url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "あと 30 秒ほど待ってから")
}

// キーを作った直後に一覧を読めなくても、作ったキーは必ず見せる。
func TestCreatedKeyShownWhenListFails(t *testing.T) {
	e := loggedIn(t)
	var lab string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { lab = hs.Users[1].ID })
	tok := e.c.CSRF(inst(office, "/keys"))
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/preauthkeys"] = fakeupstream.FakeError{Status: 502, Code: "upstream_unavailable"}
	})
	r := e.c.Post(inst(office, "/keys"), url.Values{"csrf": {tok}, "user_id": {lab}, "expiration": {"24h"}}).Expect(t, http.StatusOK)
	var key string
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { key = hs.PreAuthKeys[len(hs.PreAuthKeys)-1].Key })
	r.Contains(t, `data-testid="created-key"`, key, `data-testid="list-failed"`)
	e.h.Mu(func() {
		e.h.FailNext["GET /v1/instances/:id/hs/apikeys"] = fakeupstream.FakeError{Status: 502, Code: "upstream_unavailable"}
	})
	r = e.c.Post(inst(office, "/apikeys"), url.Values{"csrf": {tok}, "expiration": {"720h"}}).Expect(t, http.StatusOK)
	e.h.Headscale(office, func(hs *fakeupstream.Headscale) { key = hs.APIKeys[len(hs.APIKeys)-1].Key })
	r.Contains(t, `data-testid="created-key"`, key, `data-testid="list-failed"`)
}

// 操作だけが operator_key_rejected で断られたとき（一覧は読めた）も、フォームの知らせと「接続を直す」を出す。
func TestOperatorKeyRejectedOnPost(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF(inst(home, "/users"))
	e.h.Mu(func() {
		e.h.FailNext["POST /v1/instances/:id/hs/users"] = fakeupstream.FakeError{Status: 502, Code: "operator_key_rejected"}
	})
	r := e.c.Post(inst(home, "/users"), url.Values{"csrf": {tok}, "name": {"zed"}}).Expect(t, http.StatusBadGateway)
	r.Contains(t, `data-code="operator_key_rejected"`, `data-testid="operator-key-rejected"`, `value="zed"`)
}

// DNS の入力の誤りのあとも、追加のレコードの入力例は保存済みのベースドメインから作る（誤った入力から作らない）。
func TestDNSPlaceholderUsesSavedBase(t *testing.T) {
	e := loggedIn(t)
	page := inst(office, "/dns")
	tok := e.c.CSRF(page)
	r := e.c.Post(page, url.Values{"csrf": {tok}, "base_domain": {"bad domain!"}, "nameservers": {"1.1.1.1"}}).Expect(t, http.StatusUnprocessableEntity)
	r.Contains(t, `placeholder="nas.office.tailnet.internal A 100.64.0.5"`)
	r.NotContains(t, `placeholder="nas.bad domain!`)
}

// 申請の画面の設定ファイルの誤りは、ほかの欄と同じく説明の上に出す。
func TestApplicationConfigErrorAboveHint(t *testing.T) {
	e := loggedIn(t)
	tok := e.c.CSRF("/instances/new")
	r := e.c.Post("/instances/new", url.Values{"csrf": {tok}, "action": {"preview"}, "headscale_id": {"x-mesh"}, "config_yaml": {"dns:\n\tmagic_dns: true"}}).Expect(t, http.StatusUnprocessableEntity)
	if i, j := strings.Index(r.Body, `id="config_yaml-error"`), strings.Index(r.Body, `id="config_yaml-hint"`); i < 0 || j < 0 || i > j {
		t.Errorf("error %d, hint %d", i, j)
	}
}

// 待つ時間（Retry-After。最大 1 日）は、60 秒以上なら分か時間で出す（「あと 86400 秒」にしない）。
func TestSettingsRateLimitLongWait(t *testing.T) {
	for _, c := range []struct {
		window time.Duration
		want   string
	}{{59 * time.Second, "あと 59 秒ほど待ってから"}, {90 * time.Second, "あと 2 分ほど待ってから"}, {time.Hour, "あと 60 分ほど待ってから"},
		{24 * time.Hour, "あと 24 時間ほど待ってから"}} {
		e := loggedIn(t)
		e.h.Mu(func() { e.h.RateWindow = c.window })
		page := inst(home, "/dns")
		tok := e.c.CSRF(page)
		form := url.Values{"csrf": {tok}, "magic_dns": {"on"}, "base_domain": {"home-lab.tailnet.internal"}, "nameservers": {"9.9.9.9"}}
		e.c.Post(page, form).Expect(t, http.StatusSeeOther)
		e.h.Mu(func() { e.h.Instances[home].Status = "running"; e.h.Instances[home].QueuePosition = 0 })
		form.Set("nameservers", "8.8.8.8")
		r := e.c.Post(page, form).Expect(t, http.StatusTooManyRequests)
		r.Contains(t, c.want)
		if c.window >= time.Minute {
			r.NotContains(t, " 秒ほど待ってから") // 60 秒以上は秒数をそのまま出さない
		}
		r = e.c.Post(inst(home, "/repair"), url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
		e.c.Get(r.Location).Contains(t, c.want)
	}
}
