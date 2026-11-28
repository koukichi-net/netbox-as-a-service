# 運用の手引き

本番のサーバーでの配備、更新、バックアップ、サービスの追加、障害の見方をまとめる。構成の正本は `docs/design.md` の 13 章。

- compose プロジェクトは 2 つ：`platform`（`platform/`。Traefik と mailserver）と `naas`（直下。NaaS 本体）
- 操作は `make`（リポジトリの直下で実行）。`make help` で一覧が出る
- 設定は `deploy/env/prod.env`、秘密は `secrets/`（どちらも git に入れない）

## 1. 初回の配備

前提：Linux（systemd）、Docker Engine 28 以降と compose v2.33 以降、Tailscale がホストに入っていてログイン済み、`make` と `git`。
以下の `sudo` の付いた作業は root の権限が要る。

`make` は最小構成の Ubuntu や Debian には入っていないことがある。操作はすべて `make` で行うので、なければ先に入れる：

```sh
sudo apt install -y make
```

### 1.1 取得と設定

置き場所は `/opt/naas` でなくてもよい。利用者のホームの下（例 `~/naas`）に置けば、取得と設定に `sudo` は要らない。
以下では置き場所を `<置き場所>` と書く。

```sh
git clone <リポジトリ> <置き場所> && cd <置き場所>
cp deploy/env/prod.env.example deploy/env/prod.env
vi deploy/env/prod.env        # 値を確かめる（BASE_DOMAIN、ADMIN_HOST、PUBLIC_IP など）
```

- サーバーへは `git clone` / `git pull` で配る（ファイルのモードを手元から持ち込まない）
- `ADMIN_ALLOW_CIDRS` は必須。本番は `100.64.0.0/10,fd7a:115c:a1e0::/48,198.18.18.1/32`（Tailscale の範囲と、edge 網のゲートウェイ）
- `198.18.18.1/32` が要るのは、Tailscale から来た接続が Docker の中継プロセス（docker-proxy）を通り、Traefik からは接続元が `198.18.18.1` に見えるため。Tailscale の範囲だけだと、Tailscale からでも 403 になる。この値を入れてよいのは、1.4 のファイアウォールを入れてから（理由は 1.4）

### 1.2 Cloudflare の API トークン

Let's Encrypt の DNS-01 に使う。Cloudflare の「My Profile」→「API Tokens」で、権限 `Zone / DNS / Edit`、対象のゾーン `iikanzi.com` だけのトークンを作る。

```sh
mkdir -p secrets && chmod 700 secrets
( umask 077; read -rs -p 'token: ' t; printf '%s' "$t" > secrets/cf_dns_api_token ); echo
chmod 644 secrets/cf_dns_api_token   # コンテナの中から読めるように。保護は secrets/ の 0700 で行う
```

チャットやシェルの履歴にトークンを残さない。

### 1.3 Tailscale の HTTPS 証明書

管理者ポータル（`https://koukichi-test.snow-kardashev.ts.net:8443`）の証明書は、Traefik がホストの `tailscaled` から取る。

1. Tailscale の管理画面の「DNS」で MagicDNS と「HTTPS Certificates」を有効にする
2. ホストで `tailscale status` を見て、マシン名が `koukichi-test`、tailnet の名前が `snow-kardashev.ts.net` であることを確かめる（違えば `prod.env` の `ADMIN_HOST` と `deploy/auth/clients.prod.yaml` を直す）
3. `/var/run/tailscale/tailscaled.sock` があることを確かめる（Traefik のコンテナにマウントする）

### 1.4 ファイアウォール

ファイアウォールは、管理者ポータルを公開する前（1.6 の `make prod-up` の前）に入れる。

```sh
sudo deploy/firewall.sh install    # /usr/local/sbin/naas-firewall に写し、systemd のユニットを有効にする
sudo deploy/firewall.sh status     # 規則と当たった回数
```

順序を守る理由：`ADMIN_ALLOW_CIDRS` は `198.18.18.1` を許す。Docker の中継プロセスを通った接続は、どこから来たものでも接続元が `198.18.18.1` に見えるので、Traefik の接続元の制限（`ipAllowList`）だけでは Tailscale 以外からの接続と見分けられない。
`firewall.sh` が `tailscale0` 以外から 8443 番に届く接続と、テナントの網からホストへの接続を落とすことで、`198.18.18.1` に見えるのは Tailscale とホスト自身からの接続だけになる。ファイアウォールを入れる前に起動すると、この前提が成り立たないまま 8443 番が開く。

入れたあと、次の 2 つを確かめる：

- Tailscale の外（携帯の回線など）から `https://<公開 IP>:8443/` につなぐと、応答がなく時間切れになる
- Tailscale につないだ端末から `https://koukichi-test.snow-kardashev.ts.net:8443` を開くと、403 にならずにログインの画面へ進む（1.6 の起動のあと）

規則の中身：

- テナントの網（198.18.0.0/20、198.18.16.0/24）から、外向きの 25/tcp、ホスト自身、プライベートアドレス、100.64.0.0/10、169.254.0.0/16 への通信を落とす。naas-tenant-edge の中は Traefik（198.18.16.2）との通信だけを通す
- 8443/tcp は `tailscale0` から来たものだけを通す
- Docker を再起動すると入れ直す（ユニットが `docker.service` に連動する）。`firewall.sh` を直したら `install` し直す
- 上の規則のほかに、ホストのファイアウォール（ufw など）で 22（SSH）、80、443、25 を開けておく。Docker が公開するポートは ufw の規則を通らないので、絞る規則は `firewall.sh`（DOCKER-USER）に書く
- 外向きの 25/tcp を事業者が塞いでいないか確かめる（`docs/mail.md` 6 章）

### 1.5 DNS

Cloudflare に登録する（どれも「DNS only」。プロキシしない）：

| 名前 | 種類 | 値 |
|---|---|---|
| naas.iikanzi.com | A | 103.202.216.12 |
| *.naas.iikanzi.com | A | 103.202.216.12 |
| id.iikanzi.com | A | 103.202.216.12 |

AAAA は登録しない（入口は IPv4 だけで待つ）。管理者ポータルの名前は公開 DNS に載せない。
メールの DNS（MX、SPF、DKIM、DMARC、PTR）は、起動後に `make print-dns` の出力で登録する（`docs/mail.md`）。

### 1.6 起動

```sh
make prod-up
```

NetBox のイメージがなければ先に組み（`make netbox-image`。十数分かかる）、秘密を `secrets/` に作り（既存のファイルは作り直さない）、`platform` → `naas` の順に起動する。
初回は Let's Encrypt の証明書の取得に 1〜2 分かかる。`make prod-logs` で `Unable to obtain ACME certificate` が出ていないか見る。

### 1.7 最初の管理者のログイン

- ログインに使うメールアドレスは `prod.env` の `NAAS_ADMIN_EMAIL`、パスワードは `sudo cat secrets/bootstrap_admin_password`
- Tailscale につないだ端末で `https://koukichi-test.snow-kardashev.ts.net:8443` を開き、ID 基盤でログインする
- ログインしたら、ID 基盤のアカウントの画面でパスワードを変え、パスキーを登録する（`bootstrap_admin_password` は最初の 1 回だけ使われ、以後は参照されない）

## 2. 更新

```sh
cd <置き場所>
git pull
make prod-up      # 変わったサービスだけ作り直される
```

- `deploy/env/prod.env.example` に項目が増えていたら `prod.env` にも足す（`diff deploy/env/prod.env.example deploy/env/prod.env`）
- NetBox のイメージを新しくする：`make netbox-image`（同じ土台とカタログなら組み直さない。`REBUILD=1 make netbox-image` で組み直す）。既存のテナントは記録したイメージのまま動き、新しく構築するテナントから新しいイメージを使う
- 止めるときは `make prod-down`（データとテナントは残る。テナントの NetBox は動き続ける）

## 3. バックアップ

消すと戻せないもの：

| もの | 場所 | 備考 |
|---|---|---|
| 秘密 | `secrets/` | 特に `auth_master_key`（ID 基盤の署名鍵と DB の秘密を暗号化している。失うと auth が起動できない）。DB とは別の場所に保管する |
| NaaS の DB | ボリューム `naas_mysql-data` | `docker exec naas-mysql-1 sh -c 'mysqldump -uroot -p"$(cat /run/secrets/mysql_root_password)" --single-transaction --all-databases'` で取る。中身は秘密として扱う |
| テナントの記録 | ボリューム `naas_provisioner-state` | テナントごとの秘密、網のアドレス、イメージの記録 |
| テナントのデータ | ボリューム `naas-t-<id>_postgres` など | テナントごとの NetBox の DB とファイル |
| DKIM の鍵 | ボリューム `platform_dkim-keys` | 失うと DNS の登録をやり直す |
| 証明書 | ボリューム `platform_letsencrypt` | 失っても取り直せるが、発行の回数の上限に注意 |
| 設定 | `deploy/env/prod.env` | |

ボリュームの写しは、止めてから取るのが確実（`docker run --rm -v <ボリューム>:/v:ro -v $PWD:/out alpine tar czf /out/<名前>.tgz -C /v .`）。

## 4. 別のサービスを足す

同じサーバーに別のサービス（別の compose プロジェクト）を載せるときの手順。

### 4.1 入口（Traefik）

1. そのサービスの compose で、外部ネットワーク `edge`（`external: true`）につなぐ
2. 経路を書いたファイル（例 `myapp.yml`）を、外部ボリューム `edge-dynamic` に置く。NaaS の `traefik-config`（`deploy/traefik/install.sh`）と同じく、一時ファイル（拡張子 `.tmp`）に書いてから `mv` で置く
3. ルーターやミドルウェアの名前には、サービスの名前を前置する（例 `myapp-web`）。`naas-` と `tenant-` で始まる名前は NaaS が使う
4. 証明書はルーターで宣言する：`tls: { certResolver: le, domains: [{ main: myapp.iikanzi.com }] }`。DNS の A レコードを足す
5. エントリーポイントは `websecure`（443）。HTTP（80）は自動で https に転送される

### 4.2 メール

1. そのサービスを外部ネットワーク `mail` に、固定のアドレスでつなぐ（198.18.19.11 など。.2〜.127 のうち未使用のもの）
2. `deploy/env/prod.env` の `RELAY_NETWORKS` にそのアドレスの /32 を書き足し、`make prod-up` で mailserver を作り直す
3. SMTP は `mailserver:25`（認証なし、平文。網の中だけ）。ヘッダーの From は `@iikanzi.com` のアドレスにする（DKIM の署名ドメイン）。エンベロープ From は mailserver が `bounce@naas.iikanzi.com` に書き換える
4. 文面の組み立てと再送はそのサービスで行う（NaaS の notifier はほかのサービスには使わない）

### 4.3 ログイン（ID 基盤）

1. `deploy/auth/clients.prod.yaml` に 1 件足す（`services/auth/README.md` の 1 章）。秘密は `openssl rand -hex 32 > secrets/oidc_<名前>_secret` で作る
2. compose.yaml の auth の `secrets` にそのファイルを足し、`make prod-up` で auth を作り直す
3. 利用側は issuer `https://id.iikanzi.com` に OIDC（認可コード + PKCE）でつなぐ。内部網から呼ぶ場合は auth を `edge` 網経由で `http://auth:8080` と呼べる

## 5. プラグインを足す

1. `plugins/catalog.yaml` に 1 件足す（版は固定する）
2. 開発環境で確かめる：`make netbox-image` → `make -C services/provisioner verify-catalog`（全部のプラグインで起動とマイグレーションを確かめる。十数分かかる）
3. 本番で `git pull` → `make netbox-image` → `make prod-up`（tenant がカタログを読み直す）
4. 既存のテナントは古いイメージのままなので、新しいプラグインは新しく構築したテナントから選べる

## 6. よくある障害の見方

| 症状 | 見るところ |
|---|---|
| どの画面も開けない | `docker ps` で `platform-traefik-1` が healthy か。`make prod-logs` の Traefik のエラー。`sudo deploy/firewall.sh status` |
| 証明書のエラー | Traefik のログの `Unable to obtain ACME certificate`（Cloudflare のトークンの権限、DNS の A レコード）。管理者ポータルなら `tailscale cert` がホストで動くか、`tailscaled.sock` のマウント |
| 管理者ポータルが 403 | Tailscale を経由していない（`ipAllowList`）。Tailscale からでも 403 なら、`ADMIN_ALLOW_CIDRS` に `198.18.18.1/32` があるか（1.1）。IPv6 で来ていないか（8443 は IPv4 だけで待つ） |
| テナントの NetBox のページの読み込みが終わらない | 静的ファイルの一部が返っていない。テナントの `compose.yaml`（`STATE_DIR` の下）に小さな `GRANIAN_BACKPRESSURE` が入っていないか（`docs/design.md` 6 章）。provisioner の `NETBOX_WEB_BACKPRESSURE` を外す。既存のテナントの compose は、次の reconfigure（プラグインの変更）か provision のときに今の設定で作り直される |
| ログインで「しばらく時間をおいてください」 | auth の回数の上限（`RATE_LIMIT_*`）。Traefik の後ろなので `TRUSTED_PROXIES`（198.18.18.2/32）が効いているか |
| 構築が終わらない・失敗する | 管理者ポータルのインスタンスの履歴と `last_error`。`docker logs naas-provisioner-1`。`docker ps -a --filter label=io.naas.tenant=<id>` |
| テナントの URL が 404 | `docker exec platform-traefik-1 ls /dynamic` に `tenant-<id>.yml` があるか |
| メールが届かない | 管理者ポータルの「メール」（notifier の送信履歴）。`docker logs platform-mailserver-1` の `status=deferred` / `bounced`（`docs/mail.md` 9 章） |
| 容量の上限で承認できない | `MAX_TOTAL_INSTANCES`（prod.env）。`docker stats` でメモリを見て決める |
| メモリ不足で落ちる | `docker inspect -f '{{.State.OOMKilled}}' <コンテナ>`。各サービスの `mem_limit` |

ログはすべて `docker logs <コンテナ>`（json-file、10MB × 5 で回る）。
