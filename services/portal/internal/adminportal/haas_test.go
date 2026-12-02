package adminportal_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/adminportal"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/haasapi"
	tu "github.com/koukichi-net/netbox-as-a-service/services/portal/internal/testutil"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

type haasEnv struct {
	env
	h  *fakeupstream.HaaS
	hs *httptest.Server
}

// setupHaaS は HaaS の画面を有効にした管理者ポータル（管理者でログイン済み）。
func setupHaaS(t *testing.T, withControl bool) haasEnv {
	t.Helper()
	return setupHaaSWith(t, withControl, nil)
}

// setupHaaSWith は、HaaS の偽物の前に wrap を挟める（遅い・止まった haas-tenant を作る）。
func setupHaaSWith(t *testing.T, withControl bool, wrap func(http.Handler) http.Handler) haasEnv {
	t.Helper()
	f, up := tu.Upstream(t)
	h, hs := tu.HaaSUpstream(t)
	if wrap != nil {
		hs.Config.Handler = wrap(h)
	}
	tenant := api.NewTenant(up.URL, tu.Tokens.TenantAdmin, nil)
	authAdmin := api.NewAuthAdmin(up.URL, tu.Tokens.AuthAdmin, nil)
	notifier := api.NewNotifier(up.URL, tu.Tokens.Notifier, nil)
	haas := &adminportal.HaaS{Tenant: haasapi.NewTenant(hs.URL, tu.HaaSTokens.Admin, nil)}
	if withControl {
		haas.Control = haasapi.NewControl(hs.URL, tu.HaaSTokens.ControlAdmin, nil)
	}
	p := tu.StartPortal(t, f, up.URL, web.PortalAdmin, nil, func(s *web.Server) http.Handler {
		// cmd/admin-portal と同じく、/readyz には HaaS を含めない
		s.Ready = adminportal.ReadyCheck(s.OIDC, authAdmin, tenant, notifier)
		return adminportal.New(s, tenant, authAdmin, notifier).WithHaaS(haas).Handler()
	})
	e := haasEnv{env: env{f: f, c: tu.NewClient(t, p.URL), portal: p}, h: h, hs: hs}
	e.c.MustLogin(adminID)
	return e
}

func TestHaaSHiddenWhenNotConfigured(t *testing.T) {
	e := admin(t)
	for _, p := range []string{"/", "/instances", "/users", "/mail"} {
		e.c.Get(p).Expect(t, 200).NotContains(t, "product-switch", "/haas/", "Headscale")
	}
	for _, p := range []string{"/haas/", "/haas/instances", "/haas/jobs", "/haas/instances/" + fakeupstream.HPending} {
		e.c.Get(p).Expect(t, http.StatusNotFound)
	}
	tok := e.c.CSRF("/")
	e.c.Post("/haas/instances/"+fakeupstream.HPending+"/approve", url.Values{"csrf": {tok}}).Expect(t, http.StatusNotFound)
}

func TestHaaSProductSwitchAndCounts(t *testing.T) {
	e := setupHaaS(t, true)
	r := e.c.Get("/").Expect(t, 200)
	// NaaS の承認待ちは 3 件（campus-net、ix-lab、home-net）、HaaS は 2 件（branch-vpn、lab-tail）
	r.Contains(t, `class="product-switch"`, `data-product="naas" aria-current="true"`, `aria-label="承認待ち 2 件"`, `aria-label="承認待ち 3 件"`)
	// NaaS の画面の左の帯は NaaS のまま
	r.Contains(t, `href="/plugins"`)
	r.NotContains(t, `href="/haas/jobs"`)

	r.Contains(t, `<span class="brand-name">NaaS 管理</span>`)
	q := e.c.Get("/haas/").Expect(t, 200)
	// HaaS を開いているときは、ロゴとタイトルも HaaS に合わせる
	q.Contains(t, `<span class="brand-name">HaaS 管理</span>`, "承認待ち（Headscale） · HaaS 管理</title>")
	q.Contains(t, `data-product="haas" aria-current="true"`, "branch-vpn", "lab-tail", `href="/haas/jobs"`, "Headscale as a Service の申請")
	q.NotContains(t, `href="/plugins"`, "campus-net")
	// 共通の画面（利用者、メール）は、最後に見た製品の帯を出す
	e.c.Get("/users").Expect(t, 200).Contains(t, `data-product="haas" aria-current="true"`, `href="/haas/jobs"`)
	e.c.Get("/instances").Expect(t, 200)
	e.c.Get("/mail").Expect(t, 200).Contains(t, `data-product="naas" aria-current="true"`, `href="/plugins"`)
}

func TestHaaSApproveRejectRetryDeleteExtend(t *testing.T) {
	e := setupHaaS(t, true)
	// 承認
	tok := e.c.CSRF("/haas/")
	r := e.c.Post("/haas/instances/"+fakeupstream.HPending+"/approve", url.Values{"csrf": {tok}, "back": {"/haas/"}}).Expect(t, http.StatusSeeOther)
	if r.Location != "/haas/" || e.h.Instance(fakeupstream.HPending).Status != "approved" {
		t.Fatalf("approve: %q %s", r.Location, e.h.Instance(fakeupstream.HPending).Status)
	}
	e.c.Get("/haas/").Contains(t, "lab-tail を承認しました")
	// 却下（理由なしは断る）
	r = e.c.Post("/haas/instances/"+fakeupstream.HBranch+"/reject", url.Values{"csrf": {tok}})
	if r.Status != http.StatusSeeOther || e.h.Instance(fakeupstream.HBranch).Status != "pending" {
		t.Errorf("reject without reason: %d", r.Status)
	}
	e.c.Post("/haas/instances/"+fakeupstream.HBranch+"/reject", url.Values{"csrf": {tok}, "reason": {"用途を教えてください"}}).Expect(t, http.StatusSeeOther)
	if e.h.Instance(fakeupstream.HBranch).Status != "rejected" {
		t.Error("not rejected")
	}
	// 再試行
	e.c.Get("/haas/instances/"+fakeupstream.HOld).Expect(t, 200).Contains(t, "再試行する", "fetching DERP map")
	e.c.Post("/haas/instances/"+fakeupstream.HOld+"/retry", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	if e.h.Instance(fakeupstream.HOld).Status != "provisioning" {
		t.Error("not retried")
	}
	// 延長（管理者はいつでも）
	before := *e.h.Instance(fakeupstream.HOffice).ExpiresAt
	e.c.Post("/haas/instances/"+fakeupstream.HOffice+"/extend", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	if !e.h.Instance(fakeupstream.HOffice).ExpiresAt.After(before) {
		t.Error("not extended")
	}
	// 削除（確認の入力が違えば断る）
	page := "/haas/instances/" + fakeupstream.HOffice
	e.c.Post(page+"/delete", url.Values{"csrf": {tok}, "confirm": {"nope"}}).Expect(t, http.StatusUnprocessableEntity).Contains(t, "Headscale ID と一致しません")
	e.c.Post(page+"/delete", url.Values{"csrf": {tok}, "confirm": {"office-vpn"}}).Expect(t, http.StatusSeeOther)
	if st := e.h.Instance(fakeupstream.HOffice); st.Status != "deleting" || st.DeleteReason != "admin" {
		t.Errorf("delete: %s %s", st.Status, st.DeleteReason)
	}
	// admin-portal は admin のトークンと actor_role=admin だけを使う
	e.h.Mu(func() {
		for _, c := range e.h.Calls {
			want := fakeupstream.CallerHaaSAdmin
			if strings.Contains(c.Path, "/hs/") {
				want = fakeupstream.CallerControlAdmin // haas-control には別のトークン
			}
			if c.Caller != want {
				t.Errorf("caller %s, want %s: %s", c.Caller, want, c)
			}
			if c.Method == http.MethodPost && c.Body["actor_role"] != nil && c.Body["actor_role"] != "admin" {
				t.Errorf("%s body %v", c, c.Body)
			}
		}
	})
	// NaaS の tenant には HaaS の操作を送らない
	for _, c := range e.f.CallLog() {
		if strings.Contains(c, fakeupstream.HPending) || strings.Contains(c, fakeupstream.HOffice) {
			t.Errorf("NaaS tenant got %s", c)
		}
	}
}

func TestHaaSInstanceDetails(t *testing.T) {
	e := setupHaaS(t, true)
	r := e.c.Get("/haas/instances/"+fakeupstream.HOffice).Expect(t, 200)
	r.Contains(t, "office-vpn", fakeupstream.HeadscaleImage, `data-testid="hs-summary"`, "ユーザー <span class=\"mono\">3</span>", "端末 <span class=\"mono\">8</span>",
		`action="/haas/instances/`+fakeupstream.HOffice+`/extend"`, `action="/haas/instances/`+fakeupstream.HOffice+`/delete"`, "Headscale とデータは削除され", "構築完了")
	e.c.Get("/haas/instances/"+fakeupstream.HDev).Expect(t, 200).Contains(t, `data-testid="rolled-back"`, "設定の変更", "変更の巻き戻し")
	e.c.Get("/haas/instances/"+fakeupstream.HGone).Expect(t, 200).Contains(t, `data-testid="expired"`)
	e.c.Get("/haas/instances/"+fakeupstream.HEdge).Expect(t, 200).Contains(t, `data-poll-url="/haas/instances/`+fakeupstream.HEdge+`/status"`)
	e.c.GetJSON("/haas/instances/"+fakeupstream.HEdge+"/status").Expect(t, 200).Contains(t, `"provisioning"`)
	e.c.Get("/haas/instances/nope").Expect(t, http.StatusNotFound)
	// 一覧と絞り込み
	e.c.Get("/haas/instances").Expect(t, 200).Contains(t, "office-vpn", "noc-tailnet", fakeupstream.HeadscaleVersion)
	fr := e.c.Get("/haas/instances?status=failed").Expect(t, 200)
	fr.Contains(t, "old-mesh")
	fr.NotContains(t, "office-vpn")
	// 順番待ち
	j := e.c.Get("/haas/jobs").Expect(t, 200)
	j.Contains(t, "edge-mesh", "queue-mesh", "test-mesh", `data-poll-url="/haas/jobs/status"`)
	if strings.Index(j.Body, "edge-mesh") > strings.Index(j.Body, "queue-mesh") {
		t.Error("処理中のものを先に並べていない")
	}
	e.c.GetJSON("/haas/jobs/status").Expect(t, 200)

	// haas-control を設定しなければ、ユーザーと端末の数は出さない
	e2 := setupHaaS(t, false)
	e2.c.Get("/haas/instances/"+fakeupstream.HOffice).Expect(t, 200).NotContains(t, `data-testid="hs-summary"`)
}

func TestHaaSRoutesRequireAdmin(t *testing.T) {
	e := setupHaaS(t, true)
	anon := tu.NewClient(t, e.portal.URL)
	for _, p := range []string{"/haas/", "/haas/instances", "/haas/jobs", "/haas/instances/" + fakeupstream.HOffice} {
		if r := anon.Get(p); r.Status != http.StatusSeeOther || !strings.HasPrefix(r.Location, "/login") {
			t.Errorf("%s: %d %q", p, r.Status, r.Location)
		}
	}
	// 管理者のグループが外れた人は入れない（ログインの確かめ方は NaaS の画面と同じ）
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = nil })
	later := time.Now().Add(31 * time.Second)
	e.portal.Server.Now = func() time.Time { return later }
	e.c.Get("/haas/").Expect(t, http.StatusForbidden).Contains(t, "管理者の権限がありません")
	e.f.UpdateUser(adminID, func(u *fakeupstream.User) { u.Groups = []string{web.AdminGroup} })
	e.portal.Server.Now = nil
	e.c.MustLogin(adminID)
	// CSRF
	e.c.Post("/haas/instances/"+fakeupstream.HPending+"/approve", url.Values{"csrf": {"forged"}}).Expect(t, http.StatusForbidden)
	if e.h.Instance(fakeupstream.HPending).Status != "pending" {
		t.Error("approved despite CSRF failure")
	}
}

func TestMailShowsHaaSTemplateNames(t *testing.T) {
	e := setupHaaS(t, true)
	e.f.Mu(func() {
		e.f.Messages = append(e.f.Messages, fakeupstream.Message{ID: "01JMSGH1", Template: "haas_instance_ready", To: "sato@example.net", Status: "sent"})
	})
	e.c.Get("/mail").Expect(t, 200).Contains(t, "構築完了（Headscale）")
}

// HaaS が遅くても止まっていても、NaaS の画面と /readyz は待たされない（HaaS の件数は 1 秒で打ち切って出さない）。
func TestNaaSPagesDoNotWaitForHaaS(t *testing.T) {
	slow := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(slow) }) }
	t.Cleanup(release)
	e := setupHaaSWith(t, true, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/stats" {
				select {
				case <-slow:
				case <-time.After(5 * time.Second):
				}
			}
			h.ServeHTTP(w, r)
		})
	})
	start := time.Now()
	r := e.c.Get("/").Expect(t, 200)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("NaaS page waited for HaaS: %s", d)
	}
	r.Contains(t, `data-product="haas"`, `aria-label="承認待ち 3 件"`)
	r.NotContains(t, `aria-label="承認待ち 2 件"`)
	// haas-tenant が止まっていても /readyz は通る
	release()
	e.hs.Close()
	e.c.Get("/readyz").Expect(t, 200)
}

// 管理者も「接続を直す」で作り直せる。運営用の接続が無効なら、詳細で目立たせる。
func TestHaaSAdminRepair(t *testing.T) {
	e := setupHaaS(t, true)
	e.h.Mu(func() { e.h.OperatorKeyRejected[fakeupstream.HOffice] = true })
	page := "/haas/instances/" + fakeupstream.HOffice
	r := e.c.Get(page).Expect(t, 200)
	r.Contains(t, `data-testid="admin-repair"`, "運営用の接続が無効になっています", `action="`+page+`/repair"`)
	tok := e.c.CSRF(page)
	r = e.c.Post(page+"/repair", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Expect(t, 200).Contains(t, "Headscale を作り直しています", "接続の修復（作り直し）")
	if it := e.h.Instance(fakeupstream.HOffice); it.Status != "updating" {
		t.Errorf("status %s", it.Status)
	}
	var ev []fakeupstream.Event
	e.h.Mu(func() { ev = e.h.Events[fakeupstream.HOffice] })
	if last := ev[len(ev)-1]; last.Type != "repair_requested" || last.ActorRole != "admin" {
		t.Errorf("event %+v", last)
	}
	// 受け付けたばかりなら 429（待つ秒数を出す）
	e.h.Mu(func() { e.h.Instances[fakeupstream.HOffice].Status = "running" })
	r = e.c.Post(page+"/repair", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.c.Get(r.Location).Contains(t, "あと 30 秒ほど待ってから")
}

// 管理者の作り直しの 429 も、待つ時間が長ければ分か時間で出す。
func TestHaaSAdminRepairLongWait(t *testing.T) {
	e := setupHaaS(t, true)
	e.h.Mu(func() { e.h.RateWindow = 24 * time.Hour })
	page := "/haas/instances/" + fakeupstream.HOffice
	tok := e.c.CSRF(page)
	e.c.Post(page+"/repair", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	e.h.Mu(func() { e.h.Instances[fakeupstream.HOffice].Status = "running" })
	r := e.c.Post(page+"/repair", url.Values{"csrf": {tok}}).Expect(t, http.StatusSeeOther)
	got := e.c.Get(r.Location)
	got.Contains(t, "あと 24 時間ほど待ってから")
	got.NotContains(t, "86400")
}
