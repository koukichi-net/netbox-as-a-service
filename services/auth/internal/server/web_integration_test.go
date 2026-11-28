//go:build integration

package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
)

func TestSignupVerifyAndLogin(t *testing.T) {
	e := newEnv(t)
	b := e.browser()

	pg := b.post("/signup", url.Values{"email": {"bad"}, "password": {"short"}, "display_name": {" "}})
	expectStatus(t, pg, 422, "メールアドレスの形式が正しくありません", "12 文字以上", "表示名を入力してください")

	pg = b.post("/signup", url.Values{"email": {" New@Example.com "}, "password": {goodPW}, "display_name": {"新井 一郎"}})
	expectStatus(t, pg, 200, "確認メールを送りました", "new@example.com", `data-code="signup_done"`)
	first := pg.body
	msgs := e.messagesTo("new@example.com", "verify_email")
	if len(msgs) != 1 {
		t.Fatalf("確認メールが 1 通のはず: %d", len(msgs))
	}
	m := msgs[0]
	// 確認前の宛先へのメールには、他人が書けてしまう表示名を入れない
	if m.Data["name"] != genericSalutation || m.Data["brand_name"] != itBrand || !strings.HasPrefix(m.Data["verify_url"], e.issuer+"/verify?token=") ||
		!strings.HasPrefix(m.IdempotencyKey, "auth:verify_email:") {
		t.Errorf("確認メール: %+v", m)
	}

	// 登録済みのアドレスでも、画面と状態コードは同じ。本人には「すでに登録されています」のメールが届く
	e.notifier.reset()
	pg = b.post("/signup", url.Values{"email": {"new@example.com"}, "password": {goodPW}, "display_name": {"二人目"}})
	expectStatus(t, pg, 200, "確認メールを送りました", "new@example.com", `data-code="signup_done"`)
	if strip := func(h string) string { return between(h, `<main`, `</main>`) }; strip(pg.body) != strip(first) {
		t.Errorf("登録済みかどうかで画面が変わってはいけない:\n%s\n---\n%s", strip(first), strip(pg.body))
	}
	if strings.Contains(pg.body, "登録済みです") {
		t.Error("登録済みであることを画面に出してはいけない")
	}
	if n := len(e.messagesTo("new@example.com", "verify_email")); n != 0 {
		t.Errorf("登録済みのアドレスに確認メールは送らない: %d", n)
	}
	ex := e.messagesTo("new@example.com", "account_exists")
	if len(ex) != 1 || ex[0].Data["login_url"] != e.issuer+"/login" || ex[0].Data["reset_url"] != e.issuer+"/forgot" ||
		ex[0].Data["brand_name"] != itBrand || ex[0].Data["name"] != "" {
		t.Errorf("account_exists: %+v", ex)
	}
	if u, _ := e.st.GetUserByEmail(context.Background(), "new@example.com"); u.DisplayName != "新井 一郎" {
		t.Errorf("登録済みのアカウントは変えない: %q", u.DisplayName)
	}

	// 確認の前はログインできない（パスワードが正しいときだけ理由を出す）
	pg = b.login("new@example.com", goodPW)
	expectStatus(t, pg, 403, `data-code="email_unverified"`, "/verify/resend")
	pg = b.login("new@example.com", "wrong password!!")
	expectStatus(t, pg, 401, `data-code="invalid_credentials"`)

	// 確認メールの再送（直前に送ったばかりなら送らない）
	e.notifier.reset()
	expectStatus(t, b.post("/verify/resend", url.Values{"email": {"new@example.com"}}), 202, "確認メールを送りました")
	if n := len(e.messagesTo("new@example.com", "verify_email")); n != 0 {
		t.Errorf("直後の再送は見送るはず: %d", n)
	}
	e.clock.Advance(2 * time.Minute)
	b.post("/verify/resend", url.Values{"email": {"new@example.com"}})
	if n := len(e.messagesTo("new@example.com", "verify_email")); n != 1 {
		t.Errorf("再送されるはず: %d", n)
	}
	// 未登録のアドレスでも同じ画面
	expectStatus(t, b.post("/verify/resend", url.Values{"email": {"nobody@example.com"}}), 202, "確認メールを送りました")
	expectStatus(t, b.post("/verify/resend", url.Values{"email": {"bad"}}), 422)

	tok := tokenFromURL(t, m.Data["verify_url"])
	// トークンを使ったら、no-referrer を付けてトークンのない URL へ転送する
	pg = b.get("/verify?token=" + tok)
	if pg.status != http.StatusSeeOther || pg.loc != "/verify" || pg.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("確認のリンク: %d %q %q", pg.status, pg.loc, pg.header.Get("Referrer-Policy"))
	}
	expectStatus(t, b.follow(pg), 200, "メールアドレスを確認しました", "new@example.com")
	expectStatus(t, b.get("/verify"), 400, `data-code="token_invalid"`)
	expectStatus(t, b.follow(b.get("/verify?token="+tok)), 400, `data-code="token_invalid"`)
	expectStatus(t, b.follow(b.get("/verify?token=short")), 400)

	// 確認済みなら再送しない
	e.notifier.reset()
	e.clock.Advance(2 * time.Minute)
	b.post("/verify/resend", url.Values{"email": {"new@example.com"}})
	if n := len(e.messages()); n != 0 {
		t.Errorf("確認済みには送らない: %d", n)
	}

	// 利用側を経由しないログインは DEFAULT_RETURN_URL へ
	pg = b.post("/login", url.Values{"email": {"NEW@example.com"}, "password": {goodPW}})
	if pg.status != http.StatusSeeOther || pg.loc != itReturn {
		t.Fatalf("ログイン後: %d %q", pg.status, pg.loc)
	}
	// ログイン済みでログイン画面を開くと戻り先へ
	if pg := b.get("/login"); pg.status != http.StatusSeeOther || pg.loc != itReturn {
		t.Errorf("ログイン済みのログイン画面: %d %q", pg.status, pg.loc)
	}
	if pg := b.get("/"); pg.loc != "/account" {
		t.Errorf("/: %q", pg.loc)
	}
	if pg := e.browser().get("/"); pg.loc != "/login" {
		t.Errorf("未ログインの /: %q", pg.loc)
	}
	expectStatus(t, b.get("/account"), 200, "新井 一郎", "new@example.com", "パスキーはまだありません")
}

func TestLoginLockout(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("lock@example.com", goodPW, "Lock", true)
	b := e.browser()
	expectStatus(t, b.post("/login", url.Values{}), 422, "メールアドレスを入力してください", "パスワードを入力してください")
	for i := 0; i < 5; i++ {
		expectStatus(t, b.login(u.Email, "wrong password "+string(rune('a'+i))), 401, "正しくありません")
	}
	pg := b.login(u.Email, goodPW)
	expectStatus(t, pg, 429, `data-code="too_many_attempts"`)
	if pg.header.Get("Retry-After") == "" {
		t.Error("Retry-After がありません")
	}
	e.clock.Advance(16 * time.Minute)
	pg = b.login(u.Email, goodPW)
	if pg.status != http.StatusSeeOther || pg.loc != itReturn {
		t.Fatalf("ロックが解けたらログインできるはず: %d %s", pg.status, pg.body)
	}
	// 存在しないアドレスも同じ応答
	expectStatus(t, e.browser().login("ghost@example.com", goodPW), 401, `data-code="invalid_credentials"`)
	if !strings.Contains(e.logText(), "ログインしました") || strings.Contains(e.logText(), goodPW) {
		t.Error("ログの記録")
	}
}

func TestPasswordResetRevokesSessionsAndTokens(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("reset@example.com", goodPW, "Reset", true)
	keep := e.createUser("keep@example.com", goodPW, "Keep", true)
	e.insertPasskey(u.ID, "乗っ取った側の鍵")
	e.insertPasskey(u.ID, "本人の鍵")
	e.insertPasskey(keep.ID, "他人の鍵")
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	tk := app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)
	// ロックされた人が再設定すれば、すぐにログインできる
	for i := 0; i < 5; i++ {
		e.browser().login(u.Email, "wrong password "+string(rune('a'+i)))
	}
	expectStatus(t, e.browser().login(u.Email, goodPW), 429, `data-code="too_many_attempts"`)

	other := e.browser()
	expectStatus(t, other.post("/forgot", url.Values{"email": {u.Email}}), 202, "再設定の手順をお送りしました")
	expectStatus(t, other.post("/forgot", url.Values{"email": {"nobody@example.com"}}), 202, "再設定の手順をお送りしました")
	expectStatus(t, other.post("/forgot", url.Values{"email": {"bad"}}), 422)
	msgs := e.messagesTo(u.Email, "password_reset")
	if len(msgs) != 1 || msgs[0].Data["brand_name"] != itBrand || !strings.HasPrefix(msgs[0].Data["reset_url"], e.issuer+"/reset?token=") {
		t.Fatalf("再設定のメール: %+v", msgs)
	}
	if len(e.messages()) != 1 {
		t.Errorf("未登録のアドレスには送らない: %d", len(e.messages()))
	}
	tok := tokenFromURL(t, msgs[0].Data["reset_url"])

	pg := other.get("/reset?token=" + tok)
	if pg.status != http.StatusSeeOther || pg.loc != "/reset" || pg.header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("再設定のリンク: %d %q %q", pg.status, pg.loc, pg.header.Get("Referrer-Policy"))
	}
	expectStatus(t, other.follow(pg), 200, "新しいパスワード", `data-testid="passkey-notice"`, "登録済みのパスキーはすべて削除されます")
	if strings.Contains(other.get("/reset").body, tok) {
		t.Error("画面にトークンを出してはいけない")
	}
	// トークンの Cookie がない別のブラウザーでは使えない
	expectStatus(t, e.browser().post("/reset", url.Values{"password": {"another password 1"}, "password_confirm": {"another password 1"}}), 400, `data-code="token_invalid"`)
	expectStatus(t, e.browser().follow(e.browser().get("/reset?token=bad")), 400, `data-code="token_invalid"`)
	expectStatus(t, other.post("/reset", url.Values{"password": {"another password 1"}, "password_confirm": {"different"}}), 422, "同じパスワード")
	expectStatus(t, other.post("/reset", url.Values{"password": {"short"}, "password_confirm": {"short"}}), 422, "12 文字以上")
	e.notifier.reset()
	expectStatus(t, other.post("/reset", url.Values{"password": {"another password 1"}, "password_confirm": {"another password 1"}}), 200,
		"パスワードを再設定しました", "登録済みのパスキーはすべて削除しました")
	ctx := context.Background()
	if n, _ := e.st.CountPasskeys(ctx, u.ID); n != 0 {
		t.Errorf("再設定したらパスキーはすべて消えるはず: %d", n)
	}
	if n, _ := e.st.CountPasskeys(ctx, keep.ID); n != 1 {
		t.Errorf("ほかの人のパスキーは残るはず: %d", n)
	}
	pkm := e.messagesTo(u.Email, "passkey_changed")
	if len(pkm) != 1 || pkm[0].Data["action"] != "removed" || pkm[0].Data["passkey_name"] != "乗っ取った側の鍵、本人の鍵（パスワードの再設定により 2 個すべて削除）" {
		t.Errorf("パスキーの削除の知らせ: %+v", pkm)
	}
	expectStatus(t, other.post("/reset", url.Values{"password": {"another password 2"}, "password_confirm": {"another password 2"}}), 400, `data-code="token_invalid"`)
	expectStatus(t, other.follow(other.get("/reset?token="+tok)), 400)

	if st, _, _ := e.userinfo(tk.access); st != 401 {
		t.Errorf("再設定後の userinfo: %d", st)
	}
	if pg := b.get("/account"); pg.status != http.StatusSeeOther {
		t.Errorf("再設定後のセッション: %d", pg.status)
	}
	if pg := e.browser().login(u.Email, "another password 1"); pg.status != http.StatusSeeOther {
		t.Errorf("新しいパスワードでログイン（再設定でロックも解ける）: %d %s", pg.status, pg.body)
	}
	expectStatus(t, e.browser().login(u.Email, goodPW), 401)
	// 無効化された人には送らない
	e.api("PATCH", "/v1/users/"+u.ID, map[string]any{"disabled": true})
	e.notifier.reset()
	e.clock.Advance(2 * time.Minute)
	other.post("/forgot", url.Values{"email": {u.Email}})
	if len(e.messages()) != 0 {
		t.Error("無効化された人には送らない")
	}
}

func TestAccountProfileAndPassword(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("acct@example.com", goodPW, "Acct", true)
	if pg := e.browser().get("/account"); pg.status != http.StatusSeeOther || pg.loc != "/login" {
		t.Fatalf("未ログイン: %d %q", pg.status, pg.loc)
	}
	app := e.rp("app", itSecretA, "/cb")
	b := e.browser()
	f := newFlow()
	tkMine := app.exchange(t, app.signIn(t, b, u.Email, goodPW, f), f)
	other := e.browser()
	f2 := newFlow()
	tkOther := app.exchange(t, app.signIn(t, other, u.Email, goodPW, f2), f2)

	expectStatus(t, b.post("/account/profile", url.Values{"display_name": {"  "}}), 422, "表示名を入力してください")
	pg := b.post("/account/profile", url.Values{"display_name": {"新しい名前"}})
	if pg.status != http.StatusSeeOther {
		t.Fatalf("%d", pg.status)
	}
	expectStatus(t, b.get("/account"), 200, "表示名を保存しました", `value="新しい名前"`)
	if _, m, _ := e.userinfo(tkMine.access); m["name"] != "新しい名前" {
		t.Errorf("userinfo の name: %v", m["name"])
	}

	expectStatus(t, b.post("/account/password", url.Values{"current_password": {"wrong"}, "new_password": {"another password 1"}, "new_password_confirm": {"another password 1"}}),
		401, "現在のパスワードが正しくありません")
	expectStatus(t, b.post("/account/password", url.Values{"current_password": {goodPW}, "new_password": {"another password 1"}, "new_password_confirm": {"x"}}),
		422, "同じパスワード")
	expectStatus(t, b.post("/account/password", url.Values{"new_password": {"short"}}), 422, "現在のパスワードを入力してください", "12 文字以上")
	pg = b.post("/account/password", url.Values{"current_password": {goodPW}, "new_password": {"another password 1"}, "new_password_confirm": {"another password 1"}})
	if pg.status != http.StatusSeeOther {
		t.Fatalf("%d %s", pg.status, pg.body)
	}
	expectStatus(t, b.get("/account"), 200, "パスワードを変更しました")
	// ほかの端末のセッションとトークンは失効し、いまのセッションのものは残る
	if st, _, _ := e.userinfo(tkMine.access); st != 200 {
		t.Errorf("いまのセッションのトークン: %d", st)
	}
	if st, _, _ := e.userinfo(tkOther.access); st != 401 {
		t.Errorf("ほかの端末のトークン: %d", st)
	}
	if pg := other.get("/account"); pg.status != http.StatusSeeOther {
		t.Errorf("ほかの端末のセッション: %d", pg.status)
	}
	// CSRF のないフォームは受け付けない
	req, _ := http.NewRequest("POST", e.issuer+"/account/profile", strings.NewReader("display_name=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if pg := b.do(req); pg.status != 403 {
		t.Errorf("CSRF なし: %d", pg.status)
	}
}

// insertPasskey はパスキーの行を直接入れる（ブラウザーでの登録は Playwright の試験で確かめる）。
func (e *env) insertPasskey(userID, name string) store.Passkey {
	e.t.Helper()
	cid := make([]byte, 32)
	rand.Read(cid)
	rec, _ := json.Marshal(map[string]any{"id": cid, "publicKey": []byte{1, 2, 3}, "authenticator": map[string]any{"signCount": 0}})
	p := store.Passkey{
		ID: newULID(), UserID: userID, CredentialID: cid, PublicKey: []byte{1, 2, 3}, AAGUID: make([]byte, 16),
		Name: name, Record: rec, CreatedAt: e.clock.Now(),
	}
	if err := e.st.InsertPasskey(context.Background(), p, 20); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func TestPasskeyGuardsAndManagement(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("pk@example.com", goodPW, "PK", true)
	other := e.createUser("pk2@example.com", goodPW, "PK2", true)
	b := e.browser()
	b.login(u.Email, goodPW)

	// ログイン直後は本人確認が新しいので、登録を始められる
	r := b.postJSON("/passkeys/register/begin", map[string]any{})
	if r.status != 200 {
		t.Fatalf("register begin: %d %s", r.status, r.raw)
	}
	pk := r.obj("options")["publicKey"].(map[string]any)
	sel := pk["authenticatorSelection"].(map[string]any)
	if sel["residentKey"] != "required" || sel["requireResidentKey"] != true || sel["userVerification"] != "required" {
		t.Errorf("authenticatorSelection: %v", sel)
	}
	rpObj := pk["rp"].(map[string]any)
	if rpObj["id"] != "localhost" || rpObj["name"] != itBrand {
		t.Errorf("rp: %v", rpObj)
	}
	if r.body["ceremony"] == "" {
		t.Error("ceremony がありません")
	}

	// 既存のパスキーは excludeCredentials に入る
	p1 := e.insertPasskey(u.ID, "仕事の Mac")
	r = b.postJSON("/passkeys/register/begin", map[string]any{})
	if ex, _ := r.obj("options")["publicKey"].(map[string]any)["excludeCredentials"].([]any); len(ex) != 1 {
		t.Errorf("excludeCredentials: %v", ex)
	}
	expectStatus(t, b.get("/account"), 200, "仕事の Mac", "1 / 20", "まだ使っていません")

	// 手続きの ID が違う・使い回しは受け付けない
	r = b.postJSON("/passkeys/register/finish?c=nope", map[string]any{})
	if r.status != 400 || r.errCode() != "ceremony_expired" {
		t.Errorf("不正な手続き: %d %s", r.status, r.raw)
	}
	begin := b.postJSON("/passkeys/register/begin", map[string]any{})
	c := begin.body["ceremony"].(string)
	b.postJSON("/passkeys/register/finish?c="+url.QueryEscape(c), map[string]any{"id": "x"})
	if r := b.postJSON("/passkeys/register/finish?c="+url.QueryEscape(c), map[string]any{}); r.errCode() != "ceremony_expired" {
		t.Errorf("手続きの使い回し: %s", r.raw)
	}
	// 別のセッションで始めた手続きは使えない
	begin = b.postJSON("/passkeys/register/begin", map[string]any{})
	b2 := e.browser()
	b2.login(u.Email, goodPW)
	if r := b2.postJSON("/passkeys/register/finish?c="+url.QueryEscape(begin.body["ceremony"].(string)), map[string]any{}); r.errCode() != "ceremony_expired" {
		t.Errorf("別のセッションの手続き: %s", r.raw)
	}

	// 名前の変更（本人確認は不要）
	expectStatus(t, b.post("/account/passkeys/"+p1.ID+"/rename", url.Values{"name": {" "}}), 422, "名前を入力してください")
	if pg := b.post("/account/passkeys/"+p1.ID+"/rename", url.Values{"name": {"家の iPhone"}}); pg.status != http.StatusSeeOther || pg.loc != "/account#passkeys" {
		t.Fatalf("rename: %d %q", pg.status, pg.loc)
	}
	expectStatus(t, b.get("/account"), 200, "家の iPhone", "パスキーの名前を変更しました")
	// 他人のパスキーは触れない
	op := e.insertPasskey(other.ID, "他人の鍵")
	b.post("/account/passkeys/"+op.ID+"/rename", url.Values{"name": {"乗っ取り"}})
	expectStatus(t, b.get("/account"), 200, "見つかりませんでした")
	b.post("/account/passkeys/"+op.ID+"/delete", nil)
	if n, _ := e.st.CountPasskeys(context.Background(), other.ID); n != 1 {
		t.Error("他人のパスキーを消せてはいけない")
	}

	// 10 分を過ぎると、追加と削除の前に本人確認が要る
	e.clock.Advance(11 * time.Minute)
	r = b.postJSON("/passkeys/register/begin", map[string]any{})
	if r.status != 403 || r.errCode() != "reauth_required" || r.body["redirect"] != "/reauth?next=%2Faccount%23passkeys" {
		t.Errorf("本人確認が必要: %d %s", r.status, r.raw)
	}
	expectStatus(t, b.get("/account"), 200, "もう一度本人確認をお願いしています", "/reauth?next=")
	pg := b.post("/account/passkeys/"+p1.ID+"/delete", nil)
	if pg.status != http.StatusSeeOther || pg.loc != "/reauth?next=%2Faccount%23passkeys" {
		t.Fatalf("削除の前の本人確認: %d %q", pg.status, pg.loc)
	}
	expectStatus(t, b.get(pg.loc), 200, "本人確認", u.Email, "パスキーで確認")
	expectStatus(t, b.post("/reauth", url.Values{"password": {"wrong"}, "next": {"/account#passkeys"}}), 401, "パスワードが正しくありません")
	expectStatus(t, b.post("/reauth", url.Values{"next": {"/account"}}), 422)
	pg = b.post("/reauth", url.Values{"password": {goodPW}, "next": {"https://evil.example/"}})
	if pg.loc != "/account" {
		t.Errorf("外部への next は使わない: %q", pg.loc)
	}
	e.notifier.reset()
	pg = b.post("/account/passkeys/"+p1.ID+"/delete", nil)
	if pg.status != http.StatusSeeOther || pg.loc != "/account#passkeys" {
		t.Fatalf("削除: %d %q", pg.status, pg.loc)
	}
	expectStatus(t, b.get("/account"), 200, "パスキーを削除しました", "パスキーはまだありません")
	msgs := e.messagesTo(u.Email, "passkey_changed")
	if len(msgs) != 1 || msgs[0].Data["action"] != "removed" || msgs[0].Data["passkey_name"] != "家の iPhone" ||
		msgs[0].Data["name"] != "PK" || msgs[0].Data["brand_name"] != itBrand {
		t.Errorf("削除の通知: %+v", msgs)
	}

	// 上限は 20 個
	for i := 0; i < 20; i++ {
		e.insertPasskey(u.ID, "鍵")
	}
	r = b.postJSON("/passkeys/register/begin", map[string]any{})
	if r.status != 409 || r.errCode() != "passkey_limit" {
		t.Errorf("上限: %d %s", r.status, r.raw)
	}
	if err := e.st.InsertPasskey(context.Background(), store.Passkey{ID: newULID(), UserID: u.ID, CredentialID: []byte("x"), AAGUID: make([]byte, 16), Record: []byte("{}"), CreatedAt: time.Now()}, 20); err != store.ErrLimit {
		t.Errorf("store の上限: %v", err)
	}
	expectStatus(t, b.get("/account"), 200, "20 / 20", "登録できるのは 20 個まで")

	// ログインしていなければ JSON で知らせる
	r = e.browser().postJSON("/passkeys/register/begin", map[string]any{})
	if r.status != 401 || r.body["redirect"] != "/login" {
		t.Errorf("未ログイン: %d %s", r.status, r.raw)
	}
}

func TestPasskeyLoginAndReauthBegin(t *testing.T) {
	e := newEnv(t)
	u := e.createUser("pkl@example.com", goodPW, "PKL", true)
	b := e.browser()
	r := b.postJSON("/passkeys/login/begin", map[string]any{"mediation": "conditional"})
	if r.status != 200 || r.obj("options")["mediation"] != "conditional" {
		t.Fatalf("conditional: %d %s", r.status, r.raw)
	}
	pk := r.obj("options")["publicKey"].(map[string]any)
	if pk["userVerification"] != "required" || pk["rpId"] != "localhost" || pk["allowCredentials"] != nil {
		t.Errorf("要求の内容: %v", pk)
	}
	r = b.postJSON("/passkeys/login/begin", map[string]any{})
	if r.status != 200 {
		t.Fatal(r.status)
	}
	c := r.body["ceremony"].(string)
	// でたらめな応答は 401
	bogus := map[string]any{"id": "AAAA", "rawId": "AAAA", "type": "public-key", "response": map[string]any{
		"clientDataJSON": "e30", "authenticatorData": "AAAA", "signature": "AAAA", "userHandle": "AAAA"}}
	r = b.postJSON("/passkeys/login/finish?c="+url.QueryEscape(c), bogus)
	if r.status != 401 || r.errCode() != "passkey_invalid" {
		t.Errorf("でたらめな応答: %d %s", r.status, r.raw)
	}
	// 期限切れ・不明の手続き
	r = b.postJSON("/passkeys/login/begin", map[string]any{})
	c = r.body["ceremony"].(string)
	e.clock.Advance(6 * time.Minute)
	if r := b.postJSON("/passkeys/login/finish?c="+url.QueryEscape(c), bogus); r.errCode() != "ceremony_expired" {
		t.Errorf("期限切れの手続き: %s", r.raw)
	}
	// 期限切れの認可リクエスト
	if r := b.postJSON("/passkeys/login/finish?c=x&ar=01NOTEXISTING0000000000000", bogus); r.errCode() != "auth_request_expired" {
		t.Errorf("期限切れの認可リクエスト: %s", r.raw)
	}

	// 本人確認：パスキーがなければ 409、あれば allowCredentials に自分のものだけが入る
	b.login(u.Email, goodPW)
	if r := b.postJSON("/passkeys/reauth/begin", map[string]any{}); r.status != 409 || r.errCode() != "no_passkeys" {
		t.Errorf("パスキーなし: %d %s", r.status, r.raw)
	}
	expectStatus(t, b.get("/reauth?next=/account"), 200, "本人確認")
	e.insertPasskey(u.ID, "鍵 A")
	other := e.createUser("pkl2@example.com", goodPW, "Other", true)
	e.insertPasskey(other.ID, "他人の鍵")
	r = b.postJSON("/passkeys/reauth/begin", map[string]any{})
	if ac, _ := r.obj("options")["publicKey"].(map[string]any)["allowCredentials"].([]any); r.status != 200 || len(ac) != 1 {
		t.Errorf("allowCredentials: %d %s", r.status, r.raw)
	}
	expectStatus(t, b.get("/reauth?next=/account"), 200, "パスキーで確認")
}

func TestAdminAPI(t *testing.T) {
	e := newEnv(t)
	a := e.createUser("a@example.com", goodPW, "Alpha", true, "naas-admin")
	e.clock.Advance(time.Second)
	bu := e.createUser("b@example.com", goodPW, "Bravo", false)
	e.clock.Advance(time.Second)
	e.createUser("c@example.org", goodPW, "Charlie 100%", true)
	e.insertPasskey(a.ID, "鍵")

	// notifier 用の INTERNAL_API_TOKEN では管理 API を使えない
	req, _ := http.NewRequest("GET", e.adminTS.URL+"/v1/users", nil)
	req.Header.Set("Authorization", "Bearer "+itToken)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 401 {
		t.Fatalf("INTERNAL_API_TOKEN で通ってはいけない: %v %v", err, res)
	}
	// 公開側の待ち受けには管理 API がない
	req, _ = http.NewRequest("GET", e.issuer+"/v1/users", nil)
	req.Header.Set("Authorization", "Bearer "+itAdmin)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 404 {
		t.Fatalf("公開側の /v1/users は 404 のはず: %v %v", err, res)
	}
	if res, err := http.Get(e.adminTS.URL + "/readyz"); err != nil || res.StatusCode != 200 {
		t.Fatalf("管理側の /readyz: %v %v", err, res)
	}
	r := e.api("GET", "/v1/users", nil)
	if r.status != 200 || r.body["total"].(float64) != 3 || r.body["page"].(float64) != 1 || r.body["per_page"].(float64) != 50 {
		t.Fatalf("一覧: %d %s", r.status, r.raw)
	}
	items := r.body["items"].([]any)
	first := items[0].(map[string]any)
	if first["email"] != "c@example.org" {
		t.Errorf("新しい順のはず: %v", first["email"])
	}
	last := items[2].(map[string]any)
	if last["passkey_count"].(float64) != 1 || last["groups"].([]any)[0] != "naas-admin" || last["email_verified"] != true {
		t.Errorf("user の形: %v", last)
	}
	for _, k := range []string{"id", "email", "display_name", "groups", "email_verified", "disabled", "passkey_count", "created_at"} {
		if _, ok := last[k]; !ok {
			t.Errorf("user に %s がありません", k)
		}
	}
	if _, ok := last["role"]; ok {
		t.Error("role はもう出さない")
	}
	if r := e.api("GET", "/v1/users?group=naas-admin", nil); r.body["total"].(float64) != 1 {
		t.Errorf("グループで絞り込み: %s", r.raw)
	}
	if r := e.api("GET", "/v1/users?q=100%25", nil); r.body["total"].(float64) != 1 {
		t.Errorf("%%のエスケープ: %s", r.raw)
	}
	if r := e.api("GET", "/v1/users?q=EXAMPLE.COM", nil); r.body["total"].(float64) != 2 {
		t.Errorf("大文字小文字: %s", r.raw)
	}
	if r := e.api("GET", "/v1/users?per_page=1&page=2", nil); len(r.body["items"].([]any)) != 1 || r.body["items"].([]any)[0].(map[string]any)["email"] != "b@example.com" {
		t.Errorf("ページ: %s", r.raw)
	}

	r = e.api("GET", "/v1/users/"+bu.ID, nil)
	if r.status != 200 || r.obj("user")["email_verified"] != false || len(r.obj("user")["groups"].([]any)) != 0 {
		t.Errorf("取得: %s", r.raw)
	}
	if r := e.api("GET", "/v1/users/nope", nil); r.status != 404 || r.errCode() != "not_found" {
		t.Errorf("404: %s", r.raw)
	}
	if r := e.api("PATCH", "/v1/users/nope", map[string]any{"disabled": true}); r.status != 404 {
		t.Errorf("PATCH 404: %d", r.status)
	}
	if r := e.api("PUT", "/v1/users/nope/groups", map[string]any{"groups": []string{"x"}}); r.status != 404 {
		t.Errorf("PUT 404: %d", r.status)
	}

	r = e.api("PUT", "/v1/users/"+bu.ID+"/groups", map[string]any{"groups": []string{"ops", "naas-admin", "ops"}})
	if g := r.obj("user")["groups"].([]any); r.status != 200 || len(g) != 2 || g[0] != "naas-admin" || g[1] != "ops" {
		t.Fatalf("グループ: %d %s", r.status, r.raw)
	}
	r = e.api("PUT", "/v1/users/"+bu.ID+"/groups", map[string]any{"groups": []string{}})
	if g := r.obj("user")["groups"].([]any); len(g) != 0 {
		t.Errorf("空にする: %s", r.raw)
	}
	r = e.api("PATCH", "/v1/users/"+bu.ID, map[string]any{"disabled": true})
	if r.obj("user")["disabled"] != true {
		t.Errorf("無効化: %s", r.raw)
	}
	r = e.api("PATCH", "/v1/users/"+bu.ID, map[string]any{"disabled": true})
	if r.status != 200 {
		t.Errorf("二度目の無効化: %d", r.status)
	}
	r = e.api("PATCH", "/v1/users/"+bu.ID, map[string]any{"disabled": false})
	if r.obj("user")["disabled"] != false {
		t.Errorf("再有効化: %s", r.raw)
	}
}

func TestBootstrapAdmin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	groups := []string{"naas-admin", "ops"}
	if err := BootstrapAdmin(ctx, e.st, e.hasher, log, "", "", groups, e.clock.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	if err := BootstrapAdmin(ctx, e.st, e.hasher, log, "Root@Example.com", "short", groups, e.clock.Now(), newULID); err == nil {
		t.Error("短いパスワードはエラー")
	}
	if err := BootstrapAdmin(ctx, e.st, e.hasher, log, "root@example.com", goodPW, groups, e.clock.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	u, err := e.st.GetUserByEmail(ctx, "root@example.com")
	if err != nil || u.EmailVerifiedAt == nil {
		t.Fatalf("%v %+v", err, u)
	}
	g, _ := e.st.UserGroups(ctx, u.ID)
	if strings.Join(g, ",") != "naas-admin,ops" {
		t.Errorf("groups: %v", g)
	}
	// すでにいれば何もしない
	if err := BootstrapAdmin(ctx, e.st, e.hasher, log, "other@example.com", goodPW, groups, e.clock.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.GetUserByEmail(ctx, "other@example.com"); err != store.ErrNotFound {
		t.Error("管理者がいれば作らない")
	}
	// 既存の利用者（確認済み・有効）は、グループに入れるだけでパスワードを変えない
	e2 := newEnvOn(t, newDB(t), nil)
	x := e2.createUser("x@example.com", "old password 12", "X", true)
	if err := BootstrapAdmin(ctx, e2.st, e2.hasher, log, "x@example.com", goodPW, []string{"naas-admin"}, time.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	x2, _ := e2.st.GetUserDetail(ctx, x.ID)
	if !x2.Active() || !x2.InGroup("naas-admin") {
		t.Errorf("昇格: %+v", x2)
	}
	if pg := e2.browser().login("x@example.com", "old password 12"); pg.status != http.StatusSeeOther {
		t.Errorf("パスワードは上書きしないはず: %d", pg.status)
	}

	// 管理者のグループに無効化された人しかいなければ、有効な人がいないとみなす。
	// ただし無効化された利用者を有効に戻したり、確認前の利用者を管理者にしたりはしない
	e3 := newEnvOn(t, newDB(t), nil)
	old := e3.createUser("old-admin@example.com", goodPW, "Old", true, "naas-admin")
	if _, err := e3.st.SetDisabled(ctx, old.ID, true, time.Now(), ""); err != nil {
		t.Fatal(err)
	}
	if n, _ := e3.st.CountActiveGroupMembers(ctx, "naas-admin"); n != 0 {
		t.Fatalf("無効化された人は数えない: %d", n)
	}
	if err := BootstrapAdmin(ctx, e3.st, e3.hasher, log, "old-admin@example.com", goodPW, []string{"naas-admin"}, time.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	if o2, _ := e3.st.GetUserByID(ctx, old.ID); o2.DisabledAt == nil {
		t.Error("無効化された利用者を有効に戻してはいけない")
	}
	squat := e3.createUser("squat@example.com", "attacker password", "Squat", false)
	if err := BootstrapAdmin(ctx, e3.st, e3.hasher, log, "squat@example.com", goodPW, []string{"naas-admin"}, time.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	if g, _ := e3.st.UserGroups(ctx, squat.ID); len(g) != 0 {
		t.Errorf("確認前の利用者を管理者にしてはいけない: %v", g)
	}
	// 別のアドレスなら新しく作る
	if err := BootstrapAdmin(ctx, e3.st, e3.hasher, log, "new-admin@example.com", goodPW, []string{"naas-admin"}, time.Now(), newULID); err != nil {
		t.Fatal(err)
	}
	if n, _ := e3.st.CountActiveGroupMembers(ctx, "naas-admin"); n != 1 {
		t.Errorf("新しい管理者: %d", n)
	}
}

func TestMigrationFromRoleToGroups(t *testing.T) {
	t.Parallel()
	db := emptyDB(t)
	ctx := context.Background()
	// 0001 だけを当てた状態を作る
	b, err := store.MigrationSQL("0001_init")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (version VARCHAR(255) CHARACTER SET ascii NOT NULL PRIMARY KEY, applied_at DATETIME(6) NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, s := range store.SplitStatements(b) {
		if _, err := db.Exec(s.SQL); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("INSERT INTO schema_migrations VALUES ('0001_init', UTC_TIMESTAMP(6))")
	now := time.Now().UTC()
	for _, r := range []struct{ id, email, role string }{
		{"01HADM1N000000000000000000", "admin@example.com", "admin"},
		{"01HUSER0000000000000000000", "user@example.com", "user"},
	} {
		if _, err := db.Exec("INSERT INTO users (id, email, display_name, password_hash, role, email_verified_at, created_at, updated_at) VALUES (?, ?, 'x', 'h', ?, ?, ?, ?)",
			r.id, r.email, r.role, now, now, now); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec("INSERT INTO sessions (token_hash, user_id, realm, created_at, expires_at) VALUES (UNHEX(SHA2('x',256)), '01HADM1N000000000000000000', 'admin', ?, ?)", now, now.Add(time.Hour))

	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("二度目のマイグレーション: %v", err)
	}
	st := store.New(db)
	a, _ := st.GetUserDetail(ctx, "01HADM1N000000000000000000")
	u, _ := st.GetUserDetail(ctx, "01HUSER0000000000000000000")
	if !a.InGroup("naas-admin") || len(u.Groups) != 0 {
		t.Errorf("admin → naas-admin: %v %v", a.Groups, u.Groups)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'users' AND column_name = 'role'").Scan(&n)
	if n != 0 {
		t.Error("role の列が残っています")
	}
	db.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'sessions'").Scan(&n)
	if n != 0 {
		t.Error("sessions の表が残っています")
	}
	if c, _ := st.CountActiveGroupMembers(ctx, "naas-admin"); c != 1 {
		t.Errorf("naas-admin: %d", c)
	}
}

func TestCleanupAndConcurrentMigrate(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.createUser("clean@example.com", goodPW, "Clean", true)
	b := e.browser()
	b.login(u.Email, goodPW)
	b.postJSON("/passkeys/login/begin", map[string]any{})
	app := e.rp("app", itSecretA, "/cb")
	b.get(app.authURL(newFlow()))
	b.login(u.Email, "wrong password!!")
	if _, err := e.st.HitRateLimit(ctx, [32]byte{1}, time.Now()); err != nil {
		t.Fatal(err)
	}
	far := time.Now().Add(48 * time.Hour)
	if err := e.st.Cleanup(ctx, far, store.CleanupPolicy{Attempts: time.Hour, Tokens: time.Hour, Unverified: 7 * 24 * time.Hour, RateLimits: time.Hour}); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"auth_sessions", "webauthn_ceremonies", "oidc_auth_requests", "oidc_access_tokens", "login_attempts", "rate_limits"} {
		var n int
		e.db.QueryRow("SELECT COUNT(*) FROM " + tbl).Scan(&n)
		if n != 0 {
			t.Errorf("%s が残っています: %d", tbl, n)
		}
	}
	// 同時に起動してもマイグレーションと鍵の用意が衝突しない
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			if err := store.Migrate(ctx, e.db); err != nil {
				errs <- err
				return
			}
			_, err := e.st.EnsureSecret(ctx, "test_secret", 32, time.Now(), e.atRest)
			errs <- err
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	s1, _ := e.st.EnsureSecret(ctx, "test_secret", 32, time.Now(), e.atRest)
	s2, _ := e.st.EnsureSecret(ctx, "test_secret", 32, time.Now(), e.atRest)
	if len(s1) != 32 || string(s1) != string(s2) {
		t.Error("秘密が変わってはいけない")
	}
}
