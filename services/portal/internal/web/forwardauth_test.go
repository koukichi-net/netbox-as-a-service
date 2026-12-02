package web

import (
	"fmt"
	"testing"
	"time"
)

func TestAllowLogDueAndBounded(t *testing.T) {
	var l allowLog
	now := time.Unix(1_000_000, 0)
	if !l.due("a", now) || l.due("a", now.Add(time.Minute)) {
		t.Fatal("same sub within allowLogEvery should be logged once")
	}
	if !l.due("b", now) {
		t.Fatal("another sub should be logged")
	}
	if !l.due("a", now.Add(allowLogEvery)) {
		t.Fatal("same sub after allowLogEvery should be logged again")
	}
	// 時計が戻ったときも残す（覚えた時刻を信じない）
	if !l.due("a", now) {
		t.Fatal("clock went back")
	}
	// 覚える数には上限がある
	for i := range allowLogMax * 3 {
		l.due(fmt.Sprintf("s%d", i), now)
		if len(l.last) > allowLogMax {
			t.Fatalf("table grew to %d", len(l.last))
		}
	}
	// 古いものから消す：期限を過ぎたものがあれば、それだけを消す
	var m allowLog
	for i := range allowLogMax - 1 {
		m.due(fmt.Sprintf("old%d", i), now)
	}
	m.due("fresh", now.Add(allowLogEvery))
	m.due("new", now.Add(allowLogEvery))
	if _, ok := m.last["fresh"]; !ok || len(m.last) != 2 {
		t.Errorf("expired entries were not dropped selectively: len=%d", len(m.last))
	}
}
