# NaaS と HaaS の起動と停止。共有基盤（platform/）と NaaS（直下。HaaS のサービスも同じプロジェクト）の
# 2 つの compose プロジェクトを順に動かす。
#   開発：platform-dev と naas-dev（127.0.0.1 だけに公開）
#   本番：platform と naas（サーバーの上で実行する）
# 設定は deploy/env/dev.env と deploy/env/prod.env（prod.env.example を写して作る）。

DEV_ENV  := deploy/env/dev.env
PROD_ENV := deploy/env/prod.env

# OpenTelemetry（docs/otel-design.md、docs/operations.md 8 章）。OTEL_ENABLED は true か false（既定 false）。
# make の引数か環境変数（make dev-up OTEL_ENABLED=true）があればそれを、なければ env ファイルの値を使う。
# true のとき：naas にプロファイル otel を付けて otel-collector を起動し、Go のサービスに送り先（OTEL_COLLECTOR_URL）を渡し、
# platform に platform/compose.otel.yaml を重ねて Traefik のメトリクスを送る。false のときは送り先を空にする（何も送らない）
env_value = $(shell sed -n 's/^$(2)=//p' $(1) 2>/dev/null | tail -n 1)
DEV_OTEL  := $(or $(OTEL_ENABLED),$(call env_value,$(DEV_ENV),OTEL_ENABLED),false)
PROD_OTEL := $(or $(OTEL_ENABLED),$(call env_value,$(PROD_ENV),OTEL_ENABLED),false)
# Collector の設定の cksum（compose.yaml の otel-collector のラベル）。設定のファイルが変わったときだけ Collector が作り直される
OTEL_CONFIG_HASH := $(shell cat deploy/otel/*.yaml 2>/dev/null | cksum | cut -d' ' -f1)
otel_url      = OTEL_COLLECTOR_URL=$(if $(filter true,$(1)),http://otel-collector:4318) OTEL_CONFIG_HASH=$(OTEL_CONFIG_HASH)
otel_profile  = $(if $(filter true,$(1)),--profile otel)
otel_platform = $(if $(filter true,$(1)),-f platform/compose.otel.yaml)

DEV_PLATFORM  := docker compose -p platform-dev --env-file $(DEV_ENV) -f platform/compose.yaml -f platform/compose.dev.yaml $(call otel_platform,$(DEV_OTEL))
DEV           := $(call otel_url,$(DEV_OTEL)) docker compose -p naas-dev --env-file $(DEV_ENV) -f compose.yaml -f compose.dev.yaml $(call otel_profile,$(DEV_OTEL))
PROD_PLATFORM := docker compose -p platform --env-file $(PROD_ENV) -f platform/compose.yaml -f platform/compose.prod.yaml $(call otel_platform,$(PROD_OTEL))
PROD          := $(call otel_url,$(PROD_OTEL)) docker compose -p naas --env-file $(PROD_ENV) -f compose.yaml -f compose.prod.yaml $(call otel_profile,$(PROD_OTEL))

# OTEL_ENABLED を false に戻したとき、前に起動した Collector が残っていれば消す（プロファイルを付けない up では止まらない）。
# $(1)=プロジェクト $(2)=OTEL_ENABLED の値 $(3)=compose のコマンド $(4)=消すサービス
otel_cleanup = if [ "$(2)" != true ] && [ -n "$$(docker ps -aq --filter label=com.docker.compose.project=$(1) \
  --filter label=com.docker.compose.service=otel-collector)" ]; then $(3) --profile otel rm -sf $(4); fi

NETBOX_IMAGE ?= naas-netbox:current
# テナントの MCP サーバーのイメージ（provisioner が埋め込む 1 行のファイルが元になる）。最初の構築で Docker Hub から
# 取れずに失敗しないよう、起動のときに先に取っておく
MCP_IMAGE := $(shell cat services/provisioner/internal/stack/mcp-image.txt)
# HaaS のテナントの Headscale のイメージ（haas-provisioner が埋め込む 1 行のファイルが元になる）。同じく先に取っておく
HEADSCALE_IMAGE_FILE := services/haas-provisioner/internal/stack/headscale-image.txt
HEADSCALE_IMAGE := $(shell cat $(HEADSCALE_IMAGE_FILE) 2>/dev/null)
# MySQL の DB とユーザーを足す（あれば何もしない）。データが空でなくても新しい DB を足せるよう、起動のたびに流す。
# スクリプトは標準入力で渡す（作業ツリーのファイルのモードによらず、コンテナの mysql ユーザーが読めるように）
DB_INIT := deploy/mysql/init/01-databases.sh

.PHONY: help netbox-image mcp-image headscale-image dev-up dev-down dev-logs dev-reset prod-up prod-down prod-logs print-dns \
	print-web-dns e2e e2e-fast e2e-slow e2e-deps guard-dev guard-dev-running guard-netbox-image guard-prod guard-edge guard-firewall \
	guard-prod-config guard-otel-dev guard-otel-prod check-telemetry check-shared check-traefik test test-tsc

help: ## 使える操作の一覧
	@grep -E '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | sed -e 's/:.*## /\t/'

netbox-image: ## プラグイン入りの NetBox イメージを組む（同じ土台とカタログなら組み直さない）
	$(MAKE) -C services/provisioner netbox-image

mcp-image: ## テナントの MCP サーバーのイメージを取る（手元にあれば何もしない）
	@test -n "$(MCP_IMAGE)" || { echo "エラー: services/provisioner/internal/stack/mcp-image.txt が読めません" >&2; exit 1; }
	@docker image inspect $(MCP_IMAGE) >/dev/null 2>&1 || docker pull $(MCP_IMAGE)

headscale-image: ## HaaS のテナントの Headscale のイメージを取る（手元にあれば何もしない）
	@test -n "$(HEADSCALE_IMAGE)" || { echo "エラー: $(HEADSCALE_IMAGE_FILE) が読めません（haas-provisioner が持つ 1 行のファイル。イメージ名@digest）" >&2; exit 1; }
	@docker image inspect $(HEADSCALE_IMAGE) >/dev/null 2>&1 || docker pull $(HEADSCALE_IMAGE)

# 計装の共通部分（internal/telemetry）は、ほかのモジュールを import しない決まりのため、各モジュールに同じものを置いている
# （docs/otel-design.md 3.1）。1 つだけ直して食い違ったまま配備しないよう、中身が同じことを確かめる（_test.go も含む）
TELEMETRY_MODULES := auth tenant notifier provisioner portal haas-tenant haas-provisioner haas-control

check-telemetry: ## 各サービスの internal/telemetry の中身が同じことを確かめる
	@ref=services/$(firstword $(TELEMETRY_MODULES))/internal/telemetry; \
	test -d "$$ref" || { echo "エラー: $$ref がありません" >&2; exit 1; }; \
	bad=0; for m in $(wordlist 2,99,$(TELEMETRY_MODULES)); do \
	  if ! diff -r "$$ref" "services/$$m/internal/telemetry" >/dev/null 2>&1; then \
	    echo "エラー: services/$$m/internal/telemetry が $$ref と違います" >&2; \
	    diff -rq "$$ref" "services/$$m/internal/telemetry" >&2 || true; bad=1; \
	  fi; \
	done; \
	[ "$$bad" = 0 ] || { echo "  同じ中身にそろえてから実行してください（片方を直したら全部に写す）" >&2; exit 1; }

# 構築ジョブのログの部品（docs/job-log-design.md）と、インスタンスの再起動（ジョブの種類 restart）の部品のうち、
# NaaS と HaaS の 2 つのモジュールに同じ中身で置いているもの。
# モジュールをまたいで import しない決まりのため写しを置いている。import に書くモジュールのパス（services/haas-tenant/ と
# services/tenant/、services/haas-provisioner/ と services/provisioner/）だけは違ってよいので、HaaS 側のパスを NaaS 側に
# 読み替えてから比べる（joblogs.go は state と textutil を import するため、このままでは同一にできない）。
# 対象を足すときは、モジュールの中の同じパスに置くものは SHARED_TENANT_FILES か SHARED_PROVISIONER_FILES に、
# 名前の違うもの（マイグレーションなど）は SHARED_FILES_EXTRA に「NaaS 側:HaaS 側」の組で、ディレクトリごとなら
# SHARED_DIRS に足す（中のファイルを全部、_test.go も含めて同じ名前どうしで比べる）
SHARED_TENANT_FILES := \
	internal/textutil/line.go internal/textutil/line_test.go \
	internal/service/joblogs.go internal/service/joblogs_test.go \
	internal/httpapi/joblogs.go \
	internal/integration/joblogs_test.go \
	internal/service/restart.go
SHARED_PROVISIONER_FILES := \
	internal/dockercli/output.go internal/dockercli/output_test.go \
	internal/worker/joblog_shared.go internal/worker/joblog_follow_test.go \
	internal/dockercli/restart.go internal/dockercli/restart_test.go \
	internal/worker/restart_shared.go
SHARED_FILES_EXTRA := \
	tenant/internal/db/migrations/008_job_runs.sql:haas-tenant/internal/db/migrations/004_job_runs.sql \
	tenant/internal/db/migrations/009_job_type_restart.sql:haas-tenant/internal/db/migrations/005_job_type_restart.sql
SHARED_DIRS := provisioner/internal/joblog:haas-provisioner/internal/joblog
SHARED_FILES := $(foreach f,$(SHARED_TENANT_FILES),tenant/$(f):haas-tenant/$(f)) \
	$(foreach f,$(SHARED_PROVISIONER_FILES),provisioner/$(f):haas-provisioner/$(f)) $(SHARED_FILES_EXTRA)

check-shared: ## NaaS と HaaS のモジュールに写して置いている部品（ジョブのログ）の中身が同じことを確かめる
	@bad=0; pairs="$(SHARED_FILES)"; \
	for d in $(SHARED_DIRS); do a=services/$${d%%:*}; b=services/$${d#*:}; \
	  if [ ! -d "$$a" ] || [ ! -d "$$b" ]; then echo "エラー: $$a か $$b がありません" >&2; bad=1; continue; fi; \
	  for f in $$( (ls "$$a"; ls "$$b") | sort -u); do pairs="$$pairs $${d%%:*}/$$f:$${d#*:}/$$f"; done; \
	done; \
	for p in $$pairs; do a=services/$${p%%:*}; b=services/$${p#*:}; \
	  if [ ! -f "$$a" ] || [ ! -f "$$b" ]; then echo "エラー: $$a か $$b がありません" >&2; bad=1; continue; fi; \
	  if ! sed -e 's#services/haas-tenant/#services/tenant/#g' -e 's#services/haas-provisioner/#services/provisioner/#g' "$$b" | \
	      diff -q "$$a" - >/dev/null; then \
	    echo "エラー: $$b が $$a と違います（モジュールのパスは読み替えて比べています）" >&2; bad=1; \
	  fi; \
	done; \
	[ "$$bad" = 0 ] || { echo "  同じ中身にそろえてから実行してください（片方を直したらもう片方に写す）" >&2; exit 1; }

check-traefik: ## Traefik の管理ページ（api@internal）が admin の入口だけにあり、ログインと CSP が付き、insecure と余計なポートが無いことを確かめる
	@sh deploy/traefik/check.sh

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

# 開発の Collector は New Relic に送らない（標準出力とファイル）ので、ライセンスキーは要らない
guard-otel-dev:
	@case "$(DEV_OTEL)" in true|false) ;; *) echo "エラー: OTEL_ENABLED は true か false にしてください（いまは $(DEV_OTEL)）" >&2; exit 1 ;; esac

dev-up: guard-dev guard-otel-dev check-telemetry check-shared check-traefik guard-edge mcp-image headscale-image ## 開発環境を起動する（platform-dev → naas-dev。OTEL_ENABLED=true で Collector も。make dev-down が止めたテナントも起動し直す）
	deploy/gen-secrets.sh ./secrets/dev
	$(DEV_PLATFORM) up -d --wait
	$(DEV) up -d --wait mysql
	$(DEV) exec -T mysql sh -s < $(DB_INIT)
	$(DEV) up -d --build --wait
	@$(call otel_cleanup,naas-dev,$(DEV_OTEL),$(DEV),otel-collector otel-output-init)
	@sh deploy/dev-tenants.sh start
	@docker image inspect $(NETBOX_IMAGE) >/dev/null 2>&1 || \
	  echo "注意: $(NETBOX_IMAGE) がありません。テナントを構築するには make netbox-image を先に実行してください"

# 止めるだけで、ボリュームとデータは消さない（down -v はしない）。
# 1. naas-dev を down する。OTEL_ENABLED=true で起動した otel-collector も止めるよう、プロファイル otel を常に付ける。
#    provisioner を先に止めるのは、残っている構築・削除のジョブが、このあと止めるテナントを起こし直さないようにするため
# 2. 開発のテナント（naas-t-*、haas-t-*。見分け方は deploy/dev-tenants.sh）を docker stop で止め、止めたものを
#    .make/dev-stopped-tenants に記録する（次の make dev-up が起動し直す）。前から止まっていたテナントはそのまま
# 3. E2E が残した Tailscale のクライアントと中継のコンテナ（ラベル io.naas.e2e。途中で落ちた試験の残り）を止める
# 4. platform-dev を down する（網 naas-tenant-edge / haas-tenant-edge はここで消えるので、2 の見分けにはまだ使える）
DEV_DOWN := $(call otel_url,$(DEV_OTEL)) docker compose -p naas-dev --env-file $(DEV_ENV) -f compose.yaml -f compose.dev.yaml --profile otel

dev-down: guard-dev ## 開発環境を止める（otel-collector と開発のテナントも止める。データは残し、テナントは次の make dev-up で起動し直す）
	@# 先に naas-dev を down して provisioner を止める（残っている構築・削除のジョブが、止めたテナントを
	@# compose up で起こし直さないように）。網 naas-tenant-edge / haas-tenant-edge は platform-dev のものなので、
	@# テナントを見分けるときにはまだある
	$(DEV_DOWN) down
	@sh deploy/dev-tenants.sh stop
	@c=$$(docker ps -q --filter label=io.naas.e2e); [ -z "$$c" ] || docker stop $$c >/dev/null
	$(DEV_PLATFORM) down

dev-logs: ## 開発環境のログを追う
	$(DEV_PLATFORM) logs -f --tail=50 & $(DEV) logs -f --tail=100; wait

dev-reset: guard-dev ## 開発環境をデータごと消す（NaaS と HaaS の開発のテナントも消す。ほかの試験のテナントには触れない）
	sh deploy/dev-reset-tenants.sh
	$(DEV) down -v --remove-orphans
	$(DEV_PLATFORM) down -v --remove-orphans

# ---- 本番（サーバーの上で実行する）----

# 開発環境が同じホストで動いていると、網とボリュームの名前がぶつかる
guard-prod:
	@for p in naas-dev platform-dev; do \
	  if [ -n "$$(docker ps -q --filter label=com.docker.compose.project=$$p)" ]; then \
	    echo "エラー: 開発環境（$${p}）が動いています。make dev-down で止めてから実行してください" >&2; exit 1; \
	  fi; \
	done
	@test -f $(PROD_ENV) || { echo "エラー: $(PROD_ENV) がありません（$(PROD_ENV).example を写して作る）" >&2; exit 1; }

# ホストのファイアウォール（deploy/firewall.sh）が入っていないか古ければ止める。HaaS のテナントの網
# （198.18.32.0/20、haas-tenant-edge）を絞る規則は、firewall.sh を入れ直すまで効かないため（docs/operations.md 7 章）。
# 入れ直したら比べ直す。どうしても先に起動するときだけ SKIP_FIREWALL_CHECK=1 を付ける
# 規則が実際に入っているかは、sudo なしで見られる systemd のユニットの状態で確かめる（チェーンを見るには root が要る）。
# systemctl が無いホストでは確かめられないことを出して続ける
guard-firewall:
	@if [ "$(SKIP_FIREWALL_CHECK)" = 1 ]; then echo "注意: SKIP_FIREWALL_CHECK=1 のため、ファイアウォールを確かめません" >&2; exit 0; fi; \
	if ! cmp -s deploy/firewall.sh /usr/local/sbin/naas-firewall; then \
	  echo "エラー: 入っているファイアウォール（/usr/local/sbin/naas-firewall）が deploy/firewall.sh と違うか、入っていません" >&2; \
	  echo "  sudo deploy/firewall.sh install で入れ直してから実行してください（docs/operations.md 1.4）" >&2; exit 1; \
	fi; \
	if ! command -v systemctl >/dev/null 2>&1; then \
	  echo "注意: systemctl が無いので、ファイアウォールの規則が入っているかを確かめられません（sudo deploy/firewall.sh status で見てください）" >&2; \
	elif ! systemctl is-active --quiet naas-firewall.service; then \
	  echo "エラー: naas-firewall.service が動いていません（規則が入っていない）。sudo deploy/firewall.sh install で入れ直してください" >&2; \
	  echo "  状態は systemctl status naas-firewall.service で見られます" >&2; exit 1; \
	fi

# 設定（prod.env）の不足を、何も変える前（Traefik や mysql を作り直す前）に見つける。platform と naas の両方で変数を展開してみる
guard-prod-config:
	@$(PROD_PLATFORM) config -q || { echo "エラー: platform の設定が足りません（prod.env。上の表示を見て足す。docs/operations.md 2 章）" >&2; exit 1; }
	@$(PROD) config -q || { echo "エラー: naas の設定が足りません（prod.env。上の表示を見て足す。docs/operations.md 2 章）" >&2; exit 1; }

# OTEL_ENABLED=true のときは New Relic のライセンスキー（運営者が置く。docs/operations.md 8.1）が要る。
# コンテナの中の Collector（uid 10001）が読めるよう、ファイルはほかの利用者にも読める 0644 にする（保護は secrets/ の 0700）。
# 続けて、本番用の Collector の設定（config.yaml + exporters.prod.yaml）を、compose.yaml と同じイメージの validate で検査する
# （キーのファイルは実物を読み取り専用で渡す。validate はヘッダーの値を出さない。網なし、ルートは読み取り専用）。
# サービスを作り直す前に止まるよう、prod-up の最初のほうで流す
OTEL_IMAGE := $(shell sed -n 's/^ *image: *\(otel\/opentelemetry-collector-contrib:[^ ]*\).*/\1/p' compose.yaml | head -n 1)
otel_validate_prod = docker run --rm --network none --read-only --user 10001:10001 \
  -e OTEL_TRACE_SAMPLE_PERCENT="$(or $(call env_value,$(PROD_ENV),OTEL_TRACE_SAMPLE_PERCENT),5)" -e OTEL_DEPLOYMENT_ENVIRONMENT=prod \
  -v "$(CURDIR)/deploy/otel:/etc/otelcol:ro" -v "$(CURDIR)/secrets/newrelic_license_key:/run/secrets/newrelic_license_key:ro" \
  -v /proc/stat:/hostfs/proc/stat:ro \
  $(OTEL_IMAGE) validate --config=file:/etc/otelcol/config.yaml --config=file:/etc/otelcol/exporters.prod.yaml

guard-otel-prod:
	@case "$(PROD_OTEL)" in true|false) ;; *) echo "エラー: OTEL_ENABLED は true か false にしてください（いまは $(PROD_OTEL)）" >&2; exit 1 ;; esac
	@if [ "$(PROD_OTEL)" = true ]; then \
	  test -s secrets/newrelic_license_key || { echo "エラー: OTEL_ENABLED=true ですが secrets/newrelic_license_key がありません（docs/operations.md 8.1）" >&2; exit 1; }; \
	  [ -n "$$(find secrets/newrelic_license_key -perm -004)" ] || { \
	    echo "エラー: secrets/newrelic_license_key を Collector が読めません。chmod 644 secrets/newrelic_license_key（docs/operations.md 8.1）" >&2; exit 1; }; \
	  [ "$$(tr -d '\r\n' < secrets/newrelic_license_key | wc -c)" -eq "$$(wc -c < secrets/newrelic_license_key)" ] || { \
	    echo "エラー: secrets/newrelic_license_key に改行が入っています。Collector はヘッダーの値として送れず、送信がすべて失敗します。改行なしで置き直す（docs/operations.md 8.1）" >&2; exit 1; }; \
	  test -n "$(OTEL_IMAGE)" || { echo "エラー: compose.yaml から Collector のイメージ名を読めません" >&2; exit 1; }; \
	  $(otel_validate_prod) || { echo "エラー: 本番用の Collector の設定（deploy/otel/config.yaml、exporters.prod.yaml）が通りません。上の表示を見て直す" >&2; exit 1; }; \
	fi

prod-up: guard-prod guard-otel-prod check-telemetry check-shared check-traefik guard-prod-config guard-edge guard-firewall mcp-image headscale-image ## 本番を起動・更新する（イメージ → 秘密 → platform → MySQL の DB → naas）
	@test -s secrets/cf_dns_api_token || { echo "エラー: secrets/cf_dns_api_token がありません（docs/operations.md）" >&2; exit 1; }
	@docker image inspect $(NETBOX_IMAGE) >/dev/null 2>&1 || $(MAKE) netbox-image
	deploy/gen-secrets.sh ./secrets
	$(PROD_PLATFORM) up -d --build --wait
	$(PROD) up -d --wait mysql
	$(PROD) exec -T mysql sh -s < $(DB_INIT)
	$(PROD) up -d --build --wait
	@$(call otel_cleanup,naas,$(PROD_OTEL),$(PROD),otel-collector)
	@test -f /etc/systemd/system/naas-tailscale-cert.timer || \
	  echo "注意: 管理者ポータルの証明書の仕組みが入っていません（sudo deploy/tailscale-cert.sh install。docs/operations.md 1.3）"

prod-down: guard-prod ## 本番を止める（naas → platform。データとテナントは残す）
	$(PROD) down
	$(PROD_PLATFORM) down

prod-logs: guard-prod ## 本番のログを追う
	$(PROD_PLATFORM) logs -f --tail=50 & $(PROD) logs -f --tail=100; wait

print-dns: guard-prod ## メールのために登録する DNS レコードを表示する
	$(PROD_PLATFORM) exec mailserver print-dns

# 値は prod.env の PUBLIC_IP、PUBLIC_IPV6、BASE_DOMAIN、ID_HOST、HAAS_BASE_DOMAIN、SITE_HOST（Cloudflare ではどれも DNS only にする）。
# www.SITE_HOST は、A と AAAA の代わりに SITE_HOST への CNAME でもよい（docs/operations.md 1.5）
print-web-dns: ## 入口（利用者、ID 基盤、テナント、HaaS、ドメインの頂点とその www）のために登録する DNS レコード（A と AAAA）を表示する
	@test -f $(PROD_ENV) || { echo "エラー: $(PROD_ENV) がありません（$(PROD_ENV).example を写して作る）" >&2; exit 1; }
	@v() { sed -n "s/^$$1=//p" $(PROD_ENV) | tail -n 1; }; \
	ip4=$$(v PUBLIC_IP); ip6=$$(v PUBLIC_IPV6); base=$$(v BASE_DOMAIN); id=$$(v ID_HOST); haas=$$(v HAAS_BASE_DOMAIN); \
	site=$$(v SITE_HOST); \
	for n in "$$base" "*.$$base" "$$id" $${haas:+"$$haas" "*.$$haas"} $${site:+"$$site" "www.$$site"}; do \
	  printf '%s\tA\t%s\n' "$$n" "$$ip4"; \
	  if [ -n "$$ip6" ]; then printf '%s\tAAAA\t%s\n' "$$n" "$$ip6"; fi; \
	done

# ---- 試験 ----
# いつ何を流すかは docs/operations.md 9 章。ふだんは make test と make e2e-fast、コミットの前に make e2e、終わったら make dev-down。

# ---- 単体試験と検査（make test）----
# services/ の Go の全モジュール（go.mod のあるディレクトリ）を並列に試す。モジュールごとに gofmt の検査、go vet（integration の
# タグ付きも。結合試験のコードが組めることを確かめる）、go test -race ./...。あわせて check-shared、check-telemetry、
# check-traefik と、e2e の型検査（tsc --noEmit）。
# 出力は .make/test/<名前>.log にためて、終わった順に 1 行（ok / FAIL と秒数）だけ出し、最後に落ちたものの出力を全部出す
# （並べても混ざらない）。どれかが落ちても残りは最後まで流す。go test は -count=1 を付けないので、Go のビルドとテストの
# キャッシュが効く（変えていないパッケージは「(cached)」になる）。TEST_JOBS で同時に流す数を変えられる（既定は CPU の数）。
# 1 つのモジュールだけなら make test-go-<モジュール>（例 make test-go-tenant。出力をそのまま出す。CI もこれを呼ぶ）
GO_MODULES := $(sort $(patsubst services/%/go.mod,%,$(wildcard services/*/go.mod)))
# モジュールごとのビルドタグ（Dockerfile と同じタグで試す）。auth は zitadel/oidc の内部の span を作らせない no_otel
GO_TAGS_auth := no_otel
go_tags = $(if $(GO_TAGS_$(1)),-tags "$(GO_TAGS_$(1))")
TEST_OUT := .make/test
TEST_JOBS ?= $(shell getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
TEST_STEPS := $(addprefix go-,$(GO_MODULES)) check-shared check-telemetry check-traefik tsc

test: ## 単体試験と検査を全部、並列に流す（Go の全モジュールの gofmt・vet・test -race、check-*、e2e の tsc）
	@rm -rf $(TEST_OUT) && mkdir -p $(TEST_OUT)
	@echo "単体試験と検査（$(words $(TEST_STEPS)) 件、同時に $(TEST_JOBS) 件まで。出力は $(TEST_OUT)/）"
	@s=$$(date +%s); $(MAKE) --no-print-directory -k -j $(TEST_JOBS) $(addprefix test-step-,$(TEST_STEPS)); \
	fail=""; for n in $(TEST_STEPS); do \
	  rc=$$(cat $(TEST_OUT)/$$n.rc 2>/dev/null || echo "?"); \
	  if [ "$$rc" != 0 ]; then fail="$$fail $$n"; echo; echo "==== $$n の出力（$(TEST_OUT)/$$n.log）===="; cat $(TEST_OUT)/$$n.log 2>/dev/null; fi; \
	done; \
	echo; if [ -n "$$fail" ]; then echo "落ちたもの:$${fail}（$$(( $$(date +%s) - s )) 秒）" >&2; exit 1; fi; \
	echo "全部通りました（$$(( $$(date +%s) - s )) 秒）"

# 1 件を流し、出力を $(TEST_OUT)/<名前>.log に、終了コードを <名前>.rc に書く。この target 自体は落ちない（落ちたかは test が .rc で見る）
test-step-%:
	@s=$$(date +%s); $(MAKE) --no-print-directory $(if $(filter go-%,$*),test-$*,$(if $(filter tsc,$*),test-tsc,$*)) >$(TEST_OUT)/$*.log 2>&1; \
	rc=$$?; echo $$rc >$(TEST_OUT)/$*.rc; t=$$(( $$(date +%s) - s )); \
	if [ $$rc = 0 ]; then echo "  ok    $* （$${t} 秒）"; else echo "  FAIL  $* （$${t} 秒）"; fi

# 1 つのモジュールの gofmt の検査、go vet（タグなしと integration）、go test -race
test-go-%:
	@test -f services/$*/go.mod || { echo "エラー: services/$*/go.mod がありません（モジュールは $(GO_MODULES)）" >&2; exit 1; }
	@cd services/$* && out=$$(gofmt -l .) && if [ -n "$$out" ]; then \
	  echo "エラー: gofmt にかけていないファイルがあります（services/$*。gofmt -w で直す）:" >&2; echo "$$out" >&2; exit 1; fi
	cd services/$* && go vet $(call go_tags,$*) ./...
	cd services/$* && go vet -tags "$(strip integration $(GO_TAGS_$*))" ./...
	cd services/$* && go test -race $(call go_tags,$*) ./...

test-tsc: e2e/node_modules/.npm-ci.stamp ## e2e の型検査（tsc --noEmit）
	cd e2e && npx tsc --noEmit

# ---- E2E（Playwright。開発環境に対して流す）----
# 長く待つ試験（タグ @slow。NetBox の構築、Tailscale の端末をつないで待つものなど）と、それ以外に分ける（docs/operations.md 9 章）。
#   make e2e-fast   @slow 以外（変更のたびに。Headscale を 1 つ構築するだけの権限の試験は入る）
#   make e2e-slow   @slow だけ（NetBox の構築を待つので 10 分ほど）
#   make e2e        全部（コミットの前に）
# 開発環境が上がっていなければ止まる（UP=1 を付けると先に make dev-up する）。STOP=1 を付けると、終わったあと（試験が落ちても、
# 開発環境が上がっていなくても、UP=1 の dev-up が落ちても、Ctrl-C でも）make dev-down で止める。既定では止めない（続けて流すことが多いため）。
# E2E_ARGS で playwright test に引数を渡せる（例 E2E_ARGS="tests/flow-a.spec.ts"、E2E_ARGS="--headed"）。
# 同時に流す数は E2E_WORKERS で変えられる（既定は下の 2 つ。docs/operations.md 9 章に実測）。
# npm ci と playwright install は e2e/package-lock.json が変わったときだけ流す（印のファイルは e2e/node_modules の中）
E2E_FAST_WORKERS ?= 8
E2E_SLOW_WORKERS ?= 4
E2E_SLOW_TAG := @slow

e2e/node_modules/.npm-ci.stamp: e2e/package-lock.json e2e/package.json
	cd e2e && npm ci --no-audit --no-fund
	@touch $@

e2e/node_modules/.playwright-chromium.stamp: e2e/node_modules/.npm-ci.stamp
	cd e2e && npx playwright install chromium
	@touch $@

e2e-deps: e2e/node_modules/.playwright-chromium.stamp

# E2E が使う開発環境のサービスが動いているか（make dev-up のあと）
DEV_E2E_SERVICES := mysql auth tenant notifier provisioner user-portal admin-portal haas-tenant haas-provisioner haas-control \
	haas-user-portal site-portal
guard-dev-running:
	@missing=""; \
	for s in $(DEV_E2E_SERVICES); do \
	  [ -n "$$(docker ps -q --filter label=com.docker.compose.project=naas-dev --filter label=com.docker.compose.service=$$s --filter status=running)" ] || missing="$$missing naas-dev/$$s"; \
	done; \
	for s in traefik mailpit; do \
	  [ -n "$$(docker ps -q --filter label=com.docker.compose.project=platform-dev --filter label=com.docker.compose.service=$$s --filter status=running)" ] || missing="$$missing platform-dev/$$s"; \
	done; \
	if [ -n "$$missing" ]; then \
	  echo "エラー: 開発環境が上がっていません（動いていないもの:$${missing}）" >&2; \
	  echo "  make dev-up で起動してから流すか、UP=1 を付けて流してください（例 make e2e-fast UP=1。起動には数分かかります）" >&2; exit 1; \
	fi

# 遅い組はテナントの NetBox を構築するので、イメージが要る
guard-netbox-image:
	@docker image inspect $(NETBOX_IMAGE) >/dev/null 2>&1 || { \
	  echo "エラー: $(NETBOX_IMAGE) がありません。NetBox を構築する試験の前に make netbox-image を実行してください" >&2; exit 1; }

# $(1)=playwright test に渡す絞り込み $(2)=同時に流す数の既定 $(3)=1 なら NetBox のイメージを確かめる
# 起動（UP=1）・確かめ・試験を 1 つのシェルで流し、STOP=1 のときは、どこで終わっても（開発環境が上がっていない、
# dev-up が落ちた、試験が落ちた、Ctrl-C）trap で make dev-down を流す。終了コードは試験（か、落ちた段階）のものを返す
define e2e_run
	@stop_env() { \
	  st=$$?; trap - EXIT INT TERM; \
	  if [ "$(STOP)" = 1 ]; then \
	    echo "STOP=1：make dev-down で開発環境を止めます"; \
	    $(MAKE) --no-print-directory dev-down || { [ "$$st" != 0 ] || st=1; }; \
	  fi; \
	  exit $$st; \
	}; \
	trap stop_env EXIT; trap 'exit 130' INT; trap 'exit 143' TERM; \
	$(if $(filter 1,$(UP)),$(MAKE) --no-print-directory dev-up,$(MAKE) --no-print-directory guard-dev-running) || exit $$?; \
	$(if $(filter 1,$(3)),$(MAKE) --no-print-directory guard-netbox-image || exit $$?;) \
	status=0; s=$$(date +%s); \
	(cd e2e && E2E_WORKERS=$(or $(E2E_WORKERS),$(2)) npx playwright test $(1) $(E2E_ARGS)) || status=$$?; \
	echo "$@：$$(( $$(date +%s) - s )) 秒（終了コード $${status}）"; \
	exit $$status
endef

e2e-fast: e2e-deps ## 長く待つもの（@slow）を除いた E2E を流す（ふだん、変更のたびに。UP=1 で先に dev-up、STOP=1 で終わったら dev-down）
	$(call e2e_run,--grep-invert $(E2E_SLOW_TAG),$(E2E_FAST_WORKERS),0)

e2e-slow: e2e-deps ## 長く待つ E2E（@slow。NetBox の構築など）だけを流す（先に make netbox-image。UP=1・STOP=1 は e2e-fast と同じ）
	$(call e2e_run,--grep $(E2E_SLOW_TAG),$(E2E_SLOW_WORKERS),1)

e2e: e2e-deps ## E2E を全部流す（コミットの前に。先に make netbox-image。UP=1・STOP=1 は e2e-fast と同じ）
	$(call e2e_run,,$(E2E_SLOW_WORKERS),1)
