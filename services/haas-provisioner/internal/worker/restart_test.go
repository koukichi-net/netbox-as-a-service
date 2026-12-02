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

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// provisioned は id のテナントを構築し、コンテナを 1 時間前に作ったものにして、docker の呼び出しの記録を空にする。
func (e *env) provisioned(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if ft := e.runJobs(t, job("provision", id, dnsA)); len(ft.completed) != 1 {
			t.Fatalf("provision %s: %+v", id, ft.failed)
		}
	}
	e.docker.mu.Lock()
	e.docker.calls = nil
	e.docker.startedAt = time.Now().Add(-time.Hour)
	e.docker.mu.Unlock()
	e.probes = nil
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
			if a == "-a" || strings.ContainsAny(a, "*?") || strings.Contains(a, "naas-t-") ||
				(strings.Contains(a, "haas-t-") && a != project && a != file) {
				t.Errorf("forbidden argument %q in %s", a, joined)
			}
			if a == "--all" && c[5] != "ps" {
				t.Errorf("--all outside compose ps: %s", joined)
			}
		}
	}
}

// restart は、そのテナントのプロジェクトだけを stop → start し、headscale が healthy になるのを待って complete する。
// config.yaml、compose、Traefik の設定、運営用の API キーは書き換えず、api_key も返さない。
func TestRestart(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme", "acme-b")
	dir := filepath.Join(e.cfg.StateDir, "acme")
	file := filepath.Join(dir, "compose.yaml")
	before := map[string]string{}
	for _, p := range []string{file, filepath.Join(dir, "config", "config.yaml"), filepath.Join(dir, "api_key.json"),
		filepath.Join(e.cfg.TraefikDynamicDir, "haas-tenant-acme.yml")} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		before[p] = string(b)
	}
	sent := len(e.notifier.sent)

	ft := e.runJobs(t, job("restart", "acme", dnsA))
	if len(ft.completed) != 1 || len(ft.failed) != 0 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	if r := ft.completed[0]; r.HeadscaleVersion != "0.29.8" || r.HeadscaleImage != testImageRef || r.APIKey != "" {
		t.Errorf("result = %+v", r)
	}
	assertOnlyProject(t, e.docker, "haas-t-acme", file)
	// 止めてから起動し、版を読む。作り直し、取得、API キーの確認、消すことはしない
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,exec" {
		t.Errorf("compose subcommands = %s\n%s", got, e.docker.joinedCalls())
	}
	if strings.Contains(e.docker.joinedCalls(), "apikeys") {
		t.Error("restart touched the api keys")
	}
	for p, b := range before {
		if got, _ := os.ReadFile(p); string(got) != b {
			t.Errorf("%s changed by restart", p)
		}
	}
	if len(e.notifier.sent) != sent || len(e.probes) != 0 {
		t.Errorf("restart sent messages or probed: %d %v", len(e.notifier.sent)-sent, e.probes)
	}
	if e.w.lockCount() != 0 {
		t.Errorf("locks left: %d", e.w.lockCount())
	}
}

// 不正な ID と、状態の無い ID（ほかのテナントの ID に前方一致するものを含む）は、docker を呼ばずに再試行なしで失敗する。
func TestRestartInvalidIDs(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	ids := []string{"../etc", "", "ACME", "Acme", strings.Repeat("a", 31), "ac", "acme-", "-acme", "ac--me",
		"acme/../acme-b", "acme_b", "acme*", "acm", "acme-b", "haas-t-acme", "naas-t-acme"}
	var jobs []*clients.Job
	for i, id := range ids {
		j := job("restart", id, dnsA)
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
	if args := e.docker.joinedCalls(); args != "" {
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
		{"no container", func(e *env) { e.docker.gone = true }, "instance acme: containers not found on this host"},
		{"compose file removed", func(e *env) { os.Remove(filepath.Join(e.cfg.StateDir, "acme", "compose.yaml")) }, "instance acme: compose file not found on this host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.provisioned(t, "acme")
			tc.prepare(e)
			ft := e.runJobs(t, job("restart", "acme", dnsA))
			if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, tc.want) ||
				!strings.Contains(ft.failed[0].Error, "ask the owner to delete the instance and apply again, or restore it on the host by hand") {
				t.Fatalf("failed = %+v", ft.failed)
			}
			if sub := e.docker.subcommands(); len(sub) != 0 {
				t.Errorf("docker compose %v was called", sub)
			}
		})
	}
	e := newEnv(t)
	ft := e.runJobs(t, job("restart", "never", dnsA))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || e.docker.joinedCalls() != "" {
		t.Fatalf("failed=%+v docker:\n%s", ft.failed, e.docker.joinedCalls())
	}
}

// 起動し直した headscale が再起動を繰り返したら、待たずに fail（再試行あり）。止まったままではないので起動は試みない。
func TestRestartCrashLoopFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	e.docker.mu.Lock()
	e.docker.badHashes[e.docker.running] = true
	e.docker.mu.Unlock()
	e.cfg.HealthTimeout = time.Minute
	start := time.Now()
	ft := e.runJobs(t, job("restart", "acme", dnsA))
	if time.Since(start) > 5*time.Second {
		t.Errorf("waited %s", time.Since(start))
	}
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "headscale is restarting") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// healthy にならなければ fail（再試行あり）。
func TestRestartWaitHealthyTimeout(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	e.cfg.HealthTimeout = 200 * time.Millisecond
	e.docker.health = "starting"
	ft := e.runJobs(t, job("restart", "acme", dnsA))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "timed out waiting for headscale to become healthy") {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

// start が失敗したら、止まったままのコンテナを起動し直してから fail する（再試行あり）。エラー文の秘密は伏せる。
func TestRestartStartFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	key := e.apiKeyOf(t, "acme")
	e.docker.startErr = errors.New("boom " + oidcSecret + " " + key)
	e.docker.startFails = 1
	ft := e.runJobs(t, job("restart", "acme", dnsA))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable {
		t.Fatalf("failed = %+v", ft.failed)
	}
	msg := ft.failed[0].Error
	if !strings.Contains(msg, "compose start: boom") || strings.Contains(msg, oidcSecret) || strings.Contains(msg, key) || strings.Contains(msg, "also failed") {
		t.Errorf("error = %s", msg)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start,start" {
		t.Errorf("compose subcommands = %s", got)
	}
	if e.docker.stopped {
		t.Error("container was left stopped")
	}
}

// stop が失敗しても、止まったコンテナを起動し直してから fail する。起動し直しも失敗したら、その旨を足す。
func TestRestartStopFails(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	e.docker.stopErr = errors.New("stop timed out")
	e.docker.startErr = errors.New("cannot start")
	ft := e.runJobs(t, job("restart", "acme", dnsA))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "compose stop: stop timed out") ||
		!strings.Contains(ft.failed[0].Error, "starting the stopped containers also failed") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if got := strings.Join(e.docker.subcommands(), ","); got != "stop,start" {
		t.Errorf("compose subcommands = %s", got)
	}
}

// 停止（SIGTERM）で中断したら release で返し、起動し直しは試みない（やり直しで起動し直す）。
func TestRestartShutdownReleases(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "acme")
	e.docker.stopBlock = true
	e.docker.stopStarted = make(chan struct{}, 1)
	ft := newFakeTenant(job("restart", "acme", dnsA))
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

// ジョブのログ：段階 restart（compose の出力）→ wait_healthy（起動し直したコンテナのログ）の順に届き、秘密は出ない。
// コンテナは作り直さない（Created は古いまま、StartedAt だけ新しい）が、起動し直したものとしてログを追う。
func TestJobLogRestart(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "logs-r")
	key := e.apiKeyOf(t, "logs-r")
	e.docker.followOut = func(string) []string {
		return []string{
			`headscale-1  | 2026-12-01T00:00:00.000000000Z {"level":"info","message":"starting","oidc_client_secret":"` + oidcSecret + `"}`,
			"headscale-1  | 2026-12-01T00:00:01.000000000Z api key " + key + " tokens " + testProvisionerToken + " " + testInternalToken,
		}
	}
	lt := newLogTenant(job("restart", "logs-r", dnsA))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（restart、1 回目の試行）",
		"stage restart を始める", "対象は compose のプロジェクト haas-t-logs-r のサービス headscale だけ",
		"docker compose stop", " Container haas-t-logs-r-headscale-1  Stopped",
		"docker compose start", " Container haas-t-logs-r-headscale-1  Started",
		"stage restart が終わった（",
		"stage wait_healthy を始める", `{"level":"info","message":"starting","oidc_client_secret":***}`, "api key *** tokens *** ***",
		"stage wait_healthy が終わった（",
		"ジョブが終わった（",
	)
	for _, l := range lines {
		switch {
		case l.Source == joblog.SourceCompose && l.Stage != "restart":
			t.Errorf("compose line = %+v", l)
		case l.Stream == joblog.StreamContainer && (l.Stage != "wait_healthy" || l.Source != "headscale"):
			t.Errorf("container line = %+v", l)
		}
		for _, bad := range []string{"stage image", "stage up", "stage route", "stage api_key", "stage notify"} {
			if strings.HasPrefix(l.Message, bad) {
				t.Errorf("unexpected stage line: %s", l.Message)
			}
		}
	}
	all := strings.Join(bodies, "\n")
	for _, s := range []string{oidcSecret, key, key[23:], testProvisionerToken, testInternalToken} {
		if strings.Contains(all, s) {
			t.Errorf("secret %q leaked into the job log", s[:4])
		}
	}
	if active, total := e.docker.followCounts(); active != 0 || total == 0 {
		t.Errorf("followers active=%d total=%d", active, total)
	}
}

// ジョブのログ：失敗したときは、段階 restart の失敗、起動し直し（recover）、ジョブの失敗の順に残る。
func TestJobLogRestartFailure(t *testing.T) {
	e := newEnv(t)
	e.provisioned(t, "logs-f")
	e.docker.startErr = errors.New("cannot start")
	e.docker.startFails = 1
	lt := newLogTenant(job("restart", "logs-f", dnsA))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines,
		"stage restart を始める", "docker compose stop", "docker compose start", "stage restart が失敗した（",
		"stage recover を始める", "再起動が失敗したので、止まったままのコンテナ（headscale）を起動する",
		"止まったままのコンテナを起動した", "stage recover が終わった（",
		"ジョブが失敗した（", "compose start: cannot start",
	)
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
	e.provisioned(t, "otel-r")
	t.Setenv(telemetry.EndpointEnv, coll.URL)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Shutdown(context.Background())
	j := job("restart", "otel-r", dnsA)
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
	for _, bad := range []string{"stage up", "stage image", "stage route", "stage api_key", "config.render", "compose.render", "traefik.render", "state.write"} {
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
