package dockercli

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParsePS(t *testing.T) {
	lines := `{"Service":"headscale","State":"running","Health":"healthy","ExitCode":0}
{"Service":"redis","State":"running","Health":"","ExitCode":0}
`
	arr := `[{"Service":"headscale","State":"exited","Health":"","ExitCode":1}]`
	l, err := parsePS([]byte(lines))
	if err != nil || len(l) != 2 || l[0].Health != "healthy" {
		t.Fatalf("lines: %v %v", l, err)
	}
	a, err := parsePS([]byte(arr))
	if err != nil || len(a) != 1 || a[0].ExitCode != 1 {
		t.Fatalf("array: %v %v", a, err)
	}
	e, err := parsePS([]byte("  \n"))
	if err != nil || len(e) != 0 {
		t.Fatalf("empty: %v %v", e, err)
	}
}

type rec struct{ calls [][]string }

func (r *rec) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	r.calls = append(r.calls, args)
	if args[0] == "ps" || args[0] == "volume" && args[1] == "ls" {
		return []byte("id1\nid2\n"), nil, nil
	}
	return nil, nil, nil
}

func TestComposeArgs(t *testing.T) {
	r := &rec{}
	c := Compose{R: r, Project: "haas-t-a", File: "/s/a/compose.yaml"}
	c.Up(context.Background())
	c.Down(context.Background())
	Compose{R: r, Project: "haas-t-a"}.Down(context.Background())
	got := []string{}
	for _, a := range r.calls {
		got = append(got, strings.Join(a, " "))
	}
	want := []string{
		"compose --project-name haas-t-a --file /s/a/compose.yaml up --detach --remove-orphans --quiet-pull",
		"compose --project-name haas-t-a --file /s/a/compose.yaml down --volumes --remove-orphans --timeout 30",
		"compose --project-name haas-t-a down --volumes --remove-orphans --timeout 30",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRemoveLeftovers(t *testing.T) {
	r := &rec{}
	if err := RemoveLeftovers(context.Background(), r, "haas-t-a"); err != nil {
		t.Fatal(err)
	}
	joined := ""
	for _, a := range r.calls {
		joined += strings.Join(a, " ") + "\n"
	}
	for _, want := range []string{
		"ps --all --quiet --filter label=com.docker.compose.project=haas-t-a",
		"rm --force --volumes id1 id2",
		"volume rm --force id1 id2",
		"network ls --quiet --filter label=com.docker.compose.project=haas-t-a",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
}

func TestCappedBuffer(t *testing.T) {
	b := &cappedBuffer{max: 10}
	for _, chunk := range []string{"12345", "67890", "abc"} {
		if n, err := b.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d %v", n, err)
		}
	}
	if b.String() != "1234567890" || !b.truncated {
		t.Errorf("buffer = %q truncated=%v", b.String(), b.truncated)
	}
	// 実際のコマンドでも 1 MiB で止まる
	out, _, err := ExecRunner{Bin: "sh"}.Run(context.Background(), []string{"-c", "head -c 3000000 /dev/zero"}, nil)
	if err != nil {
		t.Skipf("sh not available: %v", err)
	}
	if len(out) != MaxOutput {
		t.Errorf("stdout length = %d, want %d", len(out), MaxOutput)
	}
}

// failRunner は指定した操作だけ失敗させる。
type failRunner struct {
	rec
	failOn string
}

func (f *failRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	out, se, _ := f.rec.Run(ctx, args, stdin)
	if strings.Join(args, " ") == f.failOn || (len(args) > 1 && args[0]+" "+args[1] == f.failOn) {
		return nil, []byte("boom"), errors.New("exit status 1")
	}
	return out, se, nil
}

func TestRemoveLeftoversReportsFailures(t *testing.T) {
	for _, failOn := range []string{"rm --force", "volume rm", "ps --all"} {
		r := &failRunner{failOn: failOn}
		err := RemoveLeftovers(context.Background(), r, "haas-t-a")
		if err == nil {
			t.Errorf("%s: failure was swallowed", failOn)
		}
		// 失敗があっても、ほかの種類の後始末は続ける
		joined := ""
		for _, a := range r.calls {
			joined += strings.Join(a, " ") + "\n"
		}
		if !strings.Contains(joined, "network ls") {
			t.Errorf("%s: cleanup stopped early:\n%s", failOn, joined)
		}
	}
}

type cannedRunner struct {
	out    string
	stderr string
	err    error
	args   []string
}

func (c *cannedRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	c.args = args
	return []byte(c.out), []byte(c.stderr), c.err
}

func TestInspectImage(t *testing.T) {
	r := &cannedRunner{out: `{"Id":"sha256:abc","RepoTags":["ghcr.io/juanfont/headscale:0.29.8"],"RepoDigests":["ghcr.io/juanfont/headscale@sha256:abc"],"Config":{"Labels":{"org.opencontainers.image.source":"https://github.com/juanfont/headscale"}}}`}
	info, err := InspectImage(context.Background(), r, "ghcr.io/juanfont/headscale:0.29.8")
	if err != nil || info.ID != "sha256:abc" || len(info.RepoTags) != 1 || len(info.RepoDigests) != 1 || info.Labels["org.opencontainers.image.source"] == "" {
		t.Fatalf("info = %+v %v", info, err)
	}
	r = &cannedRunner{stderr: "Error: No such image: x", err: errors.New("exit status 1")}
	if _, err := InspectImage(context.Background(), r, "x"); !errors.Is(err, ErrImageNotFound) {
		t.Errorf("missing image: %v", err)
	}
}

func TestInspectContainers(t *testing.T) {
	r := &cannedRunner{out: `{"Id":"c1","Image":"sha256:i","RestartCount":2,"State":{"Status":"running","OOMKilled":false,"ExitCode":0}}
{"Id":"c2","Image":"sha256:j","RestartCount":0,"State":{"Status":"exited","OOMKilled":true,"ExitCode":137}}
`}
	cs, err := InspectContainers(context.Background(), r, "c1", "c2")
	if err != nil || len(cs) != 2 || cs[0].RestartCount != 2 || !cs[1].OOMKilled || cs[1].ExitCode != 137 || cs[0].Image != "sha256:i" {
		t.Fatalf("containers = %+v %v", cs, err)
	}
	if cs, err := InspectContainers(context.Background(), r); cs != nil || err != nil {
		t.Errorf("no ids: %v %v", cs, err)
	}
}

// RemoveByLabel はラベルの値まで含めたフィルタで探す（io.haas.tenant=a は io.naas.tenant=a や a-b に合わない）
func TestRemoveByLabel(t *testing.T) {
	r := &rec{}
	if err := RemoveByLabel(context.Background(), r, "io.haas.tenant=a"); err != nil {
		t.Fatal(err)
	}
	for _, a := range r.calls {
		joined := strings.Join(a, " ")
		if strings.Contains(joined, "--filter") && !strings.HasSuffix(joined, "--filter label=io.haas.tenant=a") {
			t.Errorf("unexpected filter: %s", joined)
		}
	}
	if len(r.calls) != 5 { // ps, rm, volume ls, volume rm, network ls（network は rec が空を返す）
		t.Errorf("calls = %v", r.calls)
	}
}

func TestVolumeExistsAndPull(t *testing.T) {
	r := &cannedRunner{out: "haas-provisioner-state\n"}
	if ok, err := VolumeExists(context.Background(), r, "haas-provisioner-state"); !ok || err != nil {
		t.Errorf("exists: %v %v", ok, err)
	}
	r = &cannedRunner{stderr: "Error response from daemon: get x: no such volume", err: errors.New("exit status 1")}
	if ok, err := VolumeExists(context.Background(), r, "x"); ok || err != nil {
		t.Errorf("missing: %v %v", ok, err)
	}
	r = &cannedRunner{stderr: "Cannot connect to the Docker daemon", err: errors.New("exit status 1")}
	if _, err := VolumeExists(context.Background(), r, "x"); err == nil {
		t.Error("daemon error was swallowed")
	}
	r = &cannedRunner{}
	if err := PullImage(context.Background(), r, "ghcr.io/juanfont/headscale:0.29.8"); err != nil || strings.Join(r.args, " ") != "image pull --quiet ghcr.io/juanfont/headscale:0.29.8" {
		t.Errorf("pull: %v %v", r.args, err)
	}
}

func TestMountedVolume(t *testing.T) {
	r := &cannedRunner{out: `[{"Type":"bind","Source":"/var/run/docker.sock","Destination":"/var/run/docker.sock"},{"Type":"volume","Name":"naas_haas-provisioner-state","Destination":"/var/lib/haas/tenants"}]`}
	name, err := MountedVolume(context.Background(), r, "abc", "/var/lib/haas/tenants")
	if err != nil || name != "naas_haas-provisioner-state" || strings.Join(r.args, " ") != "container inspect --format {{json .Mounts}} abc" {
		t.Errorf("name = %q err=%v args=%v", name, err, r.args)
	}
	if name, err := MountedVolume(context.Background(), r, "abc", "/var/run/docker.sock"); name != "" || err != nil {
		t.Errorf("bind mount: %q %v", name, err)
	}
}
