// provisioner は tenant のジョブを取り出し、テナントごとの NetBox を docker compose で作る・変える・消す。
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/catalog"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/dockercli"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/server"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/stack"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/worker"
)

func main() {
	base := slog.NewJSONHandler(os.Stdout, nil)
	// OpenTelemetry（OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない）
	tel, telErr := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "naas-provisioner", Logger: slog.New(base)})
	log := slog.New(tel.LogHandler(base))
	slog.SetDefault(log)
	if telErr != nil {
		log.Warn("cannot start OpenTelemetry; continuing without it", "error", telErr)
	}
	err := run(log)
	if err != nil {
		log.Error("provisioner stopped", "error", err)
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
	var cat *catalog.Catalog
	if cfg.PluginCatalogFile != "" {
		if cat, err = catalog.Load(cfg.PluginCatalogFile); err != nil {
			return err
		}
		log.Info("plugin catalog loaded", "plugins", len(cat.Plugins))
	} else {
		log.Warn("PLUGIN_CATALOG_FILE is not set; plugins are passed through without catalog checks")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}

	runner := dockercli.ExecRunner{Bin: cfg.DockerBin}
	w := &worker.Worker{
		Cfg:      cfg,
		Tenant:   clients.NewTenant(cfg.TenantURL, cfg.ProvisionerAPIToken),
		Notifier: clients.NewNotifier(cfg.NotifierURL, cfg.InternalAPIToken),
		Docker:   runner,
		Store:    &stack.Store{Root: cfg.StateDir},
		Catalog:  cat,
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
			Docker: runner,
			Dirs:   map[string]string{"STATE_DIR": cfg.StateDir, "TRAEFIK_DYNAMIC_DIR": cfg.TraefikDynamicDir},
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

	log.Info("provisioner started", "worker_id", cfg.WorkerID, "max_concurrent_jobs", cfg.MaxConcurrentJobs, "listen", cfg.ListenAddr)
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
