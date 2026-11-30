package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

type fakeRunner struct {
	err     error
	volumes map[string]bool
}

func (f fakeRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	if len(args) > 1 && args[0] == "volume" && args[1] == "inspect" {
		if !f.volumes[args[len(args)-1]] {
			return nil, []byte("Error response from daemon: get x: no such volume"), errors.New("exit status 1")
		}
		return []byte(args[len(args)-1] + "\n"), nil, nil
	}
	return []byte("29.0.0\n"), nil, nil
}

func TestHandler(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name   string
		path   string
		checks Checks
		want   int
	}{
		{"healthz", "/healthz", Checks{Docker: fakeRunner{err: errors.New("down")}}, 200},
		{"ready", "/readyz", Checks{Docker: fakeRunner{}, Dirs: map[string]string{"STATE_DIR": dir}}, 200},
		{"docker down", "/readyz", Checks{Docker: fakeRunner{err: errors.New("down")}}, 503},
		{"volume ok", "/readyz", Checks{Docker: fakeRunner{volumes: map[string]bool{"haas-provisioner-state": true}}, Volumes: map[string]string{"STATE_VOLUME": "haas-provisioner-state"}}, 200},
		{"volume missing", "/readyz", Checks{Docker: fakeRunner{}, Volumes: map[string]string{"STATE_VOLUME": "haas-provisioner-state"}}, 503},
		{"dir missing", "/readyz", Checks{Docker: fakeRunner{}, Dirs: map[string]string{"STATE_DIR": filepath.Join(dir, "nope")}}, 503},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		Handler(c.checks).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body)
		}
	}
}
