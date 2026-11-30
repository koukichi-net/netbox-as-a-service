//go:build integration

package integration

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 申請 → 承認 → claim → complete → 設定の変更 → 削除 の一連
func TestLifecycle(t *testing.T) {
	e := newEnv(t, envOpts{})

	inst := e.create("u1", "  My-Box ")
	id := inst["id"].(string)
	if inst["status"] != "pending" || inst["headscale_id"] != "my-box" || inst["owner_email"] != "u1@example.test" {
		t.Fatalf("申請の結果が違う: %v", inst)
	}
	if inst["fqdn"] != "my-box.haas.example.test" || inst["url"] != "http://my-box.haas.example.test:8080" {
		t.Fatalf("fqdn/url が違う: %v %v", inst["fqdn"], inst["url"])
	}
	if _, err := time.Parse(time.RFC3339, inst["created_at"].(string)); err != nil || !strings.HasSuffix(inst["created_at"].(string), "Z") {
		t.Fatalf("created_at が RFC 3339（UTC）でない: %v", inst["created_at"])
	}
	// instance の項目は haas-design.md 5.1 のとおり（NetBox の項目や内部の列を出さない）
	wantKeys := []string{"id", "headscale_id", "fqdn", "url", "owner_id", "owner_email", "owner_name", "status", "note", "reject_reason",
		"headscale_version", "headscale_image", "last_error", "approved_by", "created_at", "updated_at", "deleted_at", "failed_job_type",
		"queue_position", "expires_at", "extendable", "extendable_from", "ttl_days", "extend_days", "extend_window_days", "delete_reason",
		"last_rollback_at"}
	var gotKeys []string
	for k := range inst {
		gotKeys = append(gotKeys, k)
	}
	sort.Strings(gotKeys)
	sort.Strings(wantKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("instance の項目が違う\n got %v\nwant %v", gotKeys, wantKeys)
	}

	// 申請のメール（利用者と管理者）。テンプレートは haas_ で始まる
	waitFor(t, "申請のメール 2 通", func() bool { return len(e.notifier.messages()) == 2 }, nil)
	rr := e.notifier.byTemplate("haas_request_received")
	if len(rr) != 1 || rr[0].To != "u1@example.test" || rr[0].IdempotencyKey != "haas-tenant:"+id+":haas_request_received" ||
		rr[0].Data["fqdn"] != "my-box.haas.example.test" || rr[0].Data["headscale_id"] != "my-box" || rr[0].Data["name"] != "利用者 u1" {
		t.Fatalf("haas_request_received が違う: %+v", rr)
	}
	if _, ok := rr[0].Data["netbox_id"]; ok {
		t.Fatal("netbox_id を送っている")
	}
	an := e.notifier.byTemplate("haas_admin_new_request")
	if len(an) != 1 || an[0].To != "ops@example.test" || an[0].Data["requester_email"] != "u1@example.test" ||
		an[0].Data["admin_url"] != "https://admin.example.test:8443/haas/instances/"+id || an[0].Data["headscale_id"] != "my-box" {
		t.Fatalf("haas_admin_new_request が違う: %+v", an)
	}

	// 空き状況
	av := e.must(200, "GET", "/v1/headscale-ids/MY-BOX/availability", nil)
	if av["available"] != false || av["reason"] != "taken" {
		t.Fatalf("availability: %v", av)
	}

	// 承認前はジョブがない
	if j := e.claim("w1"); j != nil {
		t.Fatalf("承認前にジョブが取れた: %v", j)
	}
	got := e.approve(id)
	if got["status"] != "approved" || got["approved_by"] != "admin1" {
		t.Fatalf("approve: %v", got)
	}

	j := e.mustClaim("w1", "provision")
	ji := j["instance"].(obj)
	if num(j["attempts"]) != 1 || ji["status"] != "provisioning" || ji["headscale_id"] != "my-box" || ji["fqdn"] != "my-box.haas.example.test" {
		t.Fatalf("claim の結果が違う: %v", j)
	}
	// ジョブの instance には user_config（Headscale のキーの形）が入る。既定の設定なら OIDC は書かない
	if dig(ji, "user_config", "dns", "base_domain") != "my-box.tailnet.internal" || dig(ji, "user_config", "dns", "magic_dns") != true ||
		dig(ji, "user_config", "node", "ephemeral", "inactivity_timeout") != "30m" || dig(ji, "user_config", "prefixes", "allocation") != "sequential" ||
		dig(ji, "user_config", "taildrop", "enabled") != true || dig(ji, "user_config", "oidc") != nil {
		t.Fatalf("user_config が違う: %v", ji["user_config"])
	}
	if lease, _ := j["lease_id"].(string); len(lease) != 32 {
		t.Fatalf("lease_id が違う: %v", j)
	}
	if ji["headscale_image"] != nil {
		t.Fatalf("構築前の headscale_image: %v", ji)
	}
	if e.claim("w2") != nil {
		t.Fatal("取られたジョブを別のワーカーが取れた")
	}
	e.must(204, "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	e.expectErr(409, "job_not_owned", "POST", jobPath(j, "heartbeat"), obj{"worker_id": "w1", "lease_id": "0123456789abcdef0123456789abcdef"})
	e.expectErr(422, "validation_failed", "POST", jobPath(j, "heartbeat"), obj{"worker_id": "w1"})
	e.expectErr(404, "not_found", "POST", "/v1/jobs/nope/heartbeat", report(j, "w1", nil))
	if code, out := e.call("POST", jobPath(j, "complete"), obj{"worker_id": "w1", "lease_id": "x", "result": obj{}}); code != 409 || errCode(out) != "job_not_owned" {
		t.Fatalf("lease_id の違う complete: %d %v", code, out)
	}
	apiKey := "hskey-api-PrEfIx_12345-" + strings.Repeat("k", 64)
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"headscale_version": "0.29.8",
		"headscale_image": "ghcr.io/juanfont/headscale:0.29.8@sha256:f549a444481d", "api_key": apiKey}}))
	// 送り直しは成功扱い
	if code, _ := e.complete(j, "w1", "0.29.8"); code != 204 {
		t.Fatalf("complete の送り直し: %d", code)
	}
	e.expectErr(409, "invalid_state", "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	inst = e.instance(id)
	if inst["status"] != "running" || inst["headscale_version"] != "0.29.8" || inst["last_error"] != nil ||
		inst["headscale_image"] != "ghcr.io/juanfont/headscale:0.29.8@sha256:f549a444481d" {
		t.Fatalf("complete 後: %v", inst)
	}
	for _, k := range []string{"previous_settings", "settings", "api_key", "api_key_prefix", "last_failed_job_id"} {
		if _, ok := inst[k]; ok {
			t.Errorf("instance に %s を出している", k)
		}
	}
	// API キーは暗号化して保存し、接頭辞も控える
	var enc []byte
	var prefix string
	if err := e.db.QueryRow("SELECT api_key_enc, api_key_prefix FROM instances WHERE id = ?", id).Scan(&enc, &prefix); err != nil {
		t.Fatal(err)
	}
	if prefix != "PrEfIx_12345" || len(enc) == 0 || strings.Contains(string(enc), "kkkkkkkk") {
		t.Fatalf("API キーの保存: prefix=%q enc=%d", prefix, len(enc))
	}

	// 設定の変更
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{"dns": obj{"base_domain": "haas.example.test"}}}))
	out := e.putSettings(id, "u1", obj{"taildrop": obj{"enabled": false}})
	got = out["instance"].(obj)
	if got["status"] != "updating" || dig(out, "settings", "taildrop", "enabled") != false {
		t.Fatalf("設定の変更: %v", out)
	}
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{}}))
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "taildrop", "enabled") != false {
		t.Fatalf("reconfigure のジョブに新しい設定がない: %v", j)
	}
	e.mustComplete(j, "0.29.8")
	// headscale_image を送らなければ、記録した値はそのまま。API キーも残る
	if inst = e.instance(id); inst["status"] != "running" || inst["headscale_image"] != "ghcr.io/juanfont/headscale:0.29.8@sha256:f549a444481d" {
		t.Fatalf("reconfigure 後: %v", inst)
	}
	var prevNull bool
	if err := e.db.QueryRow("SELECT previous_settings IS NULL AND api_key_enc IS NOT NULL FROM instances WHERE id = ?", id).Scan(&prevNull); err != nil || !prevNull {
		t.Fatalf("reconfigure の成功で previous_settings が消えない、または API キーが消えた: %v %v", prevNull, err)
	}

	// 削除（本文なし・クエリ文字列でも受け付ける）
	got = e.must(200, "DELETE", "/v1/instances/"+id+"?actor_id=u1&actor_role=user", nil)["instance"].(obj)
	if got["status"] != "deleting" {
		t.Fatalf("削除: %v", got)
	}
	j = e.mustClaim("w1", "destroy")
	e.mustComplete(j, "")
	inst = e.instance(id)
	if inst["status"] != "deleted" || inst["deleted_at"] == nil || inst["headscale_version"] != "0.29.8" {
		t.Fatalf("destroy 後: %v", inst)
	}
	// 消したテナントの API キーは DB からも消える
	var keyGone bool
	if err := e.db.QueryRow("SELECT api_key_enc IS NULL FROM instances WHERE id = ?", id).Scan(&keyGone); err != nil || !keyGone {
		t.Fatalf("destroy の後も API キーが残っている: %v", err)
	}
	waitFor(t, "haas_instance_deleted", func() bool { return len(e.notifier.byTemplate("haas_instance_deleted")) == 1 }, nil)
	m := e.notifier.byTemplate("haas_instance_deleted")[0]
	if m.To != "u1@example.test" || m.IdempotencyKey != "haas-tenant:"+id+":haas_instance_deleted" || m.Data["headscale_id"] != "my-box" {
		t.Fatalf("haas_instance_deleted が違う: %+v", m)
	}
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))

	wantEvents := []string{"requested", "approved", "job_started", "job_succeeded", "settings_changed",
		"job_started", "job_succeeded", "delete_requested", "job_started", "job_succeeded", "deleted"}
	if got := e.eventTypes(id); !reflect.DeepEqual(got, wantEvents) {
		t.Fatalf("履歴が違う:\n got %v\nwant %v", got, wantEvents)
	}
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	if ev[1].(obj)["actor_id"] != "admin1" || ev[1].(obj)["actor_role"] != "admin" || ev[2].(obj)["actor_role"] != "system" ||
		ev[4].(obj)["actor_role"] != "user" {
		t.Fatalf("履歴の操作者が違う: %v", ev)
	}
	if d := ev[3].(obj)["detail"].(obj); d["api_key_stored"] != true || d["api_key_prefix"] != "PrEfIx_12345" {
		t.Fatalf("構築の完了の履歴: %v", d)
	}
	if d := ev[4].(obj)["detail"].(obj); !reflect.DeepEqual(d["changed"], []any{"taildrop"}) || d["client_secret_changed"] != false {
		t.Fatalf("settings_changed の履歴: %v", d)
	}
	e.noSecrets(apiKey)

	// 削除後は同じ headscale_id を使える
	av = e.must(200, "GET", "/v1/headscale-ids/my-box/availability", nil)
	if av["available"] != true || av["reason"] != nil {
		t.Fatalf("削除後の availability: %v", av)
	}
	again := e.create("u1", "my-box")
	if again["id"] == id {
		t.Fatal("同じ ID になった")
	}
	// 既定の一覧には deleted を含めない。status=deleted で取れる
	list := e.must(200, "GET", "/v1/instances?owner_id=u1", nil)
	if num(list["total"]) != 1 {
		t.Fatalf("一覧: %v", list)
	}
	list = e.must(200, "GET", "/v1/instances?owner_id=u1&status=deleted", nil)
	if num(list["total"]) != 1 || list["items"].([]any)[0].(obj)["id"] != id {
		t.Fatalf("deleted の一覧: %v", list)
	}
}

func TestReject(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "rej-box")["id"].(string)
	got := e.must(200, "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1", "reason": "用途が不明です"})["instance"].(obj)
	if got["status"] != "rejected" || got["reject_reason"] != "用途が不明です" {
		t.Fatalf("reject: %v", got)
	}
	waitFor(t, "haas_request_rejected", func() bool { return len(e.notifier.byTemplate("haas_request_rejected")) == 1 }, nil)
	m := e.notifier.byTemplate("haas_request_rejected")[0]
	if m.To != "u1@example.test" || m.Data["reason"] != "用途が不明です" || m.IdempotencyKey != "haas-tenant:"+id+":haas_request_rejected" {
		t.Fatalf("request_rejected: %+v", m)
	}
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/approve", obj{"actor_id": "admin1"})
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})

	// 却下されても、削除するまで headscale_id は空かない（削除済みでないため）
	e.expectErr(409, "headscale_id_taken", "POST", "/v1/instances", obj{"owner_id": "u2", "owner_email": "u2@example.test", "headscale_id": "rej-box"})

	// rejected の削除はその場で deleted
	got = e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))["instance"].(obj)
	if got["status"] != "deleted" {
		t.Fatalf("rejected の削除: %v", got)
	}
	if e.claim("w1") != nil {
		t.Fatal("rejected の削除でジョブが積まれた")
	}
	if got := e.eventTypes(id); !reflect.DeepEqual(got, []string{"requested", "rejected", "deleted"}) {
		t.Fatalf("履歴: %v", got)
	}
	// pending の削除もその場で deleted
	id2 := e.create("u2", "rej-box")["id"].(string)
	if got := e.must(200, "DELETE", "/v1/instances/"+id2, user("u2", nil))["instance"].(obj); got["status"] != "deleted" {
		t.Fatalf("pending の削除: %v", got)
	}
	// destroy を経ない削除ではメールを送らない
	time.Sleep(300 * time.Millisecond)
	if n := len(e.notifier.byTemplate("haas_instance_deleted")); n != 0 {
		t.Fatalf("instance_deleted が送られた: %d", n)
	}
}

func TestFailAndRetry(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "fail-box")["id"].(string)
	e.approve(id)

	// retryable な失敗は 3 回目まで queued に戻る（attempts が 3 未満のとき）。戻ったジョブは間隔を空けてから取れる
	var jobID string
	var lastJob obj
	waits := []time.Duration{30 * time.Second, 2 * time.Minute}
	for attempt := 1; attempt <= 3; attempt++ {
		j := e.mustClaim("w1", "provision")
		lastJob = j
		if num(j["attempts"]) != attempt {
			t.Fatalf("attempts = %v, want %d", j["attempts"], attempt)
		}
		if jobID != "" && j["id"] != jobID {
			t.Fatal("再試行で別のジョブになった")
		}
		jobID = j["id"].(string)
		if code, _ := e.failJob(j, "w1", fmt.Sprintf("一時的な失敗 %d", attempt), true); code != 204 {
			t.Fatalf("fail: %d", code)
		}
		want := "provisioning"
		if attempt == 3 {
			want = "failed"
		}
		if st := e.status(id); st != want {
			t.Fatalf("attempt %d の後: %s, want %s", attempt, st, want)
		}
		if attempt < 3 {
			// run_after までは取れない
			e.clock.Advance(waits[attempt-1] - 2*time.Second)
			if e.claim("w1") != nil {
				t.Fatalf("attempt %d の後、間隔を空けずに取れた", attempt)
			}
			e.clock.Advance(3 * time.Second)
		}
	}
	if e.claim("w1") != nil {
		t.Fatal("failed のジョブが取れた")
	}
	inst := e.instance(id)
	if inst["last_error"] != "一時的な失敗 3" {
		t.Fatalf("last_error: %v", inst["last_error"])
	}
	// 終わったジョブへの報告は、同じ lease でも 409 invalid_state、違う lease なら 409 job_not_owned
	e.expectErr(409, "invalid_state", "POST", jobPath(lastJob, "fail"), report(lastJob, "w1", obj{"error": "x"}))
	e.expectErr(409, "job_not_owned", "POST", "/v1/jobs/"+jobID+"/fail", obj{"worker_id": "w1", "lease_id": "x", "error": "x"})
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{}}))

	// 再試行：provisioning に戻り、新しいジョブを積む
	got := e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})["instance"].(obj)
	if got["status"] != "provisioning" || got["last_error"] != nil {
		t.Fatalf("retry: %v", got)
	}
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, admin("admin1", nil))
	j := e.mustClaim("w1", "provision")
	if j["id"] == jobID || num(j["attempts"]) != 1 {
		t.Fatalf("retry 後のジョブ: %v", j)
	}
	e.mustComplete(j, "4.2.0")
	if st := e.status(id); st != "running" {
		t.Fatalf("retry 後の完了: %s", st)
	}

	// reconfigure の失敗（retryable でない、巻き戻しなし）→ failed → retry で updating に戻る
	e.must(200, "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()}))
	j = e.mustClaim("w1", "reconfigure")
	if code, _ := e.failJob(j, "w1", "設定の誤り", false); code != 204 {
		t.Fatal("fail")
	}
	if inst := e.instance(id); inst["status"] != "failed" || inst["last_error"] != "設定の誤り" {
		t.Fatalf("reconfigure 失敗後: %v", inst)
	}
	// その後に provision の失敗した古いジョブがあっても、戻り先は最後に失敗したジョブ（reconfigure）で決まる
	if got := e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})["instance"].(obj); got["status"] != "updating" {
		t.Fatalf("reconfigure の retry: %v", got)
	}
	j = e.mustClaim("w1", "reconfigure")
	e.mustComplete(j, "")
	if st := e.status(id); st != "running" {
		t.Fatalf("reconfigure の retry 後: %s", st)
	}

	// destroy の失敗 → failed → retry で destroy を積み直して deleting
	e.must(200, "DELETE", "/v1/instances/"+id, user("u1", nil))
	j = e.mustClaim("w1", "destroy")
	e.failJob(j, "w1", "down に失敗", false)
	if st := e.status(id); st != "failed" {
		t.Fatalf("destroy 失敗後: %s", st)
	}
	if got := e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1", "actor_role": "admin"})["instance"].(obj); got["status"] != "deleting" {
		t.Fatalf("destroy の retry: %v", got)
	}
	j = e.mustClaim("w1", "destroy")
	e.mustComplete(j, "")
	if st := e.status(id); st != "deleted" {
		t.Fatalf("destroy の retry 後: %s", st)
	}

	// failed からの削除は deleting にして destroy を積む
	id2 := e.create("u1", "fail-box2")["id"].(string)
	e.approve(id2)
	j = e.mustClaim("w1", "provision")
	e.failJob(j, "w1", "致命的", false)
	if got := e.must(200, "DELETE", "/v1/instances/"+id2, admin("admin1", nil))["instance"].(obj); got["status"] != "deleting" {
		t.Fatalf("failed の削除: %v", got)
	}
	e.mustClaim("w1", "destroy")

	types := e.eventTypes(id)
	if n := countOf(types, "job_failed"); n != 5 {
		t.Fatalf("job_failed の数 %d: %v", n, types)
	}
	if n := countOf(types, "retried"); n != 3 {
		t.Fatalf("retried の数 %d: %v", n, types)
	}
}

// reconfigure が失敗して provisioner が元の構成に戻せたら、settings とクライアントシークレットを戻して running にする
func TestReconfigureRolledBack(t *testing.T) {
	e := newEnv(t, envOpts{})
	secretA := "secret-A-" + strings.Repeat("a", 20)
	secretB := "secret-B-" + strings.Repeat("b", 20)
	oidcOn := func(issuer string, secret string) obj {
		o := obj{"enabled": true, "issuer": issuer, "client_id": "headscale"}
		if secret != "" {
			o["client_secret"] = secret
		}
		return obj{"oidc": o, "dns": obj{"magic_dns": true}}
	}
	id := e.createWith("u1", "rb-box", oidcOn("https://a.example.com", secretA))["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secretA || dig(j, "instance", "user_config", "oidc", "issuer") != "https://a.example.com" {
		t.Fatalf("provision の user_config にシークレットが入らない: %v", dig(j, "instance", "user_config", "oidc"))
	}
	e.mustComplete(j, "0.29.8")

	// 発行元とシークレットを変える → 巻き戻し
	e.putSettings(id, "u1", oidcOn("https://b.example.com", secretB))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secretB {
		t.Fatalf("reconfigure の user_config に新しいシークレットがない")
	}
	// retryable が真でも、巻き戻したなら再試行しない
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "OIDC の発行元に届きません", "retryable": true, "rolled_back": true}))
	inst := e.instance(id)
	if inst["status"] != "running" || inst["last_error"] != "OIDC の発行元に届きません" {
		t.Fatalf("巻き戻し後: %v", inst)
	}
	if st := e.getSettings(id); dig(st, "oidc", "issuer") != "https://a.example.com" || dig(st, "oidc", "client_secret_set") != true {
		t.Fatalf("巻き戻した settings: %v", st)
	}
	if inst["last_rollback_at"] == nil || !near(parseTS(t, inst["last_rollback_at"]), e.clock.Now()) {
		t.Fatalf("last_rollback_at が付かない: %v", inst)
	}
	e.clock.Advance(10 * time.Minute)
	if e.claim("w1") != nil {
		t.Fatal("巻き戻したジョブが再試行された")
	}
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	last := ev[len(ev)-1].(obj)
	d := last["detail"].(obj)
	if last["type"] != "reconfigure_rolled_back" || d["from"] != "updating" || d["to"] != "running" ||
		!reflect.DeepEqual(d["restored_sections"], []any{"oidc"}) || d["rolled_back"] != true {
		t.Fatalf("巻き戻しの履歴: %v", last)
	}
	// 失敗したジョブは再試行の対象にならない（running なので retry は 409）
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})

	// シークレットも前の値に戻っている：シークレットを省いた次の変更のジョブで確かめる
	e.putSettings(id, "u1", oidcOn("https://c.example.com", ""))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secretA || dig(j, "instance", "user_config", "oidc", "issuer") != "https://c.example.com" {
		t.Fatalf("巻き戻しでシークレットが戻らない、または省いたシークレットを残さない: %v", dig(j, "instance", "user_config", "oidc", "issuer"))
	}
	e.mustComplete(j, "")
	if inst := e.instance(id); inst["status"] != "running" || inst["last_error"] != nil || inst["last_rollback_at"] != nil {
		t.Fatalf("次の変更: %v", inst)
	}

	// 巻き戻しにも失敗した（rolled_back なし）ときは failed。retry で同じ設定をやり直し、
	// そのやり直しが巻き戻されたら、最初の変更前の設定とシークレットに戻る
	e.putSettings(id, "u1", oidcOn("https://d.example.com", secretB))
	j = e.mustClaim("w1", "reconfigure")
	e.failJob(j, "w1", "戻せない", false)
	if inst := e.instance(id); inst["status"] != "failed" || inst["failed_job_type"] != "reconfigure" {
		t.Fatalf("巻き戻しの失敗: %v", inst)
	}
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secretB {
		t.Fatal("retry のジョブに変更後のシークレットがない")
	}
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "また失敗", "rolled_back": true}))
	if st := e.getSettings(id); e.status(id) != "running" || dig(st, "oidc", "issuer") != "https://c.example.com" {
		t.Fatalf("retry 後の巻き戻し: %v", st)
	}
	e.putSettings(id, "u1", obj{"taildrop": obj{"enabled": false}}) // OIDC を外す（シークレットは残す）
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc") != nil {
		t.Fatal("OIDC を外したのに user_config に oidc がある")
	}
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "x", "rolled_back": true}))
	e.putSettings(id, "u1", oidcOn("https://e.example.com", ""))
	j = e.mustClaim("w1", "reconfigure")
	if dig(j, "instance", "user_config", "oidc", "client_secret") != secretA {
		t.Fatal("二度の巻き戻しのあと、シークレットが最初の値でない")
	}
	e.mustComplete(j, "")

	// provision の fail に rolled_back が付いていても無視する
	id2 := e.create("u1", "rb-box2")["id"].(string)
	e.approve(id2)
	j = e.mustClaim("w1", "provision")
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "x", "rolled_back": true}))
	if st := e.status(id2); st != "failed" {
		t.Fatalf("provision の rolled_back: %s", st)
	}
	e.noSecrets(secretA, secretB)
}

func countOf(xs []string, x string) int {
	n := 0
	for _, v := range xs {
		if v == x {
			n++
		}
	}
	return n
}

func TestLockExpiry(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "lock-box")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	jobID := j["id"].(string)

	// heartbeat で延ばしていれば、2 分を過ぎても取られない
	e.clock.Advance(90 * time.Second)
	e.must(204, "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	e.clock.Advance(90 * time.Second)
	if e.claim("w2") != nil {
		t.Fatal("heartbeat 中のジョブが取られた")
	}

	// 期限切れで別のワーカーが取り直す
	e.clock.Advance(31 * time.Second)
	j2 := e.mustClaim("w2", "provision")
	if j2["id"] != jobID || num(j2["attempts"]) != 2 || j2["instance"].(obj)["status"] != "provisioning" || j2["lease_id"] == j["lease_id"] {
		t.Fatalf("再 claim: %v", j2)
	}
	if e.claim("w3") != nil {
		t.Fatal("再 claim 直後に三人目が取れた")
	}
	// 元のワーカーはもう操作できない
	e.expectErr(409, "job_not_owned", "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	if code, out := e.complete(j, "w1", "4.2.0"); code != 409 || errCode(out) != "job_not_owned" {
		t.Fatalf("元のワーカーの complete: %d %v", code, out)
	}
	if code, _ := e.failJob(j, "w1", "x", true); code != 409 {
		t.Fatal("元のワーカーの fail が通った")
	}
	e.expectErr(409, "job_not_owned", "POST", jobPath(j, "release"), report(j, "w1", nil))
	e.mustComplete(j2, "4.2.0")
	if st := e.status(id); st != "running" {
		t.Fatalf("完了後: %s", st)
	}
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	found := false
	for _, x := range ev {
		d, _ := x.(obj)["detail"].(obj)
		if x.(obj)["type"] == "job_started" && d["reclaimed_from"] == "w1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("再 claim の履歴がない: %v", ev)
	}
}

// 同じ worker_id で取り直しても、前の lease_id は使えない（provisioner は同じ WORKER_ID で複数のジョブを動かす）
func TestSameWorkerReclaim(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "same-box")["id"].(string)
	e.approve(id)
	old := e.mustClaim("w1", "provision")
	e.clock.Advance(3 * time.Minute)
	cur := e.mustClaim("w1", "provision")
	if cur["id"] != old["id"] || cur["lease_id"] == old["lease_id"] {
		t.Fatalf("取り直し: %v / %v", old, cur)
	}
	for _, op := range []string{"heartbeat", "complete", "fail", "release"} {
		e.expectErr(409, "job_not_owned", "POST", jobPath(old, op), report(old, "w1", obj{"error": "x", "retryable": true}))
	}
	if st := e.status(id); st != "provisioning" {
		t.Fatalf("古い lease の報告で状態が変わった: %s", st)
	}
	e.must(204, "POST", jobPath(cur, "heartbeat"), report(cur, "w1", nil))
	e.mustComplete(cur, "4.2.0")
	// 古い lease の complete の送り直しも通らない
	if code, out := e.complete(old, "w1", "4.2.0"); code != 409 || errCode(out) != "job_not_owned" {
		t.Fatalf("古い lease の complete: %d %v", code, out)
	}
}

// ロックの期限切れの取り直しにも試行回数の上限を掛ける
func TestReclaimLimit(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	id := e.create("u1", "stuck-box")["id"].(string)
	e.approve(id)
	other := e.create("u1", "next-box")["id"].(string)
	for attempt := 1; attempt <= 3; attempt++ {
		j := e.mustClaim("w1", "provision")
		if j["instance"].(obj)["id"] != id || num(j["attempts"]) != attempt {
			t.Fatalf("attempt %d: %v", attempt, j)
		}
		e.clock.Advance(3 * time.Minute)
	}
	// 4 回目の取り直しでは上限に達しているので failed にし、次のジョブを返す
	e.approve(other)
	j := e.mustClaim("w1", "provision")
	if j["instance"].(obj)["id"] != other {
		t.Fatalf("次のジョブが返らない: %v", j)
	}
	inst := e.instance(id)
	if inst["status"] != "failed" || !strings.Contains(fmt.Sprint(inst["last_error"]), "上限") {
		t.Fatalf("上限に達したインスタンス: %v", inst)
	}
	// 再試行の戻り先は、上限で失敗したジョブ（provision）
	if got := e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})["instance"].(obj); got["status"] != "provisioning" {
		t.Fatalf("retry: %v", got)
	}
}

// 正常停止のワーカーはジョブを返す。attempts は 1 戻り、すぐに取り直せる
func TestRelease(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "rel-box")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	e.expectErr(422, "validation_failed", "POST", jobPath(j, "release"), obj{"worker_id": "w1"})
	e.must(204, "POST", jobPath(j, "release"), report(j, "w1", nil))
	if st := e.status(id); st != "provisioning" {
		t.Fatalf("release 後の状態: %s", st)
	}
	e.expectErr(409, "job_not_owned", "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	j2 := e.mustClaim("w2", "provision")
	if j2["id"] != j["id"] || num(j2["attempts"]) != 1 {
		t.Fatalf("release 後の claim: %v", j2)
	}
	e.mustComplete(j2, "4.2.0")
	// 終わったジョブは返せない
	e.expectErr(409, "invalid_state", "POST", jobPath(j2, "release"), report(j2, "w1", nil))
	if !slicesContains(e.eventTypes(id), "job_released") {
		t.Fatal("job_released の履歴がない")
	}
}

func slicesContains(xs []string, x string) bool { return countOf(xs, x) > 0 }

func TestConcurrentClaim(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 100})
	const jobs = 8
	for i := range jobs {
		id := e.create(fmt.Sprintf("u%d", i), fmt.Sprintf("cc-box-%d", i))["id"].(string)
		e.approve(id)
	}
	var mu sync.Mutex
	claimed := map[string]string{}
	dup := 0
	var wg sync.WaitGroup
	for w := range 16 {
		wg.Go(func() {
			worker := fmt.Sprintf("w%d", w)
			for {
				code, out := e.call("POST", "/v1/jobs/claim", obj{"worker_id": worker})
				if code == 204 {
					return
				}
				if code != 200 {
					t.Errorf("claim: %d %v", code, out)
					return
				}
				id := out["job"].(obj)["id"].(string)
				mu.Lock()
				if _, ok := claimed[id]; ok {
					dup++
				}
				claimed[id] = worker
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if dup != 0 || len(claimed) != jobs {
		t.Fatalf("二重に取られた %d 件、取れた %d 件（want %d）", dup, len(claimed), jobs)
	}
	stats := e.must(200, "GET", "/v1/stats", nil)["by_status"].(obj)
	if num(stats["provisioning"]) != jobs || num(stats["approved"]) != 0 {
		t.Fatalf("stats: %v", stats)
	}
}

func TestConcurrentSameHeadscaleID(t *testing.T) {
	e := newEnv(t, envOpts{})
	const n = 12
	codes := make([]int, n)
	errs := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i], _ = e.call("POST", "/v1/instances", obj{
				"owner_id": fmt.Sprintf("u%d", i), "owner_email": fmt.Sprintf("u%d@example.test", i), "headscale_id": "race-box",
			})
			if codes[i] != 201 {
				_, out := e.call("GET", "/v1/headscale-ids/race-box/availability", nil)
				errs[i] = fmt.Sprint(out["reason"])
			}
		})
	}
	wg.Wait()
	created := 0
	for i, c := range codes {
		switch c {
		case 201:
			created++
		case 409:
			if errs[i] != "taken" {
				t.Errorf("409 の後の availability: %s", errs[i])
			}
		default:
			t.Errorf("想定外の状態コード %d", c)
		}
	}
	if created != 1 {
		t.Fatalf("同時申請で %d 件作られた", created)
	}
	// 失敗した側のエラーコードも確かめる
	e.expectErr(409, "headscale_id_taken", "POST", "/v1/instances", obj{"owner_id": "ux", "owner_email": "ux@example.test", "headscale_id": "RACE-BOX"})
}

func TestQuota(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 3})
	ids := []string{}
	for i := range 3 {
		ids = append(ids, e.create("u1", fmt.Sprintf("q-box-%d", i))["id"].(string))
	}
	e.expectErr(409, "quota_exceeded", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "headscale_id": "q-box-x"})
	// 別の利用者は数えない
	e.create("u2", "q-box-u2")

	// rejected と deleted は数えない
	e.must(200, "POST", "/v1/instances/"+ids[0]+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.create("u1", "q-box-3")
	e.expectErr(409, "quota_exceeded", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "headscale_id": "q-box-y"})
	e.must(200, "DELETE", "/v1/instances/"+ids[1], user("u1", nil))
	e.create("u1", "q-box-4")

	// 同じ利用者の同時申請でも上限を超えない
	const n = 10
	codes := make([]int, n)
	outs := make([]obj, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i], outs[i] = e.call("POST", "/v1/instances", obj{
				"owner_id": "u9", "owner_email": "u9@example.test", "headscale_id": fmt.Sprintf("qc-box-%d", i),
			})
		})
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if c == 201 {
			ok++
		} else if c != 409 || errCode(outs[i]) != "quota_exceeded" {
			t.Errorf("想定外: %d %v", c, outs[i])
		}
	}
	if ok != 3 {
		t.Fatalf("同時申請で %d 件作られた（上限 3）", ok)
	}
}

func TestConcurrentApprove(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "dbl-box")["id"].(string)
	const n = 10
	codes := make([]int, n)
	outs := make([]obj, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i], outs[i] = e.call("POST", "/v1/instances/"+id+"/approve", obj{"actor_id": fmt.Sprintf("admin%d", i)})
		})
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if c == 200 {
			ok++
		} else if c != 409 || errCode(outs[i]) != "invalid_state" {
			t.Errorf("想定外: %d %v", c, outs[i])
		}
	}
	if ok != 1 {
		t.Fatalf("承認が %d 回通った", ok)
	}
	e.mustClaim("w1", "provision")
	if e.claim("w1") != nil {
		t.Fatal("ジョブが二重に積まれた")
	}
	if n := countOf(e.eventTypes(id), "approved"); n != 1 {
		t.Fatalf("approved の履歴が %d 件", n)
	}
}

// 削除と承認・削除の二重押しが同時に来ても、状態の食い違いが起きない
func TestConcurrentDelete(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "del-box")["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	e.mustComplete(j, "4.2.0")
	const n = 8
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			if i%2 == 0 {
				codes[i], _ = e.call("DELETE", "/v1/instances/"+id, user("u1", nil))
			} else {
				codes[i], _ = e.call("PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()}))
			}
		})
	}
	wg.Wait()
	if c := countOf(intsToStrings(codes), "200"); c != 1 {
		t.Fatalf("同時の削除・変更で %d 件通った: %v", c, codes)
	}
	if e.claim("w1") == nil || e.claim("w1") != nil {
		t.Fatal("ジョブがちょうど 1 件でない")
	}
}

func intsToStrings(xs []int) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fmt.Sprint(x)
	}
	return out
}

// notifier が落ちていても申請は成功し、復旧後に送られる
func TestNotifierDown(t *testing.T) {
	t.Run("一時的に失敗", func(t *testing.T) {
		e := newEnv(t, envOpts{failNext: 3})
		id := e.create("u1", "nd-box")["id"].(string)
		waitFor(t, "再送で 2 通届く", func() bool { return len(e.notifier.messages()) == 2 }, func() {
			e.clock.Advance(time.Minute)
			e.disp.Kick()
		})
		if e.notifier.byTemplate("haas_request_received")[0].IdempotencyKey != "haas-tenant:"+id+":haas_request_received" {
			t.Fatal("idempotency_key が違う")
		}
	})
	t.Run("つながらない", func(t *testing.T) {
		e := newEnv(t, envOpts{notifierURL: "http://127.0.0.1:1"})
		start := time.Now()
		id := e.create("u1", "nd-box")["id"].(string)
		if time.Since(start) > 2*time.Second {
			t.Fatal("notifier を待って申請が遅れた")
		}
		e.must(200, "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1", "reason": "x"})
		var pending int
		waitFor(t, "送信を試みる", func() bool {
			e.db.QueryRow("SELECT COUNT(*) FROM outbox WHERE sent_at IS NULL AND attempts > 0").Scan(&pending)
			return pending == 3
		}, nil)
	})
}

func TestValidationAndErrors(t *testing.T) {
	e := newEnv(t, envOpts{})

	// 認証
	if code, out := e.callAs("", "GET", "/v1/stats", nil); code != 401 || errCode(out) != "unauthorized" {
		t.Fatalf("認証なし: %d %v", code, out)
	}
	if code, _ := e.callAs("", "GET", "/healthz", nil); code != 200 {
		t.Fatal("healthz")
	}
	if code, _ := e.callAs("", "GET", "/readyz", nil); code != 200 {
		t.Fatal("readyz")
	}

	// NaaS のプラグインの経路は無い
	e.expectErr(404, "not_found", "GET", "/v1/plugins", nil)

	// 空き状況
	for in, want := range map[string]any{"ab": "invalid_format", "www": "reserved", "a--b": "invalid_format", "good-one": nil, "Good-One": nil,
		"headscale": "reserved", "derp": "reserved", "controlplane": "reserved"} {
		av := e.must(200, "GET", "/v1/headscale-ids/"+in+"/availability", nil)
		if av["reason"] != want {
			t.Errorf("availability(%s) = %v", in, av)
		}
	}

	// 申請の入力検査
	out := e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{
		"owner_id": "", "owner_email": "bad", "headscale_id": "-x-",
	})
	fields := out["error"].(obj)["fields"].(obj)
	for _, f := range []string{"owner_id", "owner_email", "headscale_id"} {
		if _, ok := fields[f]; !ok {
			t.Errorf("fields に %s がない: %v", f, fields)
		}
	}
	out = e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "headscale_id": "admin"})
	if !strings.Contains(out["error"].(obj)["fields"].(obj)["headscale_id"].(string), "予約") {
		t.Fatalf("予約語のメッセージ: %v", out)
	}
	e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "headscale_id": "ok-box", "note": strings.Repeat("あ", 2001)})
	if code, out := e.call("POST", "/v1/instances", "not-an-object"); code != 400 || errCode(out) != "invalid_json" {
		t.Fatalf("壊れた JSON: %d %v", code, out)
	}

	// 404
	e.expectErr(404, "not_found", "GET", "/v1/instances/01JXXXXXXXXXXXXXXXXXXXXXXX", nil)
	e.expectErr(404, "not_found", "GET", "/v1/instances/nope/events", nil)
	e.expectErr(404, "not_found", "POST", "/v1/instances/nope/approve", obj{"actor_id": "a"})
	e.expectErr(404, "not_found", "GET", "/v1/nope", nil)

	// actor_id は必須
	id := e.create("u1", "val-box")["id"].(string)
	e.expectErr(422, "validation_failed", "POST", "/v1/instances/"+id+"/approve", obj{})
	e.expectErr(422, "validation_failed", "DELETE", "/v1/instances/"+id, obj{"actor_id": "u1", "actor_role": "root"})
	e.expectErr(422, "validation_failed", "POST", "/v1/jobs/claim", obj{})
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", user("u1", nil))
	// 役割は必須（推測しない）
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/settings", obj{"actor_id": "u1", "settings": obj{}})
	e.expectErr(422, "validation_failed", "DELETE", "/v1/instances/"+id, obj{"actor_id": "u1"})
	// 所有者でない利用者は 403、管理者は所有者でなくてよい
	e.expectErr(403, "forbidden", "PUT", "/v1/instances/"+id+"/settings", user("u2", obj{"settings": obj{}}))
	e.expectErr(403, "forbidden", "DELETE", "/v1/instances/"+id, user("u2", nil))
	e.expectErr(422, "validation_failed", "DELETE", "/v1/instances/"+id, user(strings.Repeat("x", 65), nil))
	// 承認・却下・再試行は管理者だけ
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/approve", user("u1", nil))
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/reject", user("u1", nil))
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/retry", user("u1", nil))

	// 状態に合わない操作は 409 invalid_state
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": obj{}}))
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	e.approve(id)
	// approved（構築のジョブが積まれている）の削除は 409
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, admin("admin1", nil))
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1"})
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/approve", obj{"actor_id": "admin1"})
	e.mustClaim("w1", "provision")
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))

	// 一覧の入力検査
	e.expectErr(422, "validation_failed", "GET", "/v1/instances?status=bogus", nil)
	e.expectErr(422, "validation_failed", "GET", "/v1/instances?per_page=1000", nil)
}

func TestListAndStats(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	var ids []string
	for i := range 5 {
		ids = append(ids, e.create("u1", fmt.Sprintf("list-box-%d", i))["id"].(string))
	}
	e.create("u2", "other-box")
	e.approve(ids[0])
	e.must(200, "POST", "/v1/instances/"+ids[1]+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.must(200, "DELETE", "/v1/instances/"+ids[2], user("u1", nil))

	l := e.must(200, "GET", "/v1/instances?owner_id=u1&per_page=2&page=1", nil)
	if num(l["total"]) != 4 || len(l["items"].([]any)) != 2 || num(l["page"]) != 1 || num(l["per_page"]) != 2 {
		t.Fatalf("ページ 1: %v", l)
	}
	// 新しい順
	if l["items"].([]any)[0].(obj)["id"] != ids[4] {
		t.Fatalf("並び順: %v", l["items"])
	}
	l = e.must(200, "GET", "/v1/instances?owner_id=u1&per_page=2&page=2", nil)
	if len(l["items"].([]any)) != 2 {
		t.Fatalf("ページ 2: %v", l)
	}
	l = e.must(200, "GET", "/v1/instances?status=pending,approved", nil)
	if num(l["total"]) != 4 {
		t.Fatalf("status 複数: %v", l)
	}
	l = e.must(200, "GET", "/v1/instances?q=other", nil)
	if num(l["total"]) != 1 || l["items"].([]any)[0].(obj)["headscale_id"] != "other-box" {
		t.Fatalf("q: %v", l)
	}
	l = e.must(200, "GET", "/v1/instances?q=U2%40EXAMPLE", nil)
	if num(l["total"]) != 1 {
		t.Fatalf("q（メール、大文字小文字を区別しない）: %v", l)
	}
	l = e.must(200, "GET", "/v1/instances?q=%25", nil)
	if num(l["total"]) != 0 {
		t.Fatalf("q の %% はそのままの文字として扱う: %v", l)
	}
	l = e.must(200, "GET", "/v1/instances", nil)
	if num(l["total"]) != 5 {
		t.Fatalf("既定の一覧（deleted を除く）: %v", l)
	}

	stats := e.must(200, "GET", "/v1/stats", nil)["by_status"].(obj)
	want := map[string]int{"pending": 3, "approved": 1, "rejected": 1, "deleted": 1, "running": 0, "provisioning": 0,
		"updating": 0, "failed": 0, "deleting": 0}
	for k, v := range want {
		if num(stats[k]) != v {
			t.Errorf("stats[%s] = %v, want %d", k, stats[k], v)
		}
	}
	if len(stats) != len(want) {
		t.Errorf("stats の項目: %v", stats)
	}
	// 全体の上限は設定していない（0 = 無制限）。使っている数は approved の 1 件
	capa := e.must(200, "GET", "/v1/stats", nil)["capacity"].(obj)
	if num(capa["max"]) != 0 || num(capa["used"]) != 1 {
		t.Errorf("capacity: %v", capa)
	}
}

// 呼び出し元ごとのトークン：user-portal のトークンで利用者の操作が一通りでき、それ以外はできない
func TestTokenRouting(t *testing.T) {
	e := newEnv(t, envOpts{})
	u := func(method, path string, body any) (int, obj) { return e.callAs(userTok, method, path, body) }
	code, out := u("POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "headscale_id": "tok-box"})
	if code != 201 {
		t.Fatalf("user-portal の申請: %d %v", code, out)
	}
	id := out["instance"].(obj)["id"].(string)
	if code, out := u("GET", "/v1/instances?owner_id=u1", nil); code != 200 || num(out["total"]) != 1 {
		t.Fatalf("user-portal の一覧: %d %v", code, out)
	}
	if code, out := u("GET", "/v1/instances", nil); code != 422 || errCode(out) != "validation_failed" {
		t.Fatalf("owner_id なしの一覧: %d %v", code, out)
	}
	if code, _ := u("GET", "/v1/instances/"+id, nil); code != 200 {
		t.Fatal("user-portal の詳細")
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/instances/" + id + "/approve"}, {"POST", "/v1/instances/" + id + "/reject"},
		{"POST", "/v1/instances/" + id + "/retry"}, {"GET", "/v1/instances/" + id + "/events"},
		{"GET", "/v1/stats"}, {"POST", "/v1/jobs/claim"},
	} {
		if code, out := u(c.method, c.path, obj{"actor_id": "u1", "worker_id": "w"}); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("user-portal で %s %s: %d %v", c.method, c.path, code, out)
		}
	}
	// 管理者を名乗っても通さない
	if code, out := u("DELETE", "/v1/instances/"+id, admin("u1", nil)); code != 403 || errCode(out) != "forbidden" {
		t.Fatalf("user-portal で admin を名乗った削除: %d %v", code, out)
	}
	// provisioner のトークンはジョブだけ
	for _, path := range []string{"/v1/instances", "/v1/instances/" + id + "/settings", "/v1/stats"} {
		if code, out := e.callAs(provTok, "GET", path, nil); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("provisioner で GET %s: %d %v", path, code, out)
		}
	}
	// admin-portal のトークンはジョブ以外
	if code, out := e.callAs(adminTok, "POST", "/v1/jobs/claim", obj{"worker_id": "w"}); code != 403 || errCode(out) != "forbidden" {
		t.Fatalf("admin-portal で claim: %d %v", code, out)
	}
	e.approve(id)
	if code, out := e.callAs(userTok, "POST", "/v1/jobs/claim", obj{"worker_id": "w"}); code != 403 {
		t.Fatalf("user-portal で claim: %d %v", code, out)
	}
	j := e.mustClaim("w1", "provision")
	e.mustComplete(j, "4.2.0")
	if code, out := u("PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()})); code != 200 {
		t.Fatalf("user-portal の設定の変更: %d %v", code, out)
	}
	if code, out := u("GET", "/v1/instances/"+id+"/settings?actor_id=u1&actor_role=user", nil); code != 200 {
		t.Fatalf("user-portal の設定の読み出し: %d %v", code, out)
	}
	if code, out := u("GET", "/v1/instances/"+id+"/settings?actor_id=u2&actor_role=user", nil); code != 403 || errCode(out) != "forbidden" {
		t.Fatalf("他人の設定の読み出し: %d %v", code, out)
	}
	if code, out := u("POST", "/v1/settings/import", obj{"config_yaml": "taildrop:\n  enabled: false\n"}); code != 200 {
		t.Fatalf("user-portal の取り込み: %d %v", code, out)
	}
	if code, _ := e.rawAs(userTok, "GET", "/v1/instances/"+id+"/config", nil); code != 422 {
		t.Fatalf("user-portal の書き出しで actor を省いた: %d", code)
	}
	if code, _ := e.rawAs(userTok, "GET", "/v1/instances/"+id+"/config?actor_id=u1&actor_role=user", nil); code != 200 {
		t.Fatalf("user-portal の書き出し: %d", code)
	}
	// control は haas-control のトークンだけ
	for _, tok := range []string{userTok, adminTok, provTok} {
		if code, out := e.callAs(tok, "GET", "/v1/instances/"+id+"/control?actor_id=u1&actor_role=user", nil); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("control を %s で: %d %v", tok, code, out)
		}
	}
	// haas-control のトークンは control だけ
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/instances/" + id}, {"GET", "/v1/instances/" + id + "/settings"}, {"GET", "/v1/stats"}, {"POST", "/v1/jobs/claim"},
	} {
		if code, out := e.callAs(ctrlTok, c.method, c.path, obj{"worker_id": "w"}); code != 403 || errCode(out) != "forbidden" {
			t.Errorf("haas-control で %s %s: %d %v", c.method, c.path, code, out)
		}
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if code, out := u("DELETE", "/v1/instances/"+id+"?actor_id=u1&actor_role=user", nil); code != 200 {
		t.Fatalf("user-portal の削除: %d %v", code, out)
	}
	if code, out := e.callAs("wrong", "GET", "/v1/stats", nil); code != 401 || errCode(out) != "unauthorized" {
		t.Fatalf("知らないトークン: %d %v", code, out)
	}
}

// 全体の上限：approved〜deleting の合計が上限に達していたら承認できない
func TestCapacity(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 100, maxTotal: 2})
	var ids []string
	for i := range 4 {
		ids = append(ids, e.create(fmt.Sprintf("u%d", i), fmt.Sprintf("cap-box-%d", i))["id"].(string))
	}
	e.approve(ids[0])
	e.approve(ids[1])
	e.expectErr(409, "capacity_exceeded", "POST", "/v1/instances/"+ids[2]+"/approve", obj{"actor_id": "admin1"})
	if st := e.status(ids[2]); st != "pending" {
		t.Fatalf("上限で断った申請の状態: %s", st)
	}
	capa := e.must(200, "GET", "/v1/stats", nil)["capacity"].(obj)
	if num(capa["max"]) != 2 || num(capa["used"]) != 2 {
		t.Fatalf("capacity: %v", capa)
	}
	// 却下は上限に関係なくできる。削除し終われば空く
	e.must(200, "POST", "/v1/instances/"+ids[3]+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.mustComplete(e.mustClaim("w1", "provision"), "4.2.0")
	e.mustComplete(e.mustClaim("w1", "provision"), "4.2.0")
	e.must(200, "DELETE", "/v1/instances/"+ids[0], admin("admin1", nil))
	e.expectErr(409, "capacity_exceeded", "POST", "/v1/instances/"+ids[2]+"/approve", obj{"actor_id": "admin1"})
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	e.approve(ids[2])

	// 同時の承認でも上限を超えない
	e2 := newEnv(t, envOpts{maxPerUser: 100, maxTotal: 3})
	const n = 10
	var pend []string
	for i := range n {
		pend = append(pend, e2.create(fmt.Sprintf("u%d", i), fmt.Sprintf("capc-box-%d", i))["id"].(string))
	}
	codes := make([]int, n)
	outs := make([]obj, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i], outs[i] = e2.call("POST", "/v1/instances/"+pend[i]+"/approve", obj{"actor_id": "admin1"})
		})
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if c == 200 {
			ok++
		} else if c != 409 || errCode(outs[i]) != "capacity_exceeded" {
			t.Errorf("想定外: %d %v", c, outs[i])
		}
	}
	if ok != 3 {
		t.Fatalf("同時の承認で %d 件通った（上限 3）", ok)
	}
}

// 履歴の一覧は新しいものから limit 件を、古い順に返す
func TestEventsLimit(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "ev-box")["id"].(string)
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "4.2.0")
	for _, enabled := range []bool{false, true, false} {
		e.putSettings(id, "u1", obj{"taildrop": obj{"enabled": enabled}})
		e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	}
	all := e.eventTypes(id) // 既定 100 件
	if len(all) != 13 {
		t.Fatalf("履歴の数: %d %v", len(all), all)
	}
	items := e.must(200, "GET", "/v1/instances/"+id+"/events?limit=3", nil)["items"].([]any)
	var got []string
	for _, it := range items {
		got = append(got, it.(obj)["type"].(string))
	}
	if !reflect.DeepEqual(got, all[len(all)-3:]) {
		t.Fatalf("limit=3: %v（全体 %v）", got, all)
	}
	e.expectErr(422, "validation_failed", "GET", "/v1/instances/"+id+"/events?limit=501", nil)
	e.expectErr(422, "validation_failed", "GET", "/v1/instances/"+id+"/events?limit=0", nil)
}

// 「削除済みでない headscale_id が一意」を DB 側でも保証していること
func TestDBUniqueConstraint(t *testing.T) {
	e := newEnv(t, envOpts{})
	ins := func(id, status string) error {
		_, err := e.db.Exec(`INSERT INTO instances (id, headscale_id, owner_id, owner_email, owner_name, status, settings, note, created_at, updated_at)
			VALUES (?, 'uniq-box', 'u', 'u@example.test', '', ?, '{}', '', NOW(6), NOW(6))`, id, status)
		return err
	}
	if err := ins("A0000000000000000000000001", "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := ins("A0000000000000000000000002", "deleted"); err != nil {
		t.Fatalf("削除済みどうしは重複してよい: %v", err)
	}
	if err := ins("A0000000000000000000000003", "running"); err != nil {
		t.Fatal(err)
	}
	err := ins("A0000000000000000000000004", "pending")
	var me *mysql.MySQLError
	if err == nil || !asMySQL(err, &me) || me.Number != 1062 {
		t.Fatalf("削除済みでない重複が入った: %v", err)
	}
	if err := ins("A0000000000000000000000005", "rejected"); err == nil {
		t.Fatal("rejected も削除済みでないので重複できない")
	}
	if _, err := e.db.Exec("UPDATE instances SET status = 'deleted' WHERE id = 'A0000000000000000000000003'"); err != nil {
		t.Fatal(err)
	}
	if err := ins("A0000000000000000000000006", "pending"); err != nil {
		t.Fatalf("削除後は使える: %v", err)
	}
}

func asMySQL(err error, target **mysql.MySQLError) bool {
	m, ok := err.(*mysql.MySQLError)
	if ok {
		*target = m
	}
	return ok
}

// 同時に動かすジョブは MAX_RUNNING_JOBS まで。作った順に取り出し、待ち順（queue_position）を返す
func TestRunningLimitAndQueue(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10, maxRunning: 1})
	var ids []string
	for i := range 3 {
		id := e.create("u1", fmt.Sprintf("q-run-%d", i))["id"].(string)
		if p := e.instance(id)["queue_position"]; p != nil {
			t.Fatalf("pending の queue_position: %v", p)
		}
		e.approve(id)
		ids = append(ids, id)
	}
	positions := func() []any {
		var out []any
		for _, id := range ids {
			out = append(out, e.instance(id)["queue_position"])
		}
		return out
	}
	expectPos := func(want ...any) {
		t.Helper()
		got := positions()
		for i := range want {
			if w, ok := want[i].(int); ok {
				want[i] = float64(w)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("queue_position = %v, want %v", got, want)
		}
		// 一覧でも同じ値を返す
		l := e.must(200, "GET", "/v1/instances?owner_id=u1", nil)["items"].([]any)
		for _, it := range l {
			for i, id := range ids {
				if it.(obj)["id"] == id && !reflect.DeepEqual(it.(obj)["queue_position"], want[i]) {
					t.Fatalf("一覧の queue_position（%d）= %v, want %v", i, it.(obj)["queue_position"], want[i])
				}
			}
		}
	}
	queue := func() (int, int) {
		q := e.must(200, "GET", "/v1/stats", nil)["queue"].(obj)
		return num(q["waiting"]), num(q["running"])
	}
	expectPos(1, 2, 3)
	if w, r := queue(); w != 3 || r != 0 {
		t.Fatalf("queue = %d/%d", w, r)
	}

	for step := range 3 {
		j := e.mustClaim("w1", "provision")
		if j["instance"].(obj)["id"] != ids[step] {
			t.Fatalf("作った順に取り出さない: step %d got %v", step, j["instance"].(obj)["headscale_id"])
		}
		if j["instance"].(obj)["queue_position"] != nil {
			t.Fatalf("取り出したジョブの queue_position: %v", j["instance"])
		}
		want := []any{nil, nil, nil}
		for i := step + 1; i < 3; i++ {
			want[i] = i - step
		}
		expectPos(want...)
		if w, r := queue(); w != 2-step || r != 1 {
			t.Fatalf("step %d: queue = %d/%d", step, w, r)
		}
		// 1 件動いている間は、同じワーカーでも別のワーカーでも取れない
		for _, w := range []string{"w1", "w2"} {
			if x := e.claim(w); x != nil {
				t.Fatalf("上限を超えて取れた（%s）: %v", w, x)
			}
		}
		e.mustComplete(j, "4.2.0")
	}
	expectPos(nil, nil, nil)
	if w, r := queue(); w != 0 || r != 0 {
		t.Fatalf("queue = %d/%d", w, r)
	}

	// ロックの切れた running は数えない（取り直せる）。取り直したら、また上限に数える
	e.must(200, "PUT", "/v1/instances/"+ids[0]+"/settings", user("u1", obj{"settings": changedSettings()}))
	e.must(200, "PUT", "/v1/instances/"+ids[1]+"/settings", user("u1", obj{"settings": changedSettings()}))
	j := e.mustClaim("w1", "reconfigure")
	e.clock.Advance(3 * time.Minute)
	if _, r := queue(); r != 0 {
		t.Fatalf("ロックの切れたジョブを running に数えた: %d", r)
	}
	j2 := e.mustClaim("w2", "reconfigure")
	if j2["id"] != j["id"] {
		t.Fatalf("先に作ったジョブより後のジョブを取った: %v", j2)
	}
	if e.claim("w3") != nil {
		t.Fatal("取り直しのあとに上限を超えて取れた")
	}
	// run_after が先の queued のジョブも待ち順には数える
	e.failJob(j2, "w2", "一時的", true)
	if p := e.instance(ids[0])["queue_position"]; p != float64(1) {
		t.Fatalf("再試行を待つジョブの queue_position: %v", p)
	}
	if p := e.instance(ids[1])["queue_position"]; p != float64(2) {
		t.Fatalf("後ろのジョブの queue_position: %v", p)
	}
	// 先頭が run_after 待ちなら、後ろのジョブを先に取る（取り出せるものの中では作った順）
	if j3 := e.mustClaim("w1", "reconfigure"); j3["instance"].(obj)["id"] != ids[1] {
		t.Fatalf("取り出せるジョブ: %v", j3)
	}
}

// 上限 1 で多数のワーカーが同時に claim しても、取れるのはちょうど 1 件
func TestConcurrentClaimRunningLimit(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 100, maxRunning: 1})
	for i := range 8 {
		e.approve(e.create(fmt.Sprintf("u%d", i), fmt.Sprintf("lim-box-%d", i))["id"].(string))
	}
	const workers = 16
	got := make([]bool, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			code, out := e.call("POST", "/v1/jobs/claim", obj{"worker_id": fmt.Sprintf("w%d", w)})
			switch code {
			case 200:
				got[w] = true
			case 204:
			default:
				t.Errorf("claim: %d %v", code, out)
			}
		})
	}
	wg.Wait()
	n := 0
	for _, g := range got {
		if g {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("上限 1 で %d 件取れた", n)
	}
	q := e.must(200, "GET", "/v1/stats", nil)["queue"].(obj)
	if num(q["waiting"]) != 7 || num(q["running"]) != 1 {
		t.Fatalf("queue: %v", q)
	}
}

func parseTS(t *testing.T, v any) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, fmt.Sprint(v))
	if err != nil {
		t.Fatalf("時刻でない: %v", v)
	}
	return ts
}

func near(a, b time.Time) bool { d := a.Sub(b); return d < 5*time.Second && d > -5*time.Second }

const day = 24 * time.Hour

// running にしたインスタンスを返す（期限が付く）
func (e *env) running(owner, headscaleID string) string {
	e.t.Helper()
	id := e.create(owner, headscaleID)["id"].(string)
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	e.mustComplete(j, "4.2.0")
	return id
}

func (e *env) expire() {
	e.t.Helper()
	if err := e.svc.ExpireOnce(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func TestExpiryAndExtend(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	id := e.create("u1", "exp-box")["id"].(string)
	inst := e.instance(id)
	if inst["expires_at"] != nil || inst["extendable"] != false || inst["extendable_from"] != nil || num(inst["ttl_days"]) != 60 {
		t.Fatalf("構築前の期限: %v", inst)
	}
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/extend", obj{"actor_id": "admin1"})
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	ji := j["instance"].(obj)
	if num(ji["ttl_days"]) != 60 || num(ji["extend_days"]) != 30 || num(ji["extend_window_days"]) != 10 {
		t.Fatalf("job の instance に設定値がない: %v", ji)
	}
	e.mustComplete(j, "4.2.0")
	inst = e.instance(id)
	exp := parseTS(t, inst["expires_at"])
	if !near(exp, e.clock.Now().Add(60*day)) || inst["extendable"] != false || !near(parseTS(t, inst["extendable_from"]), exp.Add(-10*day)) {
		t.Fatalf("最初の構築の完了で期限が付かない: %v", inst)
	}
	ext := func(tok string, body obj) (int, obj) {
		return e.callAs(tok, "POST", "/v1/instances/"+id+"/extend", body)
	}
	expect := func(code int, ecode string, tok string, body obj) obj {
		t.Helper()
		c, out := ext(tok, body)
		if c != code || (ecode != "" && errCode(out) != ecode) {
			t.Fatalf("extend %v: %d %v, want %d %s", body, c, out, code, ecode)
		}
		return out
	}
	// 窓の外では所有者は延長できない
	expect(409, "extend_not_available", userTok, user("u1", nil))
	// 役割とトークンの決まり
	expect(403, "forbidden", userTok, admin("u1", nil))
	expect(403, "forbidden", userTok, obj{"actor_id": "u1"})
	expect(403, "forbidden", userTok, user("u2", nil))
	expect(403, "forbidden", adminTok, user("u2", nil))
	expect(422, "validation_failed", adminTok, obj{"actor_id": "u1", "actor_role": "root"})
	if c, out := e.callAs(provTok, "POST", "/v1/instances/"+id+"/extend", obj{"actor_id": "u1"}); c != 403 {
		t.Fatalf("provisioner のトークンで延長: %d %v", c, out)
	}

	// 残り 11 日：まだ通知しない
	e.clock.Advance(49 * day)
	e.expire()
	expect(409, "extend_not_available", userTok, user("u1", nil))
	// 残り 10 日を切る：1 回だけ通知し、所有者が延長できるようになる
	e.clock.Advance(day + time.Minute)
	e.expire()
	e.expire()
	waitFor(t, "haas_instance_expiring（10 日）", func() bool { return len(e.notifier.byTemplate("haas_instance_expiring")) == 1 }, nil)
	m := e.notifier.byTemplate("haas_instance_expiring")[0]
	wantDate := exp.In(time.FixedZone("JST", 9*3600))
	if m.To != "u1@example.test" || num(m.Data["days_left"]) != 10 || m.Data["headscale_id"] != "exp-box" || m.Data["name"] != "利用者 u1" ||
		m.Data["url"] != "http://exp-box.haas.example.test:8080" || m.Data["portal_url"] != "https://haas.example.test/instances/"+id ||
		m.Data["expires_at"] != fmt.Sprintf("%d年%d月%d日", wantDate.Year(), int(wantDate.Month()), wantDate.Day()) {
		t.Fatalf("instance_expiring: %+v", m)
	}
	if e.instance(id)["extendable"] != true {
		t.Fatal("窓に入ったのに extendable が偽")
	}

	// 二重押し：同時に押しても延長は 1 回だけ（2 回目は窓の外になる）
	const n = 6
	codes := make([]int, n)
	outs := make([]obj, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { codes[i], outs[i] = ext(userTok, user("u1", nil)) })
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		if c == 200 {
			ok++
		} else if c != 409 || errCode(outs[i]) != "extend_not_available" {
			t.Errorf("想定外: %d %v", c, outs[i])
		}
	}
	if ok != 1 {
		t.Fatalf("同時の延長で %d 回延びた", ok)
	}
	inst = e.instance(id)
	exp2 := parseTS(t, inst["expires_at"])
	if !exp2.Equal(exp.Add(30*day)) || inst["extendable"] != false {
		t.Fatalf("延長は今の期限から 30 日: %v → %v", exp, inst)
	}
	waitFor(t, "haas_instance_extended", func() bool { return len(e.notifier.byTemplate("haas_instance_extended")) == 1 }, nil)
	me := e.notifier.byTemplate("haas_instance_extended")[0]
	d2 := exp2.In(time.FixedZone("JST", 9*3600))
	if me.Data["expires_at"] != fmt.Sprintf("%d年%d月%d日", d2.Year(), int(d2.Month()), d2.Day()) || me.Data["headscale_id"] != "exp-box" || me.Data["name"] != "利用者 u1" {
		t.Fatalf("instance_extended: %+v", me)
	}

	// 管理者は残り日数にかかわらず延長できる（役割を省けば admin）
	out := expect(200, "", adminTok, obj{"actor_id": "admin1"})
	exp3 := parseTS(t, out["instance"].(obj)["expires_at"])
	if !exp3.Equal(exp2.Add(30 * day)) {
		t.Fatalf("管理者の延長: %v", exp3)
	}
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	last := ev[len(ev)-1].(obj)
	if last["type"] != "extended" || last["actor_role"] != "admin" || !parseTS(t, last["detail"].(obj)["from"]).Equal(exp2) ||
		!parseTS(t, last["detail"].(obj)["to"]).Equal(exp3) {
		t.Fatalf("extended の履歴: %v", last)
	}

	// 延長で通知の段階が戻る。まとめて越えたら差し迫った段階だけを 1 回
	// API の時刻は秒までなので、少し余分に進める
	e.clock.Advance(exp3.Sub(e.clock.Now()) - 2*day + 2*time.Second)
	e.expire()
	e.expire()
	waitFor(t, "haas_instance_expiring（3 日）", func() bool { return len(e.notifier.byTemplate("haas_instance_expiring")) == 2 }, nil)
	if m := e.notifier.byTemplate("haas_instance_expiring")[1]; num(m.Data["days_left"]) != 2 {
		t.Fatalf("3 日の段階: %+v", m)
	}
	e.clock.Advance(36 * time.Hour)
	e.expire()
	waitFor(t, "haas_instance_expiring（1 日）", func() bool { return len(e.notifier.byTemplate("haas_instance_expiring")) == 3 }, nil)
	if m := e.notifier.byTemplate("haas_instance_expiring")[2]; num(m.Data["days_left"]) != 1 {
		t.Fatalf("1 日の段階: %+v", m)
	}
	e.expire()
	time.Sleep(300 * time.Millisecond)
	if n := len(e.notifier.byTemplate("haas_instance_expiring")); n != 3 {
		t.Fatalf("同じ段階の通知が重なった: %d", n)
	}

	// 期限切れ：updating の間は待ち、running に戻ったら destroy を積む
	e.must(200, "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()}))
	e.clock.Advance(13 * time.Hour)
	e.expire()
	if st := e.status(id); st != "updating" {
		t.Fatalf("updating の間に消した: %s", st)
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	e.expire()
	if inst := e.instance(id); inst["status"] != "deleting" || inst["delete_reason"] != "expired" {
		t.Fatalf("期限切れで deleting にならない: %v", inst)
	}
	expect(409, "invalid_state", adminTok, obj{"actor_id": "admin1"})
	types := e.eventTypes(id)
	if types[len(types)-1] != "expired" {
		t.Fatalf("expired の履歴がない: %v", types)
	}
	e.expire() // もう一度回っても destroy を重ねない
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	if e.claim("w1") != nil {
		t.Fatal("destroy が重なった")
	}
	waitFor(t, "haas_instance_expired", func() bool { return len(e.notifier.byTemplate("haas_instance_expired")) == 1 }, nil)
	if n := len(e.notifier.byTemplate("haas_instance_deleted")); n != 0 {
		t.Fatalf("期限切れの削除で instance_deleted を送った: %d", n)
	}
	if mx := e.notifier.byTemplate("haas_instance_expired")[0]; mx.Data["headscale_id"] != "exp-box" || mx.Data["name"] != "利用者 u1" {
		t.Fatalf("instance_expired: %+v", mx)
	}
}

// failed のインスタンスも期限で消える。構築に一度も成功していないものには期限がない
func TestExpiryFailed(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	id := e.running("u1", "expf-box")
	e.must(200, "PUT", "/v1/instances/"+id+"/settings", user("u1", obj{"settings": changedSettings()}))
	e.failJob(e.mustClaim("w1", "reconfigure"), "w1", "x", false)
	never := e.create("u1", "expf-never")["id"].(string)
	e.approve(never)
	e.failJob(e.mustClaim("w1", "provision"), "w1", "x", false)
	if e.instance(never)["expires_at"] != nil {
		t.Fatal("構築に失敗したものに期限が付いた")
	}
	// failed でも所有者は延長できる（窓の中なら）
	e.clock.Advance(55 * day)
	if c, out := e.callAs(userTok, "POST", "/v1/instances/"+id+"/extend", user("u1", nil)); c != 200 {
		t.Fatalf("failed の延長: %d %v", c, out)
	}
	e.clock.Advance(40 * day)
	e.expire()
	if st := e.status(id); st != "deleting" {
		t.Fatalf("failed の期限切れ: %s", st)
	}
	if st := e.status(never); st != "failed" {
		t.Fatalf("期限のないものが消えた: %s", st)
	}
	// destroy が失敗して failed に戻り、管理者が消し直したら通常の削除のメール
	e.failJob(e.mustClaim("w1", "destroy"), "w1", "down に失敗", false)
	e.must(200, "DELETE", "/v1/instances/"+id, admin("admin1", nil))
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	waitFor(t, "haas_instance_deleted", func() bool { return len(e.notifier.byTemplate("haas_instance_deleted")) == 1 }, nil)
}

// 削除の理由：取り下げ・利用者・管理者・期限切れ。destroy の失敗と再試行では残り、消し直すと書き換わる
func TestDeleteReasons(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	reason := func(id string) any { return e.instance(id)["delete_reason"] }

	p := e.create("u1", "dr-pending")["id"].(string)
	if reason(p) != nil {
		t.Fatal("削除前に理由がある")
	}
	e.must(200, "DELETE", "/v1/instances/"+p, user("u1", nil))
	r := e.create("u1", "dr-rejected")["id"].(string)
	e.must(200, "POST", "/v1/instances/"+r+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.must(200, "DELETE", "/v1/instances/"+r, admin("admin1", nil))
	for _, id := range []string{p, r} {
		if inst := e.instance(id); inst["status"] != "deleted" || inst["delete_reason"] != "withdrawn" {
			t.Fatalf("取り下げ: %v", inst)
		}
	}

	u := e.running("u1", "dr-user")
	if reason(u) != nil {
		t.Fatal("running に理由がある")
	}
	e.must(200, "DELETE", "/v1/instances/"+u, user("u1", nil))
	if reason(u) != "user" {
		t.Fatalf("利用者の削除: %v", reason(u))
	}
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	if inst := e.instance(u); inst["status"] != "deleted" || inst["delete_reason"] != "user" {
		t.Fatalf("削除済みの理由: %v", inst)
	}

	a := e.running("u1", "dr-admin")
	e.must(200, "DELETE", "/v1/instances/"+a, admin("admin1", nil))
	if reason(a) != "admin" {
		t.Fatalf("管理者の削除: %v", reason(a))
	}
	// destroy が失敗しても、再試行しても理由は残る
	e.failJob(e.mustClaim("w1", "destroy"), "w1", "down に失敗", false)
	if inst := e.instance(a); inst["status"] != "failed" || inst["delete_reason"] != "admin" {
		t.Fatalf("destroy の失敗後: %v", inst)
	}
	e.must(200, "POST", "/v1/instances/"+a+"/retry", obj{"actor_id": "admin1"})
	if reason(a) != "admin" {
		t.Fatalf("再試行後: %v", reason(a))
	}
	e.failJob(e.mustClaim("w1", "destroy"), "w1", "また失敗", false)
	// 消し直すと、そのときの操作者の理由になる
	e.must(200, "DELETE", "/v1/instances/"+a, user("u1", nil))
	if reason(a) != "user" {
		t.Fatalf("消し直し後: %v", reason(a))
	}
	e.mustComplete(e.mustClaim("w1", "destroy"), "")
	waitFor(t, "haas_instance_deleted 2 通", func() bool { return len(e.notifier.byTemplate("haas_instance_deleted")) == 2 }, nil)
}

// failed_job_type は failed のときだけ。一覧の並び順（sort）
func TestFailedJobTypeAndSort(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	fjt := func(id string) any { return e.instance(id)["failed_job_type"] }
	p := e.create("u1", "fj-prov")["id"].(string)
	e.approve(p)
	e.failJob(e.mustClaim("w1", "provision"), "w1", "x", false)
	r := e.running("u1", "fj-reconf")
	e.must(200, "PUT", "/v1/instances/"+r+"/settings", user("u1", obj{"settings": changedSettings()}))
	e.failJob(e.mustClaim("w1", "reconfigure"), "w1", "x", false)
	d := e.running("u1", "fj-destroy")
	e.must(200, "DELETE", "/v1/instances/"+d, user("u1", nil))
	e.failJob(e.mustClaim("w1", "destroy"), "w1", "x", false)
	for id, want := range map[string]string{p: "provision", r: "reconfigure", d: "destroy"} {
		if got := fjt(id); got != want {
			t.Errorf("failed_job_type = %v, want %s", got, want)
		}
	}
	// 一覧でも同じ値
	for _, it := range e.must(200, "GET", "/v1/instances?owner_id=u1&status=failed", nil)["items"].([]any) {
		o := it.(obj)
		want := map[string]string{p: "provision", r: "reconfigure", d: "destroy"}[o["id"].(string)]
		if o["failed_job_type"] != want {
			t.Errorf("一覧の failed_job_type: %v", o)
		}
	}
	// failed でなくなったら null（再試行して成功）
	e.must(200, "POST", "/v1/instances/"+r+"/retry", obj{"actor_id": "admin1"})
	if fjt(r) != nil {
		t.Fatal("再試行後も failed_job_type がある")
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if fjt(r) != nil {
		t.Fatal("running で failed_job_type がある")
	}

	ids := func(sort string) []any {
		path := "/v1/instances?owner_id=u1"
		if sort != "" {
			path += "&sort=" + sort
		}
		var out []any
		for _, it := range e.must(200, "GET", path, nil)["items"].([]any) {
			out = append(out, it.(obj)["id"])
		}
		return out
	}
	desc, asc := ids(""), ids("created_at_asc")
	if !reflect.DeepEqual(desc, ids("created_at_desc")) || len(asc) != 3 || asc[0] != p || desc[0] != d {
		t.Fatalf("並び順: desc %v asc %v", desc, asc)
	}
	for i := range asc {
		if asc[i] != desc[len(desc)-1-i] {
			t.Fatalf("asc が desc の逆にならない: %v %v", asc, desc)
		}
	}
	out := e.expectErr(422, "validation_failed", "GET", "/v1/instances?sort=headscale_id", nil)
	if _, ok := out["error"].(obj)["fields"].(obj)["sort"]; !ok {
		t.Fatalf("fields.sort がない: %v", out)
	}
}
