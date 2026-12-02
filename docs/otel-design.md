# OpenTelemetry の設計（NaaS と HaaS）

NaaS と HaaS のサービスから、トレース、メトリクス、ログを New Relic（US リージョン）に送る。
New Relic の無料枠は月 100GB なので、送るデータを絞る。この文書が設計の基準になる。

## 1. 決めたこと

| 項目 | 決定 |
|---|---|
| 送り先 | New Relic US。`https://otlp.nr-data.net`（OTLP/HTTP、ヘッダー `api-key` にライセンスキー） |
| 出口 | OpenTelemetry Collector を 1 つ置き、外へ出るのはここだけにする。各サービスは Collector にだけ送る |
| 有効・無効 | 既定は無効。`OTEL_ENABLED=true` で、かつ `secrets/newrelic_license_key` があるときだけ動く。無効のときサービスは何も送らず、Collector も起動しない |
| 対象 | Go のサービス 10 個（auth、tenant、provisioner、notifier、user-portal、admin-portal、haas-tenant、haas-provisioner、haas-control、haas-user-portal）、Traefik（メトリクスだけ）、ホスト（メトリクスだけ） |
| 対象外 | テナントの NetBox・PostgreSQL・Redis・MCP サーバー・Headscale、MySQL、mailserver。利用者のデータが混ざるうえ、量を見積もれない |
| 月の目安 | 合計 10GB 以下（無料枠の 1 割）。8 章の方法で測って確かめる |

## 2. 構成

```
Go のサービス ──OTLP/HTTP──▶ otel-collector ──OTLP/HTTP(TLS)──▶ otlp.nr-data.net
Traefik ──────OTLP/HTTP──▶   （internal の網）    （otel-egress の網）
ホスト（/proc のうち使うファイルだけを読み取り専用で見る）
```

- `otel-collector` は compose プロジェクト `naas` に置く。compose のプロファイル `otel` に入れ、無効のときは起動しない。
- イメージは `otel/opentelemetry-collector-contrib`。版とダイジェストを固定する（tail_sampling、filter、transform、hostmetrics を使う）。
- 網は 2 つ。`internal`（受信。4318 番）と、新しく作る `otel-egress`（外へ出るためだけの網。ほかのサービスは入れない）。
  `otel-egress` は IPv4 と IPv6（ULA）を持ち、Collector の IPv4 と IPv6 の既定経路をどちらもここにする（`edge` も IPv6 を持つので、そうしないと送り先に AAAA があるとき IPv6 の通信が `edge` から出る）。
- Traefik は `platform` プロジェクトにあり `internal` に入っていない。Traefik からは `edge` の網で届くよう、Collector を `edge` にも入れる。ホストのポートは公開しない。
- コンテナは read_only、cap_drop ALL、no-new-privileges、非 root、`mem_limit: 256m`。`memory_limiter` を先頭に置く。
- ヘルスチェック：イメージには Collector の本体しか無い（シェルも wget も無い）。そのため、Collector 自身の `validate` に、自分の health_check を設定の http プロバイダーで読ませて確かめる（`deploy/otel/healthcheck.yaml`）。
- ライセンスキーは `secrets/newrelic_license_key`（compose の secrets）。環境変数や設定ファイルに値を書かない。`deploy/gen-secrets.sh` は作らない（運営者が置く）。
- Collector が止まっていても、サービスの動作に影響しないこと（送信は非同期、キューは上限つき、失敗はまとめて 1 行の警告）。

## 3. サービス側の計装

### 3.1 共通の作り

- サービスごとに独立したモジュールなので、`internal/telemetry` を各モジュールに置く（中身は同じ。ほかのサービスを import しない決まりを守る）。
- OpenTelemetry Go SDK を使う。`otlptracehttp`、`otlpmetrichttp`、`otlploghttp`、slog との橋渡し（`otelslog`）。版はモジュール間でそろえる。
- `otelhttp` は使わない。受けた要求の span も、呼び出し側の span も、`internal/telemetry` で自前で作る。
  `otelhttp` は、接続元の IP アドレス、User-Agent、実際のパスを必ず属性に付けるので、3.5 の決まりを守れないため。
- 環境変数（compose が渡す。サービス独自の名前は増やさない）：

| 変数 | 意味 |
|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | 例 `http://otel-collector:4318`。空なら計装を丸ごと無効にする（no-op。外へ何も送らない）。無効のときも変数は渡し、値を空にする |
| `OTEL_SERVICE_NAME` | `naas-auth`、`naas-tenant`、`naas-provisioner`、`naas-notifier`、`naas-user-portal`、`naas-admin-portal`、`naas-site-portal`、`haas-tenant`、`haas-provisioner`、`haas-control`、`haas-user-portal` |
| `OTEL_RESOURCE_ATTRIBUTES` | `deployment.environment.name=prod`（開発は `dev`。env ファイルの `OTEL_DEPLOYMENT_ENVIRONMENT`）、`service.namespace=naas` か `haas` |

- `service.version` は付けない。コミットの ID を compose から渡すと、更新のたびに 11 個のサービスがどれも作り直され、構築中のジョブが止まるため。
- 終了のときはいまの graceful shutdown の中で flush する（上限 5 秒）。
- サービスどうしの呼び出しは W3C の `traceparent` でつなぐ（HTTP クライアントの Transport を `internal/telemetry` で包む）。
- 外向きの入口（auth の公開側と、3 つのポータル）は、届いた `traceparent` を使わず、新しいトレースを始める（外から送られた値でトレースをつながせない）。
  auth は公開側の入口を、内部からの呼び出し（ポータル → auth の `/userinfo` や `/oauth/token`）にも使う。そのため、ポータルと auth のトレースはつながらない。これは意図どおり。
- テナントの Headscale へは `traceparent` を送らない（利用者のサーバーに内部のトレース ID を渡さない）。
- auth が使う OIDC のライブラリ（zitadel）は、global の Tracer で自分の内部の span を作る。auth はビルドのタグ（`-tags no_otel`）で、ライブラリに span を作らせない。

### 3.2 トレース

- 受けた HTTP 要求に span を作る。span 名とルートは「メソッド + ルートのひな形」（例 `GET /v1/instances/{id}`）。実際のパスやクエリーは属性にしない。
- span を作らない要求：ヘルスチェック、静的ファイル、画面のポーリング（構築の進み具合を数秒おきに聞く要求）、`/metrics` のようなもの。サービス側で落とす。
- 外への呼び出し（ほかのサービス、Docker、SMTP、Headscale の API）に子の span。
- MySQL は、問い合わせごとに client span を作る（`internal/telemetry` の `WrapConnector`）。トレースで時間の内訳（DB、外への呼び出し、自分の処理）が見えるようにするため。
  - 作るのは、ctx にこのパッケージで作った記録中の span（受けた要求の span と、`StartSpan`・`StartClientSpan`・`StartRoot` の span）があるときだけ。親の無い問い合わせ、`Untraced` の ctx、ジョブを取りに行くポーリングなどでは作らない（親の無い span は作らない）。
  - 名前は「操作 表」（例 `SELECT jobs`、`INSERT job_logs`、`UPDATE instances`）。操作は先頭の語、表は FROM（SELECT、DELETE）、INTO（INSERT、REPLACE）、UPDATE の直後の識別子を、簡単な字句の読み（引用符、コメント、括弧の深さを読み分ける）で取る。
    サブクエリ、表関数、閉じていない引用符など、誤りそうなときは表を付けない（`SELECT` だけ）。JOIN の先の表は名前に入れない（名前の種類を増やさない）。表は識別子の形（英数字、`_`、`$` で 64 文字まで。数字で始まるもの（`0x41424344`、`0b1010`、`1e5` など）は除く）のものだけなので、SQL の本文に値を組み込まない限り（値は `?` で渡す）、値や ID は名前に入らない。
  - 属性は `db.system.name=mysql`、`db.operation.name`、`db.collection.name`（表が取れたとき）、`db.namespace`（`WrapConnectorNamespace` で DB 名を渡したとき）、`peer.service=mysql`、`db.response.returned_rows`（Query で読んだ行の数）だけ。SQL の本文、引数の値、エラーの本文は載せない（エラーは `error.type` に `mysql_1062` のような番号か、`timeout`・`canceled`・`bad_conn` だけ）。
  - 引数つきの問い合わせは、ドライバーが Prepare → 実行 → Close で流す。Prepare は span にせず、同じ親の下で最初に実行するときの span に Prepare の時間を含める（往復 2 回で 1 つの問い合わせ）。準備しておいた文は実行のたびに span にする。Prepare の失敗（表が無いなど）は、その問い合わせの span のエラーにする。
  - Query の span は、結果の行を読み終えるか Rows を Close するまで開けておく（行を読む時間を親の「自分の処理」に見せない）。Close が呼ばれなくても、最後の行を読んだところか読み取りの失敗で閉じる。
    database/sql は、行を最後まで読んだとき、`QueryRow` の Scan のあと、ctx が取り消されたときに Close する。どれも無いまま捨てた Rows の span は送られず、SDK にも残らない（GC で回収される）。
    元の Rows が持つ拡張のインターフェース（`RowsNextResultSet`、`RowsColumnType*`）は、元が持つものだけを見せて中継する。
  - `driver.ErrBadConn` の失敗（database/sql が別の接続でやり直す）は span にせず、親の span の `db.error` のイベント（`error.type=bad_conn`）だけにする。問い合わせ、`db.tx`、`db.connect` のどれも同じ。
  - トランザクションは BeginTx から Commit / Rollback までを 1 つの span `db.tx`（internal）にし、BeginTx と同じ span の ctx で流した問い合わせをその子にする。結果は `db.transaction.outcome`（`commit` か `rollback`）。
  - 新しい接続を張るときは `db.connect`（使い回すときは作らない）。
  - 歯止め：親の span 1 つにつき DB の span（問い合わせ、`db.tx`、`db.connect`）は 200 個まで。超えた分は作らず、親の span の属性 `db.spans_dropped` に数を残す。数は span を作るときに ctx に載せる。
  - 遅い問い合わせ（500ms 超）とエラーは、これまでどおり ctx の span のイベント（`db.slow_query`、`db.error`）にもする。
- 構築ジョブ（provisioner、haas-provisioner）は、ジョブ 1 件を 1 本のトレースにする。段階（網を作る、イメージを取る、起動を待つ、など）を子の span にし、属性 `job.kind`（`provision`、`reconfigure`、`restart`、`destroy`、`other` のどれか。業務のメトリクスの種類のラベルも同じ値）と `job.id` を付ける。ジョブを取りに行く空振りのポーリングには span を作らない。
- サービス側のサンプリングは全件（`parentbased_always_on`）。間引きは Collector でまとめて行う（5 章）。

#### サービスの中の span

受けた要求、外への呼び出し、DB のほかに、サービス自身の時間のかかる処理（CPU を使う計算、ファイルの書き込み、描画、待ち）にも internal の span を作る。トレースで時間の内訳を見て、どこが遅いかを分かるようにするため。

- 作り方は `telemetry.StartSpan(ctx, 名前, 属性…)` と `telemetry.End(span, err)`。ctx に記録中の span が無ければ作らない（親の無い span は作らない）。無効のとき（`OTEL_ENABLED=false`）は何もしない。
- 名前は「領域.動作」の短い英語で、種類が増えないもの。ID、ホスト名、メールアドレス、パスなどの値は名前に入れない。今ある `job …`、`stage …`、`docker …`、`smtp send` とは別の名前にする（ダッシュボードは `job %` と `stage %` で数えている）。
- 属性は種類の少ない値だけ（画面やテンプレートの名前、操作の種類、件数、真偽）。3.5 の禁止のもの（秘密、トークン、メールアドレス、IP、利用者の入力した値、エラーの本文）は載せない。エラーは `End` が `error.type` に種類だけを付ける。
- 属性のキーに `password`、`token`、`secret`、`session`、`email`、`key`（`api_key` など）、末尾の `path`・`state`・`prefix` などを入れない。Collector がキーで消す（`deploy/otel/config.yaml` の `delete_matching_keys`）。
- 1 つの要求で増える span は数個まで。ループの中では作らず、ループ全体を 1 つにして件数を属性にする。数マイクロ秒で終わる処理（HMAC、AES-GCM、短い JSON の読み取りなど）には作らない。
- 待ちの span（`….wait`、`….lock_wait`、`….queue_wait`）は、すぐに取れたときは作らない。実際に待ったときだけ作る。
  例外は `probe.wait`（構築ジョブで、Traefik 越しに応答が返るまでの待ち）で、1 回目の確かめで通っても作る。1 回目で通ったときも確かめの要求そのもの（Traefik とテナントのコンテナまでの往復）の時間が入り、ジョブ 1 件につき確かめる先の数（`netbox`・`mcp`・`headscale`）しか作らないため。
- 利用者の誤り（パスワードの不一致、パスキーの検証の失敗、Headscale の 4xx、貼られた設定や user_config の誤り、利用側に返す OIDC のエラー）は span のエラーにしない。結果を分けたいものは `….outcome` の属性にし、エラーにするのはサーバー側の障害（DB、運営の設定の誤りなど）だけにする。

| サービス | span | 場所 | 属性 | 何の時間か |
|---|---|---|---|---|
| auth | `password.hash` | `internal/password` `Hasher.Hash` | `hash.algorithm=argon2id` | argon2id のハッシュ（枠の待ちを含む） |
| auth | `password.verify` | `internal/password` `Hasher.Verify` | `hash.algorithm=argon2id` | 照合。存在しないユーザーの照合（`VerifyDummy`）も同じ名前と属性にし、見分けられないようにする。一致したかは載せない |
| auth | `password.wait` | `internal/password` `Hasher.acquire` | なし | 同時に計算する数の枠が空くまでの待ち（`password.hash`・`password.verify` の子） |
| auth | `token.sign` | `internal/oidcop` `tracedKey.SignPayload` | `signature.algorithm=RS256` | ID トークンの RSA の署名。計装が有効なときだけ、`Storage.SigningKey` が go-jose の OpaqueSigner で包んだ鍵を返す（署名は包まないときとバイト単位で同じ） |
| auth | `oidc.authorize` | `internal/server` `handleAuthorize` | なし | ライブラリの認可要求の検証と保存 |
| auth | `oidc.authorize.callback` | `internal/server` `handleAuthorizeCallback` | なし | ライブラリの認可コードの発行と保存 |
| auth | `oidc.code.exchange` | `internal/oidcop` `Storage.AuthRequestByCode` | なし | トークンの交換で認可コードを使い済みにして読む（使えないコードはエラーにしない） |
| auth | `oidc.access_token.create` | `internal/oidcop` `Storage.CreateAccessToken` | なし | アクセストークンの行を作る（利用側に返す OIDC のエラー。交換までの間のログアウト、未登録のクライアントなどはエラーにしない） |
| auth | `oidc.claims` | `internal/oidcop` `Storage.SetUserinfoFromRequest` | なし | ID トークンに入れるクレームを読む |
| auth | `oidc.access_token.verify` | `internal/oidcop` `Storage.ActiveToken` | なし | userinfo のアクセストークンの確認（失効・期限切れはエラーにしない） |
| auth | `passkey.verify` | `internal/server` `startPasskeyVerify` | `passkey.ceremony`（`login`・`register`・`reauth`）、`passkey.outcome`（`ok`・`rejected`・`error`） | ブラウザーから届いたパスキーの応答の検証。検証の失敗（キャンセル、別の認証器、不一致、登録の無いパスキー）は `rejected` でエラーにしない。DB を読めないなどのサーバー側の障害だけを `error`（span のエラー）にする |
| auth | `template.render` | `internal/server` `ui.render` | `template.name`（画面の名前） | HTML テンプレートの描画 |
| tenant、haas-tenant | `tx.retry_wait` | `internal/service` `Service.inTx` | `tx.attempt` | デッドロック・ロック待ちの時間切れのあと、やり直す前の待ち |
| haas-tenant | `settings.import` | `internal/service` `Service.ImportSettings` | なし（貼られた YAML は中身も大きさも載せない） | 貼られた config.yaml の読み取りと検査 |
| provisioner | `secrets.ensure` | `internal/worker` `task.ensureSecrets` | `created`（真偽） | 秘密と管理者の初期パスワードの読み書き（初回は作って fsync） |
| provisioner、haas-provisioner | `subnet.allocate` | `internal/worker` `task.ensureSubnet` | なし | テナントの網のアドレスの割り当て（初回だけ） |
| haas-provisioner | `config.render` | `internal/worker` `task.renderConfig` | `config.outcome`（`ok`・`invalid`・`error`。設定の中身は利用者の入力なので載せない） | Headscale の config.yaml の組み立て。利用者の user_config の誤りは `invalid` でエラーにしない。運営の固定値との組み立ての失敗だけを `error`（span のエラー）にする |
| provisioner | `compose.render` | `internal/worker` `task.writeCompose` | `plugin.count`、`mcp.enabled` | compose ファイルの描画 |
| haas-provisioner | `compose.render` | `internal/worker` `task.writeStack` | なし | compose ファイルの描画 |
| provisioner、haas-provisioner | `state.write` | `internal/worker` `task.writeCompose`・`task.writeStack` | `file.count` | compose と env（HaaS は config.yaml）を STATE_DIR に書く（fsync） |
| provisioner | `traefik.render` | `internal/worker` `task.writeTraefik` | `mcp.enabled` | Traefik の動的設定の描画と書き込み |
| haas-provisioner | `traefik.render` | `internal/worker` `task.writeTraefik` | なし | 同上 |
| provisioner、haas-provisioner | `probe.wait` | `internal/worker` `probePath` | `probe.target`（`netbox`・`mcp`・`headscale`）、`probe.attempts` | Traefik 越しに応答が返るまでの待ち全体（1 回ごとの要求には作らない） |
| provisioner、haas-provisioner | `retry.wait` | `internal/worker` `Worker.retry` | `retry.attempt` | tenant への報告をやり直す前の待ち |
| provisioner、haas-provisioner | `instance.lock_wait` | `internal/worker` `Worker.lockID` | なし | 同じインスタンスのほかのジョブが終わるまでの待ち |
| notifier | `template.render` | `internal/worker` `Worker.build` | `template.name`（メールのテンプレート） | 件名と本文（テキスト、HTML）の描画 |
| notifier | `smtp.connect` | `internal/mailer` `Send` | なし | 名前の解決と TCP の接続（`smtp send` の子） |
| notifier | `smtp.starttls` | `internal/mailer` `Send` | `smtp.tls_mode`（`may`・`verify`） | TLS の握手（`smtp send` の子） |
| user-portal、admin-portal、haas-user-portal | `template.render` | `internal/web` `Server.Render` | `template.name`（画面の名前） | HTML テンプレートの描画 |
| 3 つのポータル | `oidc.discovery` | `internal/oidcrp` `Client.setup` | なし | auth の discovery の取得（まだ読めていないときだけ。ほかの要求の取得の待ちを含む） |
| 3 つのポータル | `oidc.id_token.verify` | `internal/oidcrp` `Client.Exchange` | なし | ID トークンの署名の検証（鍵が手元に無ければ JWKS の取得の待ちを含む。JWKS の取得そのものは親の無い ctx で行うので span にならない） |
| admin-portal | `jobs.fetch_latest` | `internal/adminportal` `App.latestJobs` | `instance.count` | インスタンスごとの最新のジョブを並べて読む全体（1 件ごとの呼び出しはその子の client span） |
| haas-control | `headscale.api` | `internal/headscale` `Client.do` | `http.request.method`、`headscale.resource`（`user`・`node`・`auth`・`preauthkey`・`apikey`・`policy`・`other`）、`headscale.outcome`（`success`・`rejected`・`failure`・`canceled`） | Headscale の API の呼び出し 1 回（本文の組み立て、往復、応答の読み取り）。往復は子の client span。4xx（`rejected`）はエラーにしない |
| haas-control | `headscale.queue_wait` | `internal/httpapi` `gate.acquire` | `queue.timed_out`（時間切れのときだけ） | Headscale を同時に呼ぶ数の枠が空くまでの待ち |

### 3.3 メトリクス

- 送る間隔は 60 秒。
- HTTP サーバー：要求数と処理時間。ラベルは `http.request.method`、`http.route`（ひな形）、`http.response.status_code` だけ。ヒストグラムのバケットは 8 個以下。
- HTTP クライアント：宛先のサービス名と結果（成功・失敗）ごとの数と時間。
- Go ランタイム：ヒープ、ゴルーチン数、GC の時間など 10 個以下に絞る。
- 業務の数字（各サービス 5 個まで）：インスタンスの状態ごとの数（tenant、haas-tenant）、ジョブの成功・失敗の数と所要時間（provisioner 系）、メールの送信の成功・失敗（notifier）、ログインの成功・失敗（auth）、Headscale への中継の結果（haas-control）。
- ラベルに入れないもの：インスタンスの ID、利用者の ID、メールアドレス、IP アドレス、トークン、エラーの本文。値の種類が増え続けるものは入れない。

### 3.4 ログ

- いまの slog の JSON（標準出力）はそのまま残す。そこに `trace_id` と `span_id` を足す。
- New Relic へ送るのは WARN 以上だけ。
- ログの属性は許可リスト方式にする。送るのは、ID か値の種類が限られる名前（`internal/telemetry/log.go` の `allowedLogKeys`）だけ。
  Collector でも同じ一覧で絞る（二重の守り。一覧を変えたら `deploy/otel/config.yaml` も直す）。
- エラーは本文を送らず、種類だけを `error.type` にする。
- 件数と長さに上限を付ける：毎秒 10 件まで（超えたぶんは数えて捨て、まとめて 1 行で標準出力に知らせる）。本文と属性の値は 1024 バイトまで。

### 3.5 載せてはいけないもの

トレース、メトリクス、ログのどれにも次を載せない。

- 秘密（トークン、API キー、パスワード、認証キー、Cookie、`Authorization` ヘッダー、セッション ID）
- メールアドレス、氏名、利用者が入力した文章（申請の理由、Headscale の設定や ACL の中身など）
- クエリー文字列、要求と応答の本文
- 接続元の IP アドレス

インスタンスの ID（`demo` など。公開の URL に出ている）、内部の利用者 ID（ULID）、ジョブの ID（`job.id`）、パスキーの ID（`passkey_id`）、メッセージ ID は、トレースとログの属性に限って載せてよい。メトリクスのラベルにはしない。
Collector でも、`http.request.header.*`、`url.query`、`client.address`、`user.email` などの属性を消す処理を入れ、二重に守る。

## 4. Traefik とホスト

- Traefik：メトリクスだけを OTLP で Collector に送る（60 秒間隔）。ラベルは入口（entrypoint）単位だけにし、ルーターとサービス単位のラベルは切る（テナントの数だけ増えるため）。トレースとアクセスログは送らない。
  Collector で残すのは、入口ごとの要求数（状態コードは 2xx〜5xx の組。method と protocol は落とす）、入口ごとの処理時間、開いている接続の数、設定の再読み込み、証明書の期限だけ。
- ホスト：Collector の `hostmetrics` で、CPU、メモリ、ロードアベレージ、ファイルシステム、ディスクの入出力、ネットワーク（インターフェースは実機のものだけ。veth とブリッジは除く）を 60 秒間隔で取る。docker.sock は渡さない。
  ホストの `/proc` は丸ごと渡さず、使うファイル（stat、meminfo、loadavg、uptime、diskstats、filesystems、`/proc/1/mountinfo`、`/proc/1/net/dev`）だけを 1 つずつ読み取り専用で見せる（ほかのプロセスのコマンドラインを読ませないため）。
  `/` の使用量は Collector のコンテナの中の statfs で取るので、Docker のデータを置いたファイルシステムの値になる。CPU とメモリの細かい状態はまとめる。

## 5. Collector のパイプライン

| 信号 | 処理 |
|---|---|
| トレース | memory_limiter → 属性の削除 → tail_sampling → batch → New Relic |
| メトリクス | memory_limiter → 不要なメトリクスとラベルの削除 → batch → New Relic |
| ログ | memory_limiter → WARN 未満を落とす → 許可した名前の属性だけを残す（値は 1024 文字まで） → batch → New Relic |

tail_sampling の方針（判定までの待ち 10 秒）：

1. エラーのあるトレースは全件残す。エラーとみなすのは、server span の ERROR、server span の状態コード 500 以上、構築ジョブ（`job.kind` のある span）の ERROR だけ。
   外への呼び出し（client span）の ERROR や 4xx・5xx だけでは残さない（Headscale は利用者の誤りにも 500 を返し、haas-control はそれを 4xx 系で応答するため）。
2. 500ms より遅いトレースは全件残す（ボトルネックを見るため。前は 2 秒）。
3. 構築ジョブのトレース（`job.kind` がある）は全件残す。
4. 残りは 5% を残す。

判定の実際の動き：
- 判定はトレースの最初の span が届いてから 10 秒後に、それまでに届いた span だけで行う。
- 判定の結果は残すトレースと捨てるトレースの両方を覚えておく（それぞれ 2 万本まで）。判定のあとに届いた span は同じ結果になる。
- そのため、10 秒を超える要求では、判定のときにまだ届いていない span（多くは要求全体を表す根の span）の遅さや失敗は、判定に使われない。
  それまでに届いた子の span だけで、遅い（最初の開始から最後の終了まで 500ms 超）・失敗・構築ジョブのどれにも当たらなければ、トレース全体を捨てる。
- 構築ジョブは数分かかるので、`job.kind` はジョブの全部の span（段階の子の span を含む）に付ける。

送信の圧縮は gzip。送れないときの再送は 5 分まで。送り直しで同じデータが 2 回届くことがまれにある（受け入れる）。待ち行列（要求 200 件）があふれたら、新しく来たものを捨てる（Collector の待ち行列は、古いものから捨てる方式を持たない）。
Collector 自身のメトリクスは、送った量が分かるもの（送信した span、データポイント、ログの数と、失敗の数）だけを送る。自分の受け口へ送るのではなく 127.0.0.1 で出したものを自分で読む。

## 6. 配備

- `deploy/env/prod.env`：`OTEL_ENABLED`（既定 false）、`OTEL_TRACE_SAMPLE_PERCENT`（既定 5）。
- `deploy/env/dev.env`：上の 2 つと、`OTEL_DEPLOYMENT_ENVIRONMENT=dev`（本番は書かない。書かなければ prod）。
- `Makefile`：`OTEL_ENABLED=true` のとき、`secrets/newrelic_license_key` があることを確かめ、プロファイル `otel` を付けて起動する。無いときはエラーで止める。false のときはサービスに `OTEL_EXPORTER_OTLP_ENDPOINT` を空で渡す（変数はいつも渡す）。
  Collector の設定のファイルの cksum を Collector のラベルにして渡し、設定が変わったときだけ Collector を作り直す。
  各モジュールの `internal/telemetry` の中身が同じことを確かめてから起動する（`make check-telemetry`）。
- 開発（`compose.dev.yaml`）：Collector を同じ設定で動かし、送り先だけ New Relic の代わりに標準出力（debug）とファイルにする。ライセンスキーは要らない。
- `deploy/firewall.sh`：`otel-egress` の網をテナントから届かない範囲に入れる（198.18.0.0/15 の中から取れば、いまの規則のままで落ちる）。網のアドレスは `198.18.21.0/24`。
- `docs/operations.md`：キーの置き方、有効にする手順、送っている量の見方、止め方を足す。

## 7. 試験

- 単体：`internal/telemetry` の no-op（エンドポイントが空のとき何も送らない）、ルートのひな形、span を作らない要求、禁止の属性が出ないこと。
- 結合：開発環境で申請 → 承認 → 構築を流し、Collector の出力に、サービスをまたいでつながったトレースと、構築ジョブのトレースがあること。出力に秘密、メールアドレス、クエリー文字列が無いこと。
- Collector を止めた状態で E2E（26 件）が通ること。Collector を動かした状態でも通ること。

## 8. 量の見積もり

開発環境で Collector の出力をファイルに書き、次を測る。

1. 何も操作しない 10 分間のバイト数（メトリクスが大半）。
2. E2E を 1 回流したときのバイト数（トレースとログ）。

1 を 30 日ぶんに伸ばし、2 に「1 日の利用の見込み」を掛けて足す。合計が月 10GB を超えるなら、メトリクスの数とラベルを減らす。
結果は `docs/operations.md` に書く。New Relic 側では、取り込み量のアラート（月 50GB に達したら通知）を設定する手順を案内する。

実測（2026-12-01、開発環境。詳しくは `docs/operations.md` 8.4）：月 約 2.8GB（何もしなくても出る量 2.39GB と、1 日の利用を E2E 20 回ぶんと置いた利用のぶん 0.42GB）。目安の 10GB 以下。
この実測は、DB の問い合わせの span が無く、遅いとみなすしきい値が 2 秒だったときのもの。本番で New Relic が数えた取り込み量は月 0.4GB 前後だった。

DB の問い合わせの span を足し、しきい値を 500ms に下げたあとの見込み（**測っていない。下の仮定から計算した値**）：

- 1 回の E2E で残ったトレースは約 100 本、span は約 490 個（1 本あたり約 5 個）、トレースのバイト数は約 32 万（span 1 個あたり約 650 バイト）。
- DB を使うのは auth、tenant、notifier、haas-tenant。受けた要求 1 件の問い合わせは 1〜5 回ほどと置き、トランザクションの `db.tx` と、ときどき `db.connect` が加わる。
  構築ジョブのトレースで DB を使うのは、tenant への complete や fail など数回だけと置く（ジョブのログの送信と heartbeat は `Untraced` なので span を作らない）。
  これで span は 1.5〜3 倍になると見込む。DB の span は属性が少ないので 1 個あたりのバイト数はいまの span より小さいが、同じと置く。
- 500ms より遅いトレースが残るようになるぶん、残るトレースは最大 1.5 倍と置く（エラー、構築ジョブ、残りの 5% で残るものは変わらない）。
  ただし、500ms のしきい値では、いつも 500ms を超える経路（メールの送信、HaaS の画面、ポータルの初回の OIDC の discovery など）は全件残る。これらが多いと 1.5 倍を超える。
  有効にしたら `FROM Span SELECT percentile(duration.ms, 50, 95) FACET name` で、いつも 500ms を超える span の名前と数を確かめる。多ければ、`slow` を割合と組み合わせる（tail_sampling の `and` で、500ms 超のうち一部だけを残す。2 秒超は全件残すなど）。
- トレースの量は、いまの月 0.19GB から 0.29〜0.86GB になる。メトリクスとログは変わらない。合計は月 約 2.9〜3.5GB（開発環境で測る方法での値）で、目安の 10GB 以下。

足したあとに開発環境で測った値（E2E の全件を 2 回。`deploy/otel/measure.sh`）：

- E2E 1 回で span は 2,561〜3,083、トレースは 218〜270 本（足す前は span 600〜700、トレース 130〜150 本）。構築ジョブ 1 本の span は 15〜34（足す前は 7〜19）、ログインは 14〜15。
- 500ms を超えて残ったトレースは全体の 39〜56%。多いのは `POST /login`（argon2）、HaaS のタブの画面（Headscale の API が 1 回 250〜400ms）、管理者の HaaS のインスタンスの画面、構築ジョブ。上の「最大 1.5 倍」という仮定は外れた。
- トレースは月 0.91〜1.11GB、合計は月 4.3〜4.7GB で、目安の 10GB 以下。増えたときは、`slow` を割合と組み合わせるか、しきい値を上げる。
- 有効にしたあと、`docs/operations.md` 8.4 の方法で測り直し、8.3 の NRQL で本番の実際の量（span の数と GB）を確かめて、ここを実測に置き換える。
  上限の歯止めは、親の span 1 つにつき DB の span 200 個（3.2）。これを超えるときは親の `db.spans_dropped` に数が出るので、多いときは計装を見直す。
