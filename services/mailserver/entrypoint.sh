#!/bin/bash
# mailserver のエントリーポイント。設定を環境変数から作り、syslogd・OpenDKIM・Postfix を起動して見張る。
# どれか 1 つが止まったら、残りも止めてコンテナを終了する（再起動は Docker に任せる）。
set -euo pipefail

log() { echo "mailserver: $*" >&2; }
die() { log "エラー: $*"; exit 1; }

# shellcheck source=common.sh
source /usr/local/lib/mailserver/common.sh

relay_nets=()   # RELAY_NETWORKS を検査したもの（CIDR）
relayhost=""    # Postfix の relayhost の値

# ---- IPv4 の計算 ----
ip2int() { local IFS=. a b c d; read -r a b c d <<<"$1"; echo $(( (a << 24) + (b << 16) + (c << 8) + d )); }
int2ip() { printf '%d.%d.%d.%d' $(( $1 >> 24 & 255 )) $(( $1 >> 16 & 255 )) $(( $1 >> 8 & 255 )) $(( $1 & 255 )); }
prefix2mask() { local bits=$1; echo $(( bits == 0 ? 0 : (0xFFFFFFFF << (32 - bits)) & 0xFFFFFFFF )); }
# /proc/net/route の 16 進（リトルエンディアン）を整数にする
hex2int() { local h=$1; echo $(( (0x${h:6:2} << 24) + (0x${h:4:2} << 16) + (0x${h:2:2} << 8) + 0x${h:0:2} )); }
in_cidr() { # $1=IP（整数） $2=CIDR
  local net="${2%/*}" bits=32 mask
  [[ "$2" == */* ]] && bits="${2#*/}"
  mask=$(prefix2mask "$bits")
  (( ($1 & mask) == ($(ip2int "$net") & mask) ))
}

# RELAY_NETWORKS（中継を許すネットワーク）を 1 度だけ分割して検査し、relay_nets に入れる。
parse_relay_networks() {
  local items item net addr bits octet
  local -a octets
  IFS=',' read -r -a items <<<"$RELAY_NETWORKS"
  for item in "${items[@]}"; do
    net="${item//[[:space:]]/}"
    [[ -z "$net" ]] && continue
    [[ "$net" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}(/([0-9]|[12][0-9]|3[0-2]))?$ ]] \
      || die "RELAY_NETWORKS に IPv4 のアドレスか CIDR でない値があります: $net"
    addr="${net%/*}"
    bits=32
    [[ "$net" == */* ]] && bits="${net#*/}"
    IFS=. read -r -a octets <<<"$addr"
    for octet in "${octets[@]}"; do
      (( 10#$octet <= 255 )) || die "RELAY_NETWORKS のアドレスが不正です: $net"
    done
    (( bits >= 8 )) || die "RELAY_NETWORKS の範囲が広すぎます（/8 より広い）: $net"
    (( ($(ip2int "$addr") & ~$(prefix2mask "$bits") & 0xFFFFFFFF) == 0 )) \
      || die "RELAY_NETWORKS の $net はホスト部が 0 ではありません（例 ${addr%.*}.0/24 か $addr/32）"
    if (( bits != 32 )); then
      log "警告: RELAY_NETWORKS の $net は /32 ではありません。notifier の IP を固定して、その /32 だけにしてください（docs/mail.md）。"
    fi
    relay_nets+=("$net")
  done
  (( ${#relay_nets[@]} > 0 )) || die "RELAY_NETWORKS が空です"
}

# Docker の網のゲートウェイが RELAY_NETWORKS に入っていたら起動を止める（ALLOW_GATEWAY_RELAY=1 なら警告だけ）。
# 公開ポートへの接続が docker-proxy を通ると（IPv6 から来たとき、ホスト自身から来たとき）、送信元がゲートウェイに
# 書き換わるので、外からの接続が中継を許されてしまう（オープンリレー）。
# ゲートウェイの候補は、既定経路のゲートウェイと、コンテナがつながる各サブネットの最初と最後のホストアドレス
# （Docker が既定で使うのは最初のアドレス。internal 網では既定経路がないので、サブネットから求める）。
check_gateways() {
  local -a candidates=()
  local iface dest gw mask d m bits g net found=0
  while read -r iface dest gw _ _ _ _ mask _; do
    [[ "$iface" == Iface ]] && continue
    d=$(hex2int "$dest"); m=$(hex2int "$mask"); g=$(hex2int "$gw")
    if (( d == 0 && m == 0 )); then
      (( g != 0 )) && candidates+=("$g")
    elif (( g == 0 )); then
      bits=0
      while (( bits < 32 && (m >> (31 - bits) & 1) )); do bits=$(( bits + 1 )); done
      if (( bits <= 30 )); then
        candidates+=("$(( d + 1 ))" "$(( (d | (~m & 0xFFFFFFFF)) - 1 ))")
      fi
    fi
  done < /proc/net/route
  declare -A seen=()
  for g in "${candidates[@]}"; do
    [[ -n "${seen[$g]:-}" ]] && continue
    seen[$g]=1
    for net in "${relay_nets[@]}"; do
      if in_cidr "$g" "$net"; then
        log "警告: Docker の網のゲートウェイになりうる $(int2ip "$g") が RELAY_NETWORKS（$net）に入っています。"
        found=1
      fi
    done
  done
  (( found )) || return 0
  log "警告: docker-proxy を通った接続（IPv6 やホストからの接続）が中継を許され、オープンリレーになるおそれがあります。"
  log "警告: notifier の IP を固定して RELAY_NETWORKS をその /32 にしてください（docs/mail.md）。"
  if [[ "${ALLOW_GATEWAY_RELAY:-}" == "1" ]]; then
    log "警告: ALLOW_GATEWAY_RELAY=1 なので、このまま起動します。"
    return 0
  fi
  die "RELAY_NETWORKS にゲートウェイが含まれるため起動しません（承知のうえで続けるときは ALLOW_GATEWAY_RELAY=1）"
}

# RELAYHOST（試験で Mailpit に流すとき）を検査し、MX を引かないよう [] で囲んだ値を relayhost に入れる。
parse_relayhost() {
  [[ -z "$RELAYHOST" ]] && return 0
  local label='[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?'
  local host="$label(\.$label)*"
  local re="^(\[($host)\]|($host))(:([0-9]{1,5}))?$"
  [[ "$RELAYHOST" =~ $re ]] || die "RELAYHOST は「ホスト名」「ホスト名:ポート」「[ホスト名]:ポート」のどれかで指定してください: '$RELAYHOST'"
  local name="${BASH_REMATCH[2]:-${BASH_REMATCH[6]}}" port="${BASH_REMATCH[11]}"
  [[ ${#name} -le 253 ]] || die "RELAYHOST のホスト名が長すぎます"
  if [[ -n "$port" ]]; then
    (( 10#$port >= 1 && 10#$port <= 65535 )) || die "RELAYHOST のポートが不正です: '$RELAYHOST'"
    relayhost="[$name]:$(( 10#$port ))"
  else
    relayhost="[$name]"
  fi
}

# DKIM の鍵を初回だけ作る。
ensure_dkim_key() {
  install -d -o opendkim -g opendkim -m 0700 "$DKIM_DIR"
  if [[ ! -s "$DKIM_KEY" ]]; then
    log "DKIM の鍵を作ります（RSA 2048、selector=$DKIM_SELECTOR、domain=$MAIL_DOMAIN）"
    opendkim-genkey -b 2048 -h sha256 -d "$MAIL_DOMAIN" -s "$DKIM_SELECTOR" -D "$DKIM_DIR"
  fi
  chown -R opendkim:opendkim "$DKIM_DIR"
  chmod 0600 "$DKIM_KEY"
}

write_opendkim_conf() {
  install -d -o opendkim -g opendkim -m 0755 /run/opendkim
  install -d -m 0755 /etc/opendkim
  printf '%s\n' 127.0.0.1 "${relay_nets[@]}" > /etc/opendkim/internal_hosts
  cat > /etc/opendkim.conf <<EOF
Syslog                  yes
SyslogSuccess           yes
LogWhy                  yes
UMask                   007
UserID                  opendkim:opendkim
PidFile                 /run/opendkim/opendkim.pid
Socket                  inet:8891@127.0.0.1
Mode                    s
Domain                  $MAIL_DOMAIN
Selector                $DKIM_SELECTOR
KeyFile                 $DKIM_KEY
SignatureAlgorithm      rsa-sha256
Canonicalization        relaxed/relaxed
# 署名するヘッダー。OversignHeaders に書いたものは必ずここにも入れる
# （入れないと OpenDKIM は h= に載せるのに中身を「ない」として計算し、署名が検証できなくなる）
SignHeaders             From,Reply-To,Subject,Date,To,Cc,Message-ID,MIME-Version,Content-Type,Content-Transfer-Encoding,In-Reply-To,References,Auto-Submitted
# From は必ず署名し、あとから同じヘッダーを足されても署名が壊れるよう重ねて署名する
OversignHeaders         From,To,Subject,Date,Message-ID
InternalHosts           /etc/opendkim/internal_hosts
RequireSafeKeys         yes
EOF
}

write_main_cf() {
  local relay_domains="" relay_recipient_maps="" transport_maps="" recipient_restrictions sender_canonical=""
  if [[ -n "$BOUNCE_ADDRESS" ]]; then
    # エンベロープ From は、送る側が何を指定しても BOUNCE_ADDRESS に書き換える（SPF の整合を送る側に頼らない）。
    # ヘッダーの From は変えない（envelope_sender だけ）。空のエンベロープ From（バウンス）は書き換わらない
    sender_canonical="static:$BOUNCE_ADDRESS"
    # バウンスの受け口：BOUNCE_ADDRESS 宛てだけを受け取り、discard で捨てる（ログには残る）
    relay_domains="$BOUNCE_DOMAIN"
    relay_recipient_maps="inline:{ {$BOUNCE_ADDRESS = ok} }"
    transport_maps="inline:{ {$BOUNCE_ADDRESS = discard:bounce received} }"
    recipient_restrictions="permit_mynetworks, check_recipient_access inline:{ {$BOUNCE_ADDRESS = OK} }, reject"
  else
    recipient_restrictions="permit_mynetworks, reject"
  fi
  cat > /etc/postfix/main.cf <<EOF
# entrypoint が起動のたびに作る。直接編集しない。
compatibility_level = 3.6
maillog_file = /dev/stdout

myhostname = $MAIL_HOSTNAME
mydomain = $MAIL_DOMAIN
myorigin = \$mydomain
smtp_helo_name = \$myhostname
smtpd_banner = \$myhostname ESMTP

inet_interfaces = all
# IPv6 の逆引きを用意しないので、IPv4 だけで送受信する
inet_protocols = ipv4

# ローカル配送はしない（送信専用）
mydestination =
local_recipient_maps =
local_transport = error:5.1.1 local delivery is disabled
alias_maps =
alias_database =

# 中継を許すのは内部網だけ
mynetworks = 127.0.0.0/8 ${relay_nets[*]}
relay_domains = $relay_domains
relay_recipient_maps = $relay_recipient_maps
transport_maps = $transport_maps
relayhost = $relayhost

# エンベロープ From の書き換え（BOUNCE_ADDRESS があるときだけ）
sender_canonical_maps = $sender_canonical
sender_canonical_classes = envelope_sender

smtpd_helo_required = yes
disable_vrfy_command = yes
smtpd_relay_restrictions = permit_mynetworks, reject_unauth_destination
smtpd_recipient_restrictions = $recipient_restrictions
smtpd_client_connection_count_limit = 20
smtpd_client_message_rate_limit = 120
message_size_limit = 10485760

# 本文（初期パスワードを含むことがある）がキューに残る期間を短くする。届かないものは 1 日であきらめる
maximal_queue_lifetime = 1d
bounce_queue_lifetime = 1d

# 受信側（内部網とバウンス）は平文。送信側は相手が対応していれば TLS
smtpd_tls_security_level = none
smtp_tls_security_level = may
smtp_tls_CAfile = /etc/ssl/certs/ca-certificates.crt
smtp_tls_loglevel = 1

# DKIM の署名。署名できないときは送らずに一時エラーにする（署名なしで出すと DMARC で落ちるため）
smtpd_milters = inet:127.0.0.1:8891
non_smtpd_milters = \$smtpd_milters
milter_protocol = 6
milter_default_action = tempfail
EOF
  # コンテナの中では chroot を使わない（resolv.conf などを複製せずに済む）
  postconf -F '*/*/chroot = n'
}

check_postfix() {
  local out
  # キューはボリュームなので、初回や権限の崩れを直してから起動する
  postfix set-permissions >/dev/null 2>&1 || true
  # Debian の postfix check は chroot 用のファイルを複製して "updating ..." と出すので、その行だけ落とす
  if ! out="$(postfix check 2>&1)"; then
    echo "$out" >&2
    die "postfix check に失敗しました"
  fi
  grep -v '^updating ' <<<"$out" >&2 || true
}

pids=()
stop_all() {
  trap - TERM INT
  log "停止します"
  postfix stop >/dev/null 2>&1 || true
  local p
  for p in "${pids[@]}"; do kill -TERM "$p" 2>/dev/null || true; done
  wait || true
}

# syslogd・OpenDKIM・Postfix を起動し、どれかが止まったら全体を止める。
supervise() {
  trap 'stop_all; exit 0' TERM INT
  # OpenDKIM は syslog にしか書かないので、busybox の syslogd で標準出力へ流す
  busybox syslogd -n -O - &
  pids+=($!)
  opendkim -f -x /etc/opendkim.conf &
  pids+=($!)
  # master は停止のときに自分のプロセスグループ全体へシグナルを送るので、別のセッションで動かす
  setsid postfix start-fg &
  pids+=($!)

  local code
  set +e
  wait -n
  code=$?
  log "子プロセスが終了しました（終了コード $code）。コンテナを止めます"
  stop_all
  exit 1
}

main() {
  load_env
  parse_relay_networks
  check_gateways
  parse_relayhost
  ensure_dkim_key
  write_opendkim_conf
  write_main_cf
  check_postfix
  log "起動します（hostname=$MAIL_HOSTNAME domain=$MAIL_DOMAIN selector=$DKIM_SELECTOR relay_networks=\"${relay_nets[*]}\" bounce=${BOUNCE_ADDRESS:-なし} relayhost=${relayhost:-なし}）"
  supervise
}

main "$@"
