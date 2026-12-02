// devmock は auth（OIDC と管理 API）/ tenant / notifier の偽物を 1 つのポートで動かす（開発と画面の撮影用）。
// HaaS の haas-tenant と haas-control の偽物は、同じポートの /haas の下で動かす（TENANT_URL と CONTROL_URL に http://<addr>/haas を渡す）。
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

// HaaS の開発用のダミー値。
var DevHaaSTokens = fakeupstream.HaaSTokens{User: "dev-haas-user", Admin: "dev-haas-admin",
	ControlUser: "dev-haas-control-user", ControlAdmin: "dev-haas-control-admin"}

const (
	devUserSecret  = "dev-user-portal-secret"
	devAdminSecret = "dev-admin-portal-secret"
	devHaaSSecret  = "dev-haas-user-portal-secret"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18510", "待ち受けるアドレス")
	issuer := flag.String("issuer", "", "OIDC の issuer（省略時は http://<addr>）")
	base := flag.String("base-domain", "naas.iikanzi.com", "BASE_DOMAIN")
	userPortal := flag.String("user-portal", "http://127.0.0.1:18501", "利用者ポータルの公開 URL")
	adminPortal := flag.String("admin-portal", "http://127.0.0.1:18502", "管理者ポータルの公開 URL")
	haasPortal := flag.String("haas-portal", "http://127.0.0.1:18503", "HaaS の利用者ポータルの公開 URL")
	haasBase := flag.String("haas-base-domain", "haas.iikanzi.com", "HaaS の BASE_DOMAIN")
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
	f.SeedHaaSClient(*haasPortal, devHaaSSecret)

	h := fakeupstream.NewHaaS(DevHaaSTokens, *haasBase)
	h.Advance = *advance
	h.MaxTotal = *maxTotal
	h.Seed()
	mux := http.NewServeMux()
	mux.Handle("/haas/", http.StripPrefix("/haas", h))
	mux.HandleFunc("POST /_fake/haas/reset", func(w http.ResponseWriter, r *http.Request) {
		h.Reset()
		w.WriteHeader(204)
	})
	// 撮影用：運営用の API キーが無効になった状態を作る（作り直しで直る）
	mux.HandleFunc("POST /_fake/haas/operator_key", func(w http.ResponseWriter, r *http.Request) {
		h.Mu(func() { h.OperatorKeyRejected[r.URL.Query().Get("id")] = true })
		w.WriteHeader(204)
	})
	// 撮影用：いま再起動したことにする（続けて再起動しようとした画面を作る）
	mux.HandleFunc("POST /_fake/haas/restarted", func(w http.ResponseWriter, r *http.Request) {
		h.MarkRestarted(r.URL.Query().Get("id"), time.Now())
		w.WriteHeader(204)
	})
	mux.Handle("/", f)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	log.Info("devmock listening", "addr", *addr, "issuer", *issuer, "advance", advance.String())
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
