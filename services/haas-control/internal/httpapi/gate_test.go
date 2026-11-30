package httpapi

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGate(t *testing.T) {
	g := newGate(3, 2)
	ctx := context.Background()
	const wait = 50 * time.Millisecond
	mustAcquire := func(inst string) func() {
		t.Helper()
		rel, err := g.acquire(ctx, inst, wait)
		if err != nil {
			t.Fatalf("%s: %v", inst, err)
		}
		return rel
	}
	a1, a2 := mustAcquire("a"), mustAcquire("a")
	// インスタンスごとの枠（2）
	if _, err := g.acquire(ctx, "a", wait); !errors.Is(err, errBusy) {
		t.Fatalf("インスタンスの枠が埋まっているはず: %v", err)
	}
	b1 := mustAcquire("b")
	// 全体の枠（3）
	if _, err := g.acquire(ctx, "c", wait); !errors.Is(err, errBusy) {
		t.Fatalf("全体の枠が埋まっているはず: %v", err)
	}
	// 1 つ返せば取れる。返すのは何回呼んでも 1 回分
	a1()
	a1()
	c1 := mustAcquire("c")
	// 取り消し
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := g.acquire(cctx, "d", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("取り消しのはず: %v", err)
	}
	// 待っているうちに空けば取れる
	go func() { time.Sleep(20 * time.Millisecond); b1() }()
	d1, err := g.acquire(ctx, "d", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	a2()
	c1()
	d1()
	if len(g.global) != 0 || len(g.per) != 0 {
		t.Errorf("すべて返したら空になるはず: global=%d per=%d", len(g.global), len(g.per))
	}
}
