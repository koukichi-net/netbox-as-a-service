// Package worker は tenant からジョブを取り出して実行する。
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/catalog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/telemetry"
)

type TenantAPI interface {
	Claim(ctx context.Context, workerID string) (*clients.Job, error)
	Heartbeat(ctx context.Context, l clients.Lease) error
	Complete(ctx context.Context, l clients.Lease, r clients.Result) error
	Fail(ctx context.Context, l clients.Lease, f clients.Failure) error
	Release(ctx context.Context, l clients.Lease) error
	AppendLogs(ctx context.Context, l clients.Lease, lines []joblog.Line) error
}

type NotifierAPI interface {
	Send(ctx context.Context, m clients.Message) error
}

type Worker struct {
	Cfg      *config.Config
	Tenant   TenantAPI
	Notifier NotifierAPI
	Docker   dockercli.Runner
	Store    *stack.Store
	Catalog  *catalog.Catalog // nil ならプラグインの key の形だけを検査する
	Log      *slog.Logger
	Probe    func(ctx context.Context, fqdn string, mcp bool) error // nil なら公開 URL の確認を省く

	pollInterval time.Duration // healthy を待つ間の確認の間隔（試験で短くする。0 なら 5 秒）

	locksMu sync.Mutex
	locks   map[string]*idLock // netbox_id ごとのロック（使い終わったら消す）
	wg      sync.WaitGroup
}

// jobGrace はジョブ全体の期限のうち、healthy を待つ時間（HEALTH_TIMEOUT）に足す分。
const jobGrace = 15 * time.Minute

// docker の各操作の期限
const (
	upTimeout      = 10 * time.Minute // postgres などのイメージの取得を含む
	downTimeout    = 5 * time.Minute
	execTimeout    = 5 * time.Minute
	inspectTimeout = 30 * time.Second
	logsTimeout    = 20 * time.Second
)

// permanentError は再試行しても直らない失敗（retryable=false で fail を送る）。
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func permanent(format string, args ...any) error {
	return permanentError{fmt.Errorf(format, args...)}
}

// rolledBackError は reconfigure が失敗したが、元の構成に戻せたこと（fail に rolled_back を付ける）。
type rolledBackError struct{ err error }

func (e rolledBackError) Error() string { return e.err.Error() }
func (e rolledBackError) Unwrap() error { return e.err }

// Run は ctx が終わるまでジョブを取り出し続ける。ctx が終わったら、実行中のジョブを止めて
// release で tenant に返し、すべて終わってから戻る。
func (w *Worker) Run(ctx context.Context) {
	sem := make(chan struct{}, w.Cfg.MaxConcurrentJobs)
	timer := time.NewTimer(0)
	defer timer.Stop()
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-timer.C:
		}
		// 空きができるまでは claim しない
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		job, err := w.Tenant.Claim(ctx, w.Cfg.WorkerID)
		if err != nil || job == nil {
			<-sem
			if err != nil && ctx.Err() == nil {
				w.Log.Warn("claim failed", "error", err)
			}
			timer.Reset(w.Cfg.ClaimInterval)
			continue
		}
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			defer func() { <-sem }()
			w.handle(ctx, job)
		}()
		// 続けて取れるものがあるかもしれないので、すぐに次を試す
		timer.Reset(0)
	}
	w.wg.Wait()
}

func (w *Worker) handle(parent context.Context, job *clients.Job) {
	// ジョブ 1 件を 1 本のトレースにする（docs/otel-design.md 3.2）。claim の空振りには span を作らない。
	// job.kind と job.id は ctx に載せ、根の span だけでなく、段階、Docker、HTTP の呼び出しのすべての span に付ける
	// （Collector の tail_sampling は根の span が届く前に判定するため）
	kind := jobKind(job.Type)
	parent = telemetry.WithSpanAttributes(parent, attribute.String("job.kind", kind), attribute.String("job.id", job.ID))
	parent, span := telemetry.StartRoot(parent, "job "+kind, attribute.String("instance.id", job.Instance.NetboxID))
	log := w.Log.With("job_id", job.ID, "job_type", job.Type, "netbox_id", job.Instance.NetboxID, "attempts", job.Attempts)
	log.InfoContext(parent, "job started")
	started := time.Now()
	outcome, jobErr := "failure", error(nil)
	defer func() {
		recordJob(parent, kind, outcome, time.Since(started))
		telemetry.End(span, jobErr)
	}()
	lease := clients.Lease{JobID: job.ID, WorkerID: w.Cfg.WorkerID, LeaseID: job.LeaseID}
	// ジョブのログの記録係（docs/job-log-design.md 4 章）。パニックなどで途中で抜けても、送るゴルーチンを残さない
	rec := w.newJobLog(parent, lease, log)
	defer rec.Close()
	logJobStart(rec, job)

	// ジョブ全体の期限。heartbeat が 409 を受けたら ErrLockLost を原因にして止める
	deadlineCtx, cancelDeadline := context.WithTimeout(parent, w.Cfg.HealthTimeout+jobGrace)
	defer cancelDeadline()
	ctx, cancel := context.WithCancelCause(deadlineCtx)
	defer cancel(nil)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		// heartbeat は数十秒おきなので span を作らない（tenant 側でも作らない）
		w.heartbeat(telemetry.Untraced(ctx), cancel, lease, log)
	}()

	res, redact, err := w.process(joblog.WithRecorder(ctx, rec), job, log)
	lockLost := errors.Is(context.Cause(ctx), clients.ErrLockLost)
	cancel(nil)
	<-hbDone
	// 結果を記録し、complete・fail・release の前に、残りの行を送り切る（上限 5 秒。停止のときは shutdownLogFlush）
	logJobEnd(rec, err, lockLost, parent.Err() != nil, time.Since(started))
	if parent.Err() != nil {
		rec.CloseWithin(shutdownLogFlush)
	} else {
		rec.Close()
	}

	// 終了処理の通信は、親の ctx が終わっていても少しだけ続ける
	finCtx, finCancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer finCancel()
	took := time.Since(started).Round(time.Second).String()

	switch {
	case err == nil:
		if cerr := w.retry(finCtx, func(c context.Context) error { return w.Tenant.Complete(c, lease, res) }); cerr != nil {
			log.ErrorContext(parent, "complete failed", "error", cerr)
			jobErr = cerr
			return
		}
		outcome = "success"
		log.InfoContext(parent, "job succeeded", "duration", took, "netbox_version", res.NetboxVersion, "netbox_image", res.NetboxImage)
	case lockLost:
		outcome, jobErr = "lock_lost", err
		log.WarnContext(parent, "job abandoned: lock lost", "error", redact(err.Error()))
	case parent.Err() != nil:
		outcome, jobErr = "interrupted", err
		log.WarnContext(parent, "job interrupted by shutdown; releasing", "error", redact(err.Error()))
		if rerr := w.retry(finCtx, func(c context.Context) error { return w.Tenant.Release(c, lease) }); rerr != nil {
			log.ErrorContext(parent, "release failed", "error", rerr)
		}
	default:
		var pe permanentError
		var rb rolledBackError
		f := clients.Failure{
			Error:      truncate(redact(err.Error()), 4000),
			Retryable:  !errors.As(err, &pe),
			RolledBack: errors.As(err, &rb),
		}
		jobErr = err
		span.SetAttributes(attribute.Bool("job.retryable", f.Retryable), attribute.Bool("job.rolled_back", f.RolledBack))
		log.ErrorContext(parent, "job failed", "error", f.Error, "retryable", f.Retryable, "rolled_back", f.RolledBack, "duration", took)
		if ferr := w.retry(finCtx, func(c context.Context) error { return w.Tenant.Fail(c, lease, f) }); ferr != nil {
			log.ErrorContext(parent, "fail report failed", "error", ferr)
		}
	}
}

func (w *Worker) heartbeat(ctx context.Context, cancel context.CancelCauseFunc, lease clients.Lease, log *slog.Logger) {
	t := time.NewTicker(w.Cfg.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := w.Tenant.Heartbeat(ctx, lease)
		switch {
		case err == nil:
		case errors.Is(err, clients.ErrLockLost):
			log.Warn("heartbeat rejected; stopping job", "error", err)
			cancel(clients.ErrLockLost)
			return
		case ctx.Err() == nil:
			log.Warn("heartbeat failed", "error", err)
		}
	}
}

// retry は一時的な通信の失敗に備えて数回やり直す。409（ジョブがほかに渡った）はやり直さない。
func (w *Worker) retry(ctx context.Context, f func(context.Context) error) error {
	var err error
	for i := range 5 {
		if err = f(ctx); err == nil || errors.Is(err, clients.ErrLockLost) {
			return err
		}
		// やり直す前の待ちを span にする（一時的な失敗のときだけ通る）
		_, span := telemetry.StartSpan(ctx, "retry.wait", attribute.Int("retry.attempt", i+1))
		select {
		case <-ctx.Done():
			telemetry.End(span, ctx.Err())
			return errors.Join(err, ctx.Err())
		case <-time.After(time.Duration(i+1) * time.Second):
		}
		span.End()
	}
	return err
}

// idLock は netbox_id ごとのロック。待つ間も ctx を見られるよう、容量 1 のチャネルで作る。
type idLock struct {
	ch   chan struct{}
	refs int // 持っている・待っているジョブの数（0 になったら表から消す）
}

// lockID は netbox_id のロックを取る。ctx が終われば待つのをやめてエラーを返す。
func (w *Worker) lockID(ctx context.Context, id string) (func(), error) {
	w.locksMu.Lock()
	if w.locks == nil {
		w.locks = map[string]*idLock{}
	}
	l, ok := w.locks[id]
	if !ok {
		l = &idLock{ch: make(chan struct{}, 1)}
		w.locks[id] = l
	}
	l.refs++
	w.locksMu.Unlock()

	done := func() {
		w.locksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(w.locks, id)
		}
		w.locksMu.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; done() }, nil
	default:
	}
	// 同じインスタンスのほかのジョブが終わるのを待つときだけ、待ちを span（instance.lock_wait）にする
	_, span := telemetry.StartSpan(ctx, "instance.lock_wait")
	select {
	case l.ch <- struct{}{}:
		span.End()
		return func() { <-l.ch; done() }, nil
	case <-ctx.Done():
		done()
		telemetry.End(span, ctx.Err())
		return nil, fmt.Errorf("waiting for another job on %s: %w", id, context.Cause(ctx))
	}
}

func (w *Worker) lockCount() int {
	w.locksMu.Lock()
	defer w.locksMu.Unlock()
	return len(w.locks)
}

func (w *Worker) process(ctx context.Context, job *clients.Job, log *slog.Logger) (clients.Result, func(string) string, error) {
	noRedact := func(s string) string { return s }
	id := job.Instance.NetboxID
	if err := stack.ValidateNetboxID(id); err != nil {
		return clients.Result{}, noRedact, permanent("%v", err)
	}
	if job.LeaseID == "" {
		return clients.Result{}, noRedact, permanent("job has no lease_id")
	}
	unlock, err := w.lockID(ctx, id)
	if err != nil {
		return clients.Result{}, noRedact, err
	}
	defer unlock()

	t := &task{w: w, job: job, id: id, log: log, rec: joblog.From(ctx)}
	t.registerStoredSecrets()
	var res clients.Result
	switch job.Type {
	case "provision":
		res, err = t.provision(ctx)
	case "reconfigure":
		res, err = t.reconfigure(ctx)
	case "restart":
		res, err = t.restart(ctx)
	case "destroy":
		err = t.destroy(ctx)
	default:
		err = permanent("unknown job type %q", job.Type)
	}
	return res, t.redact, err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// UTF-8 の途中で切らない
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n] + "…"
}

// newRedactor は秘密の値を伏せ字にする関数を返す。
func newRedactor(values ...string) func(string) string {
	var pairs []string
	for _, v := range values {
		if len(v) >= 6 {
			pairs = append(pairs, v, "[REDACTED]")
		}
	}
	if len(pairs) == 0 {
		return func(s string) string { return s }
	}
	return strings.NewReplacer(pairs...).Replace
}
