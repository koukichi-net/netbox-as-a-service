# NetBox as a Service（NaaS）

利用者が申請し、管理者が承認すると、その利用者専用の NetBox が起動して `https://<id>.naas.iikanzi.com` で使えるようになるサービスである。
ログインは共通の ID 基盤（`https://id.iikanzi.com`、OpenID Connect とパスキー）で行う。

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
- テナントごとに NetBox MCP サーバー（公式の `netboxlabs/netbox-mcp-server`。読み取り専用）を動かせる。申請では既定で有効で、外せる。稼働後もプラグインと同じ画面で付け外しできる。
  URL は `https://<id>.naas.iikanzi.com/mcp`。利用者が NetBox で作った API トークンを `Authorization: Bearer` ヘッダーで送って使う（OAuth には対応していない）

## 開発環境

Docker（compose v2.33 以降）と Node.js が要る。

```sh
make netbox-image   # プラグイン入りの NetBox イメージを組む（初回は時間がかかる）
make dev-up         # platform-dev と naas-dev を起動する
make e2e            # 結合試験（Playwright）
make dev-down       # 止める（make dev-reset でデータごと消す）
```

| 画面 | URL |
|---|---|
| 利用者ポータル | http://naas.localhost:8080 |
| ID 基盤 | http://id.localhost:8080 |
| 管理者ポータル | http://naas.localhost:8081（`admin@naas.localhost`、パスワードは `secrets/dev/bootstrap_admin_password`） |
| テナントの NetBox | http://&lt;id&gt;.naas.localhost:8080 |
| テナントの MCP サーバー | http://&lt;id&gt;.naas.localhost:8080/mcp（有効にしたテナントだけ） |
| 届いたメール（Mailpit） | http://localhost:8025 |

ポートは 127.0.0.1 にだけ公開する。`*.localhost` は Chromium などでは自動で 127.0.0.1 になる。

## 文書

- `docs/design.md`：設計（API、環境変数、配備の構成）。実装の正本
- `docs/operations.md`：本番の配備、更新、バックアップ、サービスの追加、障害の見方
- `docs/mail.md`：メールの DNS（SPF、DKIM、DMARC）と確かめ方
- `services/auth/README.md`：ID 基盤に別のサービスをつなぐ手引き
