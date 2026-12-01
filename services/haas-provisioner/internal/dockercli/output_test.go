package dockercli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type collected struct {
	mu    sync.Mutex
	lines []string
}

func (c *collected) add(s string) {
	c.mu.Lock()
	c.lines = append(c.lines, s)
	c.mu.Unlock()
}

func (c *collected) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

// 行は \n だけで分ける（\r は行の中に残す）。
func TestLineWriter(t *testing.T) {
	var got []string
	w := &lineWriter{stream: "stderr", out: func(stream, line string) { got = append(got, stream+":"+line) }}
	w.Write([]byte("Container a  Creat"))
	w.Write([]byte("ing\r\nContainer a  Started\n\nprogress 1\rprogress 2\npartial"))
	w.flush()
	want := []string{"stderr:Container a  Creating\r", "stderr:Container a  Started", "stderr:progress 1\rprogress 2", "stderr:partial"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %q", got)
	}
}

// 64KiB を超える行は、そこまでを 1 行として流し、次の改行までの残りは捨てる（行を 2 つに分けない）。
func TestLineWriterLongLine(t *testing.T) {
	var got []string
	w := &lineWriter{stream: "stdout", out: func(_, line string) { got = append(got, line) }}
	long := strings.Repeat("a", maxPendingLine-3) + "SECRETVALUE" + strings.Repeat("b", 100)
	w.Write([]byte(long[:1000]))
	w.Write([]byte(long[1000:] + "\nnext\n"))
	if len(got) != 2 || len(got[0]) != maxPendingLine || got[1] != "next" || strings.Contains(strings.Join(got, ""), "VALUE") {
		t.Errorf("lines=%d first=%d", len(got), len(got[0]))
	}
}

func TestSplitLogTimestamp(t *testing.T) {
	ts, text := SplitLogTimestamp("2026-12-01T00:00:01.123456789Z hello world")
	if !ts.Equal(time.Date(2026, 12, 1, 0, 0, 1, 123456789, time.UTC)) || text != "hello world" {
		t.Errorf("got %v %q", ts, text)
	}
	for _, in := range []string{"no timestamp here", "2026-12-01 not RFC3339", ""} {
		if ts, text := SplitLogTimestamp(in); !ts.IsZero() || text != in {
			t.Errorf("SplitLogTimestamp(%q) = %v %q", in, ts, text)
		}
	}
}

func TestLogsSince(t *testing.T) {
	r := &rec{}
	c := Compose{R: r, Project: "naas-t-a", File: "/s/a/compose.yaml"}
	c.Logs(context.Background(), "netbox", 25, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	c.Logs(context.Background(), "netbox", 25, time.Time{})
	got := strings.Join(r.calls[0], " ") + "|" + strings.Join(r.calls[1], " ")
	if !strings.Contains(got, "--timestamps --tail 25 --since 2026-12-01T00:00:00Z netbox|") || strings.Contains(strings.SplitN(got, "|", 2)[1], "--since") {
		t.Errorf("calls = %s", got)
	}
}

func TestSplitLogPrefix(t *testing.T) {
	cases := []struct{ in, svc, text string }{
		{"netbox-1  | 2026-12-01T00:00:00.000000000Z hello | world", "netbox", "2026-12-01T00:00:00.000000000Z hello | world"},
		{"netbox-worker-1  | x", "netbox-worker", "x"},
		{"naas-t-acme-postgres-1  | y", "postgres", "y"},
		{"no prefix here", "", "no prefix here"},
		{"some text | with bar", "", "some text | with bar"},
		{"|leading", "", "|leading"},
	}
	for _, c := range cases {
		svc, text := SplitLogPrefix(c.in, "naas-t-acme")
		if svc != c.svc || text != c.text {
			t.Errorf("SplitLogPrefix(%q) = %q, %q", c.in, svc, text)
		}
	}
}

// fakeDockerScript は docker の代わりに動くシェルスクリプトを置く。
func fakeDockerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// ExecRunner は出力を取りつつ、1 行ずつ OutputFunc にも流す。
func TestExecRunnerStreamsOutput(t *testing.T) {
	bin := fakeDockerScript(t, "echo out1\necho err1 >&2\nprintf 'out2'\n")
	var got collected
	ctx := WithOutput(context.Background(), func(stream, line string) { got.add(stream + ":" + line) })
	stdout, stderr, err := ExecRunner{Bin: bin}.Run(ctx, []string{"compose", "up"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(stdout) != "out1\nout2" || string(stderr) != "err1\n" {
		t.Errorf("stdout=%q stderr=%q", stdout, stderr)
	}
	lines := strings.Join(got.get(), "|")
	for _, want := range []string{"stdout:out1", "stderr:err1", "stdout:out2"} {
		if !strings.Contains(lines, want) {
			t.Errorf("missing %q in %q", want, lines)
		}
	}
	// ctx に載せなければ流さない
	if _, _, err := (ExecRunner{Bin: bin}).Run(context.Background(), []string{"x"}, nil); err != nil {
		t.Fatal(err)
	}
}

// FollowLogs は ctx が終わるとプロセスを止め、終わるのを待ってから戻る（プロセスを残さない）。
func TestFollowLogsStopsProcess(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	argsFile := filepath.Join(t.TempDir(), "args")
	bin := fakeDockerScript(t, `echo "$@" > `+argsFile+`
echo $$ > `+pidFile+`
echo "netbox-1  | 2026-12-01T00:00:00Z booting"
echo "postgres-1  | 2026-12-01T00:00:01Z ready" >&2
echo "no prefix"
exec sleep 600
`)
	c := Compose{R: ExecRunner{Bin: bin}, Project: "naas-t-a", File: "/s/a/compose.yaml"}
	ctx, cancel := context.WithCancel(context.Background())
	var got collected
	done := make(chan error, 1)
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	go func() {
		done <- c.FollowLogs(ctx, since, []string{"netbox", "postgres"}, func(svc string, ts time.Time, line string) {
			got.add(svc + "=" + ts.Format(time.RFC3339) + "=" + line)
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(got.get()) < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("lines not delivered: %q", got.get())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("FollowLogs did not return after cancel")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("process %d is still alive (kill -0: %v)", pid, err)
	}
	lines := strings.Join(got.get(), "|")
	if !strings.Contains(lines, "netbox=2026-12-01T00:00:00Z=booting") || !strings.Contains(lines, "postgres=2026-12-01T00:00:01Z=ready") ||
		!strings.Contains("|"+lines+"|", "|=0001-01-01T00:00:00Z=no prefix|") { // サービスが 2 つなので、接頭辞の無い行のサービス名は空
		t.Errorf("lines = %q", lines)
	}
	args, _ := os.ReadFile(argsFile)
	if want := "compose --project-name naas-t-a --file /s/a/compose.yaml logs --follow --timestamps --no-color --since 2026-12-01T00:00:00Z netbox postgres"; strings.TrimSpace(string(args)) != want {
		t.Errorf("args = %q", args)
	}
}

// concurrentRunner は stdout と stderr の行を、別々のゴルーチンから同時に OutputFunc に流す Runner。
type concurrentRunner struct{ lines int }

func (r concurrentRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	out := Output(ctx)
	var wg sync.WaitGroup
	for _, stream := range []string{"stdout", "stderr"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range r.lines {
				out(stream, fmt.Sprintf("netbox-1  | 2026-12-01T00:00:%02d.%06dZ %s %d", i%60, i, stream, i))
			}
		}()
	}
	wg.Wait()
	return nil, nil, nil
}

// FollowLogs は fn を一列に呼ぶ（fn がロック無しで map を書き換えても、-race で落ちない）。
func TestFollowLogsSerializesCallback(t *testing.T) {
	c := Compose{R: concurrentRunner{lines: 500}, Project: "naas-t-a"}
	seen := map[string]bool{} // ロックしない
	last := time.Time{}
	err := c.FollowLogs(context.Background(), time.Time{}, []string{"netbox"}, func(svc string, ts time.Time, line string) {
		seen[line] = true
		if ts.After(last) {
			last = ts
		}
	})
	if err != nil || len(seen) != 1000 {
		t.Errorf("err=%v lines=%d", err, len(seen))
	}
}

// ExecRunner も、stdout と stderr の行を一列に OutputFunc に流す。
func TestExecRunnerSerializesOutput(t *testing.T) {
	bin := fakeDockerScript(t, `i=0
while [ $i -lt 300 ]; do echo "out $i"; echo "err $i" >&2; i=$((i+1)); done
`)
	seen := map[string]bool{} // ロックしない
	ctx := WithOutput(context.Background(), func(stream, line string) { seen[stream+line] = true })
	if _, _, err := (ExecRunner{Bin: bin}).Run(ctx, []string{"compose", "up"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 600 {
		t.Errorf("lines = %d", len(seen))
	}
}
