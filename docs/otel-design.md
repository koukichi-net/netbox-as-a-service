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
| `OTEL_SERVICE_NAME` | `naas-auth`、`naas-tenant`、`naas-provisioner`、`naas-notifier`、`naas-user-portal`、`naas-admin-portal`、`haas-tenant`、`haas-provisioner`、`haas-control`、`haas-user-portal` |
| `OTEL_RESOURCE_ATTRIBUTES` | `deployment.environment.name=prod`（開発は `dev`。env ファイルの `OTEL_DEPLOYMENT_ENVIRONMENT`）、`service.namespace=naas` か `haas` |

- `service.version` は付けない。コミットの ID を compose から渡すと、更新のたびに 10 個のサービスがどれも作り直され、構築中のジョブが止まるため。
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
- MySQL は、要求ごとの span は作らない（量が多い）。遅い問い合わせ（500ms 超）とエラーだけを span のイベントにする。
- 構築ジョブ（provisioner、haas-provisioner）は、ジョブ 1 件を 1 本のトレースにする。段階（網を作る、イメージを取る、起動を待つ、など）を子の span にし、属性 `job.kind`（`provision`、`reconfigure`、`destroy`、`other` のどれか）と `job.id` を付ける。ジョブを取りに行く空振りのポーリングには span を作らない。
- サービス側のサンプリングは全件（`parentbased_always_on`）。間引きは Collector でまとめて行う（5 章）。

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
2. 2 秒より遅いトレースは全件残す。
3. 構築ジョブのトレース（`job.kind` がある）は全件残す。
4. 残りは 5% を残す。

判定の実際の動き：
- 判定はトレースの最初の span が届いてから 10 秒後に、それまでに届いた span だけで行う。
- 判定の結果は残すトレースと捨てるトレースの両方を覚えておく（それぞれ 2 万本まで）。判定のあとに届いた span は同じ結果になる。
- そのため、10 秒を超える要求では、判定のときにまだ届いていない span（多くは要求全体を表す根の span）の遅さや失敗は、判定に使われない。
  それまでに届いた子の span だけで、遅い（最初の開始から最後の終了まで 2 秒超）・失敗・構築ジョブのどれにも当たらなければ、トレース全体を捨てる。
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
