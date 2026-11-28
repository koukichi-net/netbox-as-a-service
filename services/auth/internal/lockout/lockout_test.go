package lockout

import (
	"testing"
	"time"
)

func TestLockedUntil(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := func(mins ...float64) []time.Time {
		var out []time.Time
		for _, x := range mins {
			out = append(out, t0.Add(time.Duration(x*float64(time.Minute))))
		}
		return out
	}
	cases := []struct {
		name      string
		failures  []time.Time
		now       time.Time
		wantLock  bool
		wantUntil time.Time
	}{
		{"失敗なし", nil, t0, false, time.Time{}},
		{"4 回ではロックしない", m(0, 1, 2, 3), t0.Add(4 * time.Minute), false, time.Time{}},
		{"5 回でロック", m(0, 1, 2, 3, 4), t0.Add(5 * time.Minute), true, t0.Add(19 * time.Minute)},
		{"ロックの直前", m(0, 1, 2, 3, 4), t0.Add(19*time.Minute - time.Second), true, t0.Add(19 * time.Minute)},
		{"ロックが解ける", m(0, 1, 2, 3, 4), t0.Add(19 * time.Minute), false, time.Time{}},
		{"15 分をちょうど満たす", m(0, 5, 10, 14, 15), t0.Add(16 * time.Minute), true, t0.Add(30 * time.Minute)},
		{"15 分に収まらない", m(0, 5, 10, 14, 15.1), t0.Add(16 * time.Minute), false, time.Time{}},
		{"順不同でもよい", m(4, 0, 3, 1, 2), t0.Add(5 * time.Minute), true, t0.Add(19 * time.Minute)},
		{"後の失敗でロックが延びる", m(0, 1, 2, 3, 4, 10), t0.Add(20 * time.Minute), true, t0.Add(25 * time.Minute)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			until, locked := Default.LockedUntil(c.failures, c.now)
			if locked != c.wantLock || !until.Equal(c.wantUntil) {
				t.Errorf("got (%v, %v), want (%v, %v)", until, locked, c.wantUntil, c.wantLock)
			}
		})
	}
	if Default.Lookback() != 30*time.Minute {
		t.Errorf("Lookback: %v", Default.Lookback())
	}
}
