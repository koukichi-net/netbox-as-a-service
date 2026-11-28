package oidcrp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// discovery の取得中にロックを握らず、同時の取得を 1 本にまとめ、失敗をしばらく覚える。
func TestDiscoveryIsSharedAndFailureIsRemembered(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	var fail atomic.Bool
	fail.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		if fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"` + "http://id.test" + `","authorization_endpoint":"http://id.test/authorize",` +
			`"token_endpoint":"http://id.test/oauth/token","userinfo_endpoint":"http://id.test/userinfo","jwks_uri":"http://id.test/keys"}`))
	}))
	defer srv.Close()
	c := New(Config{Issuer: "http://id.test", InternalURL: srv.URL, ClientID: "rp", ClientSecret: "s"})
	now := time.Now()
	var mu sync.Mutex
	c.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	// 1 本目が取得している間に 10 本来ても、取りに行くのは 1 回
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.setup(context.Background())
			errs <- err
		}()
	}
	for hits.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	// 待っている要求は、自分の ctx が切れたらすぐ戻る（ロックに並び続けない）
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	start := time.Now()
	if _, err := c.setup(ctx); err == nil || time.Since(start) > time.Second {
		t.Errorf("waiting setup with a short ctx: %v after %v", err, time.Since(start))
	}
	cancel()
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err == nil {
			t.Error("setup succeeded against a failing discovery")
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("discovery fetched %d times concurrently, want 1", n)
	}
	// 失敗のすぐあとは取り直さない
	fail.Store(false)
	if _, err := c.setup(context.Background()); err == nil || hits.Load() != 1 {
		t.Errorf("retried within the delay: err=%v hits=%d", err, hits.Load())
	}
	// 時間がたてば取り直し、成功したら以後は取りに行かない
	mu.Lock()
	now = now.Add(discoveryRetryDelay + time.Second)
	mu.Unlock()
	for range 3 {
		if _, err := c.setup(context.Background()); err != nil {
			t.Fatalf("after the delay: %v", err)
		}
	}
	if n := hits.Load(); n != 2 {
		t.Errorf("hits = %d, want 2", n)
	}
}
