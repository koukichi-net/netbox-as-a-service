# Headscale as a Service（HaaS）基本設計

NaaS（`docs/design.md`）と同じサーバーに載せる 2 つ目の製品。利用者は申請して承認されると、自分専用の Headscale（Tailscale の制御サーバー）を `https://<headscale_id>.haas.iikanzi.com` で使える。
流れ、画面の作り、運用の考え方は NaaS と同じにする。この文書は NaaS と違う点と、サービス間の契約を決める。書いていないことは `docs/design.md` に従う。

## 1. 決めたこと

| 項目 | 内容 |
|---|---|
| 利用者ポータル | `https://haas.iikanzi.com`（開発は `http://haas.localhost:8080`） |
| 各 Headscale | `https://<headscale_id>.haas.iikanzi.com`（開発は `http://<id>.haas.localhost:8080`） |
| 管理者ポータル | NaaS と同じ URL。画面の中で NaaS と HaaS を切り替える |
| ログイン | ID 基盤（`id.iikanzi.com`）を共有。クライアント `haas-user-portal` を足す |
| 流れ | 申請 → 管理者の承認 → 構築（同時に 1 件。残りは順番待ち）→ メールで案内。60 日の有効期限と 30 日ずつの延長（残り 10 日から） |
| Headscale | 公式イメージ `ghcr.io/juanfont/headscale` の 0.29.8 をダイジェストで固定。テナントごとに 1 コンテナ、SQLite |
| 中継（DERP） | Tailscale の公開 DERP（Headscale の既定）。組み込み DERP は無効に固定（テナントごとに UDP を開けない） |
| 設定の投入 | 利用者は Headscale の `config.yaml` を貼り付けて取り込める。取り込むのは許可したキーだけで、残りは運営の値に固定する（4 章） |
| GUI | ユーザー、端末、事前認証キー、API キー、ACL は Headscale の API で即時に反映。DNS と OIDC 連携は設定なので、保存すると再起動で反映 |
| 証明書と DNS | NaaS と同じ Cloudflare のトークン（DNS-01）で `haas.iikanzi.com` と `*.haas.iikanzi.com`。Cloudflare のプロキシは使わない（Headscale の接続を通さないため） |

## 2. 構成

NaaS のコードと本番の表には手を入れない。`tenant` と `provisioner` を写して HaaS 用のサービスにし、共有するのは入口（Traefik）、メール（mailserver、notifier）、ID 基盤（auth）、MySQL のサーバー、管理者ポータルだけにする。

| サービス | 置き場 | 役割 |
|---|---|---|
| `haas-tenant` | `services/haas-tenant`（`services/tenant` の写しから作る） | 申請、状態機械、ジョブ、順番待ち、有効期限、設定（settings）の検査と保存、設定ファイルの取り込みと書き出し、Headscale の API キーの保管。DB は `haas_tenant` |
| `haas-provisioner` | `services/haas-provisioner`（`services/provisioner` の写しから作る） | docker compose で Headscale を作る・設定を変える・消す。Traefik の動的設定を書く。HaaS のサービスのうち docker.sock を持つのはここだけ |
| `haas-control` | `services/haas-control`（新規） | ポータルから来た操作を、テナントの Headscale の REST API に中継する。DB も docker.sock も持たない |
| `haas-user-portal` | `services/portal/cmd/haas-user-portal`（portal のモジュールに足す） | 利用者の画面。`internal/web` の土台（セッション、CSRF、部品、CSS）を NaaS と共有して、見た目と操作を同じにする |
| `admin-portal` | 既存を変更 | HaaS の申請、インスタンス、順番待ちの画面を `/haas/...` に足す。NaaS の経路は変えない |
| `notifier` | 既存を変更 | HaaS 用のテンプレート（`haas_*`）と、テンプレートごとのブランド名と差出人を足す |
| `auth` | 設定だけ | クライアント `haas-user-portal`（`home_url` 付き）を足す |

compose は NaaS と同じ `compose.yaml`（プロジェクト `naas`）に HaaS のサービスを足す。秘密、MySQL、内部網を共有するため。プロジェクト名に naas が残るのは見た目だけの問題として受け入れる。

### 2.1 名前とアドレス（NaaS とぶつからないこと）

同じ Docker ホストと同じ `edge-dynamic` を使うので、テナントの資源の名前は必ず `haas` で始める。

| 対象 | 値 |
|---|---|
| テナントの compose プロジェクト | `haas-t-<headscale_id>` |
| コンテナのラベル | `io.haas.tenant=<headscale_id>` |
| tenant-edge での別名 | `haas-t-<headscale_id>-headscale` |
| Traefik の動的設定 | `haas-tenant-<headscale_id>.yml`、ルーター名とサービス名 `haas-tenant-<headscale_id>` |
| ポータルの経路の設定 | `/dynamic/haas.yml`（`deploy/traefik/haas.prod.yml`、`haas.dev.yml`） |
| 網 `haas-tenant-edge` | `198.18.20.0/24`、ブリッジ名 `haas-tedge`。Traefik は `.2`、`haas-control` は `.3`。テナントは `.128` 以降の自動割り当て |
| テナントごとの網 | `198.18.32.0/20` から /28 ずつ（`TENANT_SUBNET_POOL`）。NaaS のプール（`198.18.0.0/20`）と重ねない |
| 内部網 | NaaS の `internal`（`198.18.17.0/24`）を共有。固定アドレスが要るものは `.20` 以降を使う |
| mail 網 | notifier を共有するので足さない |
| MySQL の DB とユーザー | `haas_tenant` / `haas_tenant`。マイグレーションのロック名は `haas_tenant_migrate` |
| 状態の置き場 | ボリューム `haas-provisioner-state`（`/var/lib/haas/tenants`） |

`haas-tenant-edge` は `platform/compose.yaml` に足し、Traefik をつなぐ（Traefik の作り直しが 1 回要る）。
`deploy/firewall.sh` には HaaS の網を足す：テナントの網（`198.18.32.0/20`、`198.18.20.0/24`）からのプライベート宛て・ホスト宛て・25 番を NaaS と同じく落とし、`haas-tedge` の中でテナントから始められる通信は、Traefik（`.2`）の 80 番と 443 番への接続だけにする。Traefik と `haas-control`（`.3`）からテナントへの通信は通し、`haas-control` から外へは出さない。

### 2.2 通信の向き

```
利用者 → Traefik → haas-user-portal → haas-tenant（申請、設定）
                                     → haas-control → haas-tenant（権限の確認と API キーの受け取り）
                                                    → テナントの Headscale（http://haas-t-<id>-headscale:8080/api/v1）
Tailscale クライアント → Traefik → テナントの Headscale（ホスト名全体。パスで絞らない）
haas-provisioner → haas-tenant（ジョブ）、docker、notifier（構築完了のメール）
テナントの Headscale → 外（DERP の一覧、OIDC の発行元）。プライベート宛てはファイアウォールで落ちる
```

トークンは NaaS と同じ分け方で、HaaS 用に別の値を作る：`haas_user_portal_api_token`、`haas_admin_portal_api_token`（ポータル → haas-tenant）、`haas_provisioner_api_token`、`haas_control_api_token`（haas-control → haas-tenant）、`haas_portal_control_user_token`、`haas_portal_control_admin_token`（ポータル → haas-control。haas-control は Headscale と同じ網にあるので、haas-tenant の管理向けのトークンを持たせない）。notifier への送信は既存の `internal_api_token` を使う。
ほかに `haas_data_key`（API キーと OIDC のクライアントシークレットを DB に入れるときの暗号鍵、32 バイト）、`oidc_haas_user_portal_secret`、`haas_user_portal_session_key`、`db_haas_tenant_dsn`。

## 3. テナントの Headscale

### 3.1 コンテナ

- サービスは `headscale` の 1 つだけ。コマンドは `serve`。イメージ名は 1 行のファイル（`services/haas-provisioner/internal/stack/headscale-image.txt`）で持ち、`make` が先に pull する
- root では動かさない（uid/gid 65532）。`read_only`、`cap_drop: [ALL]`、`no-new-privileges`、`/var/run/headscale` は tmpfs。データは名前付きボリューム（`/var/lib/headscale`）で、所有者を合わせる方法は実装で確かめる
- 設定は provisioner が状態の置き場の `<id>/config/config.yaml` に書き、compose の `volume.subpath` でそのディレクトリだけを `/etc/headscale` に読み取り専用でマウントする（テナントのコンテナからは自分の設定しか見えない。上の `<id>/` は 0700、API キーと compose ファイルは 0600）。設定の中身の sha256 を compose のラベルに入れ、中身が変わったときだけコンテナを作り直す
- データのボリュームの所有者は、同じボリュームをイメージの `/home/nonroot`（65532）にも重ねてマウントすることで合わせる（空のボリュームの最初のマウントで、Docker がイメージ側の所有者を写す）。版を上げるときは、イメージにこのディレクトリがあることを確かめる
- 上限の既定：`HEADSCALE_MEM_LIMIT` 128m、`HEADSCALE_MEM_RESERVATION` 32m、`HEADSCALE_CPUS` 0.5、`HEADSCALE_PIDS_LIMIT` 128（実測で見直す。待機中は 15〜20MiB という調査結果）
- healthcheck は `["CMD", "headscale", "health"]`（イメージにシェルも curl も無い）
- 網は、テナントごとの網（外向き）と `haas-tenant-edge`（Traefik と haas-control から）

### 3.2 運営が固定する設定

provisioner は、利用者の設定（`user_config`。4 章）の上に次を**必ず上書き**して `config.yaml` を作る。

| キー | 値 |
|---|---|
| `server_url` | `https://<headscale_id>.<BASE_DOMAIN>`（開発は http とポート付き） |
| `listen_addr` | `0.0.0.0:8080` |
| `metrics_listen_addr` | 空（無効） |
| `grpc_listen_addr` / `grpc_allow_insecure` | 既定のまま / `false`（TLS が無いのでリモートの gRPC は起動しない） |
| `trusted_proxies` | `haas-tenant-edge` の Traefik のアドレス（/32） |
| `noise.private_key_path` | `/var/lib/headscale/noise_private.key` |
| `database` | `type: sqlite`、`sqlite.path: /var/lib/headscale/db.sqlite`、WAL 有効、`debug: false` |
| `derp` | `server.enabled: false`、`urls` は Tailscale の既定、`paths: []`、自動更新あり |
| `tls_*`、`acme_*` | 使わない（TLS は Traefik が終端する）。空の値を書くのは `tls_cert_path`、`tls_key_path`、`tls_letsencrypt_hostname`、`acme_url`、`acme_email` だけで、ほかはキーごと消す（`tls_letsencrypt_challenge_type` は空だと Headscale が起動を拒む） |
| `prefixes.v4`、`prefixes.v6` | `100.64.0.0/10`、`fd7a:115c:a1e0::/48` |
| `cli` | 丸ごと消す（healthcheck と API キーの作成の向き先を変えさせない） |
| `policy` | `mode: database`（ACL を API で書けるようにする） |
| `unix_socket` / 権限 | `/var/run/headscale/headscale.sock` / `0770` |
| `log` | `level: info`、`format: json` |
| `logtail.enabled` | `false` |
| `disable_check_updates` | `true` |
| `dns.extra_records_path`、`oidc.client_secret_path`、`derp.server.*`、`tuning.*` | 設定しない |
| `oidc.only_start_if_oidc_is_available` | `true`（OIDC の設定が誤っていたら起動に失敗させ、設定の変更を巻き戻す） |

provisioner は、キーを小文字にそろえたうえで、重なるキーと、データ以外の位置にあるドット入りのキーを断る（Headscale が使う viper は、ドット入りのキーを入れ子の位置として読むため）。

Headscale は起動のときに DERP の一覧（`controlplane.tailscale.com`）を取りに行き、取れないと起動しない。構築の失敗として扱い、やり直しに任せる。

### 3.3 構築（provision）

1. テナントの秘密は作らない（Headscale が noise の鍵を自分で作る）。状態の置き場 `STATE_DIR/<headscale_id>/` に compose と `config.yaml` を書く
2. /28 を割り当て、イメージ ID を固定して `docker compose up -d`
3. `headscale` が healthy になるのを待つ（`HEALTH_TIMEOUT` の既定は 3 分）
4. 運営用の API キーを作る：`docker compose exec headscale headscale apikeys create --expiration 87600h`（出力は 1 回だけ。ログに出さない）。状態の置き場に残したキーが有効（一覧にあり、失効しておらず、残りが 30 日以上）ならそれを使う。作り直したときは、古い運営用のキーを Headscale から消す
5. Traefik の動的設定を書き、Traefik 越しに `GET /health` が 200 になるのを待つ
6. notifier に `haas_instance_ready` を頼む。メールには URL と「ポータルでユーザーと認証キーを作る」案内だけを書き、鍵や秘密は書かない（complete のあとではメールの失敗をやり直せないので、NaaS と同じく先に頼む。二重送信は冪等性のキーで防ぐ）
7. ジョブを complete する（`headscale_version`、`headscale_image`、`api_key`）。haas-tenant が API キーを暗号化して保存する

最初のユーザーは作らない（利用者がポータルで作る。空のときの画面で案内する）。

### 3.4 設定の変更（reconfigure）、再起動（restart）と削除

- reconfigure：新しい `config.yaml` を書き、中身が変わっていればコンテナを作り直し、healthy と Traefik 越しの `/health` を待つ。そのあと運営用の API キーが有効かを確かめ、無効なら作り直す（complete では毎回 `api_key` を返す）。設定を変えない reconfigure（「接続を直す」）では、コンテナを作り直さずにキーだけを確かめる。失敗したら前の `config.yaml` に戻して起動し直し、ジョブを fail する（haas-tenant が settings を前の値に戻す。NaaS のプラグイン変更の巻き戻しと同じ）
- restart（利用者の再起動）：`headscale` のコンテナを作り直さずに止めて起動し直す。段階は `restart` → `wait_healthy`。やり方は NaaS と同じ（design.md 6 章「restart」）：
  プロジェクト名 `haas-t-<headscale_id>` と状態の置き場の compose ファイルを付けて `docker compose stop --timeout 30` → `docker compose start`（`up` は使わない）。
  headscale_id は先に規則で検査し、compose ファイルかコンテナが無ければ、止めも起動もせず、構築し直さずに retryable=false で失敗する
  （エラー文と取れる手は NaaS と同じ：管理者ポータルの「やり直す」は restart を積み直すだけなので、利用者に削除して申請し直してもらうか、管理者がホストで手で直してから「やり直す」を押す）。
  `config.yaml`、compose、Traefik の設定、運営用の API キーは書き換えない（キーの確認もしない。complete に `api_key` を付けないので、haas-tenant は保存してあるキーをそのまま使う）。データのボリュームには触れない。
  起動の確かめ方は provision の 3. と同じ（`headscale` が healthy。設定のハッシュのラベルは見ない）で、Traefik 越しの `/health` は確かめない。complete の result は `headscale_version`、`headscale_image`。
  止めたあとで失敗したら、止まったままの `headscale` を `docker compose start` で起動してみてから（段階 `recover`）fail する（retryable。巻き戻しは無い）
- destroy：Traefik の設定を消し、`docker compose down -v`、状態の置き場を消し、`io.haas.tenant` のラベルで残りを掃除する
- 版の更新は 1.0 では扱わない（Headscale はマイナー版の飛び越しと格下げを拒むので、全テナントを 1 つずつ上げる仕組みが要る。構築したイメージは `headscale_image` に記録しておく）

## 4. 設定（settings）と設定ファイルの取り込み

生の `config.yaml` をそのまま動かすことはしない。ファイルのパスを取るキー（`policy.path`、`oidc.client_secret_path` など）でホストのファイルを読ませたり、待ち受けや TLS を変えて隔離を壊したりできるため。
利用者が変えられる項目を **settings**（JSON）として haas-tenant が持ち、Headscale の設定の書式との変換は haas-tenant だけが行う。

### 4.1 settings の形

```json
{
  "dns": {
    "magic_dns": true,
    "base_domain": "acme.tailnet.internal",
    "override_local_dns": false,
    "nameservers": {"global": ["1.1.1.1"], "split": {"corp.example.com": ["10.0.0.53"]}},
    "search_domains": [],
    "extra_records": [{"name": "nas.acme.tailnet.internal", "type": "A", "value": "100.64.0.5"}]
  },
  "oidc": {
    "enabled": false,
    "issuer": "", "client_id": "", "client_secret_set": false,
    "scope": ["openid", "profile", "email"],
    "allowed_domains": [], "allowed_users": [], "allowed_groups": [],
    "pkce": {"enabled": true, "method": "S256"},
    "email_verified_required": true,
    "use_expiry_from_token": false,
    "extra_params": {}
  },
  "node": {"expiry": "0", "ephemeral_inactivity_timeout": "30m"},
  "prefixes": {"allocation": "sequential"},
  "taildrop": {"enabled": true}
}
```

- 省いた項目は既定値（上の値。`base_domain` の既定は `<headscale_id>.tailnet.internal`）
- `oidc.client_secret` は書き込み専用。PUT のときだけ受け取り、`haas_data_key` で暗号化して別の列に入れる。読み出しでは `client_secret_set` だけを返す。PUT で省くと今の値を残す
- 検査（haas-tenant）：
  - `base_domain` は DNS の名前の形で、`server_url` のホスト名と同じ・その親ドメイン・その子ドメインにしない（Headscale が起動を拒む）
  - `nameservers` は IP アドレス（または Headscale が受ける DoH の URL の形）、`split` のキーと `search_domains` はドメイン名、`extra_records` は `A` / `AAAA` と IP アドレス。`override_local_dns: true` なら `global` が 1 つ以上
  - `oidc.issuer` は https の URL（開発だけ http を許す設定を持つ）。ユーザー情報や # を含めない。`scope` に `openid` を含む。`extra_params` は文字列から文字列。`pkce.method` は `S256` か `plain`
  - `node.expiry` と `ephemeral_inactivity_timeout` は Go の duration。後者は 65 秒より長い
  - 個数と長さの上限（例：`extra_records` 500 件、名前 253 文字、JSON 全体 256KiB）
- IP アドレスの範囲（`prefixes.v4`、`v6`）は固定（Headscale は既定の範囲の外を扱えない）

### 4.2 取り込みと書き出し

- 取り込み：利用者が貼った `config.yaml` を読み、4.1 の項目に当たるキーだけを settings に写す。写さなかったキーは理由（`fixed` 運営が固定、`unsupported` この版で廃止、`unknown` 知らないキー、`secret` 秘密なので取り込まない）と説明文を付けて一覧で返す。
- OIDC は**無効の状態で**取り込む（クライアントシークレットを取り込まないので、有効のままでは保存の検査を通らない）。利用者は保存したあと、OIDC のタブでシークレットを入れて有効にする
- アンカーとエイリアス（`&`、`*`）、マージキー（`<<`）、重複したキー、要素が 20,000 個を超える入力は断る（エイリアスの展開でメモリを使い切らせないため。Headscale の設定には要らない書き方）取り込みは**下書きを返すだけ**で、保存は利用者が確かめてから行う
- `policy.path` の中身（ACL）は設定ファイルに入らないので、ACL の画面で別に貼る
- 書き出し：settings を Headscale の `config.yaml` の書式に戻したものを返す（運営が固定するキーも、実際の値で入れる。クライアントシークレットは伏せる）
- ジョブで provisioner に渡すのは、haas-tenant が settings から作った `user_config`（Headscale のキーの形の YAML/JSON。クライアントシークレットは平文で入る）。provisioner は書式を知らず、3.2 の固定値を上から重ねるだけにする

## 5. サービス間の契約

認証（Bearer のトークン）、エラーの形（`{"error":{"code","message","fields"}}`）、ID（ULID）、操作者（`actor_id`、`actor_role` = `user` / `admin`）の渡し方は NaaS の tenant と同じ。

### 5.1 haas-tenant の API

NaaS の tenant から、プラグインと MCP を除き、設定を足したもの。

| 経路 | 通すトークン | 内容 |
|---|---|---|
| `GET /v1/headscale-ids/{headscale_id}/availability` | user、admin | 空きの確認。応答の形は NaaS と同じ |
| `POST /v1/instances` | user、admin | `{headscale_id, owner_id, owner_email, owner_name, note, settings?}` |
| `GET /v1/instances`、`GET /v1/instances/{id}` | user、admin | NaaS と同じ絞り込みとページ送り |
| `DELETE /v1/instances/{id}`、`POST .../extend` | user、admin | NaaS と同じ |
| `GET .../events`、`POST .../approve`、`/reject`、`/retry`、`GET /v1/stats` | admin | NaaS と同じ |
| `GET /v1/instances/{id}/jobs` | admin | ジョブの一覧（新しい順）。NaaS と同じ形（design.md 5 章の `job_info`） |
| `GET /v1/instances/{id}/settings` | user、admin | `{settings}`（シークレットは `client_secret_set`） |
| `PUT /v1/instances/{id}/settings` | user、admin | `{actor_id, actor_role, settings}`。全体の置き換え（省いた項目は既定値）。検査して保存し、reconfigure を積む（状態は `updating`）。`running` のときだけ。中身が今と同じなら何も積まない。前の変更の受け付けから `SETTINGS_MIN_INTERVAL`（既定 30 秒）は 429 |
| `POST /v1/instances/{id}/reconfigure` | user、admin | 「接続を直す」。settings を変えずに reconfigure を積む（運営用の API キーの作り直し）。履歴の種類は `repair_requested`。回数の制限は settings と共通 |
| `POST /v1/instances/{id}/restart` | user、admin | 再起動。NaaS と同じ（design.md 5 章）。`{actor_id, actor_role}`（役割は必須）。`running` のときだけ。settings を変えずに `updating` にして種類 `restart` のジョブを積み、履歴 `restart_requested` を残す。所有者でない利用者には存在しない場合と同じ 404。利用者は前の restart のジョブから `RESTART_COOLDOWN_SECONDS`（既定 300、0 で無効。管理者には掛けない）のうちは 429 `restart_cooldown`（`error.retry_after_seconds` と `Retry-After`）。回数の制限は settings・reconfigure の `SETTINGS_MIN_INTERVAL` とは別 |
| `POST /v1/settings/import` | user、admin | `{config_yaml, headscale_id?}` → `{settings, ignored: [{key, reason, message}]}`。保存しない |
| `GET /v1/instances/{id}/config` | user、admin | 書き出した `config.yaml`（`text/yaml`） |
| `GET /v1/instances/{id}/control` | control | 問い合わせの `actor_id`、`actor_role` で持ち主かを確かめ、`{headscale_id, status, base_url, api_key, api_key_prefix}` を返す。`running` と `updating` 以外は 409 |
| `POST /v1/jobs/claim` など | jobs | NaaS と同じ。ジョブの `instance` に `headscale_id`、`fqdn`、`user_config` を入れる。complete の `result` は `{headscale_version, headscale_image, api_key?}` |
| `POST /v1/jobs/{id}/logs` | jobs | 構築ジョブのログを足す。NaaS と同じ（docs/job-log-design.md 3 章） |
| `GET /v1/jobs/{id}/logs` | admin | 構築ジョブのログを読む。NaaS と同じ。`/v1/jobs/*` のうち、これだけは jobs のトークンに通さない |

instance の応答の項目：`id, headscale_id, fqdn, url, owner_id, owner_email, owner_name, status, note, reject_reason, headscale_version, headscale_image, last_error, approved_by, created_at, updated_at, deleted_at, failed_job_type, queue_position, active_job_type, expires_at, extendable, extendable_from, ttl_days, extend_days, extend_window_days, delete_reason, last_rollback_at`。
`active_job_type` は NaaS と同じ（design.md 5 章。終わっていないジョブの種類で、無ければ項目ごと省く）。設定の変更と「接続を直す」は `reconfigure`、再起動は `restart`。

`headscale_id` の規則は NaaS の `netbox_id` と同じ（`^[a-z0-9]+(-[a-z0-9]+)*$`、3〜30 文字）。予約語は NaaS のものに `haas`、`headscale`、`tailscale`、`derp`、`login`、`controlplane` を足す。

状態機械は NaaS と同じ。イベント名 `ChangePlugins` は `ChangeSettings` にする（履歴の種類は `settings_changed`）。
再起動（ジョブの種類 `restart`）も NaaS と同じ：成功で `running` に戻り、巻き戻しは無く、最後まで失敗したら `failed`（管理者の再試行は `restart` を積み直す）。ジョブの `instance` は reconfigure と同じ形（`user_config` を含む）。

表 `jobs` の `started_at`、`finished_at`、`runs` と表 `job_logs` は NaaS と同じ（マイグレーション 003 と 004）。`jobs.type` の `restart` はマイグレーション 005 で足した（NaaS の 009 と同じ中身）。release は NaaS と同じく `attempts` を 1 戻し、`runs`（ジョブのログの `attempt`。何回目の実行か）は戻さない。

環境変数：NaaS の tenant のもの（`JOB_LOG_RETENTION_DAYS` を含む）から `PLUGIN_CATALOG_FILE` を除き、`BASE_DOMAIN`、`PUBLIC_SCHEME`、`PUBLIC_PORT`、`CONTROL_API_TOKEN_FILE`、`DATA_KEY_FILE`、`TENANT_INTERNAL_URL_TEMPLATE`（既定 `http://haas-t-%s-headscale:8080`）を足す。`RESTART_COOLDOWN_SECONDS` は NaaS と同じ名前（compose では `HAAS_RESTART_COOLDOWN_SECONDS` から渡す）。既定の上限は `MAX_TOTAL_INSTANCES=50`、`MAX_INSTANCES_PER_USER=3`。メールのテンプレート名は `haas_` で始める。

### 5.2 haas-control の API

ポータル（`haas_portal_control_user_token`、`haas_portal_control_admin_token`）から受ける。すべての要求に `actor_id` と `actor_role`（GET と DELETE は問い合わせ、ほかは JSON の本文）を付ける。
haas-control は要求ごとに haas-tenant の `/control` を呼んで権限を確かめ（結果を 30 秒まで覚えてよい。キーは actor と instance）、Headscale の REST を呼び、形をそろえて返す。インスタンスが `running` でなければ（`updating` を含む）409 `not_running`。Headscale に届かない、または応答が 4MiB を超えたら 502 `upstream_unavailable`。Headscale が運営用のキーを受け付けなければ 502 `operator_key_rejected`（ポータルが「接続を直す」を出す）。Headscale を同時に呼ぶ数は全体とインスタンスごとに絞る。

経路はすべて `/v1/instances/{id}/hs` の下。

| 経路 | 内容 |
|---|---|
| `GET /users`、`POST /users`、`POST /users/{uid}/rename`、`DELETE /users/{uid}` | ユーザー。作成は `{name, display_name?, email?}` |
| `GET /nodes`、`GET /nodes/{nid}`、`POST /nodes/{nid}/rename`、`POST /nodes/{nid}/tags`、`POST /nodes/{nid}/routes`（承認する経路の一覧）、`POST /nodes/{nid}/expire`、`DELETE /nodes/{nid}` | 端末 |
| `POST /nodes/register` | `{user_id, auth_id}`。クライアントに表示された登録の ID を承認する |
| `GET /preauthkeys`、`POST /preauthkeys`、`POST /preauthkeys/{kid}/expire`、`DELETE /preauthkeys/{kid}` | 事前認証キー。作成は `{user_id?, reusable, ephemeral, expiration, tags[]}`。キーの本体は作成の応答でだけ返す |
| `GET /apikeys`、`POST /apikeys`、`POST /apikeys/{prefix}/expire`、`DELETE /apikeys/{prefix}` | 利用者が自分で使う API キー。運営用のキー（接頭辞を haas-tenant から受け取る）は一覧に出さず、失効も削除もさせない |
| `GET /policy`、`PUT /policy`、`POST /policy/check` | ACL（HuJSON）。PUT の前に check を通す。空のポリシーは拒否する（全許可に落ちる不具合を踏まないため） |

- 応答は snake_case にそろえる。時刻は RFC 3339。Headscale の応答をそのまま流さず、使う項目だけを写す
- 入力は haas-control で検査する（名前の形、タグは `tag:` で始まる、経路は CIDR、期限は未来）。Headscale のエラーは `upstream_rejected` として文を添えて返す
- ログにキーの本体やポリシーの全文を出さない
- 回数の上限と本文の大きさの上限（ポリシーは 512KiB）を付ける

### 5.3 notifier

- テンプレートを足す：`haas_request_received`、`haas_admin_new_request`、`haas_request_rejected`、`haas_instance_ready`、`haas_instance_deleted`、`haas_instance_expiring`、`haas_instance_extended`、`haas_instance_expired`。項目は NaaS の同名のものの `netbox_id` を `headscale_id` にし、`admin_username`、`admin_password` を除く
- テンプレートごとにブランド名と差出人を選べるようにする。HaaS は「Headscale as a Service」と `HAAS_MAIL_FROM`（既定 `Headscale as a Service <haas-admin@iikanzi.com>`。DKIM は `iikanzi.com` で署名するのでそのまま通る）
- リンク先の許可は製品ごとに分ける。`haas_*` のテンプレートは `HAAS_ALLOWED_URL_HOSTS`（HaaS のポータル、テナント、管理者ポータル）だけで検査し、NaaS と auth のテンプレートには HaaS のホストを通さない（テナントの Headscale は、利用者が設定した OIDC の発行元へ転送するホストなので）

## 6. 画面

NaaS の利用者ポータルと同じ部品、同じ並び、同じ言い回しにする。違うのはインスタンスの画面に操作のタブが増える点。

### 6.1 利用者ポータル（haas-user-portal）

- トップ、申請、一覧、詳細、削除の確認、延長、ログイン切れの扱いは NaaS と同じ（NetBox ID → Headscale ID、プラグインと MCP の欄は無し）
- 申請の画面には「設定ファイルを取り込む（任意）」を置く。貼り付けると、取り込める項目と取り込めないキーの一覧を見せる
- 詳細（稼働中）のタブ：

| タブ | 内容 |
|---|---|
| 概要 | URL、状態、有効期限と延長、つなぎ方（`tailscale up --login-server <URL> --authkey <キー>`）、削除 |
| ユーザー | 一覧、追加、名前の変更、削除 |
| 端末 | 一覧（名前、ユーザー、アドレス、最後に見えた時刻、オンライン、期限、タグ、経路の印）。名前の変更、タグ、経路の承認と取り消し、失効、削除、登録の ID での追加 |
| 経路 | tailnet 全体のサブネットルーターと出口ノード。承認待ち（「すべて承認する」）、経路ごとの表、端末ごとの出口ノード、つなぎ方。承認と取り消し |
| 認証キー | 事前認証キーの一覧、作成（ユーザー、使い回し、一時的、期限、タグ）、失効、削除。作った直後だけキーを見せる |
| ACL | ポリシーの編集（HuJSON のテキスト）。「確かめる」と「保存」。最初は全許可であることを書く |
| DNS | MagicDNS、ベースドメイン、ネームサーバー、分割 DNS、検索ドメイン、追加のレコード。保存すると再起動する、と書く |
| OIDC | 発行元、クライアント ID、シークレット、許可するドメイン・ユーザー・グループなど。リダイレクト URI（`<URL>/oidc/callback`）を見せる。保存すると再起動する |
| API キー | 利用者が Headscale の API を直接使うためのキー。作成、失効、削除 |
| 設定ファイル | 取り込み（貼り付け → 差分の確認 → 保存）と書き出し（ダウンロード） |

- 構築中・変更中はタブの操作を止め、NaaS と同じ進み具合の表示を出す
- 再起動：概要（稼働中のときだけ）に「再起動する」を置き、確認の画面 `/instances/{id}/restart` へつなぐ（GET で出し、POST で haas-tenant の `POST /v1/instances/{id}/restart` を呼ぶ。CSRF あり、ID の打ち込みなし）。
  確認の画面には、Headscale をいったん止めて起動し直すこと、そのあいだ端末を新しくつなげないがつながっている端末どうしの通信は続くこと、ユーザー・端末・キー・設定は消えないこと、終わるまでタブを開けないことを書く。
  持ち主でなければ GET も POST も 404 にし、haas-tenant の restart は呼ばない。稼働中でなければ呼ばずに概要へ戻す。受け付けたら概要へ戻して「再起動を始めました」を出す。再起動の途中（`active_job_type` が `restart`）は、状態を「再起動中」「再起動の順番待ち」にし、文も再起動のものにする（NaaS と同じ）。
  409 は invalid_state のお知らせ、429 `restart_cooldown` は同じ画面に「あと N 分ほどで再起動できます」（秒を分に切り上げ）を出す（NaaS と同じ。design.md 9 章）
- 経路（サブネットルーターと出口ノード）：
  - 経路のタブは上から、承認待ち（あるときだけ。行ごとの「承認する」と「すべて承認する」）、サブネットルーター（経路ごとの表。同じ経路を複数の端末が広告していれば経路でまとめる）、出口ノード（端末ごとに 1 行）、つなぎ方（折りたたみ。何も広告されていなければ「まだ経路はありません」の説明を出し、つなぎ方は開いた形にする）。承認待ちがあれば、タブの見出しに件数を出す（その画面が端末の一覧を読むときはそれを使い、読まない画面では 1.5 秒の期限で読む。件数はインスタンスごとに 5 秒覚え、承認・取り消しで捨てる。読めなければ件数を出さないだけで、画面は出す）。端末の一覧には「サブネット」「出口ノード」（承認済み）と「承認待ち N」の印を出し、経路のタブへつなぐ。端末の詳細の経路の欄も同じ表と操作にする（サブネットと出口ノードを分ける）
  - 状態は haas-control の `available_routes`（広告）、`approved_routes`（承認）、`subnet_routes`（いま中継している）と `online` で決める。広告していて未承認なら「承認待ち」、承認していて広告していなければ「承認済み（端末が広告していない）」、両方あって `subnet_routes` にあれば「有効」、端末がオフライン（失効を含む）なら「オフライン」（同じ経路をほかに中継する端末が無ければ赤）、それ以外は「待機」（同じ経路を別の端末が中継している）。状態は LED と文字で示す
  - 出口ノードは `0.0.0.0/0` と `::/0` を対にして 1 つとして扱う（承認も取り消しも 2 つ一緒。片方しか無ければ、あるものだけ）。待機は無く、広告と承認がそろっていてオンラインなら「有効」
  - 操作は「この端末のこの経路を承認する／取り消す」という差分で受け（`POST /instances/{id}/nodes/{nid}/routes`、`op` と `route`）、ポータルが haas-control から端末を読み直し、`approved_routes` に足すか除くかしてから `POST /nodes/{nid}/routes` で一覧を書く。古い画面からの操作でほかの承認を消さない。広告していない承認済みの経路は、取り消すまで残す。経路はその端末の `available_routes` か `approved_routes` にあるものだけを受け付ける（それ以外は 400）。「すべて承認する」（`POST /instances/{id}/routes/approve-all`）は、画面に出ていた承認待ちを先にすべて確かめてから、端末ごとに同じ処理を順に行い、途中で失敗したらどこまで済んだかを出す（端末が消えた、回数の上限に当たった、なども同じ。停止中になったら概要へ戻し、済んだ件数をお知らせに添える）。1 回に処理するのは 20 台の端末までで、残りは「まだ承認していません」に回し、もう一度押すと続きを承認する。件数は画面の「N 件」と同じく、サブネットは経路ごと、出口ノードは端末ごとに数える
  - 承認済みの一覧はそろえた形（CIDR の正しい書き方）で送る。読めない値が混ざっていたら、除いて送らずにエラーにする（承認が気づかないうちに消えないように）。変える必要が無かったとき（すでに承認・取り消し済み）は書かず、「すでに」のお知らせを出す
  - 自動承認（ACL の `autoApprovers`）は画面では編集しない（HuJSON のコメントを保ったまま機械的に書き換えるのが危ういため）。経路のタブに ACL のタブへの案内を置く
  - haas-control は変えていない（今の API で足りる）
- 画面の文言は yomiyasu で推敲し、見た目は unslop の観点で確かめる

### 6.2 管理者ポータル

- 上部に製品の切り替え（NetBox / Headscale）を足す。HaaS の画面は `/haas/` の下：申請の一覧、インスタンスの一覧と詳細（履歴、承認、却下、やり直し、延長、再起動、削除）、順番待ち
- 再起動は稼働中の詳細に置き、利用者ポータルと同じ確認の画面（`/haas/instances/{id}/restart`）を挟む。どのインスタンスでも再起動でき、`actor_role=admin` で送るので間隔の制限はない。履歴、ジョブの一覧、ジョブのログでは restart を「再起動」と出す
- 利用者とメールの履歴の画面は共通のまま。メールの履歴には HaaS のテンプレート名の表示を足す
- NaaS の既存の経路と画面は変えない。件数のバッジは製品ごとに出す
- 管理者のグループは `naas-admin` を共用する

## 7. 配備

- `compose.yaml` に HaaS のサービス、`platform/compose.yaml` に `haas-tenant-edge`、`deploy/traefik/haas.*.yml`（利用者ポータルの経路、ワイルドカード証明書、テナント用のミドルウェア）を足す。`deploy/traefik/install.sh` は複数のファイルを置けるようにする
- MySQL の DB とユーザーは、空でないデータにも足せるように、起動のたびに実行できる形（あれば何もしない）にして `make prod-up` から呼ぶ
- `deploy/gen-secrets.sh`、`deploy/auth/clients.*.yaml`、`deploy/env/*.env*`、`deploy/firewall.sh`、`deploy/dev-reset-tenants.sh`、`Makefile`（`print-web-dns` に HaaS の名前）を HaaS に対応させる
- 公開 DNS：`haas.iikanzi.com` と `*.haas.iikanzi.com` の A と AAAA（プロキシなし）、CAA
- 本番の `prod.env` に足す値：`HAAS_BASE_DOMAIN=haas.iikanzi.com`、`HAAS_USER_PORTAL_URL`、`HAAS_MAIL_FROM`、`HAAS_MAX_TOTAL_INSTANCES` など
- ファイアウォールの入れ直し（`sudo deploy/firewall.sh install`）が 1 回要る

## 8. 試験

- 各サービスの単体試験と結合試験（haas-tenant は MySQL、haas-provisioner は実機の Docker、haas-control は偽の Headscale と実物の両方）
- E2E（Playwright、`e2e/tests/haas-*.spec.ts`）：申請 → 承認 → 構築 → ユーザーと事前認証キーを作る → **本物の Tailscale クライアント（コンテナ）をつなぐ** → 端末が画面に出る → ACL を変える → DNS を変えて再起動のあともつながっている → 設定ファイルの取り込みと書き出し → 削除。権限（他人のインスタンスを操作できない）、ログイン切れ、NaaS の既存の 17 件が通ること
- 実装者とは別のエージェントが試験を書いて流す。コードレビュー（脆弱な点と可読性）も別の新しいエージェントが行う

## 9. 残る制約と危険

- Tailscale の公開 DERP に頼る。利用条件に第三者の制御サーバーからの利用についての記述は見当たらない。台数が増えたら自前の DERP（共有 1 台、UDP 3478）を検討する
- Headscale の API キーには権限の範囲が無い。利用者が作る API キーは、自分の Headscale の全権を持つ。そのため、利用者は自分の API キーで運営用のキーを失効・削除できる（防げない）。ポータルから操作できなくなったときは、「接続を直す」で運営用のキーを作り直す
- Tailscale のクライアントは、Headscale が再起動したあと https の 443 番でしかつなぎ直さない。本番は問題ないが、開発（http の 8080 番）では、設定の変更のあとに既存のクライアントがつなぎ直さない
- Headscale は起動のたびに DERP の一覧を取りに行く。届かないあいだは、構築と設定の変更が失敗する（管理者のやり直しで復旧する）
- OIDC の発行元と DERP の一覧の取得で、Headscale から外へ通信が出る。プライベート宛てはファイアウォールで落とす
- バックアップはテナントのボリュームごと。動かしたままの一貫した写しは 1.0 では用意しない
- 1 台の端末が同時に入れる tailnet は 1 つ。サーバー自身（Tailscale で管理者ポータルにつないでいる）をテナントの tailnet に入れない
- 経路の承認は「読んで、変えて、書く」で行うが、読んでから書くまでのあいだに別の操作が入ると、そちらの変更を上書きしうる（Headscale の API に差分で承認する経路が無いため）
- 経路のタブの見出しの件数は、最大 5 秒古いことがある（端末が広告を始めた・やめたことは、次に読むまで件数に出ない）
