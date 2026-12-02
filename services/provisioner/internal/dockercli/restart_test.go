package dockercli

// このファイルは provisioner と haas-provisioner に同じ中身で置く（make check-shared が確かめる）。

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type argsRecorder struct{ calls [][]string }

func (r *argsRecorder) Run(_ context.Context, args []string, _ []byte) ([]byte, []byte, error) {
	r.calls = append(r.calls, args)
	return nil, nil, nil
}

// stop と start は、そのプロジェクトの名前と compose ファイルを必ず付けて呼ぶ（ほかのプロジェクトや、すべてのコンテナを
// 対象にする指定を付けない）。span 名は compose stop と compose start。
func TestStopStartArgs(t *testing.T) {
	r := &argsRecorder{}
	c := Compose{R: r, Project: "x-t-demo", File: "/state/demo/compose.yaml"}
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"compose --project-name x-t-demo --file /state/demo/compose.yaml stop --timeout 30",
		"compose --project-name x-t-demo --file /state/demo/compose.yaml start",
	}
	if len(r.calls) != len(want) {
		t.Fatalf("calls = %q", r.calls)
	}
	for i, w := range want {
		if got := strings.Join(r.calls[i], " "); got != w {
			t.Errorf("call %d = %q, want %q", i, got, w)
		}
	}
	if Op(r.calls[0]) != "compose stop" || Op(r.calls[1]) != "compose start" {
		t.Errorf("ops = %q, %q", Op(r.calls[0]), Op(r.calls[1]))
	}
}

// プロジェクト名か compose ファイルが無ければ、docker を呼ばずに断る。
func TestStopStartRequireProject(t *testing.T) {
	for _, c := range []Compose{{Project: "x-t-demo"}, {File: "/state/demo/compose.yaml"}, {}} {
		r := &argsRecorder{}
		c.R = r
		if err := c.Stop(context.Background()); !errors.Is(err, errNoProject) {
			t.Errorf("Stop(%+v) = %v", c, err)
		}
		if err := c.Start(context.Background()); !errors.Is(err, errNoProject) {
			t.Errorf("Start(%+v) = %v", c, err)
		}
		if len(r.calls) != 0 {
			t.Errorf("docker called: %q", r.calls)
		}
	}
}
