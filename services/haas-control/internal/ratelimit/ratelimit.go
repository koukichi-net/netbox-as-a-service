// Package ratelimit は、キーごとのトークンバケットで回数を数える（メモリに持つ。複数台では台ごとに数える）。
package ratelimit

import (
	"math"
	"sync"
	"time"
)

// maxKeys は覚えておくキーの数の上限。超えたら満杯に戻ったバケットを捨てる。
const maxKeys = 100_000

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter はキーごとに、1 分あたり perMinute 回（最大 burst 回までためられる）を許す。
type Limiter struct {
	mu      sync.Mutex
	rate    float64 // 1 秒あたりに戻る数
	burst   float64
	now     func() time.Time
	buckets map[string]*bucket
}

// New は Limiter を作る。perMinute が 0 以下なら nil（上限なし）を返す。nil の Limiter はいつも許す。
func New(perMinute, burst int, now func() time.Time) *Limiter {
	if perMinute <= 0 {
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	if now == nil {
		now = time.Now
	}
	return &Limiter{rate: float64(perMinute) / 60, burst: float64(burst), now: now, buckets: map[string]*bucket{}}
}

// Allow は 1 回分を取る。取れなければ false と、次に取れるまでの時間を返す。
func (l *Limiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxKeys {
			l.sweep(now)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(l.burst, b.tokens+el*l.rate)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	return false, wait
}

// sweep は満杯に戻ったバケットを捨てる（捨てても次に来たとき満杯で作り直すので結果は同じ）。
func (l *Limiter) sweep(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}
