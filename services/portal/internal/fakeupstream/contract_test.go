package fakeupstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
)

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// 偽の tenant の instance は、tenant の応答の見本（api/testdata）と同じ項目を返す。
func TestInstanceMatchesTenantSample(t *testing.T) {
	b, err := os.ReadFile("../api/testdata/instance_failed.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Instance map[string]any `json:"instance"`
	}
	if err := json.Unmarshal(b, &sample); err != nil {
		t.Fatal(err)
	}
	want := strings.Join(keys(sample.Instance), ",")
	f := New(Tokens{TenantAdmin: "t"}, "example.test", "")
	f.Seed()
	for id := range f.Instances {
		raw, err := json.Marshal(f.Instances[id])
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		// active_job_type は処理中のときだけ返す（tenant も無ければ省く）
		checkActiveJobType(t, id, m)
		delete(m, "active_job_type")
		if got := strings.Join(keys(m), ","); got != want {
			t.Fatalf("%s:\n got  %s\n want %s", id, got, want)
		}
		if m["status"] != "failed" && m["failed_job_type"] != nil {
			t.Errorf("%s: failed_job_type は failed のときだけ: %v", id, m["failed_job_type"])
		}
	}
}

func TestFakeMatchesTenantBehavior(t *testing.T) {
	f := New(Tokens{TenantAdmin: "t"}, "example.test", "")
	f.Seed()
	srv := httptest.NewServer(f)
	defer srv.Close()
	do := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer t")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(res.Body).Decode(&m)
		return res.StatusCode, m
	}
	// 存在しない ID の履歴は 404
	if st, _ := do("GET", "/v1/instances/nope/events", ""); st != 404 {
		t.Errorf("events of unknown: %d", st)
	}
	// retry の戻り先は失敗したジョブの種類で決まる
	for id, want := range map[string]string{"01JINST00000000000EDGELABX": "provisioning", "01JINST00000000000LABFUKUO": "updating"} {
		st, m := do("POST", "/v1/instances/"+id+"/retry", `{"actor_id":"a"}`)
		if st != 200 || m["instance"].(map[string]any)["status"] != want {
			t.Errorf("retry %s: %d %v", id, st, m)
		}
	}
	// failed も延長できる状態に入る
	f.Mu(func() {
		in := f.Instances["01JINST000000000000LABNARA"]
		in.Status, in.FailedJobType = "failed", "reconfigure"
	})
	if _, m := do("GET", "/v1/instances/01JINST000000000000LABNARA", ""); m["instance"].(map[string]any)["extendable"] != true {
		t.Errorf("failed should be extendable: %v", m)
	}
	// 一覧の並び順
	_, m := do("GET", "/v1/instances?status=pending&sort=created_at_asc", "")
	items := m["items"].([]any)
	if items[0].(map[string]any)["netbox_id"] != "campus-net" {
		t.Errorf("oldest first: %v", items[0].(map[string]any)["netbox_id"])
	}
	if st, _ := do("GET", "/v1/instances?sort=bogus", ""); st != 422 {
		t.Errorf("bad sort: %d", st)
	}
	// 削除の理由
	_, m = do("DELETE", "/v1/instances/01JINST00000000000LABTOKYO?actor_id=a&actor_role=admin", "")
	if m["instance"].(map[string]any)["delete_reason"] != "admin" {
		t.Errorf("delete_reason: %v", m)
	}
}

// checkActiveJobType は、active_job_type が処理中（approved、provisioning、updating、deleting）のときだけあることを確かめる。
func checkActiveJobType(t *testing.T, id string, m map[string]any) {
	t.Helper()
	want := map[string]string{"approved": "provision", "provisioning": "provision", "updating": "reconfigure", "deleting": "destroy"}[m["status"].(string)]
	got, has := m["active_job_type"]
	if want == "" && has {
		t.Errorf("%s: %v のときに active_job_type がある: %v", id, m["status"], got)
	}
	if want != "" && got != want {
		t.Errorf("%s: active_job_type = %v, want %s", id, got, want)
	}
}
