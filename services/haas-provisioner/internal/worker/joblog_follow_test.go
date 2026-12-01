package worker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
)

// streamRunner は logs --follow に、stdout と stderr の時刻付きの行を、別々のゴルーチンから同時に流す Runner
// （ExecRunner と同じく、OutputFunc が 2 つのゴルーチンから呼ばれる）。流し終えたら ctx が終わるまで戻らない。
type streamRunner struct {
	lines  int
	mu     sync.Mutex
	active int
}

func (r *streamRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	out := dockercli.Output(ctx)
	r.mu.Lock()
	r.active++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	}()
	var wg sync.WaitGroup
	for _, stream := range []string{"stdout", "stderr"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range r.lines {
				// 同じ行を両方の流れから出す（出し直しの重なりのつもり。1 度だけ記録する）
				out(stream, fmt.Sprintf("netbox-1  | 2026-12-01T00:%02d:%02d.000000000Z line %d", i/60, i%60, i))
			}
		}()
	}
	wg.Wait()
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

func (r *streamRunner) activeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

func newTestRecorder(t *testing.T, opt joblog.Options) (*joblog.Recorder, func() []joblog.Line) {
	t.Helper()
	var mu sync.Mutex
	var got []joblog.Line
	opt.Interval = 10 * time.Millisecond
	rec := joblog.New(context.Background(), func(ctx context.Context, lines []joblog.Line) error {
		mu.Lock()
		got = append(got, lines...)
		mu.Unlock()
		return nil
	}, opt)
	return rec, func() []joblog.Line {
		rec.Close()
		mu.Lock()
		defer mu.Unlock()
		return append([]joblog.Line(nil), got...)
	}
}

// stdout と stderr の行が同時に届いても、追う処理（logDedup）は一列に動く（-race で確かめる）。重なった行は 1 度だけ記録する。
func TestLogFollowerConcurrentStreams(t *testing.T) {
	r := &streamRunner{lines: 300}
	rec, lines := newTestRecorder(t, joblog.Options{})
	ctx := joblog.WithStage(joblog.WithRecorder(context.Background(), rec), "wait_healthy")
	f := startLogFollower(ctx, dockercli.Compose{R: r, Project: "p"}, time.Time{})
	f.update([]dockercli.ServiceState{{Service: "netbox", ID: "c-netbox"}}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for r.activeCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	f.stop()
	if r.activeCount() != 0 {
		t.Error("follower left running")
	}
	seen := map[string]int{}
	for _, l := range lines() {
		if l.Stream == joblog.StreamContainer {
			seen[l.Message]++
		}
	}
	if len(seen) != 300 {
		t.Errorf("distinct lines = %d", len(seen))
	}
	for m, n := range seen {
		if n != 1 {
			t.Errorf("%q recorded %d times", m, n)
		}
	}
}

// コンテナのログが上限に達したら、そのサービスを追うのをやめる（docker のプロセスを止める）。
func TestLogFollowerStopsAtContainerQuota(t *testing.T) {
	r := &streamRunner{lines: 50}
	rec, lines := newTestRecorder(t, joblog.Options{MaxContainerLines: 10})
	ctx := joblog.WithRecorder(context.Background(), rec)
	f := startLogFollower(ctx, dockercli.Compose{R: r, Project: "p"}, time.Time{})
	defer f.stop()
	f.update([]dockercli.ServiceState{{Service: "netbox", ID: "c-netbox"}}, nil)
	// stop を呼ぶ前に、追うゴルーチンが自分で終わり、docker（偽物）も止まる
	done := make(chan struct{})
	go func() { f.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("follower did not stop at the quota")
	}
	if f.ctx.Err() != nil || r.activeCount() != 0 {
		t.Errorf("ctx err=%v active=%d", f.ctx.Err(), r.activeCount())
	}
	got := lines()
	n := 0
	for _, l := range got {
		if l.Stream == joblog.StreamContainer {
			n++
		}
	}
	if n != 10 {
		t.Errorf("container lines = %d", n)
	}
	if msgs := strings.Join(joblogMessages(got), "|"); !strings.Contains(msgs, "コンテナのログが上限（10 行）に達したので") {
		t.Errorf("no notice: %s", msgs)
	}
}

func joblogMessages(lines []joblog.Line) []string {
	var out []string
	for _, l := range lines {
		out = append(out, l.Message)
	}
	return out
}

// 末尾は、エラー文に付ける形（時刻を除き、サービス名の接頭辞は残す）と、記録する行（docker の時刻と本文）に分ける。
func TestSplitTailLogs(t *testing.T) {
	raw := "netbox-1  | 2026-12-01T00:00:01.500000000Z boom 1\nnetbox-worker-1  | 2026-12-01T00:00:02Z boom 2\nno prefix"
	display, lines := splitTailLogs(raw, "p", "netbox", true)
	if display != "netbox-1  | boom 1\nnetbox-worker-1  | boom 2\nno prefix" {
		t.Errorf("display = %q", display)
	}
	t1 := time.Date(2026, 12, 1, 0, 0, 1, 500_000_000, time.UTC)
	if len(lines) != 3 || lines[0] != (tailLine{"netbox", t1, "boom 1"}) || lines[1].service != "netbox-worker" ||
		lines[2] != (tailLine{"netbox", time.Time{}, "no prefix"}) {
		t.Errorf("lines = %+v", lines)
	}
	// --no-log-prefix の形
	display, lines = splitTailLogs("2026-12-01T00:00:01.5Z Error: x\nplain", "p", "headscale", false)
	if display != "Error: x\nplain" || lines[0] != (tailLine{"headscale", t1, "Error: x"}) || lines[1].text != "plain" {
		t.Errorf("display=%q lines=%+v", display, lines)
	}
}
