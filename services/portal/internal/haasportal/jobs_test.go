package haasportal_test

import (
	"net/http"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
)

// 構築ジョブのログは管理者ポータルだけに出す。HaaS の利用者ポータルには経路も導線も無い。
func TestJobLogsAreNotReachable(t *testing.T) {
	e := loggedIn(t)
	for _, p := range []string{"/jobs/" + fakeupstream.HJobOffice, "/jobs/" + fakeupstream.HJobOffice + "/logs/status",
		"/haas/jobs/" + fakeupstream.HJobOffice, "/haas/jobs/" + fakeupstream.HJobOffice + "/logs/status", inst(fakeupstream.HOffice, "/jobs")} {
		e.c.Get(p).Expect(t, http.StatusNotFound)
		e.c.GetJSON(p).Expect(t, http.StatusNotFound)
	}
	r := e.c.Get(inst(fakeupstream.HOld, "")).Expect(t, http.StatusOK)
	r.NotContains(t, `data-testid="job-history"`, "/jobs/", "ログを見る")
	for _, c := range e.h.CallsTo("/jobs") {
		t.Errorf("haas user portal asked haas-tenant: %s", c)
	}
}
