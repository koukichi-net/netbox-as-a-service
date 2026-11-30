//go:build integration

package integration

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// mcpSession は Traefik 経由で MCP サーバー（streamable HTTP）を呼ぶ最小のクライアント。
type mcpSession struct {
	t     *testing.T
	c     *http.Client
	url   string
	token string // 利用者の NetBox の API トークン（Authorization: Bearer で送る）
	sid   string // mcp-session-id
	seq   int
}

func newMCP(t *testing.T, netboxID, token string) *mcpSession {
	c := tenantClient()
	c.Timeout = 60 * time.Second
	return &mcpSession{t: t, c: c, url: origin(netboxID) + "/mcp", token: token}
}

// post は JSON-RPC を 1 つ送り、状態コードと結果（SSE なら最初の data、JSON ならその本文）を返す。
func (m *mcpSession) post(method string, params any, notify bool) (int, map[string]any) {
	m.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if !notify {
		m.seq++
		msg["id"] = m.seq
	}
	body, _ := json.Marshal(msg)
	req, _ := http.NewRequest(http.MethodPost, m.url, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if m.token != "" {
		req.Header.Set("Authorization", "Bearer "+m.token)
	}
	if m.sid != "" {
		req.Header.Set("mcp-session-id", m.sid)
		req.Header.Set("mcp-protocol-version", "2025-06-18")
	}
	resp, err := m.c.Do(req)
	if err != nil {
		m.t.Fatalf("mcp %s: %v", method, err)
	}
	defer resp.Body.Close()
	if sid := resp.Header.Get("mcp-session-id"); sid != "" {
		m.sid = sid
	}
	if notify || resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return resp.StatusCode, nil
	}
	var raw []byte
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 8<<20)
		for sc.Scan() {
			if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				raw = []byte(line)
				break
			}
		}
	} else {
		raw, _ = io.ReadAll(resp.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		m.t.Fatalf("mcp %s: cannot parse %q: %v", method, raw, err)
	}
	return resp.StatusCode, out
}

// initialize は initialize と notifications/initialized を送り、サーバーの名前を返す。
func (m *mcpSession) initialize() string {
	m.t.Helper()
	code, out := m.post("initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "naas-integration", "version": "0"},
	}, false)
	if code != http.StatusOK || m.sid == "" {
		m.t.Fatalf("initialize = %d %v (session %q)", code, out, m.sid)
	}
	res, _ := out["result"].(map[string]any)
	info, _ := res["serverInfo"].(map[string]any)
	if code, _ := m.post("notifications/initialized", nil, true); code != http.StatusAccepted {
		m.t.Fatalf("notifications/initialized = %d", code)
	}
	name, _ := info["name"].(string)
	return name
}

// tools は tools/list のツール名を返す。
func (m *mcpSession) tools() []string {
	m.t.Helper()
	code, out := m.post("tools/list", map[string]any{}, false)
	if code != http.StatusOK {
		m.t.Fatalf("tools/list = %d", code)
	}
	res, _ := out["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	var names []string
	for _, x := range list {
		if tool, ok := x.(map[string]any); ok {
			names = append(names, fmt.Sprint(tool["name"]))
		}
	}
	return names
}

// call はツールを呼び、結果の文字列（content[0].text）を返す。
func (m *mcpSession) call(name string, args map[string]any) string {
	m.t.Helper()
	code, out := m.post("tools/call", map[string]any{"name": name, "arguments": args}, false)
	if code != http.StatusOK {
		m.t.Fatalf("tools/call %s = %d", name, code)
	}
	res, _ := out["result"].(map[string]any)
	if res == nil || res["isError"] == true {
		m.t.Fatalf("tools/call %s: %v", name, out)
	}
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	first, _ := content[0].(map[string]any)
	s, _ := first["text"].(string)
	return s
}

// mcpStatus はトークンなしで GET /mcp を送った状態コード（MCP サーバーがあれば 401、経路が無ければ Traefik の 404）。
func mcpStatus(t *testing.T, netboxID string) int {
	t.Helper()
	resp, err := tenantClient().Get(origin(netboxID) + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// waitMCPStatus は Traefik が設定を読み直すまで待つ（file provider は変更を数百ミリ秒で拾う）。
func waitMCPStatus(t *testing.T, netboxID string, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := mcpStatus(t, netboxID)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /mcp = %d, want %d", got, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// checkMCP は MCP サーバーを Traefik 経由で確かめる：トークンなしは 401、偽のトークンも 401、
// 利用者のトークンで initialize からツールの呼び出しまで通る。セッションは NetBox の利用者に結び付き、
// 同じ利用者の別のトークンなら使えるが、別の利用者のトークンやトークンなしでは使えない。最後にメモリをログに出す。
func checkMCP(t *testing.T, netboxID, project, adminPassword, token string) {
	t.Helper()
	if code := mcpStatus(t, netboxID); code != http.StatusUnauthorized {
		t.Fatalf("GET /mcp without token = %d", code)
	}
	bad := newMCP(t, netboxID, "0123456789abcdef0123456789abcdef01234567")
	if code, _ := bad.post("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "x", "version": "0"}}, false); code != http.StatusUnauthorized {
		t.Errorf("initialize with an unknown token = %d, want 401", code)
	}
	m := newMCP(t, netboxID, token)
	if name := m.initialize(); name != "NetBox" {
		t.Errorf("serverInfo.name = %q", name)
	}
	tools := m.tools()
	t.Logf("mcp tools: %v", tools)
	if !strings.Contains(strings.Join(tools, ","), "netbox_get_objects") {
		t.Errorf("tools/list lacks netbox_get_objects: %v", tools)
	}
	// 読み取りのツールを何度か呼ぶ（NetBox へはテナントの網の中で直接つなぐ）
	for range 5 {
		if out := m.call("netbox_get_objects", map[string]any{"object_type": "dcim.site", "filters": map[string]any{}}); !strings.Contains(out, "count") {
			t.Errorf("netbox_get_objects: %s", out)
		}
	}
	if out := m.call("netbox_search_objects", map[string]any{"query": "naas"}); out == "" {
		t.Errorf("netbox_search_objects returned nothing")
	}
	// セッションは NetBox の利用者に結び付く：トークンなしは 401
	anon := newMCP(t, netboxID, "")
	anon.sid = m.sid
	if code, _ := anon.post("tools/list", map[string]any{}, false); code != http.StatusUnauthorized {
		t.Errorf("session without token = %d, want 401", code)
	}
	// 同じ利用者（admin）の別のトークンなら同じセッションを使える
	same := newMCP(t, netboxID, provisionToken(t, netboxID, adminPassword))
	same.sid = m.sid
	if code, _ := same.post("tools/list", map[string]any{}, false); code != http.StatusOK {
		t.Errorf("session with another token of the same user = %d, want 200", code)
	}
	// 別の利用者のトークンでは使えない（その利用者自身は自分のセッションなら使える）
	otherToken := createUserToken(t, netboxID, token, "mcp-other")
	other := newMCP(t, netboxID, otherToken)
	other.sid = m.sid
	code, _ := other.post("tools/list", map[string]any{}, false)
	t.Logf("session of admin with another user's token: %d", code)
	if code == http.StatusOK || code < 400 {
		t.Errorf("session with another user's token = %d, want 4xx", code)
	}
	own := newMCP(t, netboxID, otherToken)
	own.initialize()
	if len(own.tools()) == 0 {
		t.Errorf("another user cannot use their own session")
	}
	t.Logf("memory after mcp calls:\n%s", memUsage(t, project))
}

// createUserToken は管理者のトークンで NetBox に利用者を作り、その利用者の API トークンを返す。
// パスワードは試験の中だけで使う使い捨ての値で、出力しない。
func createUserToken(t *testing.T, netboxID, adminToken, username string) string {
	t.Helper()
	password := fmt.Sprintf("Mcp-%d-Other-%d", time.Now().UnixNano(), len(username))
	body, _ := json.Marshal(map[string]any{"username": username, "password": password, "is_active": true})
	req, _ := http.NewRequest(http.MethodPost, origin(netboxID)+"/api/users/users/", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if strings.HasPrefix(adminToken, "nbt_") {
		req.Header.Set("Authorization", "Bearer "+adminToken)
	} else {
		req.Header.Set("Authorization", "Token "+adminToken)
	}
	resp, err := tenantClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create user = %d %s", resp.StatusCode, raw)
	}
	return provisionTokenFor(t, netboxID, username, password)
}

// checkMCPProxyHeaders は、MCP サーバー（uvicorn）が tenant-edge の Traefik の X-Forwarded-* だけを信じることを確かめる。
//   - Traefik から X-Forwarded-Proto: https で /mcp/ を開くと、転送先（Location）が https になる（本番の Traefik は https で受けて https を付ける）
//   - 信じない相手（テナントの網の netbox）から同じヘッダーを付けても、Location は http のまま
//   - Traefik 経由の要求のアクセスログの接続元は、Traefik ではなく実際のクライアント（Traefik から見た接続元）
func checkMCPProxyHeaders(t *testing.T, netboxID, project string) {
	t.Helper()
	fqdn := netboxID + "." + baseDomain
	mcpURL := "http://naas-t-" + netboxID + "-mcp:8000/mcp/"
	// busybox の wget は転送を追うが、-S で各応答のヘッダーを出す（転送先の https には届かないので、最後は失敗してよい）
	out, _ := docker(t, "", "exec", traefikName, "wget", "-S", "-O", "/dev/null", "-T", "5",
		"--header", "Host: "+fqdn, "--header", "X-Forwarded-Proto: https", mcpURL)
	if !strings.Contains(strings.ToLower(out), "location: https://"+fqdn+"/mcp") {
		t.Errorf("from traefik with X-Forwarded-Proto: https, Location is not https:\n%s", out)
	}
	nb := netboxContainerID(t, project)
	out, _ = docker(t, "", "exec", nb, "curl", "-s", "-o", "/dev/null", "-D", "-", "-H", "Host: "+fqdn, "-H", "X-Forwarded-Proto: https",
		"http://mcp:8000/mcp/")
	if !strings.Contains(strings.ToLower(out), "location: http://"+fqdn+"/mcp") {
		t.Errorf("from an untrusted peer, Location must stay http:\n%s", out)
	}

	traefikIP := inspectField(t, `{{(index .NetworkSettings.Networks "`+edgeNetwork+`").IPAddress}}`, traefikName)
	logs, _ := docker(t, "", "logs", "--tail", "200", mcpContainerID(t, project))
	var clients []string
	for _, line := range strings.Split(logs, "\n") {
		if !strings.Contains(line, `"POST /mcp HTTP/1.1"`) {
			continue
		}
		f := strings.Fields(line)
		for i, w := range f {
			if w == "INFO:" && i+1 < len(f) {
				host, _, _ := strings.Cut(f[i+1], ":")
				clients = append(clients, host)
				break
			}
		}
	}
	t.Logf("mcp access log clients (traefik is %s): %v", traefikIP, uniqStrings(clients))
	if len(clients) == 0 {
		t.Errorf("no access log lines for POST /mcp:\n%s", logs)
	}
	for _, c := range clients {
		if c == traefikIP {
			t.Errorf("access log shows traefik (%s) as the client; X-Forwarded-For is not trusted", traefikIP)
			break
		}
	}
}

// checkOwnFQDNNotAliased は、テナントの網で netbox に自分の FQDN の別名が付いていないこと
// （netbox や worker から自分の公開 URL を開くと、公開側に解決されること）を確かめる。
func checkOwnFQDNNotAliased(t *testing.T, netboxID, project string) {
	t.Helper()
	fqdn := netboxID + "." + baseDomain
	nb := netboxContainerID(t, project)
	aliases := inspectField(t, `{{range $k, $v := .NetworkSettings.Networks}}{{$k}}={{$v.Aliases}} {{end}}`, nb)
	if strings.Contains(aliases, fqdn) {
		t.Errorf("netbox has the FQDN as an alias: %s", aliases)
	}
	nbIP := inspectField(t, `{{(index .NetworkSettings.Networks "`+project+`_default").IPAddress}}`, nb)
	out, err := docker(t, "", "exec", nb, "getent", "hosts", fqdn)
	t.Logf("getent hosts %s in the tenant network: %q (err %v; netbox is %s)", fqdn, out, err, nbIP)
	if err == nil && strings.Contains(" "+out+" ", " "+nbIP+" ") {
		t.Errorf("%s resolves to the netbox container (%s) inside the tenant network", fqdn, nbIP)
	}
}

func uniqStrings(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
