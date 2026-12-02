//go:build integration

// 実機の Docker を使った結合テスト。provisioner をコンテナで動かし（docker.sock をマウント）、
// tenant と notifier は httptest の偽物にして、provision → reconfigure → destroy を流す。
//
// 前提：naas-netbox:current と naas-provisioner:dev が組まれていること（make test-integration が組む）。
// ホストに公開するポートは 18301（Traefik）と 18302（provisioner）。作るものは ptest- / naas-prov-test- で始まる。
// テナントの網は 198.18.224.0/24 から割り当てる（開発環境のテナントの 198.18.0.0/20 とも、HaaS の結合試験の
// 198.18.248.0/24・198.18.249.0/24 ともぶつからない）。
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	edgeNetwork   = "naas-prov-test-edge"
	stateVolume   = "naas-prov-test-state"
	dynamicVolume = "naas-prov-test-dynamic"
	traefikName   = "naas-prov-test-traefik"
	provName      = "naas-prov-test-provisioner"
	traefikPort   = "18301"
	provPort      = "18302"
	baseDomain    = "naas.test"
	apiToken      = "integration-test-token"
	tenantPool    = "198.18.224.0/24"
	firstSubnet   = "198.18.224.0/28" // tenantPool から最初に割り当てる /28
)

var (
	netboxImage = envOr("NETBOX_IMAGE", "naas-netbox:current")
	provImage   = envOr("PROVISIONER_IMAGE", "naas-provisioner:dev")
	traefikImg  = envOr("TRAEFIK_IMAGE", "docker.io/traefik:v3.6")
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func docker(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := docker(t, "", args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// ---- tenant と notifier の偽物 ----

type result struct {
	JobID      string
	Completed  bool
	Version    string
	Image      string
	Error      string
	Retryable  bool
	RolledBack bool
}

type fakeAPI struct {
	mu         sync.Mutex
	queue      []map[string]any
	results    chan result
	heartbeats map[string]int
	messages   []map[string]any
	leases     map[string]string // job id → 有効な lease_id（tenant と同じく id と lease_id の両方で照合する）
	leaseSeq   int
}

func (f *fakeAPI) enqueue(job map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, job)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+apiToken {
		http.Error(w, `{"error":{"code":"unauthorized","message":"bad token"}}`, http.StatusUnauthorized)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(parts) == 4 && parts[1] == "jobs" {
		if lease, _ := body["lease_id"].(string); lease == "" || f.leases[parts[2]] != lease {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"job_not_owned","message":"lease mismatch"}}`)
			return
		}
		// リースが終わるのは complete・fail・release だけ（heartbeat とジョブのログ（logs）は、リースを持ったまま何度も送る。
		// docs/job-log-design.md 3.1）
		if parts[3] == "complete" || parts[3] == "fail" || parts[3] == "release" {
			delete(f.leases, parts[2])
		}
	}
	switch {
	case r.URL.Path == "/v1/jobs/claim":
		if len(f.queue) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		job := f.queue[0]
		f.queue = f.queue[1:]
		f.leaseSeq++
		lease := fmt.Sprintf("lease-%d", f.leaseSeq)
		job["lease_id"] = lease
		f.leases[job["id"].(string)] = lease
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"job": job})
	case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "heartbeat":
		f.heartbeats[parts[2]]++
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "complete":
		res, _ := body["result"].(map[string]any)
		v, _ := res["netbox_version"].(string)
		img, _ := res["netbox_image"].(string)
		f.results <- result{JobID: parts[2], Completed: true, Version: v, Image: img}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "fail":
		msg, _ := body["error"].(string)
		retry, _ := body["retryable"].(bool)
		rb, _ := body["rolled_back"].(bool)
		f.results <- result{JobID: parts[2], Error: msg, Retryable: retry, RolledBack: rb}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "release":
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[1] == "jobs" && parts[3] == "logs":
		// ジョブのログは受け取って捨てる（中身は単体試験と tenant の結合試験で確かめる）
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/v1/messages":
		f.messages = append(f.messages, body)
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"id":"m%d"}`, len(f.messages))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAPI) messageCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.messages)
}

var jobSeq int

func (f *fakeAPI) run(t *testing.T, typ, netboxID string, plugins []string, timeout time.Duration) (result, time.Duration) {
	t.Helper()
	return f.runMCP(t, typ, netboxID, plugins, withoutMCP, timeout)
}

// mcpOption は job の instance の mcp_enabled（runMCP の引数を取り違えにくくする）。
type mcpOption bool

const (
	withMCP    mcpOption = true
	withoutMCP mcpOption = false
)

// runMCP は run と同じで、job の instance の mcp_enabled を決められる。
func (f *fakeAPI) runMCP(t *testing.T, typ, netboxID string, plugins []string, mcp mcpOption, timeout time.Duration) (result, time.Duration) {
	t.Helper()
	jobSeq++
	id := fmt.Sprintf("job-%d-%s", jobSeq, typ)
	if plugins == nil {
		plugins = []string{}
	}
	f.enqueue(map[string]any{
		"id": id, "type": typ, "attempts": 1,
		"instance": map[string]any{
			"id": "inst-" + netboxID, "netbox_id": netboxID,
			"fqdn": netboxID + "." + baseDomain, "url": "http://" + netboxID + "." + baseDomain + ":" + traefikPort,
			"owner_id": "u1", "owner_email": "owner@example.com", "owner_name": "結合テスト",
			"status": "provisioning", "plugins": plugins, "mcp_enabled": bool(mcp),
		},
	})
	start := time.Now()
	deadline := time.After(timeout)
	for {
		select {
		case r := <-f.results:
			if r.JobID != id {
				t.Fatalf("unexpected result for %s: %+v", r.JobID, r)
			}
			return r, time.Since(start)
		case <-deadline:
			logs, _ := docker(t, "", "logs", "--tail", "50", provName)
			t.Fatalf("%s %s did not finish within %s\nprovisioner logs:\n%s", typ, netboxID, timeout, logs)
		}
	}
}

// ---- 準備と後始末 ----

func cleanup(t *testing.T) {
	for _, name := range []string{provName, traefikName} {
		docker(t, "", "rm", "--force", "--volumes", name)
	}
	// テストで作ったテナントのプロジェクトを消す
	out, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project")
	if out != "" {
		for _, id := range strings.Fields(out) {
			proj, _ := docker(t, "", "inspect", "--format", `{{index .Config.Labels "com.docker.compose.project"}}`, id)
			if strings.HasPrefix(proj, "naas-t-ptest-") {
				docker(t, "", "rm", "--force", "--volumes", id)
			}
		}
	}
	vols, _ := docker(t, "", "volume", "ls", "--quiet", "--filter", "name=naas-t-ptest-")
	for _, v := range strings.Fields(vols) {
		docker(t, "", "volume", "rm", "--force", v)
	}
	nets, _ := docker(t, "", "network", "ls", "--quiet", "--filter", "name=naas-t-ptest-")
	for _, n := range strings.Fields(nets) {
		docker(t, "", "network", "rm", n)
	}
	docker(t, "", "volume", "rm", "--force", stateVolume, dynamicVolume)
	docker(t, "", "network", "rm", edgeNetwork)
}

// volumeExec は名前付きボリュームの中でシェルを動かす（provisioner のイメージを借りる）。
func volumeExec(t *testing.T, stdin string, script string) string {
	t.Helper()
	out, err := docker(t, stdin, "run", "--rm", "-i",
		"-v", stateVolume+":/state", "-v", dynamicVolume+":/dynamic",
		"--entrypoint", "sh", provImage, "-c", script)
	if err != nil {
		t.Fatalf("volume exec: %v\n%s", err, out)
	}
	return out
}

const commonTraefik = `http:
  middlewares:
    tenant-headers:
      headers:
        customResponseHeaders:
          X-NaaS-Test: "1"
          # deploy/traefik/naas.*.yml と同じく、granian の Server ヘッダーを消す
          Server: ""
    # MCP サーバーの経路（本番では回数の上限も付く）。uvicorn の Server ヘッダーを消す
    tenant-mcp:
      headers:
        customResponseHeaders:
          X-NaaS-Test: "mcp"
          Server: ""
`

// missingPlugin はカタログにあるがイメージには入っていないプラグイン（reconfigure の巻き戻しを起こすのに使う）
const missingPlugin = "netbox_naas_missing"

func setup(t *testing.T, apiURL string, extraEnv ...string) {
	cleanup(t)
	mustDocker(t, "network", "create", edgeNetwork)
	mustDocker(t, "volume", "create", stateVolume)
	mustDocker(t, "volume", "create", dynamicVolume)
	// 共通の動的設定（本番では別の担当が置く tenant-headers@file）
	volumeExec(t, commonTraefik, "cat > /dynamic/common.yml")

	mustDocker(t, "run", "--detach", "--name", traefikName, "--network", edgeNetwork,
		"-p", "127.0.0.1:"+traefikPort+":80",
		"-v", dynamicVolume+":/dynamic:ro",
		traefikImg,
		"--providers.file.directory=/dynamic", "--providers.file.watch=true",
		"--entryPoints.web.address=:80", "--log.level=INFO")

	// MCP サーバー（uvicorn）が X-Forwarded-* を信じる相手として、この網での Traefik のアドレスを渡す
	traefikIP := mustDocker(t, "inspect", "--format", `{{(index .NetworkSettings.Networks "`+edgeNetwork+`").IPAddress}}`, traefikName)

	catalog, err := os.ReadFile("../../../plugins/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	catalog = append(catalog, []byte("  - key: "+missingPlugin+"\n    name: Missing\n    package: netbox-naas-missing==0.0.1\n")...)
	args := []string{"create", "--name", provName, "--network", edgeNetwork,
		"-p", "127.0.0.1:" + provPort + ":8080",
		"--add-host", "host.docker.internal:host-gateway",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", stateVolume + ":/var/lib/naas/tenants",
		"-v", dynamicVolume + ":/dynamic",
		"-e", "TENANT_URL=" + apiURL,
		"-e", "NOTIFIER_URL=" + apiURL,
		"-e", "INTERNAL_API_TOKEN=" + apiToken,
		"-e", "PROVISIONER_API_TOKEN=" + apiToken,
		"-e", "BASE_DOMAIN=" + baseDomain,
		"-e", "PUBLIC_SCHEME=http",
		"-e", "PUBLIC_PORT=" + traefikPort,
		"-e", "TRAEFIK_DYNAMIC_DIR=/dynamic",
		"-e", "TRAEFIK_ENTRYPOINT=web",
		"-e", "TRAEFIK_TLS=false",
		"-e", "TRAEFIK_PROBE_URL=http://" + traefikName + ":80",
		"-e", "TENANT_EDGE_NETWORK=" + edgeNetwork,
		"-e", "TRAEFIK_TENANT_EDGE_IP=" + traefikIP,
		"-e", "NETBOX_IMAGE=" + netboxImage,
		"-e", "PLUGIN_CATALOG_FILE=/catalog.yaml",
		"-e", "WORKER_ID=integration",
		"-e", "HEARTBEAT_INTERVAL=5s",
		"-e", "HEALTH_TIMEOUT=20m",
		"-e", "TENANT_SUBNET_POOL=" + tenantPool}
	for _, e := range extraEnv {
		args = append(args, "-e", e)
	}
	mustDocker(t, append(args, provImage)...)
	// カタログはバインドマウントせず、コンテナにコピーする（本番と同じくホストのパスに依存しない）
	tmp := t.TempDir() + "/catalog.yaml"
	os.WriteFile(tmp, catalog, 0o644)
	mustDocker(t, "cp", tmp, provName+":/catalog.yaml")
	mustDocker(t, "start", provName)

	waitHTTP(t, "http://127.0.0.1:"+provPort+"/readyz", 60*time.Second)
}

func waitHTTP(t *testing.T, u string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		resp, err := http.Get(u)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d %s", u, resp.StatusCode, body)
			}
		} else if time.Now().After(deadline) {
			t.Fatalf("%s: %v", u, err)
		}
		time.Sleep(time.Second)
	}
}

// ---- NetBox への HTTP（Traefik 経由） ----

// tenantClient は URL のホスト名にかかわらず Traefik（127.0.0.1:18301）につなぐクライアント。
func tenantClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, "127.0.0.1:"+traefikPort)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func origin(netboxID string) string {
	return "http://" + netboxID + "." + baseDomain + ":" + traefikPort
}

var csrfRe = regexp.MustCompile(`name="csrfmiddlewaretoken" value="([^"]+)"`)

// login は管理者で画面にログインし、セッション付きのクライアントを返す。
func login(t *testing.T, netboxID, password string) *http.Client {
	t.Helper()
	c := tenantClient()
	resp, err := c.Get(origin(netboxID) + "/login/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /login/ = %d", resp.StatusCode)
	}
	m := csrfRe.FindSubmatch(body)
	if m == nil {
		t.Fatal("csrf token not found on login page")
	}
	form := url.Values{"username": {"admin"}, "password": {password}, "csrfmiddlewaretoken": {string(m[1])}, "next": {"/"}}
	req, _ := http.NewRequest(http.MethodPost, origin(netboxID)+"/login/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin(netboxID))
	req.Header.Set("Referer", origin(netboxID)+"/login/")
	resp, err = c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
		t.Fatalf("login failed: %d Location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, err = c.Get(origin(netboxID) + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET / after login = %d", resp.StatusCode)
	}
	return c
}

// statusPlugins はセッションで /api/status/ を読み、有効なプラグインの名前を返す。
func statusPlugins(t *testing.T, c *http.Client, netboxID string) (map[string]any, string) {
	t.Helper()
	resp, err := c.Get(origin(netboxID) + "/api/status/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("/api/status/ = %d %s", resp.StatusCode, b)
	}
	var st struct {
		NetboxVersion string         `json:"netbox-version"`
		Plugins       map[string]any `json:"plugins"`
	}
	json.NewDecoder(resp.Body).Decode(&st)
	return st.Plugins, st.NetboxVersion
}

// provisionToken は管理者（admin）の API トークンを発行し、そのトークンで API を呼べることを確かめる。
// MCP サーバーに Bearer で送る値（v2 は nbt_<key>.<token>、v1 はトークンそのもの）を返す。
func provisionToken(t *testing.T, netboxID, password string) string {
	t.Helper()
	return provisionTokenFor(t, netboxID, "admin", password)
}

// provisionTokenFor は username の API トークンを発行する（provisionToken と同じ）。
func provisionTokenFor(t *testing.T, netboxID, username, password string) string {
	t.Helper()
	c := tenantClient()
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	req, _ := http.NewRequest(http.MethodPost, origin(netboxID)+"/api/users/tokens/provision/", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("token provision = %d %s", resp.StatusCode, raw)
	}
	var tok map[string]any
	json.Unmarshal(raw, &tok)
	// v2 トークンは "Bearer nbt_<key>.<token>"、v1 は "Token <token>"
	var auth, bearer string
	key, _ := tok["key"].(string)
	plain, _ := tok["token"].(string)
	if v, _ := tok["version"].(float64); v == 2 && key != "" {
		bearer = "nbt_" + key + "." + plain
		auth = "Bearer " + bearer
	} else {
		bearer = plain
		auth = "Token " + plain
	}
	// 確かめる API は、権限の無い利用者でも通るもの（認証が通れば 200）
	req, _ = http.NewRequest(http.MethodGet, origin(netboxID)+"/api/authentication-check/", nil)
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	resp2, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("API with token = %d %s (token response keys: %v)", resp2.StatusCode, b, keys(tok))
	}
	return bearer
}

func keys(m map[string]any) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func projectContainers(t *testing.T, project string) []string {
	out, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+project)
	return strings.Fields(out)
}

func mcpContainerID(t *testing.T, project string) string {
	out, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=mcp")
	return out
}

func netboxContainerID(t *testing.T, project string) string {
	out, _ := docker(t, "", "ps", "--quiet", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=netbox")
	return out
}

func memUsage(t *testing.T, project string) string {
	ids := projectContainers(t, project)
	if len(ids) == 0 {
		return ""
	}
	out, _ := docker(t, "", append([]string{"stats", "--no-stream", "--format", "{{.Name}} {{.MemUsage}}"}, ids...)...)
	return out
}

func hasPlugin(plugins map[string]any, sub string) bool {
	for k := range plugins {
		if strings.Contains(strings.ToLower(k), sub) {
			return true
		}
	}
	return false
}

// ---- テスト本体 ----

// startAPI は tenant と notifier の偽物を立て、provisioner のコンテナから届く URL を返す。
func startAPI(t *testing.T) (*fakeAPI, string) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not found")
	}
	api := &fakeAPI{results: make(chan result, 10), heartbeats: map[string]int{}, leases: map[string]string{}}
	listenAddr := "0.0.0.0:0"
	if runtime.GOOS == "darwin" {
		// Docker Desktop は host.docker.internal をホストのループバックにつなぐ
		listenAddr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: api}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return api, fmt.Sprintf("http://host.docker.internal:%d", ln.Addr().(*net.TCPAddr).Port)
}

func (f *fakeAPI) passwordFor(t *testing.T, netboxID string) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.messages {
		data, _ := m["data"].(map[string]any)
		if data["netbox_id"] == netboxID {
			pw, _ := data["admin_password"].(string)
			return pw
		}
	}
	t.Fatalf("no instance_ready for %s", netboxID)
	return ""
}

func inspectField(t *testing.T, format string, ids ...string) string {
	t.Helper()
	out, err := docker(t, "", append([]string{"inspect", "--format", format}, ids...)...)
	if err != nil {
		t.Fatalf("inspect: %v %s", err, out)
	}
	return out
}

func TestProvisionLifecycle(t *testing.T) {
	api, apiURL := startAPI(t)
	setup(t, apiURL)
	if os.Getenv("KEEP") == "" {
		defer cleanup(t)
	}

	const id = "ptest-life"
	project := "naas-t-" + id

	// 不正な netbox_id は再試行なしで失敗し、何も作らない
	r, _ := api.run(t, "provision", "../evil", nil, time.Minute)
	if r.Completed || r.Retryable {
		t.Fatalf("invalid id: %+v", r)
	}

	// 1. provision（MCP サーバーあり）
	r, took := api.runMCP(t, "provision", id, []string{"netbox_bgp", "netbox_dns"}, withMCP, 25*time.Minute)
	if !r.Completed {
		t.Fatalf("provision failed: %s", r.Error)
	}
	t.Logf("provision took %s, netbox_version=%s netbox_image=%s", took.Round(time.Second), r.Version, r.Image)
	if !regexp.MustCompile(`^\d+\.\d+\.\d+`).MatchString(r.Version) {
		t.Errorf("netbox_version = %q", r.Version)
	}
	// 変わらないタグ（naas-netbox:<版>-<ハッシュ 12 桁>）で返る
	if !regexp.MustCompile(`^naas-netbox:` + regexp.QuoteMeta(r.Version) + `-[0-9a-f]{12}$`).MatchString(r.Image) {
		t.Errorf("netbox_image = %q", r.Image)
	}
	api.mu.Lock()
	hb := 0
	for _, n := range api.heartbeats {
		hb += n
	}
	api.mu.Unlock()
	if hb == 0 {
		t.Error("no heartbeat during provision")
	}
	if api.messageCount() != 1 {
		t.Fatalf("instance_ready messages = %d", api.messageCount())
	}
	msg := api.messages[0]
	data, _ := msg["data"].(map[string]any)
	password, _ := data["admin_password"].(string)
	if msg["template"] != "instance_ready" || msg["to"] != "owner@example.com" || data["admin_username"] != "admin" ||
		data["url"] != origin(id) || password == "" || msg["idempotency_key"] != "instance_ready:inst-"+id {
		t.Fatalf("unexpected message: %v", msg)
	}
	t.Logf("memory after provision:\n%s", memUsage(t, project))

	// ログイン画面が Traefik 経由で 200、発行されたパスワードでログインと API が使える
	c := login(t, id, password)
	plugins, ver := statusPlugins(t, c, id)
	t.Logf("api/status: netbox-version=%s plugins=%v", ver, plugins)
	if !hasPlugin(plugins, "bgp") || !hasPlugin(plugins, "dns") {
		t.Errorf("plugins after provision: %v", plugins)
	}
	token := provisionToken(t, id, password)
	checkHeadersAndCookies(t, id, project)
	// MCP サーバー：Traefik 経由で initialize からツールの呼び出しまで通る
	checkMCP(t, id, project, password, token)
	checkMCPProxyHeaders(t, id, project)
	checkOwnFQDNNotAliased(t, id, project)

	// keep-alive の接続を開いたままでも、新しい接続を受け付ける（backpressure で接続が絞られていない）
	checkKeepAliveDirect(t, id)
	checkConcurrentViaTraefik(t, id)

	// 秘密、compose、イメージと網の記録が STATE_DIR に 0600 で置かれ、Traefik の設定がある
	ls := volumeExec(t, "", "stat -c '%a %n' /state/"+id+"/* && ls /dynamic && cat /state/"+id+"/network.json /state/"+id+"/image.json")
	t.Logf("state:\n%s", ls)
	for _, want := range []string{"600 /state/" + id + "/compose.yaml", "600 /state/" + id + "/netbox.env", "600 /state/" + id + "/secrets.json",
		"600 /state/" + id + "/image.json", "600 /state/" + id + "/network.json", "tenant-" + id + ".yml", `"subnet": "` + firstSubnet + `"`, r.Image} {
		if !strings.Contains(ls, want) {
			t.Errorf("state lacks %q", want)
		}
	}
	// 通知が済んだら初期パスワードは STATE_DIR から消える
	if adm := volumeExec(t, "", "cat /state/"+id+"/admin.json"); strings.Contains(adm, password) || !strings.Contains(adm, "notified_at") {
		t.Errorf("admin.json after notify: %s", adm)
	}

	// コンテナと網：ラベル、資源の上限、権限の制限、割り当てたアドレス
	ids := projectContainers(t, project)
	if len(ids) != 5 {
		t.Fatalf("containers = %v", ids)
	}
	conf := inspectField(t, `{{index .Config.Labels "com.docker.compose.service"}} label={{index .Config.Labels "io.naas.tenant"}} mem={{.HostConfig.Memory}} cpus={{.HostConfig.NanoCpus}} pids={{.HostConfig.PidsLimit}} capdrop={{.HostConfig.CapDrop}} capadd={{.HostConfig.CapAdd}} sec={{.HostConfig.SecurityOpt}} user={{.Config.User}}`, ids...)
	t.Logf("containers:\n%s", conf)
	for _, line := range strings.Split(conf, "\n") {
		if !strings.Contains(line, "label="+id) || strings.Contains(line, "mem=0 ") || strings.Contains(line, "cpus=0 ") ||
			strings.Contains(line, "pids=<nil>") || strings.Contains(line, "pids=0") || !strings.Contains(line, "capdrop=[ALL]") ||
			!strings.Contains(line, "no-new-privileges:true") {
			t.Errorf("container lacks limits or hardening: %s", line)
		}
	}
	// MCP サーバーは非 root（イメージの appuser）で、ルートファイルシステムは読み取り専用
	if mcpConf := inspectField(t, `{{.Config.User}} ro={{.HostConfig.ReadonlyRootfs}} env={{.Config.Env}}`, mcpContainerID(t, project)); !strings.HasPrefix(mcpConf, "10001:10001 ro=true") ||
		strings.Contains(mcpConf, "NETBOX_TOKEN") || !strings.Contains(mcpConf, "TOKEN_PASSTHROUGH=true") {
		t.Errorf("mcp container: %s", mcpConf)
	}
	if netConf := inspectField(t, `{{index .Labels "io.naas.tenant"}} {{range .IPAM.Config}}{{.Subnet}}{{end}}`, project+"_default"); netConf != id+" "+firstSubnet {
		t.Errorf("tenant network = %q", netConf)
	}

	// 2. 同じ provision をもう一度流しても壊れず、通知も作り直しも起きない
	before := netboxContainerID(t, project)
	r, took = api.runMCP(t, "provision", id, []string{"netbox_dns", "netbox_bgp"}, withMCP, 15*time.Minute)
	if !r.Completed {
		t.Fatalf("second provision failed: %s", r.Error)
	}
	t.Logf("second provision took %s", took.Round(time.Second))
	if api.messageCount() != 1 {
		t.Errorf("instance_ready sent again: %d", api.messageCount())
	}
	if after := netboxContainerID(t, project); after != before || after == "" {
		t.Errorf("netbox container recreated on identical provision: %s -> %s", before, after)
	}
	login(t, id, password)

	// 3. reconfigure：bgp を外して topology views を足す
	r, took = api.runMCP(t, "reconfigure", id, []string{"netbox_dns", "netbox_topology_views"}, withMCP, 15*time.Minute)
	if !r.Completed {
		t.Fatalf("reconfigure failed: %s", r.Error)
	}
	t.Logf("reconfigure took %s", took.Round(time.Second))
	c = login(t, id, password)
	plugins, _ = statusPlugins(t, c, id)
	t.Logf("plugins after reconfigure: %v", plugins)
	if hasPlugin(plugins, "bgp") || !hasPlugin(plugins, "dns") || !hasPlugin(plugins, "topology") {
		t.Errorf("plugins after reconfigure: %v", plugins)
	}

	// 4. reconfigure の巻き戻し：イメージにないプラグインを選ぶと、確認で失敗し、元の構成に戻して rolled_back を返す
	// （同時に MCP サーバーを外す変更も、元の「あり」に戻る）
	r, took = api.runMCP(t, "reconfigure", id, []string{"netbox_dns", missingPlugin}, withoutMCP, 15*time.Minute)
	if r.Completed || !r.RolledBack || r.Retryable || !strings.Contains(r.Error, missingPlugin) {
		t.Fatalf("rollback: %+v", r)
	}
	t.Logf("rollback took %s: %s", took.Round(time.Second), firstLine(r.Error))
	c = login(t, id, password)
	plugins, _ = statusPlugins(t, c, id)
	if !hasPlugin(plugins, "dns") || !hasPlugin(plugins, "topology") || len(plugins) != 2 {
		t.Errorf("plugins after rollback: %v", plugins)
	}
	if code := mcpStatus(t, id); code != http.StatusUnauthorized || mcpContainerID(t, project) == "" {
		t.Errorf("mcp after rollback: GET /mcp = %d", code)
	}

	// 4b. restart：テナントの 5 つのコンテナを作り直さずに起動し直す。データ（管理者、API トークン、プラグイン）は残り、
	// ほかのコンテナ（provisioner、Traefik）には触れない
	checkRestart(t, api, id, project, password, token)

	// 5. reconfigure：プラグインを全部外し、MCP サーバーも外す（外したプラグインの表は残るが、起動できる）
	r, took = api.runMCP(t, "reconfigure", id, nil, withoutMCP, 15*time.Minute)
	if !r.Completed {
		t.Fatalf("reconfigure to none failed: %s", r.Error)
	}
	t.Logf("reconfigure (no plugins) took %s", took.Round(time.Second))
	c = login(t, id, password)
	if plugins, _ = statusPlugins(t, c, id); len(plugins) != 0 {
		t.Errorf("plugins after removing all: %v", plugins)
	}
	// MCP サーバーのコンテナと経路が消え、/mcp は Traefik の 404（NetBox のログイン画面には送らない）
	if mcpContainerID(t, project) != "" {
		t.Errorf("mcp container left after disabling")
	}
	waitMCPStatus(t, id, http.StatusNotFound)
	t.Logf("memory after reconfigure:\n%s", memUsage(t, project))
	if api.messageCount() != 1 {
		t.Errorf("reconfigure sent messages: %d", api.messageCount())
	}

	// 6. destroy：コンテナ、ボリューム、網、設定ファイル、状態がすべて消える
	r, _ = api.run(t, "destroy", id, nil, 10*time.Minute)
	if !r.Completed {
		t.Fatalf("destroy failed: %s", r.Error)
	}
	if ids := projectContainers(t, project); len(ids) != 0 {
		t.Errorf("containers left: %v", ids)
	}
	if v, _ := docker(t, "", "volume", "ls", "--quiet", "--filter", "label=com.docker.compose.project="+project); v != "" {
		t.Errorf("volumes left: %s", v)
	}
	if n, _ := docker(t, "", "network", "ls", "--quiet", "--filter", "label=io.naas.tenant="+id); n != "" {
		t.Errorf("networks left: %s", n)
	}
	if ls := volumeExec(t, "", "ls -A /state; ls -A /dynamic"); strings.Contains(ls, id) {
		t.Errorf("files left after destroy:\n%s", ls)
	}
	// Traefik からも消えている（経路がないので 404）
	time.Sleep(3 * time.Second)
	resp, err := tenantClient().Get(origin(id) + "/login/")
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("after destroy, traefik returned %d", resp.StatusCode)
		}
	}

	// 7. もう一度 destroy しても成功する
	r, _ = api.run(t, "destroy", id, nil, 5*time.Minute)
	if !r.Completed {
		t.Fatalf("second destroy failed: %s", r.Error)
	}

	// 8. 消したインスタンスの restart は、再試行しても直らない失敗になり、何も作らない（構築し直さない）
	r, _ = api.run(t, "restart", id, nil, 2*time.Minute)
	if r.Completed || r.Retryable {
		t.Fatalf("restart after destroy: %+v", r)
	}
	if ids := projectContainers(t, project); len(ids) != 0 {
		t.Errorf("restart after destroy created containers: %v", ids)
	}
}

// startedAt はコンテナ ID ごとの最後に起動した時刻（docker inspect の State.StartedAt）を返す。
func startedAt(t *testing.T, ids ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(inspectField(t, `{{.Id}} {{.State.StartedAt}}`, ids...), "\n") {
		if id, at, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			out[id] = at
		}
	}
	return out
}

// checkRestart は restart のジョブを流し、テナントのコンテナが同じもののまま起動し直され（StartedAt だけが変わる）、
// 管理者でログインでき、前に発行した API トークンとプラグインと MCP サーバーがそのまま使えることを確かめる。
// テナントのもの以外のコンテナ（provisioner と Traefik）は起動し直さない。
func checkRestart(t *testing.T, api *fakeAPI, id, project, password, token string) {
	t.Helper()
	ids := projectContainers(t, project)
	if len(ids) != 5 {
		t.Fatalf("containers before restart = %v", ids)
	}
	others := []string{provName, traefikName}
	tenantBefore := startedAt(t, ids...)
	othersBefore := inspectField(t, `{{.Name}} {{.State.StartedAt}}`, others...)
	stateBefore := volumeExec(t, "", "cat /state/"+id+"/compose.yaml /state/"+id+"/secrets.json /dynamic/tenant-"+id+".yml | sha256sum")

	r, took := api.runMCP(t, "restart", id, []string{"netbox_dns", "netbox_topology_views"}, withMCP, 15*time.Minute)
	if !r.Completed {
		t.Fatalf("restart failed: %s", r.Error)
	}
	t.Logf("restart took %s (netbox_version=%s)", took.Round(time.Second), r.Version)

	after := projectContainers(t, project)
	if strings.Join(after, ",") != strings.Join(ids, ",") {
		t.Errorf("containers recreated by restart: %v -> %v", ids, after)
	}
	for cid, at := range startedAt(t, after...) {
		if before, ok := tenantBefore[cid]; !ok || before == at {
			t.Errorf("container %s was not restarted (StartedAt %s -> %s)", cid[:12], before, at)
		}
	}
	// 起動の順は依存のとおり（postgres と redis → netbox → netbox-worker と mcp）
	started := map[string]time.Time{}
	for _, line := range strings.Split(inspectField(t, `{{index .Config.Labels "com.docker.compose.service"}} {{.State.StartedAt}}`, after...), "\n") {
		svc, at, _ := strings.Cut(strings.TrimSpace(line), " ")
		ts, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			t.Fatalf("StartedAt of %s: %v", svc, err)
		}
		started[svc] = ts
	}
	t.Logf("started after restart: postgres=%s redis=%s netbox=%s netbox-worker=%s mcp=%s",
		started["postgres"].Format("15:04:05.000"), started["redis"].Format("15:04:05.000"), started["netbox"].Format("15:04:05.000"),
		started["netbox-worker"].Format("15:04:05.000"), started["mcp"].Format("15:04:05.000"))
	for _, dep := range [][2]string{{"postgres", "netbox"}, {"redis", "netbox"}, {"netbox", "netbox-worker"}, {"netbox", "mcp"}} {
		if !started[dep[0]].Before(started[dep[1]]) {
			t.Errorf("%s (%s) did not start before %s (%s)", dep[0], started[dep[0]], dep[1], started[dep[1]])
		}
	}
	if got := inspectField(t, `{{.Name}} {{.State.StartedAt}}`, others...); got != othersBefore {
		t.Errorf("other containers were restarted:\n%s\n->\n%s", othersBefore, got)
	}
	if got := volumeExec(t, "", "cat /state/"+id+"/compose.yaml /state/"+id+"/secrets.json /dynamic/tenant-"+id+".yml | sha256sum"); got != stateBefore {
		t.Error("restart rewrote the compose file, the secrets or the traefik config")
	}

	// データは残る：管理者でログインでき、プラグインが有効で、前に発行したトークンで API と MCP サーバーが使える
	c := login(t, id, password)
	if plugins, _ := statusPlugins(t, c, id); !hasPlugin(plugins, "dns") || !hasPlugin(plugins, "topology") {
		t.Errorf("plugins after restart: %v", plugins)
	}
	req, _ := http.NewRequest(http.MethodGet, origin(id)+"/api/authentication-check/", nil)
	if strings.HasPrefix(token, "nbt_") {
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("Authorization", "Token "+token)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := tenantClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("token issued before the restart: %d", resp.StatusCode)
	}
	waitMCPStatus(t, id, http.StatusUnauthorized)
}

// checkHeadersAndCookies は、Traefik 経由の応答に Server ヘッダーがないこと、http の公開 URL では Cookie に Secure が
// 付かないこと、SESSION_COOKIE_SECURE・CSRF_COOKIE_SECURE を渡せば NetBox の設定が Secure になること（https の本番で
// provisioner が渡す値）を確かめる。
func checkHeadersAndCookies(t *testing.T, id, project string) {
	t.Helper()
	resp, err := tenantClient().Get(origin(id) + "/login/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if v := resp.Header.Get("Server"); v != "" {
		t.Errorf("Server header is exposed: %q", v)
	}
	if resp.Header.Get("X-NaaS-Test") != "1" {
		t.Error("tenant-headers middleware is not applied")
	}
	for _, c := range resp.Header.Values("Set-Cookie") {
		if strings.Contains(strings.ToLower(c), "secure") {
			t.Errorf("cookie over http must not be Secure: %s", c)
		}
	}
	nb := netboxContainerID(t, project)
	py := "from django.conf import settings; print(settings.SESSION_COOKIE_SECURE, settings.CSRF_COOKIE_SECURE)"
	manage := []string{"/opt/netbox/venv/bin/python", "/opt/netbox/netbox/manage.py", "shell", "-c", py}
	if out := lastLine(mustDocker(t, append([]string{"exec", nb}, manage...)...)); out != "False False" {
		t.Errorf("cookie secure settings over http = %q", out)
	}
	args := append([]string{"exec", "-e", "SESSION_COOKIE_SECURE=true", "-e", "CSRF_COOKIE_SECURE=true", nb}, manage...)
	if out := lastLine(mustDocker(t, args...)); out != "True True" {
		t.Errorf("cookie secure settings with env = %q", out)
	}
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
