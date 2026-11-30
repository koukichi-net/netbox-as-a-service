// haas-tenant は HaaS（Headscale as a Service）の申請、承認、インスタンスの状態、ジョブ、設定を管理するサービス。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/db"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/httpapi"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/outbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/secretbox"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-tenant/internal/service"
)

func main() {
	// distroless にはシェルも curl もないので、コンテナのヘルスチェック用に自分自身を使う
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel()}))
	slog.SetDefault(log)
	if err := run(log); err != nil {
		log.Error("終了します", "err", err)
		os.Exit(1)
	}
}

func logLevel() slog.Level {
	var l slog.Level
	if err := l.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		return slog.LevelInfo
	}
	return l
}

func healthcheck() int {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1:8080/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	box, err := secretbox.New(cfg.DataKey)
	if err != nil {
		return fmt.Errorf("DATA_KEY_FILE: %w", err)
	}
	cfg.DataKey = nil
	if shared := cfg.SharedTokens(); len(shared) > 0 {
		log.Warn("受け口のトークンに同じ値が設定されています。呼び出し元ごとの経路の制限が効きません", "same", shared)
	}
	for name, v := range map[string]string{
		"PROVISIONER_API_TOKEN": cfg.ProvisionerAPIToken, "USER_PORTAL_API_TOKEN": cfg.UserPortalAPIToken,
		"ADMIN_PORTAL_API_TOKEN": cfg.AdminPortalAPIToken, "CONTROL_API_TOKEN": cfg.ControlAPIToken,
	} {
		if v == "" {
			log.Warn("トークンが設定されていないため、この呼び出し元からの要求は 401 になります", "token", name)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d, err := db.Open(cfg.DBDSN)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := db.WaitReady(ctx, d, 2*time.Minute); err != nil {
		return err
	}
	if err := db.Migrate(ctx, d); err != nil {
		return fmt.Errorf("マイグレーション: %w", err)
	}

	now := time.Now
	var disp *outbox.Dispatcher
	if cfg.NotifierURL != "" {
		disp = outbox.NewDispatcher(d, &outbox.Client{BaseURL: cfg.NotifierURL, Token: cfg.InternalAPIToken}, now, log)
	} else {
		log.Warn("NOTIFIER_URL がないため、メールを依頼しません")
	}
	opts := []service.Option{service.WithClock(now), service.WithLogger(log)}
	if disp != nil {
		opts = append(opts, service.WithKicker(disp))
	}
	svc := service.New(d, box, service.Config{
		BaseDomain:          cfg.BaseDomain,
		PublicScheme:        cfg.PublicScheme,
		PublicPort:          cfg.PublicPort,
		MaxInstancesPerUser: cfg.MaxInstancesPerUser,
		MaxTotalInstances:   cfg.MaxTotalInstances,
		MaxRunningJobs:      cfg.MaxRunningJobs,
		InstanceTTLDays:     cfg.InstanceTTLDays,
		ExtendDays:          cfg.ExtendDays,
		ExtendWindowDays:    cfg.ExtendWindowDays,
		UserPortalURL:       cfg.UserPortalURL,
		AdminNotifyEmail:    cfg.AdminNotifyEmail,
		AdminPortalURL:      cfg.AdminPortalURL,
		MailEnabled:         disp != nil,

		TenantInternalURLTemplate: cfg.TenantInternalURLTemplate,
		TrustedProxies:            cfg.TrustedProxies,
		AllowHTTPIssuer:           cfg.AllowHTTPIssuer,
		SettingsMinInterval:       cfg.SettingsMinInterval,
	}, opts...)

	var wg sync.WaitGroup
	if disp != nil {
		wg.Go(func() { disp.Run(ctx) })
	}
	wg.Go(func() { svc.RunExpiry(ctx, cfg.ExpiryCheckInterval) })

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: httpapi.New(svc, httpapi.Tokens{
			Provisioner: cfg.ProvisionerAPIToken, UserPortal: cfg.UserPortalAPIToken, AdminPortal: cfg.AdminPortalAPIToken,
			Control: cfg.ControlAPIToken,
		}, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("待ち受けを始めます", "addr", cfg.ListenAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Info("停止します")
		shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			log.Warn("停止に時間がかかりました", "err", err)
		}
	}
	stop()
	wg.Wait()
	return nil
}
