# メール送信の設定と確認

NaaS は通知メール（メールアドレスの確認、申請の受付、NetBox の準備完了など）を自前の mailserver（Postfix + OpenDKIM）から送る。
mailserver は共有基盤（`platform/`、compose プロジェクト `platform`）にあり、同じサーバーのほかのサービスも `mail` 網から使える（`docs/design.md` 13 章）。
ここでは、メールを確実に届けるために必要な DNS、逆引き、25/tcp、確認の方法をまとめる。値の正本は `docs/design.md` の 7 章と 8 章。

## 1. 送り方の要点

| 項目 | 値 | 役割 |
|---|---|---|
| ヘッダーの From | `NetBox as a Service <naas-admin@iikanzi.com>` | 利用者に見える差出人。DMARC はこのドメイン（iikanzi.com）で判定される |
| エンベロープ From（MAIL FROM、Return-Path） | `bounce@naas.iikanzi.com` | バウンスの宛先。SPF はこのドメイン（naas.iikanzi.com）で判定される。送る側が何を指定しても、mailserver が `BOUNCE_ADDRESS` に書き換える |
| DKIM | `d=iikanzi.com`、`s=naas1`、RSA 2048、relaxed/relaxed、From を重ねて署名 | 改ざんされていないことと、送り主が iikanzi.com であることを示す |
| 送信元 | `mail.naas.iikanzi.com`（103.202.216.12）、IPv4 のみ | HELO もこの名前 |

- 送信専用で、返信は受けない。全メールの末尾に「このメールは送信専用です。返信いただいてもお答えできません。」と書いてある。
- mailserver が外（インターネット）から受け取るのは `bounce@naas.iikanzi.com` 宛てのバウンスだけで、受け取ったものはログに残して捨てる。ほかの宛先は拒否する（オープンリレーにはしない）。

## 2. SPF・DKIM・DMARC の整合（alignment）

DMARC は「SPF か DKIM のどちらかが合格し、しかもそのドメインがヘッダー From のドメインと整合している」ときに合格になる。
NaaS は次のように、両方で整合させている。

| 方式 | 判定されるドメイン | ヘッダー From（iikanzi.com）との関係 | DMARC の指定 | 結果 |
|---|---|---|---|---|
| DKIM | 署名の `d=iikanzi.com` | 完全に一致 | `adkim=s`（厳密） | 整合する |
| SPF | エンベロープ From の `naas.iikanzi.com` | 組織ドメイン（iikanzi.com）が一致 | `aspf=r`（緩い） | 整合する |

- SPF は `aspf=r` なので、サブドメイン naas.iikanzi.com でも整合する。`aspf=s` にすると SPF 側は整合しなくなる（DKIM が合格していれば DMARC は通る）。
- 転送されると SPF は崩れやすいが、DKIM の署名は残るので DMARC は通る。DKIM が本命で、SPF はその予備と考えてよい。
- apex（iikanzi.com）の SPF は、エンベロープ From が naas.iikanzi.com なので DMARC の判定には使われない。iikanzi.com から送るサーバーを明示するために登録しておく。

## 3. 必要な DNS

本番の値（PUBLIC_IP=103.202.216.12）。DKIM の公開鍵は mailserver の初回起動時に作られるので、`print-dns` で取り出す。

| 名前 | 種類 | 値 | 置き場所 |
|---|---|---|---|
| mail.naas.iikanzi.com | A | 103.202.216.12（DNS only） | Cloudflare |
| naas.iikanzi.com | MX | 10 mail.naas.iikanzi.com | Cloudflare |
| naas.iikanzi.com | TXT | `v=spf1 ip4:103.202.216.12 -all` | Cloudflare |
| iikanzi.com | TXT | `v=spf1 ip4:103.202.216.12 -all`（既存の SPF があれば統合する。4 章） | Cloudflare |
| naas1._domainkey.iikanzi.com | TXT | `v=DKIM1; k=rsa; p=…`（`print-dns` の値） | Cloudflare |
| _dmarc.iikanzi.com | TXT | `v=DMARC1; p=quarantine; adkim=s; aspf=r` | Cloudflare |
| 12.216.202.103.in-addr.arpa | PTR | mail.naas.iikanzi.com | IP を割り当てた事業者 |

### print-dns の使い方

```sh
make print-dns                                                       # BIND のゾーン形式
docker compose -p platform --env-file deploy/env/prod.env -f platform/compose.yaml -f platform/compose.prod.yaml \
  exec mailserver print-dns --plain                                  # 種類・名前・値のタブ区切り
```

- 既定の出力は Cloudflare の「DNS」→「レコード」→「インポートとエクスポート」→「DNS レコードのインポート」に、そのまま貼り付けられる。`;` で始まる行は注釈で、取り込まれない。PTR は注釈として表示される。
- 画面で 1 件ずつ入れるときは `--plain` の値を使う。DKIM の値は長いが、1 つの値として貼れば Cloudflare が 255 文字ごとに分けて保存する。
- A レコードは必ず「DNS only」（灰色の雲）にする。プロキシすると 25/tcp が届かない。
- `*.naas.iikanzi.com` のワイルドカードの A があっても、`mail.naas.iikanzi.com` を個別に登録すればそちらが優先される。naas.iikanzi.com の MX と TXT は、ポータル用の A と同時に置ける。

### 逆引き（PTR）

- PTR は Cloudflare ではなく、103.202.216.12 を割り当てた事業者（VPS など）の管理画面で `mail.naas.iikanzi.com` に設定する。
- 正引きと逆引きが一致していること（103.202.216.12 → mail.naas.iikanzi.com → 103.202.216.12）を確かめる。Gmail などは一致しない送信元を強く疑う。
- mailserver は IPv4 だけで送るので（`inet_protocols=ipv4`）、IPv6 の逆引きは要らない。Web の入口（80/443）は IPv6 にも対応したが、メールの送受信は IPv4 だけのまま（`docs/design.md` 13 章「IPv6」）。
- 将来 IPv6 でも送る場合に要るもの：公開 IPv6（2403:bd80:c000::30）の逆引き（PTR → `mail.naas.iikanzi.com`。事業者で設定する）と、`mail.naas.iikanzi.com` の AAAA（正引きと逆引きを一致させる）、SPF への `ip6:2403:bd80:c000::30` の追加（naas.iikanzi.com と iikanzi.com の両方）。そのうえで `inet_protocols` を変え、25 番を IPv6 でも公開する（docker-proxy を通さないよう `mail` 網にも IPv6 を持たせる。6 章）。

## 4. iikanzi.com に既存のメール設定がある場合

### SPF の統合

1 つの名前に置ける SPF（`v=spf1` で始まる TXT）は 1 つだけ。2 つあると SPF は「permerror」になり、どちらも効かなくなる。
既存の SPF があれば、新しく足さずに、既存の値の最後の `-all`（または `~all`）の前に `ip4:103.202.216.12` を加える。

```
変更前  v=spf1 include:_spf.google.com ~all
変更後  v=spf1 include:_spf.google.com ip4:103.202.216.12 ~all
```

- 末尾の `~all` / `-all` は既存の指定のままにしておく（ほかの送信元への影響を避けるため）。
- `include` などで DNS を引く回数は合計 10 回までという制限がある。`ip4:` は回数に数えないので、足しても増えない。
- naas.iikanzi.com の SPF は NaaS 専用なので、そのまま `-all` でよい。

### DMARC が既にある場合

- 既存の `_dmarc.iikanzi.com` があれば、新しく足さずに既存の値を見直す（DMARC も 1 つの名前に 1 つだけ）。
- `adkim=s` にすると、iikanzi.com を From にして送っているほかのサービス（メール配信サービスなど）が、別のドメイン（サブドメインや配信業者のドメイン）で DKIM 署名している場合に整合しなくなる。既存の送信元を確かめてから変える。
- 集計レポートを受けたい場合は `rua=mailto:abuse@koukichi.net` を加える。iikanzi.com とは別のドメインで受けるので、受け手の側に許可のレコード `iikanzi.com._report._dmarc.koukichi.net TXT "v=DMARC1"` が必要になる。
- まだ DMARC がなく、ほかにも iikanzi.com から送るものがある場合は、`p=none` で始めてレポートを確かめてから `p=quarantine` にすると安全。

### iikanzi.com の MX

- NaaS は iikanzi.com の MX を使わず、変更もしない。既存のメールの受信はそのまま。
- 利用者が `naas-admin@iikanzi.com` に返信すると、iikanzi.com の MX（あれば）に届く。NaaS はこれを読まない。iikanzi.com でメールを受けているなら、`naas-admin@` を作らずに宛先不明で返すか、受け取って捨てる設定にしておく。

## 5. バウンスと返信（MX は要るか）

| 種類 | 届く先 | MX の要否 |
|---|---|---|
| 返信 | ヘッダーの From（naas-admin@iikanzi.com）。iikanzi.com の MX へ | NaaS では要らない（送信専用。本文に明記） |
| 非同期のバウンス（受け取ったあとで配送に失敗した相手が返すもの） | エンベロープ From（bounce@naas.iikanzi.com） | naas.iikanzi.com の MX が要る |

- naas.iikanzi.com の MX を置かないと、相手のサーバーは naas.iikanzi.com の A（ポータル）に 25/tcp で返そうとし、届かずに相手側に溜まる。また、エンベロープ From のドメインに MX も A もないと、受信を拒む相手もある。
- MX の先の mailserver は `bounce@naas.iikanzi.com` 宛てだけを受け取り、`discard` で捨てる。ログには `to=<bounce@naas.iikanzi.com> ... status=sent (bounce received)` と残る。
- 送信のときに相手がその場で拒否した場合（存在しない宛先など）は、mailserver のログに `status=bounced` と残る。Postfix が作るバウンスも bounce@naas.iikanzi.com 宛てなので、その場で捨てられ、外には出ない。
- notifier から見えるのは mailserver までの受け渡しだけ（`GET /v1/messages` の `sent` は「mailserver が受け取った」という意味）。相手に届いたかどうかは mailserver のログで確かめる。

## 6. 25/tcp

- 外向き：多くの VPS やクラウドは外向きの 25/tcp を初期状態で塞いでいる。事業者に解除を申し込む。つながるかどうかは、ホストで `nc -vz -w 5 gmail-smtp-in.l.google.com 25` を実行して確かめる（接続するだけで、メールは送らない）。
- 内向き：バウンスを受けるため、ファイアウォールで 25/tcp を開ける。受け付けるのは `BOUNCE_ADDRESS` 宛てだけ。
- 公開のしかた：compose の `ports` は IPv4 だけで公開する（例 `"103.202.216.12:25:25"`）。IPv6 から来た接続や、ホスト自身からの接続は docker-proxy を通り、送信元がその網のゲートウェイのアドレスに書き換わる。ゲートウェイが `RELAY_NETWORKS` に入っていると、外からの接続に中継を許してしまう（7 章）。
- 評判：103.202.216.12 がブラックリストに載っていないことを確かめる（Spamhaus、Barracuda など。mail-tester の結果にも出る）。

## 7. compose での設定

mailserver の環境変数：

| 変数 | 本番の値 | 説明 |
|---|---|---|
| `MAIL_DOMAIN` | iikanzi.com | DKIM の署名ドメイン。ヘッダー From のドメインと同じにする |
| `MAIL_HOSTNAME` | mail.naas.iikanzi.com | `myhostname` と HELO。A と PTR に合わせる |
| `BOUNCE_ADDRESS` | bounce@naas.iikanzi.com | 外から受け取る唯一の宛先。未設定なら外からは何も受けない。ドメインは `MAIL_DOMAIN` と別にする（同じだと起動しない） |
| `DKIM_SELECTOR` | naas1 | DKIM のセレクタ |
| `RELAY_NETWORKS` | `198.18.19.10/32`（NaaS の notifier） | 中継を許す送信元（IPv4 のアドレスか CIDR、カンマ区切り）。/8 より広い範囲は起動時に拒否し、/32 以外には警告を出す |
| `PUBLIC_IP` | 103.202.216.12 | `print-dns` が使う |
| `RELAYHOST` | 本番では設定しない | 試験で Mailpit に流すときだけ（`ホスト名`、`ホスト名:ポート`、`[ホスト名]:ポート`。例 `mailpit:1025`） |
| `ALLOW_GATEWAY_RELAY` | 設定しない | `1` のときだけ、`RELAY_NETWORKS` にゲートウェイが含まれていても警告だけで起動する |

mailserver の値は `deploy/env/prod.env` の platform の節に書く（`platform/compose.prod.yaml` が読む）。

notifier の環境変数（メールに関するもの）：`SMTP_HOST=mailserver`、`SMTP_PORT=25`、
`MAIL_FROM=NetBox as a Service <naas-admin@iikanzi.com>`、`MAIL_ENVELOPE_FROM=bounce@naas.iikanzi.com`、
`ALLOWED_URL_HOSTS=naas.iikanzi.com,*.naas.iikanzi.com,id.iikanzi.com,koukichi-test.snow-kardashev.ts.net:8443`（メールに載せてよい URL のホスト）、`REQUIRE_HTTPS_URLS=true`。
開発では mailserver の代わりに Mailpit が `mail` 網の同じアドレスと名前（別名 `mailserver`）で 25 番を受ける。
notifier の `stop_grace_period` は `SMTP_TIMEOUT`（既定 60s）より長くする（例 90s）。短いと、送信中に強制終了されて lease（10 分）のあとで同じメールを送り直すことがある。

注意すること：

- **RELAY_NETWORKS はメールを送るサービスの /32 だけに絞る**。`mail` 網（198.18.19.0/24、ゲートウェイは .1）で各サービスに `ipv4_address` を与え、その /32 を `RELAY_NETWORKS` に並べる（NaaS の notifier は 198.18.19.10）。網のサブネット全体（例 `198.18.19.0/24`）を指定すると、ゲートウェイ（`.1`）も含まれ、docker-proxy 経由の接続が中継を許される。mailserver は起動時に、つながっている各網の既定経路のゲートウェイと、サブネットの最初と最後のホストアドレス（Docker がゲートウェイに使いうるアドレス）を調べ、どれかが `RELAY_NETWORKS` に入っていたら起動を止める。IPAM でゲートウェイをそれ以外のアドレスに指定している網は見分けられないので、その場合も /32 で指定する。
- mailserver がつながる `mail` 網は外へ出られる網にしている（`internal: true` にしない）。
- ボリューム：`/var/lib/dkim`（DKIM の鍵）と `/var/spool/postfix`（キュー）。DKIM の鍵を失うと DNS の登録をやり直すことになるので、`/var/lib/dkim` はバックアップする。
- ログは標準出力に出る（`docker logs platform-mailserver-1`、または `make prod-logs`）。

## 8. 初期パスワードが一時的に残る場所

`instance_ready` のメールには NetBox の初期パスワードが書かれている（確認や再設定のメールの URL に含まれるトークンも同じ扱い）。送り終えるまでの間、次の場所に一時的に残る。

| 場所 | 残る期間 | 対策 |
|---|---|---|
| notifier の DB（`messages.data`） | 送信に成功するまで。failed になったら `FAILED_DATA_RETENTION`（既定 24h）まで | 送信に成功したらすぐに消す。failed の行の data は掃除の処理（10 分ごと）が保存期間のあとで消す。その間は `POST /v1/messages/{id}/retry` で再送できる。行そのものも `MESSAGE_RETENTION`（既定 90d）で消す。一覧の API は data を返さない |
| MySQL のバイナリログ | 有効なら、data を書いた INSERT / UPDATE がそのまま残る（MySQL 8.4 は既定で有効、保存は 30 日） | レプリケーションは使わないので、compose で MySQL のバイナリログを無効にする（`--disable-log-bin`）。DB のバックアップにも、取った時点の送信待ちと failed の data が入るので、バックアップは秘密情報として扱う |
| Postfix のキュー（`/var/spool/postfix`） | 相手のサーバーに渡すまで。渡せないものは 1 日（`maximal_queue_lifetime`）であきらめて消す | キューの保存期間を 1 日にしている。このボリュームはバックアップしない。溜まっているメールは `docker exec platform-mailserver-1 postqueue -p` で確かめ、不要なら `docker exec platform-mailserver-1 postsuper -d <キュー ID>` で消す |

## 9. 確認の方法

### DNS

```sh
dig +short A mail.naas.iikanzi.com
dig +short -x 103.202.216.12
dig +short MX naas.iikanzi.com
dig +short TXT naas.iikanzi.com
dig +short TXT iikanzi.com
dig +short TXT naas1._domainkey.iikanzi.com
dig +short TXT _dmarc.iikanzi.com
```

DKIM の値は `print-dns --plain` の値と、引用符と空白を除いて一致していればよい。

### mail-tester

1. https://www.mail-tester.com/ を開き、表示されたアドレスを控える。
2. 内部網につないだ一時的なコンテナから、notifier に送らせる（網の名前は `docker network ls` で確かめる。例 `naas_internal`）。

   ```sh
   docker run --rm --network naas_internal -e TOKEN="$INTERNAL_API_TOKEN" curlimages/curl:8.11.1 \
     sh -c 'curl -sS -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
       -d "{\"template\":\"admin_new_request\",\"to\":\"<控えたアドレス>\",\"data\":{\"netbox_id\":\"test-01\",\"requester_email\":\"abuse@koukichi.net\",\"admin_url\":\"https://koukichi-test.snow-kardashev.ts.net:8443/\"},\"idempotency_key\":\"mail-tester-1\"}" \
       http://notifier:8080/v1/messages'
   ```

   `idempotency_key` は送るたびに変える（同じ値だと二重送信とみなされて送られない）。
3. mail-tester の結果で、SPF、DKIM、DMARC、逆引きがすべて合格し、10 点中 10 点に近いことを確かめる。

### Gmail の「メッセージのソースを表示」

Gmail で受け取ったメールを開き、右上の「︙」→「メッセージのソースを表示」を選ぶ。画面の上のほうにある表に、次のように出ていれば合格。

| 項目 | 期待する表示 |
|---|---|
| SPF | `PASS`（IP 103.202.216.12） |
| DKIM | `'PASS'`（ドメイン iikanzi.com） |
| DMARC | `'PASS'` |

下のヘッダーでは `Authentication-Results:` を見る。

```
Authentication-Results: mx.google.com;
       dkim=pass header.i=@iikanzi.com header.s=naas1 ...;
       spf=pass (google.com: domain of bounce@naas.iikanzi.com designates 103.202.216.12 as permitted sender) smtp.mailfrom=bounce@naas.iikanzi.com;
       dmarc=pass (p=QUARANTINE sp=QUARANTINE dis=NONE) header.from=iikanzi.com
```

- `dkim=pass` の `header.i=@iikanzi.com` が From のドメインと同じなら、DKIM が厳密に整合している。
- `spf=pass` の `smtp.mailfrom` が `naas.iikanzi.com` なら、SPF は緩い整合（組織ドメインが同じ）になっている。
- `Return-Path: <bounce@naas.iikanzi.com>` がエンベロープ From。
- `Received:` に `version=TLS1.3` などがあれば、Gmail までの経路が暗号化されている。

### mailserver のログ

```sh
docker logs --tail 100 platform-mailserver-1
```

`status=deferred` が続くときは、外向きの 25/tcp が塞がれていないか、相手に拒否されていないか（理由はログの括弧内）を確かめる。

## 10. DKIM の鍵を替える

1. `DKIM_SELECTOR` を新しい名前（例 `naas2`）にして mailserver を起動し直す。新しい鍵が `/var/lib/dkim/naas2.private` に作られ、以後はそれで署名する。
2. すぐに `print-dns` で新しい TXT（`naas2._domainkey.iikanzi.com`）を登録する。登録が反映されるまでの間に送ったメールは DKIM が検証できない（SPF で DMARC は通る）ので、送信の少ない時間に行う。
3. 古いセレクタ（`naas1._domainkey`）の TXT は、配送中のメールのために数日残してから消す。

## 11. 試験

- `services/notifier`：`make test`（単体）、`make test-integration`（MySQL 8.4 と Mailpit を立てて全テンプレートを送る）
- `services/mailserver`：`make test`（notifier → mailserver → Mailpit。print-dns の公開鍵による DKIM の検証、外からの中継の拒否、バウンスの受け取りと破棄、Return-Path の確認、エンベロープ From の書き換え、`BOUNCE_ADDRESS` がないときの拒否、起動を止めるべき設定（ゲートウェイを含む・広すぎる `RELAY_NETWORKS`、不正な `RELAYHOST`、`MAIL_DOMAIN` と同じバウンスのドメイン）の検査）、`make clean`（作ったコンテナ・ボリューム・イメージを消す）

どちらも Mailpit に流すだけで、外向きの 25/tcp にはつながない。
