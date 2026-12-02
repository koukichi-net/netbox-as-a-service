// Package run は 2 つのバイナリに共通の起動処理。
package run

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/oidcrp"
	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/telemetry"
)

// tel は Logger で始めた OpenTelemetry の計装（Serve の終わりに flush する）。
var tel *telemetry.Telemetry

// otelServiceNames は OTEL_SERVICE_NAME が空のときの service.name。
var otelServiceNames = map[string]string{
	"user-portal": "naas-user-portal", "admin-portal": "naas-admin-portal", "haas-user-portal": "haas-user-portal",
	"site-portal": "naas-site-portal",
}

// Logger は JSON のログを標準出力に出す。OpenTelemetry の計装もここで始める
// （OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない。有効なら WARN 以上のログを OTLP にも送る）。
func Logger(service string) *slog.Logger {
	base := slog.NewJSONHandler(os.Stdout, nil)
	t, err := telemetry.Setup(context.Background(), telemetry.Options{
		ServiceName: otelServiceNames[service], Logger: slog.New(base).With("service", service),
	})
	tel = t
	log := slog.New(t.LogHandler(base)).With("service", service)
	if err != nil {
		log.Warn("OpenTelemetry を始められません。計装なしで続けます", "err", err)
	}
	return log
}

// HTTPClient は内部のサービスを呼ぶクライアント。peer は宛先のサービス名（トレースとメトリクスに使う）。
func HTTPClient(peer string) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: telemetry.Transport(peer, nil)}
}

// Serve は h を addr で待ち受け、SIGTERM で穏やかに止める。止めたあと、OpenTelemetry の送り残しを flush する（上限 5 秒）。
func Serve(log *slog.Logger, addr string, h http.Handler) error {
	defer func() {
		if err := tel.Shutdown(context.Background()); err != nil {
			log.Warn("OpenTelemetry の送り残しを送れませんでした", "err", err)
		}
	}()
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := srv.Shutdown(sctx)
	// 送り残しの flush は、HTTP の停止に使った 15 秒の残りの中で行う（graceful shutdown の全体を延ばさない）
	if ferr := telemetry.Shutdown(sctx); ferr != nil {
		log.Warn("OpenTelemetry の送り残しを送れませんでした", "err", ferr)
	}
	return err
}

// Healthcheck は `<バイナリ> healthcheck` で呼ばれたときに /healthz を確かめて終了する。
// distroless には curl がないため、コンテナのヘルスチェックに使う。
func Healthcheck() {
	if len(os.Args) < 2 || os.Args[1] != "healthcheck" {
		return
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		os.Exit(1)
	}
	os.Exit(0)
}

// OIDCConfig は設定から OIDC のクライアントの設定を作る。
func OIDCConfig(c *config.Config) oidcrp.Config {
	return oidcrp.Config{
		Issuer:       c.OIDCIssuer,
		InternalURL:  c.OIDCInternalURL,
		ClientID:     c.OIDCClientID,
		ClientSecret: c.OIDCClientSecret,
		RedirectURL:  c.OIDCRedirectURL,
		HTTPClient:   HTTPClient("auth"),
	}
}
