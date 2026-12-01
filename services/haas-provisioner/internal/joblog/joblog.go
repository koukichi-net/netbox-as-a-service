// Package joblog は、構築ジョブの進み（段階の始まりと終わり、docker compose の出力、テナントのコンテナのログ）を
// ジョブごとに記録し、まとめて tenant（haas-tenant）の POST /v1/jobs/{id}/logs に送る（docs/job-log-design.md 4 章）。
// 秘密は、ためる前と送る前に伏せる（redact.go）。
//
// provisioner と haas-provisioner に同じ中身で置く（ほかのモジュールを import しない決まりのため）。
// 片方を直したら、もう片方にも同じ変更を入れる。このパッケージはモジュールの中のほかのパッケージを import しない。
//
// 記録する行は slog にも OpenTelemetry にも出さない（送り先は tenant だけ）。
package joblog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// 行の stream、level、source の値（docs/job-log-design.md 2 章）
const (
	StreamStep      = "step"
	StreamContainer = "container"

	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"

	SourceCompose = "compose"

	// JobStage は段階の外の行（ジョブの始まりと終わりなど）の stage。
	JobStage = "job"
)

// 1 行と、stage・source の長さの上限（tenant の表の列に合わせる）
const (
	MaxLineBytes = 2000
	maxStageLen  = 32
	maxSourceLen = 64
)

// 既定の値（Options で 0 のときに使う）
const (
	DefaultInterval     = 2 * time.Second
	DefaultBatchLines   = 50
	DefaultMaxBuffered  = 1000
	DefaultCloseTimeout = 5 * time.Second

	// 行の種類ごとの上限（1 回の試行あたり）。tenant は 1 回の試行で MaxLinesPerAttempt 行を超えた行を捨てるので、合計が
	// それに収まるようにする（最後の「ジョブが失敗した／終わった」の行とエラー文の行を、必ず送れるようにするため）。
	// 4000 + 200 + 500 + 180 + 100 + 20 = 5000
	DefaultMaxContainerLines = 4000 // コンテナのログ
	DefaultMaxTailLines      = 200  // 失敗したときのログの末尾（コンテナのログとは別枠）
	DefaultMaxComposeLines   = 500  // docker compose の出力
	DefaultMaxStepLines      = 180  // 段階の行（provisioner 自身の記録）
	DefaultMaxFinalLines     = 100  // ジョブの終わりの行とエラー文の行（Final、Failure）
	DefaultMaxNoticeLines    = 20   // 上限に達したこと、送れずに捨てたことの知らせ
	MaxLinesPerAttempt       = 5000 // tenant の上限（docs/job-log-design.md 1 章）

	sendTimeout  = 10 * time.Second
	retryWait    = 250 * time.Millisecond // 終わる前に送り切るとき、送れなかったら待つ時間
	maxPostLines = 200                    // 1 回に送る行の上限（tenant は 200 行を超えると 413）
	maxPostBytes = 200 << 10              // 1 回に送る行の JSON の合計（tenant の上限 256KiB に、外側のぶんの余裕を残す）。数え方は lineSize
)

var (
	// ErrStop は、送り先がこのジョブの行を受け付けないこと（409：ジョブがほかに渡った、終わっている。404：ジョブが無い）。
	// SendFunc がこれを包んだエラーを返したら、以後は送らず、ためた行も捨てる。
	ErrStop = errors.New("job log: not accepted any more")
	// ErrTooLarge は、送ったまとまりが大きすぎること（413）。半分に分けて送り直す（行は捨てない）。
	ErrTooLarge = errors.New("job log: batch too large")
	// ErrRejected は、送ったまとまりを受け付けないこと（413 以外の 4xx）。そのまとまりを捨てて、次を送る。
	ErrRejected = errors.New("job log: batch rejected")
)

// Line は送る 1 行（POST /v1/jobs/{id}/logs の lines の要素）。
type Line struct {
	TS      time.Time `json:"ts"`
	Stage   string    `json:"stage"`
	Stream  string    `json:"stream"`
	Source  string    `json:"source"`
	Level   string    `json:"level"`
	Message string    `json:"message"`

	external bool // 外から来た行（コンテナと docker compose の出力）。利用者の値も伏せる
}

// SendFunc は行をまとめて送る。ctx には span を作らない印（telemetry.Untraced）を呼び出し側で付けておく。
type SendFunc func(ctx context.Context, lines []Line) error

// Options の上限は、0 なら既定の値を使う。
type Options struct {
	Interval          time.Duration // まとめて送る間隔
	BatchLines        int           // これだけたまったら、間隔を待たずに送る
	MaxBuffered       int           // ためておく行の上限（あふれたら古いものから捨てる）
	MaxContainerLines int           // コンテナのログの上限
	MaxTailLines      int           // 失敗したときのログの末尾の上限（MaxContainerLines とは別に数える）
	MaxComposeLines   int           // docker compose の出力の上限
	MaxStepLines      int           // 段階の行の上限
	MaxFinalLines     int           // ジョブの終わりの行とエラー文の行の上限
	MaxNoticeLines    int           // 知らせの行の上限
	CloseTimeout      time.Duration // Close で残りを送り切るのを待つ上限
	// OnSendError は送れなかったときに呼ぶ（slog に出すため）。続けて失敗している間は、最初の 1 回だけ呼ぶ。
	// 行の中身は渡さない。
	OnSendError func(err error)
}

// quota は行の種類ごとの上限。
type quota struct {
	used, max int
	capped    bool
}

// take は 1 行ぶんを取る。取れなければ ok は偽で、first は初めて上限を超えたときだけ真。
func (q *quota) take() (ok, first bool) {
	if q.used < q.max {
		q.used++
		return true, false
	}
	first = !q.capped
	q.capped = true
	return false, first
}

// Recorder はジョブ 1 件（1 回の試行）の記録係。行をためて、別のゴルーチンでまとめて送る。送れなくてもジョブは止めない。
// メソッドは nil でも呼べる（何もしない）。
type Recorder struct {
	send SendFunc
	opt  Options
	red  *Redactor

	mu        sync.Mutex
	buf       []Line
	base      uint64 // buf の先頭より前に、取り除いた行の数（送ったものと捨てたもの）
	dropped   int    // あふれて捨てた行の数（次に送れたときに知らせる）
	container quota
	tail      quota
	compose   quota
	step      quota
	final     quota
	notice    quota
	attached  []string // エラー文に付けたログ（Failure で取り除く。行としては ContainerTail で記録済み）
	// seen は、docker の時刻付きで記録したコンテナの行の鍵（サービス、時刻、本文のハッシュ。伏せる前の本文は持たない）。
	// 末尾の行が、追って記録済みの行と重なったら記録し直さない
	seen    map[[sha256.Size]byte]struct{}
	closed  bool
	stopped bool // ErrStop を受けた
	failing bool

	kick      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func orDefault[T int | time.Duration](v, def T) T {
	if v <= 0 {
		return def
	}
	return v
}

// New は記録係を作り、送るゴルーチンを始める。ctx は送る呼び出しに使う（ジョブの ctx が終わっても送り切れるよう、
// 取り消されない ctx を渡す）。終わったら必ず Close を呼ぶ。
func New(ctx context.Context, send SendFunc, opt Options) *Recorder {
	opt.Interval = orDefault(opt.Interval, DefaultInterval)
	opt.BatchLines = orDefault(opt.BatchLines, DefaultBatchLines)
	opt.MaxBuffered = orDefault(opt.MaxBuffered, DefaultMaxBuffered)
	opt.MaxContainerLines = orDefault(opt.MaxContainerLines, DefaultMaxContainerLines)
	opt.MaxTailLines = orDefault(opt.MaxTailLines, DefaultMaxTailLines)
	opt.MaxComposeLines = orDefault(opt.MaxComposeLines, DefaultMaxComposeLines)
	opt.MaxStepLines = orDefault(opt.MaxStepLines, DefaultMaxStepLines)
	opt.MaxFinalLines = orDefault(opt.MaxFinalLines, DefaultMaxFinalLines)
	opt.MaxNoticeLines = orDefault(opt.MaxNoticeLines, DefaultMaxNoticeLines)
	opt.CloseTimeout = orDefault(opt.CloseTimeout, DefaultCloseTimeout)
	r := &Recorder{
		send:      send,
		opt:       opt,
		red:       NewRedactor(),
		container: quota{max: opt.MaxContainerLines},
		tail:      quota{max: opt.MaxTailLines},
		compose:   quota{max: opt.MaxComposeLines},
		step:      quota{max: opt.MaxStepLines},
		final:     quota{max: opt.MaxFinalLines},
		notice:    quota{max: opt.MaxNoticeLines},
		kick:      make(chan struct{}, 1),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	r.ctx, r.cancel = context.WithCancel(ctx)
	go r.loop()
	return r
}

// AddSecrets は運営側の秘密を登録する（4 文字未満の値は登録しない）。すべての行に掛ける。
// すでにためてある行にも、送る前に掛ける。
func (r *Recorder) AddSecrets(values ...string) {
	if r == nil {
		return
	}
	r.red.Add(values...)
}

// AddUserSecrets は利用者が決める秘密（OIDC のクライアントシークレットなど）を登録する（8 文字未満の値は登録しない）。
// 利用者が任意の語を伏せられないよう、外から来た行（コンテナと docker compose の出力、エラー文）にだけ掛ける。
func (r *Recorder) AddUserSecrets(values ...string) {
	if r == nil {
		return
	}
	r.red.AddUser(values...)
}

// takeLine は q から 1 行ぶんを取る。初めて上限を超えたときは、capped の知らせを 1 行残す。
func (r *Recorder) takeLine(q *quota, stage, capped string) bool {
	r.mu.Lock()
	ok, first := q.take()
	r.mu.Unlock()
	if first && capped != "" {
		r.noticeLine(stage, capped)
	}
	return ok
}

// noticeLine は知らせの行（知らせの枠から取る。枠が無ければ記録しない）。
func (r *Recorder) noticeLine(stage, msg string) {
	if r.takeLine(&r.notice, stage, "") {
		r.add(Line{Stage: stage, Stream: StreamStep, Level: LevelWarn, Message: msg}, time.Time{})
	}
}

// Step は provisioner 自身の記録（stream=step、source は空）。msg が複数行なら、1 行ずつ記録する。
// 段階の行の上限（MaxStepLines）を超えたら記録せず、1 度だけ知らせる。
func (r *Recorder) Step(stage, level, msg string) {
	if r == nil {
		return
	}
	for _, line := range splitLines(msg) {
		if !r.takeLine(&r.step, stage, r.stepCapped()) {
			return
		}
		r.add(Line{Stage: stage, Stream: StreamStep, Level: level, Message: line}, time.Time{})
	}
}

func (r *Recorder) stepCapped() string {
	return fmt.Sprintf("段階の行が上限（%d 行）に達したので、以降はジョブの終わりの行だけを記録する", r.opt.MaxStepLines)
}

// StepDetail は provisioner 自身の文（header）に、外から来た文（detail。エラー文など）を続けた step の行（段階の行の枠）。
// detail にだけ利用者の値も掛ける（header は利用者の値で伏せない）。detail が複数行なら、2 行目からは detail だけの行にする。
func (r *Recorder) StepDetail(stage, level, header, detail string) {
	if r == nil {
		return
	}
	for _, msg := range r.detailLines(header, detail) {
		if !r.takeLine(&r.step, stage, r.stepCapped()) {
			return
		}
		r.add(Line{Stage: stage, Stream: StreamStep, Level: level, Message: msg}, time.Time{})
	}
}

func (r *Recorder) detailLines(header, detail string) []string {
	lines := splitLines(detail)
	if len(lines) == 0 {
		lines = []string{""}
	}
	out := make([]string, len(lines))
	for i, d := range lines {
		out[i] = r.red.RedactAll(d)
		if i == 0 {
			out[i] = header + out[i]
		}
	}
	return out
}

// Final はジョブの終わりの行（「ジョブが失敗した」「ジョブが終わった」など）。段階の行とは別の枠（MaxFinalLines）から取るので、
// 段階の行が上限に達していても残る。
func (r *Recorder) Final(stage, level, msg string) {
	if r == nil {
		return
	}
	for _, line := range splitLines(msg) {
		if !r.takeLine(&r.final, stage, "") {
			return
		}
		r.add(Line{Stage: stage, Stream: StreamStep, Level: level, Message: line}, time.Time{})
	}
}

// Compose は docker compose（docker）の出力の 1 行（stream=step、source=compose）。上限（MaxComposeLines）を超えたら
// 記録せず、1 度だけ知らせる。
func (r *Recorder) Compose(stage, line string) {
	if r == nil {
		return
	}
	for _, l := range splitLines(line) {
		if !r.takeLine(&r.compose, stage, fmt.Sprintf("docker compose の出力が上限（%d 行）に達したので、以降は記録しない", r.opt.MaxComposeLines)) {
			return
		}
		r.add(Line{Stage: stage, Stream: StreamStep, Source: SourceCompose, Level: LevelInfo, Message: l, external: true}, time.Time{})
	}
}

// Container はテナントのコンテナのログの 1 行（stream=container、source=サービス名）。ts は受け取った時刻にする。
func (r *Recorder) Container(stage, service, line string) bool {
	return r.ContainerAt(stage, service, time.Time{}, line)
}

// ContainerAt はコンテナのログの 1 行を、ログに付いていた時刻 ts（docker の --timestamps。零なら受け取った時刻）で記録する。
// 同じサービス、時刻、本文の行をすでに記録していたら、記録し直さない。上限（MaxContainerLines）を超えたら記録せず、
// 1 度だけ知らせて false を返す（呼び出し側は追うのをやめる）。
func (r *Recorder) ContainerAt(stage, service string, ts time.Time, line string) bool {
	if r == nil {
		return false
	}
	for _, l := range splitLines(line) {
		if r.recorded(service, ts, l) {
			continue
		}
		if !r.takeLine(&r.container, stage, fmt.Sprintf("コンテナのログが上限（%d 行）に達したので、以降は記録しない", r.opt.MaxContainerLines)) {
			return false
		}
		r.markRecorded(service, ts, l)
		r.add(containerLine(stage, service, l), ts)
	}
	return true
}

// ContainerTail は、失敗したときのログの末尾の 1 行を、受け取った時刻で記録する（ContainerTailAt の ts が零のもの）。
func (r *Recorder) ContainerTail(stage, service, line string) bool {
	return r.ContainerTailAt(stage, service, time.Time{}, line)
}

// ContainerTailAt は、失敗したときのログの末尾の 1 行を、docker の時刻 ts（零なら受け取った時刻）で記録する。コンテナの
// ログとは別枠（MaxTailLines）で数えるので、コンテナのログが上限に達していても、別枠が残っている限り残る。追って記録済みの
// 行や、末尾として記録済みの行（同じサービス、時刻、本文）は、記録し直さない（記録できたものとして扱う）。
// 別枠を超えて記録できなかったら false を返す。
func (r *Recorder) ContainerTailAt(stage, service string, ts time.Time, line string) bool {
	if r == nil {
		return false
	}
	ok := true
	for _, l := range splitLines(line) {
		if r.recorded(service, ts, l) {
			continue
		}
		if !r.takeLine(&r.tail, stage, "") {
			ok = false
			continue
		}
		r.markRecorded(service, ts, l)
		r.add(containerLine(stage, service, l), ts)
	}
	return ok
}

// lineKey は、docker の時刻付きのコンテナの行の鍵（ハッシュ）。時刻が零なら作らない（重なりを判定できない）。
func lineKey(service string, ts time.Time, line string) ([sha256.Size]byte, bool) {
	if ts.IsZero() {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(service + "\x00" + ts.UTC().Format(time.RFC3339Nano) + "\x00" + line)), true
}

func (r *Recorder) recorded(service string, ts time.Time, line string) bool {
	k, ok := lineKey(service, ts, line)
	if !ok {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, seen := r.seen[k]
	return seen
}

func (r *Recorder) markRecorded(service string, ts time.Time, line string) {
	k, ok := lineKey(service, ts, line)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[[sha256.Size]byte]struct{}{}
	}
	r.seen[k] = struct{}{}
}

func containerLine(stage, service, msg string) Line {
	if service == "" {
		service = "unknown" // container の行の source は空にしない（step の行と見分けるため）
	}
	return Line{Stage: stage, Stream: StreamContainer, Source: service, Level: LevelInfo, Message: msg, external: true}
}

// Attached は、エラー文に付けたログのかたまり（"\n--- <サービス> logs ---\n…"）を控える。
// その行は ContainerTail で記録しておき、Failure でエラー文から取り除く（同じ行を 2 度記録しない）。
func (r *Recorder) Attached(block string) {
	if r == nil || block == "" {
		return
	}
	r.mu.Lock()
	r.attached = append(r.attached, block)
	r.mu.Unlock()
}

// Failure はエラー文を level=error で 1 行ずつ記録する（利用者の値も伏せる）。Attached で控えたログのかたまりは取り除く。
// ジョブの終わりの行の枠（MaxFinalLines）から取り、入りきらなければ、入るところまでと、省いた行の数を残す。
func (r *Recorder) Failure(stage, text string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	blocks := slices.Clone(r.attached)
	room := r.final.max - r.final.used
	r.mu.Unlock()
	for _, b := range blocks {
		text = strings.ReplaceAll(text, b, "")
	}
	lines := r.detailLines("", text)
	omitted := 0
	if len(lines) > room && room > 0 {
		omitted = len(lines) - (room - 1)
		lines = lines[:room-1]
	}
	for _, msg := range lines {
		if !r.takeLine(&r.final, stage, "") {
			return
		}
		r.add(Line{Stage: stage, Stream: StreamStep, Level: LevelError, Message: msg}, time.Time{})
	}
	if omitted > 0 && r.takeLine(&r.final, stage, "") {
		r.add(Line{Stage: stage, Stream: StreamStep, Level: LevelError, Message: fmt.Sprintf("エラー文が長いので、残りの %d 行を省いた", omitted)}, time.Time{})
	}
}

// Close は残りの行を送り切ってから（上限 CloseTimeout）、送るゴルーチンを止める。何度呼んでもよい。
// これより後に足した行は送らない。
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	r.CloseWithin(r.opt.CloseTimeout)
}

// CloseWithin は Close と同じだが、送り切るのを待つ上限を d にする（停止するときに短くする）。
func (r *Recorder) CloseWithin(d time.Duration) {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		close(r.stop)
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-r.done:
		case <-t.C:
			r.cancel()
			<-r.done
		}
		r.cancel()
	})
}

func (r *Recorder) add(l Line, ts time.Time) {
	l.Message = r.redact(l)
	if strings.TrimSpace(l.Message) == "" {
		return
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	l.TS = ts.UTC().Truncate(time.Millisecond)
	l.Stage = cut(l.Stage, maxStageLen)
	l.Source = cut(l.Source, maxSourceLen)
	r.mu.Lock()
	if r.closed || r.stopped {
		r.mu.Unlock()
		return
	}
	r.buf = append(r.buf, l)
	if over := len(r.buf) - r.opt.MaxBuffered; over > 0 {
		r.buf = slices.Delete(r.buf, 0, over)
		r.base += uint64(over)
		r.dropped += over
	}
	n := len(r.buf)
	r.mu.Unlock()
	if n >= r.opt.BatchLines {
		select {
		case r.kick <- struct{}{}:
		default:
		}
	}
}

func (r *Recorder) loop() {
	defer close(r.done)
	t := time.NewTicker(r.opt.Interval)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			r.drain()
			return
		case <-t.C:
		case <-r.kick:
		}
		r.flush(false)
	}
}

// drain は、残りをすべて送るまで送り直す（Close が ctx を取り消したらやめる）。
func (r *Recorder) drain() {
	for !r.flush(true) {
		select {
		case <-r.ctx.Done():
			return
		case <-time.After(retryWait):
		}
	}
}

// batch は 1 回に送るまとまり。
type batch struct {
	lines    []Line
	end      uint64 // 含めた最後の行の次の通し番号
	n        int    // buf から含めた行の数（知らせの行は数えない）
	reported int    // 知らせた（知らせる枠が無ければ、知らせずに済ませた）「捨てた行」の数
	notice   bool   // 先頭に「捨てた行」の知らせがある
}

// flush はためた行をまとめて送る。送れなかったら行を残して false を返す（次の回に送り直す）。
// draining（終わる前に送り切るとき）なら、送る行が無くても「捨てた行」の知らせだけを送る（ふだんは次の行と一緒に送る）。
func (r *Recorder) flush(draining bool) bool {
	limit := maxPostLines
	for {
		if r.ctx.Err() != nil {
			return false
		}
		b := r.next(limit, draining)
		if len(b.lines) == 0 {
			if b.reported > 0 {
				r.commit(b, false) // 知らせる枠が無いので、知らせずに済ませる
			}
			return true
		}
		ctx, cancel := context.WithTimeout(r.ctx, sendTimeout)
		var err error
		if r.send != nil {
			err = r.send(ctx, b.lines)
		}
		cancel()
		switch {
		case err == nil:
			r.commit(b, false)
		case errors.Is(err, ErrStop):
			r.halt(err)
			return true
		case errors.Is(err, ErrTooLarge) && b.n > 1:
			// 半分に分けて送り直す（この回の残りも、その大きさで送る。知らせの行は数えない）
			limit = b.n / 2
		case errors.Is(err, ErrTooLarge) && b.notice:
			// 知らせの行を付けると大きすぎるときは、知らせを捨てて先へ進む（同じまとまりを送り続けない）
			r.skipNotice(b.reported)
		case errors.Is(err, ErrRejected), errors.Is(err, ErrTooLarge):
			// まとまりを捨てる。知らせの行は数えずに済ませる（知らせだけのまとまりを送り続けない）
			r.commit(b, true)
			if b.notice {
				r.skipNotice(b.reported)
			}
			r.report(err)
		default:
			r.report(err)
			return false
		}
	}
}

// next は次に送るまとまり（buf から limit 行まで）を作る。noticeOnly なら、送る行が無くても知らせだけのまとまりを作る。
func (r *Recorder) next(limit int, noticeOnly bool) batch {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b batch
	if r.stopped || len(r.buf) == 0 && (r.dropped == 0 || !noticeOnly) {
		return b
	}
	size := 0
	if r.dropped > 0 {
		b.reported = r.dropped
		if r.notice.used < r.notice.max {
			notice := Line{TS: time.Now().UTC().Truncate(time.Millisecond), Stage: JobStage, Stream: StreamStep, Level: LevelWarn,
				Message: fmt.Sprintf("送れなかったため、%d 行を捨てた", b.reported)}
			b.lines = append(b.lines, notice)
			b.notice = true
			size += lineSize(notice)
		}
	}
	for _, l := range r.buf {
		// 伏せる値は後から増えるので、送る前にもう一度掛ける
		l.Message = r.redact(l)
		s := lineSize(l)
		if b.n > 0 && (b.n >= limit || size+s > maxPostBytes) {
			break
		}
		b.lines = append(b.lines, l)
		size += s
		b.n++
	}
	b.end = r.base + uint64(b.n)
	return b
}

// commit は送った（rejected なら捨てた）行を取り除く。送っている間に古いものが捨てられていても、通し番号で合わせる。
func (r *Recorder) commit(b batch, rejected bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b.end > r.base {
		k := min(int(b.end-r.base), len(r.buf))
		r.buf = slices.Delete(r.buf, 0, k)
		r.base += uint64(k)
		if rejected {
			r.dropped += k
		}
	}
	if !rejected {
		r.dropped -= b.reported
		if b.notice {
			r.notice.used++
		}
		r.failing = false
	}
}

// skipNotice は「捨てた行」の知らせを送らずに済ませる。
func (r *Recorder) skipNotice(reported int) {
	r.mu.Lock()
	r.dropped -= reported
	r.mu.Unlock()
}

// halt は、以後は送らないことにして、ためた行を捨てる。
func (r *Recorder) halt(err error) {
	r.mu.Lock()
	r.stopped = true
	r.base += uint64(len(r.buf))
	r.buf = nil
	r.mu.Unlock()
	if r.opt.OnSendError != nil {
		r.opt.OnSendError(err)
	}
}

func (r *Recorder) report(err error) {
	r.mu.Lock()
	first := !r.failing
	r.failing = true
	r.mu.Unlock()
	if first && r.opt.OnSendError != nil {
		r.opt.OnSendError(err)
	}
}

func (r *Recorder) redact(l Line) string {
	if l.external {
		return r.red.RedactAll(l.Message)
	}
	return r.red.Redact(l.Message)
}

// lineSize は 1 行を JSON にしたときのバイト数。送る側（clients.Tenant.AppendLogs）と同じく、< > & をエスケープしない
// （tenant は送られてきた JSON の大きさで上限を数える）。
func lineSize(l Line) int {
	b, _ := EncodeJSON(l)
	return len(b) + 1
}

// EncodeJSON は v を、< > & をエスケープしない JSON にする（末尾の改行は付けない）。HTML の多い行でも大きさが膨らまない。
func EncodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// splitLines は改行（\n）で分け、空の行を除く。\r は行を分けず、伏せるときに空白にする。
func splitLines(s string) []string {
	parts := strings.Split(s, "\n")
	out := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

type recorderKey struct{}
type stageKey struct{}

// WithRecorder は ctx に記録係を載せる（段階や docker の呼び出しで使う）。
func WithRecorder(ctx context.Context, r *Recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, r)
}

// From は ctx の記録係を返す（無ければ nil。nil のメソッドは何もしない）。
func From(ctx context.Context) *Recorder {
	r, _ := ctx.Value(recorderKey{}).(*Recorder)
	return r
}

// WithStage は ctx に今の段階の名前を載せる。
func WithStage(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, stageKey{}, name)
}

// StageOf は ctx の段階の名前を返す（段階の外なら JobStage）。
func StageOf(ctx context.Context) string {
	if s, ok := ctx.Value(stageKey{}).(string); ok && s != "" {
		return s
	}
	return JobStage
}

// Info、Warn、Error は ctx の記録係に、今の段階の step の行を足す。
func Info(ctx context.Context, msg string)  { From(ctx).Step(StageOf(ctx), LevelInfo, msg) }
func Warn(ctx context.Context, msg string)  { From(ctx).Step(StageOf(ctx), LevelWarn, msg) }
func Error(ctx context.Context, msg string) { From(ctx).Step(StageOf(ctx), LevelError, msg) }
