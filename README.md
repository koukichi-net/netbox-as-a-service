# NetBox as a Service（NaaS）

利用者が申請し、管理者が承認すると、その利用者専用の NetBox が起動して `https://<id>.naas.iikanzi.com` で使えるようになるサービスである。
ログインは共通の ID 基盤（`https://id.iikanzi.com`、OpenID Connect とパスキー）で行う。

同じサーバーで 2 つ目の製品 Headscale as a Service（HaaS）も動かす。流れは NaaS と同じで、承認されると、利用者専用の Headscale（Tailscale の制御サーバー）が `https://<id>.haas.iikanzi.com` で使えるようになる。
利用者ポータルは `https://haas.iikanzi.com`。管理者ポータル、ID 基盤、メールは NaaS と共有する（設計は `docs/haas-design.md`）。

## 構成

```
 platform（共有基盤）
   Traefik ── 80/443（利用者・ID 基盤・テナント）、8443（管理者。Tailscale からだけ）
   mailserver ── 25（送信と、バウンスの受け取り）
        │ edge 網                     │ naas-tenant-edge 網          ▲ mail 網
        ▼                             ▼                              │
 naas（NaaS 本体）                 テナント（1 つずつ別の compose）     │
   user-portal / admin-portal       naas-t-<id>: netbox, worker,     │
   auth（ID 基盤）                   postgres, valkey,（mcp）          │
        │ naas_internal 網（外へ出られない）  ▲ docker compose          │
   tenant, mysql, provisioner ──────────────┘          notifier ──────┘
```

- `platform/`：Traefik と mailserver。同じサーバーのほかのサービスも使う共有の入口とメール送信
- 直下の `compose.yaml`：NaaS の各サービス（`services/`）と MySQL
- テナントの NetBox は provisioner が 1 テナント 1 compose プロジェクトで起動し、内部網にはつながない
- HaaS のサービス（`haas-tenant`、`haas-provisioner`、`haas-control`、`haas-user-portal`）も直下の `compose.yaml` にある。テナントの Headscale は haas-provisioner が `haas-t-<id>` の compose プロジェクトで起動し、網 `haas-tenant-edge` で Traefik につなぐ
- テナントごとに NetBox MCP サーバー（公式の `netboxlabs/netbox-mcp-server`。読み取り専用）を動かせる。申請では既定で有効で、外せる。稼働後もプラグインと同じ画面で付け外しできる。
  URL は `https://<id>.naas.iikanzi.com/mcp`。利用者が NetBox で作った API トークンを `Authorization: Bearer` ヘッダーで送って使う（OAuth には対応していない）

## 開発環境

Docker（compose v2.33 以降）と Node.js が要る。

```sh
make netbox-image   # プラグイン入りの NetBox イメージを組む（初回は時間がかかる）
make dev-up         # platform-dev と naas-dev を起動する（NaaS と HaaS。MCP サーバーと Headscale のイメージも先に取る）
make test           # 単体試験と検査（Go の全モジュール、check-*、e2e の型検査。開発環境は要らない）
make e2e-fast       # E2E（Playwright）のうち、長く待つもの（@slow）を除いたもの。ふだんはこれ
make e2e            # E2E を全部（NetBox を構築するものなど @slow も）。コミットの前に
make dev-down       # 止める（開発のテナントと otel-collector も止める。データは残す。make dev-reset でデータごと消す）
```

いつ何を流すかと、CI（GitHub Actions）で流れるものは `docs/operations.md` の 9 章。

| 画面 | URL |
|---|---|
| 利用者ポータル | http://naas.localhost:8080 |
| ID 基盤 | http://id.localhost:8080 |
| 管理者ポータル | http://naas.localhost:8081（`admin@naas.localhost`、パスワードは `secrets/dev/bootstrap_admin_password`） |
| テナントの NetBox | http://&lt;id&gt;.naas.localhost:8080 |
| テナントの MCP サーバー | http://&lt;id&gt;.naas.localhost:8080/mcp（有効にしたテナントだけ） |
| HaaS の利用者ポータル | http://haas.localhost:8080 |
| HaaS のテナントの Headscale | http://&lt;id&gt;.haas.localhost:8080（`tailscale up --login-server` に渡す URL） |
| 届いたメール（Mailpit） | http://localhost:8025 |

ポートは 127.0.0.1 にだけ公開する。`*.localhost` は Chromium などでは自動で 127.0.0.1 になる。

## 文書

- `docs/design.md`：設計（API、環境変数、配備の構成）。実装の正本
- `docs/haas-design.md`：HaaS の設計（NaaS と違う点と、サービス間の契約）
- `docs/operations.md`：本番の配備、更新、バックアップ、サービスの追加、障害の見方（HaaS は 7 章）
- `docs/mail.md`：メールの DNS（SPF、DKIM、DMARC）と確かめ方
- `services/auth/README.md`：ID 基盤に別のサービスをつなぐ手引き
