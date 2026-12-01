package httpapi

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/telemetry"
)

// errBusy は、Headscale を同時に呼ぶ数の枠が待ちの時間内に空かなかったこと。
var errBusy = errors.New("Headscale への要求が混み合っています")

// gate は Headscale を同時に呼ぶ数を、全体とインスタンスごとに絞る。
// 応答を読む領域が呼ぶ数に比例して増えるので、メモリの上限を超えないようにするためのもの。
type gate struct {
	global chan struct{}
	perMax int

	mu  sync.Mutex
	per map[string]*instSlot
}

type instSlot struct {
	ch   chan struct{}
	refs int // 待っているものと持っているものの数（0 になったら捨てる）
}

func newGate(global, perInstance int) *gate {
	if global < 1 {
		global = 1
	}
	if perInstance < 1 {
		perInstance = 1
	}
	return &gate{global: make(chan struct{}, global), perMax: perInstance, per: map[string]*instSlot{}}
}

// acquire は、インスタンスの枠、全体の枠の順に取る。wait のうちに取れなければ errBusy、
// 要求が取り消されたら ctx のエラーを返す。取れたら、返した関数で必ず返す。
func (g *gate) acquire(ctx context.Context, inst string, wait time.Duration) (func(), error) {
	g.mu.Lock()
	s := g.per[inst]
	if s == nil {
		s = &instSlot{ch: make(chan struct{}, g.perMax)}
		g.per[inst] = s
	}
	s.refs++
	g.mu.Unlock()
	unref := func() {
		g.mu.Lock()
		s.refs--
		if s.refs == 0 {
			delete(g.per, inst)
		}
		g.mu.Unlock()
	}

	// 両方の枠がすぐに取れれば待たない。取れないときだけ、待ちを span（headscale.queue_wait）にする
	if !g.tryTake(s) {
		_, span := telemetry.StartSpan(ctx, "headscale.queue_wait")
		err := g.waitTake(ctx, s, wait)
		if errors.Is(err, errBusy) {
			span.SetAttributes(attribute.Bool("queue.timed_out", true))
		}
		telemetry.End(span, err)
		if err != nil {
			unref()
			return nil, err
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-g.global
			<-s.ch
			unref()
		})
	}, nil
}

// tryTake は、インスタンスの枠と全体の枠を待たずに取る。どちらかが取れなければ何も持たずに false を返す。
func (g *gate) tryTake(s *instSlot) bool {
	select {
	case s.ch <- struct{}{}:
	default:
		return false
	}
	select {
	case g.global <- struct{}{}:
		return true
	default:
		<-s.ch
		return false
	}
}

// waitTake は、インスタンスの枠、全体の枠の順に、wait のうちに取る。取れなければ何も持たずにエラーを返す。
func (g *gate) waitTake(ctx context.Context, s *instSlot, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case s.ch <- struct{}{}:
	case <-timer.C:
		return errBusy
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case g.global <- struct{}{}:
	case <-timer.C:
		<-s.ch
		return errBusy
	case <-ctx.Done():
		<-s.ch
		return ctx.Err()
	}
	return nil
}
