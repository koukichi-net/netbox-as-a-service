package ratelimit

import (
	"testing"
	"time"
)

func TestLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := New(60, 3, func() time.Time { return now })
	for i := range 3 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("%d 回目は通るはず", i+1)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("4 回目は止まるはず: ok=%v wait=%v", ok, wait)
	}
	// キーが違えば別に数える
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("別のキーは通るはず")
	}
	// 1 秒で 1 回分戻る
	now = now.Add(time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("1 秒後は通るはず")
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("戻ったのは 1 回分だけ")
	}
	// 長く空けても burst を超えてためない
	now = now.Add(time.Hour)
	for range 3 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatal("burst までは通るはず")
		}
	}
	if ok, _ := l.Allow("a"); ok {
		t.Fatal("burst を超えてためない")
	}
}

func TestNilLimiter(t *testing.T) {
	l := New(0, 0, nil)
	if l != nil {
		t.Fatal("0 なら nil")
	}
	for range 1000 {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatal("nil はいつも通す")
		}
	}
}

func TestSweep(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := New(60, 1, func() time.Time { return now })
	l.Allow("old")
	now = now.Add(time.Minute)
	l.sweep(now)
	if _, ok := l.buckets["old"]; ok {
		t.Fatal("満杯に戻ったバケットは捨てる")
	}
	l.Allow("fresh")
	l.sweep(now)
	if _, ok := l.buckets["fresh"]; !ok {
		t.Fatal("使ったばかりのバケットは残す")
	}
}
