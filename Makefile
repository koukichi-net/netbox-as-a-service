# NaaS の起動と停止。共有基盤（platform/）と NaaS（直下）の 2 つの compose プロジェクトを順に動かす。
#   開発：platform-dev と naas-dev（127.0.0.1 だけに公開）
#   本番：platform と naas（サーバーの上で実行する）
# 設定は deploy/env/dev.env と deploy/env/prod.env（prod.env.example を写して作る）。

DEV_ENV  := deploy/env/dev.env
PROD_ENV := deploy/env/prod.env

DEV_PLATFORM  := docker compose -p platform-dev --env-file $(DEV_ENV) -f platform/compose.yaml -f platform/compose.dev.yaml
DEV           := docker compose -p naas-dev --env-file $(DEV_ENV) -f compose.yaml -f compose.dev.yaml
PROD_PLATFORM := docker compose -p platform --env-file $(PROD_ENV) -f platform/compose.yaml -f platform/compose.prod.yaml
PROD          := docker compose -p naas --env-file $(PROD_ENV) -f compose.yaml -f compose.prod.yaml

NETBOX_IMAGE ?= naas-netbox:current
# テナントの MCP サーバーのイメージ（provisioner が埋め込む 1 行のファイルが元になる）。最初の構築で Docker Hub から
# 取れずに失敗しないよう、起動のときに先に取っておく
MCP_IMAGE := $(shell cat services/provisioner/internal/stack/mcp-image.txt)

.PHONY: help netbox-image mcp-image dev-up dev-down dev-logs dev-reset prod-up prod-down prod-logs print-dns print-web-dns e2e \
	guard-dev guard-prod guard-edge

help: ## 使える操作の一覧
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | sed -e 's/:.*## /\t/'

netbox-image: ## プラグイン入りの NetBox イメージを組む（同じ土台とカタログなら組み直さない）
	$(MAKE) -C services/provisioner netbox-image

mcp-image: ## テナントの MCP サーバーのイメージを取る（手元にあれば何もしない）
	@test -n "$(MCP_IMAGE)" || { echo "エラー: services/provisioner/internal/stack/mcp-image.txt が読めません" >&2; exit 1; }
	@docker image inspect $(MCP_IMAGE) >/dev/null 2>&1 || docker pull $(MCP_IMAGE)

# 網 edge が IPv6 を持たない古い形で残っていれば止める。そのまま up すると、compose は網を作り直そうとして
# Traefik を止め、つながっているコンテナがあるので網を消せずに失敗する（Traefik は止まったままになる）
guard-edge:
	@if docker network inspect edge >/dev/null 2>&1 && \
	   [ "$$(docker network inspect -f '{{.EnableIPv6}}' edge)" != true ]; then \
	  echo "エラー: 網 edge に IPv6 がありません。いったん止めて網を作り直してから起動してください" >&2; \
	  echo "  開発：make dev-down → docker network rm edge（残っていれば）→ make dev-up" >&2; \
	  echo "  本番：docs/operations.md「IPv6 に切り替える」" >&2; exit 1; \
	fi

# ---- 開発 ----

# 開発用の操作を本番のホストで打っても本番に触れないよう、本番のコンテナかデータがあれば止める
guard-dev:
	@for p in naas platform; do \
	  if [ -n "$$(docker ps -aq --filter label=com.docker.compose.project=$$p)" ]; then \
	    echo "エラー: 本番のプロジェクト $$p のコンテナがあります。このホストでは dev-* を使えません" >&2; exit 1; \
	  fi; \
	done
	@if docker volume inspect naas_mysql-data >/dev/null 2>&1; then \
	  echo "エラー: 本番のデータ（ボリューム naas_mysql-data）があります。このホストでは dev-* を使えません" >&2; exit 1; \
	fi

dev-up: guard-dev guard-edge mcp-image ## 開発環境を起動する（platform-dev → naas-dev）
	deploy/gen-secrets.sh ./secrets/dev
	$(DEV_PLATFORM) up -d --wait
	$(DEV) up -d --build --wait
	@docker image inspect $(NETBOX_IMAGE) >/dev/null 2>&1 || \
	  echo "注意: $(NETBOX_IMAGE) がありません。テナントを構築するには make netbox-image を先に実行してください"

dev-down: guard-dev ## 開発環境を止める（データは残す。テナントは動いたまま）
	$(DEV) down
	$(DEV_PLATFORM) down

dev-logs: ## 開発環境のログを追う
	$(DEV_PLATFORM) logs -f --tail=50 & $(DEV) logs -f --tail=100; wait

dev-reset: guard-dev ## 開発環境をデータごと消す（開発のテナントも消す。ほかの試験のテナントには触れない）
	sh deploy/dev-reset-tenants.sh
	$(DEV) down -v --remove-orphans
	$(DEV_PLATFORM) down -v --remove-orphans

# ---- 本番（サーバーの上で実行する）----

# 開発環境が同じホストで動いていると、網とボリュームの名前がぶつかる
guard-prod:
	@for p in naas-dev platform-dev; do \
	  if [ -n "$$(docker ps -q --filter label=com.docker.compose.project=$$p)" ]; then \
	    echo "エラー: 開発環境（$$p）が動いています。make dev-down で止めてから実行してください" >&2; exit 1; \
	  fi; \
	done
	@test -f $(PROD_ENV) || { echo "エラー: $(PROD_ENV) がありません（$(PROD_ENV).example を写して作る）" >&2; exit 1; }

prod-up: guard-prod guard-edge mcp-image ## 本番を起動・更新する（MCP サーバーと NetBox のイメージ → 秘密 → platform → naas）
	@test -s secrets/cf_dns_api_token || { echo "エラー: secrets/cf_dns_api_token がありません（docs/operations.md）" >&2; exit 1; }
	@docker image inspect $(NETBOX_IMAGE) >/dev/null 2>&1 || $(MAKE) netbox-image
	deploy/gen-secrets.sh ./secrets
	$(PROD_PLATFORM) up -d --build --wait
	$(PROD) up -d --build --wait
	@test -f /etc/systemd/system/naas-tailscale-cert.timer || \
	  echo "注意: 管理者ポータルの証明書の仕組みが入っていません（sudo deploy/tailscale-cert.sh install。docs/operations.md 1.3）"

prod-down: guard-prod ## 本番を止める（naas → platform。データとテナントは残す）
	$(PROD) down
	$(PROD_PLATFORM) down

prod-logs: guard-prod ## 本番のログを追う
	$(PROD_PLATFORM) logs -f --tail=50 & $(PROD) logs -f --tail=100; wait

print-dns: guard-prod ## メールのために登録する DNS レコードを表示する
	$(PROD_PLATFORM) exec mailserver print-dns

# 値は prod.env の PUBLIC_IP、PUBLIC_IPV6、BASE_DOMAIN、ID_HOST（Cloudflare ではどれも DNS only にする）
print-web-dns: ## 入口（利用者、ID 基盤、テナント）のために登録する DNS レコード（A と AAAA）を表示する
	@test -f $(PROD_ENV) || { echo "エラー: $(PROD_ENV) がありません（$(PROD_ENV).example を写して作る）" >&2; exit 1; }
	@v() { sed -n "s/^$$1=//p" $(PROD_ENV) | tail -n 1; }; \
	ip4=$$(v PUBLIC_IP); ip6=$$(v PUBLIC_IPV6); base=$$(v BASE_DOMAIN); id=$$(v ID_HOST); \
	for n in "$$base" "*.$$base" "$$id"; do \
	  printf '%s\tA\t%s\n' "$$n" "$$ip4"; \
	  if [ -n "$$ip6" ]; then printf '%s\tAAAA\t%s\n' "$$n" "$$ip6"; fi; \
	done

# ---- 試験 ----

e2e: ## 開発環境に対して結合試験を流す（先に make netbox-image と make dev-up）
	cd e2e && npm ci && npx playwright install chromium && npx playwright test
