package worker

// このファイルは provisioner と haas-provisioner に同じ中身で置く（モジュールのパスは読み替える。make check-shared が確かめる）。
// モジュールごとに違う部分（伏せる値の登録）は joblog.go に置く。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/joblog"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// ジョブのログ（docs/job-log-design.md 4 章）。記録係は handle がジョブごとに作り、ctx に載せて段階や docker の呼び出しに渡す。
// 記録する行は slog にも OpenTelemetry にも出さない（tenant にだけ送る）。

// newJobLog はジョブの記録係を作る（送るゴルーチンが始まる。終わったら Close を呼ぶ）。
func (w *Worker) newJobLog(parent context.Context, lease clients.Lease, log *slog.Logger) *joblog.Recorder {
	send := func(ctx context.Context, lines []joblog.Line) error {
		return jobLogSendError(w.Tenant.AppendLogs(ctx, lease, lines))
	}
	// 送る呼び出しには span を作らない（ジョブの間、2 秒おきに続くため）。ジョブが中断されても送り切れるよう、取り消されない ctx にする
	base := telemetry.Untraced(context.WithoutCancel(parent))
	rec := joblog.New(base, send, joblog.Options{OnSendError: func(err error) {
		log.Warn("cannot send job log", "error", err)
	}})
	// 運営のトークン（tenant と notifier を呼ぶもの）
	rec.AddSecrets(w.Cfg.ProvisionerAPIToken, w.Cfg.InternalAPIToken)
	return rec
}

// jobLogSendError は、ログを送れなかったときの扱いを記録係に伝える。409（リースが合わない）と 404 は以後送らない、
// 413 は半分に分けて送り直す、そのほかの 4xx はそのまとまりを捨てる、通信の失敗と 5xx は送り直す。
func jobLogSendError(err error) error {
	var ae *clients.APIError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, clients.ErrLockLost), errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		return fmt.Errorf("%w: %w", joblog.ErrStop, err)
	case errors.As(err, &ae) && ae.Status == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w: %w", joblog.ErrTooLarge, err)
	case errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 &&
		ae.Status != http.StatusRequestTimeout && ae.Status != http.StatusTooManyRequests:
		return fmt.Errorf("%w: %w", joblog.ErrRejected, err)
	}
	return err
}

// logJobStart はジョブの始まりを記録する。2 回目以降の試行なら、やり直しであることも残す。
func logJobStart(rec *joblog.Recorder, job *clients.Job) {
	rec.Step(joblog.JobStage, joblog.LevelInfo, fmt.Sprintf("ジョブを始める（%s、%d 回目の試行）", job.Type, job.Attempts))
	if job.Attempts > 1 {
		rec.Step(joblog.JobStage, joblog.LevelWarn, "前の試行が失敗したか中断されたので、やり直す")
	}
}

// logJobEnd はジョブの結果を記録する（handle の switch と同じ順で判定する）。失敗のときはエラー文を 1 行ずつ残す
// （エラー文に付けたコンテナのログは、container の行として記録済みなので除く）。どちらも段階の行とは別の枠（Final、Failure）
// から取るので、段階の行が上限に達していても残る。
func logJobEnd(rec *joblog.Recorder, err error, lockLost, interrupted bool, took time.Duration) {
	switch {
	case err == nil:
		rec.Final(joblog.JobStage, joblog.LevelInfo, fmt.Sprintf("ジョブが終わった（%s）", seconds(took)))
	case lockLost:
		rec.Final(joblog.JobStage, joblog.LevelWarn, "ジョブがほかのワーカーに渡った（リースを失った）ので、やめた")
	case interrupted:
		rec.Final(joblog.JobStage, joblog.LevelWarn, "provisioner を止めるので、ジョブを中断して tenant に返す")
	default:
		// 再試行するかは tenant が決める（試行の回数やロールバックによる）。fail の前に送り切るので応答も書けない。
		// ここでは provisioner が報告する事実（再試行しても直らない失敗か、元の構成に戻したか）だけを書く
		msg := fmt.Sprintf("ジョブが失敗した（%s）", seconds(took))
		var pe permanentError
		var rb rolledBackError
		if errors.As(err, &pe) {
			msg += "。再試行しても直らない失敗として返す"
		}
		if errors.As(err, &rb) {
			msg += "。前の構成に戻した"
		}
		rec.Final(joblog.JobStage, joblog.LevelError, msg)
		rec.Failure(joblog.JobStage, err.Error())
	}
}

// shutdownLogFlush は、停止で中断したジョブの残りの行を送り切るのを待つ上限。compose の stop_grace_period（30 秒）の中に、
// 実行中の docker を止める時間（WaitDelay 20 秒。追う docker compose logs は 3 秒で、同時に止まる）、これ、release、
// HTTP と OpenTelemetry の停止（5 秒）が収まるよう、ふだんの 5 秒より短くする。
const shutdownLogFlush = 2 * time.Second

func seconds(d time.Duration) string { return fmt.Sprintf("%.1f 秒", d.Seconds()) }

// logStage は段階の始まりを記録し、終わり（かかった時間と結果）を記録する関数を返す。ctx には段階の名前を載せる
// （docker compose の出力やコンテナのログの行の stage になる）。記録係が無ければ何もしない。
func logStage(ctx context.Context, name string) (context.Context, func(error)) {
	rec := joblog.From(ctx)
	if rec == nil {
		return ctx, func(error) {}
	}
	ctx = joblog.WithStage(ctx, name)
	rec.Step(name, joblog.LevelInfo, "stage "+name+" を始める")
	started := time.Now()
	return ctx, func(err error) {
		took := seconds(time.Since(started))
		var rb rolledBackError
		if err == nil || errors.As(err, &rb) {
			// rolledBackError は、巻き戻し（rollback）ができたこと（元の失敗はジョブの終わりに残す）
			rec.Step(name, joblog.LevelInfo, fmt.Sprintf("stage %s が終わった（%s）", name, took))
			return
		}
		// エラー文の全体はジョブの終わりに残すので、ここでは 1 行目だけ（docker の出力を含みうるので、利用者の値も伏せる）
		first, _, _ := strings.Cut(err.Error(), "\n")
		rec.StepDetail(name, joblog.LevelError, fmt.Sprintf("stage %s が失敗した（%s）: ", name, took), first)
	}
}

// composeOutput は、この ctx で実行する docker compose の出力（標準出力と標準エラー）を、1 行ずつ記録するようにする。
// 秘密を出力するコマンド（exec など）には使わない。
func composeOutput(ctx context.Context) context.Context {
	rec := joblog.From(ctx)
	if rec == nil {
		return ctx
	}
	stage := joblog.StageOf(ctx)
	return dockercli.WithOutput(ctx, func(_, line string) { rec.Compose(stage, line) })
}

// clockSkew は、コンテナの時刻（docker）と provisioner の時刻の差として許す幅。
const clockSkew = 2 * time.Second

// recentServices は、since 以降に作ったか起動した（Created か StartedAt が since 以降の）コンテナのサービス名を返す
// （このジョブで起動し直したもの。since が零ならすべて）。作り直されず、起動し直してもいないコンテナは含めない。
func recentServices(states []dockercli.ServiceState, inspected []dockercli.ContainerState, since time.Time) []string {
	threshold := since.Add(-clockSkew)
	var out []string
	for _, s := range states {
		ok := since.IsZero()
		if ci, found := containerOf(s, inspected); found && (!ci.Created.Before(threshold) || !ci.StartedAt.Before(threshold)) {
			ok = true
		}
		if ok && s.Service != "" && !slices.Contains(out, s.Service) {
			out = append(out, s.Service)
		}
	}
	sort.Strings(out)
	return out
}

// containerOf は compose ps の行に当たる inspect の結果を返す（ID が同じもの。無ければ、短い形の ID で前方が一致するもの）。
func containerOf(s dockercli.ServiceState, inspected []dockercli.ContainerState) (dockercli.ContainerState, bool) {
	if s.ID == "" {
		return dockercli.ContainerState{}, false
	}
	for _, ci := range inspected {
		if ci.ID == s.ID {
			return ci, true
		}
	}
	for _, ci := range inspected {
		if strings.HasPrefix(ci.ID, s.ID) {
			return ci, true
		}
	}
	return dockercli.ContainerState{}, false
}

// startedSince は、service のコンテナが since 以降に作られたか起動したかを確かめる（since が零なら真。調べられなければ偽）。
func startedSince(ctx context.Context, c dockercli.Compose, service string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	states, err := c.PS(ctx)
	if err != nil {
		return false
	}
	inspected, err := dockercli.InspectContainers(ctx, c.R, containerIDs(states)...)
	if err != nil {
		return false
	}
	return slices.Contains(recentServices(states, inspected, since), service)
}

// logFollower は、wait_healthy の間、このジョブで作ったか起動し直したコンテナ（recentServices）のログを、サービスごとに
// docker compose logs --follow --since で追って記録する。作り直されず、起動し直してもいないコンテナの普段のログ
// （接続ログやアクセスログ。利用者の端末名やアドレスが入る）は記録しない。nil でもメソッドを呼べる（何もしない）。
type logFollower struct {
	rec     *joblog.Recorder
	c       dockercli.Compose
	stage   string
	since   time.Time
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	running map[string]bool
}

// startLogFollower は追う係を作る（まだ何も追わない。update で追い始める）。必ず stop を呼ぶ（defer）。
func startLogFollower(ctx context.Context, c dockercli.Compose, since time.Time) *logFollower {
	rec := joblog.From(ctx)
	if rec == nil {
		return nil
	}
	// 追う呼び出しには span を作らない（止めるときは必ず取り消しで終わるため）。ジョブの ctx が終われば、追う docker も同時に止まる
	fctx, cancel := context.WithCancel(telemetry.Untraced(ctx))
	return &logFollower{rec: rec, c: c, stage: joblog.StageOf(ctx), since: since, ctx: fctx, cancel: cancel, running: map[string]bool{}}
}

// update は compose ps と docker inspect の結果から、新しく対象になったサービスを追い始める
// （up のあとで起動し直したコンテナも、次の確認で拾う）。
func (f *logFollower) update(states []dockercli.ServiceState, inspected []dockercli.ContainerState) {
	if f == nil || f.ctx.Err() != nil {
		return
	}
	for _, svc := range recentServices(states, inspected, f.since) {
		if f.running[svc] {
			continue
		}
		f.running[svc] = true
		f.wg.Add(1)
		go f.follow(svc)
	}
}

// stop は追うのをやめ、docker のプロセスがすべて終わるまで待つ。
func (f *logFollower) stop() {
	if f == nil {
		return
	}
	f.cancel()
	f.wg.Wait()
}

func (f *logFollower) follow(service string) {
	defer f.wg.Done()
	var d logDedup
	since := f.since
	wait := time.Second
	for {
		// このサービスだけを追う ctx。コンテナのログが上限に達したら取り消して、追うのをやめる（末尾の別枠は残る）
		sctx, stop := context.WithCancel(f.ctx)
		capped := false
		_ = f.c.FollowLogs(sctx, since, []string{service}, func(svc string, ts time.Time, line string) {
			// FollowLogs は一列に呼ぶので、d（logDedup）にロックは要らない
			if svc == "" {
				svc = service
			}
			if !capped && !d.seen(ts, line) && !f.rec.ContainerAt(f.stage, svc, ts, line) {
				capped = true
				stop()
			}
		})
		stop()
		if capped || f.ctx.Err() != nil {
			return
		}
		// compose が先に終わったら、少し待って追い直す。最後に記録した行の時刻から読み、重なった行は logDedup が除く
		if !d.last.IsZero() {
			since = d.last
		}
		select {
		case <-f.ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, 10*time.Second)
	}
}

// dedupWindow より前の時刻の行は、すでに記録したものとみなす（出し直された古い行）。
const dedupWindow = 2 * time.Second

// logDedup は、1 つのサービスのログで、すでに記録した行（docker の時刻と本文が同じもの、最後の行より dedupWindow 以上
// 前のもの）を除く。docker compose logs --follow は、コンテナが再起動したときに付け直して前の行を出し直すことがあり、
// 追い直したときも行が重なるため。時刻が読めない行は除かない。
//
// 前提：1 つのサービスのコンテナは 1 つ（テナントの compose はレプリカを使わない）。レプリカがあると、別のコンテナの
// 少し前の時刻の行を「出し直された古い行」とみなして落とすことがある。同時には使わない（ロックしない。呼び出し側が一列にする）。
type logDedup struct {
	last   time.Time
	recent map[string]time.Time
}

func (d *logDedup) seen(ts time.Time, line string) bool {
	if ts.IsZero() {
		return false
	}
	if !d.last.IsZero() && ts.Before(d.last.Add(-dedupWindow)) {
		return true
	}
	key := ts.UTC().Format(time.RFC3339Nano) + "\x00" + line
	if _, ok := d.recent[key]; ok {
		return true
	}
	if d.recent == nil {
		d.recent = map[string]time.Time{}
	}
	d.recent[key] = ts
	if ts.After(d.last) {
		d.last = ts
	}
	if len(d.recent) > 1000 {
		for k, t := range d.recent {
			if t.Before(d.last.Add(-dedupWindow)) {
				delete(d.recent, k)
			}
		}
	}
	return false
}

// tailLine は、失敗したときのログの末尾の 1 行。
type tailLine struct {
	service string
	ts      time.Time // docker の時刻（--timestamps。読めなければ零）
	text    string    // 時刻を除いた本文
}

// splitTailLogs は、docker compose logs --timestamps の末尾を、エラー文に付ける形（時刻を除く。prefixed なら行の先頭の
// 「サービス名 | 」は残す）と、ジョブのログに記録する行（サービス名、docker の時刻、本文）に分ける。prefixed なら行の先頭の
// サービス名を読み、読めなければ service にする。
func splitTailLogs(raw, project, service string, prefixed bool) (display string, lines []tailLine) {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		svc, prefix, text := service, "", line
		if prefixed {
			if s, rest := dockercli.SplitLogPrefix(line, project); s != "" {
				svc, prefix, text = s, line[:len(line)-len(rest)], rest
			}
		}
		ts, text := dockercli.SplitLogTimestamp(text)
		out = append(out, prefix+text)
		lines = append(lines, tailLine{service: svc, ts: ts, text: text})
	}
	return strings.Join(out, "\n"), lines
}

// recordAttachedLogs は、エラー文に付けるログの末尾を、コンテナのログの行（stream=container、ts は docker の時刻）として
// 記録する。コンテナのログとは別枠（ContainerTailAt）で数えるので、上限に達していても残る。追ってすでに記録した行（同じ
// サービス、docker の時刻、本文）は記録し直さない。すべて記録できたときだけ、エラー文の行から除くよう控える（記録できな
// かった行は、エラー文の行として残す）。
func recordAttachedLogs(ctx context.Context, service string, lines []tailLine, block string) {
	rec := joblog.From(ctx)
	if rec == nil {
		return
	}
	stage := joblog.StageOf(ctx)
	rec.Step(stage, joblog.LevelWarn, service+" のログの末尾（エラー文に付けたもの）")
	all := true
	for _, l := range lines {
		if !rec.ContainerTailAt(stage, l.service, l.ts, l.text) {
			all = false
		}
	}
	if all {
		rec.Attached(block)
	}
}
