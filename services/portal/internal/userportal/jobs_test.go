package userportal_test

import (
	"net/http"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
)

// 構築ジョブのログは管理者ポータルだけに出す（docs/job-log-design.md 1 章）。利用者ポータルには経路も導線も無い。
func TestJobLogsAreNotReachable(t *testing.T) {
	e := loggedIn(t)
	for _, p := range []string{"/jobs/" + fakeupstream.JobTokyo, "/jobs/" + fakeupstream.JobTokyo + "/logs/status",
		"/haas/jobs/" + fakeupstream.HJobOffice, "/instances/" + running + "/jobs"} {
		e.c.Get(p).Expect(t, http.StatusNotFound)
		e.c.GetJSON(p).Expect(t, http.StatusNotFound)
	}
	// 自分のインスタンスの詳細にも、ジョブの履歴やログへのリンクを出さない
	r := e.c.Get("/instances/"+running).Expect(t, http.StatusOK)
	r.NotContains(t, `data-testid="job-history"`, "/jobs/", "ログを見る")
	e.c.Get("/instances/"+failed).Expect(t, http.StatusOK).NotContains(t, "/jobs/", "ログを見る")
	for _, c := range e.f.CallsTo("/v1/jobs/") {
		t.Errorf("user portal asked tenant: %s", c)
	}
	for _, c := range e.f.CallsTo("/v1/instances/" + running + "/jobs") {
		t.Errorf("user portal asked tenant: %s", c)
	}
}
