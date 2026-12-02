//go:build integration

// 実機の Docker を使った結合テスト。haas-provisioner をコンテナで動かし（docker.sock と状態のボリュームをマウント）、
// haas-tenant と notifier は httptest の偽物にして、provision → reconfigure（成功と巻き戻し）→ destroy を流す。
// 試験用の Tailscale クライアント（tailscale/tailscale、userspace）を事前認証キーで Traefik 越しにつなぐ。
//
// 前提：naas-haas-provisioner:dev が組まれ、Headscale のイメージが取ってあること（make test-integration が行う）。
// 作るものはすべて haas-prov-test- か haas-t-htest- で始まる。開発環境（naas-dev、platform-dev、edge、naas-tenant-edge、
// io.naas.tenant のテナント）には触らない。網は 198.18.248.0/24（Traefik は .2）と 198.18.249.0/24（テナントの /28）。
// ホストに公開するポートは 127.0.0.1 の 18401（Traefik の 443）と 18402（haas-provisioner）。
// 本番と同じく、Traefik が TLS（試験用の CA で作った *.haas.test の証明書）を終端し、server_url は https にする。
// Tailscale クライアント（1.104.7 で確かめた）は Noise の接続が切れたあと、つなぎ直すときに 443 番の TLS を強制するので、
// http や 443 以外のポートの server_url では、Headscale を再起動したあとにつなぎ直せない。
package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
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
	edgeNetwork   = "haas-prov-test-edge"
	edgeSubnet    = "198.18.248.0/24"
	traefikIP     = "198.18.248.2"
	tenantPool    = "198.18.249.0/24"
	stateVolume   = "haas-prov-test-state"
	dynamicVolume = "haas-prov-test-dynamic"
	traefikName   = "haas-prov-test-traefik"
	provName      = "haas-prov-test-provisioner"
	tsName        = "haas-prov-test-ts"
	naasDummy     = "haas-prov-test-naas-dummy"
	traefikPort   = "18401"
	provPort      = "18402"
	baseDomain    = "haas.test"
	apiToken      = "integration-test-token"
	oidcSecret    = "it-oidc-client-secret-0123456789"
)

var (
	headscaleImage = envOr("HEADSCALE_IMAGE", strings.TrimSpace(mustRead("../internal/stack/headscale-image.txt")))
	provImage      = envOr("PROVISIONER_IMAGE", "naas-haas-provisioner:dev")
	// platform/compose.yaml と同じ Traefik
	traefikImg   = envOr("TRAEFIK_IMAGE", "traefik:v3.7.20@sha256:8301d6f60957a422f98918aacf2b01482abde3e74ead3719aabdb7c64045fe28")
	tailscaleImg = envOr("TAILSCALE_IMAGE", "tailscale/tailscale:stable")
	apiKeyRe     = regexp.MustCompile(`^hskey-api-[A-Za-z0-9_-]{12}-[A-Za-z0-9_-]{64}$`)
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustRead(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		panic(err)
	}
	return string(b)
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

// ---- haas-tenant と notifier の偽物 ----

type result struct {
	JobID      string
	Completed  bool
	Version    string
	Image      string
	APIKey     string
	Error      string
	Retryable  bool
	RolledBack bool
}

// String は API キーを伏せる（試験の出力に秘密を残さない）
func (r result) String() string {
	k := ""
	if r.APIKey != "" {
		k = fmt.Sprintf("<%d bytes>", len(r.APIKey))
	}
	return fmt.Sprintf("{job=%s completed=%v version=%q image=%q api_key=%s retryable=%v rolled_back=%v error=%q}",
		r.JobID, r.Completed, r.Version, r.Image, k, r.Retryable, r.RolledBack, r.Error)
}

type fakeAPI struct {
	mu         sync.Mutex
	queue      []map[string]any
	results    chan result
	heartbeats map[string]int
	messages   []map[string]any
	leases     map[string]string
	leaseSeq   int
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
	case len(parts) == 4 && parts[3] == "heartbeat":
		f.heartbeats[parts[2]]++
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[3] == "complete":
		res, _ := body["result"].(map[string]any)
		v, _ := res["headscale_version"].(string)
		img, _ := res["headscale_image"].(string)
		key, _ := res["api_key"].(string)
		f.results <- result{JobID: parts[2], Completed: true, Version: v, Image: img, APIKey: key}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[3] == "fail":
		msg, _ := body["error"].(string)
		retry, _ := body["retryable"].(bool)
		rb, _ := body["rolled_back"].(bool)
		f.results <- result{JobID: parts[2], Error: msg, Retryable: retry, RolledBack: rb}
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 4 && parts[3] == "release":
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

var jobSeq int

// run はジョブを積み、complete か fail が届くまで待つ。userConfig は job の instance の user_config（JSON）。
func (f *fakeAPI) run(t *testing.T, typ, id string, userConfig any, timeout time.Duration) (result, time.Duration) {
	t.Helper()
	jobSeq++
	jid := fmt.Sprintf("job-%d-%s", jobSeq, typ)
	inst := map[string]any{
		"id": "inst-" + id, "headscale_id": id,
		"fqdn": id + "." + baseDomain, "url": origin(id),
		"owner_id": "u1", "owner_email": "owner@example.com", "owner_name": "結合テスト",
		"status": "provisioning", "ttl_days": 60, "extend_days": 30, "extend_window_days": 10,
	}
	if userConfig != nil {
		inst["user_config"] = userConfig
	}
	f.mu.Lock()
	f.queue = append(f.queue, map[string]any{"id": jid, "type": typ, "attempts": 1, "instance": inst})
	f.mu.Unlock()
	start := time.Now()
	deadline := time.After(timeout)
	for {
		select {
		case r := <-f.results:
			if r.JobID != jid {
				t.Fatalf("unexpected result for %s: %s", r.JobID, r)
			}
			return r, time.Since(start)
		case <-deadline:
			logs, _ := docker(t, "", "logs", "--tail", "50", provName)
			t.Fatalf("%s %s did not finish within %s\nhaas-provisioner logs:\n%s", typ, id, timeout, logs)
		}
	}
}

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

// ---- 準備と後始末 ----

func cleanup(t *testing.T) {
	for _, name := range []string{tsName, provName, traefikName, naasDummy} {
		docker(t, "", "rm", "--force", "--volumes", name)
	}
	// 試験で作ったテナント（haas-t-htest-）だけを消す
	out, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=io.haas.tenant")
	for _, id := range strings.Fields(out) {
		proj, _ := docker(t, "", "inspect", "--format", `{{index .Config.Labels "com.docker.compose.project"}}`, id)
		if strings.HasPrefix(proj, "haas-t-htest-") {
			docker(t, "", "rm", "--force", "--volumes", id)
		}
	}
	for _, kind := range []string{"volume", "network"} {
		ls, _ := docker(t, "", kind, "ls", "--quiet", "--filter", "name=haas-t-htest-")
		for _, v := range strings.Fields(ls) {
			if kind == "volume" {
				docker(t, "", "volume", "rm", "--force", v)
			} else {
				docker(t, "", "network", "rm", v)
			}
		}
	}
	// 試験で作った NaaS のテナントの偽物
	docker(t, "", "volume", "rm", "--force", "naas-t-htest-life_postgres")
	docker(t, "", "network", "rm", "naas-t-htest-life_default")
	docker(t, "", "volume", "rm", "--force", stateVolume, dynamicVolume)
	docker(t, "", "network", "rm", edgeNetwork)
}

// volumeExec は名前付きボリュームの中でシェルを動かす（haas-provisioner のイメージを借りる）。
func volumeExec(t *testing.T, stdin string, script string) string {
	t.Helper()
	out, err := docker(t, stdin, "run", "--rm", "-i", "--network", "none",
		"-v", stateVolume+":/state", "-v", dynamicVolume+":/dynamic",
		"--entrypoint", "sh", provImage, "-c", script)
	if err != nil {
		t.Fatalf("volume exec: %v\n%s", err, out)
	}
	return out
}

// 本番では deploy/traefik/haas.*.yml が定義する haas-tenant-headers と証明書の代わり
// placeholder は、テナントの経路が無くなっても 443 番を TLS のままにするためのルーター（Traefik は TLS のルーターが
// 1 つも無いエントリーポイントを平文で扱う。本番ではポータルのルーターがある）
const commonTraefik = `http:
  routers:
    haas-test-placeholder:
      rule: "Host(` + "`placeholder.haas.test`" + `)"
      entryPoints: [websecure]
      service: noop@internal
      tls: {}
  middlewares:
    haas-tenant-headers:
      headers:
        customResponseHeaders:
          X-HaaS-Test: "1"
tls:
  certificates:
    - certFile: /dynamic/certs/haas-test.crt
      keyFile: /dynamic/certs/haas-test.key
`

// testCA は試験用の CA と、*.haas.test の証明書（PEM）を作る。
func testCA(t *testing.T) (caPEM, certPEM, keyPEM string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "haas-prov-test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "*." + baseDomain},
		DNSNames: []string{"*." + baseDomain}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	enc := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }
	return enc("CERTIFICATE", caDER), enc("CERTIFICATE", der), enc("EC PRIVATE KEY", kb)
}

var caPEM string

func setup(t *testing.T, apiURL string) {
	cleanup(t)
	mustDocker(t, "network", "create", "--subnet", edgeSubnet, edgeNetwork)
	mustDocker(t, "volume", "create", stateVolume)
	mustDocker(t, "volume", "create", dynamicVolume)
	var cert, key string
	caPEM, cert, key = testCA(t)
	volumeExec(t, cert, "mkdir -p /dynamic/certs && cat > /dynamic/certs/haas-test.crt")
	volumeExec(t, key, "umask 077 && cat > /dynamic/certs/haas-test.key")
	volumeExec(t, commonTraefik, "cat > /dynamic/haas-common.yml")

	// Traefik は本番と同じく 443 番で TLS を終端する（ホストからは 127.0.0.1:18401）
	mustDocker(t, "run", "--detach", "--name", traefikName, "--network", edgeNetwork, "--ip", traefikIP,
		"-p", "127.0.0.1:"+traefikPort+":443",
		"-v", dynamicVolume+":/dynamic:ro",
		traefikImg,
		"--providers.file.directory=/dynamic", "--providers.file.watch=true",
		"--entryPoints.websecure.address=:443", "--log.level=INFO")

	// STATE_VOLUME は渡さず、haas-provisioner が自分のマウントから調べることも確かめる
	args := []string{"run", "--detach", "--name", provName, "--network", edgeNetwork,
		"-p", "127.0.0.1:" + provPort + ":8080",
		"--add-host", "host.docker.internal:host-gateway",
		"--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges:true", "--tmpfs", "/tmp:size=16m",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", stateVolume + ":/var/lib/haas/tenants",
		"-v", dynamicVolume + ":/dynamic",
		"-e", "DOCKER_CONFIG=/tmp/docker",
		"-e", "TENANT_URL=" + apiURL,
		"-e", "NOTIFIER_URL=" + apiURL,
		"-e", "INTERNAL_API_TOKEN=" + apiToken,
		"-e", "PROVISIONER_API_TOKEN=" + apiToken,
		"-e", "BASE_DOMAIN=" + baseDomain,
		"-e", "PUBLIC_SCHEME=https",
		"-e", "TRAEFIK_DYNAMIC_DIR=/dynamic",
		"-e", "TRAEFIK_ENTRYPOINT=websecure",
		"-e", "TRAEFIK_TLS=true",
		"-e", "TRAEFIK_PROBE_URL=https://" + traefikName + ":443",
		"-e", "TENANT_EDGE_NETWORK=" + edgeNetwork,
		"-e", "TRAEFIK_TENANT_EDGE_IP=" + traefikIP,
		"-e", "TENANT_SUBNET_POOL=" + tenantPool,
		"-e", "HEADSCALE_IMAGE=" + headscaleImage,
		"-e", "WORKER_ID=integration",
		"-e", "HEARTBEAT_INTERVAL=5s",
		"-e", "HEALTH_TIMEOUT=2m",
		provImage}
	mustDocker(t, args...)
	waitHTTP(t, "http://127.0.0.1:"+provPort+"/readyz", 60*time.Second)
	if logs, _ := docker(t, "", "logs", provName); !strings.Contains(logs, `"state_volume":"`+stateVolume+`"`) {
		t.Fatalf("state volume not detected:\n%s", logs)
	}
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
			logs, _ := docker(t, "", "logs", "--tail", "30", provName)
			t.Fatalf("%s: %v\n%s", u, err, logs)
		}
		time.Sleep(time.Second)
	}
}

// ---- Headscale への HTTP（Traefik 越し） ----

func origin(id string) string { return "https://" + id + "." + baseDomain }

// tenantClient は URL のホスト名にかかわらず Traefik（127.0.0.1:18401）につなぐクライアント。
func tenantClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, "127.0.0.1:"+traefikPort)
			},
			TLSClientConfig: tlsConfig(),
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func tlsConfig() *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(caPEM))
	return &tls.Config{RootCAs: pool}
}

// api は API キーで Headscale の REST API を呼ぶ。
func api(t *testing.T, id, key, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, origin(id)+path, rd)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := tenantClient().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func health(t *testing.T, id string) (int, http.Header) {
	t.Helper()
	resp, err := tenantClient().Get(origin(id) + "/health")
	if err != nil {
		return 0, nil
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header
}

func users(t *testing.T, id, key string) []string {
	t.Helper()
	code, out := api(t, id, key, http.MethodGet, "/api/v1/user", nil)
	if code != 200 {
		t.Fatalf("GET /api/v1/user = %d %v", code, out)
	}
	var names []string
	list, _ := out["users"].([]any)
	for _, u := range list {
		m, _ := u.(map[string]any)
		n, _ := m["name"].(string)
		names = append(names, n)
	}
	return names
}

type node struct {
	ID     string
	Name   string
	Online bool
}

func nodes(t *testing.T, id, key string) []node {
	t.Helper()
	code, out := api(t, id, key, http.MethodGet, "/api/v1/node", nil)
	if code != 200 {
		t.Fatalf("GET /api/v1/node = %d %v", code, out)
	}
	var ns []node
	list, _ := out["nodes"].([]any)
	for _, n := range list {
		m, _ := n.(map[string]any)
		nid, _ := m["id"].(string)
		name, _ := m["givenName"].(string)
		if name == "" {
			name, _ = m["given_name"].(string)
		}
		online, _ := m["online"].(bool)
		ns = append(ns, node{ID: nid, Name: name, Online: online})
	}
	return ns
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Second)
	}
}

func headscaleContainer(t *testing.T, project string) string {
	out, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=headscale")
	return out
}

func memUsage(t *testing.T, ids ...string) string {
	out, _ := docker(t, "", append([]string{"stats", "--no-stream", "--format", "{{.Name}} mem={{.MemUsage}} pids={{.PIDs}} cpu={{.CPUPerc}}"}, ids...)...)
	return out
}

func inspectField(t *testing.T, format string, ids ...string) string {
	t.Helper()
	out, err := docker(t, "", append([]string{"inspect", "--format", format}, ids...)...)
	if err != nil {
		t.Fatalf("inspect: %v %s", err, out)
	}
	return out
}

// tsStatus は Tailscale クライアントの状態（tailscale status --json）の一部を返す。
func tsStatus(t *testing.T) (backend, suffix string) {
	out, err := docker(t, "", "exec", tsName, "tailscale", "status", "--json")
	if err != nil {
		return "", ""
	}
	var st struct {
		BackendState   string `json:"BackendState"`
		MagicDNSSuffix string `json:"MagicDNSSuffix"`
	}
	json.Unmarshal([]byte(out), &st)
	return st.BackendState, st.MagicDNSSuffix
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// ---- テスト本体 ----

func TestHaaSLifecycle(t *testing.T) {
	fapi, apiURL := startAPI(t)
	setup(t, apiURL)
	if os.Getenv("KEEP") == "" {
		defer cleanup(t)
	}

	const id = "htest-life"
	project := "haas-t-" + id

	// 不正な headscale_id は再試行なしで失敗し、何も作らない
	r, _ := fapi.run(t, "provision", "../evil", nil, time.Minute)
	if r.Completed || r.Retryable {
		t.Fatalf("invalid id: %s", r)
	}

	// 1. provision。運営が固定するキー（listen_addr など）を user_config に入れても、運営の値で動く
	userA := map[string]any{
		"dns": map[string]any{
			"magic_dns": true, "base_domain": "a.tailnet.internal", "override_local_dns": true,
			"nameservers":   map[string]any{"global": []string{"1.1.1.1"}, "split": map[string]any{"corp.example.com": []string{"10.0.0.53"}}},
			"extra_records": []map[string]string{{"name": "nas.a.tailnet.internal", "type": "A", "value": "100.64.0.5"}},
		},
		"listen_addr": "127.0.0.1:9999", "metrics_listen_addr": "0.0.0.0:9090", "grpc_allow_insecure": true,
		"policy": map[string]any{"mode": "file", "path": "/etc/passwd"}, "log": map[string]any{"level": "trace"},
		"node": map[string]any{"expiry": "0", "ephemeral": map[string]any{"inactivity_timeout": "30m"}},
	}
	r, took := fapi.run(t, "provision", id, userA, 5*time.Minute)
	if !r.Completed {
		t.Fatalf("provision failed: %s", r)
	}
	t.Logf("provision took %s: %s", took.Round(time.Second), r)
	if r.Version != "0.29.8" || r.Image != headscaleImage || !apiKeyRe.MatchString(r.APIKey) {
		t.Fatalf("result = %s", r)
	}
	key := r.APIKey

	// 構築完了のメール（URL と日数だけ。鍵や秘密は入れない）
	fapi.mu.Lock()
	if len(fapi.messages) != 1 {
		t.Fatalf("messages = %d", len(fapi.messages))
	}
	msg := fapi.messages[0]
	fapi.mu.Unlock()
	data, _ := msg["data"].(map[string]any)
	if msg["template"] != "haas_instance_ready" || msg["to"] != "owner@example.com" || msg["idempotency_key"] != "haas_instance_ready:inst-"+id ||
		data["headscale_id"] != id || data["url"] != origin(id) || len(data) != 6 {
		t.Errorf("message = %v", msg)
	}

	// Traefik 越しの /health（ミドルウェアが付く）と、API キーで REST API が呼べる。キーなしは 401
	if code, hdr := health(t, id); code != 200 || hdr.Get("X-HaaS-Test") != "1" {
		t.Errorf("/health = %d %v", code, hdr)
	}
	if got := users(t, id, key); len(got) != 0 {
		t.Errorf("users = %v (最初のユーザーは作らない)", got)
	}
	if code, _ := api(t, id, "", http.MethodGet, "/api/v1/user", nil); code != http.StatusUnauthorized {
		t.Errorf("without key = %d", code)
	}
	// ポリシーは database モード（API で書ける）
	if code, out := api(t, id, key, http.MethodPut, "/api/v1/policy", map[string]any{"policy": `{"acls":[{"action":"accept","src":["*"],"dst":["*:*"]}]}`}); code != 200 {
		t.Errorf("PUT /api/v1/policy = %d %v", code, out)
	}

	// コンテナ：非 root、読み取り専用、cap なし、資源の上限、ラベル、網
	hs := headscaleContainer(t, project)
	conf := inspectField(t, `user={{.Config.User}} ro={{.HostConfig.ReadonlyRootfs}} capdrop={{.HostConfig.CapDrop}} sec={{.HostConfig.SecurityOpt}} mem={{.HostConfig.Memory}} res={{.HostConfig.MemoryReservation}} cpus={{.HostConfig.NanoCpus}} pids={{.HostConfig.PidsLimit}} label={{index .Config.Labels "io.haas.tenant"}} restart={{.HostConfig.RestartPolicy.Name}}`, hs)
	t.Logf("container: %s", conf)
	for _, want := range []string{"user=65532:65532", "ro=true", "capdrop=[ALL]", "no-new-privileges:true", "mem=134217728", "res=33554432", "cpus=500000000", "pids=128", "label=" + id, "restart=unless-stopped"} {
		if !strings.Contains(conf, want) {
			t.Errorf("container lacks %q", want)
		}
	}
	mounts := inspectField(t, `{{range .Mounts}}{{.Type}}:{{.Name}}:{{.Destination}}:{{.RW}} {{end}}`, hs)
	t.Logf("mounts: %s", mounts)
	for _, want := range []string{"volume:" + stateVolume + ":/etc/headscale:false", "volume:" + project + "_data:/var/lib/headscale:true"} {
		if !strings.Contains(mounts, want) {
			t.Errorf("mounts lack %q", want)
		}
	}
	if net := inspectField(t, `{{index .Labels "io.haas.tenant"}} {{range .IPAM.Config}}{{.Subnet}}{{end}}`, project+"_default"); net != id+" 198.18.249.0/28" {
		t.Errorf("tenant network = %q", net)
	}
	if alias := inspectField(t, `{{json (index .NetworkSettings.Networks "`+edgeNetwork+`").Aliases}}`, hs); !strings.Contains(alias, project+"-headscale") {
		t.Errorf("edge alias = %s", alias)
	}
	// データのボリュームは 65532 の持ち物（/home/nonroot から写した）
	if own := mustDocker(t, "run", "--rm", "--network", "none", "-v", project+"_data:/d", "--entrypoint", "sh", provImage, "-c", "stat -c '%u:%g %a' /d && ls /d"); !strings.HasPrefix(own, "65532:65532 700") || !strings.Contains(own, "noise_private.key") || !strings.Contains(own, "db.sqlite") {
		t.Errorf("data volume = %s", own)
	}

	// 状態の置き場：権限と中身（固定値が勝っている）
	ls := volumeExec(t, "", "cd /state/"+id+" && stat -c '%a %n' . config config/config.yaml compose.yaml api_key.json image.json network.json notify.json && ls /dynamic")
	t.Logf("state:\n%s", ls)
	for _, want := range []string{"700 .", "711 config", "644 config/config.yaml", "600 compose.yaml", "600 api_key.json", "600 image.json", "600 network.json", "600 notify.json", "haas-tenant-" + id + ".yml"} {
		if !strings.Contains(ls, want) {
			t.Errorf("state lacks %q", want)
		}
	}
	cfgA := volumeExec(t, "", "cat /state/"+id+"/config/config.yaml")
	for _, want := range []string{"listen_addr: 0.0.0.0:8080", `metrics_listen_addr: ""`, "grpc_allow_insecure: false", "mode: database", "level: info", "base_domain: a.tailnet.internal", "server_url: " + origin(id), "- " + traefikIP + "/32"} {
		if !strings.Contains(cfgA, want) {
			t.Errorf("config lacks %q", want)
		}
	}
	if strings.Contains(cfgA, "/etc/passwd") || strings.Contains(cfgA, "9999") {
		t.Errorf("hostile values kept:\n%s", cfgA)
	}
	traefikCfg := volumeExec(t, "", "cat /dynamic/haas-tenant-"+id+".yml")
	t.Logf("traefik:\n%s", traefikCfg)

	t.Logf("memory after provision: %s", memUsage(t, hs))

	// 2. 同じ provision をもう一度：コンテナを作り直さず、キーを使い回し、メールを送らない
	r, took = fapi.run(t, "provision", id, userA, 3*time.Minute)
	if !r.Completed || r.APIKey != key {
		t.Fatalf("second provision: %s (same key: %v)", r, r.APIKey == key)
	}
	t.Logf("second provision took %s", took.Round(time.Second))
	if again := headscaleContainer(t, project); again != hs {
		t.Errorf("recreated on identical provision: %s -> %s", hs, again)
	}
	fapi.mu.Lock()
	if len(fapi.messages) != 1 {
		t.Errorf("mail sent again: %d", len(fapi.messages))
	}
	fapi.mu.Unlock()

	// 3. ユーザーと事前認証キーを作り、試験用の Tailscale クライアントを Traefik 越しにつなぐ
	code, out := api(t, id, key, http.MethodPost, "/api/v1/user", map[string]any{"name": "alice"})
	if code != 200 {
		t.Fatalf("create user = %d %v", code, out)
	}
	u, _ := out["user"].(map[string]any)
	uid, _ := u["id"].(string)
	code, out = api(t, id, key, http.MethodPost, "/api/v1/preauthkey", map[string]any{"user": uid, "reusable": false, "ephemeral": false,
		"expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	if code != 200 {
		t.Fatalf("create preauthkey = %d %v", code, out)
	}
	pak, _ := out["preAuthKey"].(map[string]any)
	if pak == nil {
		pak, _ = out["pre_auth_key"].(map[string]any)
	}
	authKey, _ := pak["key"].(string)
	tailscale := false
	if _, err := docker(t, "", "image", "inspect", tailscaleImg); err != nil {
		t.Logf("SKIP tailscale client: image %s not present", tailscaleImg)
	} else if authKey == "" {
		t.Errorf("preauthkey response has no key: %v", keysOf(pak))
	} else {
		tailscale = true
		// 試験用の CA を信じさせる（Go の SSL_CERT_FILE）。バインドマウントは使わず、作ったコンテナにコピーする
		mustDocker(t, "create", "--name", tsName, "--network", edgeNetwork,
			"--add-host", id+"."+baseDomain+":"+traefikIP,
			"-e", "SSL_CERT_FILE=/haas-test-ca.crt",
			"-e", "TS_USERSPACE=true", "-e", "TS_STATE_DIR=/var/lib/tailscale", "-e", "TS_AUTHKEY="+authKey,
			"-e", "TS_EXTRA_ARGS=--login-server="+origin(id)+" --hostname=haas-it-client --accept-dns=true",
			tailscaleImg)
		caFile := t.TempDir() + "/ca.crt"
		os.WriteFile(caFile, []byte(caPEM), 0o644)
		mustDocker(t, "cp", caFile, tsName+":/haas-test-ca.crt")
		mustDocker(t, "start", tsName)
		waitFor(t, "the tailscale client to register and be online", 2*time.Minute, func() bool {
			ns := nodes(t, id, key)
			return len(ns) == 1 && ns[0].Online
		})
		backend, suffix := tsStatus(t)
		t.Logf("tailscale client: backend=%s magicdns=%s nodes=%+v", backend, suffix, nodes(t, id, key))
		if backend != "Running" || suffix != "a.tailnet.internal" {
			t.Errorf("tailscale status: backend=%s suffix=%s", backend, suffix)
		}
		// Traefik の既定の読み取りの期限（60 秒）を越えても、つながったまま
		time.Sleep(75 * time.Second)
		if ns := nodes(t, id, key); len(ns) != 1 || !ns[0].Online {
			t.Errorf("node went offline after 75s: %+v", ns)
		}
		if b, _ := tsStatus(t); b != "Running" {
			t.Errorf("tailscale backend after 75s = %s", b)
		}
		t.Logf("memory with one client (idle 75s): %s", memUsage(t, hs))
	}

	// 4. reconfigure：DNS を変える。コンテナは作り直され、ユーザー・端末・API キーは残る
	userB := map[string]any{"dns": map[string]any{"magic_dns": true, "base_domain": "b.tailnet.internal", "override_local_dns": false,
		"nameservers": map[string]any{"global": []string{"9.9.9.9"}}}}
	r, took = fapi.run(t, "reconfigure", id, userB, 3*time.Minute)
	// reconfigure でも、確かめた運営用のキーを毎回返す（有効なら同じキー）
	if !r.Completed || r.APIKey != key || r.Version != "0.29.8" {
		t.Fatalf("reconfigure: %s (same key: %v)", r, r.APIKey == key)
	}
	t.Logf("reconfigure took %s", took.Round(time.Second))
	hsB := headscaleContainer(t, project)
	if hsB == hs || hsB == "" {
		t.Errorf("container not recreated: %s -> %s", hs, hsB)
	}
	if got := users(t, id, key); len(got) != 1 || got[0] != "alice" {
		t.Errorf("users after reconfigure = %v", got)
	}
	if cfg := volumeExec(t, "", "cat /state/"+id+"/config/config.yaml"); !strings.Contains(cfg, "base_domain: b.tailnet.internal") || !strings.Contains(cfg, "9.9.9.9") {
		t.Errorf("config after reconfigure:\n%s", cfg)
	}
	if tailscale {
		waitFor(t, "the client to get the new MagicDNS suffix", 2*time.Minute, func() bool {
			_, suffix := tsStatus(t)
			return suffix == "b.tailnet.internal"
		})
		waitFor(t, "the node to be online again", 2*time.Minute, func() bool {
			ns := nodes(t, id, key)
			return len(ns) == 1 && ns[0].Online
		})
	}

	// 5. 誤った設定（base_domain が server_url と同じホスト）では起動に失敗し、前の設定に戻して rolled_back で fail する
	bad := map[string]any{"dns": map[string]any{"magic_dns": true, "base_domain": id + "." + baseDomain, "override_local_dns": false}}
	r, took = fapi.run(t, "reconfigure", id, bad, 4*time.Minute)
	if r.Completed || !r.RolledBack || !strings.Contains(r.Error, "server_url cannot use the same domain as base_domain") {
		t.Fatalf("bad reconfigure: %s", r)
	}
	t.Logf("rollback took %s: %s", took.Round(time.Second), firstLine(r.Error))
	t.Logf("rollback error:\n%s", r.Error)
	if cfg := volumeExec(t, "", "cat /state/"+id+"/config/config.yaml"); !strings.Contains(cfg, "base_domain: b.tailnet.internal") {
		t.Errorf("config not restored:\n%s", cfg)
	}
	if code, _ := health(t, id); code != 200 {
		t.Errorf("/health after rollback = %d", code)
	}
	if got := users(t, id, key); len(got) != 1 {
		t.Errorf("users after rollback = %v", got)
	}

	// 6. OIDC の発行元に届かない（only_start_if_oidc_is_available）設定も巻き戻る。クライアントシークレットは
	// fail のエラー文にも provisioner のログにも出ない
	badOIDC := map[string]any{"dns": userB["dns"], "oidc": map[string]any{"issuer": "https://oidc.invalid", "client_id": "hs", "client_secret": oidcSecret}}
	r, took = fapi.run(t, "reconfigure", id, badOIDC, 4*time.Minute)
	if r.Completed || !r.RolledBack || !strings.Contains(r.Error, "OIDC") {
		t.Fatalf("oidc reconfigure: %s", r)
	}
	t.Logf("oidc rollback took %s: %s", took.Round(time.Second), firstLine(r.Error))
	if strings.Contains(r.Error, oidcSecret) {
		t.Error("fail error leaks the OIDC client secret")
	}
	if cfg := volumeExec(t, "", "cat /state/"+id+"/config/config.yaml"); strings.Contains(cfg, oidcSecret) || strings.Contains(cfg, "oidc.invalid") {
		t.Error("config not restored after the OIDC failure")
	}
	if tailscale {
		waitFor(t, "the node to be online after rollbacks", 2*time.Minute, func() bool {
			ns := nodes(t, id, key)
			return len(ns) == 1 && ns[0].Online
		})
	}
	// 6b. 利用者が運営用のキーを Headscale の API で失効させても、設定を変えない reconfigure（haas-tenant の「接続を直す」）で
	// 新しいキーが作られて返り、そのキーで API が呼べる。コンテナは作り直さない。古い運営用のキーは Headscale から消え、
	// 利用者が作ったキーは残る
	oldKey := key
	code, out = api(t, id, oldKey, http.MethodPost, "/api/v1/apikey", map[string]any{"expiration": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)})
	userKey, _ := out["apiKey"].(string)
	if userKey == "" {
		userKey, _ = out["api_key"].(string)
	}
	if code != 200 || !apiKeyRe.MatchString(userKey) {
		t.Fatalf("create user api key = %d (keys: %v)", code, keysOf(out))
	}
	if code, out := api(t, id, oldKey, http.MethodPost, "/api/v1/apikey/expire", map[string]any{"prefix": oldKey[:22]}); code != 200 {
		t.Fatalf("expire operator key = %d %v", code, out)
	}
	waitFor(t, "the expired key to be rejected", 30*time.Second, func() bool {
		code, _ := api(t, id, oldKey, http.MethodGet, "/api/v1/user", nil)
		return code == http.StatusUnauthorized
	})
	hsBefore := headscaleContainer(t, project)
	r, took = fapi.run(t, "reconfigure", id, userB, 3*time.Minute)
	if !r.Completed || !apiKeyRe.MatchString(r.APIKey) || r.APIKey == oldKey {
		t.Fatalf("reconfigure after revoking the key: %s (same key: %v)", r, r.APIKey == oldKey)
	}
	t.Logf("key repair reconfigure took %s", took.Round(time.Second))
	key = r.APIKey
	if got := users(t, id, key); len(got) != 1 || got[0] != "alice" {
		t.Errorf("users with the new key = %v", got)
	}
	if after := headscaleContainer(t, project); after != hsBefore {
		t.Errorf("container recreated for an unchanged config: %s -> %s", hsBefore, after)
	}
	prefixes := apiKeyPrefixes(t, id, key)
	t.Logf("api keys after the repair: %v", prefixes)
	if prefixes[oldKey[:22]] || !prefixes[userKey[:22]] || !prefixes[key[:22]] || len(prefixes) != 2 {
		t.Errorf("api keys = %v (old operator %s must be gone, user %s and new operator %s must remain)", prefixes, oldKey[:22], userKey[:22], key[:22])
	}
	if code, _ := api(t, id, userKey, http.MethodGet, "/api/v1/user", nil); code != 200 {
		t.Errorf("user api key = %d", code)
	}
	// 次の reconfigure は新しいキーを使い回す
	if r, _ = fapi.run(t, "reconfigure", id, userB, 3*time.Minute); !r.Completed || r.APIKey != key {
		t.Errorf("key not reused: %s", r)
	}

	// 6c. restart：headscale を作り直さずに起動し直す。ユーザー、端末、運営用のキーは残り（api_key は返さない）、
	// ほかのコンテナ（provisioner、Traefik、Tailscale のクライアント）には触れない
	hsBefore = headscaleContainer(t, project)
	others := []string{provName, traefikName}
	if tailscale {
		others = append(others, tsName)
	}
	startedBefore := inspectField(t, `{{.State.StartedAt}}`, hsBefore)
	othersBefore := inspectField(t, `{{.Name}} {{.State.StartedAt}}`, others...)
	stateBefore := volumeExec(t, "", "cat /state/"+id+"/compose.yaml /state/"+id+"/config/config.yaml /state/"+id+"/api_key.json /dynamic/haas-tenant-"+id+".yml | sha256sum")
	r, took = fapi.run(t, "restart", id, userB, 3*time.Minute)
	if !r.Completed || r.APIKey != "" || r.Version != "0.29.8" {
		t.Fatalf("restart: %s", r)
	}
	t.Logf("restart took %s", took.Round(time.Second))
	if after := headscaleContainer(t, project); after != hsBefore {
		t.Errorf("container recreated by restart: %s -> %s", hsBefore, after)
	}
	if got := inspectField(t, `{{.State.StartedAt}}`, hsBefore); got == startedBefore {
		t.Errorf("headscale was not restarted (StartedAt %s)", got)
	}
	if got := inspectField(t, `{{.Name}} {{.State.StartedAt}}`, others...); got != othersBefore {
		t.Errorf("other containers were restarted:\n%s\n->\n%s", othersBefore, got)
	}
	if got := volumeExec(t, "", "cat /state/"+id+"/compose.yaml /state/"+id+"/config/config.yaml /state/"+id+"/api_key.json /dynamic/haas-tenant-"+id+".yml | sha256sum"); got != stateBefore {
		t.Error("restart rewrote the compose file, config.yaml, the api key or the traefik config")
	}
	waitFor(t, "/health after restart", 30*time.Second, func() bool {
		code, _ := health(t, id)
		return code == 200
	})
	if got := users(t, id, key); len(got) != 1 || got[0] != "alice" {
		t.Errorf("users after restart = %v", got)
	}
	if tailscale {
		waitFor(t, "the node to be online after restart", 2*time.Minute, func() bool {
			ns := nodes(t, id, key)
			return len(ns) == 1 && ns[0].Online
		})
	}

	hsFinal := headscaleContainer(t, project)
	time.Sleep(30 * time.Second)
	t.Logf("memory after reconfigure and rollbacks (idle 30s): %s", memUsage(t, hsFinal))
	// API キーとシークレットは provisioner のログに出ない
	provLogs, _ := docker(t, "", "logs", provName)
	if strings.Contains(provLogs, key[23:]) || strings.Contains(provLogs, oldKey[23:]) || strings.Contains(provLogs, oidcSecret) {
		t.Error("haas-provisioner logs leak a secret")
	}

	// 7. destroy。同じ ID の NaaS のテナント（naas-t-<id>、io.naas.tenant、tenant-<id>.yml）には触れない
	mustDocker(t, "create", "--name", naasDummy, "--label", "com.docker.compose.project=naas-t-"+id, "--label", "io.naas.tenant="+id, headscaleImage, "version")
	mustDocker(t, "volume", "create", "--label", "com.docker.compose.project=naas-t-"+id, "--label", "io.naas.tenant="+id, "naas-t-"+id+"_postgres")
	mustDocker(t, "network", "create", "--label", "com.docker.compose.project=naas-t-"+id, "--label", "io.naas.tenant="+id, "naas-t-"+id+"_default")
	// NaaS の provisioner が書く形の経路（正しい設定でないと Traefik がディレクトリ全体を読み直さなくなる）
	naasRoute := "http:\n  routers:\n    tenant-" + id + ":\n      rule: \"Host(`" + id + ".naas.test`)\"\n      entryPoints: [websecure]\n      service: noop@internal\n      tls: {}\n"
	volumeExec(t, naasRoute, "cat > /dynamic/tenant-"+id+".yml")
	if tailscale {
		docker(t, "", "rm", "--force", tsName)
	}

	r, _ = fapi.run(t, "destroy", id, nil, 3*time.Minute)
	if !r.Completed {
		t.Fatalf("destroy failed: %s", r)
	}
	if c, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+project); c != "" {
		t.Errorf("containers left: %s", c)
	}
	for _, kind := range []string{"volume", "network"} {
		if v, _ := docker(t, "", kind, "ls", "--quiet", "--filter", "label=io.haas.tenant="+id); v != "" {
			t.Errorf("%ss left: %s", kind, v)
		}
	}
	if ls := volumeExec(t, "", "ls -A /state; ls -A /dynamic"); strings.Contains(ls, id+"\n") || strings.Contains(ls, "haas-tenant-"+id) || !strings.Contains(ls, "tenant-"+id+".yml") {
		t.Errorf("files after destroy:\n%s", ls)
	}
	// NaaS の偽物、状態のボリューム、edge 網は残る
	for _, args := range [][]string{
		{"container", "inspect", naasDummy},
		{"volume", "inspect", "naas-t-" + id + "_postgres"},
		{"network", "inspect", "naas-t-" + id + "_default"},
		{"volume", "inspect", stateVolume},
		{"network", "inspect", edgeNetwork},
	} {
		if _, err := docker(t, "", args...); err != nil {
			t.Errorf("%v was removed by destroy", args)
		}
	}
	// Traefik からも消える（経路がないので 404）
	waitFor(t, "the route to disappear", 30*time.Second, func() bool {
		code, _ := health(t, id)
		return code == http.StatusNotFound
	})

	// 8. もう一度 destroy しても成功する
	r, _ = fapi.run(t, "destroy", id, nil, 3*time.Minute)
	if !r.Completed {
		t.Fatalf("second destroy failed: %s", r)
	}

	// 9. 消したインスタンスの restart は、再試行しても直らない失敗になり、何も作らない（構築し直さない）。
	// 同じ ID の NaaS のテナントの偽物にも触れない
	r, _ = fapi.run(t, "restart", id, userB, time.Minute)
	if r.Completed || r.Retryable {
		t.Fatalf("restart after destroy: %s", r)
	}
	if c, _ := docker(t, "", "ps", "--all", "--quiet", "--filter", "label=com.docker.compose.project="+project); c != "" {
		t.Errorf("restart after destroy created containers: %s", c)
	}
	if st := inspectField(t, `{{.State.Status}}`, naasDummy); st != "created" {
		t.Errorf("NaaS dummy container state = %s", st)
	}
}

// apiKeyPrefixes は Headscale にある API キーの接頭辞（hskey-api-<12 文字>）の集合を返す。
func apiKeyPrefixes(t *testing.T, id, key string) map[string]bool {
	t.Helper()
	code, out := api(t, id, key, http.MethodGet, "/api/v1/apikey", nil)
	if code != 200 {
		t.Fatalf("GET /api/v1/apikey = %d", code)
	}
	list, _ := out["apiKeys"].([]any)
	if list == nil {
		list, _ = out["api_keys"].([]any)
	}
	got := map[string]bool{}
	for _, k := range list {
		m, _ := k.(map[string]any)
		p, _ := m["prefix"].(string)
		got[strings.TrimSuffix(p, "-***")] = true
	}
	return got
}

func keysOf(m map[string]any) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}
