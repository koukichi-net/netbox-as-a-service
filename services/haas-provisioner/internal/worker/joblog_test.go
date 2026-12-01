package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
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
	failError string // fail の error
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
		// user_config は YAML（JSON を含む）の文字列で渡す（[]byte のままだと base64 になる）
		b, _ := json.Marshal(lt.job)
		var j map[string]any
		json.Unmarshal(b, &j)
		j["instance"].(map[string]any)["user_config"] = string(lt.job.Instance.UserConfig)
		json.NewEncoder(w).Encode(map[string]any{"job": j})
		return
	}
	op := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	lt.ops = append(lt.ops, op)
	var in struct {
		WorkerID string        `json:"worker_id"`
		LeaseID  string        `json:"lease_id"`
		Lines    []joblog.Line `json:"lines"`
		Error    string        `json:"error"`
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
		if op == "fail" {
			lt.failError = in.Error
		}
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

// ログを送れなくても（tenant の 5xx、409）、ジョブは失敗にならない。
func TestJobLogSendFailureDoesNotFailJob(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusConflict, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newEnv(t)
			lt := newLogTenant(job("provision", "logs-c", ""))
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
	e.cfg.HealthTimeout = time.Minute
	e.docker.health = "starting"
	lt := newLogTenant(job("provision", "logs-d", ""))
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

// ログを送る呼び出しには span を作らない（ジョブのトレースに入る haas-tenant の呼び出しは complete だけ）。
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
	lt := newLogTenant(job("provision", "logs-g", ""))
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
	if logs == 0 || names["POST haas-tenant"] != 1 || names["job provision"] != 1 {
		t.Errorf("logs requests=%d spans=%v", logs, names)
	}
}

// apiKeyOf は STATE_DIR に保存した運営用の API キーを返す。
func (e *env) apiKeyOf(t *testing.T, id string) string {
	t.Helper()
	var rec struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(e.readState(t, id, "api_key.json")), &rec); err != nil || rec.Key == "" {
		t.Fatalf("api key: %v", err)
	}
	return rec.Key
}

// 構築の段階の行、compose の出力、コンテナのログが、順に haas-tenant に届く。秘密（OIDC のクライアントシークレット、
// 運営用の API キー、鍵、運営のトークン）は 1 つも出ない。追うプロセスは残らない。
func TestJobLogProvision(t *testing.T) {
	e := newEnv(t)
	e.docker.upOut = func(string) []string {
		return []string{" Container haas-t-logs-a-headscale-1  Recreate", " Container haas-t-logs-a-headscale-1  Started"}
	}
	e.docker.followOut = func(string) []string {
		return []string{
			`headscale-1  | 2026-12-01T00:00:00.000000000Z {"level":"info","message":"starting","oidc_client_secret":"` + oidcSecret + `"}`,
			"headscale-1  | 2026-12-01T00:00:01.000000000Z noise key privkey:0123456789abcdef0123456789abcdef",
			"headscale-1  | 2026-12-01T00:00:02.000000000Z \x1b[32mpreauth hskey-auth-AbCdEfGhIjKl-zzzzzzzz\x1b[0m secret " + oidcSecret,
			"headscale-1  | 2026-12-01T00:00:03.000000000Z tokens " + testProvisionerToken + " " + testInternalToken,
		}
	}
	lt := newLogTenant(job("provision", "logs-a", dnsA))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	ops, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（provision、1 回目の試行）",
		"stage image を始める", "stage image が終わった（",
		"stage up を始める", "docker compose up（イメージ ", " Container haas-t-logs-a-headscale-1  Recreate", " Container haas-t-logs-a-headscale-1  Started",
		"stage wait_healthy を始める", `{"level":"info","message":"starting","oidc_client_secret":***}`,
		"noise key privkey:***", "preauth hskey-auth-*** secret ***",
		"stage wait_healthy が終わった（",
		"stage up が終わった（",
		"stage api_key を始める", "stage api_key が終わった（",
		"stage route を始める", "stage route が終わった（",
		"stage notify を始める", "stage notify が終わった（",
		"ジョブが終わった（",
	)
	var compose, container int
	for _, l := range lines {
		switch {
		case l.Source == joblog.SourceCompose:
			compose++
			if l.Stage != "up" || l.Stream != joblog.StreamStep {
				t.Errorf("compose line = %+v", l)
			}
		case l.Stream == joblog.StreamContainer:
			container++
			if l.Stage != "wait_healthy" || l.Source != "headscale" || l.TS.Before(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) ||
				l.TS.After(time.Date(2026, 12, 1, 0, 0, 3, 0, time.UTC)) || strings.HasPrefix(l.Message, "2026-") {
				t.Errorf("container line = %+v", l)
			}
		}
	}
	if compose != 2 || container != 4 {
		t.Errorf("compose=%d container=%d", compose, container)
	}
	if len(ops) < 2 || ops[len(ops)-1] != "complete" || ops[len(ops)-2] != "logs" {
		t.Errorf("ops = %v", ops)
	}

	// reconfigure：保存してある API キーと、前の設定のクライアントシークレットも伏せる（新しい設定に OIDC が無くても）
	key := e.apiKeyOf(t, "logs-a")
	e.docker.followOut = func(string) []string {
		return []string{"headscale-1  | api key " + key, "headscale-1  | old secret " + oidcSecret, "headscale-1  | key without prefix " + key[23:]}
	}
	lt2 := newLogTenant(job("reconfigure", "logs-a", dnsB))
	if op := e.runLogJob(t, lt2, nil); op != "complete" {
		t.Fatalf("reconfigure op = %s", op)
	}
	_, lines2, bodies2 := lt2.snapshot()
	assertOrder(t, lines2, "ジョブを始める（reconfigure、", "stage wait_healthy を始める", "api key ***", "old secret ***", "key without prefix ***", "ジョブが終わった（")

	all := strings.Join(append(bodies, bodies2...), "\n")
	for _, s := range []string{oidcSecret, key, key[23:], testProvisionerToken, testInternalToken, "0123456789abcdef0123456789abcdef", "zzzzzzzz"} {
		if strings.Contains(all, s) {
			t.Errorf("secret %q leaked into the job log", s[:4])
		}
	}
	if active, total := e.docker.followCounts(); active != 0 || total < 2 {
		t.Errorf("followers active=%d total=%d", active, total)
	}
}

// 起動に失敗したとき：追うのは止まり、エラー文に付けたログの末尾がコンテナの行として残り、
// エラー文は level=error で残る（付けたログは重ねない）。
func TestJobLogFailure(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = time.Minute
	m, _ := stack.ParseUserConfig([]byte(dnsA))
	body, _ := stack.BuildConfig(m, stack.FixedParams{ServerURL: "https://logs-b.haas.example.com", TrustedProxy: e.cfg.TraefikTenantEdgeIP})
	e.docker.badHashes[stack.ConfigHash(body)] = true
	e.docker.logLine = "Error: initializing: oidc: invalid client secret " + oidcSecret
	lt := newLogTenant(job("provision", "logs-b", dnsA))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"stage wait_healthy を始める", "stage wait_healthy が失敗した（",
		"headscale のログの末尾（エラー文に付けたもの）", "Error: initializing: oidc: invalid client secret ***",
		"stage up が失敗した（",
		"ジョブが失敗した（", "headscale is restarting",
	)
	for _, l := range lines {
		if strings.Contains(l.Message, "--- headscale logs ---") {
			t.Errorf("attached logs are recorded twice: %+v", l)
		}
		if strings.HasPrefix(l.Message, "Error: initializing") && (l.Stream != joblog.StreamContainer || l.Source != "headscale" || l.Stage != "up") {
			t.Errorf("tail line = %+v", l)
		}
		if strings.HasPrefix(l.Message, "ジョブが失敗した") && strings.Contains(l.Message, "再試行") {
			t.Errorf("failure line must not decide retries: %q", l.Message)
		}
	}

	if strings.Contains(strings.Join(bodies, "\n"), oidcSecret) {
		t.Error("secret leaked")
	}
	if active, _ := e.docker.followCounts(); active != 0 {
		t.Errorf("%d followers left", active)
	}
}

// reconfigure の巻き戻しも記録する。新しい設定と前の設定の、どちらのクライアントシークレットも出さない。
func TestJobLogRollback(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-e", dnsA))
	bad := `{"dns": {"base_domain": "logs-e.haas.example.com"}, "oidc": {"issuer": "https://id.example.com", "client_id": "x", "client_secret": "another-secret-value"}}`
	m, _ := stack.ParseUserConfig([]byte(bad))
	body, _ := stack.BuildConfig(m, stack.FixedParams{ServerURL: "https://logs-e.haas.example.com", TrustedProxy: e.cfg.TraefikTenantEdgeIP})
	e.docker.badHashes[stack.ConfigHash(body)] = true
	e.docker.logLine = "Error: secret another-secret-value / old " + oidcSecret
	e.docker.followOut = func(string) []string { return []string{"headscale-1  | another-secret-value " + oidcSecret} }
	lt := newLogTenant(job("reconfigure", "logs-e", bad))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, bodies := lt.snapshot()
	assertOrder(t, lines,
		"ジョブを始める（reconfigure、",
		"stage up が失敗した（",
		"stage rollback を始める", "reconfigure が失敗したので、前の config.yaml に戻す",
		"stage up を始める", "stage up が終わった（", "stage route を始める", "stage route が終わった（",
		"前の設定に戻した", "stage rollback が終わった（",
		"ジョブが失敗した（", // 再試行する。前の構成に戻した
	)
	all := strings.Join(bodies, "\n")
	if strings.Contains(all, "another-secret-value") || strings.Contains(all, oidcSecret) {
		t.Error("secret leaked")
	}
}

// destroy では compose down の出力を、段階 down として記録する。
func TestJobLogDestroy(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-f", dnsA))
	lt := newLogTenant(job("destroy", "logs-f", ""))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines, "ジョブを始める（destroy、", "stage down を始める", "stage down が終わった（", "ジョブが終わった（")
}

// 設定が変わらず、作り直しも起動し直しもしていないコンテナのログは追わない（Headscale の接続ログを残さない）。
func TestJobLogUnchangedContainerNotFollowed(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "logs-k", dnsA))
	e.docker.mu.Lock()
	e.docker.startedAt = time.Now().Add(-time.Hour)
	_, before := e.docker.followers, e.docker.followed
	e.docker.mu.Unlock()
	e.docker.followOut = func(string) []string { return []string{"headscale-1  | node laptop connected from 192.0.2.1"} }
	lt := newLogTenant(job("reconfigure", "logs-k", dnsA))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	for _, l := range lines {
		if l.Stream == joblog.StreamContainer {
			t.Errorf("container line recorded: %+v", l)
		}
	}
	if _, after := e.docker.followCounts(); after != before {
		t.Errorf("followed %d times", after-before)
	}
}

// 利用者の値（OIDC のクライアントシークレット）は、コンテナの行だけを伏せ、provisioner 自身の段階の行は伏せない。
func TestJobLogUserSecretDoesNotMaskStepLines(t *testing.T) {
	e := newEnv(t)
	cfg := `{"oidc": {"issuer": "https://id.example.com", "client_id": "hs", "client_secret": "wait_healthy"}}`
	e.docker.followOut = func(string) []string { return []string{"headscale-1  | secret is wait_healthy"} }
	lt := newLogTenant(job("provision", "logs-l", cfg))
	if op := e.runLogJob(t, lt, nil); op != "complete" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	assertOrder(t, lines, "stage wait_healthy を始める", "secret is ***", "stage wait_healthy が終わった（")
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

// 出し直された行（同じ時刻と本文。docker compose logs --follow がコンテナの再起動で付け直したときなど）は 1 度だけ記録する。
func TestJobLogDuplicatesRemoved(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = 500 * time.Millisecond
	e.docker.health = "starting"
	e.docker.followOut = func(string) []string {
		return []string{
			"headscale-1  | 2026-12-01T00:00:00.100000000Z Error: crash 1",
			"headscale-1  | 2026-12-01T00:00:01.100000000Z Error: crash 2",
			"headscale-1  | 2026-12-01T00:00:00.100000000Z Error: crash 1",
			"headscale-1  | 2026-12-01T00:00:01.100000000Z Error: crash 2",
		}
	}
	lt := newLogTenant(job("provision", "logs-m", ""))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	var got []string
	for _, l := range lines {
		if l.Stream == joblog.StreamContainer && l.Stage == "wait_healthy" {
			got = append(got, l.Message)
		}
	}
	if strings.Join(got, "|") != "Error: crash 1|Error: crash 2" {
		t.Errorf("container lines = %q", got)
	}
}

// 失敗したときの末尾は docker の時刻で記録し、本文とエラー文からは時刻を除く。追って記録済みの行は記録し直さない。
func TestJobLogTailUsesDockerTime(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = 500 * time.Millisecond
	e.docker.health = "starting"
	e.docker.followOut = func(string) []string {
		return []string{"headscale-1  | 2026-12-01T00:00:01.100000000Z Error: crash 1"}
	}
	// 1 秒に何度も起動し直して、同じ本文を違う時刻で出す
	e.docker.logLine = "2026-12-01T00:00:01.100000000Z Error: crash 1\n2026-12-01T00:00:01.400000000Z Error: crash 1\n2026-12-01T00:00:01.700000000Z Error: crash 1\n"
	lt := newLogTenant(job("provision", "logs-o", ""))
	if op := e.runLogJob(t, lt, nil); op != "fail" {
		t.Fatalf("op = %s", op)
	}
	_, lines, _ := lt.snapshot()
	var got []string
	for _, l := range lines {
		if l.Stream == joblog.StreamContainer {
			got = append(got, l.Stage+" "+l.TS.Format("15:04:05.000")+" "+l.Message)
		}
	}
	want := "wait_healthy 00:00:01.100 Error: crash 1|up 00:00:01.400 Error: crash 1|up 00:00:01.700 Error: crash 1"
	if strings.Join(got, "|") != want {
		t.Errorf("container lines = %q", got)
	}
	// 本文には時刻を残さない（エラー文の行にも）
	for _, l := range lines {
		if strings.Contains(l.Message, "2026-12-01T00:00:01") {
			t.Errorf("docker timestamp left in a message: %+v", l)
		}
	}
	lt.mu.Lock()
	failErr := lt.failError
	lt.mu.Unlock()
	if !strings.Contains(failErr, "--- headscale logs ---\nError: crash 1\nError: crash 1\nError: crash 1") || strings.Contains(failErr, "2026-") {
		t.Errorf("fail error = %q", failErr)
	}
}
