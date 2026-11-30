// Package server は /healthz と /readyz を出す。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
)

type Checks struct {
	Docker dockercli.Runner
	Dirs   map[string]string // 名前 -> 書き込めるべきディレクトリ
	// Volumes は docker にあるべき名前付きボリューム（名前 -> ボリューム名）。STATE_VOLUME はテナントの
	// コンテナに設定のディレクトリを渡すのに使うので、無ければ構築できない
	Volumes map[string]string
}

func Handler(c Checks) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := dockercli.Ping(ctx, c.Docker); err != nil {
			writeError(w, "docker_unreachable", err)
			return
		}
		for name, vol := range c.Volumes {
			ok, err := dockercli.VolumeExists(ctx, c.Docker, vol)
			if err == nil && !ok {
				err = fmt.Errorf("volume %q not found", vol)
			}
			if err != nil {
				writeError(w, "volume_not_found", fmt.Errorf("%s: %w", name, err))
				return
			}
		}
		for name, dir := range c.Dirs {
			if err := writable(dir); err != nil {
				writeError(w, "dir_not_writable", fmt.Errorf("%s: %w", name, err))
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

func writable(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return syscall.Access(dir, 0x2) // W_OK
}

func writeError(w http.ResponseWriter, code string, err error) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"error": map[string]string{"code": code, "message": err.Error()},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
