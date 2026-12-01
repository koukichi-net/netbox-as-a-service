// notifier はメールの文面を組み立てて送り、再送を管理する。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/api"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/config"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/mailer"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/render"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/store"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/telemetry"
	"github.com/koukichi-net/netbox-as-a-service/services/notifier/internal/worker"
)

func main() {
	// distroless にはシェルがないので、コンテナのヘルスチェック用に自分で /healthz を叩く
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	base := slog.NewJSONHandler(os.Stdout, nil)
	// OpenTelemetry（OTEL_EXPORTER_OTLP_ENDPOINT が空なら何もしない）。DB を開く前に始める
	tel, telErr := telemetry.Setup(context.Background(), telemetry.Options{ServiceName: "naas-notifier", Logger: slog.New(base)})
	log := slog.New(tel.LogHandler(base))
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

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	for _, w := range cfg.Warnings {
		log.Warn(w)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(cfg.DBDSN)
	if err != nil {
		return err
	}
	defer db.Close()
	st := &store.Store{DB: db}

	// DB の起動を待ちながらマイグレーションを適用する
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := st.Migrate(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("マイグレーションに失敗しました: %w", err)
		}
		log.Warn("DB を待っています", "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}

	rnd, err := render.New()
	if err != nil {
		return err
	}
	smtpCfg := mailer.SMTPConfig{
		Host: cfg.SMTPHost, Port: cfg.SMTPPort, TLS: cfg.SMTPTLS,
		HeloName: cfg.SMTPHeloName, Timeout: cfg.SMTPTimeout,
	}
	wake := make(chan struct{}, 1)
	w := &worker.Worker{
		Queue:    st,
		Renderer: rnd,
		Send: func(ctx context.Context, from, to string, msg []byte) error {
			return mailer.Send(ctx, smtpCfg, from, to, msg)
		},
		From:         cfg.MailFrom,
		ProductFrom:  map[render.Product]*mail.Address{render.ProductHaaS: cfg.HaaSMailFrom},
		EnvelopeFrom: cfg.MailEnvelopeFrom,
		Retry:        cfg.RetryIntervals,
		Poll:         cfg.PollInterval,
		Lease:        config.ClaimLease,
		Wake:         wake,
		Log:          log.With("component", "worker"),
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		w.Run(ctx)
	}()
	janitor := &worker.Janitor{
		Store:               st,
		FailedDataRetention: cfg.FailedDataRetention,
		MessageRetention:    cfg.MessageRetention,
		Log:                 log.With("component", "janitor"),
	}
	go janitor.Run(ctx)

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: (&api.Server{
			Store: st, Renderer: rnd, Token: cfg.InternalAPIToken, ReadOnlyToken: cfg.ReadOnlyAPIToken,
			URLs: cfg.URLPolicy, HaaSURLs: cfg.HaaSURLPolicy, Log: log.With("component", "api"), Wake: wake,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("待ち受けを始めます", "addr", cfg.ListenAddr, "smtp", fmt.Sprintf("%s:%d", cfg.SMTPHost, cfg.SMTPPort))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	select {
	case <-ctx.Done():
	case err := <-errc:
		stop()
		<-workerDone
		return err
	}
	// 送信中の 1 通は SMTP_TIMEOUT まで待つ（compose の stop_grace_period はそれより長くする）
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	<-workerDone
	log.Info("停止しました")
	// 送り残しの flush は、HTTP の停止に使った時間の残りの中で行う（graceful shutdown の全体を延ばさない）
	if err := telemetry.Shutdown(shutdownCtx); err != nil {
		log.Warn("OpenTelemetry の送り残しを送れませんでした", "err", err)
	}
	return nil
}

func healthcheck() int {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" || addr[0] == ':' {
		addr = "127.0.0.1" + addr
		if addr == "127.0.0.1" {
			addr += ":8080"
		}
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + addr + "/healthz")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
