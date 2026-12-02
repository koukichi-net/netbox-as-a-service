package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/telemetry"
)

// provisioned は id のテナントを構築し（mcp なら MCP サーバーも）、docker の呼び出しの記録を空にする。
func (e *env) provisioned(t *testing.T, mcp bool, ids ...string) {
	t.Helper()
	for _, id := range ids {
		j := job("provision", id)
		j.Instance.MCPEnabled = mcp
		if ft := e.runJobs(t, j); len(ft.completed) != 1 {
			t.Fatalf("provision %s: %+v", id, ft.failed)
		}
	}
	e.docker.mu.Lock()
	e.docker.calls, e.docker.stdins = nil, nil
	e.docker.mu.Unlock()
}

func restartJob(id string, mcp bool) *clients.Job {
	j := job("restart", id)
	j.Instance.MCPEnabled = mcp
	return j
}

// subcommands は compose の呼び出しのサブコマンド（ps と logs を除く）を順に返す。
func (f *fakeDocker) subcommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if len(c) > 5 && c[0] == "compose" && c[5] != "ps" && c[5] != "logs" {
			out = append(out, c[5])
		}
	}
	return out
}

// assertOnlyProject は、docker の呼び出しがすべて project（と compose ファイル file）だけを対象にしていることを確かめる。
// compose はプロジェクト名とファイルを必ず付け、compose 以外は compose ps で得たコンテナの inspect だけ。ほかのプロジェクト名、
// -a、ワイルドカードは 1 つも無い（compose ps --all はそのプロジェクトの止まったコンテナも含める指定）。
func assertOnlyProject(t *testing.T, f *fakeDocker, project, file string) {
	t.Helper()
	f.mu.Lock()
	calls := slices.Clone(f.calls)
	f.mu.Unlock()
	if len(calls) == 0 {
		t.Fatal("docker was not called")
	}
	for _, c := range calls {
		joined := strings.Join(c, " ")
		switch {
		case c[0] == "compose":
			if len(c) < 6 || c[1] != "--project-name" || c[2] != project || c[3] != "--file" || c[4] != file {
				t.Errorf("compose call without the project and file: %s", joined)
			}
			if c[5] == "ps" && joined != "compose --project-name "+project+" --file "+file+" ps --all --format json" {
				t.Errorf("unexpected ps: %s", joined)
			}
		case len(c) > 4 && c[0] == "container" && c[1] == "inspect":
			for _, id := range c[4:] {
				if !strings.HasPrefix(id, "c-") {
					t.Errorf("inspect of a container not listed by compose ps: %s", joined)
				}
			}
		default:
			t.Errorf("docker call outside the project: %s", joined)
		}
		for _, a := range c {
			if a == "-a" || strings.ContainsAny(a, "*?") || (strings.Contains(a, "naas-t-") && a != project && a != file) {
				t.Errorf("forbidden argument %q in %s", a, joined)
			}
			if a == "--all" && c[5] != "ps" {
				t.Errorf("--all outside compose ps: %s", joined)
			}
		}
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// restart は、そのテナントのプロジェクトだけを stop → start し、起動を確かめて complete する。設定も秘密も書き換えない。
func TestRestart(t *testing.T) {
	e := newEnv(t)
	// ID が前方一致するほかのテナント（ptest-r と ptest-rr）を並べておく
	e.provisioned(t, true, "ptest-r", "ptest-rr")
	dir, _ := e.w.Store.Dir("ptest-r")
	file := filepath.Join(dir, "compose.yaml")
	traefik := filepath.Join(e.cfg.TraefikDynamicDir, "tenant-ptest-r.yml")
	before := map[string]string{}
	for _, p := range []string{file, traefik, filepath.Join(dir, "secrets.json"), filepath.Join(dir, "netbox.env"), filepath.Join(dir, "image.json")} {
		before[p] = readFile(t, p)
	}
	sent := len(e.notifier.sent)

	ft := e.runJobs(t, restartJob("ptest-r", true))
	if len(ft.completed) != 1 || len(ft.failed) != 0 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	if r := ft.completed[0]; r.NetboxVersion != "4.7.6" || r.NetboxImage != "naas-netbox:4.7.6-aaaaaaaaaaaa" {
		t.Errorf("result = %+v", r)
	}
	assertOnlyProject(t, e.docker, "naas-t-ptest-r", file)
	// 止めてから起動し、版を読む。作り直し、取得、消すことはしない
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,exec" {
		t.Errorf("compose subcommands = %s\n%s", got, e.docker.allArgs())
	}
	if !strings.Contains(e.docker.allArgs(), "compose --project-name naas-t-ptest-r --file "+file+" stop --timeout 30\n") {
		t.Errorf("stop args:\n%s", e.docker.allArgs())
	}
	for p, b := range before {
		if readFile(t, p) != b {
			t.Errorf("%s changed by restart", p)
		}
	}
	if len(e.notifier.sent) != sent {
		t.Error("restart sent a message")
	}
	if e.w.lockCount() != 0 {
		t.Errorf("locks left: %d", e.w.lockCount())
	}
}

// MCP サーバーの有無は保存してある compose（今の構成）で決める。無いテナントでは mcp を待たない。
func TestRestartWithoutMCP(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-n")
	e.docker.healthOverride["mcp"] = "unhealthy" // 見ないので関係しない
	ft := e.runJobs(t, restartJob("ptest-n", false))
	if len(ft.completed) != 1 {
		t.Fatalf("failed=%+v", ft.failed)
	}
}

// 不正な ID と、状態の無い ID（ほかのテナントの ID に前方一致するものを含む）は、docker を呼ばずに再試行なしで失敗する。
func TestRestartInvalidIDs(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-a")
	ids := []string{"../etc", "", "PTEST-A", "ptest-A", strings.Repeat("a", 31), "ab", "ptest-a-", "-ptest-a", "ptest--a",
		"ptest-a/../ptest-b", "ptest_a", "ptest-a*", "ptest", "ptest-", "naas-t-ptest-a", "ptest-ab"}
	var jobs []*clients.Job
	for i, id := range ids {
		j := restartJob(id, false)
		j.ID = "job-restart-" + string(rune('a'+i))
		jobs = append(jobs, j)
	}
	ft := e.runJobs(t, jobs...)
	if len(ft.failed) != len(ids) || len(ft.completed) != 0 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	for _, f := range ft.failed {
		if f.Retryable {
			t.Errorf("should not be retryable: %+v", f)
		}
	}
	if args := e.docker.allArgs(); args != "" {
		t.Errorf("docker called for invalid ids:\n%s", args)
	}
}

// コンテナや compose ファイルがホストに無ければ、構築し直さず、止めも起動もせずに、再試行しても直らない失敗にする。
func TestRestartContainersMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(e *env)
		want    string
	}{
		{"no containers", func(e *env) { e.docker.noContainers = true }, "instance ptest-m: containers not found on this host"},
		{"one missing", func(e *env) { e.docker.gone["postgres"] = true }, "instance ptest-m: containers (postgres) not found on this host"},
		{"mcp missing", func(e *env) { e.docker.gone["mcp"] = true }, "containers (mcp) not found"},
		{"compose file removed", func(e *env) {
			dir, _ := e.w.Store.Dir("ptest-m")
			os.Remove(filepath.Join(dir, "compose.yaml"))
		}, "instance ptest-m: compose file not found on this host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.provisioned(t, true, "ptest-m")
			tc.prepare(e)
			ft := e.runJobs(t, restartJob("ptest-m", true))
			if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, tc.want) ||
				!strings.Contains(ft.failed[0].Error, "ask the owner to delete the instance and apply again, or restore it on the host by hand") {
				t.Fatalf("failed = %+v", ft.failed)
			}
			if sub := e.docker.subcommands(); len(sub) != 0 {
				t.Errorf("docker compose %v was called", sub)
			}
			if strings.Contains(e.docker.allArgs(), " up ") {
				t.Error("restart must not provision again")
			}
		})
	}
	// 構築していない（状態の無い）インスタンスも同じく、docker を呼ばない
	e := newEnv(t)
	ft := e.runJobs(t, restartJob("ptest-none", false))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || e.docker.allArgs() != "" ||
		!strings.Contains(ft.failed[0].Error, "instance ptest-none: state (secrets) not found on this host") ||
		!strings.Contains(ft.failed[0].Error, "ask the owner to delete the instance and apply again, or restore it on the host by hand") {
		t.Fatalf("failed=%+v docker:\n%s", ft.failed, e.docker.allArgs())
	}
}

// 起動を確かめられなければ fail（再試行あり）。止まったままのコンテナは無いので、起動し直しは試みない。
func TestRestartWaitHealthyFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, true, "ptest-h")
	e.cfg.HealthTimeout = 300 * time.Millisecond
	e.docker.healthOverride["netbox"] = "starting"
	ft := e.runJobs(t, restartJob("ptest-h", true))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "timed out waiting for the tenant to become healthy") ||
		!strings.Contains(ft.failed[0].Error, "--- netbox logs ---") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// 起動のあとで止まったコンテナ（netbox-worker が exited）があれば、待たずに fail し、そのインスタンスの分だけ起動を試みる。
func TestRestartWaitFailureStartsStopped(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-x")
	e.docker.stateOverride["netbox-worker"] = "exited"
	ft := e.runJobs(t, restartJob("ptest-x", false))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "netbox-worker container exited") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,start" {
		t.Errorf("compose subcommands = %s", got)
	}
	dir, _ := e.w.Store.Dir("ptest-x")
	assertOnlyProject(t, e.docker, "naas-t-ptest-x", filepath.Join(dir, "compose.yaml"))
}

// start が失敗したら、止まったままのコンテナを起動し直してから fail する（再試行あり）。エラー文の秘密は伏せる。
func TestRestartStartFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-s")
	sec, _ := e.w.Store.LoadSecrets("ptest-s")
	e.docker.startErr = errors.New("boom: password " + sec.PostgresPassword + " rejected")
	e.docker.startFails = 1
	ft := e.runJobs(t, restartJob("ptest-s", false))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable {
		t.Fatalf("failed = %+v", ft.failed)
	}
	msg := ft.failed[0].Error
	if !strings.Contains(msg, "compose start: boom") || strings.Contains(msg, sec.PostgresPassword) || !strings.Contains(msg, "[REDACTED]") ||
		strings.Contains(msg, "also failed") {
		t.Errorf("error = %s", msg)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,start" {
		t.Errorf("compose subcommands = %s", got)
	}
	e.docker.mu.Lock()
	stopped := e.docker.stopped
	e.docker.mu.Unlock()
	if stopped {
		t.Error("containers were left stopped")
	}

	// 起動し直しも失敗したら、その旨をエラー文に足す
	e.docker.startFails = 0
	ft = e.runJobs(t, restartJob("ptest-s", false))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "starting the stopped containers also failed") {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

// stop が失敗しても、止まったコンテナを起動し直してから fail する。
func TestRestartStopFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-p")
	e.docker.stopErr = errors.New("stop timed out")
	ft := e.runJobs(t, restartJob("ptest-p", false))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "compose stop: stop timed out") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// 停止（SIGTERM）で中断したら release で返し、起動し直しは試みない（やり直しで起動し直す）。
func TestRestartShutdownReleases(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-q")
	e.docker.stopBlock = true
	e.docker.stopStarted = make(chan struct{}, 1)
	ft := newFakeTenant(restartJob("ptest-q", false))
	e.w.Tenant = ft
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	select {
	case <-e.docker.stopStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("stop not started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
	if len(ft.completed) != 0 || len(ft.failed) != 0 || len(ft.released) != 1 {
		t.Errorf("completed=%v failed=%v released=%v", ft.completed, ft.failed, ft.released)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// 同じインスタンスのジョブは 1 つずつ（restart の stop が終わるまで、次の restart は始まらない）。
func TestRestartSerializedPerInstance(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "ptest-l")
	second := restartJob("ptest-l", false)
	second.ID += "-2"
	ft := e.runJobs(t, restartJob("ptest-l", false), second)
	if len(ft.completed) != 2 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,exec,stop,start,exec" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// ジョブのログ：段階 restart（compose の出力）→ wait_healthy（起動し直したコンテナのログ）の順に届き、秘密は出ない。
// コンテナは作り直さない（Created は古いまま、StartedAt だけ新しい）が、起動し直したものとしてログを追う。
func TestJobLogRestart(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, true, "logs-r")
	e.docker.oldCreated = true
	e.docker.followOut = secretOutput("netbox-1  | ")
	e.docker.mu.Lock()
	e.docker.followedServices = nil
	e.docker.mu.Unlock()
	lt := newLogTenant(restartJob("logs-r", true))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（restart、1 回目の試行）",
		"stage restart を始める", "対象は compose のプロジェクト naas-t-logs-r のサービス netbox, netbox-worker, postgres, redis, mcp だけ",
		"docker compose stop", " Container naas-t-logs-r-netbox-1  Stopped",
		"docker compose start", " Container naas-t-logs-r-postgres-1  Started",
		"stage restart が終わった（",
		"stage wait_healthy を始める", "booting with SECRET_KEY ***", "stage wait_healthy が終わった（",
		"ジョブが終わった（",
	)
	for _, l := range lines {
		switch {
		case l.Source == joblog.SourceCompose && l.Stage != "restart":
			t.Errorf("compose line = %+v", l)
		case l.Stream == joblog.StreamContainer && (l.Stage != "wait_healthy" || (l.Source != "netbox" && l.Source != "postgres")):
			t.Errorf("container line = %+v", l)
		}
		for _, bad := range []string{"stage image", "stage up", "stage route", "stage verify_plugins"} {
			if strings.HasPrefix(l.Message, bad) {
				t.Errorf("unexpected stage line: %s", l.Message)
			}
		}
	}
	e.docker.mu.Lock()
	followed := slices.Sorted(slices.Values(e.docker.followedServices))
	e.docker.mu.Unlock()
	if strings.Join(followed, ",") != "mcp,netbox,netbox-worker,postgres,redis" {
		t.Errorf("followed = %v", followed)
	}
	dir, _ := e.w.Store.Dir("logs-r")
	sec := readStateJSON(filepath.Join(dir, "compose.yaml"), "secrets.json")
	all := strings.Join(bodies, "\n")
	for _, s := range []string{sec["postgres_password"], sec["redis_password"], sec["secret_key"], sec["api_token_pepper"], testProvisionerToken, testInternalToken} {
		if len(s) < 4 || strings.Contains(all, s) {
			t.Errorf("secret %q leaked into the job log", s)
		}
	}
	if active, _ := e.docker.followCounts(); active != 0 {
		t.Errorf("%d followers left", active)
	}
}

// ジョブのログ：失敗したときは、段階 restart の失敗、起動し直し（recover）、ジョブの失敗の順に残る。
func TestJobLogRestartFailure(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, false, "logs-f")
	e.docker.startErr = errors.New("cannot start")
	e.docker.startFails = 1
	lt := newLogTenant(restartJob("logs-f", false))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines,
		"stage restart を始める", "docker compose stop", "docker compose start", "stage restart が失敗した（",
		"stage recover を始める", "再起動が失敗したので、止まったままのコンテナ（netbox, netbox-worker, postgres, redis）を起動する",
		"止まったままのコンテナを起動した", "stage recover が終わった（",
		"ジョブが失敗した（", "compose start: cannot start",
	)
	for _, l := range lines {
		if strings.HasPrefix(l.Message, "stage wait_healthy") {
			t.Errorf("wait_healthy must not run after a failed start: %s", l.Message)
		}
	}
}

// トレース：job restart の根の span と、段階 restart、wait_healthy の span に job.kind=restart が付く。
func TestRestartTraceAttributes(t *testing.T) {
	var mu sync.Mutex
	var reqs []*coltracepb.ExportTraceServiceRequest
	coll := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			mu.Lock()
			reqs = append(reqs, &req)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer coll.Close()

	e := newEnv(t)
	e.provisioned(t, false, "otel-r")
	t.Setenv(telemetry.EndpointEnv, coll.URL)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Shutdown(context.Background())
	j := restartJob("otel-r", false)
	if ft := e.runJobs(t, j); len(ft.completed) != 1 {
		t.Fatalf("failed=%+v", ft.failed)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	names := map[string]bool{}
	for _, req := range reqs {
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					names[s.Name] = true
					got := map[string]string{}
					for _, kv := range s.Attributes {
						got[kv.Key] = kv.Value.GetStringValue()
					}
					if got["job.kind"] != "restart" || got["job.id"] != j.ID {
						t.Errorf("%q に job.kind=restart / job.id がない: %v", s.Name, got)
					}
				}
			}
		}
	}
	for _, want := range []string{"job restart", "stage restart", "stage wait_healthy"} {
		if !names[want] {
			t.Errorf("span %q がない（あるもの: %v）", want, names)
		}
	}
	for _, bad := range []string{"stage up", "stage image", "stage route", "compose.render", "traefik.render", "state.write"} {
		if names[bad] {
			t.Errorf("restart で span %q を作った", bad)
		}
	}
}

// メトリクスの種類のラベルに restart が入る（知らない種類は other）。
func TestJobKind(t *testing.T) {
	for in, want := range map[string]string{"provision": "provision", "reconfigure": "reconfigure", "restart": "restart", "destroy": "destroy", "reboot": "other", "": "other"} {
		if got := jobKind(in); got != want {
			t.Errorf("jobKind(%q) = %q, want %q", in, got, want)
		}
	}
}
