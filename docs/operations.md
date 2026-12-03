# 運用の手引き

本番のサーバーでの配備、更新、バックアップ、サービスの追加、障害の見方をまとめる。構成の正本は `docs/design.md` の 13 章。
2 つ目の製品 HaaS（Headscale as a Service。設計は `docs/haas-design.md`）の配備と運用は 7 章で扱う。
New Relic へのトレース、メトリクス、ログの送信（OpenTelemetry。設計は `docs/otel-design.md`）は 8 章で扱う。既定では無効。
開発機での試験（`make test`、E2E、CI）と開発環境の止め方は 9 章で扱う。

- compose プロジェクトは 2 つ：`platform`（`platform/`。Traefik と mailserver）と `naas`（直下。NaaS 本体と HaaS のサービス）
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
- `PUBLIC_IP` と `PUBLIC_IPV6` は、公開 DNS の A と AAAA の値（1.5）。compose が使うのは `PUBLIC_IP` だけ（mailserver の 25 番）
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

管理者ポータル（`https://koukichi-test.snow-kardashev.ts.net:8443`）の証明書は、ホストの `deploy/tailscale-cert.sh` が `tailscale cert` で取り、
ファイルとして Traefik に読み取り専用で渡す。インターネットに面した Traefik には `tailscaled` のソケットを渡さない（渡すと、Traefik が乗っ取られたときにホストの Tailscale を操作される）。

1. Tailscale の管理画面の「DNS」で MagicDNS と「HTTPS Certificates」を有効にする
2. ホストで `tailscale status` を見て、マシン名が `koukichi-test`、tailnet の名前が `snow-kardashev.ts.net` であることを確かめる（違えば `prod.env` の `ADMIN_HOST` と `deploy/auth/clients.prod.yaml` を直す）
3. 証明書の取得と更新の仕組みを入れる（`prod.env` を作ってから。名前は `prod.env` の `ADMIN_HOST` から読む）：

```sh
sudo deploy/tailscale-cert.sh install   # /usr/local/sbin/naas-tailscale-cert に写し、systemd のタイマー（1 日 1 回）を有効にして、初回の取得を行う
sudo deploy/tailscale-cert.sh status    # 名前、証明書の期限、Traefik の設定、タイマー
```

- 証明書は `/var/lib/naas/tailscale-cert/`（root だけが入れる 0700。鍵は 0600）に置き、Traefik のコンテナに `/certs` として読み取り専用でマウントする
- `tailscale cert` は `tailscaled` が持っている証明書を返し、残りの有効期間が `--min-validity`（240h＝10 日）を切ったときだけ取り直す。変わらなければファイルも書き換えない。
  Tailscale の文書は、`tailscale cert` で作った証明書の更新は利用者の責任としている（`tailscale.com/kb/1153/enabling-https`）。そのため毎日タイマーで動かす
- 証明書が変わったら、スクリプトは Traefik の動的設定（ボリューム `edge-dynamic` の `naas-admin-tls.yml`。証明書の sha256 を書いてある）を書き換える。
  Traefik は証明書のファイルが変わっただけでは読み直さず、動的設定のファイルが変わったときに証明書も読み直すため（実機で確かめた）
- 初めての配備で `make prod-up` より前に `install` すると、まだボリューム `edge-dynamic` が無いので、Traefik の設定は置かれない（そう表示される）。1.6 の `make prod-up` のあとに `sudo deploy/tailscale-cert.sh renew` を 1 回実行する
- `deploy/tailscale-cert.sh` を直したら `install` し直す。止めるときは `sudo deploy/tailscale-cert.sh remove`（タイマーと Traefik の設定を消す。証明書のファイルは残す）

### 1.4 ファイアウォール

ファイアウォールは、管理者ポータルを公開する前（1.6 の `make prod-up` の前）に入れる。

```sh
sudo deploy/firewall.sh install    # /usr/local/sbin/naas-firewall に写し、systemd のユニットを有効にする
sudo deploy/firewall.sh status     # 規則と当たった回数
```

順序を守る理由：`ADMIN_ALLOW_CIDRS` は `198.18.18.1` を許す。Docker の中継プロセスを通った接続は、どこから来たものでも接続元が `198.18.18.1` に見えるので、Traefik の接続元の制限（`ipAllowList`）だけでは Tailscale 以外からの接続と見分けられない。
`firewall.sh` が `tailscale0` 以外から 8443 番に届く接続と、テナントの網からホストへの接続を落とすことで、`198.18.18.1` に見えるのは Tailscale とホスト自身からの接続だけになる。ファイアウォールを入れる前に起動すると、この前提が成り立たないまま 8443 番が開く。

入れたあと、次を確かめる：

- Tailscale の外（携帯の回線など）から `https://<公開 IP>:8443/` につなぐと、応答がなく時間切れになる
- Tailscale の外から IPv6 で `https://[<公開 IPv6>]:8443/` につなぐと、つながらない（8443 は IPv6 で公開しない）
- Tailscale につないだ端末から `https://koukichi-test.snow-kardashev.ts.net:8443` を開くと、403 にならずにログインの画面へ進む（1.6 の起動のあと）
- Tailscale につないだ端末で、8443 の証明書が Tailscale のもの（Let's Encrypt が `koukichi-test.snow-kardashev.ts.net` に出したもの）になっている：
  `echo | openssl s_client -connect koukichi-test.snow-kardashev.ts.net:8443 -servername koukichi-test.snow-kardashev.ts.net 2>/dev/null | openssl x509 -noout -subject -issuer -enddate`。
  `TRAEFIK DEFAULT CERT` なら、証明書のファイルか Traefik の設定がまだ無い（6 章）

規則の中身：

- テナントの網（198.18.0.0/20、198.18.16.0/24）から、外向きの 25/tcp、ホスト自身、プライベートアドレス、100.64.0.0/10、169.254.0.0/16 への通信を落とす。naas-tenant-edge の中でテナントから始めてよいのは、Traefik（198.18.16.2）の 80/443（tcp）への接続だけ（Traefik から始まる接続とその戻りは通る）
- HaaS のテナントの網（198.18.32.0/20、198.18.20.0/24）も同じ規則で絞る。haas-tenant-edge の中でテナントから始めてよいのは Traefik（198.18.20.2）への接続だけ。haas-control（198.18.20.3）が始める通信は、テナントの Headscale への接続だけを通し、ほかの宛先へのものは落とす（7.1）
- 8443/tcp は `tailscale0` から来たものだけを通す（IPv4 と IPv6。IPv6 の規則は、8443 を IPv6 で公開しないので備えとして入れている）
- 80/443 の IPv6 は、Docker が自分の規則（ip6tables の DNAT）で通す。`firewall.sh` は IPv6 の 80/443 に何もしない
- Docker を再起動すると規則も入れ直される（ユニットが `docker.service` に連動する）。`firewall.sh` を直したら `install` し直す。
  `make prod-up` は、入っている規則（`/usr/local/sbin/naas-firewall`）が `deploy/firewall.sh` と違うときと、規則が入っていないときに、何もせずに止まる
- 上の規則のほかに、ホストのファイアウォール（ufw など）で 22（SSH）、80、443、25 を開けておく（80/443 は IPv4 と IPv6）。Docker が公開するポートは ufw の規則を通らないので、絞る規則は `firewall.sh`（DOCKER-USER）に書く
- 外向きの 25/tcp を事業者が塞いでいないか確かめる（`docs/mail.md` 6 章）

### 1.5 DNS

Cloudflare に登録する（どれも「DNS only」。プロキシしない）：

| 名前 | 種類 | 値 |
|---|---|---|
| naas.iikanzi.com | A | 103.202.216.12 |
| naas.iikanzi.com | AAAA | 2403:bd80:c000::30 |
| *.naas.iikanzi.com | A | 103.202.216.12 |
| *.naas.iikanzi.com | AAAA | 2403:bd80:c000::30 |
| id.iikanzi.com | A | 103.202.216.12 |
| id.iikanzi.com | AAAA | 2403:bd80:c000::30 |
| haas.iikanzi.com | A | 103.202.216.12 |
| haas.iikanzi.com | AAAA | 2403:bd80:c000::30 |
| *.haas.iikanzi.com | A | 103.202.216.12 |
| *.haas.iikanzi.com | AAAA | 2403:bd80:c000::30 |
| iikanzi.com | A | 103.202.216.12 |
| iikanzi.com | AAAA | 2403:bd80:c000::30 |
| www.iikanzi.com | A | 103.202.216.12 |
| www.iikanzi.com | AAAA | 2403:bd80:c000::30 |

- 値の正本は `prod.env` の `PUBLIC_IP` と `PUBLIC_IPV6`。`make print-web-dns` で上の表と同じものが出る（HaaS の 4 行が出るのは `HAAS_BASE_DOMAIN` があるとき、`iikanzi.com` と `www.iikanzi.com` の 4 行は `SITE_HOST` があるときだけ）
- `iikanzi.com`（ドメインの頂点。`SITE_HOST`）は各サービスへのリンクを並べる入口のページ（site-portal）。頂点には MX、SPF、DMARC などのメールのレコードもあるので、A と AAAA を足すだけにし、ほかのレコードは消さない
- `www.iikanzi.com` は、Traefik が `https://iikanzi.com/` へ転送するだけ（パスとクエリはそのまま。301）。A と AAAA の代わりに、`iikanzi.com` への CNAME 1 つでもよい（どちらも DNS only）。証明書は `iikanzi.com` の証明書にまとめて Traefik が取る（DNS-01 なので、DNS の種類はどちらでも取れる）
- HaaS の名前を Cloudflare のプロキシに通すと、Tailscale のクライアントがつながらない（7.2）
- AAAA は、入口が IPv6 で待つようになってから登録する（IPv4 だけで動いている本番を切り替えるときは 2.1 の手順のあと）
- 管理者ポータルの名前は公開 DNS に載せない
- `mail.naas.iikanzi.com` には A だけを置く（`docs/mail.md` 3 章）。個別のレコードがある名前にはワイルドカードが効かないので、`*.naas.iikanzi.com` の AAAA を置いても `mail.naas.iikanzi.com` に AAAA は付かない
メールの DNS（MX、SPF、DKIM、DMARC、PTR）は、起動後に `make print-dns` の出力で登録する（`docs/mail.md`）。

### 1.6 起動

```sh
make prod-up
```

NetBox のイメージがなければ先に組み（`make netbox-image`。十数分かかる）、MCP サーバーと Headscale のイメージを手元に無ければ取り、秘密を `secrets/` に作り（既存のファイルは作り直さない）、`platform` → MySQL → `naas` の順に起動する。
MySQL を起動したら、DB とユーザーを足すスクリプト（`deploy/mysql/init/01-databases.sh`。すでにあれば何もしない）を流してから、ほかのサービスを起動する。
1.4 のファイアウォールが入っていないか、`deploy/firewall.sh` と違うと、`make prod-up` は止まる。
初回は Let's Encrypt の証明書の取得に 1〜2 分かかる。`make prod-logs` で `Unable to obtain ACME certificate` が出ていないか見る。

### 1.7 最初の管理者のログイン

- ログインに使うメールアドレスは `prod.env` の `NAAS_ADMIN_EMAIL`、パスワードは `sudo cat secrets/bootstrap_admin_password`
- Tailscale につないだ端末で `https://koukichi-test.snow-kardashev.ts.net:8443` を開き、ID 基盤でログインする
- ログインしたら、ID 基盤のアカウントの画面でパスワードを変え、パスキーを登録する（`bootstrap_admin_password` は最初の 1 回だけ使われ、以後は参照されない）

### 1.8 Traefik の管理ページ

Traefik のダッシュボード（経路、サービス、ミドルウェア、証明書、入口の一覧と、それぞれのエラー・警告）を見られる。

- URL：`https://koukichi-test.snow-kardashev.ts.net:8443/traefik/dashboard/`（管理者ポータルと同じホストの `/traefik` の下。管理者ポータルの左の帯の「Traefik」からも開ける）。開発は `http://naas.localhost:8081/traefik/dashboard/`
- 見られるのは管理者（`naas-admin`）だけ。管理者ポータルと同じログインを使う：
  - 接続元は管理者ポータルと同じく、ホストのファイアウォール（8443 番は `tailscale0` からだけ）と Traefik の `ipAllowList`（`ADMIN_ALLOW_CIDRS`）で絞る
  - そのうえで、要求ごとに Traefik が管理者ポータルに問い合わせる（forwardAuth）。ログインしていなければ管理者ポータルのログイン（ID 基盤）へ送られ、ログインのあと `/traefik/dashboard/` に戻る。管理者でない人は ID 基盤のログインで断られ、ログイン中に管理者から外された人は 30 秒以内に 403 になる
  - 管理者ポータルからログアウトすると、管理ページも見られなくなる
- 80/443（利用者、ID 基盤、テナント、HaaS、`iikanzi.com`、`www.iikanzi.com`）からは、どのホスト名・パスでも届かない
- 見えるもの：全部の経路（テナントのホスト名を含む）、上流のアドレス、ミドルウェアの設定（`ADMIN_ALLOW_CIDRS` の値など）、証明書のドメイン、Traefik の版。秘密（Cloudflare のトークン、証明書の鍵）は出ない。読むだけで、ここから設定は変えられない
- API も同じ下にある（`/traefik/api/overview`、`/traefik/api/http/routers` など）。ブラウザーの外から読むときは、管理者ポータルにログインしたブラウザーの Cookie が要る（`curl` だけでは 302 になる）
- ダッシュボードへの要求は Traefik のアクセスログに残らない。認可の問い合わせは、管理者ポータルのログに次のように残る（Cookie やトークンは残さない）：
  - 通したとき：`forward auth: allowed`（`sub` と開いたパス）。同じ人については 5 分に 1 行まで
  - 断ったとき：`forward auth: forbidden`（`sub`）。毎回出る
- ブラウザーから外（`traefik.github.io` の Hub のデモの設定など）へは要求を出さない（経路の CSP で止める）。そのため、ブラウザーの開発者ツールのコンソールに `Worker verification failed: Failed to fetch` が出るが、画面には影響しない
- Traefik の版を上げたら、ダッシュボードが描けることを確かめる（`npx playwright test tests/site-traefik.spec.ts`）。真っ白なら、ダッシュボードの `index.html` の中の短いスクリプトが変わり、CSP の `sha256-…`（`deploy/traefik/naas.*.yml` の `naas-traefik-headers`）と合わなくなっている。
  本番や開発の `/traefik/dashboard/` を `curl` で取ると、ログインの Cookie が無いので 302 になり、`index.html` は取れない。新しい版の Traefik を使い捨てで動かし、認可を付けないルーターから取る（作業用のディレクトリで行う。`<版>` は新しい版）：
  ```sh
  d=$(mktemp -d); chmod 755 "$d"
  printf 'http:\n  routers:\n    d:\n      rule: PathPrefix(`/traefik`)\n      service: api@internal\n' > "$d/d.yml"; chmod 644 "$d/d.yml"
  docker run -d --rm --name traefik-csp -p 127.0.0.1:18999:80 -v "$d:/d:ro" \
    -e TRAEFIK_ENTRYPOINTS_WEB_ADDRESS=:80 -e TRAEFIK_PROVIDERS_FILE_DIRECTORY=/d \
    -e TRAEFIK_API=true -e TRAEFIK_API_DASHBOARD=true -e TRAEFIK_API_BASEPATH=/traefik traefik:<版>
  sleep 3
  curl -s http://127.0.0.1:18999/traefik/dashboard/ | python3 -c 'import sys,re,hashlib,base64; s=sys.stdin.buffer.read(); [print("sha256-"+base64.b64encode(hashlib.sha256(m).digest()).decode()) for m in re.findall(rb"<script>(.*?)</script>", s, re.S)]'
  docker rm -f traefik-csp; rm -r "$d"
  ```
  出た `sha256-…`（`<script>` と `</script>` のあいだの文字列を、前後の空白と改行を含めて SHA-256 にし、base64 にした値）で、`naas.prod.yml` と `naas.dev.yml` の両方の `script-src` の値を替える。`TRAEFIK_API_BASEPATH` は compose と同じ `/traefik` にする（スクリプトの中身が変わるため）。v3.7.20 では `sha256-SkeyewA0zBnIhW/lRxQW3HqTxwV7xO7zQfo1idtpVaA=` が出る
- 置き方は `make check-traefik`（`deploy/traefik/check.sh`）が確かめ、`make prod-up` と `make dev-up` の前に流れる。確かめること：
  - `api@internal` は admin の入口のこのルーターだけで、ログインと CSP が付く
  - ほかの `@internal` は、`www.iikanzi.com` を頂点へ転送するルーター `naas-site-www` の `noop@internal` だけ（ルーターと転送の中身も決めたとおり）
  - CSP の値は決まったもの（`'self'`、`'none'`、`data:`、`sha256-…`、style-src だけ `'unsafe-inline'`）だけ
  - `api.insecure`・`api.debug` と余計なポートが無い
  - `deploy/traefik/*.yml` は、いまの書き方（ルーターはブロックの形、値に引用符やコメントを付けない、など）から外れると通らない。書き方を変えるときは check.sh も直す
- 止める：
  - 経路だけ外す：`deploy/traefik/naas.prod.yml` と `naas.dev.yml` の `naas-traefik-dashboard` を消し、`deploy/traefik/check.sh` の確かめも外してから `make prod-up`（traefik-config が `naas.yml` を置き直し、Traefik はすぐ読み直す。Traefik の作り直しは無い）
  - API ごと止める：`platform/compose.yaml` の `TRAEFIK_API` を `"false"` にして `make prod-up`（Traefik が作り直され、数秒つながらない）。経路を残したままだと、そのルーターは参照先が無いエラーになるだけで使われない
- 管理者ポータル（admin-portal）が止まっているあいだは、管理ページも開けない（問い合わせに答えられないため。Traefik は 500 を返す）

## 2. 更新

```sh
cd <置き場所>
git pull
make prod-up      # 変わったサービスだけ作り直される
```

- `deploy/env/prod.env.example` に項目が増えていたら `prod.env` にも足す（`diff deploy/env/prod.env.example deploy/env/prod.env`）
  - `JOB_LOG_RETENTION_DAYS`（NaaS）と `HAAS_JOB_LOG_RETENTION_DAYS`（HaaS）：構築ジョブのログを、ジョブが終わってから残す日数。省けば 30。1 以上（0 や負の値では tenant / haas-tenant が起動しない）。短くすると、次の片付け（5 分ごと）で期間を過ぎたログが消える
  - `SITE_HOST`（必須）：ドメインの頂点の入口のホスト名（`iikanzi.com`）。無いと `make prod-up` が何も変える前に「SITE_HOST を env ファイルに書いてください」で止まる。足す前に 1.5 の DNS（`iikanzi.com` の A と AAAA、`www.iikanzi.com` の A と AAAA か CNAME）を置き、足したあとの `make prod-up` で Traefik が `iikanzi.com` と `www.iikanzi.com` の証明書を取る（1〜2 分。`make prod-logs` で `Unable to obtain ACME certificate` が出ていないか見る）。同じ版で Traefik の管理ページ（1.8）も入る（Traefik が作り直され、数秒つながらない）
    - `www.iikanzi.com` は `https://iikanzi.com/` への転送だけ（パスとクエリはそのまま）。すでに `SITE_HOST` を入れている本番では、`www.iikanzi.com` の DNS を置いてから `make prod-up` する。経路のファイルが変わるだけなので Traefik の作り直しは無く、`www.iikanzi.com` を含む証明書が追加で取られる（元の `iikanzi.com` だけの証明書も acme.json に残る）。確かめ：`curl -s -o /dev/null -w '%{http_code} %{redirect_url}\n' 'https://www.iikanzi.com/a?b=1'` が `301 https://iikanzi.com/a?b=1`、同じ形の `'http://www.iikanzi.com/'` が `https://www.iikanzi.com/` への転送（GET は 301。`curl -I` の HEAD や POST は 308 になる）
- `make prod-up`（と `make dev-up`）が「services/haas-… が services/… と違います」で止まったら、6 章の「`make prod-up` が check-shared で止まる」
- `deploy/firewall.sh` が変わっていたら、`make prod-up` の前に `sudo deploy/firewall.sh install` でファイアウォールを入れ直す（入れ直さないと `make prod-up` が止まる）
- NetBox のイメージを新しくする：`make netbox-image`（同じ土台とカタログなら組み直さない。`REBUILD=1 make netbox-image` で組み直す）。既存のテナントは記録したイメージのまま動き、新しく構築するテナントから新しいイメージを使う
- 止めるときは `make prod-down`（データとテナントは残る。テナントの NetBox は動き続ける）
- 前の版に戻す（`git checkout <前のコミット>` → `make prod-up`）ときは、その前に、再起動のジョブ（種類 `restart`）が `queued`・`running`・`failed` で残っていないことを、NaaS と HaaS の両方で確かめる（再起動を入れる前の版は `restart` を知らないので、残ったジョブとインスタンスを扱えない）：
  - `queued`・`running`：管理者ポータルの「順番待ち」に出る。終わるのを待つ
  - `failed`（再起動に失敗して状態が failed のインスタンス）：「インスタンス」で失敗のものを開き、再試行で稼働中に戻すか、削除する

### 2.1 IPv6 に切り替える（IPv4 だけで動いている本番を切り替える）

入口（80/443）を IPv6 でも使えるようにする変更（`docs/design.md` 13 章「IPv6」）を、IPv4 だけで動いている本番に入れる手順。
網 `edge` に IPv6 を足すには網を作り直す必要があり、作り直すには `edge` につながるコンテナ（Traefik と NaaS のサービス）をいったん外す。そのため、いつもの `git pull` → `make prod-up` だけでは入らない。
（そのまま `make prod-up` を打つと、`edge` に IPv6 がないことを `make` が見つけて、何も変えずに止まる。この確認がないと、compose は網を作り直そうとして Traefik を止め、網を消せずに失敗し、Traefik が止まったままになる。DinD で確かめた）

影響：

- 利用者ポータル、ID 基盤、管理者ポータルは、止めてから起動し終わるまで使えない。目安は 1〜2 分（DinD での実測は、止めるのに約 5〜8 秒、起動に約 30 秒）
- テナントの NetBox のコンテナは止まらない。テナントは `naas-tenant-edge` にだけつながり、`make prod-down` はこの網を消さない（「Resource is still in use」と出るのは想定どおり）。Traefik が止まっている間（実測で十数秒）だけ外から届かなくなる
- mailserver も数秒止まる。送信の依頼は notifier の DB に残り、起動後に送られる
- 構築や削除のジョブが動いていない時間に行う（`make prod-down` は動いているジョブを止めて tenant に戻す）

事前の確認（`sudo` が要るものに印を付けた）：

```sh
docker info -f '{{.ServerVersion}} {{.FirewallBackend.Driver}}'   # 28 以降、iptables であること
sudo ip6tables -S DOCKER-USER                                      # (sudo) 出れば Docker の ip6tables は有効。
                                                                   #   無ければ /etc/docker/daemon.json の "ip6tables": false を外す
ip -6 route show default                                           # ホストの IPv6 の既定経路。下の注意を参照
sysctl net.ipv6.conf.all.forwarding                                # 0 なら、切り替えで Docker が 1 にする
docker network inspect edge -f '{{range .Containers}}{{.Name}} {{end}}'
                                                                   # edge につながるコンテナ。NaaS と Traefik 以外が
                                                                   #   あれば、そのサービスも先に止める（4.1）
git log -1 --format=%H                                             # 切り替え前のコミット。戻すときに使うので控える
```

- Docker は IPv6 の網を作ると `net.ipv6.conf.all.forwarding=1` にし、ip6tables の FORWARD の既定を DROP にする。`ip -6 route show default` が `proto static` なら気にしなくてよい。`proto ra` で、RA をカーネルが受けている場合は、forwarding を 1 にすると RA を受けなくなり、既定経路の期限が切れるとホストの IPv6 が使えなくなる。その場合は、切り替えの前に `sudo sysctl -w net.ipv6.conf.<外向きの IF>.accept_ra=2` を入れ、`/etc/sysctl.d/` にも書く（Ubuntu の netplan と systemd-networkd は RA を自分で処理するので、通常は影響しない）
- Tailscale でこのホストを exit node やサブネットルーターにしている場合は、切り替えのあと IPv6 の転送が通るかも確かめる

切り替え（`sudo` は最後のファイアウォールだけ）：

```sh
cd <置き場所>
git pull
diff deploy/env/prod.env.example deploy/env/prod.env   # PUBLIC_IPV6 が増えている
vi deploy/env/prod.env                                 # PUBLIC_IPV6=2403:bd80:c000::30 を足す
make prod-down                                         # naas → platform の順に止める。edge と mail は消える
docker network inspect edge >/dev/null 2>&1 && docker network rm edge   # 残っていれば消す（ふつうは prod-down で消えている）
make prod-up                                           # edge を IPv6 付きで作り直し、platform → naas の順に起動
sudo deploy/firewall.sh install                        # (sudo) firewall.sh の変更を入れ直す（規則は前と同じ）
```

確かめ方：

```sh
docker network inspect edge -f '{{.EnableIPv6}}'                       # true
docker port platform-traefik-1                                         # [::]:80 と [::]:443 がある。8443 は 0.0.0.0 だけ
sudo ip6tables -t nat -S DOCKER | grep -E 'dport (80|443) '            # (sudo) DNAT の宛先が [fd00:198:18:18::2]:80 と :443
sudo deploy/firewall.sh status                                         # (sudo) NAAS-FW6 と NAAS-IN6 がある
```

- サーバーの外の IPv6 の端末から（DNS の登録前でも `--resolve` で試せる）：
  `curl -6 -s -o /dev/null -w '%{http_code}\n' --resolve naas.iikanzi.com:443:[2403:bd80:c000::30] https://naas.iikanzi.com/` が 200。`id.iikanzi.com` と、あるテナントの `<id>.naas.iikanzi.com` も同じく試す
- そのときの接続元がクライアントのアドレスのままか：`docker logs --since 5m platform-traefik-1 | grep -o '"ClientHost":"[^"]*"' | sort | uniq -c` に、その端末の IPv6 アドレスが出る（`fd00:198:18:18::1` が出たら docker-proxy を通っている。edge に IPv6 がないか、Docker の ip6tables が無効）
- サーバー自身から公開 IPv6 につなぐと docker-proxy を通るので、接続元は `fd00:198:18:18::1` に見える。確かめはサーバーの外から行う
- 8443 は IPv6 でつながらない：`curl -6 -k --connect-timeout 5 https://[2403:bd80:c000::30]:8443/` が失敗する。Tailscale からの管理者ポータル（IPv4）は今までどおり開ける
- 確かめたら、1.5 の AAAA（`*.naas.iikanzi.com` と `id.iikanzi.com`）を Cloudflare に足す（DNS only）。`naas.iikanzi.com` の AAAA はすでにある

戻し方（IPv4 だけの入口に戻す）：

```sh
cd <置き場所>
git checkout <控えた切り替え前のコミット>              # 作業ツリーを切り替え前に戻す（あとで git checkout main で戻る）
make prod-down
docker network inspect edge >/dev/null 2>&1 && docker network rm edge
make prod-up                                           # edge が IPv4 だけで作り直される
```

- Cloudflare で足した AAAA（`*.naas.iikanzi.com` と `id.iikanzi.com`）を消す。`naas.iikanzi.com` の AAAA は前からあり、IPv6 でつながらなければクライアントは IPv4 に切り替える
- `prod.env` の `PUBLIC_IPV6` は残しておいてよい（古い compose は読まない）
- ファイアウォールはそのままでよい（規則は前と同じ）

### 2.2 管理者ポータルの証明書をホスト側で取るように切り替える（Traefik の `tailscale` リゾルバーで動いている本番を切り替える）

前は Traefik にホストの `tailscaled.sock` をマウントし、Traefik の証明書リゾルバー `tailscale` で取っていた。新しい compose はソケットを渡さず、
ホストの `deploy/tailscale-cert.sh` が置いたファイルを読む。証明書のファイルを先に用意してから Traefik を作り直す（逆にすると、そのあいだ 8443 が Traefik の既定の証明書になる）。

```sh
cd <置き場所>
git pull                                   # 1. 新しいコードを取る（make prod-up はまだ。動いているコンテナは変わらない）
sudo deploy/tailscale-cert.sh install      # 2. タイマーを入れて、初回の取得を行う
sudo deploy/tailscale-cert.sh status       # 3. 証明書（koukichi-test.snow-kardashev.ts.net、期限）と「いまの証明書を指しています」を確かめる
sudo ls -l /var/lib/naas/tailscale-cert/   #    admin.crt（0644）と admin.key（0600）が root の持ち物である
make prod-up                               # 4. Traefik を作り直す（ソケットのマウントとリゾルバーが外れ、/certs をマウントする）
```

5. Tailscale につないだ端末で 8443 の証明書を確かめる（1.4 の最後の `openssl s_client`）。発行者が Let's Encrypt で、`TRAEFIK DEFAULT CERT` でないこと。
   ログイン画面まで進めること。`docker inspect platform-traefik-1 -f '{{range .Mounts}}{{.Source}} {{end}}'` に `tailscaled.sock` が無いこと

- 手順 2 から 4 までのあいだ、古い Traefik は置かれた `naas-admin-tls.yml` を読むが、`/certs` をマウントしていないので `Unable to parse certificate /certs/admin.crt` をログに出す。これは無視してよい（8443 はリゾルバーの証明書のまま）
- 手順 4 で Traefik を作り直すあいだ、80/443/8443 は数秒つながらない。同じ `make prod-up` で、2.3 の変更（mysql などの作り直し）も入る
- 戻すときは、前の版を `git checkout` して `make prod-up`（Traefik のリゾルバーで取り直す）。タイマーは `sudo deploy/tailscale-cert.sh remove` で消す

### 2.3 コンテナの権限とプロセス数の上限を足した版に上げるとき

- `make prod-up` で、`pids_limit` などを足したサービスはすべて作り直される（mysql、各 Go のサービス、Traefik、mailserver）。数秒〜数十秒つながらない時間がある
- mysql は最初から mysql ユーザー（uid 999）で動くようになり、cap をすべて外す。データのボリュームはこれまでも mysqld（uid 999）が書いてきたので、そのまま使える。
  作り直すときに MySQL は止まって起動し直す（版は 8.4.13 のままで、データの変換は起きない）。上げる前に 3 章の方法で `mysqldump` を取っておく
- mysql が起動しないとき：`docker logs naas-mysql-1` に `Permission denied` があれば、データのボリュームに uid 999 以外の持ち物のファイルがある。
  `docker run --rm -v naas_mysql-data:/v alpine find /v ! -user 999` で探し、`chown 999:999` で直す（root で動いていたころの entrypoint は起動のたびに直していた）
- mailserver は組むときにパッケージを最新にする。セキュリティの修正を取り込むには `docker compose -p platform --env-file deploy/env/prod.env -f platform/compose.yaml -f platform/compose.prod.yaml build --pull --no-cache mailserver` で組み直してから `make prod-up`

### 2.5 テナントの MCP サーバーを足した版に上げるとき

- `make prod-up` で tenant がマイグレーション 006 を流す。既存のインスタンスは MCP サーバーが無効のまま（構成は変わらない）。利用者がインスタンスの画面でチェックを入れて「変更を反映する」を押すと有効になる。新しい申請は既定で有効
- 同じ `make prod-up` で traefik-config が `naas.yml` を置き直し、MCP サーバーの経路が使うミドルウェア `tenant-mcp`（回数の上限つき）が入る。provisioner より前に入るので、順番は気にしなくてよい
- 既存のテナントの Traefik の設定（`tenant-<id>.yml`）は、次の provision か reconfigure のときに新しい形（NetBox 本体の経路から `/mcp` を除く）で書き直される。それまでの `/mcp` はこれまでどおり NetBox に届く（ログイン画面への転送）
- 既存のテナントでは、次の provision か reconfigure で netbox と netbox-worker のコンテナが 1 度だけ作り直される（MCP サーバーが NetBox を呼ぶときの名前 `netbox` を `ALLOWED_HOSTS` に足すため。`docs/design.md` 6 章）。プラグインの変更のときと同じく、数分のあいだ NetBox につながらないことがある
- MCP サーバーのイメージ（`docker.io/netboxlabs/netbox-mcp-server`。版と digest は `services/provisioner/internal/stack/mcp-image.txt` の 1 行）は、手元に無ければ `make prod-up` が Docker Hub から取る（`make mcp-image`）。このため、最初の構築で取りに行って失敗することはない
- provisioner に `TRAEFIK_TENANT_EDGE_IP`（naas-tenant-edge での Traefik のアドレス。`compose.yaml` に 198.18.16.2 を書いてある）が要る。このアドレスが、MCP サーバーが X-Forwarded-* を信じる接続元になる
- 容量：MCP サーバーを動かすテナントは、定常のメモリが 1 テナントあたり約 0.1 GiB 増える（`docs/design.md` 6 章の資源の表）。`MAX_TOTAL_INSTANCES` を見直す

### 2.6 MCP サーバーの版を上げる

1. `docker buildx imagetools inspect docker.io/netboxlabs/netbox-mcp-server:<版>` で digest（index）を調べ、linux/amd64 があることを確かめる
2. 公式の README と CHANGELOG で、使っている環境変数（`NETBOX_URL`、`TRANSPORT`、`HOST`、`PORT`、`TOKEN_PASSTHROUGH`、`FASTMCP_*`）、待ち受けのポートとパス（8000、`/mcp`）、ヘッダーの形（`Authorization: Bearer`）、トークンなしの要求に 401 を返すこと（ヘルスチェックが使う）が変わっていないかを確かめる
3. `services/provisioner/internal/stack/mcp-image.txt` を書き換える（provisioner と Makefile が読むのはこのファイルだけで、ほかに書くところは無い）。続けて `go test ./...`（ゴールデンファイルは `go test ./internal/stack -update`）と `make -C services/provisioner test-integration`、`make e2e` を通す
4. 本番で `git pull` → `make prod-up`。動いているテナントの MCP サーバーは、次の provision か reconfigure のときに新しいイメージで作り直される（それまでは前の版で動き続ける）

### 2.4 土台のイメージの既知の脆弱性（直せずに残るもの）

trivy（修正版のあるもの、HIGH 以上）で残るのは、公式イメージに同梱された `gosu`（古い Go の標準ライブラリで組まれている）、MySQL のイメージの MySQL Shell の Python パッケージ（cryptography、urllib3、certifi、pyOpenSSL）、テナントの PostgreSQL（Alpine）の libxml2。どれもいちばん新しいパッチ版のイメージ（mysql 8.4.13、postgres 18.7-alpine）にも入っており、こちらでは直せない。
実害は小さい：mysql は uid 999 で動かすので `gosu` を実行しない。テナントの postgres も uid 70 で動かすので `gosu` を使わない。MySQL Shell は使わない（ネットワークから届かず、起動もしない）。libxml2 は PostgreSQL の XML 関数から使われうるが、テナントの postgres に届くのはテナント自身の NetBox だけ。
公式イメージが新しくなったら、`docker buildx imagetools inspect` で digest を調べて固定し直す（mysql は compose.yaml、postgres は `services/provisioner/internal/stack/render.go`）。

## 3. バックアップ

消すと戻せないもの：

| もの | 場所 | 備考 |
|---|---|---|
| 秘密 | `secrets/` | 特に `auth_master_key`（ID 基盤の署名鍵と DB の秘密を暗号化している。失うと auth が起動できない）。DB とは別の場所に保管する |
| NaaS の DB | ボリューム `naas_mysql-data` | `docker exec naas-mysql-1 sh -c 'mysqldump -uroot -p"$(cat /run/secrets/mysql_root_password)" --single-transaction --all-databases'` で取る。中身は秘密として扱う |
| テナントの記録 | ボリューム `naas_provisioner-state` | テナントごとの秘密、網のアドレス、イメージの記録 |
| テナントのデータ | ボリューム `naas-t-<id>_postgres` など | テナントごとの NetBox の DB とファイル |
| HaaS の暗号鍵 | `secrets/haas_data_key` | haas-tenant が DB に入れる Headscale の API キーと OIDC のクライアントシークレットを暗号化している。失うと、暗号化した値が読めなくなる。DB とは別の場所に保管する |
| HaaS の DB | ボリューム `naas_mysql-data`（DB `haas_tenant`） | NaaS の DB と同じ `mysqldump --all-databases` に入る |
| HaaS のテナントの記録 | ボリューム `naas_haas-provisioner-state` | テナントごとの compose と `config.yaml`、運営用の API キー、網のアドレス |
| HaaS のテナントのデータ | ボリューム `haas-t-<id>_*` | テナントごとの Headscale の SQLite と noise の鍵（失うと端末をつなぎ直すことになる）。動かしたままでは、一貫した写しは取れない（`docs/haas-design.md` 9 章） |
| DKIM の鍵 | ボリューム `platform_dkim-keys` | 失うと DNS の登録をやり直す |
| 証明書 | ボリューム `platform_letsencrypt`、`/var/lib/naas/tailscale-cert/` | 失っても取り直せるが、発行の回数の上限に注意 |
| 設定 | `deploy/env/prod.env` | |

ボリュームの写しは、止めてから取るのが確実（`docker run --rm -v <ボリューム>:/v:ro -v $PWD:/out alpine tar czf /out/<名前>.tgz -C /v .`）。

## 4. 別のサービスを足す

同じサーバーに別のサービス（別の compose プロジェクト）を載せるときの手順。

### 4.1 入口（Traefik）

1. そのサービスの compose で、外部ネットワーク `edge`（`external: true`）につなぐ
2. 経路を書いたファイル（例 `myapp.yml`）を、外部ボリューム `edge-dynamic` に置く。NaaS の `traefik-config`（`deploy/traefik/install.sh`）と同じく、一時ファイル（拡張子 `.tmp`）に書いてから `mv` で置く
3. ルーターやミドルウェアの名前には、サービスの名前を前置する（例 `myapp-web`）。`naas-` と `tenant-` で始まる名前は NaaS が、`haas-` で始まる名前は HaaS が使う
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
| どの画面も開けない | `docker ps` で `platform-traefik-1` が healthy か（`make prod-up` が `edge` の作り直しで失敗して止まっていないか。2.1）。`make prod-logs` の Traefik のエラー。`sudo deploy/firewall.sh status` |
| 証明書のエラー | Traefik のログの `Unable to obtain ACME certificate`（Cloudflare のトークンの権限、DNS の A レコード）。管理者ポータルは次の行 |
| 管理者ポータルの証明書が `TRAEFIK DEFAULT CERT`（ブラウザーが「安全ではない」と出す） | 証明書のファイルか Traefik の設定（`naas-admin-tls.yml`）が無い。80/443 の入口は影響を受けず、8443 だけが Traefik の既定の証明書になる。`sudo deploy/tailscale-cert.sh status`、`journalctl -u naas-tailscale-cert.service`（`tailscale cert` が失敗していないか。HTTPS Certificates が有効か）。直したら `sudo deploy/tailscale-cert.sh renew`。Traefik のログの `Unable to parse certificate /certs/admin.crt` はファイルが無いか読めないとき |
| 管理者ポータルが 403 | Tailscale を経由していない（`ipAllowList`）。Tailscale からでも 403 なら、`ADMIN_ALLOW_CIDRS` に `198.18.18.1/32` があるか（1.1）。IPv6 で来ていないか（8443 は IPv4 だけで待つ。管理者ポータルの名前は MagicDNS で、Tailscale の IPv4 で開く） |
| テナントの NetBox のページの読み込みが終わらない | 静的ファイルの一部が返っていない。テナントの `compose.yaml`（`STATE_DIR` の下）に小さな `GRANIAN_BACKPRESSURE` が入っていないか（`docs/design.md` 6 章）。provisioner の `NETBOX_WEB_BACKPRESSURE` を外す。既存のテナントの compose は、次の reconfigure（プラグインの変更）か provision のときに今の設定で作り直される |
| ログインで「しばらく時間をおいてください」 | auth の回数の上限（`RATE_LIMIT_*`。IPv6 は /64 ごと）。Traefik の後ろなので `TRUSTED_PROXIES`（198.18.18.2/32、fd00:198:18:18::2/128）が効いているか。auth のログの `remote` が Traefik のアドレスになっていないか |
| IPv6 でだけつながらない・429 が多い | `docker network inspect edge -f '{{.EnableIPv6}}'` が true か、`docker port platform-traefik-1` に `[::]:443` があるか（2.1）。Traefik のアクセスログの `ClientHost` が `fd00:198:18:18::1` なら docker-proxy を通っていて、全員が同じ接続元に見えている |
| 構築が終わらない・失敗する | 管理者ポータルのジョブのログ：インスタンスの詳細（`/instances/<id>`）のジョブの履歴で「ログを見る」（順番待ちの画面 `/jobs` からも行ける）。段階の始まりと終わり、docker compose の出力、テナントのコンテナのログが時刻順に出て、動いている間は 2 秒おきに増える。エラーの行は「エラー」の印が付く。release や再試行で取り直したところには「ここから次の実行」の区切りが入る。見られるのは管理者だけ（利用者ポータルには出ない）。秘密の値は provisioner が送る前に `***` に伏せている。ジョブが終わってから 30 日（`JOB_LOG_RETENTION_DAYS`）で消える。1 回の実行は 5000 行までで、超えたぶんは捨てて「ログの上限に達した」の行が残る。それでも分からなければ、インスタンスの履歴と `last_error`。`docker logs naas-provisioner-1`。`docker ps -a --filter label=io.naas.tenant=<id>` |
| テナントの URL が 404 | `docker exec platform-traefik-1 ls /dynamic` に `tenant-<id>.yml` があるか |
| テナントの `/mcp` が 404 | MCP サーバーが無効（インスタンスの `mcp_enabled`）か、Traefik の設定に `tenant-<id>_mcp` のルーターが無い（`docker exec platform-traefik-1 cat /dynamic/tenant-<id>.yml`）。有効にした直後なら reconfigure が終わるのを待つ |
| テナントの `/mcp` が 401 | トークンが付いていない、または NetBox が受け付けないトークン（無効、期限切れ、Allowed IPs の外）。NetBox から見た接続元は利用者の端末ではなく、テナントの網の MCP サーバーのアドレスなので、Allowed IPs を利用者の端末のアドレスで絞ったトークンは使えない |
| テナントの `/mcp` が 502・503 | 502 は MCP サーバーのコンテナが無い・落ちている（`docker ps -a --filter label=io.naas.tenant=<id>`、`docker logs naas-t-<id>-mcp-1`）。503 は MCP サーバーが NetBox に届かない（NetBox が起動中か落ちている） |
| テナントの `/mcp` が 429 | Traefik の回数の上限（`naas-tenant-mcp-ratelimit`。`deploy/traefik/naas.prod.yml`） |
| メールが届かない | 管理者ポータルの「メール」（notifier の送信履歴）。`docker logs platform-mailserver-1` の `status=deferred` / `bounced`（`docs/mail.md` 9 章） |
| 容量の上限で承認できない | `MAX_TOTAL_INSTANCES`（prod.env）。`docker stats` でメモリを見て決める（MCP サーバーを動かすテナントは約 0.1 GiB 多い） |
| メモリ不足で落ちる | `docker inspect -f '{{.State.OOMKilled}}' <コンテナ>`。各サービスの `mem_limit` |
| `make prod-up`（`make dev-up`）が check-shared で止まる（「services/haas-… が services/… と違います」） | NaaS と HaaS のモジュールに写して置いている部品（構築ジョブのログ。対象はルートの `Makefile` の `SHARED_*`）の片方だけが直っている。何も起動する前に止まるので、動いているものは変わっていない。`diff services/tenant/<パス> services/haas-tenant/<パス>`（provisioner なら `services/provisioner/` と `services/haas-provisioner/`）で違いを見て、直したほうの中身をもう片方に写す。import のモジュールのパス（`services/tenant/` と `services/haas-tenant/` など）だけは違ってよい（読み替えて比べている）。写したら各サービスで `go test ./...` を通してから、`make check-shared` で確かめてやり直す。本番のサーバーの上では直さない（手元で直して git に入れてから `git pull`） |
| HaaS で起きたこと | 7.5 |

ログはすべて `docker logs <コンテナ>`（json-file、10MB × 5 で回る）。

## 7. HaaS（Headscale as a Service）

利用者が申請し、管理者が承認すると、その利用者専用の Headscale（Tailscale の制御サーバー）が `https://<headscale_id>.haas.iikanzi.com` で使えるようになる。
設計の正本は `docs/haas-design.md`。NaaS と同じ compose プロジェクト `naas` に HaaS のサービスを足し、入口（Traefik）、メール（mailserver、notifier）、ID 基盤（auth）、MySQL、管理者ポータルを共有する。

### 7.1 構成と名前

| もの | 名前・値 |
|---|---|
| サービス | `haas-tenant`（申請と状態。DB `haas_tenant`）、`haas-provisioner`（テナントの Headscale を docker compose で作る。docker.sock を持つ）、`haas-control`（ポータルからの操作を Headscale の REST API に中継する）、`haas-user-portal`（利用者の画面） |
| 利用者ポータル | `https://haas.iikanzi.com`（`HAAS_USER_PORTAL_URL`） |
| テナント | compose プロジェクト `haas-t-<id>`、ラベル `io.haas.tenant=<id>`、コンテナ `haas-t-<id>-headscale-1`、Traefik の設定 `/dynamic/haas-tenant-<id>.yml` |
| 管理者ポータル | NaaS と同じ URL の `/haas/` の下。管理者のグループは `naas-admin` を共用する |
| 網 `haas-tenant-edge` | 198.18.20.0/24、ブリッジ名 `haas-tedge`。Traefik は .2、haas-control は .3、テナントは .128 以降（`platform/compose.yaml`） |
| テナントごとの網 | 198.18.32.0/20 から /28 ずつ割り当てる（haas-provisioner の `TENANT_SUBNET_POOL`） |
| ボリューム | `naas_haas-provisioner-state`（テナントの記録）、`haas-t-<id>_*`（テナントのデータ） |
| Traefik の経路 | `deploy/traefik/haas.prod.yml`（traefik-config が `/dynamic/haas.yml` として置く。中身は、利用者ポータル、`haas.iikanzi.com` と `*.haas.iikanzi.com` の証明書、テナント用のミドルウェア `haas-tenant-headers`） |
| メール | notifier のテンプレート `haas_*`。差出人は `HAAS_MAIL_FROM`（`Headscale as a Service <haas-admin@iikanzi.com>`）。本文の URL に許すホストは `HAAS_ALLOWED_URL_HOSTS`（HaaS のポータル、テナント、管理者ポータル）だけで、NaaS の `ALLOWED_URL_HOSTS` とは別に持つ |
| トークン | ポータル → haas-tenant は `haas_user_portal_api_token` / `haas_admin_portal_api_token`、ポータル → haas-control は `haas_portal_control_user_token` / `haas_portal_control_admin_token`（別の値）、haas-control → haas-tenant は `haas_control_api_token`。haas-control は Headscale と同じ網にあるので、haas-tenant の利用者向け・管理向けの経路で使うトークンは持たせない |

ファイアウォールの規則（`deploy/firewall.sh`）：

- HaaS のテナントの網（198.18.32.0/20、198.18.20.0/24）から、外向きの 25/tcp、ホスト自身（80/443 を除く）、プライベートアドレス、100.64.0.0/10、169.254.0.0/16 への通信を落とす（NaaS のテナントと同じ）
- `haas-tedge` の中でテナントから始めてよいのは Traefik（.2）の 80/443（tcp）への接続だけ。テナントどうし、テナントから haas-control への接続、Traefik のほかのポート（8443 など）への接続は落とす。NaaS の `naas-tedge` も同じ
- haas-control（.3）が始める通信は、`haas-tedge` の中（テナントの Headscale）へのものだけを通す。haas-control の既定経路はこの網になるが、外へは出さない
- Headscale は起動のときに Tailscale の DERP の一覧（`controlplane.tailscale.com`）を取りに行き、OIDC を使う設定なら発行元にもつなぐ。外向きの 443 は通る

Traefik と Headscale の接続：Tailscale のクライアントは `POST /ts2021` に `Upgrade: tailscale-control-protocol` を付けて接続を切り替え、そのまま長くつなぐ。
テナントの経路には応答のヘッダーを足すミドルウェアと回数の上限（`haas-tenant-ratelimit`。数えるのは切り替えまでの HTTP の要求だけ）だけを付け、エントリーポイントのタイムアウトも変えていない。
Traefik v3.7.20 で、`haas-tenant-headers` と同じミドルウェアを付けた経路に `POST` の Upgrade を送ると 101 が返り、切り替えたあとの接続を 200 秒何も流さずに置いても切れないことを確かめた（`readTimeout` 60 秒と `idleTimeout` 180 秒の既定のまま。相手は Upgrade に応じる試験用のサーバーで、本物の Headscale と Tailscale のクライアントではまだ試していない）。

### 7.2 初めて入れる（動いている NaaS の本番に足す）

影響：

- Traefik が作り直される（`haas-tenant-edge` につなぐため）。80/443/8443 が数秒つながらない
- mysql が作り直される（秘密 `db_haas_tenant_password` が増えるため）。数秒〜数十秒、NaaS の DB が使えない。上げる前に 3 章の方法で `mysqldump` を取っておく
- auth（秘密 `oidc_haas_user_portal_secret` が増える）、notifier（`HAAS_MAIL_FROM` と URL のホストが増える）、admin-portal（HaaS の設定が増える）も作り直される。ログインと管理者ポータルが数秒〜数十秒使えない。送信の依頼は notifier の DB に残り、起動後に送られる
- テナントの NetBox は止まらない（Traefik が止まっている間だけ外から届かない）。この作業は、構築や削除のジョブが動いていない時間に行う

手順（`sudo` は 4 だけ）：

1. DNS：Cloudflare に `haas.iikanzi.com` と `*.haas.iikanzi.com` の A と AAAA を足す（1.5 の表。どれも「DNS only」。プロキシを通すと Tailscale のクライアントの接続が通らない）。
   CAA を置く場合は `haas.iikanzi.com` に `0 issue "letsencrypt.org"` と `0 issuewild "letsencrypt.org"`（ワイルドカードの証明書を取るので両方）
2. 取得：`cd <置き場所> && git pull`
3. 設定：`diff deploy/env/prod.env.example deploy/env/prod.env` で増えた HaaS の項目を `prod.env` に足す。
   `HAAS_BASE_DOMAIN`、`HAAS_USER_PORTAL_URL`、`HAAS_ALLOWED_URL_HOSTS` は必須。足りないと、`make prod-up` は何も変える前（Traefik や mysql を作り直す前）に止まる。
   `HAAS_MAIL_FROM` は省ける（省くと notifier の既定の `Headscale as a Service <haas-admin@iikanzi.com>` になる）。書くなら `MAIL_FROM` と同じ `@iikanzi.com` のアドレスにする（DKIM の署名ドメイン。違うと notifier が起動時に注意をログに出す）。
   `HAAS_MAX_INSTANCES_PER_USER`、`HAAS_MAX_TOTAL_INSTANCES`、`HAAS_INSTANCE_TTL_DAYS`、`HAAS_EXTEND_DAYS`、`HAAS_EXTEND_WINDOW_DAYS`、`HAAS_JOB_LOG_RETENTION_DAYS` は省けば既定値（3、50、60、30、10、30）
4. ファイアウォールを入れ直す：`sudo deploy/firewall.sh install`、続けて `sudo deploy/firewall.sh status` で `NAAS-FW` に `haas-tedge`、`198.18.32.0/20`、`198.18.20.3` の行があることを確かめる。
   入れ直さないと、次の `make prod-up` は止まる
5. 起動：`make prod-up`。これは HaaS の秘密を `secrets/` に足し（既存のファイルは作り直さない）、Headscale のイメージを取り、`platform` → MySQL（DB `haas_tenant` とユーザーを足す）→ `naas` の順に起動する
6. 確かめる：
   - `docker compose -p naas --env-file deploy/env/prod.env -f compose.yaml -f compose.prod.yaml ps` で `haas-tenant`、`haas-provisioner`、`haas-control`、`haas-user-portal` が healthy
   - `docker exec platform-traefik-1 ls /dynamic` に `haas.yml` がある。Traefik のログに `Unable to obtain ACME certificate` が出ていない（`haas.iikanzi.com` と `*.haas.iikanzi.com` の証明書を取る。1〜2 分かかる）
   - `https://haas.iikanzi.com` を開くとログインに進み、ID 基盤の画面のログイン先が「Headscale as a Service」になっている
   - 利用者として申請し、管理者ポータルの HaaS の画面で承認すると、構築が終わって `haas_instance_ready` のメールが届く。`curl -s -o /dev/null -w '%{http_code}\n' https://<id>.haas.iikanzi.com/health` が 200
   - 端末で `tailscale up --login-server https://<id>.haas.iikanzi.com --authkey <ポータルで作った認証キー>` を実行し、ポータルの「端末」に出る。サーバー自身は端末として使わない（サーバーの Tailscale は管理者ポータルに使っていて、1 台が同時に入れる tailnet は 1 つだけ）

戻し方：先に HaaS のテナントを管理者ポータルからすべて削除する（削除しないと `haas-t-<id>` のコンテナが残り、記録と食い違う）。
そのあと `git checkout <前のコミット>` → `docker compose -p naas --env-file deploy/env/prod.env -f compose.yaml -f compose.prod.yaml up -d --remove-orphans --wait`（HaaS のサービスを消す）→ `make prod-up`。
DB `haas_tenant`、`secrets/` の HaaS の秘密、ボリューム `naas_haas-provisioner-state`、網 `haas-tenant-edge` は残る（残っていても NaaS に影響しない）。

### 7.3 Headscale のイメージ

- イメージ名は `services/haas-provisioner/internal/stack/headscale-image.txt` の 1 行（`ghcr.io/juanfont/headscale:<版>@sha256:<digest>`）。haas-provisioner と Makefile が読むのはこのファイルだけ
- `make dev-up` と `make prod-up` は、手元に無ければ先に取る（`make headscale-image`）。イメージ名のファイルが無いと、そこで止まる
- 版の更新は 1.0 では扱わない。Headscale はマイナー版の飛び越しと格下げを拒むので、ファイルを書き換えても、動いているテナントは、構築したときのイメージ（`headscale_image`）のまま動き続ける（`docs/haas-design.md` 3.4）

### 7.4 容量

- 待機中の Headscale は 1 テナントあたり約 15〜20MiB。上限は haas-provisioner の `HEADSCALE_MEM_LIMIT`（128m）、`HEADSCALE_CPUS`（0.5）、`HEADSCALE_PIDS_LIMIT`（128）
- 全体の上限は `HAAS_MAX_TOTAL_INSTANCES`（既定 50）。NaaS の `MAX_TOTAL_INSTANCES` とは別に数える。メモリは NaaS のテナントと同じホストで分け合うので、`docker stats` を見て両方の上限を決める

### 7.5 障害の見方

| 症状 | 見るところ |
|---|---|
| `haas.iikanzi.com` が開けない・証明書のエラー | DNS の A と AAAA（7.2 の 1）。Traefik のログの `Unable to obtain ACME certificate`。`docker exec platform-traefik-1 cat /dynamic/haas.yml` でファイルが読めるか（traefik-config のログ：`docker logs naas-traefik-config-1`） |
| ログインで「ログイン先が見つからない」・redirect_uri のエラー | `deploy/auth/clients.prod.yaml` の `haas-user-portal` と、auth に秘密 `oidc_haas_user_portal_secret` が渡っているか。clients のファイルを直したら auth を作り直す |
| 構築が終わらない・失敗する | 管理者ポータルのジョブのログ：HaaS のインスタンスの詳細（`/haas/instances/<id>`）のジョブの履歴で「ログを見る」（順番待ちの画面 `/haas/jobs` からも行ける）。見方は NaaS と同じ（6 章の同じ行）。見られるのは管理者だけ。ジョブが終わってから 30 日（`HAAS_JOB_LOG_RETENTION_DAYS`）で消える。それでも分からなければ、インスタンスの履歴と `last_error`。`docker logs naas-haas-provisioner-1`。`docker ps -a --filter label=io.haas.tenant=<id>` と `docker logs haas-t-<id>-headscale-1` |
| Headscale が起動しない | Headscale は起動のときに DERP の一覧（`controlplane.tailscale.com`）が取れないと止まる。外向きの 443 が通っているか。OIDC の設定を変えた直後なら、発行元に届かないと起動に失敗し、設定は前の値に戻る（インスタンスの履歴） |
| テナントの URL が 404 | `docker exec platform-traefik-1 ls /dynamic` に `haas-tenant-<id>.yml` があるか |
| `tailscale up` がつながらない | `curl -s -o /dev/null -w '%{http_code}\n' https://<id>.haas.iikanzi.com/health` が 200 か。Cloudflare のプロキシが「DNS only」になっているか（プロキシを通すと接続の切り替えが通らない）。Traefik のアクセスログ（パスは残さない）で、ルーター `haas-tenant-<id>@file` の要求に 101 が出ているか |
| ポータルのユーザー・端末などのタブが 502（`upstream_unavailable`） | haas-control から Headscale に届かない。`docker inspect naas-haas-control-1` で `haas-tenant-edge` の 198.18.20.3 につながっているか。`sudo deploy/firewall.sh status` の `-s 198.18.20.3 -o haas-tedge` の行が当たっているか（入れ直し忘れ。7.2 の 4）。Headscale のコンテナが動いているか |
| ポータルのタブが 409（`not_running`） | インスタンスが `running` でない（構築中・設定の反映中）。反映が終わるのを待つ |
| 429 が多い | Traefik の回数の上限（利用者ポータルは `haas-ratelimit`、テナントは `haas-tenant-ratelimit`。`deploy/traefik/haas.prod.yml`） |
| HaaS のメールが届かない・送られない | 管理者ポータルの「メール」。haas-tenant のログに notifier の 422 があれば、URL のホストが `HAAS_ALLOWED_URL_HOSTS` に無い。差出人は `HAAS_MAIL_FROM`（@iikanzi.com であること） |
| `make prod-up` が「ファイアウォールが deploy/firewall.sh と違う」「naas-firewall.service が動いていません」で止まる | `sudo deploy/firewall.sh install` で入れ直す（7.2 の 4）。動かない理由は `systemctl status naas-firewall.service` と `journalctl -u naas-firewall.service` で見る |
| `make prod-up` が「設定が足りません」で止まる | 直前に出る `required variable ... is missing a value` の変数を `prod.env` に足す（`diff deploy/env/prod.env.example deploy/env/prod.env`）。このときはまだ何も変わっていない |
| ポータルに「接続を直す」が出る（haas-control の 502 `operator_key_rejected`） | Headscale が運営用の API キーを受け付けない。利用者が自分の API キーで Headscale を直接呼び、運営用のキーを失効させたか消したときに起きる（防げない）。利用者か管理者が「接続を直す」を押すと、haas-tenant が設定を変えない作り直し（reconfigure）を積み、haas-provisioner が運営用のキーを作り直すと、ポータルから操作できる状態に戻る。データ（ユーザー、端末、設定）は消えない。続けて起きるなら、利用者に運営用のキーを消さないよう伝える |
| `secrets/haas_data_key` を失った・変えてしまった | haas-tenant が DB に保存した運営用の API キーと、利用者が設定した OIDC のクライアントシークレットを読めなくなる。バックアップ（3 章）から戻す。戻せないときは、運営用のキーはインスタンスごとに「接続を直す」で作り直し、OIDC のシークレットは利用者に入れ直してもらう。`haas_data_key` を作り直さない（`deploy/gen-secrets.sh` は既存のファイルを上書きしない） |

## 8. OpenTelemetry（New Relic へ送る）

NaaS と HaaS の Go のサービス 10 個のトレース、メトリクス、ログ（WARN 以上）と、Traefik とホストのメトリクスを、New Relic（US リージョン）へ送る。
設計の基準は `docs/otel-design.md`。既定では無効で、`prod.env` の `OTEL_ENABLED=true` と、ライセンスキーのファイル（8.1）がそろったときだけ動く。

| もの | 名前・値 |
|---|---|
| Collector | compose のサービス `otel-collector`（プロジェクト `naas`、プロファイル `otel`）。コンテナ `naas-otel-collector-1`。イメージ `otel/opentelemetry-collector-contrib`（版と digest は `compose.yaml`） |
| 設定 | `deploy/otel/config.yaml`（受け口、間引き、属性の削除、ホストのメトリクス）に、本番は `deploy/otel/exporters.prod.yaml`（New Relic）、開発は `deploy/otel/exporters.dev.yaml`（標準出力とファイル）を重ねる |
| 送り先 | `https://otlp.nr-data.net`（OTLP/HTTP、gzip、ヘッダー `api-key`） |
| ライセンスキー | `secrets/newrelic_license_key`（運営者が置く。`deploy/gen-secrets.sh` は作らない）。コンテナには `/run/secrets/newrelic_license_key` として渡り、Collector が設定の `${file:...}` で読む |
| 網 | 受信は `internal`（Go のサービス）と `edge`（Traefik）の 4318 番。ホストのポートは公開しない。外へ出るのは `otel-egress`（198.18.21.0/24 と fd00:198:18:21::/64）だけで、ほかのサービスはつながない。Collector の IPv4 と IPv6 の既定経路はどちらも `otel-egress`（`edge` も IPv6 を持つので、`otel-egress` に IPv6 が無いと、送り先に AAAA があるとき IPv6 の通信が `edge` から出てしまう） |
| Traefik | `platform/compose.otel.yaml` を重ねたときだけ、60 秒ごとに送る。Collector で残すのは、入口ごとの要求数（状態コードは 2xx〜5xx の組。`0xx` は応答を返す前に切れた接続）、入口ごとの処理時間、開いている接続の数、設定の再読み込み、証明書の期限だけ（ヘルスチェック用の入口 `ping` は除く） |
| ホスト | `/proc` のうち使うファイルだけを読み取り専用で Collector に見せる。CPU（user、system、idle、wait、steal）、メモリ（used、free、cached、buffered）、ロードアベレージ、`/` の使用量、実機のディスクの入出力と回数と使用時間、実機のネットワークの入出力とエラー。docker.sock は渡さない |
| 設定の反映 | `deploy/otel/*.yaml` はバインドマウントで、Collector は起動のときにだけ読む。Makefile が設定の cksum を Collector のラベル（`io.naas.otel-config`）に入れるので、設定が変わると `make prod-up` / `make dev-up` で Collector だけが作り直される（変わらなければ作り直さない） |
| 設定の項目 | `prod.env` の `OTEL_ENABLED`（既定 false）、`OTEL_TRACE_SAMPLE_PERCENT`（エラー・500ms より遅い・構築ジョブのどれでもないトレースを残す割合。既定 5） |

- Collector が止まっていても、サービスの動作には影響しない（送信は非同期）
- ファイアウォール（`deploy/firewall.sh`）は変えていない。`otel-egress` は 198.18.0.0/15 の中なので、いまの規則でテナントからは届かない。有効にするときに `firewall.sh` の入れ直しは要らない
- `/` の使用量は Collector のコンテナの中の `/hostfs` の statfs で取る。値は Docker のデータ（`/var/lib/docker`）を置いたファイルシステムのもの。
  本番は `/` と `/var/lib/docker` が同じファイルシステムなので（確かめた）、`/` の値になる。あとで `/var/lib/docker` を別のディスクに移したときは、そのディスクの値に変わる
- Collector の既定経路を `otel-egress` にする設定（compose の `gw_priority`）には、Docker Engine 28 以上と Compose 2.33.1 以上が要る（本番は Engine 29.10.1、Compose 5.8.1 で満たしている）

### 8.1 ライセンスキーを置く

New Relic の「API keys」で、US リージョンのアカウントの `INGEST - LICENSE` のキーを作る（またはアカウントの既存のライセンスキーを使う）。
サーバーで、値を画面と履歴に残さずに置く（`read -s` は入力を表示せず、値はシェルの履歴に入らない）。
`read -rs -p` は bash の書き方（本番サーバーのシェルは bash。sh や dash では `-p` と `-s` が使えない）：

```sh
cd <置き場所>
( umask 077; read -rs -p 'license key: ' k; printf '%s' "$k" > secrets/newrelic_license_key ); echo
chmod 644 secrets/newrelic_license_key   # Collector（コンテナの中の uid 10001）が読めるように。保護は secrets/ の 0700 で行う
wc -c < secrets/newrelic_license_key     # 40（New Relic のライセンスキーは 40 文字。値は表示しない）
```

- `printf '%s'` で書くので、末尾に改行は付かない。改行が入っていると、Collector はキーをヘッダーの値として送れず、送信がすべて失敗する（`invalid header field value for "Api-Key"`）。`wc -c` が 41 なら改行が入っている。`make prod-up` は、改行が入っているとき何も変えずに止まる
- `cat` などで中身を表示しない。チャットやシェルの履歴にキーを残さない
- `make prod-up` は、`OTEL_ENABLED=true` なのにこのファイルが無いか空のとき、またはほかの利用者が読めない（0644 でない）ときに、何も変えずに止まる
- キーを替えるときは、同じ手順でファイルを書き換えてから `docker restart naas-otel-collector-1`（Collector はキーを起動のときに読む）

### 8.2 有効にする

影響：`make prod-up` で、Traefik（環境変数が増える）と Go のサービス 10 個（`OTEL_EXPORTER_OTLP_ENDPOINT` が変わる）が作り直される。80/443/8443 とログイン、管理者ポータルが数秒〜数十秒つながらない。テナントは止まらない。
provisioner と haas-provisioner も作り直されるので、構築中のジョブは中断される。構築中のジョブが無いとき（管理者ポータルの NaaS と HaaS のジョブの一覧で、実行中のものが無いこと）に行う。

1. 8.1 でキーを置く
2. `prod.env` に `OTEL_ENABLED=true` を書く（`diff deploy/env/prod.env.example deploy/env/prod.env` で項目を確かめる）
3. `make prod-up`（`otel-collector` も起動し、healthy になるまで待つ）
4. 確かめる：
   - `docker ps --filter name=naas-otel-collector-1` が healthy
   - `docker logs --since 10m naas-otel-collector-1 2>&1 | grep -E '"level":"(warn|error)"'` に何も出ない。`401` や `403` が出たらキーが違う（8.1 で置き直す）
   - Collector の既定経路が IPv4、IPv6 とも `otel-egress`（198.18.21.1 と fd00:198:18:21::1）で、どちらでも外へ出られる：
     `docker run --rm --network container:naas-otel-collector-1 alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf sh -c 'ip route | grep default; ip -6 route | grep default; nc -z -w 5 1.1.1.1 443 && echo v4 ok; nc -z -w 5 2606:4700:4700::1111 443 && echo v6 ok'`。
     IPv6 で出られなくても、送信は IPv4 に切り替わって届く（開発環境の Docker Desktop は IPv6 で外へ出られないので、ここでしか確かめられない）
   - 数分後、New Relic の NRQL で、ホスト（`host.name` が `naas-prod`）、Traefik（`service.name` が `traefik`）、Collector 自身（`otel-collector`）、
     Go のサービス（`naas-auth` など。サービス側の計装が入った版から）が出る：
     `FROM Metric SELECT count(*) WHERE deployment.environment.name = 'prod' FACET service.name, host.name SINCE 30 minutes ago`

Traefik は platform（naas より先）で起動するので、Collector が起動するまでの 1 回目の送信は失敗し、Traefik のログに出る。次の送信（60 秒後）からは届く。

### 8.3 送っている量を見る

New Relic の無料枠は月 100GB。目安は月 10GB 以下（設計の 1 章）。

- New Relic の画面：「Administration」→「Data management」→「Data ingestion」（日ごと、種類ごとの GB）
- NRQL（日ごと、種類ごと）：`FROM NrConsumption SELECT sum(GigabytesIngested) WHERE productLine = 'DataPlatform' SINCE 30 days ago FACET usageMetric TIMESERIES 1 day`
- NRQL（今月の合計。1 時間ごとに計算され、出るまで 3 時間ほどかかる）：`FROM NrMTDConsumption SELECT latest(GigabytesIngested) WHERE productLine = 'DataPlatform'`
- Collector が送った件数と失敗の数（Collector 自身のメトリクス。これだけを送っている）：
  `FROM Metric SELECT sum(otelcol_exporter_sent_spans), sum(otelcol_exporter_sent_metric_points), sum(otelcol_exporter_sent_log_records) WHERE service.name = 'otel-collector' SINCE 1 day ago TIMESERIES 1 hour`。
  失敗は `otelcol_exporter_send_failed_*`（送れなかった）と `otelcol_exporter_enqueue_failed_*`（待ち行列があふれて捨てた）
- サーバーの上では `docker logs --since 1h naas-otel-collector-1 2>&1 | grep -c '"level":"error"'`（送信の失敗が続いていないか）

量が多すぎるときは、`OTEL_TRACE_SAMPLE_PERCENT` を下げる（トレース）、`deploy/otel/config.yaml` の `filter/metrics` で要らないメトリクスを落とす（メトリクス）。
どちらも `make prod-up` で反映する。`deploy/otel/*.yaml` を変えたときは、Makefile が設定の cksum をラベルにして渡すので、Collector だけが作り直される。
`OTEL_TRACE_SAMPLE_PERCENT` は Collector の環境変数なので、変えたときも Collector だけが作り直される。Go のサービスは作り直されない。

- make を通さずに設定を読み直させるときは `docker restart naas-otel-collector-1`（バインドマウントは起動のたびにつなぎ直されるので、`git pull` でファイルが置き換わっていても新しい中身を読む）
- `docker compose ... up -d` だけでは、設定のファイルが変わっても Collector は作り直されない（ラベルの値が変わらないため）

New Relic の画面では、ダッシュボード「NaaS / HaaS 本番」で見る。ページは 6 つある。

| ページ | 見るもの |
|---|---|
| 全体 | 動いているインスタンスの数、順番待ちのジョブ、リクエスト数、5xx、応答時間、サービス間の呼び出し |
| 構築ジョブ | ジョブの件数と所要時間、段階ごとの所要時間、失敗したジョブ、エラーになった span |
| ボトルネック | 遅い要求とジョブ、合計の時間が多い span、DB の問い合わせ（時間と行数）、1 トレースあたりの問い合わせの数、外への呼び出し、待ち、500ms を超えた span |
| Traefik | 入口ごとのリクエスト数と応答時間、5xx、設定の読み込み、証明書の残り日数 |
| ホスト | CPU、メモリ、ディスク、ネットワーク、サービスごとの goroutine とメモリ |
| 取り込み量 | 今月の取り込み量、30 日換算、種類別、サービスごとの点と系列の数 |

定義は `deploy/otel/newrelic/dashboard.json` にある（`accountIds` は 0 にしてある）。作り直すときは、0 を自分のアカウント ID に置き換えて、New Relic の「Import dashboard」に貼る。

### 8.4 量の見積もり（開発環境で測る）

設計の 8 章の方法。開発環境の Collector は New Relic の代わりにボリューム `naas-dev_otel-output` のファイル（OTLP の JSON）へ書く。`deploy/otel/measure.sh` がその増え方を測る。

```sh
make dev-up OTEL_ENABLED=true                 # 開発環境を Collector 付きで起動する（キーは要らない）
deploy/otel/measure.sh idle 10                # 1. 何もしない 10 分間（ほぼメトリクス）。30 日に伸ばした量も出る
deploy/otel/measure.sh during make e2e        # 2. E2E を 1 回流す間（トレースとログ）
deploy/otel/measure.sh estimate <1 の 10 分のバイト> <2 のバイト> <1 日に E2E と同じくらいの利用が何回あるか>
```

- 2 にはその間のメトリクス（何もしなくても出るもの）も入る。1 の量（10 分あたり）を時間で割り戻して差し引く
- JSON のバイト数は New Relic の取り込み量そのものではない（New Relic は属性を 1 件ずつに持たせて数える）。件数（span、データポイント、ログ）も出るので、有効にしたあと 8.3 の実際の値と比べて補正する

結果（2026-12-01、開発環境。Go のサービス 10 個は修正後のコードで組み直したもの、ホスト、Traefik、Collector 自身。`OTEL_TRACE_SAMPLE_PERCENT=5`）。
測っている間、どのサービスも Collector も Traefik も、送信の失敗の警告を出していない。メトリクスの送信の回数は、どのサービスも測った時間（分）と合っている（何もしない 15 分で各 15 回）。

| 測ったもの | バイト | 件数 |
|---|---|---|
| 1. 何もしない 15 分（10 分あたりに直した値） | 552,690（メトリクスだけ。トレースとログは 0） | データポイント 1,636、系列 163 |
| 2. E2E 1 回目（26 件すべて成功。測った時間 9 分 33 秒） | 1,215,024（トレース 319,159、メトリクス 889,476、ログ 6,389） | span 481（トレース 104 本）、データポイント 2,115、ログ 6 |
| 2. E2E 2 回目（26 件すべて成功。測った時間 9 分 20 秒） | 1,232,151（トレース 319,707、メトリクス 904,247、ログ 8,197） | span 493（トレース 99 本）、データポイント 2,144、ログ 8 |
| 2 から、その時間ぶんの 1 を引いた利用のぶん（2 回の平均） | 約 702,000 | |

月の見積もり（1 日の利用を E2E 20 回ぶんと置く）：何もしなくても出る量 2.39GB ＋ 利用のぶん 0.42GB ＝ **約 2.8GB / 月**（1 を引かずに足すと 3.1GB）。目安の 10GB 以下。

| 信号 | 月の量 | 中身 |
|---|---|---|
| メトリクス（何もしなくても出るもの） | 2.39GB | 系列 163。1 分ごとに送る |
| メトリクス（利用で増えるもの） | 0.23GB | 要求のあったルートと状態コードの組だけが増える（E2E 中は系列 455） |
| トレース | 0.19GB | 1 回の E2E で 99〜104 本残った（エラー、2 秒より遅い、構築ジョブ、残りの 5%。測ったときは遅いとみなすしきい値が 2 秒で、DB の問い合わせの span も無かった。いまの見込みは設計の 8 章） |
| ログ（WARN 以上） | 0.01GB 未満 | 1 回の E2E で 6〜8 件 |

サービスごとの内訳：

- 何もしない 10 分のメトリクス：ホスト 16%（系列 28）、tenant と haas-tenant 各 10.5%（系列 各 21。インスタンスとジョブの状態ごとの数）、Traefik 9%（系列 14）、haas-control と notifier 各 7%、ほかの Go のサービス 6 個 各 6%（系列 各 9。ほぼ Go ランタイム）、Collector 自身 4%（系列 6）
- E2E 1 回のトレース：haas-provisioner 26%、haas-user-portal 14〜15%、haas-tenant 12%、naas-auth 11%、naas-provisioner 10%、ほかは各 8% 以下
- E2E 中に残ったトレースのうち、約 4 分の 3 は「残りの 5%」で残ったもの。残りは構築ジョブ（2 回とも 18 本）と、状態コード 500 以上を含むもの（9〜10 本。多くは Headscale の ACL の取得。Headscale はポリシーが無いときも 500 を返す）

前に測った値（2026-12-01。Collector の受け口の keep-alive、Traefik とホストのメトリクス、Go のサービスの修正の前）との比較：

| | 前 | いま |
|---|---|---|
| 何もしない 10 分 | 862,535 バイト（系列 266） | 552,690 バイト（系列 163） |
| E2E 1 回 | 2,275,858 バイト（span 752、トレース 132 本。E2E は約 15 分） | 約 1,224,000 バイト（span 約 490、トレース約 100 本。E2E は約 9 分） |
| 月の見積もり | 約 4.3GB | 約 2.8GB |

- 前の測定では、Go のサービスのメトリクスの送信の約 1 割が `EOF` で失敗していた（受け口の `keepalive.idle_timeout` を 5 分にして直した）
- E2E にかかった時間は前の約 15 分から約 9 分に縮んだ（理由は確かめていない）。E2E の間のメトリクスは時間に比例して増えるので、2 の値はその分だけ前より小さく出ている。利用のぶんは 1 の量を時間で割り戻して差し引いているので、この違いの影響は小さい

### 8.5 止める

- ふだんの止め方：`prod.env` を `OTEL_ENABLED=false` にして `make prod-up`。Go のサービスは送り先が空になって何も送らなくなり、Traefik は送るのをやめ、`otel-collector` のコンテナは消える。
  8.2 と同じく、Traefik と Go のサービス 10 個が作り直されて数秒〜数十秒つながらず、構築中のジョブは中断される。構築中のジョブが無いとき（管理者ポータルのジョブの一覧で確かめる）に行う
- 急ぐとき（設定を変えずに、外への送信だけをすぐ止める）：`docker stop naas-otel-collector-1`。サービスはそのまま動く（送信の失敗は警告としてログに出る）。`OTEL_ENABLED=true` のままだと、次の `make prod-up` でまた起動する
- キーを使えなくする：New Relic の「API keys」でキーを無効にする。サーバーのファイルは、無効にしてから `rm secrets/newrelic_license_key`（`OTEL_ENABLED=true` のままだと `make prod-up` が止まる）

### 8.6 New Relic 側のアラート

Alert policy「NaaS / HaaS 本番」に、次の条件を作ってある。通知は、同じ名前の Workflow から New Relic のモバイルアプリへ送る（開いたときと閉じたとき）。サーバーでの作業は無い。

| 条件 | Critical | Warning |
|---|---|---|
| 取り込み量が多い（今月の GB） | 50 を超える | 10 を超える |
| サービスからデータが届かない | 送っているサービスが 10 分のあいだ 13 未満。全部止まったときは、信号が 15 分途切れたことで開く | |
| 5xx が出ている | 5 分に 5 件を超える | |
| 失敗の状態のインスタンスがある（NaaS、HaaS で 1 つずつ） | 1 つ以上が 5 分続く | |
| ディスクの使用率が高い（`/`） | 85% を超えて 15 分 | 75% を超えて 15 分 |
| 証明書の期限が近い | 残り 14 日未満 | |
| 承認待ちの申請がある（NaaS、HaaS で 1 つずつ） | 承認待ちが 1 件以上。承認か却下をすると閉じる | |

- 取り込み量の条件は `FROM NrMTDConsumption SELECT latest(GigabytesIngested) WHERE productLine = 'DataPlatform'`。この値は 1 時間に 1 回しか更新されないので、集計の方法は「Event timer」にしてある。無料枠は月 100GB。
- サービスを足したり減らしたりしたら、「サービスからデータが届かない」のしきい値（13。site-portal を足して 12 から 13 にした）を直す。
- 通知を受けるには、New Relic のモバイルアプリに同じ利用者でログインし、端末の通知を許可しておく。通知先を足すときは、Workflow「NaaS / HaaS 本番」に足す。

### 8.7 障害の見方

| 症状 | 見るところ |
|---|---|
| `make prod-up` が「secrets/newrelic_license_key がありません」「Collector が読めません」で止まる | 8.1。このときはまだ何も変わっていない |
| `make prod-up` が「本番用の Collector の設定が通りません」で止まる | `deploy/otel/config.yaml` か `exporters.prod.yaml` の誤り。直前に出る validate のエラーを見て直す。このときはまだ何も変わっていない（Makefile は、サービスを作り直す前に、compose.yaml と同じイメージの `otelcol-contrib validate` で検査する。キーの値は出ない） |
| Collector を止めている間に、各サービスが警告を出す | 想定どおり。各サービスは「OpenTelemetry の送信に失敗しました」を 1 分に 1 回出す（サービスの動作には影響しない）。また、Docker の内部 DNS は `otel-collector` の名前を引けないと上流の DNS サーバーへ問い合わせる（名前は外に出るが、送るデータは無い）。長く止めるなら 8.5 のふだんの止め方で `OTEL_ENABLED=false` にする |
| `deploy/otel/*.yaml` を直したのに効かない | make を通さずに `docker compose ... up -d` で起動した（ラベルが変わらず作り直されない）。`docker restart naas-otel-collector-1` で読み直す（8.3） |
| `otel-collector` が healthy にならない・再起動を繰り返す | `docker logs naas-otel-collector-1`。設定の誤り（`deploy/otel/*.yaml` を直した直後）、キーのファイルが読めない（`permission denied`）。ヘルスチェックは Collector の health_check（コンテナの中の 127.0.0.1:13133）を `otelcol-contrib validate` で読む（`deploy/otel/healthcheck.yaml`） |
| ログに `401`、`403` | ライセンスキーが違う、またはリージョンが違う（US のアカウントのキーか）。8.1 で置き直して `docker restart naas-otel-collector-1` |
| ログに `413` や `payload too large` | 1 回の送信が大きすぎる。`deploy/otel/config.yaml` の `batch` の `send_batch_max_size` を下げる |
| ログに `sending queue is full`、`otelcol_exporter_enqueue_failed_*` が増える | New Relic に届かない状態が続いて待ち行列があふれ、新しく来たデータを捨てている。外向きの 443 が通るか（`otel-egress` の網）。届くようになれば自然に戻る |
| メモリ不足で落ちる | `docker inspect -f '{{.State.OOMKilled}}' naas-otel-collector-1`。`memory_limiter`（170MiB）と `mem_limit`（256m）。トレースが多いときは `tail_sampling` の `num_traces` を下げる |
| New Relic にホストが出ない | `docker logs naas-otel-collector-1` の `host_metrics` のエラー（`/hostfs/proc/...` が無いなど）。`compose.yaml` の otel-collector の volumes |
| Traefik のメトリクスが無い | `docker inspect platform-traefik-1 -f '{{range .Config.Env}}{{println .}}{{end}}' \| grep METRICS_OTLP` が出るか（`OTEL_ENABLED=true` の `make prod-up` で付く）。Traefik のログの OTLP の送信エラー |

## 9. 開発と試験

開発機（`make dev-up` の開発環境）で流す試験と、GitHub Actions で流れる試験。コマンドはどれもリポジトリの直下で実行する（`make help` に一覧）。

### 9.1 いつ何を流すか

| いつ | コマンド | 中身 | かかる時間（開発機での実測。2026-12） |
|---|---|---|---|
| ふだん（変更のたびに） | `make test` | Go の全モジュール（`services/*/go.mod`）の gofmt の検査・`go vet`（integration のタグ付きも）・`go test -race ./...`、`check-shared`・`check-telemetry`・`check-traefik`、e2e の型検査（`tsc --noEmit`）。モジュールどうしは並列。開発環境は要らない | 33 秒（テストのキャッシュが空のとき）。変えていなければキャッシュが効いて数秒 |
| ふだん（変更のたびに） | `make e2e-fast` | E2E のうち、NetBox の構築など長く待つものを除いたもの（32 件。8 並列）。Headscale を 1 つ構築する権限の試験は入る。開発環境が要る | 約 55 秒 |
| コミットの前 | `make e2e` | E2E を全部（43 件。タグ `@slow` の 11 件を含む）。先に `make netbox-image` | 約 10 分 |
| 構築まわりを変えたとき | `make e2e-slow` | E2E のうち、タグ `@slow` のもの（11 件。NetBox の構築、Tailscale の端末をつないで待つものなど。うち再試行の 2 件は `E2E_JOBLOG_RETRY=1` のときだけ流れる） | 約 9.5 分 |
| provisioner・haas-provisioner を変えたとき | `make -C services/provisioner test-integration`、`make -C services/haas-provisioner test-integration` | 実機の Docker で構築・変更・削除（手元だけ。CI では流さない） | 数分以上（実際に構築する。時間切れは 90 分、30 分） |
| tenant・haas-tenant などを変えたとき | `make -C services/<サービス> test-integration` | 使い捨ての MySQL などを立てる結合試験（tenant と haas-tenant は CI でも流れる） | 数十秒〜数分 |
| 作業が終わったら | `make dev-down` | 開発環境を止める（9.4） | |

- 1 つのモジュールだけを試すときは `make test-go-<モジュール>`（例 `make test-go-tenant`。出力をそのまま出す）。`make test` の出力は `.make/test/<名前>.log` に残り、画面には終わった順に 1 行ずつ（`ok` / `FAIL` と秒数）と、最後に落ちたものの出力が出る。同時に流す数は `TEST_JOBS`（既定は CPU の数）
- E2E は、開発環境が上がっていなければ「開発環境が上がっていません」で止まる。`UP=1` を付けると先に `make dev-up` する（数分かかる）。`STOP=1` を付けると、どこで終わっても（試験が落ちた、開発環境が上がっていなかった、`UP=1` の dev-up が落ちた、Ctrl-C）`make dev-down` で止める。終了コードは試験（か、落ちた段階）のもの。既定ではどちらもしない（続けて流すことが多いため）
  ```sh
  make e2e-fast                        # 開発環境が上がっていること
  make e2e UP=1 STOP=1                 # 起動 → 全部 → 停止
  make e2e-fast E2E_ARGS="tests/flow-a.spec.ts"   # playwright test に引数を足す
  ```
- `npm ci` と `npx playwright install chromium` は、`e2e/package-lock.json`（か `package.json`）が変わったときだけ流れる（印は `e2e/node_modules/.npm-ci.stamp` と `.playwright-chromium.stamp`。消せば流し直す）
- E2E は `e2e/screenshots/` の画像を撮り直す。画面を変えていないのに差分が出たら `git checkout -- e2e/screenshots/` で戻してよい

### 9.2 E2E の分け方

- 長く待つ試験には、Playwright のタグ `@slow` を付ける。目安は、NetBox を構築するもの（provisioner の順番待ちに並ぶ）と、Headscale を構築したうえで Tailscale の端末をつないで経路や再起動を待つものなど、1 件で数分かかるもの。Headscale を構築するだけで数十秒で終わるもの（例 haas-permissions の「稼働中のインスタンスに対して」。権限の確かめなので、ふだん流したい）は付けない（`test("…", { tag: "@slow" }, async (…) => …)`、まとめて付けるなら `test.describe("…", { tag: "@slow" }, …)`）。`make e2e-fast` は `--grep-invert @slow`、`make e2e-slow` は `--grep @slow` で選ぶ。長く待つ試験を足したら、必ずタグを付ける（付け忘れると速い組が遅くなる）
- 遅いのは NetBox の構築（1 件 3〜4 分）で、provisioner は構築を 1 件ずつ処理する（`MAX_RUNNING_JOBS=1`）。前は 4 つの試験がそれぞれ NetBox を構築し、互いの後ろで待っていた。いまは 2 回にしている：
  - `flow-b.spec.ts`：流れ B のインスタンスに、同じ ID の HaaS のインスタンスを並べて「NaaS と HaaS で同じ ID」の確かめもする（もとは haas-isolation.spec.ts）。NaaS の削除は 1 回で、流れ B の確かめと「HaaS は残る」の確かめの両方がそれを見る
  - `restart.spec.ts`：構築ジョブのログ（もとは job-log.spec.ts）と再起動を 1 つのインスタンスで確かめる。構築（ログを見る）→ 再起動 → 設定の変更（ログを見る）→ 削除（ログを見る）の順で、どの操作も前の操作が終わって稼働中に戻ってから始める
  - 1 つの試験の中でつながったので、前の段階で落ちると、あとの段階の確かめはその回は流れない（落ちたところを直して流し直す）
- 構築しない確かめは速い組に分けてある（例：承認待ちのインスタンスでは再起動できないこと）
- 同時に流す数（`E2E_WORKERS`）は、速い組 8、遅い組と全部 4 が既定（Makefile の `E2E_FAST_WORKERS`、`E2E_SLOW_WORKERS`）。速い組は 4 → 8 で 70 秒 → 51 秒（31 件のとき。それ以上増やしても縮まない。30 秒ほど待つ試験が 6 件ある。haas-permissions の構築する試験を戻した 32 件で 52〜53 秒）。遅い組は NetBox の構築の順番待ちで決まり、並べる数を増やしても縮まない（4 並列で 574 秒、10 並列で 556 秒。いちばん長い restart.spec.ts だけで 9 分かかる）

### 9.3 CI（GitHub Actions）

`.github/workflows/ci.yml`。main への push と pull request で流れる（ほかのブランチの push とタグでは流れない）。同じ pull request で新しく走ったら古い実行を取り消す（main の実行は取り消さない）。matrix の値は `run:` に直接埋めず、環境変数で渡す。秘密は使わず、権限は `contents: read` だけ。action はコミットの SHA で固定している（版は行末の注釈。上げるときは SHA ごと書き換える）。

| ジョブ | 中身 |
|---|---|
| `go (<モジュール>)` | `make test-go-<モジュール>`。モジュールは `services/*/go.mod` から自動で並べ、並列に流す。Go の版は各モジュールの `go.mod`、モジュールとビルドのキャッシュは `go.sum` ごと |
| `checks` | `make check-shared check-telemetry check-traefik` と `make test-tsc` |
| `integration (tenant / haas-tenant)` | `make -C services/<モジュール> test-integration`（使い捨ての MySQL 8.4） |

provisioner・haas-provisioner の結合試験と E2E は CI に入れていない（NetBox のイメージを組むのが重い）。手元で 9.1 のとおりに流す。

### 9.4 開発環境を止める・起動し直す

- `make dev-down` は、止めるだけでデータは消さない（ボリュームを消すのは `make dev-reset` だけ）。次の順で止める：
  1. `naas-dev` を down する（`OTEL_ENABLED=true` で起動した otel-collector も。プロファイル otel を常に付けて down する）。provisioner・haas-provisioner を先に止めるのは、残っている構築・削除のジョブ（`make e2e STOP=1` の直後など）が、このあと止めるテナントを起こし直さないようにするため
  2. 開発のテナント（`naas-t-*`、`haas-t-*`）を `docker stop` で止め（再起動中のものも）、止めたものを `.make/dev-stopped-tenants` に書く（止める前に書く）。見分け方は `make dev-reset` と同じで（`deploy/dev-tenants.sh`）、ラベル（`io.naas.tenant`、`io.haas.tenant`）が付いていて、かつ次のどちらかに当たるものだけ。provisioner の結合試験などほかの試験のテナントには触れない
     - 開発の provisioner・haas-provisioner の記録（ボリューム `naas-dev_provisioner-state`、`naas-dev_haas-provisioner-state`）にある ID
     - 網 `naas-tenant-edge`・`haas-tenant-edge` につながっている（網の名前で見る。網は platform-dev のものなので、1 の後もまだある）
  3. E2E が残した Tailscale のクライアントと中継（ラベル `io.naas.e2e`。途中で落ちた試験の残り）を止める
  4. `platform-dev` を down する
  - docker が応えない、一覧が取れない、止められないときは、その場で非 0 で終える（`make dev-reset` も同じで、そのときは続けてボリュームを消さない）
- `make dev-up` は、最後に `.make/dev-stopped-tenants` にあるテナントだけを起動し直す（postgres と redis が先）。`make dev-down` より前から止まっていたテナントは起動しない。記録は 1 行ずつ「ラベル ID」で読み、形の合わない行があれば、ほかの行は起動したうえで記録を残して非 0 で終える（直すか消してから `make dev-up` をやり直す）。記録にあっても、いまは開発のテナントとして見分けられないもの（provisioner が消したものなど）は起動せず、知らせるだけにする。テナントが全部止まると `make dev-down` で網 `naas-tenant-edge`・`haas-tenant-edge` も消え、`make dev-up` が作り直すので、止まっているテナントのコンテナは、同じ別名のまま新しい網につなぎ直す（起動しないテナントも。そのあと手で `docker start` できる）
- 各サービスの `test-integration` は、成功しても落ちても（コンテナの起動に失敗しても）自分の作ったコンテナ・網・ボリュームを消す。provisioner と haas-provisioner は、`go test` が時間切れで止まったときのために、終わったあと `integration-clean` も流す（`KEEP=1` のときは残す）
