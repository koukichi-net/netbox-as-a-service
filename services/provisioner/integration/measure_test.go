//go:build integration

package integration

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestMeasureFootprint は小さな構成のテナントのメモリと CPU を測る（NAAS_MEASURE=1 のときだけ。30 分ほどかかる）。
// プラグイン 0 個と、カタログの全部について、(a) 初回の provision の時間と各コンテナの最大メモリ、
// (b) 起動後しばらく放置したときの定常のメモリと CPU、(c) 画面を数ページ開いたあとのメモリ、を出す。
func TestMeasureFootprint(t *testing.T) {
	if os.Getenv("NAAS_MEASURE") == "" {
		t.Skip("NAAS_MEASURE=1 のときだけ測る")
	}
	idle := 5 * time.Minute
	if v := os.Getenv("NAAS_MEASURE_IDLE"); v != "" {
		idle, _ = time.ParseDuration(v)
	}
	api, apiURL := startAPI(t)
	// NAAS_MEASURE_ENV（空白区切りの KEY=VALUE）で provisioner の設定を変えて測れる（例 NETBOX_MEM_LIMIT=2g）
	setup(t, apiURL, strings.Fields(os.Getenv("NAAS_MEASURE_ENV"))...)
	if os.Getenv("KEEP") == "" {
		defer cleanup(t)
	}
	all := catalogKeys(t)
	for _, sc := range []struct {
		id      string
		plugins []string
	}{
		{"ptest-m0", nil},
		{"ptest-mall", all},
	} {
		project := "naas-t-" + sc.id
		// provision の間、docker stats（ページキャッシュを除いた使用量）の最大を取る
		stop := make(chan struct{})
		maxCh := make(chan map[string]sample, 1)
		go func() {
			max := map[string]sample{}
			for {
				select {
				case <-stop:
					maxCh <- max
					return
				default:
				}
				if ids := projectContainers(t, project); len(ids) > 0 {
					for k, v := range statsOf(t, ids) {
						m := max[k]
						m.memMiB = maxf(m.memMiB, v.memMiB)
						m.cpu = maxf(m.cpu, v.cpu)
						max[k] = m
					}
				}
				time.Sleep(time.Second)
			}
		}()
		r, took := api.run(t, "provision", sc.id, sc.plugins, 30*time.Minute)
		close(stop)
		maxStats := <-maxCh
		if !r.Completed {
			t.Fatalf("%s: provision failed: %s", sc.id, r.Error)
		}
		t.Logf("== %s（プラグイン %d 個）: 初回の provision %s", sc.id, len(sc.plugins), took.Round(time.Second))
		t.Logf("(a) 初回の provision 中の最大（docker stats。ページキャッシュを除く）:\n%s", formatSamples([]map[string]sample{maxStats}))
		t.Logf("(a) 初回の provision 中の最大（cgroup の memory.peak。ページキャッシュを含む）:\n%s", formatPeaks(peaks(t, project)))

		var samples []map[string]sample
		end := time.Now().Add(idle)
		for time.Now().Before(end) {
			time.Sleep(min(time.Minute, time.Until(end)))
			samples = append(samples, stats(t, project))
		}
		t.Logf("(b) 放置 %s の定常（docker stats を %d 回）:\n%s", idle, len(samples), formatSamples(samples))

		c := login(t, sc.id, api.passwordFor(t, sc.id))
		pages := []string{"/", "/dcim/devices/", "/dcim/sites/", "/dcim/racks/", "/ipam/prefixes/", "/ipam/ip-addresses/", "/circuits/circuits/", "/extras/scripts/"}
		pages = append(pages, pluginMenuLinks(t, c, sc.id, 12)...)
		for _, p := range pages {
			resp, err := c.Get(origin(sc.id) + p)
			if err != nil {
				t.Errorf("GET %s: %v", p, err)
				continue
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			t.Logf("GET %s -> %d", p, resp.StatusCode)
		}
		time.Sleep(10 * time.Second)
		after := []map[string]sample{stats(t, project)}
		t.Logf("(c) 画面を %d ページ開いたあと:\n%s", len(pages), formatSamples(after))
		t.Logf("(c) ここまでの最大メモリ:\n%s", formatPeaks(peaks(t, project)))

		if r, _ := api.run(t, "destroy", sc.id, nil, 10*time.Minute); !r.Completed {
			t.Fatalf("%s: destroy failed: %s", sc.id, r.Error)
		}
	}
}

var pluginLinkRe = regexp.MustCompile(`href="(/plugins/[a-z0-9_/-]+/)"`)

// pluginMenuLinks はトップ画面のメニューからプラグインの画面へのリンクを n 件まで拾う。
func pluginMenuLinks(t *testing.T, c *http.Client, netboxID string, n int) []string {
	resp, err := c.Get(origin(netboxID) + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	seen := map[string]bool{}
	var out []string
	for _, m := range pluginLinkRe.FindAllSubmatch(body, -1) {
		link := string(m[1])
		if seen[link] || strings.HasSuffix(link, "/add/") || strings.HasSuffix(link, "/import/") {
			continue
		}
		seen[link] = true
		out = append(out, link)
		if len(out) == n {
			break
		}
	}
	return out
}

func catalogKeys(t *testing.T) []string {
	b, err := os.ReadFile("../../../plugins/catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, line := range strings.Split(string(b), "\n") {
		if k, ok := strings.CutPrefix(strings.TrimSpace(line), "- key: "); ok {
			keys = append(keys, strings.TrimSpace(k))
		}
	}
	return keys
}

type sample struct {
	memMiB float64
	cpu    float64
}

func serviceOf(name string) string {
	for _, s := range []string{"netbox-worker", "netbox", "postgres", "redis", "mcp"} {
		if strings.Contains(name, "-"+s+"-") {
			return s
		}
	}
	return name
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func stats(t *testing.T, project string) map[string]sample {
	return statsOf(t, projectContainers(t, project))
}

func statsOf(t *testing.T, ids []string) map[string]sample {
	out, err := docker(t, "", append([]string{"stats", "--no-stream", "--format", "{{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}"}, ids...)...)
	if err != nil {
		return map[string]sample{}
	}
	m := map[string]sample{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}
		used, _, _ := strings.Cut(f[1], " / ")
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(f[2], "%"), 64)
		m[serviceOf(f[0])] = sample{memMiB: toMiB(used), cpu: cpu}
	}
	return m
}

func toMiB(v string) float64 {
	v = strings.TrimSpace(v)
	for _, u := range []struct {
		suffix string
		mul    float64
	}{{"GiB", 1024}, {"MiB", 1}, {"KiB", 1.0 / 1024}, {"B", 1.0 / 1024 / 1024}} {
		if n, ok := strings.CutSuffix(v, u.suffix); ok {
			f, _ := strconv.ParseFloat(n, 64)
			return f * u.mul
		}
	}
	return 0
}

// peaks はコンテナの作成からの最大メモリ（cgroup v2 の memory.peak）を読む。
func peaks(t *testing.T, project string) map[string]float64 {
	m := map[string]float64{}
	for _, id := range projectContainers(t, project) {
		name := inspectField(t, "{{.Name}}", id)
		out, err := docker(t, "", "exec", id, "cat", "/sys/fs/cgroup/memory.peak")
		if err != nil {
			continue
		}
		n, _ := strconv.ParseFloat(strings.TrimSpace(out), 64)
		m[serviceOf(name)] = n / 1024 / 1024
	}
	return m
}

var services = []string{"netbox", "netbox-worker", "postgres", "redis", "mcp"}

func formatPeaks(m map[string]float64) string {
	var b strings.Builder
	total := 0.0
	for _, s := range services {
		fmt.Fprintf(&b, "  %-14s %7.1f MiB\n", s, m[s])
		total += m[s]
	}
	fmt.Fprintf(&b, "  %-14s %7.1f MiB", "合計", total)
	return b.String()
}

func formatSamples(ss []map[string]sample) string {
	var b strings.Builder
	var totals []float64
	for _, s := range services {
		var mems, cpus []string
		for _, x := range ss {
			mems = append(mems, fmt.Sprintf("%.1f", x[s].memMiB))
			cpus = append(cpus, fmt.Sprintf("%.2f", x[s].cpu))
		}
		fmt.Fprintf(&b, "  %-14s mem MiB [%s]  cpu%% [%s]\n", s, strings.Join(mems, " "), strings.Join(cpus, " "))
	}
	for _, x := range ss {
		sum, cpu := 0.0, 0.0
		for _, s := range services {
			sum += x[s].memMiB
			cpu += x[s].cpu
		}
		totals = append(totals, sum)
		_ = cpu
	}
	sort.Float64s(totals)
	var cpuTotals []string
	for _, x := range ss {
		cpu := 0.0
		for _, s := range services {
			cpu += x[s].cpu
		}
		cpuTotals = append(cpuTotals, fmt.Sprintf("%.2f", cpu))
	}
	fmt.Fprintf(&b, "  合計 mem MiB 最小 %.1f / 最大 %.1f、合計 cpu%% [%s]", totals[0], totals[len(totals)-1], strings.Join(cpuTotals, " "))
	return b.String()
}

// TestMeasureMCP は MCP サーバーのメモリを測る（NAAS_MEASURE=1 のときだけ）。プラグイン 0 個のテナントを MCP サーバーつきで作り、
// (a) 起動直後、(b) 放置したあと、(c) ツールを何度も呼んだあと（セッションを分けて）の docker stats と memory.peak を出す。
// 最後に MCP サーバーを外して、1 テナントの合計がどれだけ減るかも出す。
func TestMeasureMCP(t *testing.T) {
	if os.Getenv("NAAS_MEASURE") == "" {
		t.Skip("NAAS_MEASURE=1 のときだけ測る")
	}
	idle := 3 * time.Minute
	if v := os.Getenv("NAAS_MEASURE_IDLE"); v != "" {
		idle, _ = time.ParseDuration(v)
	}
	api, apiURL := startAPI(t)
	setup(t, apiURL, strings.Fields(os.Getenv("NAAS_MEASURE_ENV"))...)
	if os.Getenv("KEEP") == "" {
		defer cleanup(t)
	}
	const id = "ptest-mmcp"
	project := "naas-t-" + id
	r, took := api.runMCP(t, "provision", id, nil, withMCP, 30*time.Minute)
	if !r.Completed {
		t.Fatalf("provision failed: %s", r.Error)
	}
	t.Logf("provision（MCP サーバーあり）%s", took.Round(time.Second))
	t.Logf("(a) 起動直後:\n%s", formatSamples([]map[string]sample{stats(t, project)}))

	var samples []map[string]sample
	end := time.Now().Add(idle)
	for time.Now().Before(end) {
		time.Sleep(min(time.Minute, time.Until(end)))
		samples = append(samples, stats(t, project))
	}
	t.Logf("(b) 放置 %s:\n%s", idle, formatSamples(samples))

	token := provisionToken(t, id, api.passwordFor(t, id))
	// streamable HTTP の GET（サーバーからの通知を受ける SSE）を開いたままにし、ツールを呼んでいるあいだも
	// Traefik 越しに切れないことを確かめる（Traefik の readTimeout の既定 60s、idleTimeout の既定 180s より長く待つ）
	hold := 200 * time.Second
	streamDone := make(chan string, 1)
	sse := newMCP(t, id, token)
	sse.initialize()
	go func() {
		req, _ := http.NewRequest(http.MethodGet, sse.url, nil)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("mcp-session-id", sse.sid)
		req.Header.Set("mcp-protocol-version", "2025-06-18")
		c := tenantClient()
		c.Timeout = 0
		start := time.Now()
		resp, err := c.Do(req)
		if err != nil {
			streamDone <- "error: " + err.Error()
			return
		}
		n, err := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		streamDone <- fmt.Sprintf("status %d closed after %s (%d bytes, %v)", resp.StatusCode, time.Since(start).Round(time.Second), n, err)
	}()
	streamStart := time.Now()
	calls := 0
	for range 5 { // 5 つのセッション（クライアント）から、それぞれ 20 回呼ぶ
		m := newMCP(t, id, token)
		m.initialize()
		m.tools()
		for i := range 20 {
			switch i % 4 {
			case 0:
				m.call("netbox_get_objects", map[string]any{"object_type": "dcim.site", "filters": map[string]any{}, "limit": 100})
			case 1:
				m.call("netbox_search_objects", map[string]any{"query": "a", "limit": 100})
			case 2:
				m.call("netbox_get_changelogs", map[string]any{"filters": map[string]any{}})
			default:
				m.call("netbox_get_objects", map[string]any{"object_type": "users.user", "filters": map[string]any{}})
			}
			calls++
		}
	}
	time.Sleep(5 * time.Second)
	if wait := hold - time.Since(streamStart); wait > 0 {
		select {
		case msg := <-streamDone:
			t.Errorf("SSE の GET が %s より前に切れた: %s", hold, msg)
		case <-time.After(wait):
			t.Logf("SSE の GET は %s 開いたまま（Traefik 越し）", hold)
		}
	}
	// セッションを閉じる（DELETE）と、開いていた GET も終わる
	req, _ := http.NewRequest(http.MethodDelete, sse.url, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("mcp-session-id", sse.sid)
	if resp, err := tenantClient().Do(req); err == nil {
		resp.Body.Close()
		t.Logf("DELETE session: %d", resp.StatusCode)
	}
	select {
	case msg := <-streamDone:
		t.Logf("SSE の GET: %s", msg)
	case <-time.After(30 * time.Second):
		t.Logf("SSE の GET はセッションを閉じても 30 秒は終わらなかった")
	}
	t.Logf("(c) ツールを %d 回呼んだあと:\n%s", calls, formatSamples([]map[string]sample{stats(t, project)}))
	t.Logf("(c) ここまでの最大（memory.peak）:\n%s", formatPeaks(peaks(t, project)))
	// cgroup の pids.current / pids.peak（プロセスとスレッドの数。pids_limit と比べる）
	pidCounts, _ := docker(t, "", "exec", mcpContainerID(t, project), "sh", "-c", "cat /sys/fs/cgroup/pids.current /sys/fs/cgroup/pids.peak")
	t.Logf("mcp の pids.current / pids.peak: %s", strings.Join(strings.Fields(pidCounts), " / "))

	r, took = api.runMCP(t, "reconfigure", id, nil, withoutMCP, 15*time.Minute)
	if !r.Completed {
		t.Fatalf("disable failed: %s", r.Error)
	}
	time.Sleep(10 * time.Second)
	t.Logf("MCP サーバーを外したあと（reconfigure %s）:\n%s", took.Round(time.Second), formatSamples([]map[string]sample{stats(t, project)}))
}
