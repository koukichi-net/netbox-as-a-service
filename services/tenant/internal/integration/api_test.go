//go:build integration

package integration

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 申請 → 承認 → claim → complete → プラグイン変更 → 削除 の一連
func TestLifecycle(t *testing.T) {
	e := newEnv(t, envOpts{})

	inst := e.create("u1", "  My-Box ", "netbox_bgp", "netbox_bgp", "netbox_topology_views")
	id := inst["id"].(string)
	if inst["status"] != "pending" || inst["netbox_id"] != "my-box" || inst["owner_email"] != "u1@example.test" {
		t.Fatalf("申請の結果が違う: %v", inst)
	}
	if inst["fqdn"] != "my-box.naas.example.test" || inst["url"] != "http://my-box.naas.example.test:8080" {
		t.Fatalf("fqdn/url が違う: %v %v", inst["fqdn"], inst["url"])
	}
	if !reflect.DeepEqual(inst["plugins"], []any{"netbox_bgp", "netbox_topology_views"}) {
		t.Fatalf("plugins が違う（重複は除く）: %v", inst["plugins"])
	}
	// mcp_enabled を省いた申請は MCP サーバーが有効（新しい申請の既定）
	if inst["mcp_enabled"] != true || inst["mcp_url"] != "http://my-box.naas.example.test:8080/mcp" {
		t.Fatalf("mcp_enabled / mcp_url が違う: %v %v", inst["mcp_enabled"], inst["mcp_url"])
	}
	if _, err := time.Parse(time.RFC3339, inst["created_at"].(string)); err != nil || !strings.HasSuffix(inst["created_at"].(string), "Z") {
		t.Fatalf("created_at が RFC 3339（UTC）でない: %v", inst["created_at"])
	}

	// 申請のメール（利用者と管理者）
	waitFor(t, "申請のメール 2 通", func() bool { return len(e.notifier.messages()) == 2 }, nil)
	rr := e.notifier.byTemplate("request_received")
	if len(rr) != 1 || rr[0].To != "u1@example.test" || rr[0].IdempotencyKey != "tenant:"+id+":request_received" ||
		rr[0].Data["fqdn"] != "my-box.naas.example.test" || rr[0].Data["netbox_id"] != "my-box" || rr[0].Data["name"] != "利用者 u1" {
		t.Fatalf("request_received が違う: %+v", rr)
	}
	an := e.notifier.byTemplate("admin_new_request")
	if len(an) != 1 || an[0].To != "ops@example.test" || an[0].Data["requester_email"] != "u1@example.test" ||
		an[0].Data["admin_url"] != "https://naas.example.test:8443/instances/"+id {
		t.Fatalf("admin_new_request が違う: %+v", an)
	}

	// 空き状況
	av := e.must(200, "GET", "/v1/netbox-ids/MY-BOX/availability", nil)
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
	if num(j["attempts"]) != 1 || j["instance"].(obj)["status"] != "provisioning" || j["instance"].(obj)["netbox_id"] != "my-box" {
		t.Fatalf("claim の結果が違う: %v", j)
	}
	if lease, _ := j["lease_id"].(string); len(lease) != 32 {
		t.Fatalf("lease_id が違う: %v", j)
	}
	if inst := j["instance"].(obj); inst["netbox_image"] != nil {
		t.Fatalf("構築前の netbox_image: %v", inst)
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
	e.must(204, "POST", jobPath(j, "complete"), report(j, "w1", obj{"result": obj{"netbox_version": "4.2.0", "netbox_image": "naas-netbox:4.2.0-0123456789ab"}}))
	// 送り直しは成功扱い
	if code, _ := e.complete(j, "w1", "4.2.0"); code != 204 {
		t.Fatalf("complete の送り直し: %d", code)
	}
	e.expectErr(409, "invalid_state", "POST", jobPath(j, "heartbeat"), report(j, "w1", nil))
	inst = e.instance(id)
	if inst["status"] != "running" || inst["netbox_version"] != "4.2.0" || inst["last_error"] != nil ||
		inst["netbox_image"] != "naas-netbox:4.2.0-0123456789ab" {
		t.Fatalf("complete 後: %v", inst)
	}
	for _, k := range []string{"previous_plugins", "previous_mcp_enabled", "last_failed_job_id"} {
		if _, ok := inst[k]; ok {
			t.Errorf("instance に %s を出している", k)
		}
	}

	// プラグイン変更
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"nope"}}))
	got = e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_floorplan"}}))["instance"].(obj)
	if got["status"] != "updating" || !reflect.DeepEqual(got["plugins"], []any{"netbox_floorplan"}) {
		t.Fatalf("plugins 変更: %v", got)
	}
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}}))
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))
	j = e.mustClaim("w1", "reconfigure")
	if !reflect.DeepEqual(j["instance"].(obj)["plugins"], []any{"netbox_floorplan"}) {
		t.Fatalf("reconfigure のジョブに新しいプラグインがない: %v", j)
	}
	// mcp_enabled を付けない変更では、MCP サーバーの有無は今のまま
	if j["instance"].(obj)["mcp_enabled"] != true {
		t.Fatalf("reconfigure のジョブで mcp_enabled が変わった: %v", j)
	}
	e.mustComplete(j, "4.2.1")
	// netbox_image を送らなければ、記録した値はそのまま
	if inst = e.instance(id); inst["status"] != "running" || inst["netbox_version"] != "4.2.1" || inst["netbox_image"] != "naas-netbox:4.2.0-0123456789ab" {
		t.Fatalf("reconfigure 後: %v", inst)
	}

	// 削除（本文なし・クエリ文字列でも受け付ける）
	got = e.must(200, "DELETE", "/v1/instances/"+id+"?actor_id=u1&actor_role=user", nil)["instance"].(obj)
	if got["status"] != "deleting" {
		t.Fatalf("削除: %v", got)
	}
	j = e.mustClaim("w1", "destroy")
	e.mustComplete(j, "")
	inst = e.instance(id)
	if inst["status"] != "deleted" || inst["deleted_at"] == nil || inst["netbox_version"] != "4.2.1" {
		t.Fatalf("destroy 後: %v", inst)
	}
	waitFor(t, "instance_deleted", func() bool { return len(e.notifier.byTemplate("instance_deleted")) == 1 }, nil)
	m := e.notifier.byTemplate("instance_deleted")[0]
	if m.To != "u1@example.test" || m.IdempotencyKey != "tenant:"+id+":instance_deleted" || m.Data["netbox_id"] != "my-box" {
		t.Fatalf("instance_deleted が違う: %+v", m)
	}
	e.expectErr(409, "invalid_state", "DELETE", "/v1/instances/"+id, user("u1", nil))

	wantEvents := []string{"requested", "approved", "job_started", "job_succeeded", "plugins_changed",
		"job_started", "job_succeeded", "delete_requested", "job_started", "job_succeeded", "deleted"}
	if got := e.eventTypes(id); !reflect.DeepEqual(got, wantEvents) {
		t.Fatalf("履歴が違う:\n got %v\nwant %v", got, wantEvents)
	}
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	if ev[1].(obj)["actor_id"] != "admin1" || ev[1].(obj)["actor_role"] != "admin" || ev[2].(obj)["actor_role"] != "system" ||
		ev[4].(obj)["actor_role"] != "user" {
		t.Fatalf("履歴の操作者が違う: %v", ev)
	}

	// 削除後は同じ netbox_id を使える
	av = e.must(200, "GET", "/v1/netbox-ids/my-box/availability", nil)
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
	waitFor(t, "request_rejected", func() bool { return len(e.notifier.byTemplate("request_rejected")) == 1 }, nil)
	m := e.notifier.byTemplate("request_rejected")[0]
	if m.To != "u1@example.test" || m.Data["reason"] != "用途が不明です" || m.IdempotencyKey != "tenant:"+id+":request_rejected" {
		t.Fatalf("request_rejected: %+v", m)
	}
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/approve", obj{"actor_id": "admin1"})
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})

	// 却下されても、削除するまで netbox_id は空かない（削除済みでないため）
	e.expectErr(409, "netbox_id_taken", "POST", "/v1/instances", obj{"owner_id": "u2", "owner_email": "u2@example.test", "netbox_id": "rej-box"})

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
	if n := len(e.notifier.byTemplate("instance_deleted")); n != 0 {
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
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}}))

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
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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

// reconfigure が失敗して provisioner が元の構成に戻せたら、プラグインを戻して running にする
func TestReconfigureRolledBack(t *testing.T) {
	e := newEnv(t, envOpts{})
	id := e.create("u1", "rb-box", "netbox_bgp")["id"].(string)
	e.approve(id)
	e.mustComplete(e.mustClaim("w1", "provision"), "4.2.0")

	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_floorplan", "netbox_topology_views"}}))
	j := e.mustClaim("w1", "reconfigure")
	// retryable が真でも、巻き戻したなら再試行しない
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "プラグインが有効になりません", "retryable": true, "rolled_back": true}))
	inst := e.instance(id)
	if inst["status"] != "running" || !reflect.DeepEqual(inst["plugins"], []any{"netbox_bgp"}) || inst["last_error"] != "プラグインが有効になりません" {
		t.Fatalf("巻き戻し後: %v", inst)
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
		!reflect.DeepEqual(d["restored_plugins"], []any{"netbox_bgp"}) || d["rolled_back"] != true {
		t.Fatalf("巻き戻しの履歴: %v", last)
	}
	// 失敗したジョブは再試行の対象にならない（running なので retry は 409）
	e.expectErr(409, "invalid_state", "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})

	// 次の変更は普通に通り、成功すると last_error が消える
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_topology_views"}}))
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if inst := e.instance(id); inst["status"] != "running" || inst["last_error"] != nil || inst["last_rollback_at"] != nil ||
		!reflect.DeepEqual(inst["plugins"], []any{"netbox_topology_views"}) {
		t.Fatalf("次の変更: %v", inst)
	}

	// 巻き戻しにも失敗した（rolled_back なし）ときはこれまでどおり failed。retry で同じ組み合わせをやり直し、
	// そのやり直しが巻き戻されたら、最初の変更前の組み合わせに戻る
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp", "netbox_floorplan"}}))
	j = e.mustClaim("w1", "reconfigure")
	e.failJob(j, "w1", "戻せない", false)
	if inst := e.instance(id); inst["status"] != "failed" {
		t.Fatalf("巻き戻しの失敗: %v", inst)
	}
	e.must(200, "POST", "/v1/instances/"+id+"/retry", obj{"actor_id": "admin1"})
	j = e.mustClaim("w1", "reconfigure")
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "また失敗", "rolled_back": true}))
	if inst := e.instance(id); inst["status"] != "running" || !reflect.DeepEqual(inst["plugins"], []any{"netbox_topology_views"}) {
		t.Fatalf("retry 後の巻き戻し: %v", inst)
	}

	// provision の fail に rolled_back が付いていても無視する
	id2 := e.create("u1", "rb-box2")["id"].(string)
	e.approve(id2)
	j = e.mustClaim("w1", "provision")
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "x", "rolled_back": true}))
	if st := e.status(id2); st != "failed" {
		t.Fatalf("provision の rolled_back: %s", st)
	}
}

// MCP サーバーの付け外し：申請で外せる、プラグインの変更と同じ PUT と reconfigure で付け外しできる、巻き戻しで元に戻る
func TestMCPToggle(t *testing.T) {
	e := newEnv(t, envOpts{})
	inst := e.must(201, "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "owner_name": "利用者 u1",
		"netbox_id": "mcp-box", "plugins": []string{}, "mcp_enabled": false})["instance"].(obj)
	id := inst["id"].(string)
	if inst["mcp_enabled"] != false || inst["mcp_url"] != nil {
		t.Fatalf("外して申請: %v %v", inst["mcp_enabled"], inst["mcp_url"])
	}
	e.approve(id)
	j := e.mustClaim("w1", "provision")
	if j["instance"].(obj)["mcp_enabled"] != false {
		t.Fatalf("provision のジョブ: %v", j)
	}
	e.mustComplete(j, "4.2.0")

	// 稼働後に有効にする（プラグインはそのまま）
	got := e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}, "mcp_enabled": true}))["instance"].(obj)
	if got["status"] != "updating" || got["mcp_enabled"] != true || got["mcp_url"] != "http://mcp-box.naas.example.test:8080/mcp" {
		t.Fatalf("有効にする: %v", got)
	}
	j = e.mustClaim("w1", "reconfigure")
	if j["instance"].(obj)["mcp_enabled"] != true {
		t.Fatalf("reconfigure のジョブ: %v", j)
	}
	e.mustComplete(j, "")
	ev := e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	var changed obj
	for _, x := range ev {
		if x.(obj)["type"] == "plugins_changed" {
			changed = x.(obj)["detail"].(obj)
		}
	}
	if changed == nil || changed["old_mcp_enabled"] != false || changed["new_mcp_enabled"] != true {
		t.Fatalf("plugins_changed の履歴: %v", changed)
	}

	// 外す変更が巻き戻されたら、有効に戻る
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}, "mcp_enabled": false}))
	j = e.mustClaim("w1", "reconfigure")
	e.must(204, "POST", jobPath(j, "fail"), report(j, "w1", obj{"error": "起動しない", "rolled_back": true}))
	inst = e.instance(id)
	if inst["status"] != "running" || inst["mcp_enabled"] != true || !reflect.DeepEqual(inst["plugins"], []any{}) {
		t.Fatalf("巻き戻し後: %v", inst)
	}
	ev = e.must(200, "GET", "/v1/instances/"+id+"/events", nil)["items"].([]any)
	d := ev[len(ev)-1].(obj)["detail"].(obj)
	if d["restored_mcp_enabled"] != true || d["failed_mcp_enabled"] != false {
		t.Fatalf("巻き戻しの履歴: %v", d)
	}

	// 外す変更が成功すれば無効になり、mcp_url は null
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}, "mcp_enabled": false}))
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if inst = e.instance(id); inst["mcp_enabled"] != false || inst["mcp_url"] != nil {
		t.Fatalf("外したあと: %v", inst)
	}
	// plugins を省くと、プラグインは今のまま MCP サーバーだけが変わる
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	got = e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"mcp_enabled": true}))["instance"].(obj)
	if !reflect.DeepEqual(got["plugins"], []any{"netbox_bgp"}) || got["mcp_enabled"] != true {
		t.Fatalf("mcp だけの変更でプラグインが変わった: %v", got)
	}
	j = e.mustClaim("w1", "reconfigure")
	if !reflect.DeepEqual(j["instance"].(obj)["plugins"], []any{"netbox_bgp"}) {
		t.Fatalf("reconfigure のジョブ: %v", j)
	}
	e.mustComplete(j, "")
	// どちらも省くと 422
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{}))

	// カタログから消えたが入っているプラグインは、送られなくても外さない（送られても受け付ける）
	if _, err := e.db.Exec(`UPDATE instances SET plugins = '["netbox_retired", "netbox_bgp"]' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	got = e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_floorplan"}}))["instance"].(obj)
	if !reflect.DeepEqual(got["plugins"], []any{"netbox_floorplan", "netbox_retired"}) {
		t.Fatalf("カタログに無いプラグインが外れた: %v", got["plugins"])
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	got = e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_retired"}}))["instance"].(obj)
	if !reflect.DeepEqual(got["plugins"], []any{"netbox_retired"}) {
		t.Fatalf("送られたカタログに無いプラグイン: %v", got["plugins"])
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	// 入っていない、カタログにも無いものはこれまでどおり 422
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"nope"}}))

	// 型の違う値は 400（JSON として読めない）
	if code, _ := e.call("PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}, "mcp_enabled": "yes"})); code != 400 {
		t.Fatalf("mcp_enabled に文字列: %d", code)
	}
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

func TestConcurrentSameNetboxID(t *testing.T) {
	e := newEnv(t, envOpts{})
	const n = 12
	codes := make([]int, n)
	errs := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i], _ = e.call("POST", "/v1/instances", obj{
				"owner_id": fmt.Sprintf("u%d", i), "owner_email": fmt.Sprintf("u%d@example.test", i), "netbox_id": "race-box",
			})
			if codes[i] != 201 {
				_, out := e.call("GET", "/v1/netbox-ids/race-box/availability", nil)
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
	e.expectErr(409, "netbox_id_taken", "POST", "/v1/instances", obj{"owner_id": "ux", "owner_email": "ux@example.test", "netbox_id": "RACE-BOX"})
}

func TestQuota(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 3})
	ids := []string{}
	for i := range 3 {
		ids = append(ids, e.create("u1", fmt.Sprintf("q-box-%d", i))["id"].(string))
	}
	e.expectErr(409, "quota_exceeded", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "netbox_id": "q-box-x"})
	// 別の利用者は数えない
	e.create("u2", "q-box-u2")

	// rejected と deleted は数えない
	e.must(200, "POST", "/v1/instances/"+ids[0]+"/reject", obj{"actor_id": "admin1", "reason": "x"})
	e.create("u1", "q-box-3")
	e.expectErr(409, "quota_exceeded", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "netbox_id": "q-box-y"})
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
				"owner_id": "u9", "owner_email": "u9@example.test", "netbox_id": fmt.Sprintf("qc-box-%d", i),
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
				codes[i], _ = e.call("PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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
		if e.notifier.byTemplate("request_received")[0].IdempotencyKey != "tenant:"+id+":request_received" {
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
	if code, out := e.callAs("", "GET", "/v1/plugins", nil); code != 401 || errCode(out) != "unauthorized" {
		t.Fatalf("認証なし: %d %v", code, out)
	}
	if code, _ := e.callAs("", "GET", "/healthz", nil); code != 200 {
		t.Fatal("healthz")
	}
	if code, _ := e.callAs("", "GET", "/readyz", nil); code != 200 {
		t.Fatal("readyz")
	}

	// プラグイン一覧
	ps := e.must(200, "GET", "/v1/plugins", nil)["items"].([]any)
	if len(ps) != 4 {
		t.Fatalf("plugins: %v", ps)
	}
	p0 := ps[0].(obj)
	if p0["key"] != "netbox_topology_views" || p0["version"] != "4.2.1" || p0["name"] != "Topology Views" || p0["homepage"] == "" {
		t.Fatalf("plugins[0]: %v", p0)
	}
	if _, ok := p0["config"]; ok {
		t.Fatal("config は返さない")
	}

	// 空き状況
	for in, want := range map[string]any{"ab": "invalid_format", "www": "reserved", "a--b": "invalid_format", "good-one": nil, "Good-One": nil} {
		av := e.must(200, "GET", "/v1/netbox-ids/"+in+"/availability", nil)
		if av["reason"] != want {
			t.Errorf("availability(%s) = %v", in, av)
		}
	}

	// 申請の入力検査
	out := e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{
		"owner_id": "", "owner_email": "bad", "netbox_id": "-x-", "plugins": []string{"netbox_bgp", "nope"},
	})
	fields := out["error"].(obj)["fields"].(obj)
	for _, f := range []string{"owner_id", "owner_email", "netbox_id", "plugins"} {
		if _, ok := fields[f]; !ok {
			t.Errorf("fields に %s がない: %v", f, fields)
		}
	}
	out = e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "netbox_id": "admin"})
	if !strings.Contains(out["error"].(obj)["fields"].(obj)["netbox_id"].(string), "予約") {
		t.Fatalf("予約語のメッセージ: %v", out)
	}
	e.expectErr(422, "validation_failed", "POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "netbox_id": "ok-box", "note": strings.Repeat("あ", 2001)})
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
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/plugins", user("u1", nil))
	// 役割は必須（推測しない）
	e.expectErr(422, "validation_failed", "PUT", "/v1/instances/"+id+"/plugins", obj{"actor_id": "u1", "plugins": []string{}})
	e.expectErr(422, "validation_failed", "DELETE", "/v1/instances/"+id, obj{"actor_id": "u1"})
	// 所有者でない利用者は 403、管理者は所有者でなくてよい
	e.expectErr(403, "forbidden", "PUT", "/v1/instances/"+id+"/plugins", user("u2", obj{"plugins": []string{}}))
	e.expectErr(403, "forbidden", "DELETE", "/v1/instances/"+id, user("u2", nil))
	e.expectErr(422, "validation_failed", "DELETE", "/v1/instances/"+id, user(strings.Repeat("x", 65), nil))
	// 承認・却下・再試行は管理者だけ
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/approve", user("u1", nil))
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/reject", user("u1", nil))
	e.expectErr(403, "forbidden", "POST", "/v1/instances/"+id+"/retry", user("u1", nil))

	// 状態に合わない操作は 409 invalid_state
	e.expectErr(409, "invalid_state", "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{}}))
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
	if num(l["total"]) != 1 || l["items"].([]any)[0].(obj)["netbox_id"] != "other-box" {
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
	code, out := u("POST", "/v1/instances", obj{"owner_id": "u1", "owner_email": "u1@example.test", "netbox_id": "tok-box", "plugins": []string{}})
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
	for _, path := range []string{"/v1/instances", "/v1/plugins", "/v1/stats"} {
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
	if code, out := u("PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}})); code != 200 {
		t.Fatalf("user-portal のプラグイン変更: %d %v", code, out)
	}
	e.mustComplete(e.mustClaim("w1", "reconfigure"), "")
	if code, out := u("DELETE", "/v1/instances/"+id+"?actor_id=u1&actor_role=user", nil); code != 200 {
		t.Fatalf("user-portal の削除: %d %v", code, out)
	}
	if code, out := e.callAs("wrong", "GET", "/v1/plugins", nil); code != 401 || errCode(out) != "unauthorized" {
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
	for _, ps := range [][]string{{"netbox_bgp"}, {"netbox_topology_views"}, {}} {
		e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": ps}))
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

// 「削除済みでない netbox_id が一意」を DB 側でも保証していること
func TestDBUniqueConstraint(t *testing.T) {
	e := newEnv(t, envOpts{})
	ins := func(id, status string) error {
		_, err := e.db.Exec(`INSERT INTO instances (id, netbox_id, owner_id, owner_email, owner_name, status, plugins, note, created_at, updated_at)
			VALUES (?, 'uniq-box', 'u', 'u@example.test', '', ?, '[]', '', NOW(6), NOW(6))`, id, status)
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
			t.Fatalf("作った順に取り出さない: step %d got %v", step, j["instance"].(obj)["netbox_id"])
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
	e.must(200, "PUT", "/v1/instances/"+ids[0]+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
	e.must(200, "PUT", "/v1/instances/"+ids[1]+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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
func (e *env) running(owner, netboxID string) string {
	e.t.Helper()
	id := e.create(owner, netboxID)["id"].(string)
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
	waitFor(t, "instance_expiring（10 日）", func() bool { return len(e.notifier.byTemplate("instance_expiring")) == 1 }, nil)
	m := e.notifier.byTemplate("instance_expiring")[0]
	wantDate := exp.In(time.FixedZone("JST", 9*3600))
	if m.To != "u1@example.test" || num(m.Data["days_left"]) != 10 || m.Data["netbox_id"] != "exp-box" || m.Data["name"] != "利用者 u1" ||
		m.Data["url"] != "http://exp-box.naas.example.test:8080" || m.Data["portal_url"] != "https://naas.example.test/instances/"+id ||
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
	waitFor(t, "instance_extended", func() bool { return len(e.notifier.byTemplate("instance_extended")) == 1 }, nil)
	me := e.notifier.byTemplate("instance_extended")[0]
	d2 := exp2.In(time.FixedZone("JST", 9*3600))
	if me.Data["expires_at"] != fmt.Sprintf("%d年%d月%d日", d2.Year(), int(d2.Month()), d2.Day()) || me.Data["netbox_id"] != "exp-box" || me.Data["name"] != "利用者 u1" {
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
	waitFor(t, "instance_expiring（3 日）", func() bool { return len(e.notifier.byTemplate("instance_expiring")) == 2 }, nil)
	if m := e.notifier.byTemplate("instance_expiring")[1]; num(m.Data["days_left"]) != 2 {
		t.Fatalf("3 日の段階: %+v", m)
	}
	e.clock.Advance(36 * time.Hour)
	e.expire()
	waitFor(t, "instance_expiring（1 日）", func() bool { return len(e.notifier.byTemplate("instance_expiring")) == 3 }, nil)
	if m := e.notifier.byTemplate("instance_expiring")[2]; num(m.Data["days_left"]) != 1 {
		t.Fatalf("1 日の段階: %+v", m)
	}
	e.expire()
	time.Sleep(300 * time.Millisecond)
	if n := len(e.notifier.byTemplate("instance_expiring")); n != 3 {
		t.Fatalf("同じ段階の通知が重なった: %d", n)
	}

	// 期限切れ：updating の間は待ち、running に戻ったら destroy を積む
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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
	waitFor(t, "instance_expired", func() bool { return len(e.notifier.byTemplate("instance_expired")) == 1 }, nil)
	if n := len(e.notifier.byTemplate("instance_deleted")); n != 0 {
		t.Fatalf("期限切れの削除で instance_deleted を送った: %d", n)
	}
	if mx := e.notifier.byTemplate("instance_expired")[0]; mx.Data["netbox_id"] != "exp-box" || mx.Data["name"] != "利用者 u1" {
		t.Fatalf("instance_expired: %+v", mx)
	}
}

// failed のインスタンスも期限で消える。構築に一度も成功していないものには期限がない
func TestExpiryFailed(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	id := e.running("u1", "expf-box")
	e.must(200, "PUT", "/v1/instances/"+id+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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
	waitFor(t, "instance_deleted", func() bool { return len(e.notifier.byTemplate("instance_deleted")) == 1 }, nil)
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
	waitFor(t, "instance_deleted 2 通", func() bool { return len(e.notifier.byTemplate("instance_deleted")) == 2 }, nil)
}

// failed_job_type は failed のときだけ。一覧の並び順（sort）
func TestFailedJobTypeAndSort(t *testing.T) {
	e := newEnv(t, envOpts{maxPerUser: 10})
	fjt := func(id string) any { return e.instance(id)["failed_job_type"] }
	p := e.create("u1", "fj-prov")["id"].(string)
	e.approve(p)
	e.failJob(e.mustClaim("w1", "provision"), "w1", "x", false)
	r := e.running("u1", "fj-reconf")
	e.must(200, "PUT", "/v1/instances/"+r+"/plugins", user("u1", obj{"plugins": []string{"netbox_bgp"}}))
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
	out := e.expectErr(422, "validation_failed", "GET", "/v1/instances?sort=netbox_id", nil)
	if _, ok := out["error"].(obj)["fields"].(obj)["sort"]; !ok {
		t.Fatalf("fields.sort がない: %v", out)
	}
}
