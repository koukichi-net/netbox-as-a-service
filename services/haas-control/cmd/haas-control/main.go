// haas-control は、ポータルから来た操作をテナントの Headscale の REST API に中継するサービス（haas-design.md 2 章、5.2）。
// DB も docker.sock も持たない。権限は要求ごとに haas-tenant で確かめる。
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

	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/headscale"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/httpapi"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/ratelimit"
	"github.com/koukichi-net/netbox-as-a-service/services/haas-control/internal/tenant"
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
	if shared := cfg.SharedTokens(); len(shared) > 0 {
		log.Warn("受け口のトークンに同じ値が設定されています。user と admin の区別が効きません", "same", shared)
	}
	for name, v := range map[string]string{"USER_PORTAL_API_TOKEN": cfg.UserPortalAPIToken, "ADMIN_PORTAL_API_TOKEN": cfg.AdminPortalAPIToken} {
		if v == "" {
			log.Warn("トークンが設定されていないため、この呼び出し元からの要求は 401 になります", "token", name)
		}
	}
	if cfg.RateLimitPerMinute == 0 {
		log.Warn("RATE_LIMIT_PER_MINUTE が 0 のため、回数の上限を掛けません")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	authz := tenant.New(cfg.TenantURL, cfg.ControlAPIToken, cfg.TenantTimeout, cfg.AuthCacheTTL, time.Now)
	hs := headscale.New(cfg.UpstreamTimeout)
	limiter := ratelimit.New(cfg.RateLimitPerMinute, cfg.RateLimitBurst, time.Now)

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: httpapi.New(authz, hs, httpapi.Tokens{
			UserPortal: cfg.UserPortalAPIToken, AdminPortal: cfg.AdminPortalAPIToken,
		}, log, httpapi.Options{
			Limiter:                  limiter,
			MaxConcurrent:            cfg.UpstreamMaxConcurrent,
			MaxConcurrentPerInstance: cfg.UpstreamMaxConcurrentPerInstance,
			// 枠を待つ時間は上流のタイムアウトまで。超えたら 429
			QueueWait: cfg.UpstreamTimeout,
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// 上流（haas-tenant と Headscale）と、同時に呼ぶ数の枠を順に待つので、それより長くする
		WriteTimeout: 2*cfg.TenantTimeout + 6*cfg.UpstreamTimeout + 10*time.Second,
		IdleTimeout:  120 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("待ち受けを始めます", "addr", cfg.ListenAddr, "tenant_url", cfg.TenantURL, "auth_cache_ttl", cfg.AuthCacheTTL.String())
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
	return nil
}
