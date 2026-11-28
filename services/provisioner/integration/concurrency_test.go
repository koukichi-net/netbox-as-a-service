//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// keepAliveScript はテナントの NetBox（Granian）に直接つなぎ、keep-alive の接続を 4 本開いたまま、
// さらに新しい接続で 8 本を同時に送る。Granian の backpressure は接続の数を絞るので、上限が小さいと
// 開いたままの接続で埋まり、8 本は受け付けられずに待たされる（本番で起きた）。
// 引数：つなぐ先のホスト名、Host ヘッダー（ALLOWED_HOSTS に入っている FQDN）
const keepAliveScript = `
import http.client, json, sys, threading, time
host, fqdn = sys.argv[1], sys.argv[2]

def get(conn, path="/login/"):
    conn.request("GET", path, headers={"Host": fqdn})
    r = conn.getresponse()
    r.read()
    return r.status

out = {"held": [], "results": [None] * 8, "held_after": []}
held = []
for i in range(4):
    c = http.client.HTTPConnection(host, 8080, timeout=10)
    try:
        # 応答のあとも接続が閉じられていない（keep-alive で開いたまま）こと
        s = get(c)
        out["held"].append(s if c.sock is not None else "closed")
    except Exception as e:
        out["held"].append(repr(e))
    held.append(c)

def one(i):
    c = http.client.HTTPConnection(host, 8080, timeout=10)
    try:
        out["results"][i] = get(c)
    except Exception as e:
        out["results"][i] = repr(e)
    finally:
        c.close()

start = time.monotonic()
ts = [threading.Thread(target=one, args=(i,)) for i in range(8)]
for t in ts: t.start()
for t in ts: t.join()
out["elapsed"] = time.monotonic() - start

# 開いたままの接続は、その後も使える
for c in held:
    try:
        out["held_after"].append(get(c))
    except Exception as e:
        out["held_after"].append(repr(e))
    c.close()
print(json.dumps(out))
`

// checkKeepAliveDirect は keepAliveScript を edge 網のコンテナ（NetBox のイメージを借りる）で動かして確かめる。
func checkKeepAliveDirect(t *testing.T, netboxID string) {
	t.Helper()
	alias := "naas-t-" + netboxID + "-netbox"
	out, err := docker(t, "", "run", "--rm", "--network", edgeNetwork, "--entrypoint", "/opt/netbox/venv/bin/python",
		netboxImage, "-c", keepAliveScript, alias, netboxID+"."+baseDomain)
	if err != nil {
		t.Fatalf("keep-alive check: %v\n%s", err, out)
	}
	var res struct {
		Held      []any   `json:"held"`
		Results   []any   `json:"results"`
		HeldAfter []any   `json:"held_after"`
		Elapsed   float64 `json:"elapsed"`
	}
	lines := strings.Split(out, "\n")
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &res); err != nil {
		t.Fatalf("keep-alive check output: %v\n%s", err, out)
	}
	t.Logf("direct: held=%v concurrent=%v held_after=%v elapsed=%.2fs", res.Held, res.Results, res.HeldAfter, res.Elapsed)
	all200 := func(v []any, n int) bool {
		if len(v) != n {
			return false
		}
		for _, s := range v {
			if f, ok := s.(float64); !ok || f != 200 {
				return false
			}
		}
		return true
	}
	if !all200(res.Held, 4) || !all200(res.HeldAfter, 4) {
		t.Errorf("keep-alive connections: held=%v held_after=%v", res.Held, res.HeldAfter)
	}
	if !all200(res.Results, 8) || res.Elapsed > 10 {
		t.Errorf("8 concurrent requests with 4 keep-alive connections open: %v in %.2fs (want all 200 within 10s)", res.Results, res.Elapsed)
	}
}

var staticRe = regexp.MustCompile(`(?:href|src)="(/static/[^"?]+)`)

// checkConcurrentViaTraefik はブラウザーと同じく Traefik 経由で、keep-alive の接続を 4 本開いたまま
// （Traefik も上流への接続を開いたまま持つ）、ログイン画面と静的ファイルに 8 本を同時に送る。
func checkConcurrentViaTraefik(t *testing.T, netboxID string) {
	t.Helper()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, "127.0.0.1:"+traefikPort)
	}
	get := func(c *http.Client, path string) (int, string, error) {
		resp, err := c.Get(origin(netboxID) + path)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}

	// ログイン画面が読み込む静的ファイル
	held := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: dial, MaxIdleConnsPerHost: 4}}
	defer held.CloseIdleConnections()
	code, body, err := get(held, "/login/")
	if err != nil || code != 200 {
		t.Fatalf("GET /login/ via traefik: %d %v", code, err)
	}
	paths := []string{"/login/"}
	for _, m := range staticRe.FindAllStringSubmatch(body, -1) {
		paths = append(paths, m[1])
	}
	if len(paths) < 3 {
		t.Fatalf("login page has too few static files: %v", paths)
	}

	run := func(c func(i int) *http.Client, n int) ([]string, time.Duration) {
		res := make([]string, n)
		var wg sync.WaitGroup
		start := time.Now()
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				code, _, err := get(c(i), paths[i%len(paths)])
				if err != nil {
					res[i] = err.Error()
				} else {
					res[i] = fmt.Sprint(code)
				}
			}(i)
		}
		wg.Wait()
		return res, time.Since(start)
	}
	ok := func(res []string) bool {
		for _, r := range res {
			if r != "200" {
				return false
			}
		}
		return true
	}

	// 4 本を同時に送って keep-alive の接続を 4 本作り、開いたままにする
	warm, took := run(func(int) *http.Client { return held }, 4)
	if !ok(warm) || took > 10*time.Second {
		t.Fatalf("4 concurrent requests via traefik: %v in %s", warm, took)
	}
	// 新しい接続で 8 本を同時に送る
	fresh := func(int) *http.Client {
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
	}
	res, took := run(fresh, 8)
	t.Logf("via traefik: %v in %s (paths %v)", res, took.Round(time.Millisecond), paths)
	if !ok(res) || took > 10*time.Second {
		t.Errorf("8 concurrent requests via traefik with 4 keep-alive connections open: %v in %s (want all 200 within 10s)", res, took)
	}
	// 開いたままの接続もまだ使える
	if again, _ := run(func(int) *http.Client { return held }, 4); !ok(again) {
		t.Errorf("keep-alive connections after the burst: %v", again)
	}
}
