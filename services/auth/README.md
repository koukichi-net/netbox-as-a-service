# auth（ID 基盤）— 利用側サービスを足す人向けの手引き

auth は、同じサーバーで動くサービスに共通のログインを提供する OpenID Connect のプロバイダーである。
利用者はパスワードかパスキーでログインし、利用側のサービスは **OIDC（認可コード + PKCE）だけ** で auth とつながる。
利用側は auth の DB も画面も知らなくてよい。設計の正本は `docs/design.md` の 12 章である。

## 1. クライアントを登録する

`OIDC_CLIENTS_FILE`（YAML）に 1 件足し、auth を再起動する。

```yaml
clients:
  - id: my-service                  # 小文字の英数字と . _ -
    name: 私のサービス                # ログイン画面の「ログイン先」に出る名前
    secret_file: /run/secrets/oidc_my_service_secret   # 32 文字以上の乱数。相対パスは設定ファイルの場所から
    redirect_uris: ["https://my.iikanzi.com/auth/callback"]
    post_logout_redirect_uris: ["https://my.iikanzi.com/"]
    home_url: https://my.iikanzi.com/   # 省略可。指定すると、アカウントの画面に「（name）に戻る」のボタンが出る（required_group が空のサービスだけ）
    required_group: ""              # 空なら誰でも。指定すると、そのグループの人だけがログインできる
    access_token_ttl: 12h           # 省略可（5m〜24h、既定 12h）
```

- client_secret は秘密ファイルで渡す（例 `openssl rand -base64 48 > oidc_my_service_secret`）。同じ値を利用側にも渡す
- `redirect_uris` は完全一致で照合する。`https` だけを使える（`http` は `localhost` と `*.localhost` の開発用だけ）
- `required_group` を満たさない人には、利用側に戻さず auth の画面で「このサービスを使う権限がありません」と出す
- グループへの出し入れは管理 API（`PUT /v1/users/{id}/groups`）で行う

## 2. エンドポイント

discovery（`<issuer>/.well-known/openid-configuration`）に全部載っている。issuer は `PUBLIC_URL`（本番 `https://id.iikanzi.com`）である。

| 用途 | パス | 呼ぶもの |
|---|---|---|
| discovery | `/.well-known/openid-configuration` | 利用側のサーバー |
| 認可 | `/authorize` | ブラウザー（公開 URL） |
| トークン | `/oauth/token`（POST） | 利用側のサーバー |
| userinfo | `/userinfo` | 利用側のサーバー |
| 公開鍵（JWKS） | `/keys` | 利用側のサーバー |
| ログアウト | `/end_session` | ブラウザー（公開 URL） |
| 失効 | `/revoke`（POST） | 利用側のサーバー |

- 使えるのは `response_type=code` と `grant_type=authorization_code` だけである。**PKCE（`code_challenge_method=S256`）は必須**で、ないと `error=invalid_request` で戻す
- クライアント認証は `client_secret_basic`（推奨）か `client_secret_post` である
- `golang.org/x/oauth2` を使う場合は `Endpoint.AuthStyle = oauth2.AuthStyleInHeader` を指定すること。自動判定のままだと、失敗したときに別の方式で送り直し、その間に認可コードを使い切ってしまう（認可コードは 1 回限り・2 分で失効）
- refresh token は出さない。アクセストークンの期限（既定 12 時間）が利用側のセッションの上限である
- `prompt=none`（ログインしていなければ `error=login_required`、`required_group` を満たさなければ `error=access_denied` で戻る）、`prompt=login`、`max_age` に対応している
- `response_mode` は省略するか `query` にすること（`form_post` などは受け付けない）

## 3. スコープとクレーム

スコープは `openid profile email groups` である。

| クレーム | スコープ | 中身 |
|---|---|---|
| `sub` | openid | 利用者の ID（ULID）。変わらないので、利用側の利用者はこれで結び付ける |
| `name` | profile | 表示名 |
| `email`、`email_verified` | email | メールアドレス（小文字）。確認済みの人しかログインできないので常に true |
| `groups` | groups | グループ名の配列（なければ空の配列） |
| `amr` | — | `["pwd"]`（パスワード）か `["hwk","user"]`（パスキー） |

ID トークン（RS256、有効 10 分）にも同じクレームが入るが、権限の判断には **userinfo の結果** を使うこと。
グループの変更や無効化は userinfo にすぐ反映される。

## 4. セッションとログアウト

- ログイン後は、受け取ったアクセストークンを利用側のセッションに持ち、リクエストのたびに userinfo で確かめる（結果は 30 秒までキャッシュしてよい）
- userinfo が **401**（`WWW-Authenticate: Bearer error="invalid_token"`）を返したら、利用側のセッションを消してログインし直してもらう。無効化、パスワードの再設定、auth でのログアウト、期限切れのいずれでも 401 になる
- ログアウトは、利用側のセッションを消してから、ブラウザーを `end_session` へ送る
  `GET /end_session?id_token_hint=<ID トークン>&post_logout_redirect_uri=<登録した URL>&state=<任意>`
  - `id_token_hint` があれば、その場で auth のセッションを終え、そこから発行したトークンもすべて失効させて戻す（ほかのサービスも次の userinfo で切れる）
  - `id_token_hint` がなければ、auth の画面で確認してから戻す
  - `post_logout_redirect_uri` は `client_id` か `id_token_hint` と一緒に送り、登録したものと完全一致させる

## 5. 内部網から呼ぶときの注意

- token・userinfo・jwks・revoke・discovery は、内部網の URL（例 `http://auth:8080`）で呼んでよい。issuer は固定なので、discovery の中の URL は公開 URL のままである。**パスは同じなので、ホストだけを内部の URL に差し替えて** 呼ぶこと（ID トークンの `iss` の検証には公開 URL を使う）
- `/authorize` と `/end_session` はブラウザーが開くので、必ず公開 URL にする
- 内部網向けの管理 API（`/v1/users` など）と `/readyz` は、別の待ち受け `ADMIN_LISTEN_ADDR`（既定 `:8081`、NaaS の構成では `http://auth-admin:8081`）にあり、`Authorization: Bearer <ADMIN_API_TOKEN>` が必要である。公開側（`:8080`）では `/v1/` は 404 である。`:8081` は Traefik につながないこと
- 管理 API で、管理者のグループ（`BOOTSTRAP_ADMIN_GROUPS` の先頭）の有効な最後の 1 人を無効にしたりグループから外したりすると、409 `last_admin` が返る
- 利用側の Cookie と auth の Cookie は別のホストに置く。auth の Cookie は `COOKIE_SECURE=true` のとき `__Host-` 付きで、ほかのサブドメインからは上書きできない

## 6. auth を動かす人へ

- `MASTER_KEY`（`_FILE` 可、32 バイト以上。例 `openssl rand -base64 48`）が必須である。署名鍵などの DB の秘密はこの鍵から導いた鍵で暗号化する。**変えると起動できなくなる**ので、DB とは別にバックアップすること
- リバースプロキシーの後ろに置くときは、`TRUSTED_PROXIES` にプロキシーのアドレス（CIDR）を書く。書かなければ X-Forwarded-For を見ないので、回数の上限がプロキシーのアドレス 1 つにまとめて掛かる
- 回数の上限は `RATE_LIMIT_*` で変えられる（`docs/design.md` の 12 章「回数の上限」）

## 7. 開発と試験

```sh
make vet test             # 単体テスト
make test-integration     # MySQL 8.4 のコンテナで結合テスト（OIDC は go-oidc と x/oauth2 で確かめる）
cd visual && npm install && node run.mjs all   # パスキーのブラウザー試験と全画面の撮影
```

開発時の issuer は `http://id.localhost:8080` である。Chromium は `*.localhost` を安全なオリジンとして扱うので、http でもパスキーが使える（試験は Chromium で行っている。ほかのブラウザーで使えない場合は Chromium で開くこと）。
RP ID は `PUBLIC_URL` のホスト名で、**あとから変えると登録済みのパスキーが使えなくなる**。
