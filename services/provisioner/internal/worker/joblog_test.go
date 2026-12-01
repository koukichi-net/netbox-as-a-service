package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/catalog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/telemetry"
)

const (
	testProvisionerToken = "prov-token-0123456789"
	testInternalToken    = "internal-token-0123456789"
)

// logTenant は httptest で動かす tenant の偽物（claim、heartbeat、complete、fail、release、logs）。
// ジョブを 1 件だけ渡し、届いた要求を順に控える。
type logTenant struct {
	mu        sync.Mutex
	job       *clients.Job
	claimed   bool
	ops       []string // 届いた要求（"logs"、"complete" など）の順
	bodies    []string // logs の本文（そのまま）
	lines     []joblog.Line
	logStatus int // 0 なら 204
	done      chan string
}

func newLogTenant(j *clients.Job) *logTenant {
	j.LeaseID = "lease-1"
	j.Attempts = 1
	return &logTenant{job: j, done: make(chan string, 10)}
}

func (lt *logTenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Authorization") != "Bearer "+testProvisionerToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if r.URL.Path == "/v1/jobs/claim" {
		if lt.claimed {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		lt.claimed = true
		json.NewEncoder(w).Encode(map[string]any{"job": lt.job})
		return
	}
	op := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	lt.ops = append(lt.ops, op)
	var in struct {
		WorkerID string        `json:"worker_id"`
		LeaseID  string        `json:"lease_id"`
		Lines    []joblog.Line `json:"lines"`
	}
	json.Unmarshal(body, &in)
	if in.LeaseID != lt.job.LeaseID || r.URL.Path != "/v1/jobs/"+lt.job.ID+"/"+op {
		w.WriteHeader(http.StatusConflict)
		return
	}
	switch op {
	case "logs":
		lt.bodies = append(lt.bodies, string(body))
		if lt.logStatus != 0 {
			w.WriteHeader(lt.logStatus)
			io.WriteString(w, `{"error":{"code":"x","message":"x"}}`)
			return
		}
		if len(in.Lines) == 0 || len(in.Lines) > 200 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		lt.lines = append(lt.lines, in.Lines...)
	case "complete", "fail", "release":
		lt.done <- op
	}
	w.WriteHeader(http.StatusNoContent)
}

func (lt *logTenant) snapshot() (ops []string, lines []joblog.Line, bodies []string) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return append([]string(nil), lt.ops...), append([]joblog.Line(nil), lt.lines...), append([]string(nil), lt.bodies...)
}

// runLogJob は httptest の tenant と本物の clients.Tenant でジョブを 1 件流し、報告（complete・fail・release）を待つ。
// whileRunning があれば、ジョブを流している間に呼ぶ（戻ったら Run を止める）。
func (e *env) runLogJob(t *testing.T, lt *logTenant, whileRunning func(stop context.CancelFunc)) string {
	t.Helper()
	srv := httptest.NewServer(lt)
	t.Cleanup(srv.Close)
	e.cfg.ProvisionerAPIToken = testProvisionerToken
	e.cfg.InternalAPIToken = testInternalToken
	e.w.Tenant = clients.NewTenant(srv.URL, testProvisionerToken)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	if whileRunning != nil {
		whileRunning(cancel)
	}
	var op string
	select {
	case op = <-lt.done:
	case <-time.After(15 * time.Second):
		t.Fatal("job did not finish")
	}
	cancel()
	<-done
	return op
}

// readStateJSON は STATE_DIR/<id>/<name> の JSON を読む（compose ファイルのパスから求める）。
func readStateJSON(file, name string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), name))
	if err == nil {
		json.Unmarshal(b, &out)
	}
	return out
}

// secretOutput は、テナントの秘密をすべて含む出力の行を作る（伏せる処理の試験用）。
func secretOutput(prefix string) func(file string) []string {
	return func(file string) []string {
		sec := readStateJSON(file, "secrets.json")
		admin := readStateJSON(file, "admin.json")
		return []string{
			prefix + "2026-12-01T00:00:00.000Z booting with SECRET_KEY " + sec["secret_key"],
			prefix + "2026-12-01T00:00:00.000Z booting with SECRET_KEY " + sec["secret_key"], // 出し直された行（重ねない）
			strings.Replace(prefix, "netbox", "postgres", 1) + "connecting with " + sec["postgres_password"],
			prefix + "\x1b[31mredis " + sec["redis_password"] + "\x1b[0m pepper " + sec["api_token_pepper"],
			prefix + "admin password is " + admin["password"],
			prefix + "Authorization: Bearer nbt_abcdef.0123456789 token " + testProvisionerToken + " " + testInternalToken,
		}
	}
}

func messages(lines []joblog.Line) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.Message)
	}
	return out
}

// assertOrder は、wants の各要素で始まる行が、この順に現れることを確かめる。
func assertOrder(t *testing.T, lines []joblog.Line, wants ...string) {
	t.Helper()
	i := 0
	for _, l := range lines {
		if i < len(wants) && strings.HasPrefix(l.Message, wants[i]) {
			i++
		}
	}
	if i < len(wants) {
		t.Errorf("line %q not found in order; got:\n%s", wants[i], strings.Join(messages(lines), "\n"))
	}
}

func (f *fakeDocker) followCounts() (active, total int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.followers, f.followed
}

// 構築の段階の行、compose の出力、コンテナのログが、順に tenant に届く。秘密は 1 つも出ない。追うプロセスは残らない。
func TestJobLogProvision(t *testing.T) {
	e := newEnv(t)
	e.docker.upOut = func(file string) []string {
		return []string{" Container naas-t-logs-a-postgres-1  Creating", " Container naas-t-logs-a-postgres-1  Started",
			" Network password=" + readStateJSON(file, "secrets.json")["redis_password"]}
	}
	e.docker.followOut = secretOutput("netbox-1  | ")
	lt := newLogTenant(job("provision", "logs-a"))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	ops, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（provision、1 回目の試行）",
		"stage image を始める", "stage image が終わった（",
		"stage up を始める", "docker compose up（プラグイン []", " Container naas-t-logs-a-postgres-1  Creating", " Container naas-t-logs-a-postgres-1  Started",
		"stage wait_healthy を始める", "booting with SECRET_KEY ***", "stage wait_healthy が終わった（",
		"stage verify_plugins を始める", "stage verify_plugins が終わった（",
		"stage up が終わった（",
		"stage admin を始める", "stage admin が終わった（",
		"stage route を始める", "stage route が終わった（",
		"stage notify を始める", "stage notify が終わった（",
		"ジョブが終わった（",
	)
	var compose, container int
	for _, l := range lines {
		switch {
		case l.Source == joblog.SourceCompose:
			compose++
			if l.Stage != "up" || l.Stream != joblog.StreamStep || l.Level != joblog.LevelInfo {
				t.Errorf("compose line = %+v", l)
			}
		case l.Stream == joblog.StreamContainer:
			container++
			if l.Stage != "wait_healthy" || (l.Source != "netbox" && l.Source != "postgres") {
				t.Errorf("container line = %+v", l)
			}
		case l.Stream != joblog.StreamStep || l.Source != "":
			t.Errorf("step line = %+v", l)
		}
		if l.TS.IsZero() || strings.ContainsAny(l.Message, "\x1b\n") {
			t.Errorf("bad line %+v", l)
		}
		// --timestamps の時刻は ts に使い、本文からは除く
		if strings.HasPrefix(l.Message, "booting") && !l.TS.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("container ts = %v", l.TS)
		}
		if strings.HasPrefix(l.Message, "2026-") {
			t.Errorf("timestamp left in the message: %q", l.Message)
		}
	}
	if compose != 3 || container != 5 {
		t.Errorf("compose=%d container=%d", compose, container)
	}

	// 秘密は 1 つも送らない（送った本文のどこにも無い）
	dir, _ := e.w.Store.Dir("logs-a")
	sec := readStateJSON(filepath.Join(dir, "compose.yaml"), "secrets.json")
	e.docker.mu.Lock()
	adminPassword := e.docker.adminPassword
	e.docker.mu.Unlock()
	secrets := []string{sec["postgres_password"], sec["redis_password"], sec["secret_key"], sec["api_token_pepper"],
		adminPassword, testProvisionerToken, testInternalToken, "nbt_abcdef"}
	all := strings.Join(bodies, "\n")
	for _, s := range secrets {
		if len(s) < 4 {
			t.Fatalf("secret not generated: %q", s)
		}
		if strings.Contains(all, s) {
			t.Errorf("secret %q leaked into the job log", s[:4])
		}
	}

	// 追うプロセスは残らない。送るのは complete の前に済んでいる
	if active, total := e.docker.followCounts(); active != 0 || total == 0 {
		t.Errorf("followers active=%d total=%d", active, total)
	}
	if len(ops) < 2 || ops[len(ops)-1] != "complete" || ops[len(ops)-2] != "logs" {
		t.Errorf("ops = %v", ops)
	}
}

// healthy を待ちきれずに失敗したとき：追うのは止まり、エラー文に付けたログの末尾がコンテナの行として残り、
// エラー文は level=error で残る（付けたログは重ねない）。
func TestJobLogFailure(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = 300 * time.Millisecond
	e.docker.healthOverride["netbox"] = "starting"
	e.docker.followOut = func(string) []string { return []string{"netbox-1  | still starting"} }
	lt := newLogTenant(job("provision", "logs-b"))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines,
		"stage wait_healthy を始める", "still starting", "stage wait_healthy が失敗した（",
		"netbox のログの末尾（エラー文に付けたもの）", "netbox log line",
		"stage up が失敗した（",
		"ジョブが失敗した（", "timed out waiting for the tenant to become healthy",
	)
	for _, l := range lines {
		if strings.Contains(l.Message, "--- netbox logs ---") {
			t.Errorf("attached logs are recorded twice: %+v", l)
		}
		if l.Message == "netbox log line" && (l.Stream != joblog.StreamContainer || l.Source != "netbox" || l.Stage != "up") {
			t.Errorf("tail line = %+v", l)
		}
		// 再試行するかは tenant が決めるので、provisioner は書かない
		if strings.HasPrefix(l.Message, "ジョブが失敗した") && (l.Level != joblog.LevelError || strings.Contains(l.Message, "再試行")) {
			t.Errorf("failure line = %+v", l)
		}
	}
	if active, _ := e.docker.followCounts(); active != 0 {
		t.Errorf("%d followers left", active)
	}
}

// ログを送れなくても（tenant の 5xx、409）、ジョブは失敗にならない。
func TestJobLogSendFailureDoesNotFailJob(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusConflict, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newEnv(t)
			lt := newLogTenant(job("provision", "logs-c"))
			lt.logStatus = status
			start := time.Now()
			if op := e.runLogJob(t, lt, nil); op != "complete" {
				t.Fatalf("op = %s", op)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
}

// 停止で中断したとき：追うのは止まり、残りの行を送ってから release する。
func TestJobLogInterrupted(t *testing.T) {
	e := newEnv(t)
	e.docker.healthOverride["netbox"] = "starting"
	lt := newLogTenant(job("provision", "logs-d"))
	op := e.runLogJob(t, lt, func(stop context.CancelFunc) {
		deadline := time.Now().Add(5 * time.Second)
		for {
			if active, _ := e.docker.followCounts(); active > 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("follower did not start")
			}
			time.Sleep(5 * time.Millisecond)
		}
		stop()
	})
	if op != "release" {
		t.Fatalf("op = %s", op)
	}
	ops, lines, _ := lt.snapshot()
	if len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1].Message, "provisioner を止めるので") || ops[len(ops)-1] != "release" {
		t.Errorf("ops=%v last=%q", ops, messages(lines))
	}
	if active, _ := e.docker.followCounts(); active != 0 {
		t.Errorf("%d followers left", active)
	}
}

// 段階の途中でパニックしても、追うのは止まる（defer で止める）。
func TestFollowLogsStopsOnPanic(t *testing.T) {
	e := newEnv(t)
	rec := joblog.New(context.Background(), nil, joblog.Options{})
	defer rec.Close()
	ctx := joblog.WithRecorder(context.Background(), rec)
	func() {
		defer func() { recover() }()
		f := startLogFollower(ctx, (&task{w: e.w, id: "p"}).compose(""), time.Time{})
		defer f.stop()
		f.update([]dockercli.ServiceState{{Service: "a", ID: "c-a"}, {Service: "b", ID: "c-b"}}, nil)
		for {
			if active, _ := e.docker.followCounts(); active == 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		panic("boom")
	}()
	if active, _ := e.docker.followCounts(); active != 0 {
		t.Errorf("%d followers left", active)
	}
}

// reconfigure の巻き戻しも記録する。
func TestJobLogRollback(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-e"))
	e.docker.missingPlugins["netbox_bgp"] = true
	lt := newLogTenant(job("reconfigure", "logs-e", "netbox_bgp"))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（reconfigure、",
		"stage verify_plugins が失敗した（",
		"stage rollback を始める", "reconfigure が失敗したので、前の構成（プラグイン [], mcp=false）に戻す",
		"stage up を始める", "stage up が終わった（", "前の構成に戻した", "stage rollback が終わった（",
		"ジョブが失敗した（",
	)
	for _, l := range lines {
		if strings.HasPrefix(l.Message, "ジョブが失敗した") && !strings.HasSuffix(l.Message, "）。再試行しても直らない失敗として返す。前の構成に戻した") {
			t.Errorf("failure line = %q", l.Message)
		}
	}
}

// destroy では compose down の出力を、段階 down として記録する。
func TestJobLogDestroy(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-f"))
	lt := newLogTenant(job("destroy", "logs-f"))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines, "ジョブを始める（destroy、", "stage down を始める", "stage down が終わった（", "ジョブが終わった（")
}

// ログを送る呼び出しには span を作らない（ジョブのトレースに入るのは complete の呼び出しだけ）。
func TestJobLogNoSpans(t *testing.T) {
	var mu sync.Mutex
	names := map[string]int{}
	coll := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/traces" {
			b, _ := io.ReadAll(r.Body)
			var req coltracepb.ExportTraceServiceRequest
			if err := proto.Unmarshal(b, &req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			mu.Lock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						names[s.Name]++
					}
				}
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer coll.Close()
	t.Setenv(telemetry.EndpointEnv, coll.URL)
	tel, err := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer tel.Shutdown(context.Background())

	e := newEnv(t)
	lt := newLogTenant(job("provision", "logs-g"))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	ops, _, _ := lt.snapshot()
	logs := 0
	for _, op := range ops {
		if op == "logs" {
			logs++
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if logs == 0 || names["POST tenant"] != 1 || names["job provision"] != 1 {
		t.Errorf("logs requests=%d spans=%v", logs, names)
	}
}

// tenant の応答を、記録係の扱い（以後送らない、半分に分ける、捨てる、送り直す）に読み替える。
func TestJobLogSendError(t *testing.T) {
	api := func(status int) error { return &clients.APIError{Status: status} }
	cases := []struct {
		err  error
		want error
	}{
		{fmt.Errorf("%w: x", clients.ErrLockLost), joblog.ErrStop},
		{api(http.StatusNotFound), joblog.ErrStop},
		{api(http.StatusRequestEntityTooLarge), joblog.ErrTooLarge},
		{api(http.StatusBadRequest), joblog.ErrRejected},
		{api(http.StatusTooManyRequests), nil},
		{api(http.StatusInternalServerError), nil},
	}
	for _, c := range cases {
		got := jobLogSendError(c.err)
		if c.want == nil {
			if errors.Is(got, joblog.ErrStop) || errors.Is(got, joblog.ErrRejected) || errors.Is(got, joblog.ErrTooLarge) {
				t.Errorf("%v -> %v, want a retryable error", c.err, got)
			}
			continue
		}
		if !errors.Is(got, c.want) {
			t.Errorf("%v -> %v, want %v", c.err, got, c.want)
		}
	}
	if jobLogSendError(nil) != nil {
		t.Error("nil")
	}
}

// コンテナのログは、このジョブで作ったか起動し直したコンテナのものだけを、up を始めてから追う。作り直さないコンテナは追わない。
func TestJobLogOnlyRestartedContainers(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-h"))
	e.docker.stale["postgres"] = true
	e.docker.stale["redis"] = true
	e.docker.followOut = func(string) []string {
		return []string{"netbox-1  | 2026-12-01T00:00:00Z netbox line", "postgres-1  | 2026-12-01T00:00:00Z user@example.com connected from 192.0.2.1"}
	}
	e.docker.mu.Lock()
	e.docker.followedServices = nil
	e.docker.mu.Unlock()
	lt := newLogTenant(job("reconfigure", "logs-h"))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	for _, l := range lines {
		if strings.Contains(l.Message, "connected from") {
			t.Errorf("logs of a container that was not restarted were recorded: %+v", l)
		}
	}
	assertOrder(t, lines, "stage wait_healthy を始める", "netbox line", "stage wait_healthy が終わった（")
	e.docker.mu.Lock()
	services := slices.Clone(e.docker.followedServices)
	slices.Sort(services) // 追い始める順は決まらない
	followed := strings.Join(services, ",")
	e.docker.mu.Unlock()
	if followed != "netbox,netbox-worker" {
		t.Errorf("followed = %s", followed)
	}
	if !strings.Contains(e.docker.allArgs(), "logs --follow --timestamps --no-color --since ") {
		t.Error("--since is not passed")
	}
}

// 作り直していないサービスで失敗したときは、ログの末尾を付けない（エラー文にも、ジョブのログにも）。
func TestJobLogNoTailForStaleService(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-i"))
	e.cfg.HealthTimeout = 300 * time.Millisecond
	e.docker.stale["netbox"] = true
	e.docker.healthOverride["netbox"] = "starting"
	lt := newLogTenant(job("reconfigure", "logs-i"))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines, "netbox のコンテナはこのジョブで作り直しも起動し直しもしていないので、ログの末尾は付けない")
	if strings.Contains(strings.Join(bodies, "\n"), "netbox log line") {
		t.Error("tail of a container that was not restarted was recorded")
	}
}

// container の上限（4000 行）に達していても、失敗したときのログの末尾は別枠で残る。
func TestJobLogTailBeyondContainerQuota(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = 2 * time.Second
	e.docker.healthOverride["netbox"] = "starting"
	many := make([]string, 0, 4100)
	for i := range 4100 {
		many = append(many, fmt.Sprintf("netbox-1  | 2026-12-01T00:00:%02d.%06dZ line %d", i/1000, i, i))
	}
	e.docker.followOut = func(string) []string { return many }
	lt := newLogTenant(job("provision", "logs-j"))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	containers := 0
	for _, l := range lines {
		if l.Stream == joblog.StreamContainer && strings.HasPrefix(l.Message, "line ") {
			containers++
		}
	}
	if containers != joblog.DefaultMaxContainerLines {
		t.Errorf("container lines = %d", containers)
	}
	assertOrder(t, lines, "コンテナのログが上限（4000 行）に達したので、以降は記録しない",
		"netbox のログの末尾（エラー文に付けたもの）", "netbox log line", "ジョブが失敗した（")
	for _, l := range lines {
		if strings.Contains(l.Message, "--- netbox logs ---") {
			t.Errorf("tail recorded twice: %q", l.Message)
		}
	}
}

// 同じサービスのログで、すでに記録した行（同じ時刻と本文、出し直された古い行）は除く。
func TestLogDedup(t *testing.T) {
	var d logDedup
	t0 := time.Date(2026, 12, 1, 0, 0, 10, 0, time.UTC)
	steps := []struct {
		ts   time.Time
		line string
		seen bool
	}{
		{t0, "a", false},
		{t0, "b", false}, // 同じ時刻の別の行は残す
		{t0, "a", true},
		{t0.Add(time.Second), "c", false},
		{t0.Add(-500 * time.Millisecond), "late but close", false}, // 少し前の時刻は、まだ見ていない行なら残す
		{t0.Add(-time.Minute), "old re-emitted", true},
		{time.Time{}, "no timestamp", false},
		{time.Time{}, "no timestamp", false}, // 時刻が無い行は除かない
	}
	for i, s := range steps {
		if got := d.seen(s.ts, s.line); got != s.seen {
			t.Errorf("step %d (%q): seen = %v", i, s.line, got)
		}
	}
}

// カタログにあるすべてのプラグインの設定の秘密を伏せる（このジョブで頼まれていないプラグインのものも）。
func TestJobLogCatalogPluginSecrets(t *testing.T) {
	e := newEnv(t)
	cat, err := catalog.Parse([]byte(`plugins:
  - key: netbox_bgp
    name: BGP
    package: netbox-bgp==0.20.2
  - key: netbox_other
    name: Other
    package: netbox-other==1.0.0
    config:
      api_token: plugin-token-value
`))
	if err != nil {
		t.Fatal(err)
	}
	e.w.Catalog = cat
	e.docker.followOut = func(string) []string { return []string{"netbox-1  | 2026-12-01T00:00:00Z token plugin-token-value"} }
	lt := newLogTenant(job("provision", "logs-n", "netbox_bgp"))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines, "token ***")
	if strings.Contains(strings.Join(bodies, "\n"), "plugin-token-value") {
		t.Error("plugin secret leaked")
	}
}
