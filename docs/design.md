# NetBox as a Service（NaaS）基本設計

この文書は実装の正本である。各サービスの実装はここに書いた API の仕様と環境変数に従う。
仕様を変える必要が出たら、実装より先にこの文書を直す。

## 1. 全体像

利用者はポータルでアカウントを作り、NetBox の作成を申請する。NaaS 管理者が管理者ポータルで承認すると、
利用者専用の NetBox が docker compose で起動し、`<netbox_id>.<BASE_DOMAIN>` で公開される。

```
                         Internet                      Tailscale
                            │ 80/443                      │ 8443
                      ┌─────▼─────────────────────────────▼─────┐
  platform            │                 traefik                 │      mailserver ─► 25/tcp
  （共有の基盤）       └──┬──────────┬───────────┬─────────────┬──┘          ▲
                         │ edge 網  │           │             │ naas-tenant-edge 網│ mail 網
  ───────────────────────┼──────────┼───────────┼─────────────┼────────────────────┼────────
                    ┌────▼───┐ ┌────▼─────┐ ┌───▼────────┐ ┌──▼─────────────────┐  │
  naas              │  auth  │ │user-portal│ │admin-portal│ │ naas-t-<id>-netbox │  │
                    │（ID 基盤）│ └────┬─────┘ └───┬────────┘ │   …（テナントごと）  │  │
                    └────┬───┘      │ OIDC と内部 API │        └──────────▲─────────┘  │
                         │     ┌────▼───────────▼──┐                   │ docker compose │
                         │     │      tenant       │◄──── ジョブ ──┌────┴──────┐  ┌────┴─────┐
                         │     └────────┬──────────┘              │provisioner│─►│ notifier │
                         │              │                         └───────────┘  └────┬─────┘
                         └──────────► mysql ◄───────────────────────────────────────┘
```

入口（Traefik）とメールの送信（mailserver）は、同じサーバーに載るほかのサービスと共有する（13 章）。
ログインは独立した ID 基盤（auth）が受け持ち、ポータルは OIDC でつながる（12 章）。

## 2. 技術選定

| 項目 | 採用 | 理由 |
|---|---|---|
| サービスの言語 | Go（標準ライブラリ中心） | 静的バイナリ1個で amd64/arm64 の両方に組める。依存が少ない |
| 画面 | Go の html/template によるサーバー側描画 + 手書き CSS + 少量の素の JS | ビルド工程が要らない。画面数が少なく、SPA にする利点がない |
| NaaS の DB | MySQL 8.4（1 コンテナ、サービスごとに DB とユーザーを分ける） | 要件。サービス間で DB を共有しない |
| NetBox の DB | PostgreSQL + Valkey（テナントごと） | NetBox は PostgreSQL しか対応していない |
| 入口 | Traefik v3、file provider。共有基盤（`platform`）に置き、各サービスは自分の経路のファイルを `edge-dynamic` に置く | テナントごとに設定ファイルを1個置くだけで経路が増える。docker.sock を Traefik に渡さずに済む。同じサーバーのほかのサービスも同じ入口を使える |
| 証明書 | 利用者向け：Let's Encrypt（DNS-01、Cloudflare）。`naas.iikanzi.com` と `*.naas.iikanzi.com` のワイルドカード、`id.iikanzi.com`、ドメインの頂点の入口 `iikanzi.com` と `www.iikanzi.com`。管理者ポータル：Tailscale の証明書（ホストの `deploy/tailscale-cert.sh` が取り、Traefik にファイルで渡す） | テナントが増えても発行が要らない。管理者ポータルは公開 DNS に載せない |
| DNS | `naas.iikanzi.com`、`*.naas.iikanzi.com`、`id.iikanzi.com` の A レコード（DNS only） | テナントごとの DNS 操作が要らない。Cloudflare の無料証明書は2階層下のワイルドカードを扱えないため、プロキシは使わない |
| ログイン | 独立した ID 基盤（auth。OpenID Connect とパスキー。12 章） | 同じサーバーのほかのサービスも同じアカウントで使える |
| メール | Postfix + OpenDKIM（送信専用）。共有基盤（`platform`）に置く。開発時は Mailpit | SPF・DKIM・DMARC を自前で満たす。ほかのサービスも `mail` 網から送れる |
| サービス間通信 | 内部網の REST/JSON + 呼び出し元ごとのトークン（13 章）。非同期処理は DB のジョブ表をポーリング | ブローカーを増やさない |

### サービスの一覧

| サービス | 役割 | DB | 置き場所 |
|---|---|---|---|
| auth | ID 基盤（アカウント、メール確認、ログイン、パスキー、OIDC のプロバイダー。12 章） | naas_auth | services/auth |
| tenant | 申請、承認、インスタンスの状態、プラグイン一覧、ジョブ | naas_tenant | services/tenant |
| provisioner | ジョブを取り出して docker compose を実行し、Traefik の設定を書く。docker.sock を持つのはここだけ | なし（ボリューム） | services/provisioner |
| notifier | メールの文面を組み立てて送る。再送を管理する | naas_notify | services/notifier |
| user-portal / admin-portal | 画面（BFF）。同じコードから2つのバイナリを作る。OIDC で auth につながる | なし | services/portal |
| traefik-config | NaaS の経路の設定を `edge-dynamic` に置いて終わる初期化コンテナ | — | deploy/traefik |
| Traefik | 入口（共有基盤） | — | platform/ |
| mailserver | Postfix + OpenDKIM（共有基盤） | なし（鍵はボリューム） | services/mailserver（起動は platform/） |
| netbox-image | プラグインを全部入れた NetBox イメージ | — | services/provisioner/netbox-image |

各サービスは独立した Go モジュール（`services/<name>/go.mod`）とし、ほかのサービスのコードを import しない。

## 3. 共通の決まり

- Go は 1.27。HTTP は `net/http` のパターンルーティング。ログは `log/slog` の JSON
- 待ち受けは `:8080`。`GET /healthz`（生存）、`GET /readyz`（DB などへの接続を含む）
- 内部 API は `Authorization: Bearer <トークン>` を必須とする（`/healthz`、`/readyz` を除く）。トークンは呼び出し元ごとに分け、受け側でトークンごとに通す経路を決める（13 章）
- エラーの形：`{"error":{"code":"snake_case","message":"…","fields":{"email":"…"}}}`
- 一覧の形：`{"items":[…],"total":123,"page":1,"per_page":50}`
- 時刻は RFC 3339（UTC）。ID は ULID の文字列
- マイグレーションは SQL を埋め込み、起動時に各サービスが自分の DB に適用する
- 設定はすべて環境変数。秘密の値は `*_FILE`（ファイルのパス）でも渡せるようにする
- Dockerfile は多段ビルド。`FROM --platform=$BUILDPLATFORM golang:1.27-alpine` で `GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0` として組み、実行用は distroless か alpine、非 root で動かす
- 文字コードは utf8mb4。メールアドレスは小文字にそろえて保存する

## 4. auth サービス（12 章で置き換えた）

auth は独立した ID 基盤に作り直した。データ、API、環境変数は 12 章を見ること。
以前の内部 API（`POST /v1/users`、`/v1/sessions` などの登録・ログイン・セッションの API）と `role` の列は廃止した。

## 5. tenant サービス

### netbox_id の規則

- 小文字の英数字とハイフン、3〜30 文字、先頭と末尾は英数字、ハイフンの連続は不可（`^[a-z0-9]+(-[a-z0-9]+)*$`）
- 予約語は使えない：www, admin, api, app, portal, mail, smtp, mx, ns, ns1, ns2, traefik, status, static, assets, auth, login, naas, netbox, root, support, help, docs, test, localhost
- 削除済みを除いて一意。入力は小文字にそろえてから検査する

### 状態

```
pending ──承認──► approved ──claim──► provisioning ──成功──► running ◄──成功／巻き戻し── updating
   │                                       │                 │  └─プラグイン変更・再起動► │
   ├─却下─► rejected                        │失敗              │削除                        │失敗
   │           │                            ▼                 ▼                           ▼
   │           │                         failed ◄──失敗── deleting ──成功──► deleted    failed
   │           │                            │
   │           │                            ├─再試行─► 失敗したジョブに応じて provisioning / updating / deleting（reconfigure と restart は updating）
   │           │                            └─削除──► deleting
   └─削除──────┴─削除─► deleted（その場で）
```

| 状態 | 承認・却下 | 再試行 | プラグイン変更（MCP サーバーの付け外しを含む） | 再起動 | 削除 |
|---|---|---|---|---|---|
| pending | できる | 409 | 409 | 409 | その場で deleted |
| approved | 409 | 409 | 409 | 409 | 409（構築のジョブが積まれているため） |
| provisioning / updating / deleting | 409 | 409 | 409 | 409 | 409 |
| running | 409 | 409 | updating にして reconfigure を積む | updating にして restart を積む | deleting にして destroy を積む |
| failed | 409 | 最後に失敗したジョブの種類で provision → provisioning、reconfigure → updating、restart → updating、destroy → deleting | 409 | 409 | deleting にして destroy を積む |
| rejected | 409 | 409 | 409 | 409 | その場で deleted |
| deleted | 409 | 409 | 409 | 409 | 409 |

- 最後に失敗したジョブは instance に `last_failed_job_id` として持つ（再試行の戻り先はこれで決める）
- reconfigure が失敗して provisioner が元の構成に戻せた場合（fail の `rolled_back` が真）は、updating から running に戻す（下の「ジョブの扱い」）
- 再起動（restart）は reconfigure と同じく updating を通る。そのあいだは削除・プラグイン変更・再起動は 409。成功で running に戻る。巻き戻しは無く、最後まで失敗したら failed

### データ

- `instances(id, netbox_id, owner_id, owner_email, owner_name, status, plugins JSON, previous_plugins JSON, mcp_enabled, previous_mcp_enabled, note, reject_reason, netbox_version, netbox_image, last_error, last_failed_job_id, expires_at, expiry_notice_stage, delete_reason, last_rollback_at, approved_by, created_at, updated_at, deleted_at)`
  - 一意制約は「削除済みでない netbox_id」（生成列などで実現する）
  - `previous_plugins` は、プラグインを変更したときの変更前の組み合わせ（reconfigure の巻き戻しに使う）
  - `mcp_enabled` は、テナントの NetBox MCP サーバー（6 章「MCP サーバー」）を動かすか。`previous_mcp_enabled` は、変更したときの変更前の値（巻き戻しに使う。変更中でなければ NULL）。
    マイグレーション 006 で足した。既存の行は 0（無効）のままにし、構成を勝手に変えない（利用者がインスタンスの画面で有効にする）。新しい申請の既定は有効
  - `expires_at` は有効期限、`expiry_notice_stage` は送った期限の通知（残り日数のしきい値。0 は未通知）、`delete_reason` は削除の理由（下の instance の説明）、`last_rollback_at` は reconfigure を最後に巻き戻した時刻
- `jobs(id, instance_id, type ENUM('provision','reconfigure','destroy','restart'), status ENUM('queued','running','succeeded','failed'), attempts, runs, worker_id, lease_id, locked_until, run_after, started_at, finished_at, error, created_at, updated_at)`
  - `started_at` は最初に取り出された（claim された）時刻、`finished_at` は succeeded か failed になった時刻（マイグレーション 007 で足した。前からあるジョブには履歴と updated_at から入れた）
  - `attempts` は試行の回数（再試行の判定と画面の「N 回目」に使う。release で 1 戻す）。`runs` は実行の回数（claim のたびに 1 増やし、release でも戻さない。ジョブのログの `attempt` に入れる。API には出さない）。マイグレーション 008 で足し、前からあるジョブは attempts で埋めた
  - 種類 `restart`（利用者の再起動。設定を変えずにテナントのコンテナを再起動する）はマイグレーション 009 で足した
- `job_logs(job_id, seq, attempt, ts, stage, stream, source, level, message)`：構築ジョブのログ（docs/job-log-design.md 2 章。主キーは job_id と seq、索引は job_id と attempt）
- `instance_events(id, instance_id, actor_id, actor_role, type, detail JSON, created_at)`
- 利用者や操作者の ID を入れる列（owner_id、approved_by、actor_id、worker_id）はどれも 64 文字までにそろえる

1 人が持てるインスタンスは `MAX_INSTANCES_PER_USER`（既定 3、deleted と rejected は数えない）。
全体の上限は `MAX_TOTAL_INSTANCES`（既定 0 = 無制限）。approve のとき、approved・provisioning・running・updating・failed・deleting の合計がこの数以上なら 409 `capacity_exceeded`。
同時に動かすジョブの数（全ワーカーの合計）は `MAX_RUNNING_JOBS`（既定 1）まで。

マイグレーションは何度流しても同じ結果になるようにする。文ごとに適用済みを記録し、途中で落ちても次の起動で続きから適用する
（記録の前に落ちた文をやり直して「すでにある」のエラーになった場合は、適用済みとみなす）。

### プラグイン一覧

`PLUGIN_CATALOG_FILE`（YAML）を起動時に読む。provisioner の NetBox イメージと同じファイルを使う。

```yaml
plugins:
  - key: netbox_topology_views        # Python のモジュール名。PLUGINS に入れる値
    name: Topology Views
    package: netbox-topology-views==4.x.x
    summary: 機器の接続をトポロジー図で表示します
    homepage: https://github.com/…
    config: {}                        # PLUGINS_CONFIG に入れる値（任意。イメージに焼き込まれ、NetBox はそこから読む）
```

### 呼び出し元とトークン

tenant は呼び出し元ごとに別のトークンを受け付け、トークンごとに通す経路を決める（どれも `_FILE` でも渡せる。比較は定数時間）。

| 環境変数 | 呼び出し元 | 通す経路 |
|---|---|---|
| `PROVISIONER_API_TOKEN` | provisioner | `/v1/jobs/*` だけ（`GET /v1/jobs/{id}/logs` を除く） |
| `USER_PORTAL_API_TOKEN` | user-portal | `GET /v1/plugins`、`GET /v1/netbox-ids/{netbox_id}/availability`、`POST /v1/instances`、`GET /v1/instances`（`owner_id` が必須）、`GET /v1/instances/{id}`、`PUT /v1/instances/{id}/plugins`、`POST /v1/instances/{id}/extend`、`POST /v1/instances/{id}/restart`、`DELETE /v1/instances/{id}` |
| `ADMIN_PORTAL_API_TOKEN` | admin-portal | `/v1/jobs/*` 以外のすべてと、`GET /v1/jobs/{id}/logs` |

- どのトークンにも合わなければ 401 `unauthorized`、合ったトークンにその経路が許されていなければ 403 `forbidden`
- `USER_PORTAL_API_TOKEN` では、`actor_role` は `user` だけを受け付ける（`admin` を名乗ったら 403 `forbidden`）
- 3 つのうち複数に同じ値が設定されていても動く（そのトークンには、合ったものすべての権限を与える）。この場合は経路ごとの制限が効かないので、起動時に警告を出す
- `INTERNAL_API_TOKEN` は、tenant が notifier を呼ぶときに付けるトークンとしてだけ使う。tenant の受け口では使わない

### API

| メソッドとパス | 入力 | 成功 | 主なエラー |
|---|---|---|---|
| GET /v1/plugins | | `{items:[{key,name,summary,homepage,version}]}` | |
| GET /v1/netbox-ids/{netbox_id}/availability | | `{available, reason}`（reason: invalid_format / reserved / taken） | |
| POST /v1/instances | owner_id, owner_email, owner_name, netbox_id, plugins[], mcp_enabled（省略可。省くと true）, note | 201 `{instance}`（pending）。利用者と管理者へのメールを依頼 | 409 netbox_id_taken、409 quota_exceeded、422 validation_failed |
| GET /v1/instances?owner_id=&status=&q=&sort=&page=&per_page= | | 一覧（既定では deleted を含めない。`status=deleted` で取れる）。`sort` は `created_at_desc`（既定）か `created_at_asc`（同じ時刻は id で同じ向き） | 422（sort が不正なら fields.sort。user-portal のトークンで owner_id がない） |
| GET /v1/instances/{id} | | `{instance}` | 404 |
| GET /v1/instances/{id}/events?limit= | | `{items:[event]}`。新しいものから `limit` 件（既定 100、最大 500）を古い順に並べて返す | 404 |
| GET /v1/instances/{id}/jobs?limit= | | `{items:[job_info]}`。ジョブを新しい順（created_at, id の降順）に `limit` 件（既定 50、最大 200）。admin-portal のトークンだけ | 404、422 |
| POST /v1/instances/{id}/approve | actor_id, actor_role | 200。provision ジョブを積む | 403 forbidden、409 invalid_state、409 capacity_exceeded |
| POST /v1/instances/{id}/reject | actor_id, actor_role, reason | 200。利用者にメール | 403 forbidden、409 invalid_state |
| POST /v1/instances/{id}/retry | actor_id, actor_role | 200。failed のときだけ | 403 forbidden、409 invalid_state |
| POST /v1/instances/{id}/extend | actor_id, actor_role | 200 `{instance}`。有効期限を、今の `expires_at` から `EXTEND_DAYS` 日延ばす。所有者にメール（instance_extended） | 403 forbidden、409 extend_not_available、409 invalid_state |
| PUT /v1/instances/{id}/plugins | actor_id, actor_role, plugins[]（省略可。省くと今のまま）, mcp_enabled（省略可。省くと今のまま） | 200。running のときだけ。plugins と mcp_enabled の両方を省くと 422。カタログから消えたが入っているプラグインは、plugins に無くても外さない（plugins に含めて送られたときも受け付ける）。変更前の組み合わせを `previous_plugins` に、MCP サーバーの有無を `previous_mcp_enabled` に控え、updating にして reconfigure ジョブを積む。履歴 `plugins_changed` の detail に old・new・old_mcp_enabled・new_mcp_enabled を入れる | 403 forbidden、409 invalid_state、422 |
| POST /v1/instances/{id}/restart | actor_id, actor_role | 200 `{instance}`。running のときだけ。設定（プラグイン、MCP サーバー）は変えずに updating にして restart ジョブを積み、履歴 `restart_requested` を残す | 403 forbidden、404（所有者でない利用者にも）、409 invalid_state、422、429 restart_cooldown |
| DELETE /v1/instances/{id} | actor_id, actor_role | 200 `{instance}` | 403 forbidden、409 invalid_state（approved、provisioning、updating、deleting の間） |
| GET /v1/stats | | `{by_status:{pending:1,…}, capacity:{max, used}, queue:{waiting, running}}`（max が 0 なら無制限。waiting は queued のジョブの数（run_after が先のものも含む）、running はロックが生きている running のジョブの数） | |
| POST /v1/jobs/claim | worker_id | 200 `{job}` か 204 | |
| POST /v1/jobs/{id}/heartbeat | worker_id, lease_id | 204（locked_until を延ばす） | 409 job_not_owned、409 invalid_state |
| POST /v1/jobs/{id}/complete | worker_id, lease_id, result `{netbox_version, netbox_image}` | 204 | 409 job_not_owned、409 invalid_state |
| POST /v1/jobs/{id}/fail | worker_id, lease_id, error, retryable, rolled_back | 204 | 409 job_not_owned、409 invalid_state |
| POST /v1/jobs/{id}/release | worker_id, lease_id | 204。ジョブを queued に戻し、attempts を 1 戻す（provisioner の正常停止で使う） | 409 job_not_owned、409 invalid_state |
| POST /v1/jobs/{id}/logs | worker_id, lease_id, lines[`{ts, stage, stream, source, level, message}`] | 204。ログの行を足す（下の「ジョブのログ」） | 404、409 job_not_owned、409 invalid_state、413 body_too_large、413 too_many_lines、422 |
| GET /v1/jobs/{id}/logs?after=&limit= | | `{job:job_info, lines:[{seq, attempt, ts, stage, stream, source, level, message}], next_after, more}`。admin-portal のトークンだけ | 404、422 |

操作者（actor_id と actor_role）の決まり：

- `actor_id` は必須で 64 文字まで。`actor_role` は `user` か `admin`。役割を省いたときに、actor_id などから役割を推測しない
- approve・reject・retry は管理者の操作。`actor_role` を省いたときは admin として扱い、admin 以外を指定したら 403 `forbidden`
- PUT plugins と DELETE は `actor_role` が必須（省くと 422）。`user` で `actor_id` が `owner_id` と違えば 403 `forbidden`
- extend は admin-portal のトークンでは `actor_role` を省くと admin。user-portal のトークンでは `user` が必須（省いても admin でも 403）。`user` は所有者本人に限る
- restart は `actor_role` が必須（省くと 422。admin-portal のトークンでも推測しない）。user-portal のトークンでは `user` だけ（admin を名乗ったら 403）。
  `user` で `actor_id` が `owner_id` と違えば、存在しない場合と同じ 404 `not_found`（本文も同じ。状態も漏らさないよう、状態の検査より先に見る）。`admin` は所有者を問わない
- 本文を付けない DELETE のために、`actor_id` と `actor_role` はクエリ文字列でも受け付ける

`instance` は `{id, netbox_id, fqdn, url, owner_id, owner_email, owner_name, status, plugins, note, reject_reason, netbox_version, netbox_image, last_error, failed_job_type, queue_position, active_job_type, expires_at, extendable, extendable_from, ttl_days, extend_days, extend_window_days, mcp_enabled, mcp_url, delete_reason, last_rollback_at, created_at, updated_at}`（`active_job_type` は無ければ項目ごと省く）。
`mcp_enabled` は NetBox MCP サーバーを動かすか。`mcp_url` はその公開 URL（`url` + `/mcp`。無効なら null）。provisioner は job の instance の `mcp_enabled` で構成を決める。
`delete_reason` は、deleting か deleted に入ったときの理由：`user`（利用者の削除）、`admin`（管理者の削除）、`expired`（期限切れ）、`withdrawn`（pending か rejected のままその場で削除。役割を問わない）。削除していなければ null。
`delete_reason` は、destroy が失敗して failed になっても、destroy を再試行しても残る。あとで削除し直すと、そのときの操作者の理由に書き換わる（マイグレーション 005 で、既存の削除中・削除済みの行に履歴から入れる）。
`last_rollback_at` は、reconfigure の fail を `rolled_back: true` で受けた時刻。次の reconfigure の成功で null に戻る（`last_error` とは別に扱う）。
`expires_at` は有効期限（最初の構築の完了までは null）。`extendable` は、いま所有者が延長できるか（状態が running・updating・failed で、残りが `EXTEND_WINDOW_DAYS` 日以下）。
`extendable_from` は所有者が延長できるようになる時刻（`expires_at` − `EXTEND_WINDOW_DAYS` 日。`expires_at` が null なら null）。
`ttl_days`（有効期限の日数。最初の構築の完了から数える＝`INSTANCE_TTL_DAYS`）、`extend_days`（1 回の延長で延びる日数＝`EXTEND_DAYS`）、
`extend_window_days`（所有者が延長できるのは残りがこの日数以下のとき＝`EXTEND_WINDOW_DAYS`）は tenant の設定値で、どの instance にも入る。
portal や provisioner（instance_ready のメール）は、日数を自分の環境変数に持たず、この値を使う。
`failed_job_type` は、状態が failed のとき、最後に失敗したジョブ（`last_failed_job_id`）の種類（`provision` / `reconfigure` / `destroy` / `restart`）。再試行の戻り先と同じ。failed でなければ null。
`netbox_image` は、そのテナントで使っている NetBox イメージの変わらないタグ（例 `naas-netbox:4.7.6-0123456789ab`。構築前は null）。
`queue_position` は、そのインスタンスに queued（まだ取り出されていない）のジョブがあるとき、claim と同じ順（created_at, id）で並べた queued のジョブの中での順番（自分を含めて数え、先頭が 1）。
run_after が先のジョブ（再試行の待ち）も数える。queued のジョブがなければ（running のジョブだけ、またはジョブがない）null。
`active_job_type` は、そのインスタンスの終わっていないジョブ（queued か running。再試行の待ちで queued に戻ったものを含む）の種類（`provision` / `reconfigure` / `restart` / `destroy`）。
updating が設定の変更か再起動かを画面で出し分けるために使う。ふつうは 1 件だけで、複数あれば running のもの、無ければ claim と同じ順の先頭の queued のもの。
終わっていないジョブが無ければ項目ごと省く（null ではなく、キーが無い）。1 件の取得、一覧、操作の応答（承認・再起動・削除など）、claim の job の instance に入る。
`status` と同じ 1 つの SELECT の中の副問い合わせで引くので、一覧でも行ごとに問い合わせを足さず、`status` と同じ時点の読みになる
`job` は `{id, type, attempts, lease_id, instance:{…上と同じ…}}`。
`job_info` は `{id, type, status, instance_id, created_at, started_at, finished_at, attempts}`。`started_at` は最初に取り出された時刻（再試行で取り出し直しても変えない。まだなら null）、
`finished_at` は succeeded か failed になった時刻（それまでは null。再試行を待って queued に戻っている間も null）。

ジョブのログ（docs/job-log-design.md 3 章。細部は 3.4）：
- 書くのは provisioner（`POST /v1/jobs/{id}/logs`）。リースの判定は heartbeat と同じ。1 回に 200 行、本文 256KiB まで（超えたら 413）。
  `stream` は `step` か `container`、`level` は `info`・`warn`・`error`（空は `info`。container の行は `info` にする）、`ts` は RFC 3339（空ならサーバーの時刻）。それ以外は 422
- tenant はジョブの行ロックを取って `seq`（1 から。実行をまたいで通し）を振り、何回目の実行か（`jobs.runs`）を `attempt` に入れる。制御文字と ANSI のエスケープを除き、`stage` 32・`source` 64・`message` 2000 バイトで切る。
  1 回の実行（job_id と attempt の組）につき 5000 行まで。実行ごとに、最初に超えたときだけ上限の知らせの行（その実行の 5001 行目、`level=warn`）を足し、その実行ではそれ以降は何も足さずに 204。
  release で中断して取り直したときは、attempts は 1 戻るが runs は増えるので、再開後の行は新しい実行として別の 5000 行の枠に入る
- 読むのは admin-portal（`GET /v1/jobs/{id}/logs`）。`seq` が `after`（既定 0）より大きい行を `limit`（既定 500、最大 1000）行まで、`seq` の昇順で返す。
  `message` の合計が 1MiB を超える手前でも打ち切る（最低 1 行）。`ts` は RFC 3339（UTC、ミリ秒まで）、`attempt` は行が何回目の実行のものか。
  `next_after` は返した最後の行の `seq`（行が無ければ `after`）、`more` はまだ後ろに行があるか。JSON の `<` `>` `&` は置き換えずに出す
- 片付け：`EXPIRY_CHECK_INTERVAL` ごとに、終わってから（`finished_at` から）`JOB_LOG_RETENTION_DAYS`（既定 30）日を過ぎたジョブのログを消す。インスタンスを消しても、期間内は残す。
  前の回に消し終えた時刻を下限にして `finished_at` の索引で 100 件ずつ引き、1 回の DELETE は 1000 行まで
- provisioner が 2 秒ごと（50 行たまればその前）に呼ぶので、`POST /v1/jobs/{id}/logs` には span を作らず、受け付けた（204）ときのアクセスログは debug にする

ジョブの扱い：
- claim は `queued` で `run_after` を過ぎたもの、または `running` で `locked_until` を過ぎたもの（取り直し）を、作った順（created_at, id）に 1 件、排他的に取る。ジョブの種類による優先はない。ロックは 2 分で、heartbeat のたびに延ばす
- ロックが生きている（`locked_until` が先の）running のジョブが `MAX_RUNNING_JOBS` 件以上あれば、claim は 204 を返す（ロックの切れたものは数えない。取り直せるため）。claim 全体を 1 つの行ロックで直列化し、ワーカーが何台あっても上限を超えない
- claim のたびに乱数の `lease_id` を発行してジョブに記録し、応答の job に入れる。heartbeat・complete・fail・release は `lease_id` を必須とし、`id` と `lease_id` の両方が一致したときだけ受け付ける（一致しなければ 409 `job_not_owned`）。同じ worker_id で取り直した場合も、前の lease_id は使えなくなる
- 取り直しにも試行回数の上限（3 回）を掛ける。取り直そうとしたジョブの attempts が上限に達していたら、そのジョブと instance を failed にして（`last_error` に理由を残す）、次のジョブを探す
- complete：provision、reconfigure、restart は running に、destroy は deleted にする（destroy の完了時は利用者にメール）。`netbox_version` と `netbox_image` は instance に保存する。reconfigure の成功で `previous_plugins` と `previous_mcp_enabled` を消す
- fail：
  - reconfigure で `rolled_back` が真なら、再試行はしない。plugins を `previous_plugins` に、`mcp_enabled` を `previous_mcp_enabled` に戻し、instance を running に戻して、`last_error` と履歴（`reconfigure_rolled_back`。detail に restored_mcp_enabled・failed_mcp_enabled も入れる）を残す
  - restart には巻き戻しが無い（`rolled_back` が付いていても無視し、下の 2 つのどちらかにする）
  - それ以外で `retryable` が真かつ attempts が 3 未満なら、queued に戻し、`run_after` を `now + backoff(attempts)`（1 回目の失敗のあと 30 秒、2 回目のあと 2 分、それ以降 5 分）にする
  - それ以外はジョブと instance を failed にして `last_error` と `last_failed_job_id` を残す
- release：ジョブを queued に戻し（worker_id、lease_id、locked_until を消す）、attempts を 1 戻す（runs は戻さない）。instance の状態は変えない
- 所有者の確認は portal も行う（`owner_id` が自分のものだけを操作させる）。tenant も上の「操作者の決まり」で検査する

再起動（`POST /v1/instances/{id}/restart`）：
- 利用者が自分のインスタンスを再起動する。設定は変えず、ジョブの instance は reconfigure と同じ形（設定は今のまま）
- 連続の再起動を防ぐ：利用者の再起動は、同じインスタンスで前の restart のジョブ（管理者が積んだもの、やり直しを含む）を積んでから `RESTART_COOLDOWN_SECONDS`（既定 300、0 で無効）のうちは
  429 `restart_cooldown`。本文の `error.retry_after_seconds` と `Retry-After` ヘッダーに残りの秒数（切り上げ、1 以上）を入れる。管理者には掛けない
- 検査の順は、操作者（422・403）→ 所有者（404）→ 状態（409）→ 冷却時間（429）。所有者・状態・冷却時間の判定とジョブの登録は、インスタンスの行ロックを取った 1 つのトランザクションで行う（同時に押しても 1 つだけ通り、ほかは 409 か 429）
- 失敗は reconfigure と同じ再試行の決まり（attempts が 3 まで。ロックの期限切れの取り直しの上限も同じ）。最後まで失敗したら failed。管理者の再試行は restart を積み直して updating にする
- 有効期限との重なりは状態の表のとおり（updating のあいだは期限切れの削除を待ち、running に戻ってから destroy を積む）

notifier への依頼：
- 状態の変更と同じトランザクションで outbox 表に積み、コミット後に送る。失敗したら間隔を広げて送り直す
- 送り直さない失敗は、notifier が 400 か 422 を返したときだけ。それ以外（401・403・404・5xx、つながらないなど）は上限まで送り直す
- 送り直しをあきらめた件数は定期的にログに出す

その他：
- `/readyz` は DB のエラー文を返さない（ログにだけ出す）
- 本文が大きすぎる（1 MiB 超）ときだけ 413、読めない・JSON でないときは 400
- 呼び出し元が要求を取り消したときは、アクセスログに 499 として残す

### 有効期限

- 最初の provision の完了時に `expires_at` を `now + INSTANCE_TTL_DAYS` 日にする。再試行で構築し直しても変えない。構築に一度も成功していないインスタンスには期限がない
- 延長（`POST /v1/instances/{id}/extend`）は、今の `expires_at` に `EXTEND_DAYS` 日を足す（今の時刻からではない）。インスタンスの行をロックして行う
  - 利用者（所有者）は、状態が running・updating・failed で、残りが `EXTEND_WINDOW_DAYS` 日以下のときだけ延長できる。それ以外は 409 `extend_not_available`（二重押しの 2 回目も、延長後は残りが窓の外になるのでこれになる）
  - 管理者は残り日数にかかわらず延長できる
  - `expires_at` がない（構築前）、または deleting・deleted なら 409 `invalid_state`
  - 履歴 `extended`（detail に from・to）を残し、通知の段階を戻し、メール `instance_extended`（name, netbox_id, expires_at）を依頼する
- tenant は `EXPIRY_CHECK_INTERVAL`（既定 5 分）ごとに期限を見る。インスタンスごとに行ロック（SKIP LOCKED）を取って確かめ直すので、tenant が複数動いていても二重に処理しない
  - 通知：状態が running・updating・failed で、残りが `EXTEND_WINDOW_DAYS` 日・3 日・1 日を切った段階ごとに 1 回、メール `instance_expiring`（name, netbox_id, url, expires_at, days_left, portal_url, extend_days）を依頼する。
    複数の段階をまとめて越えたときは、いちばん差し迫った段階だけを 1 回送る。送った段階は `expiry_notice_stage` に残し、延長で 0 に戻す。
    `days_left` は残り日数の切り上げ、`portal_url` は `USER_PORTAL_URL + "/instances/" + id`（`USER_PORTAL_URL` がなければ空）
  - 期限切れ：`expires_at` を過ぎた running・failed のインスタンスで、queued・running のジョブがなければ、deleting にして destroy を積み、履歴 `expired`（操作者は system）を残す。updating やジョブが動いている間は次の回に回す
  - 期限切れで積んだ destroy が完了したら、`instance_deleted` の代わりに `instance_expired`（name, netbox_id）を依頼する。destroy が失敗したあとで利用者や管理者が削除し直した場合は、通常の削除として扱う
- メールの日付（`expires_at`）は日本時間の日付（例 `2027年1月27日`）。idempotency_key には延長後の期限や通知の段階を含め、同じメールを二度送らない
- 既存のインスタンス（マイグレーション 004）：running・updating と、provision が一度成功した failed・deleting に、最初に稼働した時刻（成功した provision ジョブの最も古い updated_at。なければ created_at）+ 60 日を入れる。
  ただし、入れた直後に消えないよう、適用時点から 30 日より前にはしない

### 環境変数

`DB_DSN`、`PROVISIONER_API_TOKEN`、`USER_PORTAL_API_TOKEN`、`ADMIN_PORTAL_API_TOKEN`、`INTERNAL_API_TOKEN`（notifier を呼ぶときに使う）、`NOTIFIER_URL`、`BASE_DOMAIN`、`PUBLIC_SCHEME`（http か https）、`PUBLIC_PORT`（省略可。開発時の 8080 など）、
`PLUGIN_CATALOG_FILE`、`MAX_INSTANCES_PER_USER`、`MAX_TOTAL_INSTANCES`（既定 0 = 無制限）、`MAX_RUNNING_JOBS`（既定 1。1 以上）、`INSTANCE_TTL_DAYS`（既定 60）、`EXTEND_DAYS`（既定 30）、`EXTEND_WINDOW_DAYS`（既定 10。INSTANCE_TTL_DAYS より小さく）、
`EXPIRY_CHECK_INTERVAL`（既定 5m）、`JOB_LOG_RETENTION_DAYS`（既定 30。1 以上）、`RESTART_COOLDOWN_SECONDS`（既定 300。0 で制限しない）、`USER_PORTAL_URL`（省略可。期限の通知メールに載せる）、`ADMIN_NOTIFY_EMAIL`（省略可）、`ADMIN_PORTAL_URL`

## 6. provisioner

tenant の `/v1/jobs/claim` を 3 秒おきに呼ぶ。同時に動かすジョブは `MAX_CONCURRENT_JOBS`（既定 1。種類を問わず、構築・変更・再起動・削除は 1 件ずつ順に行う。tenant の `MAX_RUNNING_JOBS` でも全体を 1 件に抑える）。
tenant を呼ぶときは `PROVISIONER_API_TOKEN`、notifier を呼ぶときは `INTERNAL_API_TOKEN` を付ける。

### ジョブの実行の決まり

- claim の応答の `lease_id` を、そのジョブの heartbeat・complete・fail・release にすべて付ける。409（`job_not_owned` など）が返ったら、そのジョブはほかに渡ったものとして、何も報告せずに手を止める
- 同じ netbox_id のジョブは同時に 1 つだけ動かす（netbox_id ごとのロック。待つ間も ctx の取り消しと期限を見る）
- ジョブ全体に期限（`HEALTH_TIMEOUT` + 15 分）を付け、docker の各操作にもそれぞれ期限を付ける
- 正常に停止するとき（SIGTERM）は、実行中のジョブを止めて `POST /v1/jobs/{id}/release` で返す
- エラー文から秘密の値を伏せ字にしてから fail を送る。docker の出力を溜めるのは 1 つのコマンドにつき 1 MiB まで

### provision

1. テナントの秘密を作る（PostgreSQL と Valkey のパスワード、SECRET_KEY、API トークン用の pepper、管理者の初期パスワード）。compose ファイルと一緒に `STATE_DIR/<netbox_id>/` へ 0600 で保存する
2. NetBox のイメージを決める。初回は `NETBOX_IMAGE`（既定 `naas-netbox:current`）を `docker image inspect` でイメージ ID（sha256）と変わらないタグに解決し、`STATE_DIR/<netbox_id>/image.json` に記録する。
   記録があれば、以後の reconfigure・再試行・同じ provision のやり直しでは記録したイメージをそのまま使う（`NETBOX_IMAGE` が別のイメージを指していても変えない）。記録したイメージが手元に無ければ、retryable=false で失敗する
   - 記録が無いのにテナントのコンテナが残っている場合（この仕組みより前に作ったテナント）は、動いている netbox コンテナのイメージを記録する
   - **版上げは明示的な操作で行う。未実装**（今は、記録を消さない限りテナントの NetBox の版は変わらない）
3. テナントの網のアドレスを決める。`TENANT_SUBNET_POOL`（既定 `198.18.0.0/20`）を /28 に区切り、テナントごとに 1 つ割り当てて `STATE_DIR/<netbox_id>/network.json` に記録する。
   割り当ては、STATE_DIR にある全テナントの記録を見て空きの先頭を取る（netbox_id ごとのロックとは別に、割り当て全体を 1 つのロックで守る）。空きが無ければ retryable=false で失敗する。
   記録が無いのに compose ファイルがある場合（この仕組みより前に作ったテナント）は割り当てず、網を作り直さないよう今の網の設定のままにする
4. compose を描画する。プロジェクト名は `naas-t-<netbox_id>`
   - `netbox`、`netbox-worker`、`postgres`、`redis`（Valkey）。バインドマウントは使わず、名前付きボリュームだけにする
   - `netbox` だけを外部ネットワーク `TENANT_EDGE_NETWORK` にもつなぎ、別名を `naas-t-<netbox_id>-netbox` とする（MCP サーバーを動かすテナントでは `mcp` もつなぐ。下の「MCP サーバー」）。ほかはテナント専用の網（`networks.default.ipam.config.subnet` に 3. のアドレス）に閉じる
   - `ALLOWED_HOSTS` には FQDN に加えて `netbox` を入れる（MCP サーバーがテナントの網の中から `http://netbox:8080/` で呼ぶときの Host。外からの要求は Traefik が Host で振り分けるので、外から `Host: netbox` で呼んでも届かない）。
     MCP サーバーの有無にかかわらず入れる（付け外しのたびに netbox を作り直さないため。これが入る前の compose で動いているテナントは、次の provision か reconfigure で netbox と netbox-worker が 1 度だけ作り直される）。
     テナントの網で netbox に FQDN の別名は付けない（付けると、netbox と netbox-worker から公開 URL のホスト名が netbox コンテナの 8080 番に解決され、Webhook やスクリプトが公開 URL を開けなくなる。`deploy/firewall.sh` は、テナント自身の公開 URL を開くための通り道を空けている）
   - job の instance の `mcp_enabled` が真なら、サービス `mcp`（NetBox MCP サーバー）を足す（下の「MCP サーバー」）
   - コンテナとテナント専用の網に、ラベル `io.naas.tenant=<netbox_id>` を付ける
   - 有効にするプラグインは環境変数 `NAAS_PLUGINS`（カンマ区切り）で渡す。プラグインの設定はイメージに焼き込んだカタログから NetBox が読む（provisioner は渡さない）
   - `ALLOWED_HOSTS` と `CSRF_TRUSTED_ORIGINS` に FQDN を入れる（`ALLOWED_HOSTS` には `netbox` も入れる。理由は上の項目）
   - 公開 URL が https（本番）のときだけ `SESSION_COOKIE_SECURE=true` と `CSRF_COOKIE_SECURE=true` を渡し、Cookie（`sessionid`、`csrftoken`）に Secure を付ける。
     netbox-docker の `configuration.py`（5.1.2）はこの 2 つを環境変数から読まないので、イメージに焼き込んだ `/etc/netbox/config/naas_security.py` が読む。
     このファイルが入る前のイメージで動いているテナントでは効かない（イメージを記録しているため。版上げの操作で新しいイメージに移したときから効く）
   - NetBox の API のスキーマ（`/api/schema/`）は未ログインでも読める。NetBox は drf-spectacular の `SPECTACULAR_SETTINGS` を settings.py に直に書いており（`SERVE_PERMISSIONS` は既定の `AllowAny`）、
     `LOGIN_REQUIRED`（既定 True）もこの画面には効かない。設定では閉じられず、Traefik で塞ぐとログイン済みの利用者の API ドキュメント（swagger-ui、redoc）まで壊れるので、そのままにする
   - すべてのサービス（4 つと、あれば mcp）に、メモリ（`mem_limit`、`mem_reservation`、任意で `memswap_limit`）、CPU（`cpus`）、プロセス数（`pids_limit`）の上限と `security_opt: [no-new-privileges:true]`、`cap_drop: [ALL]` を付ける（戻す cap は無い。postgres は uid 70 で、netbox と netbox-worker はイメージの netbox ユーザーで、mcp はイメージの appuser（uid 10001）で、ルートファイルシステムを読み取り専用にして動かす。valkey は既存のデータを読めるよう root のまま、cap なしで動かす）
   - 1 つのサーバーに多く載せるため、テナントは小さく動かす（下の「テナントを小さく動かす設定」）
   - postgres、valkey、MCP サーバーのイメージはタグに加えて digest で固定する
5. `docker compose up -d` を実行する。依存先が healthy になるのを compose には待たせず（`depends_on` は `service_started`）、待つのは provisioner の一か所にまとめる。
   netbox が healthy になり、ほかの 3 つ（MCP サーバーを動かすなら mcp も）が running（healthcheck があれば healthy）になるまで待つ（最長 `HEALTH_TIMEOUT`、既定 30 分。netbox の healthcheck の `start_period` は 1500 秒。本番で Proxbox を選んだ初回の構築は、マイグレーションだけで 10 分を超えた。待つ間は heartbeat を送る）。
   どれかが `restarting` になった、再起動の回数が増えた、OOM で殺された（エラー文にその旨を入れる）、netbox-worker・postgres・redis・mcp が `exited` になった、mcp が unhealthy になった、のいずれかなら、待たずに失敗とする。
   MCP サーバーを外したときは mcp を見ない（`up --remove-orphans` で消える）
6. NetBox が実際に有効にしたプラグイン（`settings.PLUGINS`。netbox コンテナの中で manage.py を使って読む）が、要求した組み合わせと一致することを確かめる。一致しなければ retryable=false で失敗する（イメージを組み直していないなど、理由をエラー文に書く）。要求にカタログにないプラグインがあっても retryable=false で失敗する
7. `manage.py` で管理者を作る（ユーザー名は `admin`、メールは所有者のもの）。すでに `admin` がいれば作らず、保存してある初期パスワードが合うか（`check_password`）を確かめる。
   結果は `created`（作った）、`exists_same`（いて、パスワードが合う）、`exists_other`（いて、パスワードが合わない）のどれか
8. Traefik の設定 `TRAEFIK_DYNAMIC_DIR/tenant-<netbox_id>.yml` を、一時ファイルに書いてから rename で置く
9. 公開 URL が応答することを Traefik 経由で確かめる（`/login/` が 200。MCP サーバーを動かすなら、続けてトークンなしの `GET /mcp` が MCP サーバーの 401 を返すこと）
10. まだ通知していなければ、7. の結果が `created` か `exists_same` のときだけ、notifier に `instance_ready` を依頼する（初期パスワードを含む。job の instance に `ttl_days`・`extend_days`・`extend_window_days` があれば data にも入れる）。通知が済んだら初期パスワードを STATE_DIR から消す。`exists_other` のときは通知しない（ログに残す）
11. tenant に complete を送る。result は `{netbox_version, netbox_image}`（`netbox_image` は 2. のタグ。タグが無ければイメージ ID）

途中で失敗したら、起動したものは残したまま fail を送る（再試行は同じ手順をやり直せるよう、どの手順も冪等にする）。

### reconfigure

1. 今の構成（保存してある compose の `NAAS_PLUGINS` と、サービス `mcp` の有無）を控える
2. 記録したイメージで、job の instance の `plugins` と `mcp_enabled` で compose を描いて `up -d` し、healthy を待ち、プラグインの組み合わせを確かめる（provision の 5〜6 と同じ）
3. 2. が失敗したら、控えた構成で compose を描き直して `up -d` し、healthy に戻るのを待つ。戻ったら fail に `rolled_back: true` を付けて送る（tenant は plugins と mcp_enabled を元に戻して running にする）。戻せなかったら `rolled_back` を付けずに fail を送る。
   Traefik の設定は 4. まで書き換えないので、巻き戻したときは元の構成の経路のまま残る
4. 成功したら Traefik の設定を置き直し（MCP サーバーの経路を足すか外す）、公開 URL を確かめて complete を送る。外したときは、コンテナが消えてから経路が外れるまでの短いあいだ `/mcp` は Traefik の 502 になる

外したプラグインの表は DB に残す。

### restart

利用者の再起動。テナントのコンテナ（netbox、netbox-worker、postgres、redis と、保存してある compose に MCP サーバーがあれば mcp）を、作り直さずに止めて起動し直す。
設定ファイル（compose、env）、Traefik の設定、秘密、イメージと網の記録は書き換えず（今あるものをそのまま使う）、データのボリュームには触れない。段階は `restart` → `wait_healthy`。

1. 対象を決めて確かめる：プロジェクト名は `naas-t-<netbox_id>`、compose ファイルは `STATE_DIR/<netbox_id>/compose.yaml`（reconfigure・destroy と同じ。netbox_id は先に規則で検査し、通らなければ docker を呼ばずに retryable=false）。
   状態（`secrets.json`）か compose ファイルが無い、または `docker compose ps --all` に対象のサービスのコンテナが 1 つでも無ければ、止めも起動もせず、構築し直さずに retryable=false で失敗する（エラー文は「コンテナが見つからないので再起動できず、やり直しても直らない。利用者に削除して申請し直してもらうか、ホストで手で直す」の意味）。
   管理者ポータルの「やり直す」は restart を積み直すだけで、画面から構築し直す操作は無い。取れる手は、利用者に削除して申請し直してもらう（データは残らない）か、管理者がホストで欠けたものを手で戻してから「やり直す」を押すこと
2. `docker compose stop --timeout 30`（依存する側から止める：netbox-worker と mcp → netbox → postgres と redis）→ `docker compose start`（依存される側から起動する：postgres と redis → netbox → netbox-worker と mcp。`depends_on` の `service_started` を待ってから次を起動する）。
   どちらもプロジェクト名と compose ファイルを付けて呼び、ほかのプロジェクトのコンテナには触れない。
   `docker compose restart` は使わない（`depends_on` に `restart: true` が無い依存を無視して全部を同時に再起動するので、DB が先に上がる順が保証されない）。`up -d` も使わない（コンテナや網が欠けていると作ってしまう。`start` はコンテナも網も作らず、イメージも取りに行かない）
3. 起動を確かめる（provision の 5. と同じ。netbox が healthy、ほかが running（healthcheck があれば healthy）、mcp があれば healthy。最長 `HEALTH_TIMEOUT`）。再起動の回数は起動したあとの値を起点に数える（docker は手で起動したコンテナの回数を 0 に戻す）。
   プラグインの確認、Traefik の設定と公開 URL の確認、管理者と通知は行わない
4. complete の result は provision と同じ形（`netbox_version`、`netbox_image`）。
   止めたあとで失敗したら（stop・start・3. の失敗）、このプロジェクトの止まったまま（exited、created）のコンテナを `docker compose start` で起動してみてから（段階 `recover`）、元の失敗を fail で送る（retryable）。
   ジョブが止められた（停止、ロックの喪失、期限切れ）ときは起動を試みない（停止のときは release で返し、やり直しで起動し直す）。巻き戻しは無い

ジョブのログ（`docs/job-log-design.md` 4 章）には、段階の行、`stop` と `start` の出力（段階 `restart`）、起動し直したコンテナの `start` を始めてからのログ（段階 `wait_healthy`。コンテナは作り直さないので `Created` は古いままで、`StartedAt` で判定する）が残る。
`stop` の前の普段のログ（アクセスログなど）は残さない。

### destroy

Traefik の設定を消す → `docker compose down -v` → ラベルで残ったコンテナ・ボリューム・網を消す → `STATE_DIR/<netbox_id>/` を消す（網のアドレスとイメージの記録もここで消える＝解放）。存在しなくても成功とする。

### NetBox イメージ

`services/provisioner/netbox-image/` に置く。`netboxcommunity/netbox:latest` を土台に、プラグイン一覧の全パッケージを入れる（利用者の要件が「承認時点の最新版をデプロイ」のため、土台は最新を追う）。
`/etc/netbox/config/plugins.py` は環境変数 `NAAS_PLUGINS` と、イメージに焼き込んだカタログ（`/opt/netbox/naas/allowed-plugins.json`）を読んで `PLUGINS` と `PLUGINS_CONFIG` を決める。プラグインの設定の正本はカタログで、ほかから上書きしない。

組むのは `make netbox-image`。

- 組む前に土台を pull して digest に固定し、その中の NetBox の版を読んで表示する
- できたイメージに、変わらないタグ `naas-netbox:<NetBox の版>-<カタログのハッシュ先頭 12 桁>` と `naas-netbox:current` の両方を付ける
- 同じ土台とカタログで組んだイメージが既にあれば組み直さない（組み直すと同じタグが別のイメージ ID に移るため。`REBUILD=1` で組み直す）。テナントはイメージ ID で固定しているので、タグが移っても動き続ける。使われなくなった古いイメージはそのイメージを使うテナントが無いことを確かめてから消す
- ラベル `io.naas.netbox-version`（NetBox の版）、`io.naas.catalog-sha256`（カタログのハッシュ）、`io.naas.base-image`（土台の digest）、`io.naas.image-src-sha256`（イメージに焼き込む NaaS のファイル：Dockerfile、plugins.py、naas_security.py など）を付ける。この 4 つが同じなら組み直さない
- provisioner の `NETBOX_IMAGE` の既定は `naas-netbox:current`。組み直しても、既存のテナントは記録したイメージのまま動く（新しいイメージは、新しく構築するテナントから使われる）

一覧に載せるのは、最新の NetBox で実際に起動とマイグレーションが通ると確かめたプラグインだけにする（`make verify-catalog`）。

### Traefik の設定（1 テナント 1 ファイル）

```yaml
http:
  routers:
    tenant-<id>:
      rule: Host(`<id>.<BASE_DOMAIN>`) && !(Path(`/mcp`) || PathPrefix(`/mcp/`))
      entryPoints: [<TRAEFIK_ENTRYPOINT>]
      service: tenant-<id>
      middlewares: [tenant-headers@file]
      tls: {}            # TRAEFIK_TLS=true のときだけ
    tenant-<id>_mcp:     # MCP サーバーを動かすテナントだけ
      rule: Host(`<id>.<BASE_DOMAIN>`) && (Path(`/mcp`) || PathPrefix(`/mcp/`))
      entryPoints: [<TRAEFIK_ENTRYPOINT>]
      service: tenant-<id>_mcp
      middlewares: [tenant-mcp@file]
      tls: {}            # TRAEFIK_TLS=true のときだけ
  services:
    tenant-<id>:
      loadBalancer:
        servers:
          - url: http://naas-t-<id>-netbox:8080
    tenant-<id>_mcp:
      loadBalancer:
        servers:
          - url: http://naas-t-<id>-mcp:8000
```

`tenant-headers` と `tenant-mcp` は `deploy/traefik/naas.*.yml` にある。`tenant-headers` は HSTS、nosniff、Referrer-Policy を付け、NetBox の Web サーバー（granian）が付ける `Server` ヘッダーを消す（`customResponseHeaders` で空にする）。
本番の `tenant-headers` には接続元ごとの回数の上限（`naas-tenant-ratelimit`）も付く。

- NetBox 本体のルーターは、MCP サーバーの有無にかかわらず `/mcp` と `/mcp/…` を除く。MCP サーバーの無いテナントの `/mcp` は、どのルーターにも合わないので Traefik の 404 になる（NetBox のログイン画面への転送にしない）。
  NetBox 4.7.6 は `/mcp` を使っていない（プラグインの画面は `/plugins/…` の下。Django の `resolve('/mcp')` が見つからないことを確かめた）
- MCP サーバーのルーターとサービスの名前は、netbox_id に使えない `_` で区切る（`tenant-<id>-mcp` にすると、netbox_id が `<id>-mcp` のテナントのルーターとぶつかる）
- `tenant-mcp` は、`tenant-headers` と同じヘッダー（本番は `naas-tenant-secure-headers`。uvicorn の `Server` ヘッダーも消える）と、MCP サーバー用の回数の上限 `naas-tenant-mcp-ratelimit`（接続元ごとに平均 10 回/秒、バースト 40。IPv6 は /64 ごと）をつないだもの。
  知らないトークンの要求は MCP サーバーが 1 回ずつ NetBox に問い合わせるので、NetBox の画面（平均 50、バースト 200）より小さくする。開発（`naas.dev.yml`）にも同じ上限を付ける
- streamable HTTP の応答（POST の SSE と、サーバーからの通知を受ける GET の SSE）は Traefik 越しに流れる。Traefik v3.7.20 の既定の設定（`respondingTimeouts.readTimeout` 60 秒、`idleTimeout` 180 秒。本番も変えていない）で、
  GET の SSE を 200 秒開いたまま、そのあいだに別のセッションからツールを 100 回呼んでも切れず、セッションを閉じる（DELETE）と終わることを確かめた（provisioner の結合試験 `TestMeasureMCP`）

### 環境変数

`TENANT_URL`、`NOTIFIER_URL`、`PROVISIONER_API_TOKEN`（tenant を呼ぶとき）、`INTERNAL_API_TOKEN`（notifier を呼ぶとき）、`BASE_DOMAIN`、`PUBLIC_SCHEME`、`PUBLIC_PORT`、`STATE_DIR`（既定 /var/lib/naas/tenants）、
`TRAEFIK_DYNAMIC_DIR`、`TRAEFIK_ENTRYPOINT`（websecure か web）、`TRAEFIK_TLS`、`TRAEFIK_PROBE_URL`（例 `http://traefik:80`。Host ヘッダーを付けて確かめる）、
`TENANT_EDGE_NETWORK`、`TRAEFIK_TENANT_EDGE_IP`（`TENANT_EDGE_NETWORK` での Traefik のアドレス。必須。本番と開発は 198.18.16.2。MCP サーバーの `FORWARDED_ALLOW_IPS` に渡す）、`TENANT_SUBNET_POOL`（既定 `198.18.0.0/20`）、`NETBOX_IMAGE`、`PLUGIN_CATALOG_FILE`、`MAX_CONCURRENT_JOBS`（既定 1）、`WORKER_ID`

資源の上限（省略時は既定値）。初回のマイグレーションのときだけ一時的に多く使い、定常は小さいので、上限（`mem_limit`）と目安（`mem_reservation`）を分ける。
ホストにスワップがある場合は `*_MEMSWAP_LIMIT`（メモリとスワップの合計。compose の `memswap_limit`）でスワップの量を決める（既定は付けない。付けないと、ホストにスワップがあれば Docker の既定で上限と同じ量までスワップを使う）。
既定値は実測（NetBox 4.7.6、arm64）から決めた：初回の provision の最大は netbox 約 1020MiB（プラグイン 0 個）〜1160MiB（10 個）、worker 約 340MiB、postgres 約 80MiB。
定常（放置 5 分と、画面を数ページ開いたあと）は netbox 320〜410MiB、worker 270〜310MiB、postgres 60〜85MiB、valkey 11〜16MiB で、1 テナントの合計は 0 個で約 710MiB、10 個で約 810MiB。
プラグインを 11 個（Proxbox を足した）にしたときの測り直し（NetBox 4.7.6、arm64。上限を外して cgroup の `memory.peak` で測った）では、初回の netbox の最大は 0 個・Proxbox だけ・10 個・11 個のどれでも 1140〜1295MiB と回ごとのばらつきが大きく、以前の既定の上限 1280m にはほとんど余裕がなかった（上限 1280m で 11 個を動かした 1 回は上限に達し、ページキャッシュを捨てて続いた。OOM で落ちた回はない）。そのため既定の上限を 1536m に上げた。構築は同時に 1 件だけなので、上限に近づくテナントも同時に 1 つで、全体の容量の見積もり（定常の合計）は変わらない。
初回の起動（ログイン画面が返るまで）は 0 個で約 140 秒、10 個で約 215 秒、11 個で約 400 秒（Proxbox のマイグレーションが 100 件を超えるため）。起動の直後の netbox は 11 個で約 405MiB、worker は約 345MiB。

| サービス | メモリの上限 | メモリの目安 | CPU | プロセス数 |
|---|---|---|---|---|
| netbox | `NETBOX_MEM_LIMIT`（1536m） | `NETBOX_MEM_RESERVATION`（384m） | `NETBOX_CPUS`（1.0） | `NETBOX_PIDS_LIMIT`（512） |
| netbox-worker | `WORKER_MEM_LIMIT`（512m） | `WORKER_MEM_RESERVATION`（320m） | `WORKER_CPUS`（0.5） | `WORKER_PIDS_LIMIT`（512） |
| postgres | `POSTGRES_MEM_LIMIT`（256m） | `POSTGRES_MEM_RESERVATION`（96m） | `POSTGRES_CPUS`（0.5） | `POSTGRES_PIDS_LIMIT`（256） |
| redis | `REDIS_MEM_LIMIT`（96m） | `REDIS_MEM_RESERVATION`（16m） | `REDIS_CPUS`（0.25） | `REDIS_PIDS_LIMIT`（128） |
| mcp（MCP サーバーを動かすテナントだけ） | `MCP_MEM_LIMIT`（192m） | `MCP_MEM_RESERVATION`（96m） | `MCP_CPUS`（0.25） | `MCP_PIDS_LIMIT`（64） |

mcp の既定値は実測（netbox-mcp-server 1.4.0、arm64、Traefik 越し）から決めた：起動直後と放置 3 分は 81〜84MiB、5 つのセッションからツールを計 100 回呼んだあとは約 91MiB、作成からの最大（cgroup の `memory.peak`。ページキャッシュを含む）は約 103MiB、プロセス数（スレッド）は最大 9。
1 テナントの合計（プラグイン 0 個、起動直後）は MCP サーバーありで約 735MiB、うち mcp が約 81MiB。定常の合計は MCP サーバーの分（約 81〜91MiB、約 0.1 GiB）だけ増える。
付け外しの reconfigure は、netbox を作り直さないので数秒で終わる（外すのに 4 秒。プラグインの組み合わせも変えたときは、これまでどおり netbox が作り直される）。

### テナントを小さく動かす設定

| 対象 | 環境変数（既定） | 渡し方 |
|---|---|---|
| NetBox の Web | `NETBOX_WEB_WORKERS`（1）、`NETBOX_WEB_THREADS`（2）、`NETBOX_WEB_BACKPRESSURE`（未設定） | `GRANIAN_WORKERS`、`GRANIAN_BLOCKING_THREADS`（Python で同時に処理する要求をスレッド数に抑え、あふれた分は待たせる）。`GRANIAN_BACKPRESSURE` は `NETBOX_WEB_BACKPRESSURE` を設定したときだけ渡す（下の注） |
| netbox と netbox-worker の Python | `NETBOX_MALLOC_ARENA_MAX`（2。0 なら付けない） | `MALLOC_ARENA_MAX`（glibc のメモリ領域の数を抑える） |
| netbox-worker | — | rqworker を 1 つ。netbox が応答するまで待ってから起動する |
| postgres | `POSTGRES_SHARED_BUFFERS`（32MB）、`POSTGRES_MAX_CONNECTIONS`（30）、`POSTGRES_WORK_MEM`（2MB）、`POSTGRES_MAINTENANCE_WORK_MEM`（32MB） | `command` の `-c`。NetBox 側は `DB_CONN_MAX_AGE` の既定（0＝要求ごとに接続を閉じる）のままにし、接続数を Web のスレッド数＋worker に抑える |
| valkey | `REDIS_MAXMEMORY`（48m。空なら付けない）、`REDIS_MAXMEMORY_POLICY`（volatile-lru） | `--maxmemory`、`--maxmemory-policy`。DB 0 がタスクのキュー、DB 1 がキャッシュで、同じインスタンスにある。期限付きのキー（キャッシュと終わったジョブの結果）だけを追い出し、期限の無いキューは追い出さない |

Granian の backpressure（`GRANIAN_BACKPRESSURE`）は、要求の数ではなく、ワーカーが同時に受け付ける**接続**の数を絞る（Granian の README の「Backpressure」の節。接続を受け付けるときに上限の枠を 1 つ取り、接続が閉じるまで返さない）。
Traefik は上流への接続を開いたまま（keep-alive）使い回すので、上限を小さくすると開いたままの接続だけで枠が埋まり、新しい接続を受け付けなくなる。
本番で上限を 2 にしていたとき、ブラウザーが静的ファイルを並行して取りにいくと一部が返らず、ページの読み込みが終わらなかった。
そのため既定では `GRANIAN_BACKPRESSURE` を渡さず、Granian の既定（backlog ÷ ワーカー数 ＝ 1024）に任せる。
同時に処理する要求はスレッド数（`GRANIAN_BLOCKING_THREADS`）で抑えられ、メモリもスレッド数とワーカー数で決まるので、接続の数は絞らない。
`NETBOX_WEB_BACKPRESSURE` を設定するときは、Traefik が上流ごとに開いたまま持つ接続の上限（`maxIdleConnsPerHost` の既定 200）より大きくする必要があり、256 未満の値は provisioner が起動時に断る。

### MCP サーバー

テナントごとに、公式の NetBox MCP サーバー（`netboxlabs/netbox-mcp-server`、Apache-2.0）を任意のサービス `mcp` として動かせる。
申請では既定で有効（外せる）で、稼働後もプラグインの変更と同じ画面・同じ reconfigure で付け外しできる（5 章の `mcp_enabled`）。
プラグイン（NetBox のイメージに入るもの）とは別のコンテナで、NetBox のイメージを組み直さずに付け外しできる。対象は、HTTP のヘッダーを指定できる MCP クライアント（Claude Code など）。OAuth は作らない。

一次情報（v1.4.0 のソース、README、Dockerfile、公開されたイメージ）で確かめたこと：

| 項目 | 内容 |
|---|---|
| イメージ | `docker.io/netboxlabs/netbox-mcp-server:1.4.0`。multi-arch の index を digest で固定する（`services/provisioner/internal/stack/mcp-image.txt` の 1 行が元になる。provisioner が埋め込み、`make dev-up` と `make prod-up` が同じファイルを読んで先に pull する）。linux/amd64 と linux/arm64 がある。Python 3.15（alpine）、FastMCP 4.2.3、uvicorn |
| 実行ユーザー | イメージの `appuser`（uid 10001）。書き込む場所は要らないので `read_only: true` で動く |
| 待ち受け | `HOST`（既定 127.0.0.1。コンテナでは 0.0.0.0 にする）、`PORT`（既定 8000）。streamable HTTP の経路は `/mcp` |
| ツール | 読み取りだけ（`netbox_get_objects`、`netbox_get_object_by_id`、`netbox_get_changelogs`、`netbox_search_objects`。どれも `readOnlyHint`） |
| 認証 | `TOKEN_PASSTHROUGH=true`（`TRANSPORT=http` が必須）。クライアントは自分の NetBox の API トークンを `Authorization: Bearer <トークン>` で送る（v1 のトークンも Bearer で送る。NetBox へは v2 なら `Bearer`、v1 なら `Token` に直して渡す）。サーバーは受け取ったトークンを NetBox の `/api/authentication-check/` で確かめ（60 秒キャッシュ）、ツールの呼び出しもそのトークンで行う。トークンの無い要求、NetBox が断るトークンは 401、NetBox に届かないときは 503 |
| 共有のトークン | passthrough では `NETBOX_TOKEN` と `MCP_AUTH_TOKEN` を設定すると起動しない。サーバーは NetBox のトークンを持たない |
| ヘルスチェック | 専用の口は無い。トークンなしの `GET /mcp` に 401 が返る（NetBox は呼ばない）ことで確かめる |
| 外向きの通信 | 起動時の表示（バナー）で PyPI に版を確かめに行く。`FASTMCP_SHOW_SERVER_BANNER=false`、`FASTMCP_CHECK_FOR_UPDATES=off` で止める |
| プラグインのモデル | 読めない。プラグインの種類（netbox_bgp など）をツールの対象に足す `ENABLE_PLUGIN_DISCOVERY` は既定で無効で、共有のトークンが必要なため passthrough では有効にできない。読めるのは NetBox 本体のモデルだけ |
| Host ヘッダーの検査 | FastMCP の Host・Origin の検査は既定で無効（設定 `http_host_origin_protection` の既定が false）。Traefik の経路が Host で絞るので、有効にしない |

compose の `mcp`（provisioner が描く）：

- 環境変数は `NETBOX_URL=http://netbox:8080/`、`TRANSPORT=http`、`HOST=0.0.0.0`、`PORT=8000`、`TOKEN_PASSTHROUGH=true`、`LOG_LEVEL=INFO`、`FASTMCP_SHOW_SERVER_BANNER=false`、`FASTMCP_CHECK_FOR_UPDATES=off`、`FORWARDED_ALLOW_IPS=<TRAEFIK_TENANT_EDGE_IP>`。秘密の env ファイルは読まない
- NetBox へはテナント専用の網で直接つなぐ（`http://netbox:8080/`。netbox の `ALLOWED_HOSTS` に `netbox` を入れてある）。このため、ツールの結果に含まれる NetBox の `url`（API の URL）は `http://netbox:8080/api/…` という内部の名前の URL になり、利用者の端末からは開けない。
  API のトークンの認証に CSRF は関係しない。テナントの網の中の平文の HTTP なので、MCP サーバーは起動時に「NETBOX_URL uses plain HTTP」の警告を出すが、通信はホストの外に出ない
- `naas-tenant-edge` にもつなぎ、別名を `naas-t-<id>-mcp` とする。Traefik はこの別名の 8000 番につなぐ。ホストのファイアウォールは、この網では Traefik との通信だけを通す（13 章）。MCP サーバーは Traefik から受けるだけなので、その前提のまま動く
- uvicorn は既定で、127.0.0.1 から来た X-Forwarded-For・X-Forwarded-Proto しか信じない。そのままだと、`/mcp/` への要求の転送先（307 の `Location`）が `http://` になり（クライアントによってはトークンを平文で送り直しうる）、アクセスログの接続元も Traefik になる。
  `FORWARDED_ALLOW_IPS` に tenant-edge 網での Traefik のアドレスだけを入れ、Traefik が付けるヘッダーだけを信じる（Traefik は外から来た X-Forwarded-* を信じずに付け直す）。
  結合試験で、Traefik から `X-Forwarded-Proto: https` を付けると `Location` が https になること、テナントの網のほかのコンテナから同じヘッダーを付けても http のままであること、アクセスログの接続元が Traefik でないことを確かめた
- `depends_on` は netbox（`service_started`）。NetBox が起動中でも MCP サーバーは起動し、そのあいだの要求は 503 になる
- NetBox から見た接続元は MCP サーバーのアドレス（テナントの網）になる。トークンの Allowed IPs を利用者の端末のアドレスで絞ると、そのトークンは使えない
- MCP のセッションは、トークンではなく NetBox の利用者に結び付く。同じ利用者の別のトークンなら同じセッションを使えるが、別の利用者のトークンやトークンなしでは使えない（結合試験で確かめた）

利用者ポータルのインスタンスの画面には、有効で稼働中のとき、URL（`mcp_url`）、Claude Code の接続例
`claude mcp add --transport http netbox https://<id>.<BASE_DOMAIN>/mcp --header "Authorization: Bearer <NetBox の API トークン>"`、
注意書き（トークンは利用者が NetBox の API Tokens の画面で作ること、Write enabled を外した読み取り専用のトークンを勧めること、プラグインのデータは読めないこと、OAuth で接続するクライアントには対応していないこと）を出す。

## 7. notifier

### API

| メソッドとパス | 入力 | 成功 |
|---|---|---|
| POST /v1/messages | template, to, data, idempotency_key | 202 `{id}`（同じ idempotency_key は二重に送らない） |
| GET /v1/messages?page=&per_page=&status= | | 一覧（本文は返さない。page は 1〜100000） |
| POST /v1/messages/{id}/retry | | 202 `{id, status: "queued"}`。failed の行を queued に戻し、再送の回数を数え直す。data が消えていれば 409 `data_purged`、failed でなければ 409 `not_failed` |

- トークンは 2 種類。`INTERNAL_API_TOKEN` はすべての操作ができる。`READONLY_API_TOKEN` は GET の一覧だけができ、POST は 403 `forbidden`（管理者ポータルにはこちらを渡す）

テンプレートと data（かっこ内は省略できる）：

| template | data |
|---|---|
| verify_email | name, verify_url,（brand_name） |
| password_reset | name, reset_url,（brand_name） |
| account_exists | login_url, reset_url,（brand_name） |
| passkey_changed | name, action（added / removed）, passkey_name,（account_url）,（brand_name） |
| request_received | name, netbox_id, fqdn |
| admin_new_request | netbox_id, requester_email, admin_url |
| request_rejected | name, netbox_id, reason |
| instance_ready | name, netbox_id, url, admin_username, admin_password,（ttl_days, extend_days, extend_window_days） |
| instance_deleted | name, netbox_id |
| instance_expiring | name, netbox_id, url, expires_at, days_left, portal_url,（extend_days。既定 30） |
| instance_extended | name, netbox_id, expires_at |
| instance_expired | name, netbox_id |

- `brand_name` は本文と HTML の外枠に出すサービス名（auth が `BRAND_NAME` を入れる。省略時は「NetBox as a Service」）。ほかのテンプレートでは無視する
- URL 型の項目（`*_url`、`url`）は、ホストが `ALLOWED_URL_HOSTS` に合うものだけを受け付ける（合わなければ 422）
- 日数の項目（`days_left`、`ttl_days`、`extend_days`、`extend_window_days`）は整数（JSON の数か、数字だけの文字列）。`instance_ready` は 3 つの日数がそろったときだけ、有効期限と延長の案内を本文に出す
- `expires_at` は表示用の文字列で、tenant が JST の「2027年1月27日」の形に整えて渡す
- `messages(id, idempotency_key UNIQUE, template, to_addr, subject, data JSON, status ENUM('queued','sent','failed'), attempts, last_error, next_attempt_at, created_at, sent_at, failed_at)`
- 送信に成功したら `data` を空にする（初期パスワードを残さない）
- 失敗したら間隔を広げながら 6 回まで再送する。中継先の 5xx でも、接続・EHLO・MAIL FROM の段階のものと 5.7.x（ポリシーによる拒否）、5.4.x は再送する。RCPT TO と DATA で宛先や内容が原因の 5xx（5.1.x など）だけを、すぐに failed にする
- failed にした行の `data` は `FAILED_DATA_RETENTION`（既定 24h）だけ残し（その間は retry で再送できる）、過ぎたら消す。sent / failed の行は `MESSAGE_RETENTION`（既定 90d）を過ぎたら消す
- 差出人は `MAIL_FROM`（`NetBox as a Service <naas-admin@iikanzi.com>`）。text と HTML の両方を付ける。Message-ID のドメインは差出人と同じにする

### 環境変数

`DB_DSN`、`INTERNAL_API_TOKEN`、`READONLY_API_TOKEN`（省略可。`_FILE` 可）、`SMTP_HOST`、`SMTP_PORT`、`MAIL_FROM`、`MAIL_ENVELOPE_FROM`（省略可。SMTP の MAIL FROM に使う。本番は `bounce@naas.iikanzi.com`）、
`ALLOWED_URL_HOSTS`（必須。カンマ区切り。`*.naas.iikanzi.com` のように先頭だけワイルドカードにでき、ラベル 1 つ分に合う。ポートを書かない項目は既定のポート（80 / 443）だけに合う。本番は `naas.iikanzi.com,*.naas.iikanzi.com,id.iikanzi.com,koukichi-test.snow-kardashev.ts.net:8443`）、
`REQUIRE_HTTPS_URLS`（既定 false。本番は true）、`SMTP_TIMEOUT`（既定 60s。lease の 10 分より 1 分以上短くする）、`FAILED_DATA_RETENTION`（既定 24h）、`MESSAGE_RETENTION`（既定 90d）

正常停止のときは送信中の 1 通を `SMTP_TIMEOUT` まで待つので、compose の `stop_grace_period` はそれより長くする（既定の値なら 90s）。

返信は受け付けない。全メールの末尾に「このメールは送信専用です」と書く。

## 8. mailserver

- Postfix と OpenDKIM を 1 つのコンテナで動かす。内部網（`RELAY_NETWORKS`）からの中継だけを受ける
- 送信専用で、返信は受けない。ヘッダーの From は `naas-admin@iikanzi.com`、エンベロープ From は `bounce@naas.iikanzi.com` とする
- バウンスだけは受ける：外からの 25/tcp では `BOUNCE_ADDRESS` 宛てだけを受け取って捨て（ログには残す）、それ以外の宛先は拒否する
- DKIM の鍵（RSA 2048）は初回起動時に作り、ボリュームに保存する。署名ドメインは `MAIL_DOMAIN`。DNS に登録する値は `print-dns` コマンドで出す
- 環境変数：`MAIL_DOMAIN`（iikanzi.com）、`MAIL_HOSTNAME`（mail.naas.iikanzi.com）、`BOUNCE_ADDRESS`（bounce@naas.iikanzi.com。ドメインは `MAIL_DOMAIN` と別にする）、`DKIM_SELECTOR`（naas1）、`RELAY_NETWORKS`、`PUBLIC_IP`、`RELAYHOST`（省略可。試験で Mailpit に流すときに使う）、`ALLOW_GATEWAY_RELAY`（省略可。下記）
- `RELAY_NETWORKS` に Docker の網のゲートウェイになりうるアドレス（既定経路のゲートウェイ、各サブネットの最初と最後のホストアドレス）が入っていたら起動しない。`ALLOW_GATEWAY_RELAY=1` のときだけ警告して起動する。/32 以外の指定には警告を出す
- 相手が対応していれば TLS で送る。IPv4 だけで送る
- キューの保存期間（`maximal_queue_lifetime`、`bounce_queue_lifetime`）は 1 日。届かないものは 1 日であきらめる

### 必要な DNS

| 名前 | 種類 | 値 |
|---|---|---|
| mail.naas.iikanzi.com | A | 103.202.216.12（DNS only） |
| 103.202.216.12 の逆引き | PTR | mail.naas.iikanzi.com |
| naas.iikanzi.com | MX | 10 mail.naas.iikanzi.com（バウンスの受け口） |
| naas.iikanzi.com | TXT | `v=spf1 ip4:103.202.216.12 -all`（エンベロープ From の SPF） |
| iikanzi.com | TXT | `v=spf1 ip4:103.202.216.12 -all` |
| naas1._domainkey.iikanzi.com | TXT | `v=DKIM1; k=rsa; p=…` |
| _dmarc.iikanzi.com | TXT | `v=DMARC1; p=quarantine; adkim=s; aspf=r` |

DMARC は DKIM（d=iikanzi.com、厳密一致）と SPF（naas.iikanzi.com、組織ドメインが一致）の両方で整合する。

## 9. portal

`services/portal` から `user-portal` と `admin-portal` の 2 つを作る。部品と CSS は共有する。
ログイン、登録、メール確認、パスワードの再設定、アカウント設定の画面は auth（ID 基盤）が持ち、portal は OIDC のクライアントとして auth とつながる（12 章）。

- ログインは `/login` から auth の `/authorize` へ送り（認可コード + PKCE）、`/auth/callback` で受ける。受け取ったアクセストークンを portal のセッションに持ち、リクエストのたびに userinfo で確かめる（30 秒までキャッシュ）
- ログアウトは portal のセッションを消してから auth の end_session へ送る。`id_token_hint` は付けない（ID トークンをセッションに持たないため）ので、auth が確認の画面を出してから `post_logout_redirect_uri` に戻す
- admin-portal は userinfo の `groups` に `naas-admin` がある人だけを通す（auth のクライアントの `required_group` でも絞る）
- Cookie は `naas_session`（セッション）、`naas_login`（ログインの途中の state と PKCE）、`naas_flash`（一度だけの知らせ）。admin-portal は `naas_admin_session` などの `naas_admin_*`。中身は `SESSION_KEY` で暗号化して署名する。HttpOnly、SameSite=Lax。`COOKIE_SECURE=true`（本番）では Secure を付け、名前に `__Host-` を付ける
- 状態を変える操作は POST とし、CSRF トークンを検査する
- user-portal は tenant を呼ぶ前に必ず `owner_id` が自分と一致することを確かめる
- 有効期限の日数（`ttl_days`、`extend_days`、`extend_window_days`）は tenant がインスタンスごとに返す値を表示する（portal には渡さない）
- 表示言語は日本語

| user-portal | 内容 |
|---|---|
| / | サービスの説明と、ログインへの導線（登録は auth の画面） |
| /login、/logout、/auth/callback | OIDC のログイン・ログアウト |
| /instances | 自分の NetBox の一覧と状態 |
| /instances/new | 申請（netbox_id の空きを `/api/netbox-ids/{id}` でその場で確かめる。プラグインを選ぶ。MCP サーバーのチェックボックスは最初からチェック済みで、外せる） |
| /instances/{id} | 状態、URL、有効期限、プラグインと MCP サーバーの変更（`POST /instances/{id}/plugins`。同じフォームで送り、同じ reconfigure で反映する。選べるプラグインが無いとき、一覧が取れないときは、プラグインのチェックボックスを出さず、plugins も送らない（入っているプラグインは変わらず、MCP サーバーだけを付け外しできる）。お知らせは、変えたものに合わせた文にする）、MCP サーバーの案内（有効で稼働中のとき。URL、Claude Code の `claude mcp add --transport http` の例、注意書き）、延長（`POST /instances/{id}/extend`）、再起動の入口（稼働中のときだけ）、削除（`POST /instances/{id}/delete`。netbox_id を打ち込んで確認） |
| /instances/{id}/restart | 再起動の確認（GET で画面を出し、POST で tenant の `POST /v1/instances/{id}/restart` を呼ぶ。CSRF あり、ID の打ち込みなし）。起きること（NetBox とデータベースなどをいったん止めて起動し直す、数分使えない、データは消えない）を書く。持ち主でなければ GET も POST も 404 にし、tenant の restart は呼ばない。稼働中でなければ tenant を呼ばずに詳細へ戻す（invalid_state のお知らせ）。受け付けたら詳細へ戻して「再起動を始めました」を出す。状態の取り直しは変更と同じ。409 は invalid_state のお知らせ、429 `restart_cooldown` は同じ画面に「あと N 分ほどで再起動できます」（`retry_after_seconds` か `Retry-After` を分に切り上げ。60 分を超えれば時間で出す。1 日を超える値は読まず「少し待ってから」）を出す |
| /instances/status、/instances/{id}/status | 処理中の画面が状態を取り直すための部分 |

| admin-portal | 内容 |
|---|---|
| /login、/logout、/auth/callback | OIDC のログイン・ログアウト |
| / | 承認待ちの一覧（`POST /instances/{id}/approve`、`POST /instances/{id}/reject`） |
| /instances、/instances/{id} | 全インスタンス、履歴、再試行（`/retry`）、延長（`/extend`）、再起動（`/restart`。稼働中のとき。利用者ポータルと同じ確認の画面を挟み、`actor_role=admin` で送るので間隔の制限はない）、削除（`/delete`）。詳細には MCP サーバーの有効・無効（有効なら URL）も出す。履歴とジョブでは restart を「再起動」と出す |
| /users | 利用者の一覧（auth の管理 API）。無効化（`POST /users/{id}/disabled`）、管理者にする・外す（`POST /users/{id}/admin`。`naas-admin` グループの出し入れ） |
| /plugins | プラグイン一覧の表示 |
| /mail | メールの送信履歴（notifier の一覧。読み取りだけのトークン） |
| /_authz/traefik | Traefik の管理ページの forwardAuth が呼ぶ認可の口（13 章「Traefik の管理ページ」）。管理者のセッションなら 204、未ログインはログインへの 302、管理者でなければ 403、auth に繋がらなければ 503、GET と HEAD のほかは 405。画面ではない（共通の処理を通さず、Cookie を書かない）。403 は sub を Warn で、204 は利用者ごとに 5 分に 1 回だけ sub を Info でログに残す |

処理中（approved、provisioning、updating、deleting）の画面は 5 秒おきに状態を取り直す。
updating のうち `active_job_type` が `restart` のものは、状態を「再起動中」「再起動の順番待ち」、順番待ちの案内を「再起動の順番を待っています」、詳細の文を再起動のものにする（3 つのポータルの詳細と一覧、管理者の順番待ち）。それ以外（項目の無い応答を含む）は「変更中」などの変更の表示。

環境変数（`services/portal/internal/config/`）：

| 変数 | 使うもの | 内容 |
|---|---|---|
| `PUBLIC_URL` | 両方 | 自分の公開 URL（パスなし） |
| `TENANT_URL`、`TENANT_API_TOKEN` | 両方 | tenant。トークンは user-portal が `user_portal_api_token`、admin-portal が `admin_portal_api_token`（`_FILE` 可） |
| `OIDC_ISSUER`、`OIDC_INTERNAL_URL`、`OIDC_CLIENT_ID`、`OIDC_CLIENT_SECRET`、`OIDC_REDIRECT_URL` | 両方 | 12 章。`OIDC_REDIRECT_URL` の既定は `PUBLIC_URL + /auth/callback` |
| `SESSION_KEY` | 両方 | Cookie の暗号化と署名の鍵（32 バイト以上。2 つの portal で別の値。`_FILE` 可） |
| `AUTH_ADMIN_URL`、`AUTH_ADMIN_TOKEN` | admin-portal | auth の管理 API（`http://auth-admin:8081`、`admin_portal_api_token`） |
| `NOTIFIER_URL`、`NOTIFIER_API_TOKEN` | admin-portal | notifier の一覧（`admin_portal_api_token`。notifier の `READONLY_API_TOKEN`） |
| `COOKIE_SECURE` | 両方 | 既定は `PUBLIC_URL` が https なら true |
| `BASE_DOMAIN`、`SUPPORT_EMAIL`、`LISTEN_ADDR` | 両方 | テナントの URL の表示、問い合わせ先、待ち受け（既定 `:8080`） |

### site-portal（ドメインの頂点の入口）

`https://iikanzi.com/`（`SITE_HOST`）に、各サービスへのリンクを並べる 1 枚のページを置く。同じ `services/portal` の別のバイナリ（`cmd/site-portal`、`internal/siteportal`、Dockerfile の target `site-portal`、compose のサービス `site-portal`）。

- 土台はほかのポータルと同じ（`internal/web` の `PortalSite`。共通の CSS とテンプレートの部品、セキュリティのヘッダーと CSP、`/healthz`・`/readyz`、ログ、OpenTelemetry の `naas-site-portal`）。ログイン、Cookie、DB、秘密、ほかのサービスの呼び出しを持たない。網は `edge` だけ
- 経路は `GET /`、`GET /robots.txt`（全体を許可）、静的ファイル。ほかは 404
- 載せるもの：NetBox as a Service（`USER_PORTAL_URL`）、Headscale as a Service（`HAAS_USER_PORTAL_URL`）、アカウント（`ID_URL` + `/account`。未ログインなら auth がログインへ送る）、問い合わせ先（`SUPPORT_EMAIL` があるときだけ）。
  管理者ポータルと Traefik の管理ページは載せない（Tailscale の中だけのもので、ホスト名を公開しない）
- リンク先は環境変数だけから作り、要求の Host などからは作らない。起動時に検査する：http(s) の絶対 URL で、利用者名・パス・クエリー・フラグメントを持たない。`PUBLIC_URL` が https（本番）ならリンク先も https に限る

| 変数 | 内容 |
|---|---|
| `PUBLIC_URL` | 自分の公開 URL（compose が `PUBLIC_SCHEME`、`SITE_HOST`、`PUBLIC_PORT` から組む）。ホスト名を画面の名前にし、https なら HSTS を付ける |
| `USER_PORTAL_URL`、`HAAS_USER_PORTAL_URL`、`ID_URL` | リンク先 |
| `SUPPORT_EMAIL`、`LISTEN_ADDR` | 問い合わせ先（省略可）、待ち受け（既定 `:8080`） |

経路は `deploy/traefik/naas.*.yml` の `naas-site-portal`：`Host(SITE_HOST)` だけ、本番は websecure と `le`（`tls.domains` に `SITE_HOST`、sans に `www.SITE_HOST`）、ミドルウェアは `naas-headers` と `naas-ratelimit`。
ほかのルーターとはホスト名が重ならないので、今ある経路の当たり方は変わらない。notifier の `ALLOWED_URL_HOSTS` には入れない（メールに載せない）。

`www.SITE_HOST`（`www.iikanzi.com`）は、ルーター `naas-site-www` が頂点へ転送するだけにする。

- `Host(www.SITE_HOST)` だけに当たる。サービスは中身を返さない `noop@internal` で、site-portal には要求を届かせない
- ミドルウェアは `naas-ratelimit`、`naas-headers`、`naas-site-www-redirect` の順。`naas-site-www-redirect` は `redirectRegex` で `https://SITE_HOST/<同じパスとクエリ>` へ恒久の転送をする（GET は 301、ほかのメソッドは 308）
- 証明書は `naas-site-portal` の `tls.domains` の sans で取り、`naas-site-www` は `tls: {}` だけを持って SNI で使う（テナントのルーターと同じ）
- `http://www.SITE_HOST/` は、web の入口の転送（`platform/compose.prod.yaml`）で `https://www.SITE_HOST/` へ行き、そこから頂点へ行く
- 開発は `http://www.localhost:8080/` を `http://localhost:8080/` へ転送する（web の入口。転送先は `PUBLIC_SCHEME` と `PUBLIC_PORT` から組む）
- ルーターと転送の中身は `make check-traefik` が確かめる。`noop@internal` を使うのはこのルーターだけ

## 10. ネットワークと公開

網のアドレスは 13 章の「ネットワークとアドレス」。

| 網 | 作るもの | つながるもの |
|---|---|---|
| `edge`（IPv4 と IPv6） | platform | Traefik（198.18.18.2、fd00:198:18:18::2）、user-portal、admin-portal、site-portal（edge だけ）、auth（公開側 :8080 だけを Traefik につなぐ）、provisioner（経路の確認） |
| `naas-tenant-edge`（ブリッジ `naas-tedge`） | platform | Traefik（198.18.16.2）、各テナントの netbox と mcp（MCP サーバーを動かすテナントだけ） |
| `mail` | platform | mailserver（198.18.19.2。開発は Mailpit が同じアドレスと別名 `mailserver` で受ける）、notifier（198.18.19.10） |
| `naas_internal`（`internal: true`。外へ出られない） | naas | mysql、auth、tenant、notifier、provisioner、user-portal、admin-portal |
| `naas-t-<id>_default` | テナント | テナントの netbox、worker、postgres、redis、mcp |

- テナントの NetBox は、その NetBox の管理者（利用者）がスクリプトを動かせるので、内部網にも `edge` にも `mail` にもつながない。provisioner も `naas-tenant-edge` にはつながない
- auth の管理 API（:8081）は内部網のアドレス（198.18.17.3）だけで待ち、内部網でだけ引ける名前 `auth-admin` で呼ぶ
- テナントの網からの外向きの通信はホストのファイアウォールで絞る（13 章、`deploy/firewall.sh`）
- Docker の網の分離だけでは足りない点：ホストに公開したポート（Traefik の 80/443/8443、mailserver の 25）は、別の網のコンテナからもそのコンテナの IP で届き、ホスト自身（各網のゲートウェイ）にも届く。テナントからのこれらの通信はファイアウォールの 198.18.0.0/15 とホスト宛ての規則で落とす（開発環境の Mac にはこの規則がないので、テナントから Traefik の edge 側のアドレスと Mailpit の画面のポートに IP で届く）

| 環境 | 利用者 | ID 基盤 | 管理者 | テナント |
|---|---|---|---|---|
| 本番 | https://naas.iikanzi.com | https://id.iikanzi.com | https://koukichi-test.snow-kardashev.ts.net:8443（Tailscale からだけ） | https://&lt;id&gt;.naas.iikanzi.com |
| 開発 | http://naas.localhost:8080 | http://id.localhost:8080 | http://naas.localhost:8081 | http://&lt;id&gt;.naas.localhost:8080 |

ドメインの頂点の入口（site-portal、9 章）は本番 https://iikanzi.com、開発 http://localhost:8080。Traefik の管理ページ（13 章）は管理者ポータルの `/traefik/dashboard/`。

開発では Traefik の web（:80）を 127.0.0.1:8080 に、admin（:8443）を 127.0.0.1:8081 に、Mailpit を 127.0.0.1:8025 に公開する。

本番の公開：80/443 は IPv4 と IPv6、8443（管理者ポータル）と 25（mailserver）は IPv4 だけ。利用者ポータル、ID 基盤、テナントの NetBox には IPv6 のクライアントからもつながり、Traefik と各サービスから見た接続元はクライアントの実際の IPv6 アドレスになる。何が IPv6 に対応し、何が IPv4 だけかは 13 章の「IPv6」。

## 11. リポジトリの構成

```
platform/compose.yaml        共有基盤（Traefik、共有の網とボリューム）
platform/compose.dev.yaml    開発（平文 HTTP、Mailpit、127.0.0.1 だけに公開）
platform/compose.prod.yaml   本番（Let's Encrypt、Tailscale の証明書のファイル、mailserver、25/tcp）
compose.yaml                 NaaS の共通の定義
compose.dev.yaml             NaaS の開発
compose.prod.yaml            NaaS の本番
deploy/env/                  設定（dev.env、prod.env.example → サーバーで prod.env）
deploy/traefik/              NaaS の経路（naas.dev.yml、naas.prod.yml）と、それを置く install.sh
deploy/auth/                 auth の OIDC のクライアント（clients.dev.yaml、clients.prod.yaml）
deploy/mysql/init/           DB とユーザーの作成
deploy/gen-secrets.sh        秘密の値を作る（secrets/、開発は secrets/dev/）
deploy/firewall.sh           ホストのファイアウォール（テナントの外向き、8443 の接続元）
plugins/catalog.yaml         プラグイン一覧
services/<name>/             各サービス
e2e/                         Playwright による結合試験
docs/                        設計と運用の文書
```

## 12. ID 基盤（auth の改訂）

4 章と 9 章のうち、ログインとセッションにかかわる部分をこの章で置き換える。

### ねらい

- auth を、NaaS に依存しない独立した ID 基盤にする。同じサーバーでこのあと動かす別のサービスも、同じアカウントでログインできるようにする
- 利用側のサービスとは OpenID Connect（認可コード + PKCE）だけでつながる。利用側は ID 基盤の DB も内部 API も知らなくてよい
- パスワードに加えて、パスキー（WebAuthn）でログインできるようにする

### 構成

```
ブラウザ ──► https://id.iikanzi.com          auth（ログイン、登録、アカウント設定、OIDC）
   │                    ▲
   │  OIDC（認可コード）  │ token / userinfo / jwks（内部網）
   ▼                    │
user-portal / admin-portal / このあと増えるサービス   ← OIDC のクライアント
```

- ログイン、アカウント登録、メール確認、パスワード再設定、アカウント設定（パスワード変更、パスキーの管理）の画面は、すべて auth が持つ。portal からはこれらの画面をなくし、auth へ送る
- 公開ホストは `id.iikanzi.com`（開発時は `id.localhost:8080`）。NaaS のドメインの外に置き、ほかのサービスからも中立に使えるようにする
- パスキーの RP ID は auth のホスト名（`id.iikanzi.com`）とする。パスキーの操作は必ず auth の画面で行うので、利用側のドメインが何であっても同じパスキーが使える。**RP ID をあとから変えると登録済みのパスキーが使えなくなる**ので、ホスト名は変えない前提で決める

### OIDC

- 実装は実績のあるライブラリを使い、JWT や暗号の処理を手書きしない（OP は zitadel/oidc など、WebAuthn は go-webauthn/webauthn）
- 出すもの：discovery（`/.well-known/openid-configuration`）、authorize、token、userinfo、jwks、end_session（RP 起点のログアウト）、revocation
- 認可コード + PKCE（S256）だけ。クライアントは機密クライアント（client_secret）。discovery の `token_endpoint_auth_methods_supported` に `none` は載せない
- 認可コードはクエリで返す。`response_mode` は空か `query` だけを受け付け、`form_post` などは利用側へ戻さずに auth の画面で知らせる
- スコープ：`openid profile email groups`。クレーム：`sub`（ユーザー ID）、`email`、`email_verified`、`name`、`groups`
- 署名鍵は初回起動時に作って DB に保存する（鍵の入れ替えに備えて複数持てる形にする）。DB には `MASTER_KEY` から導いた鍵で暗号化して置く（下の「鍵」）
- クライアントは設定ファイル（`OIDC_CLIENTS_FILE`、YAML）で登録する。サービスを足すときはここに 1 件足すだけ

```yaml
clients:
  - id: naas-user-portal
    name: NetBox as a Service
    secret_file: /run/secrets/oidc_user_portal_secret
    redirect_uris: ["https://naas.iikanzi.com/auth/callback"]
    post_logout_redirect_uris: ["https://naas.iikanzi.com/"]
    home_url: https://naas.iikanzi.com/   # 省略可。指定すると、アカウントの画面に「（name）に戻る」のボタンが出る（required_group が空のサービスだけ）
    required_group: ""            # 空なら誰でも。指定すると、そのグループの人だけログインできる
  - id: naas-admin-portal
    name: NaaS 管理
    secret_file: /run/secrets/oidc_admin_portal_secret
    redirect_uris: ["https://koukichi-test.snow-kardashev.ts.net:8443/auth/callback"]
    post_logout_redirect_uris: ["https://koukichi-test.snow-kardashev.ts.net:8443/login"]
    required_group: naas-admin
```

### 権限

- `role` をやめ、グループにする：`groups(id, name UNIQUE)`、`user_groups(user_id, group_id)`
- NaaS の管理者は `naas-admin` グループの人。起動時の bootstrap admin はこのグループに入る
- どのグループが何を意味するかは利用側が決める。auth はグループ名をクレームに載せるだけ
- `BOOTSTRAP_ADMIN_GROUPS` の先頭のグループ（既定 `naas-admin`）の「有効な最後の 1 人」は、管理 API で無効にすることもグループから外すこともできない（409 `last_admin`）。人数は有効な人（メール確認済みで無効化されていない人）だけを数える
- bootstrap は先頭のグループに有効な人が 1 人もいないときだけ動く。`BOOTSTRAP_ADMIN_EMAIL` の利用者がいなければ作る（確認済みとして）。すでにいる場合は、確認済みで有効ならグループに入れるだけで、パスワードは上書きしない。無効化されている利用者は有効に戻さず、メール確認が済んでいない利用者（他人が先に登録したかもしれない）は管理者にしない。どちらも警告をログに出すだけにする

### パスキー

- `passkeys(id, user_id, credential_id UNIQUE, public_key, sign_count, transports, aaguid, name, backup_eligible, backup_state, created_at, last_used_at)`
- 1 人が複数登録できる（上限 20）。アカウント設定の画面で、一覧（名前、登録日、最後に使った日）、追加、名前の変更、削除ができる
- 登録は discoverable credential（resident key 必須）、user verification 必須。同じ認証器の二重登録は excludeCredentials で防ぐ
- ログイン画面には「パスキーでログイン」ボタンを置く。押すとブラウザーがパスキーの選択を出す（メールアドレスの入力は要らない）。対応ブラウザーではメールアドレス欄の自動入力候補にもパスキーを出す（conditional UI）
- パスキーの追加・削除とパスワードの変更は、直近 10 分以内に本人確認（パスワードかパスキー）をしていることを条件にする。追加は始めるときと終えるときの両方で確かめる
- パスキーを足した・消したときは、本人にメールで知らせる
- パスワードを再設定したら、その利用者のパスキーをすべて消す（乗っ取った側が足したパスキーで、再設定のあとも入れてしまわないように）。再設定の画面と完了の画面にその旨を出し、パスキーがあった場合は `passkey_changed`（action=removed、passkey_name に消したものの名前）で知らせる。これが再設定の完了の知らせを兼ねる
- アカウントの作成にはこれまでどおりパスワードが要る（パスキーは追加の手段）。パスキーでのログインもメール確認済み・無効化されていないことを条件にする

### セッション

- auth は自分のドメインにだけログインセッションの Cookie を持つ（SSO の元になる）
- 利用側は OIDC で受け取ったアクセストークンを自分のセッションに持ち、リクエストのたびに userinfo で確かめる（結果は 30 秒までキャッシュしてよい）。無効化やログアウトでトークンが失効すると、利用側のセッションも切れる
- ログアウトは利用側のセッションを消してから auth の end_session へ送る

### 管理 API

内部網向けの管理 API（Bearer は `ADMIN_API_TOKEN`。管理者ポータル専用のトークンで、`INTERNAL_API_TOKEN` とは別の値）は残す。NaaS の管理者ポータルが利用者の一覧と無効化に使う。

- 管理 API（`/v1/*`）と `/readyz` は、公開側（`:8080`）とは別の待ち受け `ADMIN_LISTEN_ADDR`（既定 `:8081`）に置く。公開側では `/v1/` は 404。`/healthz` は両方にある。Traefik には `:8080` だけをつなぎ、`:8081` は内部網からだけ呼ぶ
- `GET /v1/users`、`GET /v1/users/{id}`、`PATCH /v1/users/{id}`（disabled）
- `PUT /v1/users/{id}/groups`
- 管理者のグループの有効な最後の 1 人を無効にする・グループから外す要求は 409 `last_admin`（上の「権限」）
- user の形は `{id, email, display_name, groups, email_verified, disabled, passkey_count, created_at}`
- 登録、ログイン、セッションの API（`POST /v1/users`、`/v1/sessions` など）は廃止し、画面と OIDC に置き換える

### 環境変数（auth）

`DB_DSN`、`INTERNAL_API_TOKEN`（auth が notifier を呼ぶときにだけ使う）、`ADMIN_API_TOKEN`（管理 API が受け付ける Bearer。`_FILE` 可）、`NOTIFIER_URL`、`PUBLIC_URL`（issuer。例 `https://id.iikanzi.com`）、`OIDC_CLIENTS_FILE`、
`BRAND_NAME`（画面とメールに出す名前。既定 `iikanzi ID`）、`DEFAULT_RETURN_URL`（利用側を経由せずにログインしたときの戻り先）、
`COOKIE_SECURE`（`PUBLIC_URL` が https のときに false にすると起動エラー）、`BOOTSTRAP_ADMIN_EMAIL`、`BOOTSTRAP_ADMIN_PASSWORD`（`_FILE` 可。読めなければ起動エラー）、`BOOTSTRAP_ADMIN_GROUPS`（既定 `naas-admin`）、
`MASTER_KEY`（必須。32 バイト以上。`_FILE` 可。例 `openssl rand -base64 48`）、`ADMIN_LISTEN_ADDR`（管理 API の待ち受け。既定 `:8081`）、
`TRUSTED_PROXIES`（X-Forwarded-For を信じる直接の接続元。CIDR をカンマ区切り。既定は空で、そのときは X-Forwarded-For を見ない。本番は `edge` 網での Traefik のアドレス。Traefik のアドレスを固定して /32 で書くのが望ましい。網全体 `198.18.18.0/24` を書くと、同じ網のほかのサービスも X-Forwarded-For を偽れる）、
`RATE_LIMIT_WINDOW`（既定 `10m`）、`RATE_LIMIT_LOGIN_PER_IP`（60）、`RATE_LIMIT_AUTHORIZE_PER_IP`（120）、`RATE_LIMIT_MAIL_PER_IP`（20）、`RATE_LIMIT_LOGIN_PER_EMAIL`（30）、`RATE_LIMIT_MAIL_PER_EMAIL`（5）（下の「回数の上限」。0 で上限なし）

### 環境変数（利用側。portal の場合）

`OIDC_ISSUER`（公開 URL）、`OIDC_INTERNAL_URL`（token・userinfo・jwks を内部網から呼ぶときの URL。例 `http://auth:8080`）、
`OIDC_CLIENT_ID`、`OIDC_CLIENT_SECRET`、`OIDC_REDIRECT_URL`、`AUTH_ADMIN_URL`（管理 API。admin-portal だけ。例 `http://auth-admin:8081`。内部網でだけ引ける名前）、`AUTH_ADMIN_TOKEN`（auth の `ADMIN_API_TOKEN` と同じ値。admin-portal だけ）

### メール

auth が notifier に依頼するテンプレートは `verify_email`、`password_reset`、`passkey_changed`（data: name, action（added / removed）, passkey_name, account_url）、
`account_exists`（data: login_url, reset_url。登録済みのアドレスで登録しようとした人に、ログインか再設定を案内する）。
文面は特定のサービス名に寄せず、`BRAND_NAME` を使う。auth はどのテンプレートにも任意の項目 `brand_name`（`BRAND_NAME` の値）を付ける。
URL 型の項目（verify_url、reset_url、account_url、login_url）は必ず `PUBLIC_URL` のホストにする（notifier は URL のホストを許可リストで検査する）。
メール確認が済んでいない宛先へのメール（確認メール、未確認のアカウントへの再設定のメール）の `name` には、表示名ではなく固定の呼びかけ（「ご利用者」）を入れる。表示名は登録した人が自由に書けるので、他人のアドレスで登録して文面を送り付けられないようにする。

### Cookie

- auth が出す Cookie は、ログインセッション（`iid_session`）、CSRF（`iid_csrf`）、一度だけの知らせ（`iid_flash`）、再設定のトークン（`iid_reset`）、メール確認の結果（`iid_verify`）
- `COOKIE_SECURE=true` のときは、すべて名前に `__Host-` を付け、Secure・Path=/・Domain なし・HttpOnly・SameSite=Lax にする。同じ登録ドメインの別のサブドメイン（利用者が任意のページを配れるテナントの NetBox）から上書きされないようにするため
- `COOKIE_SECURE=false`（開発時の http）のときは接頭辞を付けない。既定は `PUBLIC_URL` が https なら true

### メール確認・再設定のリンク

- URL の形は `/verify?token=`、`/reset?token=` のままとする（リバースプロキシのアクセスログにはパスとクエリーを残さない）
- トークン付きの URL への応答には `Referrer-Policy: no-referrer` を付け、トークンを使ったら（再設定はトークンを署名付きの Cookie に移したら）すぐに、トークンの無い URL（`/verify`、`/reset`）へ転送する
- ほかの画面は `Referrer-Policy: same-origin` とする（`no-referrer` にするとフォームの送信で `Origin: null` になり、CSRF の検査と両立しないため）。外のサイトへは Referer を送らない

### 画面と OIDC の細目（実装で決めたこと）

- ログインセッションは 12 時間。アクセストークンは不透明な値（auth の DB で失効を管理）で、既定 12 時間。クライアントごとに `access_token_ttl`（5m〜24h）で変えられる。refresh token は出さない
- 認可コードは 1 回限りで 2 分。ID トークンは RS256 で 10 分
- end_session は `id_token_hint` があればその場で、なければ auth の確認画面を経てログアウトする。ログアウトではそのセッションから発行したアクセストークンもすべて失効させる
- パスワードの変更は現在のパスワードの入力をもって本人確認とする（変更すると、ほかの端末のセッションとトークンを失効させる）
- ログインの失敗の制限（15 分に 5 回で 15 分）は、パスワードの変更と本人確認の画面でのパスワードの誤りにも数える
- 失敗の制限はパスワードを照合する前に試行の行を `login_attempts` に入れ、それより前の試行（失敗と、ほかのリクエストが照合中のもの）を数えて判定する。行の追加と数え上げはメールアドレスごとの名前付きロック（`GET_LOCK`）の中で行い、照合（argon2）はロックの外で行う。同じメールアドレスへ同時に大量に送っても、照合まで進むのは上限の回数まで。失敗した行はそのまま失敗の記録になり、成功したらその行までの記録を消す。ロック中で照合しなかった行と、パスワードは正しいが未確認・無効化だった行は消す
- パスワードを再設定したら、そのメールアドレスの失敗の記録を消す（ロックされた人が再設定してすぐに入れるように）
- アカウントの登録の画面は登録済みのアドレスでも未登録のアドレスでも同じ「確認メールを送りました」を出す（状態コードも同じ 200）。登録済みの宛先には `account_exists` を送り、アカウントは変えない（無効化されたアカウントには送らない）
- メール確認が済まないまま 7 日たったアカウントは、定期の掃除で消す（他人のアドレスで登録されたまま放置されたアカウントが、本人の登録を妨げ続けないように）
- `prompt=none` で、ログイン済みでも利用側の `required_group` を満たさないときは、画面を出さずに利用側へ `error=access_denied` を返す
- `/oauth/token` と `/userinfo` の応答には `Cache-Control: no-store` を付ける
- 画面の CSP の `form-action` には、`'self'` と、その画面のフォームを送ったあとに転送されうる先のオリジンだけを載せる（ブラウザーは転送先も `form-action` で検査する）。
  認可要求の途中のログイン画面はその要求の `redirect_uri` のオリジン、end_session の確認画面はその要求の戻り先のオリジン、直接開いたログイン画面は既定の戻り先（`DEFAULT_RETURN_URL`＝利用者ポータル）のオリジン。
  それ以外の画面（登録、再設定、アカウント、権限がありません など）は `'self'` だけ。登録済みのクライアントを全部並べると、関係のない人に管理者ポータルのホスト名（Tailscale の中だけの名前）を見せてしまうため。
  公開側の応答（画面、discovery、jwks、エラー画面、静的ファイル）にほかのクライアントの URL が出ないことは、`leak_integration_test.go` で確かめる

### 回数の上限

公開側の未認証の経路に、接続元 IP ごとと宛先のメールアドレスごとの上限を置く。複数台で動かしても効くよう、DB の `rate_limits`（固定窓。窓ごとの回数）で数える。窓の長さは `RATE_LIMIT_WINDOW`（既定 10 分）。

| 経路 | 接続元 IP ごと | メールアドレスごと |
|---|---|---|
| `POST /login` | `RATE_LIMIT_LOGIN_PER_IP`（60） | `RATE_LIMIT_LOGIN_PER_EMAIL`（30） |
| `POST /passkeys/login/begin` | `RATE_LIMIT_LOGIN_PER_IP`（60。ログインとは別に数える） | — |
| `/authorize` | `RATE_LIMIT_AUTHORIZE_PER_IP`（120） | — |
| `POST /signup`、`POST /forgot`、`POST /verify/resend` | `RATE_LIMIT_MAIL_PER_IP`（20。3 つの合計） | `RATE_LIMIT_MAIL_PER_EMAIL`（5。宛先ごとに 3 つの合計） |

- 超えたら 429 と `Retry-After` を返す。画面には「しばらく時間をおいてください」と待つ時間（分）を出し、`/passkeys/` には JSON の `too_many_requests` を返す
- メールアドレスごとの上限は登録の有無にかかわらず同じように数えるので、応答から登録の有無は分からない。DB にはメールアドレスや IP アドレスをそのまま残さず、「用途と値」の SHA-256 で数える
- 接続元 IP は、直接の接続元が `TRUSTED_PROXIES` に入っているときだけ、X-Forwarded-For を右端からたどって、信頼するプロキシーでない最初のアドレスを使う。それ以外は直接の接続元を使う。IPv6 は /64 ごとに数える（Traefik の回数の上限も IPv6 は /64 ごと。13 章「IPv6」）

### 鍵

- `MASTER_KEY`（必須、32 バイト以上）から、用途ごとの info を変えて HKDF-SHA256 で 32 バイトの鍵を導く。用途は DB に置く秘密の暗号化（AES-256-GCM）、アクセストークンと認可コードの暗号化（zitadel/oidc の CryptoKey）、CSRF トークン（HMAC）、署名付きの短い Cookie（HMAC）。同じ鍵を AES と HMAC の両方には使わない
- DB の `oidc_signing_keys.private_key` と `secrets.value` は上の鍵で暗号化して置く（表と行の名前を追加データに入れ、行の入れ替えを防ぐ）。暗号化の前の平文の行が残っていれば、起動時に暗号化し直す
- `MASTER_KEY` を変えると、署名鍵を読めなくなって起動できず、発行済みのアクセストークンも使えなくなる。変えないこと（入れ替えの手順はまだない）。`MASTER_KEY` は DB とは別にバックアップする

### マイグレーション

- MySQL の DDL はトランザクションに入らないので、マイグレーションの各文は途中で落ちても起動し直せば最後まで進むように書く。`CREATE TABLE IF NOT EXISTS`、`DROP TABLE IF EXISTS`、`INSERT IGNORE` を使い、それで書けない `ALTER TABLE` には直前の行に `-- @if column_exists users role` のような条件を書く（MySQL 8.4 には `ADD COLUMN IF NOT EXISTS` が無いため、Go 側で information_schema を見て判定する。条件は `table_exists`／`table_missing`／`column_exists`／`column_missing`／`index_exists`／`index_missing`）

## 13. 配備の構成（改訂）

コードレビューの指摘を受けて、2 章と 10 章のうち配備にかかわる部分をこの章で置き換える。

### compose プロジェクトを 2 つに分ける

同じサーバーにこのあと別のサービスも載り、そのサービスもメールを送る。入口（80/443）とメールの送信は NaaS から切り離し、共有基盤にする。

| プロジェクト | 中身 | 置き場所 |
|---|---|---|
| `platform` | Traefik、証明書（Let's Encrypt、Tailscale）、mailserver（Postfix + OpenDKIM）。特定のサービスに依存する設定を持たない | `platform/` |
| `naas`（開発時は `naas-dev`） | NaaS の各サービス、MySQL。開発時は Mailpit も | リポジトリの直下 |

- 2 つは外部ネットワークと外部ボリュームでつながる：ネットワーク `edge`（Traefik ↔ 公開するサービス）、`naas-tenant-edge`（Traefik ↔ テナントの NetBox）、`mail`（mailserver ↔ メールを送るサービス）、ボリューム `edge-dynamic`（Traefik の動的設定）
- 各サービスは自分の経路を書いた設定ファイルを `edge-dynamic` に置く。NaaS は起動のたびに小さな初期化コンテナで `deploy/traefik/*.yml` を写す。テナントの分は provisioner が書く
- 証明書のドメインは静的設定ではなく各サービスのルーター（`tls.domains`）で宣言する。Traefik の静的設定にはエントリーポイント（web、websecure、admin=8443）と証明書リゾルバー（`le`）、管理ページの API（下の「Traefik の管理ページ」）だけを書く
- Traefik の ping は `127.0.0.1` だけで待ち受ける

### 別のサービスからメールを送る

- 送るサービスは `mail` 網に固定のアドレスでつなぎ、`mailserver:25` に SMTP で渡す（認証なし、平文。網の中だけ）
- mailserver が中継を許すのは、`RELAY_NETWORKS` に書いた /32 のアドレスだけ。サービスを足すときは、そのサービスのアドレスを 1 つ書き足す（NaaS では notifier の 198.18.19.10）
- ヘッダーの From は `@iikanzi.com` のアドレスにする（DKIM の署名ドメインと一致させるため）。別のドメインから送りたい場合は、そのドメインの鍵と DNS を足す
- エンベロープ From は何を指定しても mailserver が `BOUNCE_ADDRESS` に書き換える（SPF の整合を送る側の実装に頼らない）
- メールの文面の組み立てと再送は送るサービスの責任で行う（NaaS では notifier が担う。notifier の API は NaaS のテンプレート専用で、ほかのサービス向けには公開しない）

### ネットワークとアドレス

Docker の既定のアドレスプール（172.17〜31、192.168）とも、Tailscale の範囲（100.64.0.0/10）とも重ならない範囲として、198.18.0.0/15（試験用に予約された、外に経路が出ない範囲）を使う。
社内で使われやすい 10.0.0.0/8 も避ける。

| 網 | 範囲 | 備考 |
|---|---|---|
| `edge` | 198.18.18.0/24、fd00:198:18:18::/64 | Traefik は 198.18.18.2 と fd00:198:18:18::2 に固定。IPv6 を持つのはこの網だけ |
| `naas-tenant-edge` | 198.18.16.0/24 | Traefik は 198.18.16.2 に固定。ブリッジ名は `naas-tedge` |
| `naas_internal` | 198.18.17.0/24 | |
| `mail` | 198.18.19.0/24 | mailserver は 198.18.19.2。notifier は 198.18.19.10 に固定 |
| テナントごとの網 | 198.18.0.0/20 を /28 ずつ | provisioner が割り当てる |

### IPv6

本番のサーバーは公開 IPv4（`PUBLIC_IP`）と公開 IPv6（`PUBLIC_IPV6`）を持つ。IPv6 に対応させるのは、利用者に見える入口（80/443）だけにする。

| もの | IPv6 | 理由 |
|---|---|---|
| 利用者ポータル、ID 基盤、テナントの NetBox（80/443） | 対応する | 公開 DNS に AAAA を置く（`naas.iikanzi.com`、`*.naas.iikanzi.com`、`id.iikanzi.com`） |
| 管理者ポータル（8443） | IPv4 だけ | 下の「管理者ポータルの接続元」 |
| メールの送信と、バウンスの受け口（mailserver の 25） | IPv4 だけ | IPv6 の逆引きを用意していない（`docs/mail.md`） |
| テナントの NetBox からの外向きの通信 | IPv4 だけ | 今回は対象外。テナントの網と `naas-tenant-edge` は IPv4 だけのまま |
| `naas_internal`、`mail`、テナントの網 | IPv4 だけ | |

接続元を保つしくみ：

- Docker は、公開したポートに IPv6 で来た接続を、宛先のコンテナの網が IPv6 を持っていれば ip6tables の DNAT でそのコンテナへ送る。接続元はクライアントのアドレスのまま届く
- 網が IPv4 だけだと、Docker の中継プロセス（docker-proxy）が IPv6 で受けて IPv4 でつなぎ直す。このとき接続元はその網のゲートウェイ（edge なら 198.18.18.1）に変わり、回数の上限や接続元の制限が意味を持たなくなる。以前の本番が 80/443 を IPv4 だけで公開していたのはこのため
- そこで `edge` に IPv6（ULA の fd00:198:18:18::/64）を持たせ、Traefik を `[::]:80` と `[::]:443` でも公開する（`platform/compose.prod.yaml`）。待つアドレスを `PUBLIC_IPV6` に絞らないのは、起動の時点でそのアドレスがまだ使えないと待ち受けに失敗するおそれがあるため
- Docker Engine 29.10 で確かめた（DinD）。edge が IPv4 だけのときは、IPv6 で来た接続の接続元が 198.18.18.1 に見えた。edge に IPv6 を持たせると、Traefik のアクセスログ、auth のログ、テナントに届く X-Forwarded-For のどれでもクライアントの IPv6 アドレスになった
- edge から外への IPv6 は Docker が NAT する（ブリッジの既定の gateway mode `nat`）
- Docker は IPv6 の網を作るときに `net.ipv6.conf.all.forwarding=1` にし、ip6tables の FORWARD の既定を DROP にする。ホストの IPv6 の既定経路をルーター広告（RA）で受けている場合の注意は運用の手引き 2.1

回数の上限と接続元：

- Traefik の回数の上限（`naas-ratelimit`、`naas-tenant-ratelimit`）は IPv6 を /64 ごとに数える（`sourceCriterion.ipStrategy.ipv6Subnet: 64`。1 つの /64 からアドレスを替えて上限をすり抜けられないようにする）。`depth` と `excludedIPs` は書かないので、直接の接続元を使う。同じ /64 の別のアドレスが上限を共有し、別の /64 は共有しないことを DinD で確かめた
- auth の回数の上限も IPv6 は /64 ごと（12 章「回数の上限」）。auth の `TRUSTED_PROXIES` には Traefik の IPv4 と IPv6 の両方（198.18.18.2/32、fd00:198:18:18::2/128）を入れる。Traefik から auth へは今は IPv4 でつなぐが、IPv6 でつないだときに全員の接続元が Traefik に見えないようにする
- auth は X-Forwarded-For の IPv6 のアドレスをそのまま読める（`netip.ParseAddr`）。portal は接続元のアドレスを使わない。テナントの NetBox には X-Forwarded-For と X-Real-Ip でクライアントの IPv6 アドレスが渡る

開発環境の `edge` も同じ IPv6 を持つ（Docker Desktop で動く。本番と同じ形の網で試験するため）。IPv6 での公開は本番だけ（開発は 127.0.0.1 にだけ公開する）。

### テナントからの通信を絞る（ホストのファイアウォール）

テナントの NetBox は、その NetBox の管理者（利用者）が任意のコードを動かせる。Docker の網だけでは外向きの通信を絞れないので、ホストの iptables で絞る。
`deploy/firewall.sh`（root で実行。systemd のユニットとして入れ、Docker の起動後に毎回適用する）が次を入れる。

- テナントの網（198.18.0.0/20、198.18.16.0/24）から外向きの 25/tcp を落とす（サーバーの IP がスパムの送信元にならないようにする）
- テナントの網から、ホスト自身、ほかのプライベートアドレス、100.64.0.0/10（Tailscale）、169.254.0.0/16 への通信を落とす
- `naas-tenant-edge` の中では Traefik（198.18.16.2）との通信だけを通し、テナント同士の通信を落とす（テナントの MCP サーバーもこの網では Traefik とだけ話す。NetBox へはテナント専用の網で直接つなぐので、この規則のままで動く）
- IPv6 では 8443/tcp を `tailscale0` 以外から落とす規則だけを入れる（8443 は IPv6 で公開しないので、誤って公開したときの備え）。80/443 の IPv6 は Docker の規則が通す。テナントは IPv6 を持たないので、テナント向けの IPv6 の規則は要らない。テナントの網に IPv6 を足すときは、IPv4 と同じ規則（25/tcp、ホスト自身、ULA など）を IPv6 にも足す

### トークンを呼び出し元ごとに分ける

| トークン | 持つもの | 通るところ |
|---|---|---|
| `user_portal_api_token` | user-portal | tenant の、利用者向けの経路だけ |
| `admin_portal_api_token` | admin-portal | tenant の管理向けの経路、auth の管理 API、notifier の一覧（読み取りだけ） |
| `provisioner_api_token` | provisioner | tenant のジョブの経路だけ |
| `internal_api_token` | auth、tenant、provisioner | notifier への送信の依頼 |

インターネットに面した user-portal が持つトークンでは、承認、メールの送信、利用者の無効化はできない。

### Cookie

本番（`COOKIE_SECURE=true`）では、portal と auth の Cookie をすべて `__Host-` 接頭辞にする。
テナントは同じ登録ドメインの下で任意のページを配れるので、Cookie の上書きを防ぐ。

### 管理者ポータルの接続元

管理者ポータルには Tailscale からだけ入れる。

- URL はサーバーの MagicDNS の名前を使う：`https://koukichi-test.snow-kardashev.ts.net:8443`（`ADMIN_PORTAL_URL`）。公開 DNS にレコードは作らない
- 証明書は Tailscale が出すもの（Let's Encrypt）を使う。ホストの `deploy/tailscale-cert.sh`（systemd のタイマーで 1 日 1 回）が `tailscale cert` で取り、`/var/lib/naas/tailscale-cert/`（root の 0700、鍵は 0600）に置く。
  Traefik はそこを `/certs` として読み取り専用でマウントし、file provider の `tls.certificates`（ボリューム `edge-dynamic` の `naas-admin-tls.yml`。スクリプトが置く）で読む。tailnet で HTTPS 証明書を有効にしておく
  - インターネットに面した Traefik に `tailscaled` のソケットを渡さない。渡すと、Traefik が乗っ取られたときにホストの Tailscale の LocalAPI を操作される
  - Traefik は証明書のファイルが変わっただけでは読み直さない。スクリプトは証明書が変わったときだけ `naas-admin-tls.yml`（証明書の sha256 を書いてある）を書き換え、Traefik に読み直させる
  - 証明書のファイルが無くても Traefik は起動し、80/443 は動く。8443 だけが Traefik の既定の証明書になる
- 接続元は二重に絞る：Traefik の `ipAllowList`（`ADMIN_ALLOW_CIDRS`。必須で、既定値は持たせない）と、ホストのファイアウォール（`deploy/firewall.sh`。8443/tcp は `tailscale0` から来たものだけ通す）
- 本番の `ADMIN_ALLOW_CIDRS` は `100.64.0.0/10,fd7a:115c:a1e0::/48,198.18.18.1/32`。Tailscale から来た接続（`tailscale0` から入り、Docker が公開する 8443 番に届く）は Docker の中継プロセス（docker-proxy）を通るので、Traefik からは接続元が edge 網のゲートウェイ `198.18.18.1` に見え、Tailscale の範囲だけでは 403 になる。公開 IP から来た接続は、実際の接続元のまま Traefik に届く
- `198.18.18.1` を許してよいのは、ファイアウォールが次の 2 つを落としているから：公開 IP など `tailscale0` 以外から 8443 番に届く接続と、テナントの網からホストのアドレスへの接続。このとき `198.18.18.1` に見えるのは、Tailscale 経由の接続とホスト自身からの接続だけになる。ファイアウォールを入れる前は、この前提が成り立たない（運用の手引き 1.4）
- 利用者ポータルと別のホスト名になるので、管理者の Cookie は利用者ポータルやテナントと共有されない
- Traefik の管理ページ（下）も同じ入口・ホスト名・絞り込みの下に置く
- 8443 は IPv4 だけで公開する。管理者は Tailscale の IPv4（100.64.0.0/10）で入れれば足りる。IPv6 でも公開すると、ファイアウォールと `ipAllowList` で守る口が増えるだけで、得るものがない。そのため `ADMIN_ALLOW_CIDRS` に edge 網の IPv6 のゲートウェイ（fd00:198:18:18::1）は入れない

### Traefik の管理ページ

Traefik の API とダッシュボード（経路、サービス、ミドルウェア、証明書の一覧。読むだけで、書き込む API は無い）を、管理者ポータルと同じ入口の下で見られるようにする。

- URL：`https://<ADMIN_HOST>:8443/traefik/dashboard/`（API は `/traefik/api/…`。`/traefik` は `/traefik/dashboard/` へ転送される）。開発は `http://naas.localhost:8081/traefik/dashboard/`
- 静的設定（`platform/compose.yaml`）：`TRAEFIK_API=true`、`TRAEFIK_API_DASHBOARD=true`、`TRAEFIK_API_BASEPATH=/traefik`、`TRAEFIK_API_DISABLEDASHBOARDAD=true`（広告の外部コンテンツを読ませない）。
  `api.insecure`（`traefik` の入口の 8080 番）は使わず、新しいポートも開けない。`api.basePath` は v3.7.20 で使えることを、公式の文書、`pkg/api` のソース、使い捨ての Traefik で確かめた（API もダッシュボードも静的ファイルも `/traefik` の下で動く）
- ルーター（`deploy/traefik/naas.prod.yml` の `naas-traefik-dashboard`）：`Host(ADMIN_HOST) && (Path(/traefik) || PathPrefix(/traefik/))`（`/traefikfoo` は管理者ポータルへ）、入口は `admin` だけ、サービスは `api@internal`、`tls: {}`（管理者ポータルと同じ Tailscale の証明書）。
  ミドルウェアは順に `naas-admin-allow`（`ipAllowList`）→ `naas-ratelimit` → `naas-traefik-authz`（下の認可）→ `naas-headers` → `naas-traefik-headers`（下の CSP）→ `naas-traefik-slash`（`/traefik/` を `/traefik/dashboard/` へ 302。Traefik の API のままでは 404）。
  優先度は書かない。既定はルールの長さなので、`Host(ADMIN_HOST)` だけの `naas-admin-portal` より先に当たる。管理者ポータルには `/traefik` で始まる経路が無い（`/api`、`/dashboard` も無い。どちらも `/traefik` の外なので管理者ポータルに届く）。
  開発（`naas.dev.yml`）も同じ形で、`Host(BASE_DOMAIN)` で絞り（DNS rebinding で別の名前から読ませない）、`naas-admin-allow` と `naas-ratelimit` だけが無い
- `api@internal` を参照するルーターはこれだけで、web（80）と websecure（443）の入口には置かない。そのため 80/443 からは、どのホスト名・どのパスでも API とダッシュボードに届かない（登録の無いホスト名は Traefik の 404、登録のあるホスト名はそのサービス自身が応える。使い捨ての Traefik で確かめた）
- 見られるのは管理者ポータルに入れる人（`naas-admin`）だけ。接続元の絞り込み（ファイアウォールで 8443 は `tailscale0` からだけ、`ipAllowList`）に加えて、要求ごとに Traefik の forwardAuth（`naas-traefik-authz`）が admin-portal の内部の口 `http://admin-portal:8080/_authz/traefik` に問い合わせる：
  - admin-portal は画面と同じ確かめ方（管理者ポータルのセッションの Cookie、userinfo（30 秒まで覚えた結果を使う）、`sub` の一致、`naas-admin`）で判定し、通れば 204、未ログイン・期限切れ・失効は `<ADMIN_PORTAL_URL>/login?next=/traefik/dashboard/` への 302、`naas-admin` でなければ 403、auth に繋がらなければ 503 を返す（`services/portal/internal/adminportal/traefik.go`、`internal/web/forwardauth.go`）。
    forwardAuth は 2xx 以外をそのままブラウザーへ返すので、ログインのあとダッシュボードへ戻る。Location は設定の `PUBLIC_URL` から作る絶対 URL（Traefik は相対の Location を問い合わせ先から解決してしまう）。戻り先は固定で、要求からは作らない
  - 判定はセッションを延ばさず、Cookie も書かない（画面の共通の処理を通さない。アクセスログと span も出さない）。forwardAuth が付ける `X-Forwarded-*` は判定に使わない。`trustForwardHeader: false`、`authResponseHeaders` なし
  - admin の入口から `/_authz/traefik` を直接開いても、管理者ポータルの経路として 204・302・403 のどれかを返すだけで、何も見せない
  - admin-portal が止まっているあいだは、管理ページも開けない（Traefik は 500 を返す）
- 管理者ポータルと同じオリジン（`https://<ADMIN_HOST>:8443`）に置くのは、新しいポートやホスト名を開けずに、今のファイアウォールと Tailscale の証明書とログインをそのまま使えるため。
  その代わり、ダッシュボードの JavaScript は管理者ポータルと同じオリジンで動く（管理者ポータルの Cookie は HttpOnly なので読めないが、管理者ポータルへ同じオリジンの要求は出せる）。Traefik の版は digest で固定し、上げるときはダッシュボードの中身も変わることに注意する
- 応答のヘッダー（`naas-traefik-headers`）：Traefik が付ける CSP（`frame-src` に traefik.io を許すだけ）を、画面が動く最小の CSP で上書きする（応答の CSP は 1 つだけになる。実機で確かめた）。
  `default-src 'none'; script-src 'self' 'sha256-…'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; manifest-src 'self'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; object-src 'none'`。
  `sha256` は `index.html` の中の `window.APIUrl = "/traefik/api/"` のスクリプト（basePath から作られる）、`style-src` の `'unsafe-inline'` は画面の CSS-in-JS のため。
  `TRAEFIK_API_DISABLEDASHBOARDAD=true` でも、ダッシュボードは Web Worker から `https://traefik.github.io/hub-ui-demo-app/config/routes.json` と `.sig` を読みに行く（Hub のデモの画面の設定。v3.7.20 で確かめた）。`connect-src 'self'` で止め、管理者のブラウザーから外へは要求を出さない（コンソールに `Failed to fetch` が出るだけで、画面は動く）。
  ほかに `X-Frame-Options: DENY`、`Referrer-Policy: same-origin`、`Cross-Origin-Opener-Policy: same-origin`、`Cache-Control: no-store`。要求の `X-Forwarded-Prefix` は消す（Traefik の `/traefik` → `/traefik/dashboard/` の転送が、この値を前に付けるため）
- 置き方は `make check-traefik`（`deploy/traefik/check.sh`。`make dev-up` と `make prod-up` の前に流れる）が設定のファイルから確かめる：`*@internal` を参照するルーターは開発と本番でそれぞれ `naas-traefik-dashboard` の 1 つだけで、入口は `[admin]`、`naas-traefik-authz` と `naas-traefik-headers` が付き、本番は最初が `naas-admin-allow`、認可より前は接続元の絞り込みと回数の上限だけ。
  forwardAuth の宛先と `trustForwardHeader: false`、`authResponseHeaders` が無いこと、`X-Forwarded-Prefix` を消すこと、CSP の値がディレクティブごとに決めたもの（`'self'`、`'none'`、`data:`、`sha256-…`、style-src だけ `'unsafe-inline'`）だけであること。ルーターの rule とミドルウェアの定義（`naas-traefik-authz`・`-headers`・`-slash`・`naas-admin-allow` はそれぞれ 1 つだけ）が決めたとおりであること。`services/` のコードが `*@internal` を参照しないこと。`api.insecure`・`api.debug` が無く、`api.basePath` が `/traefik` で、エントリーポイントと公開するポートが決めたものだけであること。
  `@internal` を含む行は決めた 2 行（開発と本番の `service: api@internal`）と完全に一致しなければならず、`deploy/traefik/*.yml` は知らない書き方（引用符、行末のコメント、`{…}` の流れ形式、大文字のキー、アンカーなど）の行があると通らない。Traefik が読める別の書き方で確かめをすり抜けられないようにするため
- ダッシュボードへの要求は Traefik のアクセスログに残らない（v3 の `accessLog.addInternals` の既定が false。ping のヘルスチェックも内部の経路なので、有効にすると 10 秒ごとの行が増える）
- 管理者ポータルの左の帯に、新しいタブで開くリンクを置く（NaaS と HaaS のどちらの画面にも出る）

### 資源

- NaaS の各サービスに `mem_limit` を付け、MySQL は OOM のときに殺されにくくする
- 全体のインスタンス数の上限を `MAX_TOTAL_INSTANCES` で決める（承認のときに検査する）
- Go のサービスと Traefik は `read_only`、`cap_drop: [ALL]`、`no-new-privileges` で動かす
- mysql は `user: 999:999`（イメージの mysql ユーザー）、`cap_drop: [ALL]`、`no-new-privileges` で動かす。root で始めないので entrypoint は gosu を使わず、cap は 1 つも要らない
- mailserver は `cap_drop: [ALL]`、`no-new-privileges` に、root の entrypoint と OpenDKIM・Postfix がユーザーを落とすのに要る cap だけを戻す（CHOWN、DAC_OVERRIDE、FOWNER、FSETID、KILL、SETGID、SETUID。理由は `platform/compose.prod.yaml`）
- すべてのサービスに `pids_limit` を付ける：Go のサービス 128（provisioner はジョブで docker compose を動かすので 256）、mysql 512、Traefik 256、mailserver 256、Mailpit（開発）128、traefik-config 32

### 運用上の決まり

- サーバーへの配備は `git clone` / `git pull` で行う（ファイルのモードを作業ツリーから持ち込まない）
- 開発用の操作（`dev-*`）はプロジェクト名 `naas-dev` に対してだけ働く。テナントの後片付けはラベル `io.naas.tenant` で絞る
- 開発時に公開するポートは `127.0.0.1` に限る
- MySQL はバイナリログを無効にする（初期パスワードを含む行が残らないようにする）
- Traefik のアクセスログには、パスとクエリーを残さない（メール確認などのトークンが載るため）
- `secrets/`、`mysql-data`、`provisioner-state`、`dkim-keys`、`letsencrypt` は消すと戻せない。まとめてバックアップする
- `make prod-up` は、NetBox のイメージが無ければ先に組む
