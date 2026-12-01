package dockercli

// このファイルは provisioner と haas-provisioner に同じ中身で置く（make check-shared が確かめる）。
// docker コマンドの出力を 1 行ずつ流す仕組みと、docker compose logs を追う処理（ジョブのログ。docs/job-log-design.md 4 章）。

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

// OutputFunc は docker コマンドの出力を 1 行ずつ受け取る（stream は stdout か stderr）。
// 出力を読むゴルーチンから呼ぶので、stdout と stderr の行が同時に届くことがある。
type OutputFunc func(stream, line string)

type outputKey struct{}

// WithOutput は、この ctx で実行する docker コマンドの出力を、取るのと同時に 1 行ずつ f に流すようにする
// （ExecRunner が見る。戻り値の stdout と stderr はこれまでどおり）。秘密を出力するコマンドには使わない。
func WithOutput(ctx context.Context, f OutputFunc) context.Context {
	return context.WithValue(ctx, outputKey{}, f)
}

// Output は ctx に載せた OutputFunc を返す（無ければ nil）。
func Output(ctx context.Context) OutputFunc {
	f, _ := ctx.Value(outputKey{}).(OutputFunc)
	return f
}

// maxPendingLine は、改行が来ないまま溜める長さの上限。超えたらそこまでを 1 行として流し、次の改行までの残りは捨てる
// （行を 2 つに分けると、境目にかかった秘密を伏せられないため。ジョブのログは 1 行 2000 バイトで切るので、残りは要らない）。
const maxPendingLine = 64 << 10

// lineWriter は書き込まれたバイト列を行（\n で区切る）に分けて out に流す。\r は行の中に残す（伏せるときに空白になる）。
type lineWriter struct {
	stream   string
	out      OutputFunc
	pending  []byte
	skipping bool // 長すぎる行の残りを、次の改行まで捨てている
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if !w.skipping {
				w.pending = append(w.pending, p...)
				if len(w.pending) >= maxPendingLine {
					w.pending = w.pending[:maxPendingLine]
					w.flush()
					w.skipping = true
				}
			}
			break
		}
		if !w.skipping {
			w.pending = append(w.pending, p[:i]...)
			if len(w.pending) > maxPendingLine {
				w.pending = w.pending[:maxPendingLine]
			}
			w.flush()
		}
		w.skipping = false
		p = p[i+1:]
	}
	return n, nil
}

func (w *lineWriter) flush() {
	if len(w.pending) > 0 {
		w.out(w.stream, string(w.pending))
		w.pending = w.pending[:0]
	}
}

type waitDelayKey struct{}

// waitDelayOf は ctx に載せた WaitDelay を返す（ExecRunner が使う）。
func waitDelayOf(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(waitDelayKey{}).(time.Duration)
	return d, ok
}

// teeOutput は、ctx に OutputFunc があれば、stdout と stderr に書かれた出力をそのまま取りつつ、1 行ずつ OutputFunc にも流す
// writer を返す（無ければ stdout と stderr をそのまま返す）。2 つの writer は exec が別々のゴルーチンから書くので、
// OutputFunc の呼び出しは mutex で一列にする。返した関数は、コマンドが終わったあとで呼ぶ（改行の無い最後の行を流す）。
func teeOutput(ctx context.Context, stdout, stderr io.Writer) (io.Writer, io.Writer, func()) {
	out := Output(ctx)
	if out == nil {
		return stdout, stderr, func() {}
	}
	var mu sync.Mutex
	serial := func(stream, line string) {
		mu.Lock()
		defer mu.Unlock()
		out(stream, line)
	}
	ow, ew := &lineWriter{stream: "stdout", out: serial}, &lineWriter{stream: "stderr", out: serial}
	return io.MultiWriter(stdout, ow), io.MultiWriter(stderr, ew), func() { ow.flush(); ew.flush() }
}

// followWaitDelay は、追うのをやめるとき（SIGTERM のあと）にプロセスが終わるのを待つ上限。docker compose logs は
// 後始末が要らないので、ほかのコマンド（20 秒）より短くし、停止にかかる時間を抑える。
const followWaitDelay = 3 * time.Second

// FollowLogs は docker compose logs --follow --timestamps で services（空ならすべて）のコンテナのログを追い、1 行ごとに
// fn（サービス名、ログに付いた時刻、時刻から後ろの本文）を呼ぶ。行にサービス名が読めず、services が 1 つなら、それを
// サービス名にする。時刻が読めなければ零を渡す。since が零でなければ、それより後のログだけを読む。
// ctx が終わるまで戻らない（コンテナが無いなどで compose が先に終わったときは、そこで戻る）。ctx が終われば
// ExecRunner がプロセスを止め、終わるのを待ってから戻る（上限 followWaitDelay）。fn は同時には呼ばない（一列に呼ぶ）。
func (c Compose) FollowLogs(ctx context.Context, since time.Time, services []string, fn func(service string, ts time.Time, line string)) error {
	a := c.args("logs", "--follow", "--timestamps", "--no-color")
	if !since.IsZero() {
		a = append(a, "--since", since.UTC().Format(time.RFC3339Nano))
	}
	a = append(a, services...)
	ctx = context.WithValue(ctx, waitDelayKey{}, followWaitDelay)
	// fn は一列に呼ぶ（Runner によっては stdout と stderr の行を別々のゴルーチンから流すため）
	var mu sync.Mutex
	ctx = WithOutput(ctx, func(_, line string) {
		mu.Lock()
		defer mu.Unlock()
		service, text := SplitLogPrefix(line, c.Project)
		if service == "" && len(services) == 1 {
			service = services[0]
		}
		ts, text := SplitLogTimestamp(text)
		fn(service, ts, text)
	})
	_, _, err := c.R.Run(ctx, a, nil)
	return err
}

// SplitLogTimestamp は、--timestamps で付いた行の先頭の時刻（RFC 3339）を読み、時刻と残りの本文に分ける。
// 読めなければ、零の時刻と行をそのまま返す。
func SplitLogTimestamp(text string) (time.Time, string) {
	tok, rest, _ := strings.Cut(text, " ")
	if len(tok) < 20 || tok[4] != '-' || tok[10] != 'T' {
		return time.Time{}, text
	}
	ts, err := time.Parse(time.RFC3339Nano, tok)
	if err != nil {
		return time.Time{}, text
	}
	return ts, rest
}

var serviceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
var replicaSuffixRe = regexp.MustCompile(`[-_][0-9]+$`)

// SplitLogPrefix は docker compose logs の 1 行（"netbox-1  | 本文"）を、サービス名と本文に分ける。
// 接頭辞がプロジェクト名から始まる（古い compose の書き方）ときは、それも除く。接頭辞が無ければ、サービス名は空。
func SplitLogPrefix(line, project string) (service, text string) {
	i := strings.Index(line, "|")
	if i <= 0 {
		return "", line
	}
	prefix := strings.TrimSpace(line[:i])
	if prefix == "" || strings.ContainsAny(prefix, " \t") {
		return "", line
	}
	if project != "" {
		prefix = strings.TrimPrefix(strings.TrimPrefix(prefix, project+"-"), project+"_")
	}
	prefix = replicaSuffixRe.ReplaceAllString(prefix, "")
	if !serviceNameRe.MatchString(prefix) {
		return "", line
	}
	return prefix, strings.TrimPrefix(line[i+1:], " ")
}

// parseTime は docker inspect の時刻を読む（読めなければ零）。
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
