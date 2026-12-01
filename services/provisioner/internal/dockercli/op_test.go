package dockercli

import "testing"

// Op は span 名に使う。プロジェクト名、ファイル、コンテナ名などの値を含めない。
func TestOp(t *testing.T) {
	c := Compose{Project: "naas-demo", File: "/state/demo/compose.yaml"}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{c.args("up", "-d", "--remove-orphans"), "compose up"},
		{c.args("exec", "-T", "netbox", "python"), "compose exec"},
		{[]string{"compose", "--project-name=naas-demo", "ps", "--format", "json"}, "compose ps"},
		{[]string{"image", "inspect", "--format", "{{json .}}", "netbox:v4"}, "image inspect"},
		{[]string{"inspect", "naas-demo-netbox-1"}, "inspect"},
		{[]string{"version", "--format", "{{.Server.Version}}"}, "version"},
		{[]string{"--format", "x"}, "other"},
		{[]string{"/bin/sh"}, "other"},
	} {
		if got := Op(tc.args); got != tc.want {
			t.Errorf("Op(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
