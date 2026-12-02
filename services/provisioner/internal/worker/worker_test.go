package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/catalog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
)

const (
	imgID1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	imgID2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

type fakeImage struct {
	ID   string
	Tags []string
}

// fakeDocker は docker CLI の偽物。コマンドを記録し、compose の振る舞いを真似る。
type fakeDocker struct {
	mu     sync.Mutex
	calls  [][]string
	stdins [][]byte

	images map[string]fakeImage // 参照（タグか ID）→ イメージ

	adminPassword string // 空なら admin はいない
	upErr         error
	upErrAfter    int  // この回数の up のあとは upErr を返す（0 なら最初から）
	upBlock       bool // true なら up は ctx が終わるまで戻らない
	upStarted     chan struct{}
	ups           int

	missingPlugins map[string]bool // イメージに入っていないプラグイン（NetBox が無視する）
	restarts       map[string]int  // サービス → 再起動の回数（inspect の RestartCount）
	stateOverride  map[string]string
	healthOverride map[string]string
	netboxImageID  string // ps で見せる netbox コンテナのイメージ

	// ジョブのログの試験用。ctx に dockercli.WithOutput があれば、up と logs --follow の出力として流す
	upOut            func(file string) []string // compose up の出力（標準エラー）
	followOut        func(file string) []string // logs --follow の出力（流したあと ctx が終わるまで戻らない）
	followers        int                        // 動いている logs --follow の数
	followed         int                        // logs --follow を始めた回数
	followedServices []string                   // logs --follow で追ったサービス（始めた順）
	upAt             time.Time                  // 最後の compose up の時刻（コンテナの Created と StartedAt にする）
	stale            map[string]bool            // 作り直さないサービス（Created と StartedAt を 1 時間前にする）

	// 再起動（compose stop と start）の試験用
	stopped      bool            // compose stop のあと、start が成功するまで真（ps で exited に見せる）
	stopErr      error           // compose stop が返すエラー（止めたことにはする）
	stopBlock    bool            // true なら stop は ctx が終わるまで戻らない
	stopStarted  chan struct{}   // stop が始まったら知らせる
	startErr     error           // compose start が返すエラー
	startFails   int             // startErr を返す start の回数（0 なら毎回）
	starts       int             // compose start の回数
	startAt      time.Time       // 最後に成功した compose start の時刻（コンテナの StartedAt にする）
	oldCreated   bool            // Created を 1 時間前にする（restart はコンテナを作り直さない）
	gone         map[string]bool // コンテナが無いサービス（ps に出さない）
	noContainers bool            // ps にコンテナを 1 つも出さない
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		images: map[string]fakeImage{
			"naas-netbox:current": {ID: imgID1, Tags: []string{"naas-netbox:current", "naas-netbox:4.7.6-aaaaaaaaaaaa"}},
		},
		missingPlugins: map[string]bool{},
		stale:          map[string]bool{},
		gone:           map[string]bool{},
		restarts:       map[string]int{},
		stateOverride:  map[string]string{},
		healthOverride: map[string]string{},
	}
}

func (f *fakeDocker) lookupImage(ref string) (fakeImage, bool) {
	if img, ok := f.images[ref]; ok {
		return img, true
	}
	for _, img := range f.images {
		if img.ID == ref {
			return img, true
		}
	}
	return fakeImage{}, false
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

var pluginsEnvRe = regexp.MustCompile(`NAAS_PLUGINS: "([^"]*)"`)

func (f *fakeDocker) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, append([]string(nil), args...))
	f.stdins = append(f.stdins, stdin)
	f.mu.Unlock()
	joined := strings.Join(args, " ")
	switch {
	case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
		f.mu.Lock()
		img, ok := f.lookupImage(args[len(args)-1])
		f.mu.Unlock()
		if !ok {
			return nil, []byte("Error response from daemon: No such image: " + args[len(args)-1]), errors.New("exit status 1")
		}
		b, _ := json.Marshal(map[string]any{"Id": img.ID, "RepoTags": img.Tags})
		return b, nil, nil
	case len(args) > 1 && args[0] == "container" && args[1] == "inspect":
		f.mu.Lock()
		defer f.mu.Unlock()
		var b strings.Builder
		for _, id := range args[4:] {
			svc := strings.TrimPrefix(id, "c-")
			image := imgID1
			if svc == "netbox" && f.netboxImageID != "" {
				image = f.netboxImageID
			}
			created := f.upAt
			if f.stale[svc] || created.IsZero() || f.oldCreated {
				created = time.Now().Add(-time.Hour)
			}
			started := created
			if !f.stale[svc] && f.startAt.After(started) {
				started = f.startAt
			}
			line, _ := json.Marshal(map[string]any{"Id": id, "Image": image, "RestartCount": f.restarts[svc], "Created": created.UTC().Format(time.RFC3339Nano),
				"State": map[string]any{"Status": "running", "OOMKilled": false, "ExitCode": 0, "StartedAt": started.UTC().Format(time.RFC3339Nano)}})
			b.Write(line)
			b.WriteString("\n")
		}
		return []byte(b.String()), nil, nil
	case has(args, "compose") && has(args, "up"):
		f.mu.Lock()
		f.upAt = time.Now()
		f.ups++
		n := f.ups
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
		if f.upErr != nil && n > f.upErrAfter {
			return nil, nil, f.upErr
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
			out("stderr", " Container "+argAfter(args, "--project-name")+"-netbox-1  Stopped")
		}
		return nil, nil, f.stopErr
	case has(args, "compose") && has(args, "start"):
		f.mu.Lock()
		f.starts++
		fail := f.startErr != nil && (f.startFails == 0 || f.starts <= f.startFails)
		if !fail {
			f.stopped = false
			f.startAt = time.Now()
		}
		f.mu.Unlock()
		if out := dockercli.Output(ctx); out != nil {
			out("stderr", " Container "+argAfter(args, "--project-name")+"-postgres-1  Started")
		}
		if fail {
			return nil, nil, f.startErr
		}
		return nil, nil, nil
	case has(args, "compose") && has(args, "ps"):
		services := []string{"netbox", "netbox-worker", "postgres", "redis"}
		if body, err := os.ReadFile(argAfter(args, "--file")); err == nil && strings.Contains(string(body), "\n  mcp:\n") {
			services = append(services, "mcp")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		var b strings.Builder
		for _, svc := range services {
			if f.noContainers || f.gone[svc] {
				continue
			}
			state := "running"
			health := "healthy"
			if f.stopped {
				state, health = "exited", ""
			}
			if s, ok := f.stateOverride[svc]; ok {
				state = s
			}
			if h, ok := f.healthOverride[svc]; ok {
				health = h
			}
			fmt.Fprintf(&b, `{"Service":%q,"ID":"c-%s","State":%q,"Health":%q,"ExitCode":0}`+"\n", svc, svc, state, health)
		}
		return []byte(b.String()), nil, nil
	case has(args, "exec") && has(args, "shell"):
		script := string(stdin)
		switch {
		case strings.Contains(script, "NAAS_PLUGINS_ACTIVE"):
			body, err := os.ReadFile(argAfter(args, "--file"))
			if err != nil {
				return nil, nil, err
			}
			active := []string{}
			if m := pluginsEnvRe.FindSubmatch(body); m != nil {
				for _, k := range strings.Split(string(m[1]), ",") {
					if k != "" && !f.missingPlugins[k] {
						active = append(active, k)
					}
				}
			}
			b, _ := json.Marshal(active)
			return []byte("NAAS_PLUGINS_ACTIVE=" + string(b) + "\n"), nil, nil
		case strings.Contains(script, "NAAS_ADMIN"):
			pw := regexp.MustCompile(`_name, _email, _password = "[^"]*", "[^"]*", "([^"]*)"`).FindStringSubmatch(script)
			f.mu.Lock()
			defer f.mu.Unlock()
			switch {
			case f.adminPassword == "":
				f.adminPassword = pw[1]
				return []byte("NAAS_ADMIN=created\n"), nil, nil
			case f.adminPassword == pw[1]:
				return []byte("NAAS_ADMIN=exists_same\n"), nil, nil
			}
			return []byte("NAAS_ADMIN=exists_other\n"), nil, nil
		}
	case has(args, "exec") && strings.Contains(joined, "release.yaml"):
		return []byte("version: \"4.7.6\"\nedition: \"Community\"\n"), nil, nil
	case has(args, "logs") && has(args, "--follow"):
		service := args[len(args)-1]
		f.mu.Lock()
		f.followers++
		f.followed++
		f.followedServices = append(f.followedServices, service)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.followers--
			f.mu.Unlock()
		}()
		if out := dockercli.Output(ctx); out != nil && f.followOut != nil {
			// そのサービスの行だけを出す（docker compose logs <service> と同じ）
			for _, l := range f.followOut(argAfter(args, "--file")) {
				if svc, _ := dockercli.SplitLogPrefix(l, ""); svc == service {
					out("stdout", l)
				}
			}
		}
		<-ctx.Done()
		return nil, nil, ctx.Err()
	case has(args, "logs"):
		return []byte(args[len(args)-1] + " log line\n"), nil, nil
	}
	return nil, nil, nil
}

func has(args []string, s string) bool {
	for _, a := range args {
		if a == s {
			return true
		}
	}
	return false
}

func (f *fakeDocker) allArgs() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		b.WriteString(strings.Join(c, " ") + "\n")
	}
	return b.String()
}

func (f *fakeDocker) count(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if has(c, sub) {
			n++
		}
	}
	return n
}

// fakeTenant は tenant のジョブ API の偽物。claim のたびに lease_id を発行し、最新の lease_id だけを受け付ける。
type fakeTenant struct {
	mu         sync.Mutex
	jobs       []*clients.Job
	seq        int
	current    map[string]string // job id → 有効な lease_id
	completed  []clients.Result
	failed     []clients.Failure
	released   []string
	rejected   []string // lease が合わずに断った報告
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
	errs []error // 先頭から順に返す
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

type env struct {
	w        *Worker
	docker   *fakeDocker
	notifier *fakeNotifier
	cfg      *config.Config
}

func testLimits() config.Limits {
	l := stack.Limits{Mem: "256m", CPUs: "0.5", Pids: 128}
	return config.Limits{Netbox: l, Worker: l, Postgres: l, Redis: l, MCP: stack.Limits{Mem: "192m", CPUs: "0.25", Pids: 64}}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := t.TempDir()
	cfg := &config.Config{
		BaseDomain:          "naas.example.com",
		PublicScheme:        "http",
		PublicPort:          "8080",
		StateDir:            filepath.Join(root, "state"),
		TraefikDynamicDir:   filepath.Join(root, "dynamic"),
		TraefikEntrypoint:   "web",
		TenantEdgeNetwork:   "naas-prov-test-edge",
		TraefikTenantEdgeIP: "198.18.16.2",
		TenantSubnetPool:    netip.MustParsePrefix("198.18.0.0/20"),
		NetboxImage:         "naas-netbox:current",
		MaxConcurrentJobs:   2,
		WorkerID:            "w1",
		ClaimInterval:       10 * time.Millisecond,
		HeartbeatInterval:   time.Hour,
		HealthTimeout:       5 * time.Second,
		ProbeTimeout:        time.Second,
		Limits:              testLimits(),
		Tuning: stack.Tuning{WebWorkers: 1, WebThreads: 2, PgSharedBuffers: "32MB", PgMaxConnections: 30,
			PgWorkMem: "2MB", PgMaintenanceWorkMem: "32MB", RedisMaxMemoryPolicy: "volatile-lru"},
	}
	os.MkdirAll(cfg.StateDir, 0o700)
	os.MkdirAll(cfg.TraefikDynamicDir, 0o755)
	cat, err := catalog.Parse([]byte(`plugins:
  - key: netbox_bgp
    name: BGP
    package: netbox-bgp==0.20.2
  - key: netbox_dns
    name: DNS
    package: netbox-plugin-dns==1.7.4
`))
	if err != nil {
		t.Fatal(err)
	}
	d := newFakeDocker()
	n := &fakeNotifier{}
	return &env{
		w: &Worker{
			Cfg: cfg, Docker: d, Notifier: n, Catalog: cat,
			Store:        &stack.Store{Root: cfg.StateDir},
			Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
			pollInterval: 10 * time.Millisecond,
		},
		docker: d, notifier: n, cfg: cfg,
	}
}

func job(typ, id string, plugins ...string) *clients.Job {
	return &clients.Job{ID: "job-" + typ + "-" + id, Type: typ, Instance: clients.Instance{
		ID: "inst-" + id, NetboxID: id, OwnerEmail: "owner@example.com", OwnerName: "Owner", Plugins: plugins,
	}}
}

// runJobs はジョブを流し、報告（complete・fail・release）が n 件届くまで待つ。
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

func (e *env) composeFile(t *testing.T, id string) string {
	t.Helper()
	dir, _ := e.w.Store.Dir(id)
	b, err := os.ReadFile(filepath.Join(dir, "compose.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProvisionAndIdempotency(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("provision", "ptest-a", "netbox_dns", "netbox_bgp", "netbox_dns"))
	if len(ft.failed) != 0 || len(ft.completed) != 1 {
		t.Fatalf("completed=%v failed=%v", ft.completed, ft.failed)
	}
	if r := ft.completed[0]; r.NetboxVersion != "4.7.6" || r.NetboxImage != "naas-netbox:4.7.6-aaaaaaaaaaaa" {
		t.Errorf("result = %+v", r)
	}
	if len(e.notifier.sent) != 1 {
		t.Fatalf("sent %d messages", len(e.notifier.sent))
	}
	m := e.notifier.sent[0]
	pw, _ := m.Data["admin_password"].(string)
	if m.Template != "instance_ready" || m.To != "owner@example.com" || m.Data["url"] != "http://ptest-a.naas.example.com:8080" ||
		m.Data["admin_username"] != "admin" || m.Data["netbox_id"] != "ptest-a" || m.Data["name"] != "Owner" || len(pw) != 20 || m.IdempotencyKey != "instance_ready:inst-ptest-a" {
		t.Errorf("unexpected message: %+v", m)
	}

	// パスワードと秘密はコマンドライン引数に出ず、stdin のスクリプトにだけ入る
	if strings.Contains(e.docker.allArgs(), pw) {
		t.Error("admin password appears in docker arguments")
	}
	sec, _ := e.w.Store.LoadSecrets("ptest-a")
	for _, v := range sec.Values() {
		if strings.Contains(e.docker.allArgs(), v) {
			t.Error("secret appears in docker arguments")
		}
	}

	// compose：並びはそろえ、イメージは ID で固定し、網のアドレスを割り当てる
	compose := e.composeFile(t, "ptest-a")
	for _, want := range []string{`NAAS_PLUGINS: "netbox_bgp,netbox_dns"`, `image: "` + imgID1 + `"`, `subnet: "198.18.0.0/28"`, `io.naas.tenant: "ptest-a"`} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose lacks %s:\n%s", want, compose)
		}
	}
	if rec, err := e.w.Store.LoadImage("ptest-a"); err != nil || rec.ID != imgID1 || rec.Tag != "naas-netbox:4.7.6-aaaaaaaaaaaa" {
		t.Errorf("image record = %+v %v", rec, err)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TraefikDynamicDir, "tenant-ptest-a.yml")); err != nil {
		t.Errorf("traefik config: %v", err)
	}
	adm, _ := e.w.Store.LoadAdmin("ptest-a")
	if adm.NotifiedAt == nil || adm.Password != "" || adm.CreatedAt == nil {
		t.Errorf("admin state after notify: %+v", adm)
	}

	// 同じ provision をもう一度：通知は増えず、秘密も compose も変わらない
	ft = e.runJobs(t, job("provision", "ptest-a", "netbox_bgp", "netbox_dns"))
	if len(ft.completed) != 1 || len(ft.failed) != 0 {
		t.Fatalf("second provision: completed=%v failed=%v", ft.completed, ft.failed)
	}
	if len(e.notifier.sent) != 1 {
		t.Errorf("instance_ready sent again (%d)", len(e.notifier.sent))
	}
	sec2, _ := e.w.Store.LoadSecrets("ptest-a")
	if *sec != *sec2 {
		t.Error("secrets changed on re-provision")
	}
	if compose != e.composeFile(t, "ptest-a") {
		t.Error("compose changed on identical re-provision")
	}
	if e.w.lockCount() != 0 {
		t.Errorf("netbox_id locks left: %d", e.w.lockCount())
	}
}

// 有効期限の値が job の instance にあれば、instance_ready に渡す
func TestNotifyIncludesExpiry(t *testing.T) {
	e := newEnv(t)
	j := job("provision", "ptest-ttl")
	ttl, ext, win := 60, 30, 10
	j.Instance.TTLDays, j.Instance.ExtendDays, j.Instance.ExtendWindowDays = &ttl, &ext, &win
	ft := e.runJobs(t, j)
	if len(ft.completed) != 1 || len(e.notifier.sent) != 1 {
		t.Fatalf("completed=%v sent=%v", ft.completed, e.notifier.sent)
	}
	d := e.notifier.sent[0].Data
	if d["ttl_days"] != 60 || d["extend_days"] != 30 || d["extend_window_days"] != 10 {
		t.Errorf("data = %v", d)
	}
	// 値が無ければ渡さない
	e2 := newEnv(t)
	e2.runJobs(t, job("provision", "ptest-nottl"))
	if _, ok := e2.notifier.sent[0].Data["ttl_days"]; ok {
		t.Errorf("ttl_days sent without values: %v", e2.notifier.sent[0].Data)
	}
}

func TestProvisionUnknownPluginFails(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("provision", "ptest-u", "netbox_bgp", "unknown_plugin"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "unknown_plugin") {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if e.docker.count("up") != 0 {
		t.Error("compose up was called for an unknown plugin")
	}
}

// イメージにないプラグインを選んだら、黙って成功させずに失敗にする
func TestProvisionPluginMismatchFails(t *testing.T) {
	e := newEnv(t)
	e.docker.missingPlugins["netbox_dns"] = true
	ft := e.runJobs(t, job("provision", "ptest-m", "netbox_bgp", "netbox_dns"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || ft.failed[0].RolledBack {
		t.Fatalf("failed = %+v", ft.failed)
	}
	if msg := ft.failed[0].Error; !strings.Contains(msg, "missing [netbox_dns]") || !strings.Contains(msg, "naas-netbox:4.7.6-aaaaaaaaaaaa") {
		t.Errorf("message = %s", msg)
	}
	if len(e.notifier.sent) != 0 {
		t.Error("notified despite failure")
	}
}

// 一度記録したイメージは、NETBOX_IMAGE が組み直されても変えない。手元から消えたら再試行しない失敗
func TestImagePinned(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "ptest-p", "netbox_bgp"))
	e.docker.mu.Lock()
	e.docker.images["naas-netbox:current"] = fakeImage{ID: imgID2, Tags: []string{"naas-netbox:current", "naas-netbox:4.8.0-bbbbbbbbbbbb"}}
	e.docker.images["old"] = fakeImage{ID: imgID1, Tags: []string{"naas-netbox:4.7.6-aaaaaaaaaaaa"}}
	e.docker.mu.Unlock()

	ft := e.runJobs(t, job("reconfigure", "ptest-p", "netbox_dns"), job("provision", "ptest-p", "netbox_dns"))
	if len(ft.completed) != 2 {
		t.Fatalf("completed=%v failed=%v", ft.completed, ft.failed)
	}
	for _, r := range ft.completed {
		if r.NetboxImage != "naas-netbox:4.7.6-aaaaaaaaaaaa" {
			t.Errorf("image changed: %+v", r)
		}
	}
	if c := e.composeFile(t, "ptest-p"); !strings.Contains(c, imgID1) || strings.Contains(c, imgID2) {
		t.Errorf("compose image:\n%s", c)
	}
	// 新しいテナントは新しいイメージで作る
	ft = e.runJobs(t, job("provision", "ptest-q"))
	if len(ft.completed) != 1 || ft.completed[0].NetboxImage != "naas-netbox:4.8.0-bbbbbbbbbbbb" {
		t.Fatalf("new tenant: %+v %+v", ft.completed, ft.failed)
	}

	e.docker.mu.Lock()
	delete(e.docker.images, "old")
	e.docker.mu.Unlock()
	ft = e.runJobs(t, job("reconfigure", "ptest-p", "netbox_bgp"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "not present") {
		t.Fatalf("missing image: %+v", ft.failed)
	}
}

func TestProvisionImageMissing(t *testing.T) {
	e := newEnv(t)
	e.cfg.NetboxImage = "naas-netbox:nope"
	ft := e.runJobs(t, job("provision", "ptest-n"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "make netbox-image") {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

func TestReconfigureRollback(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "ptest-r", "netbox_bgp"))
	before := e.composeFile(t, "ptest-r")

	// 新しい構成のプラグインがイメージにない → 元の構成で起動し直して rolled_back
	e.docker.missingPlugins["netbox_dns"] = true
	ft := e.runJobs(t, job("reconfigure", "ptest-r", "netbox_bgp", "netbox_dns"))
	if len(ft.failed) != 1 {
		t.Fatalf("failed = %+v completed = %+v", ft.failed, ft.completed)
	}
	f := ft.failed[0]
	if !f.RolledBack || f.Retryable || !strings.Contains(f.Error, "rolled back to the previous configuration: [netbox_bgp], mcp=false") {
		t.Errorf("failure = %+v", f)
	}
	if after := e.composeFile(t, "ptest-r"); after != before {
		t.Errorf("compose not restored:\n%s", after)
	}

	// カタログにないプラグインでも、元の構成のまま running に戻す
	ft = e.runJobs(t, job("reconfigure", "ptest-r", "nope_plugin"))
	if len(ft.failed) != 1 || !ft.failed[0].RolledBack {
		t.Fatalf("unknown plugin: %+v", ft.failed)
	}

	// 巻き戻しも失敗したら rolled_back を付けない
	e.docker.missingPlugins = map[string]bool{}
	e.docker.upErr = errors.New("daemon down")
	e.docker.upErrAfter = 0
	ft = e.runJobs(t, job("reconfigure", "ptest-r", "netbox_dns"))
	if len(ft.failed) != 1 || ft.failed[0].RolledBack || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "rollback to [netbox_bgp], mcp=false also failed") {
		t.Fatalf("rollback failure: %+v", ft.failed)
	}
}

// MCP サーバーの付け外し：compose のサービスと Traefik の経路が一緒に変わり、巻き戻しでは両方とも元に戻る
func TestReconfigureMCP(t *testing.T) {
	e := newEnv(t)
	traefik := func() string {
		b, err := os.ReadFile(filepath.Join(e.cfg.TraefikDynamicDir, "tenant-ptest-m.yml"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	withMCP := func(j *clients.Job, on bool) *clients.Job { j.Instance.MCPEnabled = on; return j }

	ft := e.runJobs(t, withMCP(job("provision", "ptest-m", "netbox_bgp"), true))
	if len(ft.completed) != 1 {
		t.Fatalf("provision: %+v", ft.failed)
	}
	if c := e.composeFile(t, "ptest-m"); !strings.Contains(c, "\n  mcp:\n") || !strings.Contains(c, `NETBOX_URL: "http://netbox:8080/"`) {
		t.Fatalf("mcp not rendered:\n%s", c)
	}
	if tr := traefik(); !strings.Contains(tr, "tenant-ptest-m_mcp:") || !strings.Contains(tr, "http://naas-t-ptest-m-mcp:8000") {
		t.Fatalf("mcp route not written:\n%s", tr)
	}
	withRoute := traefik()

	// 外す変更が失敗したら、MCP サーバーごと元の構成に戻す（Traefik の経路も残す）
	before := e.composeFile(t, "ptest-m")
	e.docker.missingPlugins["netbox_dns"] = true
	ft = e.runJobs(t, withMCP(job("reconfigure", "ptest-m", "netbox_dns"), false))
	if len(ft.failed) != 1 || !ft.failed[0].RolledBack || !strings.Contains(ft.failed[0].Error, "[netbox_bgp], mcp=true") {
		t.Fatalf("rollback: %+v", ft.failed)
	}
	if after := e.composeFile(t, "ptest-m"); after != before {
		t.Errorf("compose not restored:\n%s", after)
	}
	if traefik() != withRoute {
		t.Errorf("traefik changed by a rolled-back reconfigure:\n%s", traefik())
	}

	// 外す：サービスと経路の両方が消え、NetBox 本体の経路は /mcp を除いたまま
	e.docker.missingPlugins = map[string]bool{}
	ft = e.runJobs(t, withMCP(job("reconfigure", "ptest-m", "netbox_bgp"), false))
	if len(ft.completed) != 1 {
		t.Fatalf("disable: %+v", ft.failed)
	}
	if c := e.composeFile(t, "ptest-m"); strings.Contains(c, "\n  mcp:\n") {
		t.Errorf("mcp still rendered:\n%s", c)
	}
	if tr := traefik(); strings.Contains(tr, "_mcp") || !strings.Contains(tr, "!(Path(`/mcp`)") {
		t.Errorf("traefik after disable:\n%s", tr)
	}
	// 付け外しで netbox の定義は変わらない（netbox を作り直さない）
	nb := func(c string) string {
		return c[strings.Index(c, "\n  netbox:\n"):strings.Index(c, "\n  netbox-worker:\n")]
	}
	if nb(e.composeFile(t, "ptest-m")) != nb(before) {
		t.Errorf("netbox service changed by toggling mcp")
	}
}

// 失敗したサービスのログを付ける（MCP サーバーが原因なら mcp のログ）
func TestFailureAttachesFailedServiceLogs(t *testing.T) {
	e := newEnv(t)
	e.docker.healthOverride["mcp"] = "unhealthy"
	j := job("provision", "ptest-l")
	j.Instance.MCPEnabled = true
	ft := e.runJobs(t, j)
	if len(ft.failed) != 1 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	msg := ft.failed[0].Error
	if !strings.Contains(msg, "mcp container is unhealthy") || !strings.Contains(msg, "--- mcp logs ---\nmcp log line") || strings.Contains(msg, "netbox logs") {
		t.Errorf("error = %q", msg)
	}
	// どのサービスか分からない失敗（compose up）は netbox のログ
	e2 := newEnv(t)
	e2.docker.upErr = errors.New("boom")
	ft = e2.runJobs(t, job("provision", "ptest-l2"))
	if len(ft.failed) != 1 || !strings.Contains(ft.failed[0].Error, "--- netbox logs ---\nnetbox log line") {
		t.Errorf("up failure = %+v", ft.failed)
	}
}

func TestReconfigure(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("reconfigure", "ptest-d", "netbox_bgp"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable {
		t.Fatalf("reconfigure without state should fail permanently: %+v", ft.failed)
	}
	e.runJobs(t, job("provision", "ptest-d", "netbox_bgp"))
	ft = e.runJobs(t, job("reconfigure", "ptest-d", "netbox_dns"))
	if len(ft.completed) != 1 || ft.completed[0].NetboxImage == "" {
		t.Fatalf("reconfigure: %+v %+v", ft.completed, ft.failed)
	}
	if !strings.Contains(e.composeFile(t, "ptest-d"), `NAAS_PLUGINS: "netbox_dns"`) {
		t.Errorf("plugins not updated")
	}
	if len(e.notifier.sent) != 1 {
		t.Errorf("reconfigure must not notify (%d)", len(e.notifier.sent))
	}
}

// この仕組みより前に作ったテナント：網は作り直さず、動いているコンテナのイメージを記録する
func TestLegacyTenant(t *testing.T) {
	e := newEnv(t)
	sec, _, _ := e.w.Store.EnsureSecrets("ptest-l")
	if _, err := e.w.Store.WriteStack("ptest-l", []byte("services:\n  netbox:\n    environment:\n      NAAS_PLUGINS: \"netbox_bgp\"\n"), stack.EnvFiles(sec)); err != nil {
		t.Fatal(err)
	}
	e.docker.netboxImageID = imgID2
	e.docker.images["legacy"] = fakeImage{ID: imgID2}
	ft := e.runJobs(t, job("reconfigure", "ptest-l", "netbox_dns"))
	if len(ft.completed) != 1 {
		t.Fatalf("legacy reconfigure: %+v", ft.failed)
	}
	c := e.composeFile(t, "ptest-l")
	if strings.Contains(c, "ipam") || !strings.Contains(c, "  default: {}") || !strings.Contains(c, imgID2) {
		t.Errorf("legacy compose:\n%s", c)
	}
	if ft.completed[0].NetboxImage != imgID2 {
		t.Errorf("image without tag should be reported by id: %+v", ft.completed[0])
	}
	if _, err := e.w.Store.LoadNetwork("ptest-l"); err == nil {
		t.Error("legacy tenant got a subnet record")
	}
}

func TestSubnetPoolExhausted(t *testing.T) {
	e := newEnv(t)
	e.cfg.TenantSubnetPool = netip.MustParsePrefix("198.18.0.0/28")
	ft := e.runJobs(t, job("provision", "ptest-x1"))
	if len(ft.completed) != 1 {
		t.Fatalf("first: %+v", ft.failed)
	}
	ft = e.runJobs(t, job("provision", "ptest-x2"))
	if len(ft.failed) != 1 || ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "no free /28") {
		t.Fatalf("second: %+v", ft.failed)
	}
	// destroy で解放すると使える
	e.runJobs(t, job("destroy", "ptest-x1"))
	ft = e.runJobs(t, job("provision", "ptest-x2"))
	if len(ft.completed) != 1 {
		t.Fatalf("after release: %+v", ft.failed)
	}
}

// 通知の判定を、ensureAdmin から通知までの実際の流れで確かめる
func TestNotifyFlow(t *testing.T) {
	t.Run("通知の失敗のあと、同じパスワードの管理者がいれば通知する", func(t *testing.T) {
		e := newEnv(t)
		e.notifier.errs = []error{errors.New("notifier down")}
		ft := e.runJobs(t, job("provision", "ptest-b"))
		if len(ft.failed) != 1 || !ft.failed[0].Retryable {
			t.Fatalf("expected retryable failure, got %+v", ft.failed)
		}
		adm, _ := e.w.Store.LoadAdmin("ptest-b")
		ft = e.runJobs(t, job("provision", "ptest-b"))
		if len(ft.completed) != 1 {
			t.Fatalf("retry: %+v", ft.failed)
		}
		if len(e.notifier.sent) != 1 || e.notifier.sent[0].Data["admin_password"] != adm.Password {
			t.Errorf("notification after retry: %+v", e.notifier.sent)
		}
		if e.docker.count("shell") < 2 {
			t.Errorf("admin script runs = %d", e.docker.count("shell"))
		}
	})
	t.Run("別のパスワードの管理者がいれば通知しない", func(t *testing.T) {
		e := newEnv(t)
		e.docker.adminPassword = "SomebodyElsesPassword9"
		ft := e.runJobs(t, job("provision", "ptest-c"))
		if len(ft.completed) != 1 {
			t.Fatalf("provision: %+v", ft.failed)
		}
		if len(e.notifier.sent) != 0 {
			t.Errorf("notified with a password that does not work: %+v", e.notifier.sent)
		}
		adm, _ := e.w.Store.LoadAdmin("ptest-c")
		if adm.NotifiedAt != nil || adm.CreatedAt != nil {
			t.Errorf("admin state: %+v", adm)
		}
	})
	t.Run("通知済みなら管理者に触らない", func(t *testing.T) {
		e := newEnv(t)
		e.runJobs(t, job("provision", "ptest-k"))
		e.docker.adminPassword = "ChangedByTheUser234"
		shells := e.docker.count("shell")
		ft := e.runJobs(t, job("provision", "ptest-k"))
		if len(ft.completed) != 1 || len(e.notifier.sent) != 1 {
			t.Fatalf("re-provision: %+v sent=%d", ft.failed, len(e.notifier.sent))
		}
		// 2 回目はプラグインの確認だけ（管理者のスクリプトは流さない）
		if got := e.docker.count("shell") - shells; got != 1 {
			t.Errorf("shell runs on re-provision = %d", got)
		}
	})
}

func TestNeedNotify(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		st     *stack.AdminState
		result string
		want   bool
	}{
		{"created", &stack.AdminState{}, AdminCreated, true},
		{"exists with the same password", &stack.AdminState{}, AdminExistsSame, true},
		{"exists with another password", &stack.AdminState{CreatedAt: &now}, AdminExistsOther, false},
		{"not checked", &stack.AdminState{}, "", false},
		{"already notified", &stack.AdminState{NotifiedAt: &now}, AdminCreated, false},
		{"nil", nil, AdminCreated, false},
	}
	for _, c := range cases {
		if got := NeedNotify(c.st, c.result); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestEvaluateHealth(t *testing.T) {
	type svc struct{ state, health string }
	healthy := map[string]svc{"netbox": {"running", "healthy"}, "netbox-worker": {"running", "healthy"}, "postgres": {"running", "healthy"}, "redis": {"running", "healthy"}}
	with := func(over map[string]svc) map[string]svc {
		m := map[string]svc{}
		for k, v := range healthy {
			m[k] = v
		}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name     string
		services map[string]svc
		restarts map[string]int
		baseline map[string]int
		oom      string
		mcp      bool
		done     bool
		errSub   string
	}{
		{name: "all healthy", services: healthy, done: true},
		{name: "netbox starting", services: with(map[string]svc{"netbox": {"running", "starting"}})},
		{name: "worker still starting", services: with(map[string]svc{"netbox-worker": {"running", "starting"}})},
		{name: "redis without healthcheck", services: with(map[string]svc{"redis": {"running", ""}}), done: true},
		{name: "netbox missing", services: map[string]svc{"postgres": {"running", "healthy"}}},
		{name: "netbox exited", services: with(map[string]svc{"netbox": {"exited", ""}}), errSub: "netbox container exited"},
		{name: "netbox unhealthy", services: with(map[string]svc{"netbox": {"running", "unhealthy"}}), errSub: "unhealthy"},
		{name: "worker unhealthy waits", services: with(map[string]svc{"netbox-worker": {"running", "unhealthy"}})},
		{name: "postgres restarting", services: with(map[string]svc{"postgres": {"restarting", ""}}), errSub: "postgres is restarting"},
		{name: "worker exited", services: with(map[string]svc{"netbox-worker": {"exited", ""}}), errSub: "netbox-worker container exited"},
		{name: "redis dead", services: with(map[string]svc{"redis": {"dead", ""}}), errSub: "redis container dead"},
		{name: "restart count grew", services: healthy, restarts: map[string]int{"netbox": 1}, errSub: "netbox restarted 1 time"},
		{name: "old restarts are ignored", services: healthy, restarts: map[string]int{"postgres": 3}, baseline: map[string]int{"c-postgres": 3}, done: true},
		{name: "oom", services: with(map[string]svc{"netbox": {"running", "starting"}}), oom: "netbox", errSub: "OOM"},
		// MCP サーバー：有効なら healthy まで待つ。無効なら見ない（消える途中のコンテナが残っていても待たない）
		{name: "mcp healthy", services: with(map[string]svc{"mcp": {"running", "healthy"}}), mcp: true, done: true},
		{name: "mcp missing waits", services: healthy, mcp: true},
		{name: "mcp starting waits", services: with(map[string]svc{"mcp": {"running", "starting"}}), mcp: true},
		{name: "mcp unhealthy", services: with(map[string]svc{"mcp": {"running", "unhealthy"}}), mcp: true, errSub: "mcp container is unhealthy"},
		{name: "mcp oom", services: with(map[string]svc{"mcp": {"running", "starting"}}), mcp: true, oom: "mcp", errSub: "mcp was killed by the OOM"},
		{name: "mcp ignored when disabled", services: with(map[string]svc{"mcp": {"exited", ""}}), done: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var states []dockercli.ServiceState
			var inspected []dockercli.ContainerState
			for name, s := range c.services {
				states = append(states, dockercli.ServiceState{Service: name, State: s.state, Health: s.health, ID: "c-" + name})
				inspected = append(inspected, dockercli.ContainerState{ID: "c-" + name, RestartCount: c.restarts[name], OOMKilled: c.oom == name})
			}
			baseline := c.baseline
			if baseline == nil {
				baseline = map[string]int{}
			}
			_, done, err := evaluateHealth(states, inspected, baseline, c.mcp)
			if c.errSub != "" {
				if err == nil || !strings.Contains(err.Error(), c.errSub) {
					t.Fatalf("err = %v, want %q", err, c.errSub)
				}
				return
			}
			if err != nil || done != c.done {
				t.Fatalf("done=%v err=%v, want done=%v", done, err, c.done)
			}
		})
	}
}

// 再起動を繰り返すコンテナは、HEALTH_TIMEOUT を待たずに失敗にする
func TestWaitHealthyFailsFastOnRestart(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = time.Minute
	e.docker.healthOverride["netbox"] = "starting" // いつまでも healthy にならない
	go func() {
		time.Sleep(100 * time.Millisecond)
		e.docker.mu.Lock()
		e.docker.restarts["netbox-worker"] = 2
		e.docker.mu.Unlock()
	}()
	start := time.Now()
	ft := e.runJobs(t, job("provision", "ptest-w"))
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("waited %s", took)
	}
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "netbox-worker restarted 2 time(s)") {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

// 起動前からある再起動の回数は数えない（reconfigure で作り直さないコンテナ）
func TestWaitHealthyIgnoresOldRestarts(t *testing.T) {
	e := newEnv(t)
	e.docker.restarts["postgres"] = 5
	ft := e.runJobs(t, job("provision", "ptest-o"))
	if len(ft.completed) != 1 {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

func TestWaitHealthyTimeout(t *testing.T) {
	e := newEnv(t)
	e.cfg.HealthTimeout = 200 * time.Millisecond
	e.docker.healthOverride["netbox"] = "starting"
	ft := e.runJobs(t, job("provision", "ptest-t"))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable || !strings.Contains(ft.failed[0].Error, "timed out waiting") {
		t.Fatalf("failed = %+v", ft.failed)
	}
}

func TestDestroy(t *testing.T) {
	e := newEnv(t)
	e.runJobs(t, job("provision", "ptest-e"))
	second := job("destroy", "ptest-e")
	second.ID += "-again"
	ft := e.runJobs(t, job("destroy", "ptest-e"), second)
	if len(ft.completed) != 2 || len(ft.failed) != 0 {
		t.Fatalf("destroy: completed=%d failed=%+v", len(ft.completed), ft.failed)
	}
	if _, err := os.Stat(filepath.Join(e.cfg.TraefikDynamicDir, "tenant-ptest-e.yml")); !os.IsNotExist(err) {
		t.Error("traefik config still exists")
	}
	dir, _ := e.w.Store.Dir("ptest-e")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("state dir still exists")
	}
	args := e.docker.allArgs()
	if !strings.Contains(args, "compose --project-name naas-t-ptest-e --file "+filepath.Join(dir, "compose.yaml")+" down --volumes") {
		t.Errorf("down with compose file not called:\n%s", args)
	}
	// 2 回目は compose ファイルがないので -f なしで down し、ラベルで後始末する
	if !strings.Contains(args, "compose --project-name naas-t-ptest-e down --volumes") {
		t.Errorf("down without file not called:\n%s", args)
	}
	if !strings.Contains(args, "volume ls --quiet --filter label=com.docker.compose.project=naas-t-ptest-e") {
		t.Errorf("leftover cleanup not called:\n%s", args)
	}
}

func TestInvalidJobs(t *testing.T) {
	e := newEnv(t)
	ft := e.runJobs(t, job("provision", "../etc"), job("explode", "ptest-f"))
	if len(ft.failed) != 2 {
		t.Fatalf("failed = %+v", ft.failed)
	}
	for _, f := range ft.failed {
		if f.Retryable {
			t.Errorf("should not be retryable: %+v", f)
		}
	}
	if n := len(e.docker.calls); n != 0 {
		t.Errorf("docker called %d times for invalid jobs", n)
	}
}

func TestUpFailureIsRetryableAndRedacted(t *testing.T) {
	e := newEnv(t)
	sec, _, _ := e.w.Store.EnsureSecrets("ptest-g")
	e.docker.upErr = errors.New("boom: password " + sec.PostgresPassword + " rejected")
	ft := e.runJobs(t, job("provision", "ptest-g"))
	if len(ft.failed) != 1 || !ft.failed[0].Retryable {
		t.Fatalf("failed = %+v", ft.failed)
	}
	msg := ft.failed[0].Error
	if strings.Contains(msg, sec.PostgresPassword) || !strings.Contains(msg, "[REDACTED]") {
		t.Errorf("secret not redacted: %s", msg)
	}
	if !strings.Contains(msg, "netbox log line") {
		t.Errorf("logs not attached: %s", msg)
	}
}

func TestHeartbeatLockLost(t *testing.T) {
	e := newEnv(t)
	e.cfg.HeartbeatInterval = 20 * time.Millisecond
	e.docker.upBlock = true
	ft := newFakeTenant(job("provision", "ptest-h"))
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
	ft := newFakeTenant(job("provision", "ptest-i"))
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
	if len(ft.completed) != 0 || len(ft.failed) != 0 || len(ft.released) != 1 || ft.released[0] != "job-provision-ptest-i" {
		t.Errorf("job must be released: completed=%v failed=%v released=%v", ft.completed, ft.failed, ft.released)
	}
}

// 同じジョブ ID を二重に取った（期限切れで同じ worker_id が取り直した）場合、報告が通るのは新しい lease だけ
func TestSameJobClaimedTwice(t *testing.T) {
	e := newEnv(t)
	j := job("provision", "ptest-dup")
	ft := e.runJobsN(t, 2, j, j)
	if len(ft.completed) != 1 || len(ft.failed) != 0 {
		t.Fatalf("completed=%v failed=%v", ft.completed, ft.failed)
	}
	if len(ft.rejected) != 1 || !strings.HasPrefix(ft.rejected[0], "complete:lease-1") {
		t.Errorf("old lease must be rejected: %v", ft.rejected)
	}
	if len(e.notifier.sent) != 1 {
		t.Errorf("instance_ready sent %d times", len(e.notifier.sent))
	}
	if e.w.lockCount() != 0 {
		t.Errorf("netbox_id locks left: %d", e.w.lockCount())
	}
}

func TestLockIDHonoursContext(t *testing.T) {
	w := &Worker{}
	unlock, err := w.lockID(context.Background(), "ptest-z")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := w.lockID(ctx, "ptest-z"); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second lock: %v", err)
	}
	if w.lockCount() != 1 {
		t.Errorf("locks = %d, want 1", w.lockCount())
	}
	unlock()
	if w.lockCount() != 0 {
		t.Errorf("lock not removed after use: %d", w.lockCount())
	}
	// 別の ID は待たない
	u1, _ := w.lockID(context.Background(), "a-1")
	u2, err := w.lockID(context.Background(), "a-2")
	if err != nil {
		t.Fatal(err)
	}
	u1()
	u2()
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

func TestImmutableTag(t *testing.T) {
	cases := map[string][]string{
		"naas-netbox:4.7.6-aaaaaaaaaaaa": {"naas-netbox:current", "naas-netbox:4.7.6-aaaaaaaaaaaa"},
		"":                               {"naas-netbox:current", "naas-netbox:latest"},
	}
	for want, tags := range cases {
		if got := immutableTag(tags); got != want {
			t.Errorf("immutableTag(%v) = %q", tags, got)
		}
	}
}
