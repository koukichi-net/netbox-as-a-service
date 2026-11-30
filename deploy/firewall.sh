#!/bin/sh
# NaaS のホストのファイアウォール（docs/design.md 13 章「テナントからの通信を絞る」「管理者ポータルの接続元」）。
# HaaS のテナント（Headscale）の網も同じ規則で絞る（docs/haas-design.md 2.1）。
# root で実行する。規則は専用のチェーンにまとめ、何度流しても同じ結果になる（チェーンを空にしてから入れ直す）。
#
#   firewall.sh apply     規則を入れる（入れ直す）
#   firewall.sh remove    規則を外す
#   firewall.sh status    規則と、当たった回数を表示する
#   firewall.sh install   /usr/local/sbin/naas-firewall に写し、systemd のユニットを入れて有効にする
#                         （Docker が起動するたびに apply する。このファイルを直したら install し直す）
#   firewall.sh uninstall ユニットを止めて消し、規則を外す
#
# チェーン
#   NAAS-FW   （IPv4、DOCKER-USER から飛ぶ）コンテナを通る転送。NaaS と HaaS のテナントの網からの通信と、8443 の接続元
#   NAAS-IN   （IPv4、INPUT から飛ぶ）ホスト自身に届く通信
#   NAAS-FW6 / NAAS-IN6（IPv6）8443 を tailscale0 以外から落とすだけ
#
# IPv6 について：公開するのは 80/443 だけで、8443 と 25 は IPv4 だけで待つ（platform/compose.prod.yaml）。
# 80/443 の IPv6 は Docker が自分の規則（ip6tables の DNAT と DOCKER-FORWARD）で通すので、ここでは何も足さない。
# 8443 の IPv6 の規則は、誤って [::]:8443 を公開したときやホストのプログラムが待ったときの備えとして残す。
# テナントの網と naas-tenant-edge、haas-tenant-edge は IPv4 だけなので、テナント向けの IPv6 の規則は要らない
set -eu

# ---- 設定（compose と合わせる）----
TENANT_NETS="198.18.0.0/20 198.18.16.0/24"   # テナントごとの網（provisioner が割り当てる）と naas-tenant-edge
TENANT_EDGE_BRIDGE="naas-tedge"              # naas-tenant-edge のブリッジ名
TRAEFIK_TENANT_IP="198.18.16.2"              # naas-tenant-edge での Traefik
# HaaS（compose.yaml の haas-provisioner と haas-control、platform/compose.yaml の haas-tenant-edge と合わせる）
HAAS_TENANT_NETS="198.18.32.0/20 198.18.20.0/24"  # テナントごとの網（haas-provisioner の TENANT_SUBNET_POOL）と haas-tenant-edge
HAAS_TENANT_EDGE_BRIDGE="haas-tedge"              # haas-tenant-edge のブリッジ名
HAAS_TRAEFIK_TENANT_IP="198.18.20.2"              # haas-tenant-edge での Traefik
HAAS_CONTROL_IP="198.18.20.3"                     # haas-tenant-edge での haas-control（テナントの Headscale の API を呼ぶ）
ADMIN_PORT=8443                              # 管理者ポータル（tailscale0 から来たものだけ通す）
# テナントが tenant-edge で Traefik に新しく張ってよい接続の宛先ポート（tcp。web と websecure）。
# Traefik の 8443（admin）などには届かせない。Traefik が張った接続の戻りは先頭の ESTABLISHED の規則で通る
TRAEFIK_TENANT_PORTS="80,443"
TS_IF="tailscale0"
# テナントから届いてはいけない範囲（ホスト自身は NAAS-IN で別に落とす）
BLOCK_DSTS="10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 198.18.0.0/15 100.64.0.0/10 169.254.0.0/16"

IPT="iptables -w"
IPT6="ip6tables -w"
SELF="$(readlink -f "$0")"
UNIT=/etc/systemd/system/naas-firewall.service
INSTALLED=/usr/local/sbin/naas-firewall

log() { echo "naas-firewall: $*"; }
die() { echo "naas-firewall: エラー: $*" >&2; exit 1; }
need_root() { [ "$(id -u)" = 0 ] || die "root で実行してください（sudo $0 $1）"; }
has_ip6() { command -v ip6tables >/dev/null 2>&1 && ip6tables -w -S >/dev/null 2>&1; }

# チェーンを用意して空にする
reset_chain() { # $1=iptables コマンド $2=チェーン
  $1 -N "$2" 2>/dev/null || true
  $1 -F "$2"
}
# 親のチェーンの先頭に、1 つだけ飛び先を入れる
ensure_jump() { # $1=iptables コマンド $2=親 $3=子
  $1 -N "$2" 2>/dev/null || true   # DOCKER-USER は Docker が作るが、Docker より先に動いたときのために作っておく
  while $1 -D "$2" -j "$3" 2>/dev/null; do :; done
  $1 -I "$2" 1 -j "$3"
}
drop_jump_and_chain() { # $1=iptables コマンド $2=親 $3=子
  while $1 -D "$2" -j "$3" 2>/dev/null; do :; done
  $1 -F "$3" 2>/dev/null || true
  $1 -X "$3" 2>/dev/null || true
}

# ホストが使う DNS サーバーのうち、テナントから落とす範囲にあるもの。
# Docker の内蔵リゾルバー（127.0.0.11）は、ホストの DNS サーバーがループバック（systemd-resolved など）でなければ、
# コンテナの網の名前空間から直接そのサーバーへ問い合わせる。そのサーバーがプライベートアドレスなら通す必要がある
private_resolvers() {
  for f in /run/systemd/resolve/resolv.conf /etc/resolv.conf; do
    [ -r "$f" ] || continue
    awk '$1 == "nameserver" && $2 ~ /^(10\.|172\.(1[6-9]|2[0-9]|3[01])\.|192\.168\.|100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.|169\.254\.)/ { print $2 }' "$f"
  done | sort -u
}

apply_v4() {
  # 同じブリッジの中の通信（テナントどうし、テナントと Traefik）を iptables で見られるようにする
  modprobe br_netfilter 2>/dev/null || true
  if [ -e /proc/sys/net/bridge/bridge-nf-call-iptables ]; then
    sysctl -q -w net.bridge.bridge-nf-call-iptables=1
  else
    log "警告: br_netfilter が使えません。naas-tenant-edge の中のテナントどうしの通信を落とせません"
  fi

  reset_chain "$IPT" NAAS-FW
  # 確立済みの通信の戻りは通す
  $IPT -A NAAS-FW -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
  # 管理者ポータル：公開したポート（DNAT された接続）の 8443 は tailscale0 から来たものだけ
  $IPT -A NAAS-FW -p tcp -m conntrack --ctstate DNAT --ctorigdstport "$ADMIN_PORT" ! -i "$TS_IF" -j DROP
  # Traefik 自身はテナントではない（naas-tenant-edge の中で Traefik から始まる通信は通す）
  $IPT -A NAAS-FW -s "$TRAEFIK_TENANT_IP" -j RETURN
  # HaaS：haas-tenant-edge の Traefik も同じ。haas-control はテナントの Headscale への接続（haas-tedge の中）だけを通し、
  # haas-tedge の外へ出る通信（既定経路はこの網になる）は落とす。テナントから haas-control への接続は下の haas-tedge の規則で落ちる
  $IPT -A NAAS-FW -s "$HAAS_TRAEFIK_TENANT_IP" -j RETURN
  $IPT -A NAAS-FW -s "$HAAS_CONTROL_IP" -o "$HAAS_TENANT_EDGE_BRIDGE" -j RETURN
  $IPT -A NAAS-FW -s "$HAAS_CONTROL_IP" -j DROP
  for net in $TENANT_NETS $HAAS_TENANT_NETS; do
    # 外向きの 25/tcp（サーバーの IP がスパムの送信元にならないように）
    $IPT -A NAAS-FW -s "$net" -p tcp --dport 25 -j DROP
  done
  # naas-tenant-edge の中でテナントから始めてよいのは、Traefik の 80/443 への接続だけ（テナントどうしと、Traefik のほかのポートは落とす）
  $IPT -A NAAS-FW -i "$TENANT_EDGE_BRIDGE" -o "$TENANT_EDGE_BRIDGE" -d "$TRAEFIK_TENANT_IP" -p tcp -m multiport --dports "$TRAEFIK_TENANT_PORTS" -j RETURN
  $IPT -A NAAS-FW -i "$TENANT_EDGE_BRIDGE" -o "$TENANT_EDGE_BRIDGE" -j DROP
  # haas-tenant-edge の中も同じ（テナントどうしと、テナント → haas-control も落とす）
  $IPT -A NAAS-FW -i "$HAAS_TENANT_EDGE_BRIDGE" -o "$HAAS_TENANT_EDGE_BRIDGE" -d "$HAAS_TRAEFIK_TENANT_IP" -p tcp -m multiport --dports "$TRAEFIK_TENANT_PORTS" -j RETURN
  $IPT -A NAAS-FW -i "$HAAS_TENANT_EDGE_BRIDGE" -o "$HAAS_TENANT_EDGE_BRIDGE" -j DROP
  for net in $TENANT_NETS $HAAS_TENANT_NETS; do
    # テナント自身の網の中（netbox と postgres など、同じブリッジの中で折り返す通信）
    $IPT -A NAAS-FW -s "$net" -m physdev --physdev-is-bridged -j RETURN
    # ホストの公開 IP あての 80/443（Traefik に DNAT される。自分の URL を開くとき）
    $IPT -A NAAS-FW -s "$net" -p tcp -m conntrack --ctstate DNAT --ctorigdstport 80 -j RETURN
    $IPT -A NAAS-FW -s "$net" -p tcp -m conntrack --ctstate DNAT --ctorigdstport 443 -j RETURN
    for r in $(private_resolvers); do
      $IPT -A NAAS-FW -s "$net" -d "$r" -p udp --dport 53 -j RETURN
      $IPT -A NAAS-FW -s "$net" -d "$r" -p tcp --dport 53 -j RETURN
    done
    for dst in $BLOCK_DSTS; do
      $IPT -A NAAS-FW -s "$net" -d "$dst" -j DROP
    done
  done
  ensure_jump "$IPT" DOCKER-USER NAAS-FW

  reset_chain "$IPT" NAAS-IN
  $IPT -A NAAS-IN -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
  $IPT -A NAAS-IN -i lo -j RETURN
  # 8443 は tailscale0 から来たものだけ（docker-proxy が受ける場合とホストのプログラムのため）
  $IPT -A NAAS-IN -p tcp --dport "$ADMIN_PORT" ! -i "$TS_IF" -j DROP
  $IPT -A NAAS-IN -s "$TRAEFIK_TENANT_IP" -j RETURN
  $IPT -A NAAS-IN -s "$HAAS_TRAEFIK_TENANT_IP" -j RETURN
  for net in $TENANT_NETS $HAAS_TENANT_NETS; do
    # docker-proxy が受ける 80/443（公開 IP を経由して自分の URL を開くとき）だけを通し、ホスト自身へのほかの通信は落とす
    $IPT -A NAAS-IN -s "$net" -p tcp -m multiport --dports 80,443 -j RETURN
    $IPT -A NAAS-IN -s "$net" -j DROP
  done
  ensure_jump "$IPT" INPUT NAAS-IN
}

apply_v6() {
  has_ip6 || { log "ip6tables が使えないので IPv6 の規則は入れません"; return 0; }
  # DOCKER-USER は Docker の ip6tables（既定で有効）が作る。無いのは ip6tables を切っているときで、
  # そのときは IPv6 のポートの公開も DNAT にならない（docs/operations.md「IPv6 に切り替える」）
  if $IPT6 -S DOCKER-USER >/dev/null 2>&1; then
    reset_chain "$IPT6" NAAS-FW6
    $IPT6 -A NAAS-FW6 -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
    $IPT6 -A NAAS-FW6 -p tcp -m conntrack --ctstate DNAT --ctorigdstport "$ADMIN_PORT" ! -i "$TS_IF" -j DROP
    ensure_jump "$IPT6" DOCKER-USER NAAS-FW6
  fi
  reset_chain "$IPT6" NAAS-IN6
  $IPT6 -A NAAS-IN6 -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
  $IPT6 -A NAAS-IN6 -i lo -j RETURN
  $IPT6 -A NAAS-IN6 -p tcp --dport "$ADMIN_PORT" ! -i "$TS_IF" -j DROP
  ensure_jump "$IPT6" INPUT NAAS-IN6
}

do_apply() {
  need_root apply
  command -v iptables >/dev/null 2>&1 || die "iptables がありません"
  apply_v4
  apply_v6
  log "規則を入れました（NaaS $TENANT_NETS、HaaS $HAAS_TENANT_NETS、管理用 $ADMIN_PORT/tcp は $TS_IF からだけ）"
}

do_remove() {
  need_root remove
  drop_jump_and_chain "$IPT" DOCKER-USER NAAS-FW
  drop_jump_and_chain "$IPT" INPUT NAAS-IN
  if has_ip6; then
    drop_jump_and_chain "$IPT6" DOCKER-USER NAAS-FW6
    drop_jump_and_chain "$IPT6" INPUT NAAS-IN6
  fi
  log "規則を外しました"
}

do_status() {
  need_root status
  # DOCKER-USER と INPUT はほかの規則（ufw など）も入るので先頭だけ。自分のチェーン（NaaS と HaaS の規則）は全部出す
  for c in DOCKER-USER NAAS-FW INPUT NAAS-IN; do
    echo "== IPv4 $c"
    case "$c" in
      NAAS-*) $IPT -L "$c" -v -n --line-numbers 2>/dev/null || echo "（ありません）" ;;
      *) $IPT -L "$c" -v -n --line-numbers 2>/dev/null | sed -n '1,60p' || echo "（ありません）" ;;
    esac
  done
  if has_ip6; then
    for c in NAAS-FW6 NAAS-IN6; do
      echo "== IPv6 $c"
      $IPT6 -L "$c" -v -n --line-numbers 2>/dev/null || echo "（ありません）"
    done
  fi
}

do_install() {
  need_root install
  command -v systemctl >/dev/null 2>&1 || die "systemd がありません"
  install -m 0755 "$SELF" "$INSTALLED"
  cat > "$UNIT" <<EOF
[Unit]
Description=NaaS host firewall (NaaS and HaaS tenant egress, admin port)
# Docker が規則（DOCKER-USER など）を作ったあとに入れる。Docker を再起動したら入れ直す
After=docker.service
Requires=docker.service
PartOf=docker.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$INSTALLED apply
ExecReload=$INSTALLED apply
ExecStop=$INSTALLED remove

[Install]
WantedBy=docker.service
EOF
  systemctl daemon-reload
  systemctl enable naas-firewall.service
  systemctl restart naas-firewall.service
  log "ユニット naas-firewall.service を入れて有効にしました"
}

do_uninstall() {
  need_root uninstall
  systemctl disable --now naas-firewall.service 2>/dev/null || true
  rm -f "$UNIT" "$INSTALLED"
  systemctl daemon-reload
  do_remove
}

case "${1:-}" in
  apply) do_apply ;;
  remove) do_remove ;;
  status) do_status ;;
  install) do_install ;;
  uninstall) do_uninstall ;;
  *) echo "使い方: $0 apply|remove|status|install|uninstall" >&2; exit 2 ;;
esac
