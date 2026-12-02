# portal（user-portal、admin-portal、haas-user-portal、site-portal）
GO ?= go
MOCK_ADDR ?= 127.0.0.1:18510
USER_ADDR ?= 127.0.0.1:18501
ADMIN_ADDR ?= 127.0.0.1:18502
HAAS_ADDR ?= 127.0.0.1:18503
SITE_ADDR ?= 127.0.0.1:18505
ADVANCE ?= 20s
# 開発用のダミー値（devmock の DevTokens と同じ。本番では使わない）
DEV_COMMON = TENANT_URL=http://$(MOCK_ADDR) OIDC_ISSUER=http://$(MOCK_ADDR) \
	SESSION_KEY=dev-session-key-not-for-production-0123456789 BASE_DOMAIN=naas.iikanzi.com COOKIE_SECURE=false \
	SUPPORT_EMAIL=naas-admin@iikanzi.com
DEV_USER = $(DEV_COMMON) LISTEN_ADDR=$(USER_ADDR) PUBLIC_URL=http://$(USER_ADDR) TENANT_API_TOKEN=dev-tenant-user \
	OIDC_CLIENT_ID=naas-user-portal OIDC_CLIENT_SECRET=dev-user-portal-secret
DEV_ADMIN = $(DEV_COMMON) LISTEN_ADDR=$(ADMIN_ADDR) PUBLIC_URL=http://$(ADMIN_ADDR) TENANT_API_TOKEN=dev-tenant-admin \
	OIDC_CLIENT_ID=naas-admin-portal OIDC_CLIENT_SECRET=dev-admin-portal-secret \
	AUTH_ADMIN_URL=http://$(MOCK_ADDR) AUTH_ADMIN_TOKEN=dev-auth-admin NOTIFIER_URL=http://$(MOCK_ADDR) NOTIFIER_API_TOKEN=dev-notifier \
	HAAS_TENANT_URL=http://$(MOCK_ADDR)/haas HAAS_TENANT_API_TOKEN=dev-haas-admin HAAS_CONTROL_URL=http://$(MOCK_ADDR)/haas \
	HAAS_CONTROL_API_TOKEN=dev-haas-control-admin
# haas-user-portal（devmock は haas-tenant と haas-control の偽物を /haas の下で動かす）
DEV_HAAS = TENANT_URL=http://$(MOCK_ADDR)/haas CONTROL_URL=http://$(MOCK_ADDR)/haas OIDC_ISSUER=http://$(MOCK_ADDR) \
	SESSION_KEY=dev-haas-session-key-not-for-production-01234 BASE_DOMAIN=haas.iikanzi.com COOKIE_SECURE=false \
	SUPPORT_EMAIL=haas-admin@iikanzi.com LISTEN_ADDR=$(HAAS_ADDR) PUBLIC_URL=http://$(HAAS_ADDR) TENANT_API_TOKEN=dev-haas-user CONTROL_API_TOKEN=dev-haas-control-user \
	OIDC_CLIENT_ID=haas-user-portal OIDC_CLIENT_SECRET=dev-haas-user-portal-secret
# site-portal（リンクを並べるだけ。リンク先は手元の 3 つのポータルと devmock の OIDC）
DEV_SITE = LISTEN_ADDR=$(SITE_ADDR) PUBLIC_URL=http://$(SITE_ADDR) USER_PORTAL_URL=http://$(USER_ADDR) \
	HAAS_USER_PORTAL_URL=http://$(HAAS_ADDR) ID_URL=http://$(MOCK_ADDR) SUPPORT_EMAIL=naas-admin@iikanzi.com

.PHONY: test vet build dev screenshots images vulncheck integration

test: vet
	$(GO) test ./...

vet:
	$(GO) vet ./...

build:
	$(GO) build ./...

# 標準ライブラリと依存の既知の脆弱性を調べる
vulncheck:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

# 偽の上流（devmock。OIDC と HaaS の偽物を含む）と 3 つのポータルを起動する。Ctrl-C で全部止まる。
#   利用者 http://127.0.0.1:18501   管理者 http://127.0.0.1:18502   HaaS の利用者 http://127.0.0.1:18503
#   入口（site-portal）http://127.0.0.1:18505
# ログインでは、見本の利用者を選ぶ画面が出る（佐藤さんは利用者、NaaS 運営は管理者）。
# 操作したインスタンスは ADVANCE ごとに次の状態へ進む（ADVANCE=0 で止める）。
dev:
	@trap 'kill 0' INT TERM; \
	$(GO) run ./devmock -addr $(MOCK_ADDR) -advance $(ADVANCE) -user-portal http://$(USER_ADDR) -admin-portal http://$(ADMIN_ADDR) -haas-portal http://$(HAAS_ADDR) & \
	$(DEV_USER) $(GO) run ./cmd/user-portal & \
	$(DEV_ADMIN) $(GO) run ./cmd/admin-portal & \
	$(DEV_HAAS) $(GO) run ./cmd/haas-user-portal & \
	$(DEV_SITE) $(GO) run ./cmd/site-portal & \
	wait

# 全画面を PC 幅（1440）とスマートフォン幅（390）、ライトとダークで撮り、visual/screenshots/ に保存する。
# devmock と 2 つのポータルは shoot.mjs が起動して、終わったら止める。
screenshots:
	cd visual && npm install --no-audit --no-fund && node shoot.mjs

# auth の実物、MySQL、Mailpit、notifier と 2 つのポータルを独自のコンテナで起動し、ブラウザーで結合を確かめる。
# 終わったら片付ける（KEEP=1 で残す）。詳しくは visual/integration.mjs。
integration:
	cd visual && npm install --no-audit --no-fund && node integration.mjs $(if $(KEEP),--keep,)

# 4 つのイメージを組む。
PLATFORMS ?= linux/amd64,linux/arm64
images:
	docker buildx build --platform $(PLATFORMS) --target user-portal -t naas-user-portal:dev .
	docker buildx build --platform $(PLATFORMS) --target admin-portal -t naas-admin-portal:dev .
	docker buildx build --platform $(PLATFORMS) --target haas-user-portal -t haas-user-portal:dev .
	docker buildx build --platform $(PLATFORMS) --target site-portal -t naas-site-portal:dev .
