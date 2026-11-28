// Package lockout はログイン失敗の回数からロック中かどうかを判定する。
package lockout

import (
	"sort"
	"time"
)

// Policy は「Window の間に MaxFailures 回失敗したら、最後の失敗から Duration の間ロックする」という規則。
type Policy struct {
	MaxFailures int
	Window      time.Duration
	Duration    time.Duration
}

// Default は設計書の規則（15 分に 5 回失敗で 15 分ロック）。
var Default = Policy{MaxFailures: 5, Window: 15 * time.Minute, Duration: 15 * time.Minute}

// Lookback は判定に必要な失敗記録の期間。これより古い記録は見なくてよい。
func (p Policy) Lookback() time.Duration { return p.Window + p.Duration }

// LockedUntil は失敗した時刻の一覧から、ロックが解ける時刻を返す。ロック中でなければ ok は false。
func (p Policy) LockedUntil(failures []time.Time, now time.Time) (until time.Time, ok bool) {
	if p.MaxFailures <= 0 || len(failures) < p.MaxFailures {
		return time.Time{}, false
	}
	ts := append([]time.Time(nil), failures...)
	sort.Slice(ts, func(i, j int) bool { return ts[i].Before(ts[j]) })
	for i := p.MaxFailures - 1; i < len(ts); i++ {
		// ts[i] を最後とする MaxFailures 回の失敗が Window 内に収まっていればロックが始まる
		if ts[i].Sub(ts[i-p.MaxFailures+1]) <= p.Window {
			if u := ts[i].Add(p.Duration); u.After(until) {
				until = u
			}
		}
	}
	if until.After(now) {
		return until, true
	}
	return time.Time{}, false
}
