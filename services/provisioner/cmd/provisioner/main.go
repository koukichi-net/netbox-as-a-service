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
	"github.com/koukichi-net/netbox-as-a-service/services/provisioner/internal/worker"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("provisioner stopped", "error", err)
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
	select {
	case err := <-srvErr:
		return err
	default:
		return nil
	}
}
