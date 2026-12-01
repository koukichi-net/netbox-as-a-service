// haas-provisioner は haas-tenant のジョブを取り出し、テナントごとの Headscale を docker compose で作る・変える・消す。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/server"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-provisioner/internal/worker"
)

func main() {
	base := slog.NewJSONHandler(os.Stdout, nil)
	// OpenTelemetry（OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない）
	tel, telErr := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "haas-provisioner", Logger: slog.New(base)})
	log := slog.New(tel.LogHandler(base))
	slog.SetDefault(log)
	if telErr != nil {
		log.Warn("cannot start OpenTelemetry; continuing without it", "error", telErr)
	}
	err := run(log)
	if err != nil {
		log.Error("haas-provisioner stopped", "error", err)
	}
	// 送り残しを flush する（上限 5 秒）
	if err := tel.Shutdown(context.Background()); err != nil {
		log.Warn("cannot flush OpenTelemetry", "error", err)
	}
	if err != nil {
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load(nil)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	runner := dockercli.ExecRunner{Bin: cfg.DockerBin}
	if err := resolveStateVolume(cfg, runner, log); err != nil {
		return err
	}

	w := &worker.Worker{
		Cfg:      cfg,
		Tenant:   clients.NewTenant(cfg.TenantURL, cfg.ProvisionerAPIToken),
		Notifier: clients.NewNotifier(cfg.NotifierURL, cfg.InternalAPIToken),
		Docker:   runner,
		Store:    &stack.Store{Root: cfg.StateDir},
		Log:      log,
	}
	if cfg.TraefikProbeURL != "" {
		w.Probe = worker.NewHTTPProbe(cfg.TraefikProbeURL)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: server.Handler(server.Checks{
			Docker:  runner,
			Dirs:    map[string]string{"STATE_DIR": cfg.StateDir, "TRAEFIK_DYNAMIC_DIR": cfg.TraefikDynamicDir},
			Volumes: map[string]string{"STATE_VOLUME": cfg.StateVolume},
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	srvErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
			stop()
		}
	}()

	log.Info("haas-provisioner started", "worker_id", cfg.WorkerID, "max_concurrent_jobs", cfg.MaxConcurrentJobs,
		"listen", cfg.ListenAddr, "state_volume", cfg.StateVolume, "headscale_image", cfg.HeadscaleImage)
	w.Run(ctx) // ctx が終わると、実行中のジョブを止めて release で返してから戻る
	log.Info("worker stopped")

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	// 送り残し（終わったジョブのトレースなど）の flush は、HTTP の停止に使った 5 秒の残りの中で行う
	if err := telemetry.Shutdown(shutCtx); err != nil {
		log.Warn("cannot flush OpenTelemetry", "error", err)
	}
	select {
	case err := <-srvErr:
		return err
	default:
		return nil
	}
}

// resolveStateVolume は STATE_DIR をマウントしている名前付きボリュームを決める。テナントのコンテナは、その中の
// <headscale_id>/config だけを読み取り専用でマウントして config.yaml を読む（バインドマウントを使わない）。
// STATE_VOLUME が無ければ、自分のコンテナ（ホスト名＝コンテナ ID）のマウントから調べる。compose のプロジェクト名で
// ボリュームの名前が変わる（naas_haas-provisioner-state、naas-dev_haas-provisioner-state）ため。
func resolveStateVolume(cfg *config.Config, r dockercli.Runner, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	self, _ := os.Hostname()
	detected := ""
	var derr error
	if self != "" {
		detected, derr = dockercli.MountedVolume(ctx, r, self, cfg.StateDir)
	}
	switch {
	case cfg.StateVolume == "" && detected == "":
		return fmt.Errorf("STATE_VOLUME is not set and the volume mounted at STATE_DIR (%s) could not be detected (container %q: %v); "+
			"mount a named volume at STATE_DIR or set STATE_VOLUME", cfg.StateDir, self, derr)
	case cfg.StateVolume == "":
		cfg.StateVolume = detected
		log.Info("state volume detected", "state_volume", detected, "state_dir", cfg.StateDir)
	case detected != "" && detected != cfg.StateVolume:
		return fmt.Errorf("STATE_VOLUME is %q but %q is mounted at STATE_DIR (%s)", cfg.StateVolume, detected, cfg.StateDir)
	}
	ok, err := dockercli.VolumeExists(ctx, r, cfg.StateVolume)
	if err != nil {
		return fmt.Errorf("STATE_VOLUME: %w", err)
	}
	if !ok {
		return fmt.Errorf("STATE_VOLUME: volume %q not found", cfg.StateVolume)
	}
	return nil
}
