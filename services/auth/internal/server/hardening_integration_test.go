//go:build integration

// コードレビューの指摘（ロックアウトの迂回、回数の上限、最後の管理者、マイグレーションのやり直しなど）の結合テスト。
package server

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/lockout"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
)

// postFrom は X-Forwarded-For を付けてフォームを送る（信頼するプロキシーを通った接続元に見せる）。
func (b *browser) postFrom(ip, p string, v url.Values) page {
	b.e.t.Helper()
	if v == nil {
		v = url.Values{}
	}
	v.Set("csrf", b.csrf())
	req, _ := http.NewRequest("POST", b.abs(p), strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.e.issuer)
	if ip != "" {
		req.Header.Set("X-Forwarded-For", ip)
	}
	return b.do(req)
}

// burst は n 本のリクエストを一斉に送り、状態コードごとの数を返す。
func burst(n int, send func(i int) int) map[int]int {
	var mu sync.Mutex
	counts := map[int]int{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st := send(i)
			mu.Lock()
			counts[st]++
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()
	return counts
}

// 同じメールアドレスへの POST を同時に大量に送っても、パスワードの照合まで進むのは上限の回数まで。
func TestLoginLockoutParallel(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("par@example.com", goodPW, "Par", true)
	browsers := make([]*browser, 50)
	for i := range browsers {
		browsers[i] = e.browser()
		browsers[i].csrf()
	}
	counts := burst(50, func(i int) int {
		pg := browsers[i].post("/login", url.Values{"email": {u.Email}, "password": {fmt.Sprintf("wrong password %02d", i)}})
		return pg.status
	})
	max := lockout.Default.MaxFailures
	if counts[http.StatusUnauthorized] > max || counts[http.StatusUnauthorized]+counts[http.StatusTooManyRequests] != 50 {
		t.Fatalf("照合まで進んだのは %d 本（上限 %d）: %v", counts[http.StatusUnauthorized], max, counts)
	}
	var rows int
	e.db.QueryRow("SELECT COUNT(*) FROM login_attempts WHERE email = ?", u.Email).Scan(&rows)
	if rows != counts[http.StatusUnauthorized] {
		t.Errorf("失敗の記録は照合した分だけ残る: %d（照合 %d）", rows, counts[http.StatusUnauthorized])
	}
	// 正しいパスワードでもロック中は入れない
	expectStatus(t, e.browser().login(u.Email, goodPW), 429, `data-code="too_many_attempts"`)
}

// ログイン、本人確認、パスワードの変更は同じ回数を数える。混ぜて同時に送っても上限を超えない。
func TestLockoutSharedAcrossPathsParallel(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("mix@example.com", goodPW, "Mix", true)
	session := e.browser()
	if pg := session.login(u.Email, goodPW); pg.status != http.StatusSeeOther {
		t.Fatalf("login: %d", pg.status)
	}
	anon := e.browser()
	anon.csrf()
	counts := burst(48, func(i int) int {
		wrong := fmt.Sprintf("wrong password %02d", i)
		switch i % 3 {
		case 0:
			return anon.post("/login", url.Values{"email": {u.Email}, "password": {wrong}}).status
		case 1:
			return session.post("/reauth", url.Values{"password": {wrong}, "next": {"/account"}}).status
		default:
			return session.post("/account/password", url.Values{"current_password": {wrong},
				"new_password": {"another password 1"}, "new_password_confirm": {"another password 1"}}).status
		}
	})
	if counts[http.StatusUnauthorized] > lockout.Default.MaxFailures || counts[http.StatusUnauthorized]+counts[http.StatusTooManyRequests] != 48 {
		t.Fatalf("経路をまたいで数えるはず: %v", counts)
	}
	// ロック中は、正しいパスワードでも本人確認とパスワードの変更を受け付けない
	expectStatus(t, session.post("/reauth", url.Values{"password": {goodPW}, "next": {"/account"}}), 429, `data-code="too_many_attempts"`)
	pg := session.post("/account/password", url.Values{"current_password": {goodPW}, "new_password": {"another password 1"}, "new_password_confirm": {"another password 1"}})
	expectStatus(t, pg, 429, `data-code="too_many_attempts"`)
	if pg.header.Get("Retry-After") == "" {
		t.Error("Retry-After がありません")
	}
}

func TestRateLimits(t *testing.T) {
	limits := config.RateLimits{Window: 10 * time.Minute, LoginPerIP: 3, AuthorizePerIP: 2, MailPerIP: 4, LoginPerEmail: 2, MailPerEmail: 2}
	e := newEnv(t, func(o *Options) {
		o.RateLimits = limits
		// httptest の接続元（127.0.0.1）を信頼するプロキシーとして扱い、X-Forwarded-For で接続元を変える
		o.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}
	})
	b := e.browser()
	tooMany := func(t *testing.T, pg page) {
		t.Helper()
		expectStatus(t, pg, 429, `data-code="too_many_requests"`, "しばらく時間をおいてください")
		if pg.header.Get("Retry-After") == "" {
			t.Error("Retry-After がありません")
		}
	}

	t.Run("宛先のメールアドレスごと（登録、再設定、再送の合計）", func(t *testing.T) {
		expectStatus(t, b.postFrom("198.51.100.1", "/forgot", url.Values{"email": {"target@example.com"}}), 202)
		expectStatus(t, b.postFrom("198.51.100.2", "/verify/resend", url.Values{"email": {"target@example.com"}}), 202)
		tooMany(t, b.postFrom("198.51.100.3", "/forgot", url.Values{"email": {"target@example.com"}}))
		tooMany(t, b.postFrom("198.51.100.4", "/signup", url.Values{"email": {"target@example.com"}, "password": {goodPW}, "display_name": {"x"}}))
		expectStatus(t, b.postFrom("198.51.100.5", "/forgot", url.Values{"email": {"other@example.com"}}), 202)
	})
	t.Run("接続元 IP ごと（メールを送る経路）", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			pg := b.postFrom("203.0.113.10", "/forgot", url.Values{"email": {fmt.Sprintf("ip%d@example.com", i)}})
			expectStatus(t, pg, 202)
		}
		tooMany(t, b.postFrom("203.0.113.10", "/signup", url.Values{"email": {"ip9@example.com"}, "password": {goodPW}, "display_name": {"x"}}))
		// 形式の誤りも数える（上限を超えたら検査の前に止める）
		tooMany(t, b.postFrom("203.0.113.10", "/verify/resend", url.Values{"email": {"bad"}}))
		expectStatus(t, b.postFrom("203.0.113.11", "/forgot", url.Values{"email": {"ip9@example.com"}}), 202)
	})
	t.Run("ログイン（メールアドレスごと・接続元 IP ごと）", func(t *testing.T) {
		expectStatus(t, b.postFrom("192.0.2.1", "/login", url.Values{"email": {"who@example.com"}, "password": {"x"}}), 401)
		expectStatus(t, b.postFrom("192.0.2.2", "/login", url.Values{"email": {"who@example.com"}, "password": {"x"}}), 401)
		tooMany(t, b.postFrom("192.0.2.3", "/login", url.Values{"email": {"who@example.com"}, "password": {"x"}}))
		for i := 0; i < limits.LoginPerIP; i++ {
			expectStatus(t, b.postFrom("192.0.2.50", "/login", url.Values{"email": {fmt.Sprintf("l%d@example.com", i)}, "password": {"x"}}), 401)
		}
		tooMany(t, b.postFrom("192.0.2.50", "/login", url.Values{"email": {"l9@example.com"}, "password": {"x"}}))
	})
	t.Run("パスキーのログインの開始", func(t *testing.T) {
		send := func() resp {
			req, _ := http.NewRequest("POST", e.issuer+"/passkeys/login/begin", strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", b.csrf())
			req.Header.Set("X-Forwarded-For", "192.0.2.77")
			pg := b.do(req)
			r := resp{status: pg.status, header: pg.header, raw: []byte(pg.body)}
			_ = json.Unmarshal(r.raw, &r.body)
			return r
		}
		for i := 0; i < 3; i++ {
			if r := send(); r.status != 200 {
				t.Fatalf("%d: %d %s", i, r.status, r.raw)
			}
		}
		if r := send(); r.status != 429 || r.errCode() != "too_many_requests" || r.header.Get("Retry-After") == "" {
			t.Errorf("上限: %d %s", r.status, r.raw)
		}
	})
	t.Run("認可リクエスト", func(t *testing.T) {
		app := e.rp("app", itSecretA, "/cb")
		get := func() page {
			req, _ := http.NewRequest("GET", app.authURL(newFlow()), nil)
			req.Header.Set("X-Forwarded-For", "192.0.2.99")
			return b.do(req)
		}
		for i := 0; i < 2; i++ {
			if pg := get(); pg.status != http.StatusFound {
				t.Fatalf("%d: %d", i, pg.status)
			}
		}
		tooMany(t, get())
		// 窓が変われば、また受け付ける
		e.clock.Advance(limits.Window)
		if pg := get(); pg.status != http.StatusFound {
			t.Errorf("次の窓: %d", pg.status)
		}
	})

	// 信頼するプロキシーがなければ、X-Forwarded-For を変えても上限をすり抜けられない
	e2 := newEnvOn(t, newDB(t), nil, func(o *Options) { o.RateLimits = limits })
	b2 := e2.browser()
	for i := 0; i < 3; i++ {
		b2.postFrom(fmt.Sprintf("198.51.100.%d", i+1), "/login", url.Values{"email": {fmt.Sprintf("s%d@example.com", i)}, "password": {"x"}})
	}
	tooMany(t, b2.postFrom("198.51.100.200", "/login", url.Values{"email": {"s9@example.com"}, "password": {"x"}}))
}

// 同じ認可コードを同時に交換しても、トークンが出るのは 1 回だけ。トークンと userinfo の応答はキャッシュさせない。
func TestConcurrentCodeExchange(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("race@example.com", goodPW, "Race", true)
	app := e.rp("app", itSecretA, "/cb")
	f := newFlow()
	code := app.signIn(t, e.browser(), u.Email, goodPW, f)
	type result struct {
		status int
		header http.Header
		body   map[string]any
	}
	var mu sync.Mutex
	var results []result
	burst(10, func(int) int {
		form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {itRPBase + "/cb"}, "code_verifier": {f.verifier}}
		req, _ := http.NewRequest("POST", e.issuer+"/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth("app", itSecretA)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return 0
		}
		defer res.Body.Close()
		var m map[string]any
		raw, _ := io.ReadAll(res.Body)
		_ = json.Unmarshal(raw, &m)
		mu.Lock()
		results = append(results, result{res.StatusCode, res.Header, m})
		mu.Unlock()
		return res.StatusCode
	})
	ok := 0
	var access string
	for _, r := range results {
		if r.header.Get("Cache-Control") != "no-store" {
			t.Errorf("token の応答に Cache-Control: no-store がありません: %v", r.header)
		}
		switch {
		case r.status == 200:
			ok++
			access, _ = r.body["access_token"].(string)
		case r.body["error"] != "invalid_grant":
			t.Errorf("二度目以降は invalid_grant のはず: %d %v", r.status, r.body)
		}
	}
	if ok != 1 {
		t.Fatalf("トークンが出るのは 1 回だけ: %d", ok)
	}
	var n int
	e.db.QueryRow("SELECT COUNT(*) FROM oidc_access_tokens WHERE user_id = ?", u.ID).Scan(&n)
	if n != 1 {
		t.Errorf("アクセストークンの行: %d", n)
	}
	st, _, h := e.userinfo(access)
	if st != 200 || h.Get("Cache-Control") != "no-store" {
		t.Errorf("userinfo: %d %v", st, h)
	}
	if st, _, h := e.userinfo("bogus"); st != 401 || h.Get("Cache-Control") != "no-store" {
		t.Errorf("userinfo（失敗）: %d %v", st, h)
	}
}

// prompt=none で必要なグループを満たさないときは、画面を出さずに利用側へ access_denied を返す。
func TestPromptNoneRequiredGroup(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("nogroup@example.com", goodPW, "NoGroup", true)
	app := e.rp("app", itSecretA, "/cb")
	adm := e.rp("admin", itSecretB, "/admin/cb")
	b := e.browser()
	f := newFlow()
	app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)
	f2 := newFlow()
	pg := b.follow(b.get(adm.authURL(f2, oauth2.SetAuthURLParam("prompt", "none"))))
	if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, itRPBase+"/admin/cb?") ||
		!strings.Contains(pg.loc, "error=access_denied") || !strings.Contains(pg.loc, "state="+f2.state) {
		t.Fatalf("access_denied で戻るはず: %d %q %s", pg.status, pg.loc, truncate(pg.body, 500))
	}
	// prompt がなければ、これまでどおり auth の画面で知らせる
	pg = b.follow(b.get(adm.authURL(newFlow())))
	expectStatus(t, pg, 403, "このサービスを使う権限がありません")
}

// response_mode は空か query だけ。form_post は利用側へ戻さずに画面で知らせる。
func TestResponseModeRestricted(t *testing.T) {
	e := newEnv(t)
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	for _, rm := range []string{"form_post", "fragment", "query.jwt"} {
		pg := b.get(app.authURL(newFlow(), oauth2.SetAuthURLParam("response_mode", rm)))
		expectStatus(t, pg, 400, `data-code="unsupported_response_mode"`)
		if pg.loc != "" || strings.Contains(pg.body, "<form method=\"post\" action=\""+itRPBase) {
			t.Errorf("%s: 利用側へ戻してはいけない: %q", rm, pg.loc)
		}
	}
	pg := b.get(app.authURL(newFlow(), oauth2.SetAuthURLParam("response_mode", "query")))
	if pg.status != http.StatusFound || !strings.HasPrefix(pg.loc, "/login?ar=") {
		t.Errorf("query は受け付ける: %d %q", pg.status, pg.loc)
	}
}

// マイグレーション 0002 の途中で落ちた状態（どの文のあとでも）から起動し直して、最後まで進む。
func TestMigrationResumesAfterPartialFailure(t *testing.T) {
	t.Parallel()
	init1, _ := store.MigrationSQL("0001_init")
	ident, _ := store.MigrationSQL("0002_identity")
	stmts := store.SplitStatements(ident)
	if len(stmts) < 10 {
		t.Fatalf("0002 の文が少なすぎます: %d", len(stmts))
	}
	for k := 0; k <= len(stmts); k++ {
		t.Run(fmt.Sprintf("%d 文目まで", k), func(t *testing.T) {
			t.Parallel()
			db := emptyDB(t)
			ctx := context.Background()
			mustExec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatalf("%v: %.80s", err, q)
				}
			}
			mustExec(`CREATE TABLE schema_migrations (version VARCHAR(255) CHARACTER SET ascii NOT NULL PRIMARY KEY, applied_at DATETIME(6) NOT NULL)`)
			for _, s := range store.SplitStatements(init1) {
				mustExec(s.SQL)
			}
			mustExec("INSERT INTO schema_migrations VALUES ('0001_init', UTC_TIMESTAMP(6))")
			now := time.Now().UTC()
			mustExec("INSERT INTO users (id, email, display_name, password_hash, role, email_verified_at, created_at, updated_at) VALUES ('01HADM1N000000000000000000', 'admin@example.com', 'a', 'h', 'admin', ?, ?, ?)", now, now, now)
			mustExec("INSERT INTO users (id, email, display_name, password_hash, role, email_verified_at, created_at, updated_at) VALUES ('01HUSER0000000000000000000', 'user@example.com', 'u', 'h', 'user', ?, ?, ?)", now, now, now)
			// 0002 の先頭の k 文だけを当て、記録はしない（k 文目のあとで落ちた状態）
			for _, s := range stmts[:k] {
				mustExec(s.SQL)
			}
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatalf("やり直しのマイグレーション: %v", err)
			}
			if err := store.Migrate(ctx, db); err != nil {
				t.Fatalf("二度目: %v", err)
			}
			st := store.New(db)
			if a, _ := st.GetUserDetail(ctx, "01HADM1N000000000000000000"); !a.InGroup("naas-admin") {
				t.Errorf("admin は naas-admin に入るはず: %v", a.Groups)
			}
			if u, _ := st.GetUserDetail(ctx, "01HUSER0000000000000000000"); len(u.Groups) != 0 {
				t.Errorf("user はグループなし: %v", u.Groups)
			}
			var n int
			db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'users' AND column_name = 'role'").Scan(&n)
			if n != 0 {
				t.Error("role の列が残っています")
			}
			for _, tbl := range []string{"groups", "user_groups", "auth_sessions", "passkeys", "webauthn_ceremonies", "oidc_auth_requests",
				"oidc_access_tokens", "oidc_signing_keys", "secrets", "rate_limits"} {
				db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?", tbl).Scan(&n)
				if n != 1 {
					t.Errorf("%s がありません", tbl)
				}
			}
			db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'sessions'").Scan(&n)
			if n != 0 {
				t.Error("sessions の表が残っています")
			}
			db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n)
			if n != 3 {
				t.Errorf("schema_migrations: %d", n)
			}
		})
	}
}

// 管理者のグループの有効な最後の 1 人は、無効にすることもグループから外すこともできない。
func TestLastAdmin(t *testing.T) {
	e := newEnv(t)
	a := e.createUser("a@example.com", goodPW, "A", true, "naas-admin")
	b := e.createUser("b@example.com", goodPW, "B", true, "naas-admin", "ops")
	c := e.createUser("c@example.com", goodPW, "C", true, "naas-admin")
	e.createUser("d@example.com", goodPW, "D", false, "naas-admin") // 確認前は数えない
	plain := e.createUser("p@example.com", goodPW, "P", true)
	if r := e.api("PATCH", "/v1/users/"+c.ID, map[string]any{"disabled": true}); r.status != 200 {
		t.Fatalf("c の無効化: %d %s", r.status, r.raw)
	}
	if r := e.api("PATCH", "/v1/users/"+a.ID, map[string]any{"disabled": true}); r.status != 200 {
		t.Fatalf("a の無効化（b が残る）: %d %s", r.status, r.raw)
	}
	for name, r := range map[string]resp{
		"無効化":       e.api("PATCH", "/v1/users/"+b.ID, map[string]any{"disabled": true}),
		"グループを空に":   e.api("PUT", "/v1/users/"+b.ID+"/groups", map[string]any{"groups": []string{}}),
		"ほかのグループだけ": e.api("PUT", "/v1/users/"+b.ID+"/groups", map[string]any{"groups": []string{"ops"}}),
	} {
		if r.status != 409 || r.errCode() != "last_admin" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if g, _ := e.st.UserGroups(context.Background(), b.ID); strings.Join(g, ",") != "naas-admin,ops" {
		t.Errorf("409 のときは変えない: %v", g)
	}
	// グループに残したままの変更や、無効化の解除はできる
	if r := e.api("PUT", "/v1/users/"+b.ID+"/groups", map[string]any{"groups": []string{"naas-admin"}}); r.status != 200 {
		t.Errorf("グループに残す: %d %s", r.status, r.raw)
	}
	if r := e.api("PATCH", "/v1/users/"+b.ID, map[string]any{"disabled": false}); r.status != 200 {
		t.Errorf("有効のまま: %d %s", r.status, r.raw)
	}
	if r := e.api("PATCH", "/v1/users/"+plain.ID, map[string]any{"disabled": true}); r.status != 200 {
		t.Errorf("管理者でない人: %d %s", r.status, r.raw)
	}
	// もう 1 人を有効に戻せば外せる
	e.api("PATCH", "/v1/users/"+a.ID, map[string]any{"disabled": false})
	if r := e.api("PUT", "/v1/users/"+b.ID+"/groups", map[string]any{"groups": []string{}}); r.status != 200 {
		t.Errorf("a が戻ったので外せる: %d %s", r.status, r.raw)
	}

	// 有効な管理者が 2 人だけのとき、2 人を同時に無効にしようとしても、どちらか一方は 409 になる
	e2 := newEnvOn(t, newDB(t), nil)
	x := e2.createUser("x@example.com", goodPW, "X", true, "naas-admin")
	y := e2.createUser("y@example.com", goodPW, "Y", true, "naas-admin")
	ids := []string{x.ID, y.ID}
	counts := burst(2, func(i int) int {
		if i%2 == 0 {
			return e2.api("PATCH", "/v1/users/"+ids[i], map[string]any{"disabled": true}).status
		}
		return e2.api("PUT", "/v1/users/"+ids[i]+"/groups", map[string]any{"groups": []string{}}).status
	})
	if counts[200] != 1 || counts[409] != 1 {
		t.Errorf("同時の変更: %v", counts)
	}
	if n, _ := e2.st.CountActiveGroupMembers(context.Background(), "naas-admin"); n != 1 {
		t.Errorf("有効な管理者は 1 人残るはず: %d", n)
	}
}

// メール確認が済まないまま 7 日たったアカウントは掃除で消す。
func TestCleanupRemovesStaleUnverifiedAccounts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t0 := e.clock.Now()
	stale := e.createUser("stale@example.com", goodPW, "Stale", false)
	verified := e.createUser("ok@example.com", goodPW, "OK", true)
	e.insertPasskey(stale.ID, "鍵")
	e.clock.Advance(5 * 24 * time.Hour)
	fresh := e.createUser("fresh@example.com", goodPW, "Fresh", false)
	if err := e.st.Cleanup(ctx, t0.Add(8*24*time.Hour), store.CleanupPolicy{Attempts: time.Hour, Tokens: time.Hour, Unverified: 7 * 24 * time.Hour, RateLimits: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.GetUserByID(ctx, stale.ID); err != store.ErrNotFound {
		t.Errorf("7 日を過ぎた未確認のアカウントは消えるはず: %v", err)
	}
	for _, u := range []store.User{verified, fresh} {
		if _, err := e.st.GetUserByID(ctx, u.ID); err != nil {
			t.Errorf("%s は残るはず: %v", u.Email, err)
		}
	}
	// 消えたアドレスで、本人があらためて登録できる
	pg := e.browser().post("/signup", url.Values{"email": {stale.Email}, "password": {goodPW}, "display_name": {"本人"}})
	expectStatus(t, pg, 200)
	if n := len(e.messagesTo(stale.Email, "verify_email")); n != 1 {
		t.Errorf("確認メール: %d", n)
	}
}

// 暗号化の前に平文で保存された秘密と署名鍵は、起動時に暗号化し直す。
func TestLegacySecretsAreReencrypted(t *testing.T) {
	t.Parallel()
	db := newDB(t)
	ctx := context.Background()
	st := store.New(db)
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	if _, err := db.Exec("INSERT INTO oidc_signing_keys (id, algorithm, private_key, created_at) VALUES ('01LEGACYKEY000000000000000', 'RS256', ?, UTC_TIMESTAMP(6))", der); err != nil {
		t.Fatal(err)
	}
	legacy := []byte("0123456789abcdef0123456789abcdef")
	if _, err := db.Exec("INSERT INTO secrets (name, value, created_at) VALUES ('op_crypto_key', ?, UTC_TIMESTAMP(6))", legacy); err != nil {
		t.Fatal(err)
	}
	kr, _ := crypt.New([]byte(itMaster))
	aead, _ := kr.AEAD(crypt.InfoDBAtRest)
	if n, err := st.EncryptLegacySecrets(ctx, aead); err != nil || n != 2 {
		t.Fatalf("暗号化し直した行: %d %v", n, err)
	}
	if n, err := st.EncryptLegacySecrets(ctx, aead); err != nil || n != 0 {
		t.Fatalf("二度目は何もしない: %d %v", n, err)
	}
	var raw []byte
	db.QueryRow("SELECT private_key FROM oidc_signing_keys").Scan(&raw)
	if !crypt.IsSealed(raw) || strings.Contains(string(raw), string(der[:64])) {
		t.Error("署名鍵が暗号化されていません")
	}
	db.QueryRow("SELECT value FROM secrets WHERE name = 'op_crypto_key'").Scan(&raw)
	if !crypt.IsSealed(raw) {
		t.Error("秘密が暗号化されていません")
	}
	keys, err := oidcop.LoadKeys(ctx, st, aead, newULID, time.Now())
	if err != nil || keys.Signing().ID() != "01LEGACYKEY000000000000000" {
		t.Fatalf("暗号化し直した鍵を読めるはず: %v", err)
	}
	if v, err := st.EnsureSecret(ctx, "op_crypto_key", 32, time.Now(), aead); err != nil || string(v) != string(legacy) {
		t.Errorf("秘密の中身は変わらない: %q %v", v, err)
	}
	// 別の MASTER_KEY では読めない（誤った設定に気づける）
	other, _ := crypt.New([]byte(strings.Repeat("z", 40)))
	oa, _ := other.AEAD(crypt.InfoDBAtRest)
	if _, err := oidcop.LoadKeys(ctx, st, oa, newULID, time.Now()); err == nil {
		t.Error("別の MASTER_KEY で署名鍵を読めてはいけない")
	}
}

// パスキーの登録は、終えるときにも本人確認が新しいことを確かめる。
func TestPasskeyRegisterFinishNeedsRecentReauth(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("late@example.com", goodPW, "Late", true)
	b := e.browser()
	b.login(u.Email, goodPW)
	r := b.postJSON("/passkeys/register/begin", map[string]any{})
	if r.status != 200 {
		t.Fatalf("begin: %d %s", r.status, r.raw)
	}
	if _, err := e.db.Exec("UPDATE auth_sessions SET verified_at = verified_at - INTERVAL 1 HOUR WHERE user_id = ?", u.ID); err != nil {
		t.Fatal(err)
	}
	r = b.postJSON("/passkeys/register/finish?c="+url.QueryEscape(r.body["ceremony"].(string)), map[string]any{"id": "x"})
	if r.status != 403 || r.errCode() != "reauth_required" || r.body["redirect"] != "/reauth?next=%2Faccount%23passkeys" {
		t.Errorf("本人確認が古ければ登録を終えない: %d %s", r.status, r.raw)
	}
}
