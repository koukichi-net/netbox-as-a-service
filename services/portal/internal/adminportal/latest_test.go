package adminportal

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/web"
)

// slowJobs は InstanceJobs を呼ばれたら fn を呼ぶ jobSource。
type slowJobs struct {
	calls atomic.Int32
	fn    func(ctx context.Context, id string) ([]api.Job, error)
}

func (s *slowJobs) JobLogs(context.Context, string, int64, int) (*api.JobLogs, error) {
	return nil, nil
}
func (s *slowJobs) InstanceJobs(ctx context.Context, id string, _ int) ([]api.Job, error) {
	s.calls.Add(1)
	return s.fn(ctx, id)
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func items(n int) []api.Instance {
	out := make([]api.Instance, n)
	for i := range out {
		out[i].ID = string(rune('a' + i))
	}
	return out
}

// 要求が取り消されたら、それ以上 tenant を呼ばず、取り消しによる失敗は記録しない。
func TestLatestJobsStopsOnCancel(t *testing.T) {
	logs := &syncBuf{}
	a := &App{Server: &web.Server{Options: web.Options{Logger: slog.New(slog.NewTextHandler(logs, nil))}}}
	ctx, cancel := context.WithCancel(context.Background())
	src := &slowJobs{fn: func(c context.Context, id string) ([]api.Job, error) {
		cancel()
		<-c.Done()
		return nil, &api.Error{Code: api.CodeUnavailable, Message: c.Err().Error()}
	}}
	r := httptest.NewRequest("GET", "/jobs", nil).WithContext(ctx)
	got := a.latestJobs(r, src, items(20))
	if len(got) != 0 {
		t.Errorf("got %v", got)
	}
	if n := src.calls.Load(); n > latestJobsParallel {
		t.Errorf("called %d times after cancel", n)
	}
	if logs.String() != "" {
		t.Errorf("logged: %s", logs.String())
	}
	// はじめから取り消されていれば 1 回も呼ばない
	src.calls.Store(0)
	a.latestJobs(r, src, items(5))
	if n := src.calls.Load(); n != 0 {
		t.Errorf("called %d times", n)
	}
}

// 読めたものだけを返し、取り消し以外の失敗は記録する。同時に呼ぶのは latestJobsParallel 件まで。
func TestLatestJobsParallelLimit(t *testing.T) {
	logs := &syncBuf{}
	a := &App{Server: &web.Server{Options: web.Options{Logger: slog.New(slog.NewTextHandler(logs, nil))}}}
	var cur, peak atomic.Int32
	src := &slowJobs{fn: func(c context.Context, id string) ([]api.Job, error) {
		n := cur.Add(1)
		defer cur.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if _, ok := c.Deadline(); !ok {
			t.Error("no per-call timeout")
		}
		if id == "c" {
			return nil, errors.New("boom")
		}
		return []api.Job{{ID: "job-" + id}}, nil
	}}
	got := a.latestJobs(httptest.NewRequest("GET", "/jobs", nil), src, items(25))
	if src.calls.Load() != latestJobsMax || len(got) != latestJobsMax-1 || got["a"].ID != "job-a" || got["c"] != nil {
		t.Errorf("calls %d got %d", src.calls.Load(), len(got))
	}
	if peak.Load() > latestJobsParallel {
		t.Errorf("peak %d", peak.Load())
	}
	if !bytes.Contains([]byte(logs.String()), []byte("boom")) {
		t.Errorf("not logged: %s", logs.String())
	}
}
