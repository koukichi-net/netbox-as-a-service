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

- テナントの網（198.18.0.0/20、198.18.16.0/24）から、外向きの 25/tcp、ホスト自身、プライベートアドレス、100.64.0.0/10、169.254.0.0/16 への通信を落とす。naas-tenant-edge の中は Traefik（198.18.16.2）との通信だけを通す
- 8443/tcp は `tailscale0` から来たものだけを通す（IPv4 と IPv6。IPv6 の規則は、8443 を IPv6 で公開しないので備えとして入れている）
- 80/443 の IPv6 は、Docker が自分の規則（ip6tables の DNAT）で通す。`firewall.sh` は IPv6 の 80/443 に何もしない
- Docker を再起動すると入れ直す（ユニットが `docker.service` に連動する）。`firewall.sh` を直したら `install` し直す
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

- 値の正本は `prod.env` の `PUBLIC_IP` と `PUBLIC_IPV6`。`make print-web-dns` で上の表と同じものが出る
- AAAA は、入口が IPv6 で待つようになってから登録する（IPv4 だけで動いている本番を切り替えるときは 2.1 の手順のあと）
- 管理者ポータルの名前は公開 DNS に載せない
- `mail.naas.iikanzi.com` には A だけを置く（`docs/mail.md` 3 章）。個別のレコードがある名前にはワイルドカードが効かないので、`*.naas.iikanzi.com` の AAAA を置いても `mail.naas.iikanzi.com` に AAAA は付かない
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
| DKIM の鍵 | ボリューム `platform_dkim-keys` | 失うと DNS の登録をやり直す |
| 証明書 | ボリューム `platform_letsencrypt`、`/var/lib/naas/tailscale-cert/` | 失っても取り直せるが、発行の回数の上限に注意 |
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
| どの画面も開けない | `docker ps` で `platform-traefik-1` が healthy か（`make prod-up` が `edge` の作り直しで失敗して止まっていないか。2.1）。`make prod-logs` の Traefik のエラー。`sudo deploy/firewall.sh status` |
| 証明書のエラー | Traefik のログの `Unable to obtain ACME certificate`（Cloudflare のトークンの権限、DNS の A レコード）。管理者ポータルは次の行 |
| 管理者ポータルの証明書が `TRAEFIK DEFAULT CERT`（ブラウザーが「安全ではない」と出す） | 証明書のファイルか Traefik の設定（`naas-admin-tls.yml`）が無い。80/443 の入口は影響を受けず、8443 だけが Traefik の既定の証明書になる。`sudo deploy/tailscale-cert.sh status`、`journalctl -u naas-tailscale-cert.service`（`tailscale cert` が失敗していないか。HTTPS Certificates が有効か）。直したら `sudo deploy/tailscale-cert.sh renew`。Traefik のログの `Unable to parse certificate /certs/admin.crt` はファイルが無いか読めないとき |
| 管理者ポータルが 403 | Tailscale を経由していない（`ipAllowList`）。Tailscale からでも 403 なら、`ADMIN_ALLOW_CIDRS` に `198.18.18.1/32` があるか（1.1）。IPv6 で来ていないか（8443 は IPv4 だけで待つ。管理者ポータルの名前は MagicDNS で、Tailscale の IPv4 で開く） |
| テナントの NetBox のページの読み込みが終わらない | 静的ファイルの一部が返っていない。テナントの `compose.yaml`（`STATE_DIR` の下）に小さな `GRANIAN_BACKPRESSURE` が入っていないか（`docs/design.md` 6 章）。provisioner の `NETBOX_WEB_BACKPRESSURE` を外す。既存のテナントの compose は、次の reconfigure（プラグインの変更）か provision のときに今の設定で作り直される |
| ログインで「しばらく時間をおいてください」 | auth の回数の上限（`RATE_LIMIT_*`。IPv6 は /64 ごと）。Traefik の後ろなので `TRUSTED_PROXIES`（198.18.18.2/32、fd00:198:18:18::2/128）が効いているか。auth のログの `remote` が Traefik のアドレスになっていないか |
| IPv6 でだけつながらない・429 が多い | `docker network inspect edge -f '{{.EnableIPv6}}'` が true か、`docker port platform-traefik-1` に `[::]:443` があるか（2.1）。Traefik のアクセスログの `ClientHost` が `fd00:198:18:18::1` なら docker-proxy を通っていて、全員が同じ接続元に見えている |
| 構築が終わらない・失敗する | 管理者ポータルのインスタンスの履歴と `last_error`。`docker logs naas-provisioner-1`。`docker ps -a --filter label=io.naas.tenant=<id>` |
| テナントの URL が 404 | `docker exec platform-traefik-1 ls /dynamic` に `tenant-<id>.yml` があるか |
| テナントの `/mcp` が 404 | MCP サーバーが無効（インスタンスの `mcp_enabled`）か、Traefik の設定に `tenant-<id>_mcp` のルーターが無い（`docker exec platform-traefik-1 cat /dynamic/tenant-<id>.yml`）。有効にした直後なら reconfigure が終わるのを待つ |
| テナントの `/mcp` が 401 | トークンが付いていない、または NetBox が受け付けないトークン（無効、期限切れ、Allowed IPs の外）。NetBox から見た接続元は利用者の端末ではなく、テナントの網の MCP サーバーのアドレスなので、Allowed IPs を利用者の端末のアドレスで絞ったトークンは使えない |
| テナントの `/mcp` が 502・503 | 502 は MCP サーバーのコンテナが無い・落ちている（`docker ps -a --filter label=io.naas.tenant=<id>`、`docker logs naas-t-<id>-mcp-1`）。503 は MCP サーバーが NetBox に届かない（NetBox が起動中か落ちている） |
| テナントの `/mcp` が 429 | Traefik の回数の上限（`naas-tenant-mcp-ratelimit`。`deploy/traefik/naas.prod.yml`） |
| メールが届かない | 管理者ポータルの「メール」（notifier の送信履歴）。`docker logs platform-mailserver-1` の `status=deferred` / `bounced`（`docs/mail.md` 9 章） |
| 容量の上限で承認できない | `MAX_TOTAL_INSTANCES`（prod.env）。`docker stats` でメモリを見て決める（MCP サーバーを動かすテナントは約 0.1 GiB 多い） |
| メモリ不足で落ちる | `docker inspect -f '{{.State.OOMKilled}}' <コンテナ>`。各サービスの `mem_limit` |

ログはすべて `docker logs <コンテナ>`（json-file、10MB × 5 で回る）。
