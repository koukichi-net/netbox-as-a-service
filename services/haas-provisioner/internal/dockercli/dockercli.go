// Package dockercli は docker CLI（docker compose を含む）を呼び出す。
package dockercli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
)

// Runner は docker コマンドを 1 回実行する。テストでは偽物に差し替える。
type Runner interface {
	Run(ctx context.Context, args []string, stdin []byte) (stdout, stderr []byte, err error)
}

type ExecRunner struct {
	Bin string // 既定は "docker"
}

func (r ExecRunner) Run(ctx context.Context, args []string, stdin []byte) (_, _ []byte, err error) {
	// Docker の操作 1 回を子の span にする（span 名はコマンドの種類だけ。引数の値は載せない）
	_, span := telemetry.StartClientSpan(ctx, "docker "+Op(args))
	defer func() { telemetry.End(span, err) }()
	bin := r.Bin
	if bin == "" {
		bin = "docker"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	// 中断されたら、いきなり KILL せずに SIGTERM で compose に後始末の機会を与える
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 20 * time.Second
	if d, ok := waitDelayOf(ctx); ok {
		cmd.WaitDelay = d
	}
	stdout := &cappedBuffer{max: MaxOutput}
	stderr := &cappedBuffer{max: MaxOutput}
	// ctx に WithOutput があれば、出力を取りつつ 1 行ずつ流す（ジョブのログ。output.go）
	var flushOutput func()
	cmd.Stdout, cmd.Stderr, flushOutput = teeOutput(ctx, stdout, stderr)
	defer flushOutput()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err = cmd.Run()
	if err != nil {
		err = &CommandError{Args: args, Err: err, Stderr: tail(stderr.String(), 2000)}
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

// composeValueFlags は値を 1 つ取るフラグ（Op で読み飛ばす）。
var composeValueFlags = map[string]bool{
	"-p": true, "--project-name": true, "-f": true, "--file": true, "--env-file": true, "--profile": true,
	"--project-directory": true, "--progress": true, "--ansi": true, "--parallel": true,
}

var opWordRe = regexp.MustCompile(`^[a-z][a-z-]{0,30}$`)

// groupCommands は、続く 1 語（サブコマンド）までを種類に含めるコマンド。
var groupCommands = map[string]bool{"compose": true, "image": true, "container": true, "volume": true, "network": true}

// Op はコマンドの種類（"compose up"、"image inspect"、"inspect" など）。プロジェクト名、ファイル、コンテナ名などの値は含めない。
func Op(args []string) string {
	var words []string
	for i := 0; i < len(args) && len(words) < 2; i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if len(words) == 0 {
				break // docker の前に付くフラグは使っていない（値を読み違えないよう、種類は other にする）
			}
			if !strings.Contains(a, "=") && composeValueFlags[a] {
				i++
			}
			continue
		}
		if !opWordRe.MatchString(a) {
			break
		}
		words = append(words, a)
		if !groupCommands[words[0]] {
			break
		}
	}
	if len(words) == 0 {
		return "other"
	}
	return strings.Join(words, " ")
}

// MaxOutput は 1 つのコマンドについて溜める出力（stdout と stderr それぞれ）の上限。
const MaxOutput = 1 << 20

// cappedBuffer は先頭から max バイトまでを溜め、それを超えた分は捨てる（書き込み自体は成功させる）。
// bytes.Buffer を埋め込むと ReadFrom で上限を素通りされるので、フィールドとして持つ。
type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room < len(p) {
		b.truncated = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }

type CommandError struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *CommandError) Error() string {
	// 引数に秘密は入れない決まりなので、そのまま出してよい
	msg := fmt.Sprintf("docker %s: %v", strings.Join(e.Args, " "), e.Err)
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

func (e *CommandError) Unwrap() error { return e.Err }

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = "…" + s[len(s)-n:]
	}
	return s
}

// Compose は 1 つのプロジェクトに対する docker compose の操作。
type Compose struct {
	R       Runner
	Project string
	File    string // 空なら -f を付けない（ファイルが失われたあとの down 用）
}

func (c Compose) args(sub ...string) []string {
	a := []string{"compose", "--project-name", c.Project}
	if c.File != "" {
		a = append(a, "--file", c.File)
	}
	return append(a, sub...)
}

// Up はコンテナを作って起動する。依存先が healthy になるのを待つ設定は compose ファイルに書かない
// （depends_on は service_started）ので、すぐに戻る。healthy を待つのは呼び出し側の仕事。
func (c Compose) Up(ctx context.Context) error {
	_, _, err := c.R.Run(ctx, c.args("up", "--detach", "--remove-orphans", "--quiet-pull"), nil)
	return err
}

func (c Compose) Down(ctx context.Context) error {
	_, _, err := c.R.Run(ctx, c.args("down", "--volumes", "--remove-orphans", "--timeout", "30"), nil)
	return err
}

// Exec はサービスのコンテナでコマンドを実行する。秘密は args ではなく stdin で渡すこと。
func (c Compose) Exec(ctx context.Context, service string, stdin []byte, cmd ...string) ([]byte, error) {
	a := append(c.args("exec", "--no-tty", service), cmd...)
	if stdin == nil {
		// exec -T は stdin を待つことがあるので、空でも渡す
		stdin = []byte{}
	}
	out, _, err := c.R.Run(ctx, a, stdin)
	return out, err
}

// Logs はサービスのログの末尾 lines 行を返す（行の先頭に --timestamps の時刻が付く。SplitLogTimestamp で分ける）。
// since が零でなければ、それより後のログだけを読む。
func (c Compose) Logs(ctx context.Context, service string, lines int, since time.Time) string {
	a := c.args("logs", "--no-color", "--no-log-prefix", "--timestamps", "--tail", fmt.Sprint(lines))
	if !since.IsZero() {
		a = append(a, "--since", since.UTC().Format(time.RFC3339Nano))
	}
	out, _, _ := c.R.Run(ctx, append(a, service), nil)
	return string(out)
}

// ServiceState は docker compose ps の 1 行分。
type ServiceState struct {
	Service  string `json:"Service"`
	State    string `json:"State"`  // running, exited, restarting…
	Health   string `json:"Health"` // healthy, unhealthy, starting, ""
	ExitCode int    `json:"ExitCode"`
	ID       string `json:"ID"`
}

func (c Compose) PS(ctx context.Context) ([]ServiceState, error) {
	out, _, err := c.R.Run(ctx, c.args("ps", "--all", "--format", "json"), nil)
	if err != nil {
		return nil, err
	}
	return parsePS(out)
}

// compose のバージョンによって、JSON の配列か 1 行 1 オブジェクトのどちらかで返る
func parsePS(out []byte) ([]ServiceState, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return nil, nil
	}
	if out[0] == '[' {
		var list []ServiceState
		if err := json.Unmarshal(out, &list); err != nil {
			return nil, fmt.Errorf("compose ps: %w", err)
		}
		return list, nil
	}
	var list []ServiceState
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var s ServiceState
		if err := json.Unmarshal(line, &s); err != nil {
			return nil, fmt.Errorf("compose ps: %w", err)
		}
		list = append(list, s)
	}
	return list, nil
}

// ImageInfo は docker image inspect の結果のうち、使う部分。
type ImageInfo struct {
	ID          string            `json:"Id"`
	RepoTags    []string          `json:"RepoTags"`
	RepoDigests []string          `json:"RepoDigests"`
	Labels      map[string]string `json:"-"`
}

// InspectImage はイメージの ID とタグを返す。見つからなければ ErrImageNotFound を包んだエラー。
func InspectImage(ctx context.Context, r Runner, ref string) (*ImageInfo, error) {
	out, stderr, err := r.Run(ctx, []string{"image", "inspect", "--format", "{{json .}}", ref}, nil)
	if err != nil {
		if strings.Contains(strings.ToLower(string(stderr)+err.Error()), "no such image") {
			return nil, fmt.Errorf("%w: %s", ErrImageNotFound, ref)
		}
		return nil, err
	}
	var raw struct {
		ID          string   `json:"Id"`
		RepoTags    []string `json:"RepoTags"`
		RepoDigests []string `json:"RepoDigests"`
		Config      struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &raw); err != nil {
		return nil, fmt.Errorf("image inspect: %w", err)
	}
	if raw.ID == "" {
		return nil, fmt.Errorf("image inspect: no id for %s", ref)
	}
	return &ImageInfo{ID: raw.ID, RepoTags: raw.RepoTags, RepoDigests: raw.RepoDigests, Labels: raw.Config.Labels}, nil
}

var ErrImageNotFound = errors.New("image not found")

// ContainerState は docker inspect のうち、再起動の繰り返しや OOM の検出に使う部分。
type ContainerState struct {
	ID           string
	Image        string // イメージ ID（sha256:…）
	RestartCount int
	Created      time.Time // コンテナを作った時刻（読めなければ零）
	StartedAt    time.Time // 最後に起動した時刻（再起動で新しくなる。読めなければ零）
	OOMKilled    bool
	Status       string
	ExitCode     int
	Labels       map[string]string
}

// InspectContainers はコンテナの状態をまとめて読む。
func InspectContainers(ctx context.Context, r Runner, ids ...string) ([]ContainerState, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, _, err := r.Run(ctx, append([]string{"container", "inspect", "--format", "{{json .}}"}, ids...), nil)
	if err != nil {
		return nil, err
	}
	var list []ContainerState
	for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var raw struct {
			ID           string `json:"Id"`
			Image        string `json:"Image"`
			RestartCount int    `json:"RestartCount"`
			Created      string `json:"Created"`
			Config       struct {
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
			State struct {
				Status    string `json:"Status"`
				OOMKilled bool   `json:"OOMKilled"`
				ExitCode  int    `json:"ExitCode"`
				StartedAt string `json:"StartedAt"`
			} `json:"State"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return nil, fmt.Errorf("container inspect: %w", err)
		}
		list = append(list, ContainerState{ID: raw.ID, Image: raw.Image, RestartCount: raw.RestartCount,
			OOMKilled: raw.State.OOMKilled, Status: raw.State.Status, ExitCode: raw.State.ExitCode, Labels: raw.Config.Labels,
			Created: parseTime(raw.Created), StartedAt: parseTime(raw.State.StartedAt)})
	}
	return list, nil
}

// RemoveLeftovers は compose のプロジェクトのラベルが付いたまま残ったコンテナ、ボリューム、ネットワークを消す。
// compose ファイルが失われたあとの destroy でも後始末できるようにするため。
func RemoveLeftovers(ctx context.Context, r Runner, project string) error {
	return RemoveByLabel(ctx, r, "com.docker.compose.project="+project)
}

// RemoveByLabel はラベル（key=value）が付いたコンテナ、ボリューム、ネットワークを消す。
// 値まで含めて完全に一致するものだけが対象になる（docker の label フィルタ）。
func RemoveByLabel(ctx context.Context, r Runner, label string) error {
	filter := "label=" + label
	var errs []error
	list := func(args ...string) []string {
		out, _, err := r.Run(ctx, args, nil)
		if err != nil {
			errs = append(errs, err)
			return nil
		}
		return strings.Fields(string(out))
	}
	if ids := list("ps", "--all", "--quiet", "--filter", filter); len(ids) > 0 {
		if _, _, err := r.Run(ctx, append([]string{"rm", "--force", "--volumes"}, ids...), nil); err != nil {
			errs = append(errs, err)
		}
	}
	if ids := list("volume", "ls", "--quiet", "--filter", filter); len(ids) > 0 {
		if _, _, err := r.Run(ctx, append([]string{"volume", "rm", "--force"}, ids...), nil); err != nil {
			errs = append(errs, err)
		}
	}
	if ids := list("network", "ls", "--quiet", "--filter", filter); len(ids) > 0 {
		if _, _, err := r.Run(ctx, append([]string{"network", "rm"}, ids...), nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// PullImage はイメージを取得する（手元に無いときだけ呼ぶ）。
func PullImage(ctx context.Context, r Runner, ref string) error {
	_, _, err := r.Run(ctx, []string{"image", "pull", "--quiet", ref}, nil)
	return err
}

// VolumeExists は名前付きボリュームがあるかを返す。
func VolumeExists(ctx context.Context, r Runner, name string) (bool, error) {
	_, stderr, err := r.Run(ctx, []string{"volume", "inspect", "--format", "{{.Name}}", name}, nil)
	if err != nil {
		if strings.Contains(strings.ToLower(string(stderr)+err.Error()), "no such volume") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Ping は docker デーモンに届くかを確かめる。
func Ping(ctx context.Context, r Runner) error {
	out, _, err := r.Run(ctx, []string{"version", "--format", "{{.Server.Version}}"}, nil)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return errors.New("docker: empty server version")
	}
	return nil
}

// MountedVolume はコンテナの dest にマウントされた名前付きボリュームの名前を返す（ボリュームでなければ空）。
// haas-provisioner が自分の STATE_DIR のボリュームを調べるのに使う。
func MountedVolume(ctx context.Context, r Runner, container, dest string) (string, error) {
	out, _, err := r.Run(ctx, []string{"container", "inspect", "--format", "{{json .Mounts}}", container}, nil)
	if err != nil {
		return "", err
	}
	var mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Destination string `json:"Destination"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &mounts); err != nil {
		return "", fmt.Errorf("container inspect: %w", err)
	}
	for _, m := range mounts {
		if m.Destination == dest && m.Type == "volume" {
			return m.Name, nil
		}
	}
	return "", nil
}
