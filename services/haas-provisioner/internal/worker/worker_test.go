package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
)

const (
	testImageRef = "ghcr.io/juanfont/headscale:0.29.8@sha256:f549a444481d7ab0ad8b506a7ee43cadb00001a20fbaec34b56f8ccb136735e0"
	testImageID  = "sha256:f549a444481d7ab0ad8b506a7ee43cadb00001a20fbaec34b56f8ccb136735e0"
	oidcSecret   = "oidc-client-secret-value"
)

var hashLabelRe = regexp.MustCompile(`io\.haas\.config-sha256: "([0-9a-f]{64})"`)

// fakeDocker は docker CLI の偽物。コマンドを記録し、compose と headscale の CLI の振る舞いを真似る。
type fakeDocker struct {
	mu    sync.Mutex
	calls [][]string

	images map[string]string // 参照 → ID（手元にあるもの）
	pulls  int

	upErr     error
	upBlock   bool
	upStarted chan struct{}
	ups       int

	running    string          // 動いているコンテナの設定のハッシュ（空なら無い）
	container  int             // コンテナの通し番号（作り直すと増える）
	badHashes  map[string]bool // この設定のハッシュのコンテナは起動に失敗して再起動を繰り返す
	restarts   int
	keys       []string        // apikeys create で作ったキー
	listedKeys []string        // apikeys list に出す接頭辞（nil なら keys から作る）
	createOut  string          // 空でなければ apikeys create の出力をこれにする
	listErr    error           // apikeys list を失敗させる
	expired    map[string]bool // 失効させた接頭辞（list の期限を過去にする）
	deleted    map[string]bool // apikeys delete で消した接頭辞
	deletes    []string        // apikeys delete に渡された接頭辞
	deleteErr  error           // apikeys delete を失敗させる
	userKeys   []string        // 利用者が作ったキーの接頭辞（list に出る）
	logLine    string
	health     string // 空でなければ ps の Health をこれにする

	// ジョブのログの試験用。ctx に dockercli.WithOutput があれば、up と logs --follow の出力として流す
	upOut     func(file string) []string // compose up の出力（標準エラー）
	followOut func(file string) []string // logs --follow の出力（流したあと ctx が終わるまで戻らない）
	followers int                        // 動いている logs --follow の数
	followed  int                        // logs --follow を始めた回数
	startedAt time.Time                  // コンテナを作った（起動し直した）時刻（inspect の Created と StartedAt）

	// 再起動（compose stop と start）の試験用
	stopped     bool          // compose stop のあと、start が成功するまで真（ps で exited に見せる）
	stopErr     error         // compose stop が返すエラー（止めたことにはする）
	stopBlock   bool          // true なら stop は ctx が終わるまで戻らない
	stopStarted chan struct{} // stop が始まったら知らせる
	startErr    error         // compose start が返すエラー
	startFails  int           // startErr を返す start の回数（0 なら毎回）
	starts      int           // compose start の回数
	restartedAt time.Time     // 最後に成功した compose start の時刻（inspect の StartedAt。Created は変えない）
	gone        bool          // コンテナが無い（ps に出さない）
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{images: map[string]string{testImageRef: testImageID}, badHashes: map[string]bool{},
		expired: map[string]bool{}, deleted: map[string]bool{}}
}

func has(args []string, s string) bool {
	for _, a := range args {
		if a == s {
			return true
		}
	}
	return false
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func (f *fakeDocker) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), args...))
	f.mu.Unlock()
	joined := strings.Join(args, " ")
	switch {
	case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
		f.mu.Lock()
		defer f.mu.Unlock()
		ref := args[len(args)-1]
		id, ok := f.images[ref]
		if !ok {
			for _, v := range f.images {
				if v == ref {
					id, ok = v, true
				}
			}
		}
		if !ok {
			return nil, []byte("Error response from daemon: No such image: " + ref), errors.New("exit status 1")
		}
		b, _ := json.Marshal(map[string]any{"Id": id, "RepoTags": []string{"ghcr.io/juanfont/headscale:0.29.8"}})
		return b, nil, nil
	case len(args) > 1 && args[0] == "image" && args[1] == "pull":
		f.mu.Lock()
		defer f.mu.Unlock()
		f.pulls++
		f.images[args[len(args)-1]] = testImageID
		return nil, nil, nil
	case len(args) > 1 && args[0] == "container" && args[1] == "inspect":
		f.mu.Lock()
		defer f.mu.Unlock()
		at := f.startedAt.UTC().Format(time.RFC3339Nano)
		started := at
		if f.restartedAt.After(f.startedAt) {
			started = f.restartedAt.UTC().Format(time.RFC3339Nano)
		}
		line, _ := json.Marshal(map[string]any{"Id": fmt.Sprintf("c-%d", f.container), "Image": testImageID, "RestartCount": f.restarts,
			"Created": at,
			"Config":  map[string]any{"Labels": map[string]string{"io.haas.config-sha256": f.running}},
			"State":   map[string]any{"Status": "running", "OOMKilled": false, "ExitCode": 0, "StartedAt": started}})
		return append(line, '\n'), nil, nil
	case has(args, "compose") && has(args, "up"):
		f.mu.Lock()
		f.ups++
		f.mu.Unlock()
		if f.upStarted != nil {
			select {
			case f.upStarted <- struct{}{}:
			default:
			}
		}
		if f.upBlock {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		if out := dockercli.Output(ctx); out != nil && f.upOut != nil {
			for _, l := range f.upOut(argAfter(args, "--file")) {
				out("stderr", l)
			}
		}
		if f.upErr != nil {
			return nil, []byte("compose failed"), f.upErr
		}
		body, err := os.ReadFile(argAfter(args, "--file"))
		if err != nil {
			return nil, nil, err
		}
		m := hashLabelRe.FindSubmatch(body)
		if m == nil {
			return nil, nil, errors.New("no config hash label")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.running != string(m[1]) {
			// 作り直した新しいコンテナの再起動の回数は 0 から
			f.running = string(m[1])
			f.container++
			f.restarts = 0
			f.startedAt = time.Now()
		}
		if f.badHashes[f.running] {
			f.restarts++
			f.startedAt = time.Now()
		}
		return nil, nil, nil
	case has(args, "compose") && has(args, "stop"):
		if f.stopStarted != nil {
			select {
			case f.stopStarted <- struct{}{}:
			default:
			}
		}
		f.mu.Lock()
		f.stopped = true
		f.mu.Unlock()
		if f.stopBlock {
			<-ctx.Done()
			return nil, nil, ctx.Err()
		}
		if out := dockercli.Output(ctx); out != nil {
			out("stderr", " Container "+argAfter(args, "--project-name")+"-headscale-1  Stopped")
		}
		return nil, nil, f.stopErr
	case has(args, "compose") && has(args, "start"):
		f.mu.Lock()
		f.starts++
		fail := f.startErr != nil && (f.startFails == 0 || f.starts <= f.startFails)
		if !fail {
			// 手で起動したコンテナの再起動の回数は 0 に戻る
			f.stopped, f.restarts, f.restartedAt = false, 0, time.Now()
			if f.badHashes[f.running] {
				f.restarts++
			}
		}
		f.mu.Unlock()
		if out := dockercli.Output(ctx); out != nil {
			out("stderr", " Container "+argAfter(args, "--project-name")+"-headscale-1  Started")
		}
		if fail {
			return nil, nil, f.startErr
		}
		return nil, nil, nil
	case has(args, "compose") && has(args, "ps"):
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.running == "" || f.gone {
			return nil, nil, nil
		}
		state, health := "running", "healthy"
		if f.badHashes[f.running] {
			state, health = "restarting", ""
		}
		if f.stopped {
			state, health = "exited", ""
		}
		if f.health != "" {
			health = f.health
		}
		return fmt.Appendf(nil, `{"Service":"headscale","ID":"c-%d","State":%q,"Health":%q,"ExitCode":1}`+"\n", f.container, state, health), nil, nil
	case has(args, "compose") && has(args, "exec") && strings.Contains(joined, "apikeys create"):
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.createOut != "" {
			return []byte(f.createOut), nil, nil
		}
		key := fmt.Sprintf("hskey-api-AbCdEf_-%04d-%s", len(f.keys), strings.Repeat("s", 64))
		f.keys = append(f.keys, key)
		return []byte(key + "\n"), nil, nil
	case has(args, "compose") && has(args, "exec") && strings.Contains(joined, "apikeys list"):
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.listErr != nil {
			return nil, []byte("rpc error"), f.listErr
		}
		var list []map[string]any
		for _, p := range f.listedPrefixes() {
			exp := time.Now().Add(87600 * time.Hour)
			if f.expired[p] {
				exp = time.Now().Add(-time.Second)
			}
			list = append(list, map[string]any{"id": 1, "prefix": p + "-***", "expiration": map[string]any{"seconds": exp.Unix()}})
		}
		b, _ := json.MarshalIndent(list, "", "\t")
		return b, nil, nil
	case has(args, "compose") && has(args, "exec") && strings.Contains(joined, "apikeys delete"):
		f.mu.Lock()
		defer f.mu.Unlock()
		p := argAfter(args, "--prefix")
		f.deletes = append(f.deletes, p)
		if f.deleteErr != nil {
			return nil, []byte("rpc error"), f.deleteErr
		}
		for _, q := range f.listedPrefixes() {
			if q == p {
				f.deleted[p] = true
				return []byte("Key deleted\n"), nil, nil
			}
		}
		return nil, []byte("Error: deleting api key: record not found"), errors.New("exit status 1")
	case has(args, "compose") && has(args, "exec") && strings.Contains(joined, "version"):
		return []byte(`{"version": "v0.29.8", "commit": "5aeae67c", "dirty": false}`), nil, nil
	case has(args, "compose") && has(args, "logs") && has(args, "--follow"):
		f.mu.Lock()
		f.followers++
		f.followed++
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.followers--
			f.mu.Unlock()
		}()
		if out := dockercli.Output(ctx); out != nil && f.followOut != nil {
			for _, l := range f.followOut(argAfter(args, "--file")) {
				out("stdout", l)
			}
		}
		<-ctx.Done()
		return nil, nil, ctx.Err()
	case has(args, "compose") && has(args, "logs"):
		return []byte(f.logLine), nil, nil
	case args[0] == "ps" || (args[0] == "volume" && args[1] == "ls") || (args[0] == "network" && args[1] == "ls"):
		return nil, nil, nil
	}
	return nil, nil, nil
}

// listedPrefixes は apikeys list に出る接頭辞（mu を持って呼ぶ）。
func (f *fakeDocker) listedPrefixes() []string {
	prefixes := f.listedKeys
	if prefixes == nil {
		for _, k := range f.keys {
			if !f.deleted[k[:22]] {
				prefixes = append(prefixes, k[:22])
			}
		}
	}
	return append(slices.Clone(prefixes), f.userKeys...)
}

func (f *fakeDocker) joinedCalls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		b.WriteString(strings.Join(c, " ") + "\n")
	}
	return b.String()
}

type fakeTenant struct {
	mu         sync.Mutex
	jobs       []*clients.Job
	seq        int
	current    map[string]string // job id → 有効な lease_id
	completed  []clients.Result
	failed     []clients.Failure
	released   []string
	rejected   []string
	heartbeats int
	hbErr      error
	done       chan struct{}
	logLines   []joblog.Line // AppendLogs で受け取った行
}

func newFakeTenant(jobs ...*clients.Job) *fakeTenant {
	return &fakeTenant{jobs: jobs, current: map[string]string{}, done: make(chan struct{}, 100)}
}

func (t *fakeTenant) Claim(ctx context.Context, workerID string) (*clients.Job, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.jobs) == 0 {
		return nil, nil
	}
	j := *t.jobs[0]
	t.jobs = t.jobs[1:]
	t.seq++
	j.LeaseID = fmt.Sprintf("lease-%d", t.seq)
	t.current[j.ID] = j.LeaseID
	return &j, nil
}

func (t *fakeTenant) owned(op string, l clients.Lease) error {
	if t.current[l.JobID] != l.LeaseID {
		t.rejected = append(t.rejected, op+":"+l.LeaseID)
		return fmt.Errorf("%w: job_not_owned", clients.ErrLockLost)
	}
	return nil
}

func (t *fakeTenant) Heartbeat(ctx context.Context, l clients.Lease) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.heartbeats++
	if t.hbErr != nil {
		return t.hbErr
	}
	return t.owned("heartbeat", l)
}

func (t *fakeTenant) finish(op string, l clients.Lease, record func()) error {
	t.mu.Lock()
	err := t.owned(op, l)
	if err == nil {
		record()
		delete(t.current, l.JobID)
	}
	t.mu.Unlock()
	t.done <- struct{}{}
	return err
}

func (t *fakeTenant) Complete(ctx context.Context, l clients.Lease, r clients.Result) error {
	return t.finish("complete", l, func() { t.completed = append(t.completed, r) })
}

func (t *fakeTenant) Fail(ctx context.Context, l clients.Lease, f clients.Failure) error {
	return t.finish("fail", l, func() { t.failed = append(t.failed, f) })
}

func (t *fakeTenant) Release(ctx context.Context, l clients.Lease) error {
	return t.finish("release", l, func() { t.released = append(t.released, l.JobID) })
}

func (t *fakeTenant) AppendLogs(ctx context.Context, l clients.Lease, lines []joblog.Line) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current[l.JobID] != l.LeaseID {
		return fmt.Errorf("%w: job_not_owned", clients.ErrLockLost) // rejected には数えない（報告ではないため）
	}
	t.logLines = append(t.logLines, lines...)
	return nil
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []clients.Message
	errs []error
}

func (n *fakeNotifier) Send(ctx context.Context, m clients.Message) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.errs) > 0 {
		err := n.errs[0]
		n.errs = n.errs[1:]
		if err != nil {
			return err
		}
	}
	n.sent = append(n.sent, m)
	return nil
}

// syncBuffer はログを溜める（ジョブは別の goroutine で動く）。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type env struct {
	w        *Worker
	docker   *fakeDocker
	notifier *fakeNotifier
	cfg      *config.Config
	logs     *syncBuffer
	probes   []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		BaseDomain:          "haas.example.com",
		PublicScheme:        "https",
		StateDir:            filepath.Join(root, "state"),
		StateVolume:         "haas-prov-test-state",
		TraefikDynamicDir:   filepath.Join(root, "dynamic"),
		TraefikEntrypoint:   "websecure",
		TraefikTLS:          true,
		TraefikMiddlewares:  []string{"haas-tenant-headers@file"},
		TenantEdgeNetwork:   "haas-tenant-edge",
		TraefikTenantEdgeIP: netip.MustParseAddr("198.18.20.2"),
		TenantSubnetPool:    netip.MustParsePrefix("198.18.32.0/20"),
		HeadscaleImage:      testImageRef,
		MaxConcurrentJobs:   2,
		WorkerID:            "w1",
		ClaimInterval:       10 * time.Millisecond,
		HeartbeatInterval:   time.Hour,
		HealthTimeout:       2 * time.Second,
		ProbeTimeout:        time.Second,
		Limits:              stack.Limits{Mem: "128m", MemReservation: "32m", CPUs: "0.5", Pids: 128},
	}
	os.MkdirAll(cfg.StateDir, 0o700)
	os.MkdirAll(cfg.TraefikDynamicDir, 0o755)
	d := newFakeDocker()
	n := &fakeNotifier{}
	logs := &syncBuffer{}
	e := &env{docker: d, notifier: n, cfg: cfg, logs: logs}
	e.w = &Worker{
		Cfg: cfg, Docker: d, Notifier: n,
		Store:        &stack.Store{Root: cfg.StateDir},
		Log:          slog.New(slog.NewJSONHandler(logs, nil)),
		pollInterval: 10 * time.Millisecond,
		Probe: func(ctx context.Context, fqdn string) error {
			e.probes = append(e.probes, fqdn)
			return nil
		},
	}
	return e
}

func job(typ, id, userConfig string) *clients.Job {
	ttl, ext, win := 60, 30, 10
	return &clients.Job{ID: "job-" + typ + "-" + id, Type: typ, Instance: clients.Instance{
		ID: "inst-" + id, HeadscaleID: id, OwnerEmail: "owner@example.com", OwnerName: "Owner",
		UserConfig: clients.UserConfig(userConfig), TTLDays: &ttl, ExtendDays: &ext, ExtendWindowDays: &win,
	}}
}

func (e *env) runJobs(t *testing.T, jobs ...*clients.Job) *fakeTenant {
	t.Helper()
	return e.runJobsN(t, len(jobs), jobs...)
}

func (e *env) runJobsN(t *testing.T, reports int, jobs ...*clients.Job) *fakeTenant {
	t.Helper()
	ft := newFakeTenant(jobs...)
	e.w.Tenant = ft
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	for range reports {
		select {
		case <-ft.done:
		case <-time.After(10 * time.Second):
			t.Fatal("job did not finish")
		}
	}
	cancel()
	<-done
	return ft
}

func (e *env) readState(t *testing.T, id, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.cfg.StateDir, id, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const dnsA = `{"dns": {"magic_dns": true, "base_domain": "a.tailnet.internal", "nameservers": {"global": ["1.1.1.1"]}}, "oidc": {"issuer": "https://id.example.com", "client_id": "hs", "client_secret": "` + oidcSecret + `"}}`
const dnsB = `{"dns": {"magic_dns": true, "base_domain": "b.tailnet.internal", "nameservers": {"global": ["9.9.9.9"]}}}`

func TestProvisionAndIdempotency(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("provision", "acme", dnsA))
	if len(ft.failed) != 0 || len(ft.completed) != 1 {
		t.Fatalf("completed=%v failed=%+v", ft.completed, ft.failed)
	}
	res := ft.completed[0]
	if res.HeadscaleVersion != "0.29.8" || res.HeadscaleImage != testImageRef || !apiKeyRe.MatchString(res.APIKey) {
		t.Errorf("result = %+v", res)
	}
	// config.yaml：利用者の値に固定値が重なっている
	cfgBody := e.readState(t, "acme", "config/config.yaml")
	for _, want := range []string{"server_url: https://acme.haas.example.com\n", "base_domain: a.tailnet.internal", "- 198.18.20.2/32", "mode: database",
		"only_start_if_oidc_is_available: true", "disable_check_updates: true"} {
		if !strings.Contains(cfgBody, want) {
			t.Errorf("config lacks %q:\n%s", want, cfgBody)
		}
	}
	// compose：記録したイメージ ID、設定のハッシュ、割り当てた網
	compose := e.readState(t, "acme", "compose.yaml")
	for _, want := range []string{`image: "` + testImageID + `"`, `io.haas.config-sha256: "` + stack.ConfigHash([]byte(cfgBody)) + `"`,
		`subnet: "198.18.32.0/28"`, `subpath: "acme/config"`, `name: "haas-prov-test-state"`} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose lacks %q", want)
		}
	}
	// Traefik の設定と /health の確認
	traefik, err := os.ReadFile(filepath.Join(e.cfg.TraefikDynamicDir, "haas-tenant-acme.yml"))
	if err != nil || !strings.Contains(string(traefik), "Host(`acme.haas.example.com`)") || !strings.Contains(string(traefik), "haas-tenant-headers@file") {
		t.Errorf("traefik = %s %v", traefik, err)
	}
	if len(e.probes) != 1 || e.probes[0] != "acme.haas.example.com" {
		t.Errorf("probes = %v", e.probes)
	}
	// メール：URL と日数だけ（鍵や秘密は入れない）
	if len(e.notifier.sent) != 1 {
		t.Fatalf("sent = %v", e.notifier.sent)
	}
	m := e.notifier.sent[0]
	if m.Template != "haas_instance_ready" || m.To != "owner@example.com" || m.IdempotencyKey != "haas_instance_ready:inst-acme" ||
		m.Data["headscale_id"] != "acme" || m.Data["url"] != "https://acme.haas.example.com" || m.Data["name"] != "Owner" ||
		m.Data["ttl_days"] != 60 || m.Data["extend_days"] != 30 || m.Data["extend_window_days"] != 10 || len(m.Data) != 6 {
		t.Errorf("message = %+v", m)
	}
	// API キーは 0600 で保存し、ログには出さない（接頭辞だけ）
	if st, _ := os.Stat(filepath.Join(e.cfg.StateDir, "acme", "api_key.json")); st == nil || st.Mode().Perm() != 0o600 {
		t.Errorf("api_key.json mode = %v", st)
	}
	if strings.Contains(e.logs.String(), res.APIKey) || strings.Contains(e.logs.String(), oidcSecret) {
		t.Errorf("logs leak a secret:\n%s", e.logs.String())
	}
	if !strings.Contains(e.logs.String(), res.APIKey[:22]) {
		t.Errorf("logs should show the key prefix")
	}

	// 同じ provision をもう一度：コンテナは作り直さず、キーは使い回し、メールは送らない
	containers, keys := e.docker.container, len(e.docker.keys)
	ft = e.runJobs(t, job("provision", "acme", dnsA))
	if len(ft.completed) != 1 || ft.completed[0].APIKey != res.APIKey {
		t.Fatalf("second provision: %+v %+v", ft.completed, ft.failed)
	}
	if e.docker.container != containers || len(e.docker.keys) != keys || len(e.notifier.sent) != 1 {
		t.Errorf("not idempotent: containers %d->%d keys %d->%d sent %d", containers, e.docker.container, keys, len(e.docker.keys), len(e.notifier.sent))
	}
}

// 保存したキーが Headscale に無い（消された）ときは作り直す
func TestProvisionRecreatesMissingAPIKey(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("provision", "acme", ""))
	first := ft.completed[0].APIKey
	e.docker.listedKeys = []string{}
	ft = e.runJobs(t, job("provision", "acme", ""))
	if len(ft.completed) != 1 || ft.completed[0].APIKey == first || !apiKeyRe.MatchString(ft.completed[0].APIKey) {
		t.Errorf("key not recreated: %+v", ft.completed)
	}
	if !strings.Contains(e.readState(t, "acme", "api_key.json"), ft.completed[0].APIKey) {
		t.Error("new key not saved")
	}
}

// apikeys create の出力が想定と違うときは、出力をエラー文に入れない
func TestAPIKeyUnexpectedOutputNotLeaked(t *testing.T) {
	e := newEnv(t)
	e.docker.createOut = "WARN something hskey-api-leakedleaked-" + strings.Repeat("x", 64) + "\n"
	ft := e.runJobs(t, job("provision", "acme", ""))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if strings.Contains(ft.failed[0].Error, "leaked") || strings.Contains(e.logs.String(), "leaked") {
		t.Errorf("output leaked: %s", ft.failed[0].Error)
	}
	if len(e.notifier.sent) != 0 {
		t.Error("notified before the key exists")
	}
}

func TestProvisionPullsMissingImage(t *testing.T) {
	e := newEnv(t)
	e.docker.images = map[string]string{}
	ft := e.runJobs(t, job("provision", "acme", ""))
	if len(ft.completed) != 1 || e.docker.pulls != 1 {
		t.Fatalf("completed=%v failed=%+v pulls=%d", ft.completed, ft.failed, e.docker.pulls)
	}
	if !strings.Contains(e.docker.joinedCalls(), "image pull --quiet "+testImageRef) {
		t.Error("pull not called with the pinned reference")
	}
	// 記録したイメージは、HEADSCALE_IMAGE を変えても使い続ける
	e.cfg.HeadscaleImage = "ghcr.io/juanfont/headscale:9.9.9"
	ft = e.runJobs(t, job("reconfigure", "acme", dnsB))
	if len(ft.completed) != 1 || ft.completed[0].HeadscaleImage != testImageRef {
		t.Errorf("image changed: %+v %+v", ft.completed, ft.failed)
	}
}

func TestNotifyFailureFailsJobAndRetries(t *testing.T) {
	e := newEnv(t)
	e.notifier.errs = []error{errors.New("notifier down")}
	ft := e.runJobs(t, job("provision", "acme", ""))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "notifier down") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	ft = e.runJobs(t, job("provision", "acme", ""))
	if len(ft.completed) != 1 || len(e.notifier.sent) != 1 || len(e.docker.keys) != 1 {
		t.Errorf("retry: completed=%v sent=%d keys=%d", ft.completed, len(e.notifier.sent), len(e.docker.keys))
	}
}

func TestReconfigure(t *testing.T) {
	e := newEnv(t)
	pft := e.runJobs(t, job("provision", "acme", dnsA))
	key := pft.completed[0].APIKey
	before := e.docker.container
	ft := e.runJobs(t, job("reconfigure", "acme", dnsB))
	// reconfigure でも、確かめた運営用のキーを毎回返す（有効なら同じキー）
	if len(ft.completed) != 1 || ft.completed[0].APIKey != key || ft.completed[0].HeadscaleVersion != "0.29.8" || len(e.docker.keys) != 1 {
		t.Fatalf("completed=%+v failed=%+v", ft.completed, ft.failed)
	}
	if e.docker.container != before+1 {
		t.Errorf("container not recreated after config change: %d -> %d", before, e.docker.container)
	}
	if cfg := e.readState(t, "acme", "config/config.yaml"); !strings.Contains(cfg, "b.tailnet.internal") || strings.Contains(cfg, "oidc-client") {
		t.Errorf("config after reconfigure:\n%s", cfg)
	}
	// 同じ設定なら作り直さない
	ft = e.runJobs(t, job("reconfigure", "acme", dnsB))
	if len(ft.completed) != 1 || e.docker.container != before+1 || ft.completed[0].APIKey != key {
		t.Errorf("recreated without change: %d", e.docker.container)
	}
	if len(e.notifier.sent) != 1 {
		t.Errorf("reconfigure sent mail")
	}
}

// 新しい設定で起動できなければ、前の config.yaml に戻して起動し直し、rolled_back を付けて fail する
func TestReconfigureRollback(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	prev := e.readState(t, "acme", "config/config.yaml")
	bad := `{"dns": {"base_domain": "acme.haas.example.com"}, "oidc": {"issuer": "https://id.example.com", "client_id": "x", "client_secret": "another-secret-value"}}`
	m, _ := stack.ParseUserConfig([]byte(bad))
	body, _ := stack.BuildConfig(m, stack.FixedParams{ServerURL: "https://acme.haas.example.com", TrustedProxy: e.cfg.TraefikTenantEdgeIP})
	e.docker.badHashes[stack.ConfigHash(body)] = true
	e.docker.logLine = "Error: initializing: loading configuration: server_url cannot use the same domain as base_domain (secret another-secret-value)"
	ft := e.runJobs(t, job("reconfigure", "acme", bad))
	if len(ft.failed) != 1 || !ft.failed[0].RolledBack {
		t.Fatalf("failed = %+v completed = %+v", ft.failed, ft.completed)
	}
	f := ft.failed[0]
	if !strings.Contains(f.Error, "restart") || !strings.Contains(f.Error, "server_url cannot use the same domain") || !strings.Contains(f.Error, "rolled back") {
		t.Errorf("error = %s", f.Error)
	}
	if strings.Contains(f.Error, "another-secret-value") || strings.Contains(e.logs.String(), "another-secret-value") {
		t.Errorf("secret not redacted: %s", f.Error)
	}
	if got := e.readState(t, "acme", "config/config.yaml"); got != prev {
		t.Errorf("config not restored:\n%s", got)
	}
	if e.docker.running != stack.ConfigHash([]byte(prev)) {
		t.Error("previous config is not running")
	}
	// 巻き戻しでは API キーを確かめも作りもしない（fail ではキーを返せないため）
	if len(e.docker.keys) != 1 || strings.Contains(e.docker.joinedCalls(), "apikeys list") {
		t.Errorf("api key touched during a rolled-back reconfigure: keys=%d", len(e.docker.keys))
	}
}

// 戻しても起動できなければ rolled_back を付けない
func TestReconfigureRollbackFails(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	e.docker.upErr = errors.New("daemon gone")
	ft := e.runJobs(t, job("reconfigure", "acme", dnsB))
	if len(ft.failed) != 1 || ft.failed[0].RolledBack || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "rollback to the previous config also failed") {
		t.Errorf("failed = %+v", ft.failed)
	}
}

// 新しい設定を読めないときは、何も変えずに失敗する（動いている構成は前のまま）
func TestReconfigureInvalidUserConfig(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	prev := e.readState(t, "acme", "config/config.yaml")
	ups := e.docker.ups
	ft := e.runJobs(t, job("reconfigure", "acme", `{"noise.private_key_path": "/etc/passwd"}`))
	if len(ft.failed) != 1 || !ft.failed[0].RolledBack || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "must not contain a dot") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if e.docker.ups != ups || e.readState(t, "acme", "config/config.yaml") != prev {
		t.Error("something was changed")
	}
}

func TestReconfigureWithoutState(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("reconfigure", "ghost", dnsB))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || ft.failed[0].RolledBack {
		t.Errorf("failed = %+v", ft.failed)
	}
}

func TestProvisionInvalidInputs(t *testing.T) {
	e := newEnv(t)
	noOwner := job("provision", "acme", "")
	noOwner.Instance.OwnerEmail = ""
	badID := job("provision", "../evil", "")
	badCfg := job("provision", "acme2", `{"server_url": 1, "SERVER_URL": 2}`)
	ft := e.runJobs(t, noOwner, badID, badCfg)
	if len(ft.failed) != 3 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	for _, f := range ft.failed {
		if f.Retryable {
			t.Errorf("must not retry: %+v", f)
		}
	}
	if strings.Contains(e.docker.joinedCalls(), "compose") {
		t.Errorf("docker was called:\n%s", e.docker.joinedCalls())
	}
}

func TestProvisionCrashLoopFailsFast(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = time.Minute
	m, _ := stack.ParseUserConfig(nil)
	body, _ := stack.BuildConfig(m, stack.FixedParams{ServerURL: "https://acme.haas.example.com", TrustedProxy: e.cfg.TraefikTenantEdgeIP})
	e.docker.badHashes[stack.ConfigHash(body)] = true
	start := time.Now()
	ft := e.runJobs(t, job("provision", "acme", ""))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || time.Since(start) > 10*time.Second {
		t.Errorf("failed = %+v after %s", ft.failed, time.Since(start))
	}
	if len(e.notifier.sent) != 0 || len(e.docker.keys) != 0 {
		t.Error("continued after the crash loop")
	}
}

// destroy は haas のプロジェクト名とラベルだけで掃除する（NaaS の同じ ID のテナントには触れない）
func TestDestroy(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	naasFile := filepath.Join(e.cfg.TraefikDynamicDir, "tenant-acme.yml")
	os.WriteFile(naasFile, []byte("naas"), 0o644)
	e.docker.calls = nil
	ft := e.runJobs(t, job("destroy", "acme", ""))
	if len(ft.completed) != 1 {
		t.Fatalf("destroy: %+v", ft.failed)
	}
	calls := e.docker.joinedCalls()
	for _, want := range []string{
		"compose --project-name haas-t-acme --file " + filepath.Join(e.cfg.StateDir, "acme", "compose.yaml") + " down --volumes --remove-orphans",
		"ps --all --quiet --filter label=com.docker.compose.project=haas-t-acme",
		"ps --all --quiet --filter label=io.haas.tenant=acme",
		"volume ls --quiet --filter label=io.haas.tenant=acme",
		"network ls --quiet --filter label=io.haas.tenant=acme",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing %q in\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "naas") || strings.Contains(calls, "haas-prov-test-state") {
		t.Errorf("destroy touches NaaS or the state volume:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.StateDir, "acme")); !os.IsNotExist(err) {
		t.Error("state left")
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TraefikDynamicDir, "haas-tenant-acme.yml")); !os.IsNotExist(err) {
		t.Error("traefik file left")
	}
	if _, err := os.Stat(naasFile); err != nil {
		t.Error("NaaS traefik file removed")
	}
	// もう一度流しても成功する（compose ファイルが無くてもプロジェクト名で down する）
	e.docker.calls = nil
	ft = e.runJobs(t, job("destroy", "acme", ""))
	if len(ft.completed) != 1 || !strings.Contains(e.docker.joinedCalls(), "compose --project-name haas-t-acme down") {
		t.Errorf("second destroy: %+v\n%s", ft.failed, e.docker.joinedCalls())
	}
	// 網のアドレスは解放され、次のテナントが使える
	e.runJobs(t, job("provision", "next", ""))
	if !strings.Contains(e.readState(t, "next", "network.json"), "198.18.32.0/28") {
		t.Error("subnet not released")
	}
}

func TestEvaluateHealth(t *testing.T) {
	const h = "aaaa"
	ok := []dockercli.ServiceState{{Service: "headscale", ID: "c1", State: "running", Health: "healthy"}}
	ins := func(restarts int, oom bool, hash string) []dockercli.ContainerState {
		return []dockercli.ContainerState{{ID: "c1full", RestartCount: restarts, OOMKilled: oom, Labels: map[string]string{"io.haas.config-sha256": hash}}}
	}
	cases := []struct {
		name     string
		states   []dockercli.ServiceState
		ins      []dockercli.ContainerState
		baseline map[string]int
		done     bool
		errSub   string
	}{
		{"healthy", ok, ins(0, false, h), nil, true, ""},
		{"old container", ok, ins(0, false, "bbbb"), nil, false, ""},
		{"starting", []dockercli.ServiceState{{Service: "headscale", ID: "c1", State: "running", Health: "starting"}}, ins(0, false, h), nil, false, ""},
		{"missing", nil, nil, nil, false, ""},
		{"oom", ok, ins(0, true, h), nil, false, "OOM"},
		{"restarting", []dockercli.ServiceState{{Service: "headscale", ID: "c1", State: "restarting", ExitCode: 1}}, ins(0, false, h), nil, false, "restarting"},
		{"restarted", ok, ins(2, false, h), map[string]int{"c1full": 1}, false, "restarted 1 time"},
		{"old restarts", ok, ins(2, false, h), map[string]int{"c1full": 2}, true, ""},
		{"exited", []dockercli.ServiceState{{Service: "headscale", ID: "c1", State: "exited", ExitCode: 1}}, ins(0, false, h), nil, false, "exited"},
		{"unhealthy", []dockercli.ServiceState{{Service: "headscale", ID: "c1", State: "running", Health: "unhealthy"}}, ins(0, false, h), nil, false, "unhealthy"},
	}
	for _, c := range cases {
		baseline := c.baseline
		if baseline == nil {
			baseline = map[string]int{}
		}
		_, done, err := evaluateHealth(c.states, c.ins, baseline, h)
		if done != c.done || (c.errSub == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.errSub)) {
			t.Errorf("%s: done=%v err=%v", c.name, done, err)
		}
	}
}

func TestParseAPIKeyList(t *testing.T) {
	out := []byte(`[
	{"id": 1, "prefix": "hskey-api-nBzeOx51Hlls-***", "expiration": {"seconds": 2111391873, "nanos": 1}, "created_at": {"seconds": 1796031873}}
]`)
	keys, err := parseAPIKeyList(out)
	if err != nil || len(keys) != 1 || keys[0].Prefix != "hskey-api-nBzeOx51Hlls-***" || keys[0].Expiration.Seconds != 2111391873 {
		t.Errorf("keys = %+v %v", keys, err)
	}
	for _, empty := range []string{"", "null", "[]"} {
		if keys, err := parseAPIKeyList([]byte(empty)); err != nil || len(keys) != 0 {
			t.Errorf("%q: %v %v", empty, keys, err)
		}
	}
	if _, err := parseAPIKeyList([]byte("garbage")); err == nil {
		t.Error("garbage accepted")
	}
	// 実物の出力の形（hskey-api-<12>-<64>、87 文字）
	if !apiKeyRe.MatchString("hskey-api-nBzeOx51Hl_s-" + strings.Repeat("A-_9", 16)) {
		t.Error("real key shape rejected")
	}
	for _, bad := range []string{"hskey-api-short-" + strings.Repeat("a", 64), "hskey-api-nBzeOx51Hlls-" + strings.Repeat("a", 63), "x hskey-api-nBzeOx51Hlls-" + strings.Repeat("a", 64)} {
		if apiKeyRe.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestHeartbeatLockLost(t *testing.T) {
	e := newEnv(t)
	e.cfg.HeartbeatInterval = 20 * time.Millisecond
	e.docker.upBlock = true
	ft := newFakeTenant(job("provision", "acme", ""))
	ft.hbErr = clients.ErrLockLost
	e.w.Tenant = ft
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for {
		ft.mu.Lock()
		hb := ft.heartbeats
		ft.mu.Unlock()
		if hb > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("no heartbeat")
		case <-time.After(10 * time.Millisecond):
		}
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if len(ft.completed) != 0 || len(ft.failed) != 0 || len(ft.released) != 0 {
		t.Errorf("lock lost job must not report: %+v %+v %+v", ft.completed, ft.failed, ft.released)
	}
}

func TestShutdownReleasesJob(t *testing.T) {
	e := newEnv(t)
	e.docker.upBlock = true
	e.docker.upStarted = make(chan struct{}, 1)
	ft := newFakeTenant(job("provision", "acme", ""))
	e.w.Tenant = ft
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	select {
	case <-e.docker.upStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("up not started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
	if len(ft.completed) != 0 || len(ft.failed) != 0 || len(ft.released) != 1 || ft.released[0] != "job-provision-acme" {
		t.Errorf("job must be released: completed=%v failed=%v released=%v", ft.completed, ft.failed, ft.released)
	}
}

// 同じジョブ ID を二重に取った場合、報告が通るのは新しい lease だけ
func TestSameJobClaimedTwice(t *testing.T) {
	e := newEnv(t)
	j := job("provision", "acme", "")
	ft := e.runJobsN(t, 2, j, j)
	if len(ft.completed) != 1 || len(ft.failed) != 0 {
		t.Fatalf("completed=%v failed=%v", ft.completed, ft.failed)
	}
	if len(ft.rejected) != 1 {
		t.Errorf("old lease must be rejected: %v", ft.rejected)
	}
	if len(e.notifier.sent) != 1 || len(e.docker.keys) != 1 {
		t.Errorf("sent %d mails, created %d keys", len(e.notifier.sent), len(e.docker.keys))
	}
	if e.w.lockCount() != 0 {
		t.Errorf("headscale_id locks left: %d", e.w.lockCount())
	}
}

func TestLockIDHonoursContext(t *testing.T) {
	w := &Worker{}
	unlock, err := w.lockID(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := w.lockID(ctx, "acme"); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock: %v", err)
	}
	unlock()
	if w.lockCount() != 0 {
		t.Errorf("lock not removed after use: %d", w.lockCount())
	}
}

func TestRedactorAndTruncate(t *testing.T) {
	r := newRedactor("supersecret", "abc") // 短すぎる値は伏せない（誤爆を避ける）
	if got := r("x supersecret abc"); got != "x [REDACTED] abc" {
		t.Errorf("got %q", got)
	}
	s := strings.Repeat("あ", 10)
	if got := truncate(s, 4); got != "あ…" {
		t.Errorf("truncate = %q", got)
	}
}

// 利用者が運営用のキーを失効させても、設定を変えない reconfigure で作り直して返す（コンテナは作り直さない）。
// 古い運営用のキーは Headscale から消し、利用者が作ったキーには触れない
func TestReconfigureRecreatesRevokedAPIKey(t *testing.T) {
	e := newEnv(t)
	pft := e.runJobs(t, job("provision", "acme", dnsA))
	old := pft.completed[0].APIKey
	oldPrefix := old[:22]
	userPrefix := "hskey-api-UserKey00001"
	e.docker.userKeys = []string{userPrefix}
	container := e.docker.container
	e.docker.expired[oldPrefix] = true // 利用者が自分の API キーで失効させた
	ft := e.runJobs(t, job("reconfigure", "acme", dnsA))
	if len(ft.completed) != 1 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	got := ft.completed[0].APIKey
	if got == old || !apiKeyRe.MatchString(got) || len(e.docker.keys) != 2 {
		t.Errorf("key not recreated: same=%v keys=%d", got == old, len(e.docker.keys))
	}
	if e.docker.container != container {
		t.Error("container recreated for an unchanged config")
	}
	if !slices.Equal(e.docker.deletes, []string{oldPrefix}) || !e.docker.deleted[oldPrefix] {
		t.Errorf("deletes = %v (only the old operator key)", e.docker.deletes)
	}
	if listed := e.docker.listedPrefixes(); !slices.Contains(listed, userPrefix) || slices.Contains(listed, oldPrefix) || !slices.Contains(listed, got[:22]) {
		t.Errorf("listed = %v", listed)
	}
	saved := e.readState(t, "acme", "api_key.json")
	if !strings.Contains(saved, got) || strings.Contains(saved, "stale_prefixes") {
		t.Errorf("record = %s", saved)
	}
	if strings.Contains(e.logs.String(), got) || strings.Contains(e.logs.String(), old) {
		t.Error("a key was logged")
	}
	// 次の reconfigure は新しいキーを使い回し、何も消さない
	ft = e.runJobs(t, job("reconfigure", "acme", dnsA))
	if len(ft.completed) != 1 || ft.completed[0].APIKey != got || len(e.docker.keys) != 2 || len(e.docker.deletes) != 1 {
		t.Errorf("not reused: %+v keys=%d deletes=%v", ft.failed, len(e.docker.keys), e.docker.deletes)
	}
}

// 古い運営用のキーを消せなくても reconfigure は成功させ、接頭辞を覚えて次の回に消し直す
func TestStaleAPIKeyDeletionRetried(t *testing.T) {
	e := newEnv(t)
	pft := e.runJobs(t, job("provision", "acme", dnsA))
	oldPrefix := pft.completed[0].APIKey[:22]
	e.docker.expired[oldPrefix] = true
	e.docker.deleteErr = errors.New("exit status 1")
	ft := e.runJobs(t, job("reconfigure", "acme", dnsA))
	if len(ft.completed) != 1 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	newKey := ft.completed[0].APIKey
	if saved := e.readState(t, "acme", "api_key.json"); !strings.Contains(saved, `"stale_prefixes"`) || !strings.Contains(saved, oldPrefix) {
		t.Errorf("stale prefix not remembered: %s", saved)
	}
	if !strings.Contains(e.logs.String(), "cannot delete a stale operator api key") || !strings.Contains(e.logs.String(), oldPrefix) {
		t.Error("no warning with the prefix")
	}
	// 次の回（キーは有効なので使い回す）に消し直す
	e.docker.deleteErr = nil
	ft = e.runJobs(t, job("reconfigure", "acme", dnsA))
	if len(ft.completed) != 1 || ft.completed[0].APIKey != newKey || !e.docker.deleted[oldPrefix] {
		t.Errorf("retry: %+v deleted=%v", ft.failed, e.docker.deleted)
	}
	if saved := e.readState(t, "acme", "api_key.json"); strings.Contains(saved, oldPrefix) {
		t.Errorf("stale prefix left: %s", saved)
	}
	// すでに無い接頭辞は消せたとみなし、delete を呼ばない
	if n := len(e.docker.deletes); n != 2 {
		t.Errorf("deletes = %v", e.docker.deletes)
	}
}

// 運営用のキーが一覧から消えていた（削除された）場合は、作り直すだけで delete は呼ばない
func TestDeletedAPIKeyIsNotDeletedAgain(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	e.docker.listedKeys = []string{}
	e.docker.userKeys = []string{"hskey-api-UserKey00001"}
	ft := e.runJobs(t, job("reconfigure", "acme", dnsA))
	if len(ft.completed) != 1 || len(e.docker.deletes) != 0 {
		t.Errorf("completed=%v deletes=%v", ft.completed, e.docker.deletes)
	}
	if saved := e.readState(t, "acme", "api_key.json"); strings.Contains(saved, "stale_prefixes") {
		t.Errorf("record = %s", saved)
	}
}

// 新しい設定で動いたあとのキーの確認の失敗は、巻き戻さずに再試行に任せる
func TestReconfigureAPIKeyCheckFailureIsRetried(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "acme", dnsA))
	e.docker.listErr = errors.New("exit status 1")
	ft := e.runJobs(t, job("reconfigure", "acme", dnsB))
	if len(ft.failed) != 1 || ft.failed[0].RolledBack || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "list api keys") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if cfg := e.readState(t, "acme", "config/config.yaml"); !strings.Contains(cfg, "b.tailnet.internal") {
		t.Error("new config should stay")
	}
	container := e.docker.container
	e.docker.listErr = nil
	ft = e.runJobs(t, job("reconfigure", "acme", dnsB))
	if len(ft.completed) != 1 || e.docker.container != container || len(e.docker.keys) != 1 {
		t.Errorf("retry: %+v container %d->%d keys=%d", ft.failed, container, e.docker.container, len(e.docker.keys))
	}
}
