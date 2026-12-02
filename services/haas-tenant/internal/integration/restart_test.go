//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// 利用者の再起動（POST /v1/instances/{id}/restart。haas-design.md 5.1）の結合試験。

// restartRaw は tok で POST /v1/instances/{id}/restart を呼び、状態コード、本文、Retry-After を返す。
// 問い合わせの文字列を付けたいときは id の後ろに書く（例 id+"?actor_role=admin"。/restart の後ろに付け直す）。
func (e *env) restartRaw(tok, id string, body any) (int, obj, string) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	id, query, _ := strings.Cut(id, "?")
	if query != "" {
		query = "?" + query
	}
	req, err := http.NewRequest("POST", e.srv.URL+"/v1/instances/"+id+"/restart"+query, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out obj
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			e.t.Fatalf("restart: JSON でない応答 %d: %s", resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, out, resp.Header.Get("Retry-After")
}

// mustRestart は再起動が受け付けられ（200 {instance}）、updating になることを確かめる。
func (e *env) mustRestart(tok, id string, body obj) obj {
	e.t.Helper()
	code, out, _ := e.restartRaw(tok, id, body)
	if code != 200 {
		e.t.Fatalf("restart: %d %v", code, out)
	}
	inst := out["instance"].(obj)
	if inst["status"] != "updating" || inst["id"] != id {
		e.t.Fatalf("restart の応答: %v", inst)
	}
	return inst
}

// snapshot はインスタンスの状態、更新時刻、履歴の数、ジョブの数（DB から直に読む。何も変わっていないことを確かめるため）。
type snapshot struct {
	Status, UpdatedAt  string
	Events, Jobs, Rest int // Rest は restart のジョブの数
}

func (e *env) snapshot(id string) snapshot {
	e.t.Helper()
	var s snapshot
	var upd time.Time
	if err := e.db.QueryRow("SELECT status, updated_at FROM instances WHERE id = ?", id).Scan(&s.Status, &upd); err != nil {
		e.t.Fatal(err)
	}
	s.UpdatedAt = upd.Format(time.RFC3339Nano)
	e.db.QueryRow("SELECT COUNT(*) FROM instance_events WHERE instance_id = ?", id).Scan(&s.Events)
	e.db.QueryRow("SELECT COUNT(*) FROM jobs WHERE instance_id = ?", id).Scan(&s.Jobs)
	e.db.QueryRow("SELECT COUNT(*) FROM jobs WHERE instance_id = ? AND type = 'restart'", id).Scan(&s.Rest)
	return s
}

// lastEvent は最後の履歴。
func (e *env) lastEvent(id string) obj {
	e.t.Helper()
	items := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	return items[len(items)-1].(obj)
}

// 持ち主の再起動：updating にして restart を積み、ジョブの instance は reconfigure と同じ形（user_config を含む）。
// 成功で running に戻る。settings は変えない
func TestRestart(t *testing.T) {
	e := newEnv(t, envOpts{restartCooldown: 300 * time.Second})
	id := e.createWith("u1", "rs-box", obj{"dns": obj{"search_domains": []string{"corp.example"}}})["id"].(string)
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "0.29.8")
	before := e.instance(id)
	beforeSettings := e.getSettings(id)

	inst := e.mustRestart(userTok, id, user("u1", nil))
	if inst["queue_position"] == nil || inst["headscale_id"] != "rs-box" {
		t.Fatalf("再起動の応答: %v", inst)
	}
	ev := e.lastEvent(id)
	d := ev["detail"].(obj)
	if ev["type"] != "restart_requested" || ev["actor_id"] != "u1" || ev["actor_role"] != "user" ||
		d["from"] != "running" || d["to"] != "updating" || d["job_type"] != "restart" || d["job_id"] == nil {
		t.Fatalf("restart_requested の履歴: %v", ev)
	}

	// updating のあいだは、再起動、削除、設定の変更は今までどおり 409
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/restart", user("u1", nil))
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/restart", admin("admin1", nil))
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()}))
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))

	j := e.mustClaim("w1", "restart")
	ji := j["instance"].(obj)
	if j["id"] != d["job_id"] || num(j["attempts"]) != 1 || ji["id"] != id || ji["status"] != "updating" ||
		ji["headscale_id"] != "rs-box" || ji["fqdn"] != "rs-box.haas.example.test" ||
		!reflect.DeepEqual(dig(j, "instance", "user_config", "dns", "search_domains"), []any{"corp.example"}) {
		t.Fatalf("restart のジョブ: %v", j)
	}
	if code, _ := e.heartbeat(j, "w1"); code != 204 {
		t.Fatalf("heartbeat: %d", code)
	}
	e.mustComplete(j, "0.29.8")
	after := e.instance(id)
	if after["status"] != "running" || after["last_error"] != nil || after["failed_job_type"] != nil ||
		after["expires_at"] != before["expires_at"] || !reflect.DeepEqual(e.getSettings(id), beforeSettings) {
		t.Fatalf("再起動の完了後: %v", after)
	}
	if ev := e.lastEvent(id); ev["type"] != "job_succeeded" || ev["detail"].(obj)["job_type"] != "restart" ||
		ev["detail"].(obj)["to"] != "running" {
		t.Fatalf("完了の履歴: %v", ev)
	}
	if e.claim("w1") != nil {
		t.Fatal("ジョブが残っている")
	}
	// ジョブの一覧にも種類 restart で出る
	jobs := e.must(200, "GET", "/v1/instances/"+id+"/jobs", nil)["items"].([]any)
	if jobs[0].(obj)["type"] != "restart" || jobs[0].(obj)["status"] != "succeeded" {
		t.Fatalf("ジョブの一覧: %v", jobs)
	}
}

// ほかの利用者は再起動できない：存在しない場合と同じ 404 で、ジョブも状態も履歴も変わらない
func TestRestartOtherUser(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10, restartCooldown: 300 * time.Second})
	id := e.running("u1", "own-box")
	pending := e.create("u1", "own-pending")["id"].(string)
	base := e.snapshot(id)

	// 存在しないインスタンスへの応答と、ほかの人のインスタンスへの応答は、本文まで同じ
	codeNone, none, _ := e.restartRaw(userTok, "01JXXXXXXXXXXXXXXXXXXXXXXX", user("u2", nil))
	if codeNone != 404 || errCode(none) != "not_found" {
		t.Fatalf("存在しないインスタンス: %d %v", codeNone, none)
	}
	for _, tok := range []string{userTok, adminTok} {
		code, out, _ := e.restartRaw(tok, id, user("u2", nil))
		if code != 404 || !reflect.DeepEqual(out, none) {
			t.Fatalf("ほかの利用者（%s）: %d %v, want 404 %v", tok, code, out, none)
		}
	}
	// running 以外でも 409 ではなく 404（ほかの人のインスタンスの状態を漏らさない）
	if code, out, _ := e.restartRaw(userTok, pending, user("u2", nil)); code != 404 || !reflect.DeepEqual(out, none) {
		t.Fatalf("ほかの人の pending: %d %v", code, out)
	}
	// 問い合わせの文字列で渡しても同じ
	if code, out, _ := e.restartRaw(userTok, id+"?actor_id=u2&actor_role=user", nil); code != 404 || !reflect.DeepEqual(out, none) {
		t.Fatalf("問い合わせの文字列: %d %v", code, out)
	}
	if got := e.snapshot(id); got != base {
		t.Fatalf("ほかの利用者の再起動で変わった: %+v → %+v", base, got)
	}
	if e.claim("w1") != nil {
		t.Fatal("ほかの利用者の再起動でジョブが積まれた")
	}
	if e.instance(id)["status"] != "running" {
		t.Fatal("状態が変わった")
	}

	// 持ち主は通る
	e.mustRestart(userTok, id, user("u1", nil))
	e.mustComplete(e.mustClaim("w1", "restart"), "")
	// 管理者は持ち主でなくても通る（冷却時間も掛けない）
	inst := e.mustRestart(adminTok, id, admin("admin1", nil))
	if inst["owner_id"] != "u1" {
		t.Fatalf("管理者の再起動: %v", inst)
	}
	if ev := e.lastEvent(id); ev["type"] != "restart_requested" || ev["actor_id"] != "admin1" || ev["actor_role"] != "admin" {
		t.Fatalf("管理者の再起動の履歴: %v", ev)
	}
	e.mustComplete(e.mustClaim("w1", "restart"), "")
}

// 利用者ポータルのトークンで actor を偽った場合。tenant はポータルが入れた actor_id（認証済みの利用者の ID）を信じる決まりなので、
// 持ち主の ID そのものを入れられたら区別できない（その防ぎはポータルの認証にある）。tenant で防げるのは次のもの：
// 管理者を名乗る、役割を省く・ほかの値にする、自分の ID でほかの人のインスタンスを指す。どれもジョブを積まず、何も変えない
func TestRestartActorTrust(t *testing.T) {
	e := newEnv(t, envOpts{restartCooldown: 300 * time.Second})
	id := e.running("u1", "trust-box")
	base := e.snapshot(id)
	for _, c := range []struct {
		name   string
		path   string
		body   any
		status int
		code   string
	}{
		{"管理者を名乗る", id, admin("u2", nil), 403, "forbidden"},
		{"持ち主の ID で管理者を名乗る", id, admin("u1", nil), 403, "forbidden"},
		{"問い合わせの文字列で管理者を名乗る", id + "?actor_role=admin", obj{"actor_id": "u2"}, 403, "forbidden"},
		{"役割を省く", id, obj{"actor_id": "u1"}, 422, "validation_failed"},
		{"役割の大文字", id, obj{"actor_id": "u1", "actor_role": "Admin"}, 422, "validation_failed"},
		{"知らない役割", id, obj{"actor_id": "u1", "actor_role": "system"}, 422, "validation_failed"},
		{"actor_id がない", id, obj{"actor_role": "user"}, 422, "validation_failed"},
		{"actor_id が長すぎる", id, user(string(bytes.Repeat([]byte("u"), 65)), nil), 422, "validation_failed"},
		{"本文が無い", id, nil, 422, "validation_failed"},
		{"ほかの利用者の ID", id, user("u2", nil), 404, "not_found"},
		{"持ち主の ID に似たほかの ID", id, user("u1x", nil), 404, "not_found"},
	} {
		code, out, _ := e.restartRaw(userTok, c.path, c.body)
		if code != c.status || errCode(out) != c.code {
			t.Errorf("%s: %d %v, want %d %s", c.name, code, out, c.status, c.code)
		}
	}
	if got := e.snapshot(id); got != base {
		t.Fatalf("断った要求で変わった: %+v → %+v", base, got)
	}
	// provisioner のトークンでは呼べない
	if code, out, _ := e.restartRaw(provTok, id, user("u1", nil)); code != 403 || errCode(out) != "forbidden" {
		t.Fatalf("provisioner のトークン: %d %v", code, out)
	}
	// 知らないトークンは 401
	if code, out, _ := e.restartRaw("wrong", id, user("u1", nil)); code != 401 || errCode(out) != "unauthorized" {
		t.Fatalf("知らないトークン: %d %v", code, out)
	}
	if got := e.snapshot(id); got != base || e.claim("w1") != nil {
		t.Fatalf("断った要求で変わった: %+v → %+v", base, got)
	}
}

// running 以外は、持ち主でも管理者でも 409 invalid_state。ジョブを積まず、何も変えない
func TestRestartInvalidStates(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(e *env) string
	}{
		{"pending", func(e *env) string { return e.create("u1", "st-box")["id"].(string) }},
		{"approved", func(e *env) string {
			id := e.create("u1", "st-box")["id"].(string)
			e.approve(id)
			return id
		}},
		{"provisioning", func(e *env) string {
			id := e.create("u1", "st-box")["id"].(string)
			e.approve(id)
			e.mustClaim("w1", "provision")
			return id
		}},
		{"updating", func(e *env) string {
			id := e.running("u1", "st-box")
			e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
			return id
		}},
		{"failed", func(e *env) string {
			id := e.create("u1", "st-box")["id"].(string)
			e.approve(id)
			e.failJob(e.mustClaim("w1", "provision"), "w1", "致命的", false)
			return id
		}},
		{"rejected", func(e *env) string {
			id := e.create("u1", "st-box")["id"].(string)
			e.must(200, "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1", "reason": "x"})
			return id
		}},
		{"deleting", func(e *env) string {
			id := e.running("u1", "st-box")
			e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))
			return id
		}},
		{"deleted", func(e *env) string {
			id := e.running("u1", "st-box")
			e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))
			e.mustComplete(e.mustClaim("w1", "destroy"), "")
			return id
		}},
		{"expired", func(e *env) string {
			// 期限切れで deleting になったもの
			id := e.running("u1", "st-box")
			e.clock.Advance(61 * day)
			e.expire()
			return id
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, envOpts{restartCooldown: 300 * time.Second})
			id := c.make(e)
			base := e.snapshot(id)
			want := c.name
			if c.name == "expired" {
				want = "deleting"
			}
			if base.Status != want {
				t.Fatalf("前提の状態が %s", base.Status)
			}
			for _, b := range []obj{user("u1", nil), admin("admin1", nil)} {
				tok := userTok
				if b["actor_role"] == "admin" {
					tok = adminTok
				}
				code, out, _ := e.restartRaw(tok, id, b)
				if code != 409 || errCode(out) != "invalid_state" {
					t.Errorf("%v: %d %v", b, code, out)
				}
			}
			if got := e.snapshot(id); got != base || got.Rest != 0 {
				t.Fatalf("断った再起動で変わった: %+v → %+v", base, got)
			}
		})
	}
}

// 連続の再起動を防ぐ：前の restart のジョブを積んでから RESTART_COOLDOWN_SECONDS のうちは 429。管理者には掛けない
func TestRestartCooldown(t *testing.T) {
	e := newEnv(t, envOpts{restartCooldown: 300 * time.Second})
	id := e.running("u1", "cd-box")
	e.mustRestart(userTok, id, user("u1", nil))
	e.mustComplete(e.mustClaim("w1", "restart"), "")

	base := e.snapshot(id)
	code, out, ra := e.restartRaw(userTok, id, user("u1", nil))
	secs := num(out["error"].(obj)["retry_after_seconds"])
	if code != 429 || errCode(out) != "restart_cooldown" || secs < 295 || secs > 300 || ra != strconv.Itoa(secs) {
		t.Fatalf("冷却時間のうち: %d %v Retry-After=%q", code, out, ra)
	}
	if got := e.snapshot(id); got != base {
		t.Fatalf("429 で変わった: %+v → %+v", base, got)
	}
	// 管理者には掛けない。管理者が積んだ restart からも、利用者の冷却時間を数え直す
	e.mustRestart(adminTok, id, admin("admin1", nil))
	e.mustComplete(e.mustClaim("w1", "restart"), "")
	e.clock.Advance(298 * time.Second)
	code, out, ra = e.restartRaw(userTok, id, user("u1", nil))
	if secs := num(out["error"].(obj)["retry_after_seconds"]); code != 429 || secs < 1 || secs > 2 || ra != strconv.Itoa(secs) {
		t.Fatalf("冷却時間の終わり際: %d %v Retry-After=%q", code, out, ra)
	}
	// 過ぎたら通る
	e.clock.Advance(3 * time.Second)
	e.mustRestart(userTok, id, user("u1", nil))
	e.mustComplete(e.mustClaim("w1", "restart"), "")

	// 0 なら制限しない
	e0 := newEnv(t, envOpts{})
	id0 := e0.running("u1", "cd-box")
	for range 3 {
		e0.mustRestart(userTok, id0, user("u1", nil))
		e0.mustComplete(e0.mustClaim("w1", "restart"), "")
	}
}

// 同時に何度押しても、受け付けるのは 1 つだけ（インスタンスの行ロックの中で判定とジョブの登録を行う）
func TestRestartConcurrent(t *testing.T) {
	for _, cooldown := range []time.Duration{300 * time.Second, 0} {
		e := newEnv(t, envOpts{restartCooldown: cooldown})
		id := e.running("u1", "cc-box")
		// 冷却時間があるときは、前の再起動の完了後に押す（2 回目以降は 429 か 409）
		if cooldown > 0 {
			e.mustRestart(userTok, id, user("u1", nil))
			e.mustComplete(e.mustClaim("w1", "restart"), "")
			e.clock.Advance(cooldown + time.Second)
		}
		const n = 10
		codes := make([]int, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				tok, b := userTok, user("u1", nil)
				if i%5 == 4 {
					tok, b = adminTok, admin("admin1", nil)
				}
				codes[i], _, _ = e.restartRaw(tok, id, b)
			})
		}
		wg.Wait()
		ok := 0
		for _, c := range codes {
			switch c {
			case 200:
				ok++
			case 409, 429:
			default:
				t.Errorf("想定外の状態コード: %v", codes)
			}
		}
		if ok != 1 {
			t.Fatalf("cooldown=%v: %d 件通った: %v", cooldown, ok, codes)
		}
		if e.claim("w1") == nil || e.claim("w1") != nil {
			t.Fatal("restart のジョブがちょうど 1 件でない")
		}
		want := 1
		if cooldown > 0 {
			want = 2
		}
		if n := countOf(e.eventTypes(id), "restart_requested"); n != want {
			t.Fatalf("restart_requested の履歴が %d 件", n)
		}
	}
}

// 失敗は reconfigure と同じ再試行の決まり。巻き戻しは無く、最後まで失敗したら failed。やり直しは restart で積み直す
func TestRestartFailAndRetry(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.running("u1", "rf-box")
	e.mustRestart(userTok, id, user("u1", nil))

	var jobID string
	waits := []time.Duration{30 * time.Second, 2 * time.Minute}
	for attempt := 1; attempt <= 3; attempt++ {
		j := e.mustClaim("w1", "restart")
		if num(j["attempts"]) != attempt || (jobID != "" && j["id"] != jobID) {
			t.Fatalf("attempt %d: %v", attempt, j)
		}
		jobID = j["id"].(string)
		// rolled_back を付けても、再起動には巻き戻しが無いので無視する（running には戻さない）
		e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "再起動に失敗 " + strconv.Itoa(attempt), "retryable": true, "rolled_back": true}))
		want := "updating"
		if attempt == 3 {
			want = "failed"
		}
		if st := e.status(id); st != want {
			t.Fatalf("attempt %d の後: %s, want %s", attempt, st, want)
		}
		if attempt < 3 {
			e.clock.Advance(waits[attempt-1] + time.Second)
		}
	}
	inst := e.instance(id)
	if inst["failed_job_type"] != "restart" || inst["last_error"] != "再起動に失敗 3" || inst["last_rollback_at"] != nil {
		t.Fatalf("最後の失敗の後: %v", inst)
	}
	if e.claim("w1") != nil {
		t.Fatal("failed のジョブが取れた")
	}
	// failed のあいだは、利用者の再起動も 409（管理者のやり直しを使う）
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/restart", user("u1", nil))

	// やり直し：同じ種類 restart で積み直して updating
	got := e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})["instance"].(obj)
	if got["status"] != "updating" || got["last_error"] != nil || got["failed_job_type"] != nil {
		t.Fatalf("やり直し: %v", got)
	}
	if ev := e.lastEvent(id); ev["type"] != "retried" || ev["detail"].(obj)["failed_job_type"] != "restart" || ev["detail"].(obj)["job_type"] != "restart" {
		t.Fatalf("やり直しの履歴: %v", ev)
	}
	j := e.mustClaim("w1", "restart")
	if j["id"] == jobID || num(j["attempts"]) != 1 {
		t.Fatalf("やり直しのジョブ: %v", j)
	}
	// retryable でない失敗はすぐ failed
	e.failJob(j, "w1", "致命的", false)
	if inst := e.instance(id); inst["status"] != "failed" || inst["failed_job_type"] != "restart" {
		t.Fatalf("retryable でない失敗: %v", inst)
	}
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	e.mustComplete(e.mustClaim("w1", "restart"), "")
	if inst := e.instance(id); inst["status"] != "running" || inst["last_error"] != nil {
		t.Fatalf("やり直しの成功: %v", inst)
	}
	// failed からの削除は今までどおり
	e.mustRestart(userTok, id, user("u1", nil))
	e.failJob(e.mustClaim("w1", "restart"), "w1", "x", false)
	if got := e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))["instance"].(obj); got["status"] != "deleting" {
		t.Fatalf("failed の削除: %v", got)
	}
}

// ロックの期限切れで取り直したときも、上限に達したら failed（failed_job_type は restart）
func TestRestartReclaimLimit(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.running("u1", "rl-box")
	e.mustRestart(userTok, id, user("u1", nil))
	for range 3 {
		e.mustClaim("w1", "restart")
		e.clock.Advance(3 * time.Minute)
	}
	if e.claim("w1") != nil {
		t.Fatal("上限に達したジョブが取れた")
	}
	if inst := e.instance(id); inst["status"] != "failed" || inst["failed_job_type"] != "restart" {
		t.Fatalf("取り直しの上限: %v", inst)
	}
}

// 有効期限と重なったとき：updating のあいだは期限切れの削除を待ち、running に戻ってから削除する
func TestRestartAndExpiry(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.running("u1", "ex-box")
	e.mustRestart(userTok, id, user("u1", nil))
	e.clock.Advance(61 * day)
	e.expire()
	if st := e.status(id); st != "updating" {
		t.Fatalf("再起動中に期限切れの処理が入った: %s", st)
	}
	e.mustComplete(e.mustClaim("w1", "restart"), "")
	e.expire()
	if inst := e.instance(id); inst["status"] != "deleting" || inst["delete_reason"] != "expired" {
		t.Fatalf("再起動の後の期限切れ: %v", inst)
	}
	e.mustClaim("w1", "destroy")
}

// active_job_type：終わっていないジョブ（queued か running）の種類。1 件の取得、一覧、操作の応答に入り、無ければ項目ごと省く
func TestActiveJobType(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	// 一覧の中のその行の active_job_type（項目が無ければ "-"）
	listed := func(id string) any {
		t.Helper()
		for _, it := range e.must(200, "GET", "/v1/instances?owner_id=u1&per_page=200", nil)["items"].([]any) {
			if it.(obj)["id"] == id {
				if v, ok := it.(obj)["active_job_type"]; ok {
					return v
				}
				return "-"
			}
		}
		t.Fatalf("一覧に %s がない", id)
		return nil
	}
	// 1 件の取得と一覧の両方で want（"-" は項目が無い）であることを確かめる
	check := func(id string, want any) {
		t.Helper()
		got, ok := e.instance(id)["active_job_type"]
		if !ok {
			got = "-"
		}
		if got != want || listed(id) != want {
			t.Fatalf("active_job_type: 取得 %v、一覧 %v、want %v", got, listed(id), want)
		}
	}

	id := e.create("u1", "aj-box")["id"].(string)
	other := e.running("u1", "aj-other") // 一覧のほかの行（ジョブなし）と混ざっても取り違えない
	check(id, "-")
	if v, ok := e.approve(id)["active_job_type"]; !ok || v != "provision" {
		t.Fatalf("承認の応答: %v", v)
	}
	check(id, "provision")
	j := e.mustClaim("w1", "provision") // running のあいだも出る
	check(id, "provision")
	e.mustComplete(j, "1.0.0")
	check(id, "-")

	// 再起動：応答、取得、一覧で restart。queued でも running でも、再試行の待ち（queued に戻った）あいだも出る
	if inst := e.mustRestart(userTok, id, user("u1", nil)); inst["active_job_type"] != "restart" {
		t.Fatalf("再起動の応答: %v", inst)
	}
	check(id, "restart")
	check(other, "-")
	j = e.mustClaim("w1", "restart")
	check(id, "restart")
	e.failJob(j, "w1", "一時的", true)
	check(id, "restart")
	e.clock.Advance(31 * time.Second)
	e.mustComplete(e.mustClaim("w1", "restart"), "")
	check(id, "-")
	if e.status(id) != "running" {
		t.Fatal("running に戻らない")
	}

	// 設定の変更（reconfigure）
	e.putSettings(id, "u1", changedSettings())
	check(id, "reconfigure")
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	// 接続を直す（設定を変えない reconfigure）も reconfigure
	e.must(200, "POST", "/v1/instances/"+id+"/reconfigure", user("u1", nil))
	check(id, "reconfigure")
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	check(id, "-")

	// 失敗して failed になったら消える（終わったジョブは数えない）。やり直しで restart がまた出る
	e.mustRestart(adminTok, id, admin("admin1", nil))
	e.failJob(e.mustClaim("w1", "restart"), "w1", "致命的", false)
	check(id, "-")
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	check(id, "restart")
	e.mustComplete(e.mustClaim("w1", "restart"), "")

	// 削除（destroy）。消し終わったら消える
	e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))
	check(id, "destroy")
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	if inst := e.instance(id); inst["status"] != "deleted" {
		t.Fatalf("削除後: %v", inst)
	} else if _, ok := inst["active_job_type"]; ok {
		t.Fatalf("削除後に active_job_type が残る: %v", inst)
	}
}
