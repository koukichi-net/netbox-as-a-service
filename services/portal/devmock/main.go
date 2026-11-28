// devmock は auth（OIDC と管理 API）/ tenant / notifier の偽物を 1 つのポートで動かす（開発と画面の撮影用）。
//
//	go run ./devmock -addr 127.0.0.1:18510 -user-portal http://127.0.0.1:18501 -admin-portal http://127.0.0.1:18502
//
// ログインの画面の代わりに、見本の利用者を選ぶ画面を出す。佐藤さん（sato@example.net）は利用者、
// NaaS 運営（admin@naas.example）は管理者。トークンとクライアントの秘密は開発用のダミー値（Makefile の DEV_ENV と同じ）。
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/koukichi-net/netbox-as-a-service/services/portal/internal/fakeupstream"
)

// 開発用のダミー値（本番では使わない）。
var DevTokens = fakeupstream.Tokens{
	TenantUser: "dev-tenant-user", TenantAdmin: "dev-tenant-admin", AuthAdmin: "dev-auth-admin", Notifier: "dev-notifier",
}

const (
	devUserSecret  = "dev-user-portal-secret"
	devAdminSecret = "dev-admin-portal-secret"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18510", "待ち受けるアドレス")
	issuer := flag.String("issuer", "", "OIDC の issuer（省略時は http://<addr>）")
	base := flag.String("base-domain", "naas.iikanzi.com", "BASE_DOMAIN")
	userPortal := flag.String("user-portal", "http://127.0.0.1:18501", "利用者ポータルの公開 URL")
	adminPortal := flag.String("admin-portal", "http://127.0.0.1:18502", "管理者ポータルの公開 URL")
	advance := flag.Duration("advance", 0, "操作したインスタンスを次の状態へ進めるまでの時間（0 なら進めない）")
	maxTotal := flag.Int("max-total", 0, "全体のインスタンス数の上限（0 なら無制限）")
	flag.Parse()
	if *issuer == "" {
		*issuer = "http://" + *addr
	}

	f := fakeupstream.New(DevTokens, *base, *issuer)
	f.Advance = *advance
	f.MaxTotal = *maxTotal
	f.Seed()
	f.SeedClients(*userPortal, *adminPortal, devUserSecret, devAdminSecret)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	log.Info("devmock listening", "addr", *addr, "issuer", *issuer, "advance", advance.String())
	srv := &http.Server{Addr: *addr, Handler: f, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
