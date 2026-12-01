package fakeupstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// docs/job-log-design.md 3.2 と 3.4 の項目（api.Job と api.JobLogLine も同じ名前で読む）。
const (
	jobKeys  = "attempts,created_at,finished_at,id,instance_id,started_at,status,type"
	lineKeys = "attempt,level,message,seq,source,stage,stream,ts"
)

func getAs(t *testing.T, h http.Handler, token, path string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

// 偽の tenant と haas-tenant のジョブの API は、設計書の形を返し、利用者ポータルのトークンでは 403。
func TestJobAPIShapeAndTokens(t *testing.T) {
	f := New(Tokens{TenantUser: "u", TenantAdmin: "a"}, "example.test", "")
	f.Seed()
	h := NewHaaS(HaaSTokens{User: "hu", Admin: "ha"}, "example.test")
	h.Seed()
	for _, c := range []struct {
		h           http.Handler
		user, admin string
		job, inst   string
	}{{f, "u", "a", JobEdge, "01JINST00000000000EDGELABX"}, {h, "hu", "ha", HJobOld, HOld}} {
		code, m := getAs(t, c.h, c.admin, "/v1/jobs/"+c.job+"/logs?after=2&limit=3")
		if code != 200 {
			t.Fatalf("logs: %d %v", code, m)
		}
		if got := strings.Join(keys(m["job"].(map[string]any)), ","); got != jobKeys {
			t.Errorf("job keys %s", got)
		}
		lines := m["lines"].([]any)
		if len(lines) != 3 || m["next_after"].(float64) != 5 || m["more"] != true {
			t.Errorf("paging: %d %v %v", len(lines), m["next_after"], m["more"])
		}
		l := lines[0].(map[string]any)
		if got := strings.Join(keys(l), ","); got != lineKeys || l["seq"].(float64) != 3 || !strings.HasSuffix(l["ts"].(string), "Z") {
			t.Errorf("line %v", l)
		}
		code, m = getAs(t, c.h, c.admin, "/v1/instances/"+c.inst+"/jobs")
		if code != 200 || len(m["items"].([]any)) == 0 {
			t.Errorf("instance jobs: %d %v", code, m)
		}
		for _, bad := range []string{"?after=-1", "?limit=0", "?limit=1001", "?after=x"} {
			if code, _ := getAs(t, c.h, c.admin, "/v1/jobs/"+c.job+"/logs"+bad); code != 422 {
				t.Errorf("%s: %d", bad, code)
			}
		}
		if code, _ := getAs(t, c.h, c.admin, "/v1/jobs/nope/logs"); code != 404 {
			t.Errorf("missing job: %d", code)
		}
		for _, p := range []string{"/v1/jobs/" + c.job + "/logs", "/v1/instances/" + c.inst + "/jobs"} {
			if code, _ := getAs(t, c.h, c.user, p); code != 403 {
				t.Errorf("user token %s: %d", p, code)
			}
		}
	}
}

// tenant と同じく、本文の合計 1MiB でも打ち切って more を返す。< と & はエスケープしない。
func TestJobLogsByteLimit(t *testing.T) {
	f := New(Tokens{TenantAdmin: "a"}, "example.test", "")
	lines := make([]LogLine, 1000)
	for i := range lines {
		lines[i] = LogLine{Stream: "container", Source: "netbox", Level: "info", Message: strings.Repeat("<&", 1000)}
	}
	f.AddJob(Job{ID: "01JJOBBIG", InstanceID: "x", Type: "provision", Status: "succeeded", Attempts: 1, Lines: lines})
	req := httptest.NewRequest(http.MethodGet, "/v1/jobs/01JJOBBIG/logs?limit=1000", nil)
	req.Header.Set("Authorization", "Bearer a")
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req)
	var m struct {
		Lines     []map[string]any `json:"lines"`
		NextAfter int64            `json:"next_after"`
		More      bool             `json:"more"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if want := MaxLogBytes / 2000; len(m.Lines) != want || !m.More || m.NextAfter != int64(want) {
		t.Errorf("lines %d more %v next %d, want %d", len(m.Lines), m.More, m.NextAfter, want)
	}
	if !strings.Contains(w.Body.String(), `"<&<&`) {
		t.Error("< and & are escaped")
	}
	if a := m.Lines[0]["attempt"]; a != float64(1) {
		t.Errorf("attempt %v", a)
	}
}
