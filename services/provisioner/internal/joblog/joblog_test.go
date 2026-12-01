package joblog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSink は送り先の偽物。err を返している間は受け取らない。
type fakeSink struct {
	mu      sync.Mutex
	batches [][]Line
	err     error
	block   bool // true なら ctx が終わるまで戻らない
	calls   int
}

func (s *fakeSink) send(ctx context.Context, lines []Line) error {
	s.mu.Lock()
	s.calls++
	err, block := s.err, s.block
	s.mu.Unlock()
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.batches = append(s.batches, append([]Line(nil), lines...))
	s.mu.Unlock()
	return nil
}

func (s *fakeSink) setErr(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
}

func (s *fakeSink) lines() []Line {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Line
	for _, b := range s.batches {
		out = append(out, b...)
	}
	return out
}

func (s *fakeSink) messages() []string {
	var out []string
	for _, l := range s.lines() {
		out = append(out, l.Message)
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRecorderBatchesByCount(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, BatchLines: 3})
	defer r.Close()
	r.Step("image", LevelInfo, "a")
	r.Step("image", LevelInfo, "b")
	time.Sleep(20 * time.Millisecond)
	if n := len(s.lines()); n != 0 {
		t.Fatalf("sent %d lines before the batch was full", n)
	}
	r.Compose("up", "c")
	waitFor(t, "a batch of 3", func() bool { return len(s.lines()) == 3 })
	got := s.lines()
	if got[2].Stream != StreamStep || got[2].Source != SourceCompose || got[2].Stage != "up" || got[0].Source != "" {
		t.Errorf("lines = %+v", got)
	}
}

func TestRecorderBatchesByInterval(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: 20 * time.Millisecond})
	defer r.Close()
	r.Container("wait_healthy", "netbox", "hello\nworld\n\n")
	waitFor(t, "the interval flush", func() bool { return len(s.lines()) == 2 })
	if l := s.lines()[1]; l.Stream != StreamContainer || l.Source != "netbox" || l.Message != "world" || l.Level != LevelInfo {
		t.Errorf("line = %+v", l)
	}
}

// 送れない間もジョブは止まらず、1000 行を超えたら古いものから捨て、送れたときに捨てた数を 1 行で知らせる。
func TestRecorderOverflowAndRecovery(t *testing.T) {
	s := &fakeSink{err: errors.New("tenant is down")}
	var mu sync.Mutex
	var reported []error
	r := New(context.Background(), s.send, Options{Interval: 10 * time.Millisecond, MaxBuffered: 10,
		OnSendError: func(err error) { mu.Lock(); reported = append(reported, err); mu.Unlock() }})
	defer r.Close()
	start := time.Now()
	for i := range 25 {
		r.Step(JobStage, LevelInfo, fmt.Sprintf("line %d", i))
	}
	if time.Since(start) > time.Second {
		t.Fatal("Step blocked while the tenant was down")
	}
	waitFor(t, "a few failed sends", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.calls >= 3 })
	s.setErr(nil)
	waitFor(t, "recovery", func() bool { return len(s.lines()) == 11 })
	msgs := s.messages()
	if msgs[0] != "送れなかったため、15 行を捨てた" || msgs[1] != "line 15" || msgs[10] != "line 24" {
		t.Errorf("messages = %q", msgs)
	}
	mu.Lock()
	if len(reported) != 1 {
		t.Errorf("OnSendError should be called once per failure streak, got %d", len(reported))
	}
	mu.Unlock()
}

// Close は残りを送り切る。送り先が応答しなくても CloseTimeout で戻る。
func TestRecorderCloseFlushes(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	r.Step(JobStage, LevelInfo, "last words")
	r.Close()
	if got := s.messages(); len(got) != 1 || got[0] != "last words" {
		t.Errorf("messages = %q", got)
	}
	r.Step(JobStage, LevelInfo, "after close")
	r.Close() // 2 度目も戻る
	if len(s.lines()) != 1 {
		t.Error("lines after Close must not be sent")
	}

	b := &fakeSink{block: true}
	r = New(context.Background(), b.send, Options{Interval: time.Hour, CloseTimeout: 100 * time.Millisecond})
	r.Step(JobStage, LevelInfo, "never sent")
	start := time.Now()
	r.Close()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Close took %v", took)
	}
}

// 終わる前に送れなかったら、上限の時間まで送り直す。
func TestRecorderCloseRetries(t *testing.T) {
	s := &fakeSink{err: errors.New("temporarily down")}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, CloseTimeout: 3 * time.Second})
	r.Step(JobStage, LevelInfo, "retry me")
	go func() { time.Sleep(300 * time.Millisecond); s.setErr(nil) }()
	r.Close()
	if got := s.messages(); len(got) != 1 || got[0] != "retry me" {
		t.Errorf("messages = %q", got)
	}
}

// ErrStop（409 など）を受けたら、以後は送らない。
func TestRecorderStop(t *testing.T) {
	s := &fakeSink{err: fmt.Errorf("%w: 409", ErrStop)}
	r := New(context.Background(), s.send, Options{Interval: 10 * time.Millisecond})
	r.Step(JobStage, LevelInfo, "a")
	waitFor(t, "the first send", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.calls == 1 })
	r.Step(JobStage, LevelInfo, "b")
	time.Sleep(50 * time.Millisecond)
	r.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls != 1 {
		t.Errorf("sent %d times after ErrStop", s.calls)
	}
}

// ErrRejected（413 など）を受けたまとまりは捨てて、次を送る。
func TestRecorderRejectedBatchIsDropped(t *testing.T) {
	s := &fakeSink{err: fmt.Errorf("%w: 413", ErrRejected)}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	r.Step(JobStage, LevelInfo, "too big")
	if !r.flush(false) {
		t.Fatal("flush after a rejected batch should finish")
	}
	s.setErr(nil)
	r.Step(JobStage, LevelInfo, "next")
	r.Close()
	if got := s.messages(); len(got) != 2 || got[0] != "送れなかったため、1 行を捨てた" || got[1] != "next" {
		t.Errorf("messages = %q", got)
	}
}

func TestRecorderContainerQuota(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, MaxContainerLines: 3})
	for i := range 6 {
		r.Container("wait_healthy", "netbox", fmt.Sprintf("c%d", i))
	}
	r.Step("wait_healthy", LevelInfo, "step still recorded")
	r.Close()
	got := s.messages()
	want := []string{"c0", "c1", "c2", "コンテナのログが上限（3 行）に達したので、以降は記録しない", "step still recorded"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("messages = %q", got)
	}
}

// 送るまとまりは 200 行まで。
func TestRecorderPostLimit(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, BatchLines: 1000, MaxStepLines: 1000})
	for i := range 450 {
		r.Step(JobStage, LevelInfo, fmt.Sprintf("line %d", i))
	}
	r.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.batches) != 3 || len(s.batches[0]) != 200 || len(s.batches[2]) != 50 {
		t.Errorf("batches: %d", len(s.batches))
	}
}

// 伏せた行だけを送る。ためたあとに登録した値も、送る前に伏せる。
func TestRecorderRedactsBeforeSending(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	r.AddSecrets("first-secret")
	r.Step(JobStage, LevelInfo, "a first-secret b")
	r.Container("up", "netbox", "learned-later appears")
	r.AddSecrets("learned-later")
	r.Close()
	for _, m := range s.messages() {
		if strings.Contains(m, "first-secret") || strings.Contains(m, "learned-later") {
			t.Errorf("secret leaked: %q", m)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) != 0 {
		t.Error("lines must not stay after Close")
	}
}

// Failure は、エラー文に付けたログのかたまりを取り除いて 1 行ずつ記録する。
func TestRecorderFailure(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	block := "\n--- netbox logs ---\nnetbox-1  | boom"
	r.Attached(block)
	r.Failure(JobStage, "compose up: exit 1"+block+"\nrollback also failed")
	r.Close()
	got := s.lines()
	if len(got) != 2 || got[0].Message != "compose up: exit 1" || got[1].Message != "rollback also failed" || got[0].Level != LevelError {
		t.Errorf("lines = %+v", got)
	}
}

func TestContextHelpers(t *testing.T) {
	ctx := context.Background()
	// 記録係が無くても呼べる
	Info(ctx, "nothing")
	var nilRec *Recorder
	nilRec.Step("x", LevelInfo, "y")
	nilRec.Close()
	if StageOf(ctx) != JobStage {
		t.Errorf("default stage = %q", StageOf(ctx))
	}
	s := &fakeSink{}
	r := New(ctx, s.send, Options{Interval: time.Hour})
	ctx = WithStage(WithRecorder(ctx, r), "a-very-long-stage-name-that-exceeds-32-bytes")
	Warn(ctx, "w")
	Error(ctx, "e")
	r.Close()
	got := s.lines()
	if len(got) != 2 || got[0].Level != LevelWarn || got[1].Level != LevelError || len(got[0].Stage) != 32 || got[0].TS.IsZero() {
		t.Errorf("lines = %+v", got)
	}
}

// 失敗したときのログの末尾は、container の上限とは別枠で残る。別枠を超えたら false を返す。
func TestRecorderTailOutsideQuota(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, MaxContainerLines: 2, MaxTailLines: 3})
	for i := range 4 {
		r.Container("wait_healthy", "netbox", fmt.Sprintf("c%d", i))
	}
	if !r.ContainerTail("up", "netbox", "t0\nt1") {
		t.Error("tail within the quota should be recorded")
	}
	if r.ContainerTail("up", "netbox", "t2\nt3") {
		t.Error("tail beyond the quota should report false")
	}
	r.Close()
	got := strings.Join(s.messages(), "|")
	if got != "c0|c1|コンテナのログが上限（2 行）に達したので、以降は記録しない|t0|t1|t2" {
		t.Errorf("messages = %s", got)
	}
}

// 利用者の値は、container と compose の行、エラー文（StepDetail、Failure）にだけ掛け、provisioner 自身の文には掛けない。
func TestRecorderUserSecretsOnlyExternal(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	r.AddUserSecrets("wait_healthy", "tiny")
	r.Step("wait_healthy", LevelInfo, "stage wait_healthy を始める")
	r.StepDetail("wait_healthy", LevelError, "stage wait_healthy が失敗した: ", "boom wait_healthy")
	r.Compose("up", "compose wait_healthy")
	r.Container("up", "headscale", "container wait_healthy tiny")
	r.Failure(JobStage, "error wait_healthy\nsecond line")
	r.Close()
	want := []string{"stage wait_healthy を始める", "stage wait_healthy が失敗した: boom ***", "compose ***",
		"container *** tiny", "error ***", "second line"}
	if got := s.messages(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("messages = %q", got)
	}
}

// 行は \n だけで分け、\r は空白にする。container の行の source は空にしない。ログの時刻を ts に使う。
func TestRecorderLinesAndTimestamps(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	ts := time.Date(2026, 12, 1, 1, 2, 3, 456789000, time.UTC)
	r.ContainerAt("wait_healthy", "", ts, "progress 1\rprogress 2\nnext")
	r.Compose("up", "a\rb")
	r.Close()
	got := s.lines()
	if len(got) != 3 || got[0].Message != "progress 1 progress 2" || got[0].Source != "unknown" || !got[0].TS.Equal(ts.Truncate(time.Millisecond)) ||
		got[1].Message != "next" || got[2].Message != "a b" || got[2].TS.Equal(ts) {
		t.Errorf("lines = %+v", got)
	}
}

func TestRecorderCloseWithin(t *testing.T) {
	b := &fakeSink{block: true}
	r := New(context.Background(), b.send, Options{Interval: time.Hour, CloseTimeout: time.Minute})
	r.Step(JobStage, LevelInfo, "never sent")
	start := time.Now()
	r.CloseWithin(100 * time.Millisecond)
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("CloseWithin took %v", took)
	}
}

// 413（ErrTooLarge）を受けたら、半分に分けて送り直す（行は捨てない）。
func TestRecorderTooLargeIsSplit(t *testing.T) {
	var mu sync.Mutex
	var got []string
	sizes := []int{}
	send := func(ctx context.Context, lines []Line) error {
		mu.Lock()
		defer mu.Unlock()
		sizes = append(sizes, len(lines))
		if len(lines) > 3 {
			return fmt.Errorf("%w: 413", ErrTooLarge)
		}
		for _, l := range lines {
			got = append(got, l.Message)
		}
		return nil
	}
	r := New(context.Background(), send, Options{Interval: time.Hour, BatchLines: 1000})
	for i := range 10 {
		r.Step(JobStage, LevelInfo, fmt.Sprintf("l%d", i))
	}
	r.Close()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, ",") != "l0,l1,l2,l3,l4,l5,l6,l7,l8,l9" {
		t.Errorf("got %v (batch sizes %v)", got, sizes)
	}
}

// 大きさは < > & をエスケープしない JSON で数える（送る側と同じ）。
func TestLineSizeWithoutHTMLEscape(t *testing.T) {
	l := Line{Message: strings.Repeat("<&>", 600)}
	if n := lineSize(l); n > 1900+200 {
		t.Errorf("lineSize = %d", n)
	}
	b, _ := EncodeJSON(map[string]string{"m": "<a href=\"x\">&</a>"})
	if string(b) != `{"m":"<a href=\"x\">&</a>"}` {
		t.Errorf("EncodeJSON = %s", b)
	}
}

// 行の種類ごとの上限の合計は、tenant の上限（1 回の試行 5000 行）に収まる。どの種類があふれても、最後のジョブの終わりの行と
// エラー文の行は送れる。
func TestRecorderQuotasFitAttemptLimit(t *testing.T) {
	sum := DefaultMaxContainerLines + DefaultMaxTailLines + DefaultMaxComposeLines + DefaultMaxStepLines + DefaultMaxFinalLines + DefaultMaxNoticeLines
	if sum > MaxLinesPerAttempt {
		t.Fatalf("quotas sum to %d", sum)
	}
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour, MaxBuffered: 100000})
	for i := range 6000 {
		r.Container("wait_healthy", "netbox", fmt.Sprintf("c%d", i))
	}
	for i := range 300 {
		r.ContainerTail("up", "netbox", fmt.Sprintf("t%d", i))
	}
	for i := range 700 {
		r.Compose("up", fmt.Sprintf("compose %d", i))
	}
	for i := range 400 {
		r.Step("up", LevelInfo, fmt.Sprintf("step %d", i))
	}
	r.Final(JobStage, LevelError, "ジョブが失敗した（1.0 秒）")
	var errText []string
	for i := range 300 {
		errText = append(errText, fmt.Sprintf("error line %d", i))
	}
	r.Failure(JobStage, strings.Join(errText, "\n"))
	r.Close()
	got := s.lines()
	if len(got) > MaxLinesPerAttempt {
		t.Errorf("sent %d lines", len(got))
	}
	msgs := s.messages()
	tail := msgs[len(msgs)-100:]
	if tail[0] != "ジョブが失敗した（1.0 秒）" || tail[1] != "error line 0" || tail[98] != "error line 97" || tail[99] != "エラー文が長いので、残りの 202 行を省いた" {
		t.Errorf("last lines: %q ... %q", tail[:2], tail[98:])
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{"コンテナのログが上限（4000 行）に達したので、以降は記録しない",
		"docker compose の出力が上限（500 行）に達したので、以降は記録しない",
		"段階の行が上限（180 行）に達したので、以降はジョブの終わりの行だけを記録する"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing notice %q", want)
		}
	}
	if !strings.Contains(joined, "t199") || strings.Contains(joined, "t200") {
		t.Error("tail quota")
	}
}

// 413 で半分にしていき、「捨てた行」の知らせを付けたまとまりが弾かれたら、知らせを捨てて先へ進む（同じまとまりを送り続けない）。
func TestRecorderTooLargeNotice(t *testing.T) {
	var mu sync.Mutex
	var got []string
	calls := 0
	failing := true
	send := func(ctx context.Context, lines []Line) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if failing {
			return errors.New("down")
		}
		for _, l := range lines {
			if strings.HasPrefix(l.Message, "送れなかったため") {
				return fmt.Errorf("%w: 413", ErrTooLarge)
			}
		}
		for _, l := range lines {
			got = append(got, l.Message)
		}
		return nil
	}
	r := New(context.Background(), send, Options{Interval: time.Hour, MaxBuffered: 2})
	for i := range 5 {
		r.Step(JobStage, LevelInfo, fmt.Sprintf("l%d", i))
	}
	r.flush(false) // 送れない（3 行捨てた）
	mu.Lock()
	failing = false
	mu.Unlock()
	r.Close()
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(got, ",") != "l3,l4" || calls > 10 {
		t.Errorf("got %v after %d calls", got, calls)
	}
}

// 末尾の行は docker の時刻で記録し、追って記録済みの行や、末尾として記録済みの行（同じサービス、時刻、本文）は記録し直さない。
func TestRecorderTailUsesDockerTimeAndSkipsRecorded(t *testing.T) {
	s := &fakeSink{}
	r := New(context.Background(), s.send, Options{Interval: time.Hour})
	t1 := time.Date(2026, 12, 1, 0, 0, 1, 100_000_000, time.UTC)
	t2 := t1.Add(time.Millisecond)
	r.ContainerAt("wait_healthy", "headscale", t1, "Error: boom")
	if !r.ContainerTailAt("up", "headscale", t1, "Error: boom") { // 追って記録済み
		t.Error("an already recorded line counts as recorded")
	}
	r.ContainerTailAt("up", "headscale", t2, "Error: boom")    // 時刻が違えば別の行
	r.ContainerTailAt("up", "headscale", t2, "Error: boom")    // 末尾として記録済み
	r.ContainerTailAt("up", "other", t2, "Error: boom")        // サービスが違えば別の行
	r.ContainerTailAt("up", "headscale", time.Time{}, "no ts") // 時刻が無ければ受け取った時刻
	r.ContainerTailAt("up", "headscale", time.Time{}, "no ts") // 時刻が無い行は重なりを判定しない
	r.Close()
	got := s.lines()
	if len(got) != 5 {
		t.Fatalf("lines = %+v", got)
	}
	if !got[0].TS.Equal(t1) || got[0].Stage != "wait_healthy" || !got[1].TS.Equal(t2) || got[1].Stage != "up" || got[2].Source != "other" ||
		got[3].Message != "no ts" || time.Since(got[3].TS) > time.Minute || got[4].Message != "no ts" {
		t.Errorf("lines = %+v", got)
	}
}
