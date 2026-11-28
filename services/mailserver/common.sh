# entrypoint と print-dns で共有する、環境変数の読み込みと検査。
# shellcheck shell=bash
# ここで決めた変数は、読み込んだ側（entrypoint、print-dns）で使う
# shellcheck disable=SC2034

load_env() {
  MAIL_DOMAIN="${MAIL_DOMAIN:-}"
  MAIL_HOSTNAME="${MAIL_HOSTNAME:-}"
  DKIM_SELECTOR="${DKIM_SELECTOR:-naas1}"
  RELAY_NETWORKS="${RELAY_NETWORKS:-}"
  BOUNCE_ADDRESS="${BOUNCE_ADDRESS:-}"
  RELAYHOST="${RELAYHOST:-}"
  PUBLIC_IP="${PUBLIC_IP:-}"

  MAIL_DOMAIN="${MAIL_DOMAIN,,}"
  MAIL_HOSTNAME="${MAIL_HOSTNAME,,}"
  BOUNCE_ADDRESS="${BOUNCE_ADDRESS,,}"

  local dom='^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$'
  [[ "$MAIL_DOMAIN" =~ $dom ]] || die "MAIL_DOMAIN が不正です: '$MAIL_DOMAIN'"
  [[ "$MAIL_HOSTNAME" =~ $dom ]] || die "MAIL_HOSTNAME が不正です: '$MAIL_HOSTNAME'"
  [[ "$DKIM_SELECTOR" =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || die "DKIM_SELECTOR が不正です: '$DKIM_SELECTOR'"
  BOUNCE_DOMAIN=""
  if [[ -n "$BOUNCE_ADDRESS" ]]; then
    [[ "$BOUNCE_ADDRESS" =~ ^[a-z0-9._+-]+@(.+)$ ]] || die "BOUNCE_ADDRESS が不正です: '$BOUNCE_ADDRESS'"
    BOUNCE_DOMAIN="${BASH_REMATCH[1]}"
    [[ "$BOUNCE_DOMAIN" =~ $dom ]] || die "BOUNCE_ADDRESS のドメインが不正です: '$BOUNCE_DOMAIN'"
    # 同じドメインにすると、print-dns が MAIL_DOMAIN の MX を出して既存のメールの受信を奪い、SPF も重複する
    [[ "$BOUNCE_DOMAIN" != "$MAIL_DOMAIN" ]] \
      || die "BOUNCE_ADDRESS のドメインは MAIL_DOMAIN（$MAIL_DOMAIN）と別のサブドメインにしてください（例 bounce@naas.$MAIL_DOMAIN）"
  fi
  if [[ -n "$PUBLIC_IP" ]]; then
    [[ "$PUBLIC_IP" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ ]] || die "PUBLIC_IP は IPv4 のアドレスで指定してください: '$PUBLIC_IP'"
  fi
  DKIM_DIR=/var/lib/dkim
  DKIM_KEY="$DKIM_DIR/$DKIM_SELECTOR.private"
}
