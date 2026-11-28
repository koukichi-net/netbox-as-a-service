#!/bin/sh
# 管理者ポータル（Tailscale の MagicDNS の名前）の証明書を、ホストの tailscaled から取って Traefik にファイルで渡す
# （docs/design.md 13 章「管理者ポータルの接続元」）。インターネットに面した Traefik に tailscaled のソケットを渡さないため。
# root で実行する。何度流しても同じ結果になる。
#
#   tailscale-cert.sh install   /usr/local/sbin/naas-tailscale-cert に写し、systemd のタイマー（1 日 1 回）とサービスを入れて
#                               有効にし、初回の取得を行う（このファイルを直したら install し直す）
#   tailscale-cert.sh renew     証明書を取る（tailscale cert は、残りの有効期間が MIN_VALIDITY を切ったときだけ取り直す）。
#                               証明書が変わったら、Traefik の動的設定（edge-dynamic の naas-admin-tls.yml）を書き換えて読み直させる
#   tailscale-cert.sh status    名前、証明書の期限、Traefik の設定、タイマーの状態を表示する
#   tailscale-cert.sh remove    タイマーとサービスを止めて消し、Traefik の設定を消す（証明書のファイルは残す）
#
# 置き場所
#   /var/lib/naas/tailscale-cert/      root だけが入れる（0700）。admin.crt（0644）と admin.key（0600）。
#                                      Traefik のコンテナに /certs として読み取り専用でマウントする（platform/compose.prod.yaml）。
#                                      Traefik は root（cap なし）で動くので、所有者の権限で root の 0600 の鍵を読める
#   edge-dynamic の naas-admin-tls.yml Traefik の file provider が読む tls.certificates。証明書の sha256 を書いておき、
#                                      証明書が変わったときだけ書き換える（Traefik は証明書のファイル自体の変更では読み直さず、
#                                      動的設定のファイルが変わったときに証明書も読み直す）
#
# MagicDNS の名前は deploy/env/prod.env の ADMIN_HOST から毎回読む（install のときの場所を /etc/naas-tailscale-cert.conf に記録する。
# NAAS_ENV_FILE で変えられる）。prod.env は読むだけで、シェルとして実行しない。
set -eu

CERT_DIR=/var/lib/naas/tailscale-cert
CERT_FILE="$CERT_DIR/admin.crt"
KEY_FILE="$CERT_DIR/admin.key"
# Traefik のコンテナの中での場所（platform/compose.prod.yaml のマウントと合わせる）
CERT_IN_TRAEFIK=/certs
# 残りの有効期間がこれを切ったら取り直す。毎日動かすので、取り直しに失敗しても期限までに何度もやり直せる。
# 証明書の有効期間（いまは 90 日）より十分短くしておく（長いと毎回取り直し、Let's Encrypt の回数の上限に当たる）
MIN_VALIDITY=240h
DYN_VOLUME=edge-dynamic
DYN_FILE=naas-admin-tls.yml

SELF="$(readlink -f "$0")"
INSTALLED=/usr/local/sbin/naas-tailscale-cert
CONF=/etc/naas-tailscale-cert.conf
SERVICE=/etc/systemd/system/naas-tailscale-cert.service
TIMER=/etc/systemd/system/naas-tailscale-cert.timer

log() { echo "naas-tailscale-cert: $*"; }
die() { echo "naas-tailscale-cert: エラー: $*" >&2; exit 1; }
need_root() { [ "$(id -u)" = 0 ] || die "root で実行してください（sudo $0 $1）"; }

# prod.env の場所：NAAS_ENV_FILE → install のときの記録 → このスクリプトの隣の env/prod.env
env_file() {
  if [ -n "${NAAS_ENV_FILE:-}" ]; then
    echo "$NAAS_ENV_FILE"
  elif [ -r "$CONF" ] && f="$(sed -n 's/^ENV_FILE=//p' "$CONF" | tail -1)" && [ -n "$f" ]; then
    echo "$f"
  else
    echo "$(dirname "$SELF")/env/prod.env"
  fi
}

admin_host() {
  f="$(env_file)"
  [ -r "$f" ] || die "$f を読めません（NAAS_ENV_FILE で場所を指定できます）"
  h="$(sed -n 's/^ADMIN_HOST=//p' "$f" | tail -1 | tr -d '"'"'"' \r')"
  printf '%s' "$h" | grep -Eq '^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+ts\.net$' \
    || die "$f の ADMIN_HOST が MagicDNS の名前（〜.ts.net）ではありません: '$h'"
  echo "$h"
}

sha256_of() { [ -s "$1" ] && sha256sum "$1" | cut -d' ' -f1 || echo ""; }

# Traefik の動的設定の置き場（ボリューム edge-dynamic）のホスト側の場所。まだなければ空
dyn_dir() { docker volume inspect -f '{{.Mountpoint}}' "$DYN_VOLUME" 2>/dev/null || true; }

dyn_content() { # $1=証明書の sha256
  cat <<EOF
# naas-tailscale-cert（deploy/tailscale-cert.sh）が置く。手で書き換えない。
# 証明書が変わったときに書き換えて、Traefik に証明書を読み直させる。
# sha256: $1
tls:
  certificates:
    - certFile: $CERT_IN_TRAEFIK/admin.crt
      keyFile: $CERT_IN_TRAEFIK/admin.key
EOF
}

# 動的設定を、中身が違うときだけ置き直す（一時ファイルは .tmp で終える。Traefik は .yml などだけを読む）
write_dynamic() {
  d="$(dyn_dir)"
  if [ -z "$d" ]; then
    log "ボリューム $DYN_VOLUME がまだありません。make prod-up のあとに、もう一度 renew してください"
    return 0
  fi
  want="$(dyn_content "$(sha256_of "$CERT_FILE")")"
  if [ -f "$d/$DYN_FILE" ] && [ "$(cat "$d/$DYN_FILE")" = "$want" ]; then
    return 0
  fi
  printf '%s\n' "$want" > "$d/.$DYN_FILE.tmp"
  chmod 0644 "$d/.$DYN_FILE.tmp"
  mv -f "$d/.$DYN_FILE.tmp" "$d/$DYN_FILE"
  log "Traefik の設定 $DYN_FILE を置き直しました（証明書を読み直させる）"
}

do_renew() {
  need_root renew
  command -v tailscale >/dev/null 2>&1 || die "tailscale がありません"
  host="$(admin_host)"
  install -d -o root -g root -m 0700 "$CERT_DIR"
  chmod 0700 "$CERT_DIR"
  before="$(sha256_of "$CERT_FILE")"
  # 期限まで MIN_VALIDITY 以上あれば、tailscaled が持っている証明書を返すだけで、ファイルも変えない
  tailscale cert --cert-file "$CERT_FILE" --key-file "$KEY_FILE" --min-validity "$MIN_VALIDITY" "$host"
  chown root:root "$CERT_FILE" "$KEY_FILE"
  chmod 0644 "$CERT_FILE"
  chmod 0600 "$KEY_FILE"
  after="$(sha256_of "$CERT_FILE")"
  if [ "$before" != "$after" ]; then
    log "証明書を更新しました（$host）"
  else
    log "証明書は変わっていません（$host）"
  fi
  write_dynamic
}

do_status() {
  need_root status
  echo "== 名前：$(admin_host)（$(env_file) の ADMIN_HOST）"
  echo "== 証明書：$CERT_FILE"
  if [ -s "$CERT_FILE" ]; then
    if command -v openssl >/dev/null 2>&1; then
      openssl x509 -in "$CERT_FILE" -noout -subject -ext subjectAltName -enddate 2>/dev/null || true
    fi
    echo "sha256: $(sha256_of "$CERT_FILE")"
    ls -ln "$CERT_DIR"
  else
    echo "（ありません。sudo $0 renew で取る）"
  fi
  echo "== Traefik の設定：$DYN_VOLUME/$DYN_FILE"
  d="$(dyn_dir)"
  if [ -n "$d" ] && [ -f "$d/$DYN_FILE" ]; then
    if grep -q "sha256: $(sha256_of "$CERT_FILE")\$" "$d/$DYN_FILE"; then
      echo "いまの証明書を指しています"
    else
      echo "いまの証明書と sha256 が違います（sudo $0 renew で置き直す）"
    fi
  else
    echo "（ありません）"
  fi
  echo "== タイマー"
  systemctl list-timers --all naas-tailscale-cert.timer 2>/dev/null || true
  systemctl status --no-pager --lines=5 naas-tailscale-cert.service 2>/dev/null || true
}

do_install() {
  need_root install
  command -v systemctl >/dev/null 2>&1 || die "systemd がありません"
  command -v tailscale >/dev/null 2>&1 || die "tailscale がありません"
  f="$(env_file)"
  admin_host >/dev/null
  install -m 0755 "$SELF" "$INSTALLED"
  printf 'ENV_FILE=%s\n' "$(readlink -f "$f")" > "$CONF"
  chmod 0644 "$CONF"
  cat > "$SERVICE" <<EOF
[Unit]
Description=NaaS: fetch the admin portal certificate from tailscaled and hand it to Traefik
After=network-online.target tailscaled.service docker.service
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=$INSTALLED renew
EOF
  cat > "$TIMER" <<EOF
[Unit]
Description=NaaS: renew the admin portal certificate daily

[Timer]
OnCalendar=daily
RandomizedDelaySec=1h
# 止まっていて逃した回は、起動したあとに行う
Persistent=true

[Install]
WantedBy=timers.target
EOF
  systemctl daemon-reload
  systemctl enable --now naas-tailscale-cert.timer
  log "タイマー naas-tailscale-cert.timer を入れて有効にしました（prod.env：$(readlink -f "$f")）"
  # 初回の取得。失敗したらタイマーは残したまま、エラーで終える
  systemctl start naas-tailscale-cert.service || die "初回の取得に失敗しました（journalctl -u naas-tailscale-cert.service）"
  log "初回の取得を行いました（sudo $0 status で確かめる）"
}

do_remove() {
  need_root remove
  systemctl disable --now naas-tailscale-cert.timer 2>/dev/null || true
  systemctl stop naas-tailscale-cert.service 2>/dev/null || true
  rm -f "$TIMER" "$SERVICE" "$INSTALLED" "$CONF"
  systemctl daemon-reload 2>/dev/null || true
  d="$(dyn_dir)"
  if [ -n "$d" ]; then
    rm -f "$d/$DYN_FILE" "$d/.$DYN_FILE.tmp"
  fi
  log "タイマーとサービス、Traefik の設定を消しました（証明書は $CERT_DIR に残しています）"
}

case "${1:-}" in
  install) do_install ;;
  renew) do_renew ;;
  status) do_status ;;
  remove) do_remove ;;
  *) echo "使い方: $0 install|renew|status|remove" >&2; exit 2 ;;
esac
