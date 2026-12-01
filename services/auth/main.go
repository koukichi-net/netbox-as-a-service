// auth は独立した ID 基盤。アカウント、ログイン（パスワードとパスキー）、OpenID Connect のプロバイダー、
// 内部網向けの管理 API を持つ。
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

	"github.com/oklog/ulid/v2"

	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/clients"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/crypt"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/notify"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/oidcop"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/password"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/server"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/auth/internal/telemetry"
)

// listenAddr は公開側（画面と OIDC）の待ち受け。管理 API は ADMIN_LISTEN_ADDR（既定 :8081）に分ける。
const listenAddr = ":" + config.PublicListenPort

// 古い記録の保持期間
var cleanupPolicy = store.CleanupPolicy{
	Attempts:   24 * time.Hour,
	Tokens:     7 * 24 * time.Hour,
	Unverified: 7 * 24 * time.Hour,
}

func main() {
	// distroless には curl がないため、コンテナのヘルスチェック用にサブコマンドを用意する
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	base := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})
	// OpenTelemetry（OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない）。DB を開く前に始める
	tel, telErr := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "naas-auth", Logger: slog.New(base)})
	log := slog.New(tel.LogHandler(base))
	slog.SetDefault(log)
	if telErr != nil {
		log.Warn("OpenTelemetry を始められません。計装なしで続けます", "err", telErr)
	}
	err := run(log)
	if err != nil {
		log.Error("終了します", "err", err)
	}
	// 送り残しを flush する（上限 5 秒）
	if err := tel.Shutdown(context.Background()); err != nil {
		log.Warn("OpenTelemetry の送り残しを送れませんでした", "err", err)
	}
	if err != nil {
		os.Exit(1)
	}
}

// healthcheck は公開側の /healthz を見る。
func healthcheck() int {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1" + listenAddr + "/healthz")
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(cfg.DBDSN)
	if err != nil {
		return err
	}
	defer db.Close()

	// MySQL が先に起動していないこともあるので、接続できるまで待つ
	if err := waitForDB(ctx, log, db.PingContext); err != nil {
		return err
	}
	if err := store.Migrate(ctx, db); err != nil {
		return err
	}
	st := store.New(db)
	reg, err := clients.Load(cfg.OIDCClientsFile)
	if err != nil {
		return err
	}
	now := time.Now()
	newID := func() string { return ulid.Make().String() }
	keyring, err := crypt.New(cfg.MasterKey)
	if err != nil {
		return err
	}
	atRest, err := keyring.AEAD(crypt.InfoDBAtRest)
	if err != nil {
		return err
	}
	// 暗号化の前に平文で保存された秘密と署名鍵があれば、暗号化し直す
	if n, err := st.EncryptLegacySecrets(ctx, atRest); err != nil {
		return fmt.Errorf("DB の秘密を暗号化し直せません: %w", err)
	} else if n > 0 {
		log.Warn("平文で保存されていた秘密と署名鍵を暗号化し直しました", "rows", n)
	}
	keys, err := oidcop.LoadKeys(ctx, st, atRest, newID, now)
	if err != nil {
		return err
	}
	hasher := password.NewHasher(password.DefaultParams, 0)
	if err := server.BootstrapAdmin(ctx, st, hasher, log, cfg.BootstrapAdminEmail, cfg.BootstrapAdminPassword,
		cfg.BootstrapAdminGroups, now, newID); err != nil {
		return fmt.Errorf("最初の管理者を作れません: %w", err)
	}

	srv, err := server.New(server.Options{
		Store:            st,
		Hasher:           hasher,
		Notifier:         notify.NewClient(cfg.NotifierURL, cfg.InternalAPIToken),
		Clients:          reg,
		Keys:             keys,
		AdminAPIToken:    cfg.AdminAPIToken,
		Issuer:           cfg.Issuer(),
		BrandName:        cfg.BrandName,
		DefaultReturnURL: cfg.DefaultReturnURL,
		CookieSecure:     cfg.CookieSecure,
		Keyring:          keyring,
		AdminGroup:       cfg.BootstrapAdminGroups[0],
		TrustedProxies:   cfg.TrustedProxies,
		RateLimits:       cfg.RateLimits,
		Logger:           log,
		NewID:            newID,
	})
	if err != nil {
		return err
	}
	log.Info("設定を読みました", "issuer", cfg.Issuer(), "clients", len(reg.All()), "brand", cfg.BrandName,
		"trusted_proxies", len(cfg.TrustedProxies))

	policy := cleanupPolicy
	policy.RateLimits = cfg.RateLimits.Window
	go cleanupLoop(ctx, log, st, policy)

	public := newHTTPServer(listenAddr, srv.Handler())
	admin := newHTTPServer(cfg.AdminListenAddr, srv.AdminHandler())
	errCh := make(chan error, 2)
	for _, hs := range []struct {
		name string
		s    *http.Server
	}{{"public", public}, {"admin", admin}} {
		go func() {
			log.Info("待ち受けを始めます", "listener", hs.name, "addr", hs.s.Addr)
			if err := hs.s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s（%s）: %w", hs.name, hs.s.Addr, err)
			}
		}()
	}

	var runErr error
	select {
	case runErr = <-errCh:
	case <-ctx.Done():
	}
	log.Info("停止します")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, hs := range []*http.Server{public, admin} {
		if err := hs.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warn("HTTP サーバーの停止でエラー", "addr", hs.Addr, "err", err)
		}
	}
	srv.Shutdown(shutdownCtx)
	// 送り残しの flush は、HTTP の停止に使った時間の残りの中で行う（graceful shutdown の全体を延ばさない）
	if err := telemetry.Shutdown(shutdownCtx); err != nil {
		log.Warn("OpenTelemetry の送り残しを送れませんでした", "err", err)
	}
	return runErr
}

func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func waitForDB(ctx context.Context, log *slog.Logger, ping func(context.Context) error) error {
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := ping(pctx)
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("DB に接続できません: %w", err)
		}
		log.Warn("DB への接続を待っています", "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func cleanupLoop(ctx context.Context, log *slog.Logger, st *store.Store, policy store.CleanupPolicy) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cctx, cancel := context.WithTimeout(ctx, time.Minute)
			if err := st.Cleanup(cctx, time.Now(), policy); err != nil {
				log.Warn("古い記録の削除に失敗しました", "err", err)
			}
			cancel()
		}
	}
}
