package adminportal_test

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/adminportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

const (
	adminID  = fakeupstream.AdminID
	admin2ID = fakeupstream.Admin2ID
	satoID   = fakeupstream.SatoID
	tanakaID = fakeupstream.TanakaID
	pending  = "01JINST000000000CAMPUSNETX"
	failed   = "01JINST00000000000EDGELABX"
	running  = "01JINST00000000000LABTOKYO"
	fukuoka  = "01JINST00000000000LABFUKUO" // プラグインの変更に失敗
	sendai   = "01JINST00000000000LABSENDA"
	expired  = "01JINST00000000000EXPIREDX"
)

type env struct {
	f      *fakeupstream.Fake
	c      *tu.Client
	portal *tu.Portal
}

func setup(t *testing.T) env {
	t.Helper()
	f, up := tu.Upstream(t)
	tenant := api.NewTenant(up.URL, tu.Tokens.TenantAdmin, nil)
	authAdmin := api.NewAuthAdmin(up.URL, tu.Tokens.AuthAdmin, nil)
	notifier := api.NewNotifier(up.URL, tu.Tokens.Notifier, nil)
	p := tu.StartPortal(t, f, up.URL, web.PortalAdmin, nil, func(s *web.Server) http.Handler {
		s.Ready = adminportal.ReadyCheck(s.OIDC, authAdmin, tenant, notifier)
		return adminportal.New(s, tenant, authAdmin, notifier).Handler()
	})
	return env{f: f, c: tu.NewClient(t, p.URL), portal: p}
}

func admin(t *testing.T) env {
	e := setup(t)
	e.c.MustLogin(adminID)
	return e
}

func TestRequiresAdminLogin(t *testing.T) {
	e := setup(t)
	for _, p := range []string{"/", "/instances", "/users", "/plugins", "/mail", "/instances/" + pending} {
		r := e.c.Get(p).Expect(t, http.StatusSeeOther)
		if !strings.HasPrefix(r.Location, "/login") {
			t.Errorf("%s -> %q", p, r.Location)
		}
	}
	e.c.Get("/readyz").Expect(t, 200)
}

func TestAdminLoginFlow(t *testing.T) {
	e := setup(t)
	r := e.c.Login(adminID, "/users").Expect(t, http.StatusSeeOther)
	if r.Location != "/users" {
		t.Errorf("after login: %q", r.Location)
	}
	if !strings.Contains(r.SetCookies(), "naas_admin_session=") {
		t.Error("admin cookie not set")
	}
	e.c.Get("/").Expect(t, 200).Contains(t, "承認待ち", fakeupstream.DemoAdmin)
}

func TestNoGroupIsRefused(t *testing.T) {
	// auth 側の required_group を外しても、portal 側で止める
	e := setup(t)
	e.f.AddClient(fakeupstream.AdminClientID, fakeupstream.OIDCClient{
		Secret: tu.AdminSecret, RedirectURIs: []string{e.portal.URL + "/auth/callback"}, PostLogoutURIs: []string{e.portal.URL + "/login"},
	})
	r := e.c.Login(satoID, "")
	r.Expect(t, http.StatusForbidden).Contains(t, "管理者の権限がありません", e.f.Issuer()+"/logout?rp=")
	if strings.Contains(r.SetCookies(), "naas_admin_session=") && !strings.Contains(r.SetCookies(), "naas_admin_session=;") {
		t.Errorf("session issued: %s", r.SetCookies())
	}
	e.c.Get("/").Expect(t, http.StatusSeeOther)
}

func TestGroupRemovedWhileLoggedIn(t *testing.T) {
	e := admin(t)
	e.c.Get("/").Expect(t, 200)
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{} })
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }
	e.c.GetJSON("/instances/status").Expect(t, http.StatusForbidden)
	// セッションは消したので、次はログインへ
	e.c.Get("/users").Expect(t, http.StatusSeeOther)
	e2 := admin(t)
	e2.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{} })
	// 時刻は 2 回目のログインのあとに決める（遅い機械でも、ログインの確認結果の 30 秒を必ず過ぎるように）
	later = time.Now().Add(31 * time.Second)
	e2.portal.Server.Now = func() time.Time { return later }
	e2.c.Get("/users").Expect(t, http.StatusForbidden).Contains(t, "管理者の権限がありません")
}

func TestLogout(t *testing.T) {
	e := admin(t)
	r := e.c.PostForm("/", "/logout", nil).Expect(t, http.StatusSeeOther)
	u, _ := url.Parse(r.Location)
	if u.Path != "/end_session" || u.Query().Get("post_logout_redirect_uri") != e.portal.URL+"/login" || u.Query().Has("id_token_hint") {
		t.Errorf("logout location: %q", r.Location)
	}
	if len(e.f.TokensOf(adminID)) != 0 {
		t.Error("access token was not revoked")
	}
	e.c.Get(r.Location).Expect(t, http.StatusFound)
	e.c.Get("/").Expect(t, http.StatusSeeOther)
}

func TestQueueApproveReject(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/").Expect(t, 200)
	r.Contains(t, "campus-net", "ix-lab", "home-net", "鈴木 亮", "Topology Views、QR Code", "大学の研究室")
	r.Contains(t, `data-testid="jobs"`, "処理中", "待ち", `data-testid="approve-hint"`, "順番待ち")
	r.NotContains(t, `data-testid="capacity"`) // 上限が無ければ出さない

	e.c.Post("/instances/"+pending+"/approve", url.Values{}).Expect(t, http.StatusForbidden)
	if e.f.Instance(pending).Status != "pending" {
		t.Fatal("approved without csrf")
	}
	r = e.c.PostForm("/", "/instances/"+pending+"/approve", url.Values{"back": {"/"}})
	if r.Status != http.StatusSeeOther || r.Location != "/" {
		t.Fatalf("approve: %d %q", r.Status, r.Location)
	}
	if e.f.Instance(pending).Status != "approved" {
		t.Errorf("status = %s", e.f.Instance(pending).Status)
	}
	e.c.Get("/").Contains(t, "campus-net を承認しました")
	e.c.PostForm("/", "/instances/"+pending+"/approve", url.Values{"back": {"/"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/").Contains(t, "いまの状態ではこの操作はできません")

	ix := "01JINST00000000000IXLABXYZ"
	e.c.PostForm("/", "/instances/"+ix+"/reject", url.Values{"reason": {"  "}, "back": {"/"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/").Contains(t, "却下の理由を入力してください")
	e.c.PostForm("/", "/instances/"+ix+"/reject", url.Values{"reason": {"用途を教えてください"}, "back": {"https://evil.example"}}).Expect(t, http.StatusSeeOther)
	if got := e.f.Instance(ix); got.Status != "rejected" || got.RejectReason != "用途を教えてください" {
		t.Errorf("reject: %+v", got)
	}
	// どの操作も tenant の管理向けのトークンで、actor_role=admin を付ける
	for _, c := range e.f.CallsTo("/v1/instances/") {
		if c.Method == http.MethodPost && (c.Caller != fakeupstream.CallerTenantAdmin || c.Body["actor_role"] != "admin" || c.Body["actor_id"] != adminID) {
			t.Errorf("%s by %s body=%v", c, c.Caller, c.Body)
		}
	}
}

func TestCapacity(t *testing.T) {
	e := admin(t)
	e.f.Mu(func() { e.f.MaxTotal = 30 })
	e.c.Get("/").Expect(t, 200).Contains(t, `data-testid="capacity"`, "稼働数", "/ 30")
	// 上限に達しているとき
	e.f.Mu(func() { e.f.MaxTotal = 1 })
	r := e.c.Get("/").Expect(t, 200)
	r.Contains(t, `is-full`, "いまは承認できません")
	e.c.PostForm("/", "/instances/"+pending+"/approve", url.Values{"back": {"/"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/").Contains(t, `data-flash="capacity_exceeded"`, "上限に達しているため、承認できません")
	if e.f.Instance(pending).Status != "pending" {
		t.Error("approved over capacity")
	}
	e.c.Get("/instances/"+pending).Contains(t, "いまは承認できません")
}

func TestFailedShowsLastErrorAndRetry(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/instances/"+failed).Expect(t, 200)
	r.Contains(t, "password authentication failed", "再試行する", "履歴", "システム", "構築に失敗しました", `data-job="provision"`, "構築に失敗</span>")
	r = e.c.Get("/instances/"+fukuoka).Expect(t, 200)
	r.Contains(t, "プラグインや MCP サーバーの変更に失敗しました（元の構成には戻っていません）", "再試行すると変更をやり直します", "変更の受付", "変更に失敗")
	r.NotContains(t, "構築に失敗しました")
	e.f.Mu(func() { e.f.Instances[fukuoka].FailedJobType = "" })
	e.c.Get("/instances/"+fukuoka).Contains(t, "構築・変更・削除のいずれかに失敗しました")
	e.f.Mu(func() { e.f.Instances[fukuoka].FailedJobType = "reconfigure" })
	// 再試行の戻り先は、失敗したジョブの種類で決まる
	e.c.PostForm("/instances/"+fukuoka, "/instances/"+fukuoka+"/retry", nil).Expect(t, http.StatusSeeOther)
	if st := e.f.Instance(fukuoka).Status; st != "updating" {
		t.Errorf("retry reconfigure: %s", st)
	}
	e.c.PostForm("/instances/"+failed, "/instances/"+failed+"/retry", nil).Expect(t, http.StatusSeeOther)
	if e.f.Instance(failed).Status != "provisioning" {
		t.Errorf("status = %s", e.f.Instance(failed).Status)
	}
	e.c.Get("/instances/"+failed).Contains(t, "data-poll-url")
}

func TestInstanceDetails(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/instances/"+running).Expect(t, 200)
	r.Contains(t, `data-testid="netbox-image"`, "naas-netbox:4.3.2-0123456789ab", `data-testid="expiry"`, "30 日延長する", "利用者が自分で延長できるのは",
		web.JPDateHour(e.f.Instance(running).ExpiresAt.Add(-fakeupstream.ExtendWindow)))
	r.NotContains(t, ` disabled>`)
	// MCP サーバーの有無（有効なら URL も）
	r.Contains(t, `data-testid="mcp-state">有効`, "https://lab-tokyo."+e.f.BaseDomain+"/mcp")
	e.c.Get("/instances/"+sendai).Expect(t, 200).Contains(t, `data-testid="mcp-state"><span class="muted">無効</span>`)
	r = e.c.Get("/instances/"+sendai).Expect(t, 200)
	r.Contains(t, "プラグインや MCP サーバーの変更に失敗したため、元の構成に戻しました", "ImproperlyConfigured", "変更の巻き戻し")
	e.c.Get("/instances/"+expired).Expect(t, 200).Contains(t, "自動で削除されました", "有効期限切れ", "期限切れで削除")
	// 利用者や管理者が消したものは、期限を過ぎてから消しても期限切れとは書かない
	e.f.Mu(func() { e.f.Instances[expired].DeleteReason = "user" })
	e.c.Get("/instances/"+expired).Expect(t, 200).NotContains(t, "自動で削除されました", "期限切れで削除")
	e.c.Get("/instances/"+"01JINST0000000000BRANCH01A").Contains(t, "構築の順番を待っています")
	e.c.Get("/instances/"+"01JINST0000000000000NOCHQX").Contains(t, "有効期限の延長")
	l := e.c.Get("/instances").Expect(t, 200)
	l.Contains(t, "有効期限", "exp-warn", "exp-bad", "構築の順番待ち")
}

func TestAdminExtendAnytime(t *testing.T) {
	e := admin(t)
	before := *e.f.Instance(running).ExpiresAt
	e.c.PostForm("/instances/"+running, "/instances/"+running+"/extend", nil).Expect(t, http.StatusSeeOther)
	if got := *e.f.Instance(running).ExpiresAt; got.Sub(before) != 30*24*time.Hour {
		t.Errorf("extended by %v", got.Sub(before))
	}
	e.c.Get("/instances/"+running).Contains(t, `data-flash="extended"`)
	for _, c := range e.f.CallsTo("/v1/instances/" + running + "/extend") {
		if c.Caller != fakeupstream.CallerTenantAdmin || c.Body["actor_role"] != "admin" {
			t.Errorf("%s %v", c, c.Body)
		}
	}
}

func TestAdminDelete(t *testing.T) {
	e := admin(t)
	page := "/instances/" + running
	e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"nope"}}).Expect(t, 422).Contains(t, "一致しません")
	e.c.PostForm(page, page+"/delete", url.Values{"confirm": {"lab-tokyo"}}).Expect(t, http.StatusSeeOther)
	if e.f.Instance(running).Status != "deleting" {
		t.Errorf("status = %s", e.f.Instance(running).Status)
	}
	ev := e.f.Events[running]
	if last := ev[len(ev)-1]; last.ActorRole != "admin" || last.ActorID != adminID {
		t.Errorf("actor: %+v", last)
	}
}

func TestInstancesListAndFilter(t *testing.T) {
	e := admin(t)
	e.c.Get("/instances").Expect(t, 200).Contains(t, "noc-hq", "lab-tokyo", "田中 美咲")
	r := e.c.Get("/instances?status=failed").Expect(t, 200)
	r.Contains(t, "edge-lab")
	r.NotContains(t, "noc-hq")
	e.c.Get("/instances?q=tanaka").Contains(t, "noc-hq")
	e.c.Get("/instances/does-not-exist").Expect(t, 404)
}

func TestUsersPage(t *testing.T) {
	e := admin(t)
	r := e.c.Get("/users").Expect(t, 200)
	r.Contains(t, "tanaka@example.org", "無効にする", "有効に戻す", "管理者にする", "管理者から外す", "自分", `data-admin="true"`, "lab-staff")
	r.Contains(t, `<td class="num mono" data-testid="passkey-count">2</td>`)
	r = e.c.Get("/users?group=naas-admin").Expect(t, 200)
	r.Contains(t, "ops@naas.example")
	r.NotContains(t, "tanaka@example.org")
	for _, c := range e.f.CallsTo("/v1/users") {
		if c.Caller != fakeupstream.CallerAuthAdmin {
			t.Errorf("%s by %s", c, c.Caller)
		}
	}
	for _, c := range e.f.CallsTo("/v1/messages") {
		if c.Caller != fakeupstream.CallerNotifier {
			t.Errorf("%s by %s", c, c.Caller)
		}
	}
}

func TestUsersDisableAndGroups(t *testing.T) {
	e := admin(t)
	e.c.PostForm("/users", "/users/"+tanakaID+"/disabled", url.Values{"disabled": {"true"}, "back": {"/users?q=tanaka"}}).Expect(t, http.StatusSeeOther)
	if !e.f.User(tanakaID).Disabled {
		t.Error("not disabled")
	}
	// 管理者にする・外す（ほかのグループは残す）
	y := "01JUSER000000000000YAMAMOTO"
	e.c.PostForm("/users", "/users/"+y+"/admin", url.Values{"admin": {"true"}}).Expect(t, http.StatusSeeOther)
	if g := e.f.User(y).Groups; strings.Join(g, ",") != "lab-staff,naas-admin" {
		t.Errorf("groups after grant: %v", g)
	}
	e.c.Get("/users").Contains(t, `data-flash="admin_granted"`)
	e.c.PostForm("/users", "/users/"+y+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	if g := e.f.User(y).Groups; strings.Join(g, ",") != "lab-staff" {
		t.Errorf("groups after revoke: %v", g)
	}
	// 自分は外せない・無効にできない
	e.c.PostForm("/users", "/users/"+adminID+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="self_revoke"`)
	e.c.PostForm("/users", "/users/"+adminID+"/disabled", url.Values{"disabled": {"true"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="self_disable"`)
	if u := e.f.User(adminID); u.Disabled || len(u.Groups) != 1 {
		t.Errorf("self changed: %+v", u)
	}
	// ほかの管理者がいれば外せる
	e.c.PostForm("/users", "/users/"+admin2ID+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	if len(e.f.User(admin2ID).Groups) != 0 {
		t.Error("admin2 not revoked")
	}
}

func TestLastAdminIsProtected(t *testing.T) {
	e := admin(t)
	// ログイン中の管理者が、別の画面でグループを外された直後（portal の 30 秒のキャッシュのうち）の場面を作る。
	// いま有効な管理者は admin2 だけになる。
	e.f.Mu(func() { e.f.Users[adminID].Groups = []string{} })
	// 画面の表示はキャッシュを使うので出るが、状態を変える POST は userinfo を確かめ直すので、権限が無いとして断る
	r := e.c.Get("/users").Expect(t, 200)
	r.Contains(t, "最後の管理者")
	tok := e.c.CSRF("/users")
	e.c.Post("/users/"+admin2ID+"/admin", url.Values{"csrf": {tok}, "admin": {"false"}}).Expect(t, http.StatusForbidden).Contains(t, "管理者の権限がありません")
	// セッションは消したので、次の操作はログインへ
	e.c.Post("/users/"+admin2ID+"/disabled", url.Values{"csrf": {tok}, "disabled": {"true"}}).Expect(t, http.StatusSeeOther)
	if u := e.f.User(admin2ID); u.Disabled || len(u.Groups) != 1 {
		t.Errorf("last admin changed: %+v", u)
	}

	// 自分が auth の数え方で管理者に数えられない（メール未確認）ときも、最後の管理者（admin2）を外す・無効にする操作は断る
	e = admin(t)
	e.f.Mu(func() { e.f.Users[adminID].EmailVerified = false })
	e.c.Get("/users").Expect(t, 200).Contains(t, "最後の管理者")
	e.c.PostForm("/users", "/users/"+admin2ID+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="last_admin"`)
	e.c.PostForm("/users", "/users/"+admin2ID+"/disabled", url.Values{"disabled": {"true"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="last_admin"`)
	if u := e.f.User(admin2ID); u.Disabled || len(u.Groups) != 1 {
		t.Errorf("last admin changed: %+v", u)
	}
	for _, c := range e.f.CallsTo("/v1/users/" + admin2ID) {
		if c.Method != http.MethodGet {
			t.Errorf("auth was asked to change the last admin: %s", c)
		}
	}
}

func TestAuthLastAdminErrorIsShown(t *testing.T) {
	// portal の事前の検査を通っても、auth が 409 last_admin を返したらお知らせにする
	e := admin(t)
	e.f.Mu(func() {
		e.f.FailNext["PUT /v1/users/:id/groups"] = fakeupstream.FakeError{Status: 409, Code: "last_admin"}
	})
	e.c.PostForm("/users", "/users/"+admin2ID+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="last_admin"`, "最後の管理者は")
	e.f.Mu(func() { e.f.FailNext["PATCH /v1/users/:id"] = fakeupstream.FakeError{Status: 409, Code: "last_admin"} })
	e.c.PostForm("/users", "/users/"+admin2ID+"/disabled", url.Values{"disabled": {"true"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="last_admin"`)
}

func TestPluginsAndMail(t *testing.T) {
	e := admin(t)
	e.c.Get("/plugins").Expect(t, 200).Contains(t, "netbox_topology_views", "Topology Views", "4.2.1")
	r := e.c.Get("/mail").Expect(t, 200)
	r.Contains(t, "構築完了", "tanaka@example.org", "送信待ち", "Greylisted", "失敗", "パスキーの変更", "有効期限が近い")
	r = e.c.Get("/mail?status=failed").Expect(t, 200)
	r.Contains(t, "unverified@example.net")
	r.NotContains(t, "yamamoto@lab.example.com")
}

// 承認待ちが表示の上限を超えても、いちばん古い申請から並べ、残りの件数を出す。
func TestQueueShowsOldestFirstAndCountsTheRest(t *testing.T) {
	e := admin(t)
	base := time.Now().Add(-30 * time.Minute) // 見本の申請（40 分前より古い）より新しい
	for i := range 105 {
		e.f.AddInstance(fakeupstream.Instance{NetboxID: fmt.Sprintf("bulk-%03d", i), Status: "pending", OwnerID: tanakaID,
			CreatedAt: base.Add(time.Duration(i) * time.Second)})
	}
	r := e.c.Get("/").Expect(t, 200)
	// 見本の申請（campus-net など）は 105 件より古いので、すべて出る。新しいほうの 8 件が出ない
	r.Contains(t, "campus-net", "ix-lab", "home-net", "bulk-000", "bulk-096", `data-testid="queue-more"`, "ほかに <span class=\"mono\">8</span> 件あります")
	r.NotContains(t, "bulk-097", "bulk-104")
	if strings.Index(r.Body, "campus-net") > strings.Index(r.Body, "bulk-000") {
		t.Error("not sorted oldest first")
	}
	for _, c := range e.f.CallsTo("/v1/instances") {
		if c.Method == http.MethodGet && c.Path == "/v1/instances" && strings.Contains(c.Query, "status=pending") && !strings.Contains(c.Query, "sort=created_at_asc") {
			t.Errorf("queue without sort: %s", c.Query)
		}
	}
	// 収まるときは出さない
	e2 := admin(t)
	e2.c.Get("/").Expect(t, 200).NotContains(t, `data-testid="queue-more"`)
}

// 登録したすべての経路（POST を含む）を回し、未ログインはログインへ、naas-admin の無い人は 403 になることを確かめる。
func TestEveryRouteRequiresAdmin(t *testing.T) {
	e := admin(t)
	u, _ := url.Parse(e.portal.URL)
	var sess string
	for _, c := range e.c.HTTP.Jar.Cookies(u) {
		if c.Name == "naas_admin_session" {
			sess = c.Value
		}
	}
	if sess == "" {
		t.Fatal("no session")
	}
	// ログインしたまま naas-admin から外された人（userinfo のキャッシュが切れたあと）
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{"lab-staff"} })
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }

	tenant := api.NewTenant("http://unused.invalid", tu.Tokens.TenantAdmin, nil)
	routes := adminportal.New(e.portal.Server, tenant, nil, nil).Routes()
	public := map[string]bool{"GET /healthz": true, "GET /readyz": true, "GET /static/": true, "GET /login": true,
		"GET /auth/callback": true, "GET /logout": true, "POST /logout": true}
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(method, path, cookie string) (int, string) {
		var body *strings.Reader
		if method == http.MethodPost {
			body = strings.NewReader("csrf=x&confirm=lab-tokyo&reason=x&admin=true&disabled=true")
		} else {
			body = strings.NewReader("")
		}
		req, _ := http.NewRequest(method, e.portal.URL+path, body)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if cookie != "" {
			req.Header.Set("Cookie", "naas_admin_session="+cookie)
		}
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode, res.Header.Get("Location")
	}
	n := 0
	for _, rt := range routes {
		if rt.Public != public[rt.Pattern] {
			t.Errorf("%s: public=%v, want %v", rt.Pattern, rt.Public, public[rt.Pattern])
		}
		if rt.Public {
			continue
		}
		n++
		method, path, _ := strings.Cut(rt.Pattern, " ")
		path = strings.ReplaceAll(strings.ReplaceAll(path, "{$}", ""), "{id}", pending)
		if st, loc := send(method, path, ""); st != http.StatusSeeOther || !strings.HasPrefix(loc, "/login") {
			t.Errorf("%s 未ログイン: %d %q", rt.Pattern, st, loc)
		}
		if st, _ := send(method, path, sess); st != http.StatusForbidden {
			t.Errorf("%s 権限なし: %d, want 403", rt.Pattern, st)
		}
	}
	if n < 15 {
		t.Errorf("protected routes: %d", n)
	}
	if got := e.f.Instance(pending).Status; got != "pending" {
		t.Errorf("instance changed: %s", got)
	}
	for _, c := range e.f.CallLog() {
		if strings.HasPrefix(c, fakeupstream.CallerTenantAdmin+" POST") || strings.HasPrefix(c, fakeupstream.CallerAuthAdmin+" P") {
			t.Errorf("changed upstream without permission: %s", c)
		}
	}
}

// 最後の管理者の数え方は auth と同じ（メール確認済みで有効な人だけ）。
func TestLastAdminCountsOnlyVerified(t *testing.T) {
	e := admin(t)
	// 自分はメール未確認として数えられない。ほかに admin2 と、メール未確認の管理者がいる
	e.f.Mu(func() { e.f.Users[adminID].EmailVerified = false })
	e.f.AddUser(fakeupstream.User{ID: "01JUSER0000000000000UNVADM", Email: "unverified-admin@naas.example", DisplayName: "未確認",
		Groups: []string{"naas-admin"}})
	// 未確認の人は数えないので、admin2 が最後の管理者になる
	e.c.Get("/users").Expect(t, 200).Contains(t, "最後の管理者")
	e.c.PostForm("/users", "/users/"+admin2ID+"/admin", url.Values{"admin": {"false"}}).Expect(t, http.StatusSeeOther)
	e.c.Get("/users").Contains(t, `data-flash="last_admin"`)
	if len(e.f.User(admin2ID).Groups) != 1 {
		t.Error("the last verified admin was removed")
	}
}

func TestCSRFOnUsers(t *testing.T) {
	e := admin(t)
	e.c.Post("/users/"+tanakaID+"/admin", url.Values{"admin": {"true"}}).Expect(t, http.StatusForbidden)
	if len(e.f.User(tanakaID).Groups) != 0 {
		t.Error("granted without csrf")
	}
}

// ログインが切れた状態での承認・却下・利用者の操作は行わず、ログインし直したあとの元の画面でお知らせを出す。
func TestExpiredPostsShowNoticeAfterLogin(t *testing.T) {
	e := admin(t)
	ix := "01JINST00000000000IXLABXYZ"
	y := "01JUSER000000000000YAMAMOTO"
	cases := []struct {
		name, page, path, wantLoc string
		form                      url.Values
	}{
		// 承認待ちの一覧（管理者ポータルの既定の行き先）からの承認は、next を付けずに戻す
		{"approve-queue", "/", "/instances/" + pending + "/approve", "/login", url.Values{"back": {"/"}}},
		{"approve-detail", "/instances/" + pending, "/instances/" + pending + "/approve", "/login?next=" + url.QueryEscape("/instances/"+pending), url.Values{}},
		{"reject", "/", "/instances/" + ix + "/reject", "/login", url.Values{"reason": {"用途を教えてください"}, "back": {"/"}}},
		{"grant", "/users?q=yamamoto", "/users/" + y + "/admin", "/login?next=" + url.QueryEscape("/users?q=yamamoto"), url.Values{"admin": {"true"}}},
	}
	for _, c := range cases {
		c.form.Set("csrf", e.c.CSRF(c.page))
		e.f.RevokeTokens(adminID)
		r := e.c.Submit(c.page, c.path, c.form).Expect(t, http.StatusSeeOther)
		if r.Location != c.wantLoc {
			t.Errorf("%s: location = %q, want %q", c.name, r.Location, c.wantLoc)
		}
		if st := e.f.Instance(pending).Status; st != "pending" {
			t.Fatalf("%s: approved while logged out: %s", c.name, st)
		}
		if st := e.f.Instance(ix).Status; st != "pending" {
			t.Fatalf("%s: rejected while logged out: %s", c.name, st)
		}
		e.c.Login(adminID, c.page)
		e.c.Get(c.page).Expect(t, 200).Contains(t, `data-flash="session_expired"`,
			"ログインが切れていたため、操作は行われていません。もう一度お試しください")
	}
	var groups []string
	groups = e.f.User(y).Groups
	if slices.Contains(groups, web.AdminGroup) {
		t.Errorf("granted while logged out: %v", groups)
	}
	// Referer が無くても、フォームの back へ戻す
	tok := e.c.CSRF("/")
	e.f.RevokeTokens(adminID)
	req, _ := http.NewRequest(http.MethodPost, e.portal.URL+"/instances/"+pending+"/approve",
		strings.NewReader(url.Values{"csrf": {tok}, "back": {"/instances?status=pending"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.portal.URL)
	res, err := e.c.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if loc := res.Header.Get("Location"); loc != "/login?next="+url.QueryEscape("/instances?status=pending") {
		t.Errorf("without referer: %q", loc)
	}
}
