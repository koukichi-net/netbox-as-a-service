#!/bin/bash
# mailserver の結合テスト。KEEP=1 を付けると、終わったあともコンテナを残す。
set -euo pipefail
cd "$(dirname "$0")"
C=(docker compose -f compose.yaml --profile tools)

IMG=naas-mail-test-mailserver:dev
NET=naas-mail-test-mailserver_relay   # 10.218.84.0/24（ゲートウェイは .1）
CFG=naas-mail-test-cfg

cleanup() {
  docker rm -f -v "$CFG" >/dev/null 2>&1 || true
  if [[ "${KEEP:-}" != "1" ]]; then
    "${C[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
    rm -rf out
  fi
}
trap cleanup EXIT

"${C[@]}" build
"${C[@]}" up -d --wait mysql mailpit mailserver notifier
mkdir -p out

echo "== print-dns"
"${C[@]}" exec -T mailserver print-dns > out/dns.zone
cat out/dns.zone

echo "== 再起動しても DKIM の鍵が変わらない（ボリュームに保存されている）"
"${C[@]}" restart mailserver >/dev/null
"${C[@]}" up -d --wait mailserver >/dev/null
"${C[@]}" exec -T mailserver print-dns > out/dns2.zone
if ! diff -q out/dns.zone out/dns2.zone >/dev/null; then
  echo "FAIL 再起動で DKIM の鍵が変わった"; exit 1
fi
echo "ok   鍵は同じ"

echo "== 外部網（RELAY_NETWORKS の外）から"
"${C[@]}" run --rm -T tester-outside python /t/relay_denied.py
echo "== 内部網にいても RELAY_NETWORKS に載っていないコンテナから"
"${C[@]}" run --rm -T tester-unlisted python /t/relay_denied.py

echo "== バウンスは捨てられ、ログに残る"
sleep 2
logs="$("${C[@]}" logs --no-color mailserver)"
n="$(grep -ic 'to=<bounce@naas.iikanzi.com>.*status=sent (bounce received)' <<<"$logs" || true)"
if [[ "$n" -lt 4 ]]; then
  echo "FAIL discard のログが見つからない（$n 件）"; grep -i bounce <<<"$logs" | tail -20; exit 1
fi
echo "ok   discard のログ $n 件"
grep -E 'Relay access denied|Recipient address rejected' <<<"$logs" | head -3 | sed 's/^/     /'

echo "== 権限を絞っても（cap_drop ALL、no-new-privileges）Postfix の補助プログラムの権限が崩れない"
caps="$(docker inspect -f '{{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}}' "$("${C[@]}" ps -q mailserver)")"
if [[ "$caps" != *ALL* || "$caps" != *no-new-privileges* ]]; then
  echo "FAIL mailserver の権限が絞られていない: $caps"; exit 1
fi
if grep -q 'not set-gid' <<<"$logs"; then
  echo "FAIL postdrop / postqueue の set-gid が外れた（cap FSETID がない）"; grep 'not set-gid' <<<"$logs" | head -3; exit 1
fi
if ! "${C[@]}" exec -T mailserver postqueue -p >/dev/null; then
  echo "FAIL postqueue -p が動かない"; exit 1
fi
echo "ok   ${caps}、postqueue -p が動く"

echo "== Postfix のキューに本文が残る期間"
lifetimes="$("${C[@]}" exec -T mailserver postconf -h maximal_queue_lifetime bounce_queue_lifetime | tr '\n' ' ')"
if [[ "$lifetimes" != "1d 1d " ]]; then
  echo "FAIL maximal_queue_lifetime / bounce_queue_lifetime: $lifetimes"; exit 1
fi
echo "ok   maximal_queue_lifetime=1d bounce_queue_lifetime=1d"

echo "== BOUNCE_ADDRESS と PUBLIC_IP がないとき"
"${C[@]}" up -d --wait mailserver-nobounce
"${C[@]}" run --rm -T tester-outside python /t/relay_denied.py mailserver-nobounce --no-bounce
plain_err="$("${C[@]}" exec -T mailserver-nobounce print-dns --plain 2>&1 >out/nobounce.plain)"
if ! grep -q 'PUBLIC_IP が未設定' <<<"$plain_err"; then
  echo "FAIL print-dns --plain が PUBLIC_IP の未設定を警告しない: $plain_err"; exit 1
fi
if grep -q '^MX' out/nobounce.plain; then
  echo "FAIL BOUNCE_ADDRESS がないのに MX を出している"; exit 1
fi
echo "ok   print-dns --plain は PUBLIC_IP の未設定を警告し、MX を出さない"
rewrite="$("${C[@]}" exec -T mailserver-nobounce postconf -h sender_canonical_maps)"
if [[ -n "$rewrite" ]]; then
  echo "FAIL BOUNCE_ADDRESS がないのにエンベロープ From を書き換える: $rewrite"; exit 1
fi
echo "ok   BOUNCE_ADDRESS がなければエンベロープ From を書き換えない"

# ---- 設定の検査（起動を止めるべき値） ----
base_env=(-e MAIL_DOMAIN=iikanzi.com -e MAIL_HOSTNAME=mail.naas.iikanzi.com -e BOUNCE_ADDRESS=bounce@naas.iikanzi.com)
# 引数を docker run に渡して起動し、止まるか、ログに until の文字列が出るまで（最長 30 秒）待つ
run_cfg() {
  local until=$1; shift
  docker rm -f -v "$CFG" >/dev/null 2>&1 || true
  docker run -d --name "$CFG" --network "$NET" "${base_env[@]}" "$@" "$IMG" >/dev/null
  for _ in $(seq 60); do
    [[ "$(docker inspect -f '{{.State.Running}}' "$CFG")" == false ]] && break
    [[ -n "$until" ]] && docker logs "$CFG" 2>&1 | grep -qF -- "$until" && break
    sleep 0.5
  done
  cfg_logs="$(docker logs "$CFG" 2>&1)"
  cfg_running="$(docker inspect -f '{{.State.Running}}' "$CFG")"
  docker rm -f -v "$CFG" >/dev/null
}
expect_fail() { # $1=説明 $2=ログに出るはずの文字列 残り=docker run の引数
  local what=$1 want=$2; shift 2
  run_cfg "" "$@"
  if [[ "$cfg_running" != false ]] || ! grep -qF -- "$want" <<<"$cfg_logs" || grep -qF '起動します（hostname=' <<<"$cfg_logs"; then
    echo "FAIL $what"; tail -5 <<<"$cfg_logs"; exit 1
  fi
  echo "ok   $what → $(grep -F -- "$want" <<<"$cfg_logs" | head -1)"
}
echo "== 設定の検査"
expect_fail "網全体（ゲートウェイを含む）は起動しない" "ゲートウェイが含まれるため起動しません" -e RELAY_NETWORKS=10.218.84.0/24
expect_fail "ゲートウェイ（最初のアドレス）は起動しない" "ゲートウェイが含まれるため" -e RELAY_NETWORKS=10.218.84.10/32,10.218.84.1/32
expect_fail "最後のアドレスも起動しない" "ゲートウェイが含まれるため" -e RELAY_NETWORKS=10.218.84.254/32
expect_fail "/8 より広い範囲は起動しない" "広すぎます" -e RELAY_NETWORKS=10.0.0.0/7
expect_fail "オクテットが 255 を超える" "アドレスが不正です" -e RELAY_NETWORKS=10.218.84.300/32
expect_fail "ホスト部が 0 でない CIDR" "ホスト部が 0 ではありません" -e RELAY_NETWORKS=10.218.84.10/24
expect_fail "RELAY_NETWORKS が空" "RELAY_NETWORKS が空です" -e "RELAY_NETWORKS= , "
expect_fail "RELAYHOST に余計な文字" "RELAYHOST は" -e RELAY_NETWORKS=10.218.84.10/32 -e "RELAYHOST=mailpit:1025 x"
expect_fail "RELAYHOST のかっこの片方" "RELAYHOST は" -e RELAY_NETWORKS=10.218.84.10/32 -e "RELAYHOST=[mailpit:1025"
expect_fail "RELAYHOST のポートが範囲外" "RELAYHOST のポート" -e RELAY_NETWORKS=10.218.84.10/32 -e RELAYHOST=mailpit:70000
expect_fail "BOUNCE_ADDRESS のドメインが MAIL_DOMAIN と同じ" "別のサブドメイン" -e RELAY_NETWORKS=10.218.84.10/32 -e BOUNCE_ADDRESS=bounce@iikanzi.com

run_cfg "起動します（hostname=" -e RELAY_NETWORKS=10.218.84.0/24 -e ALLOW_GATEWAY_RELAY=1 -e "RELAYHOST=[mailpit]:1025"
if [[ "$cfg_running" != true ]] || ! grep -qF 'ALLOW_GATEWAY_RELAY=1 なので' <<<"$cfg_logs" || ! grep -qF '/32 ではありません' <<<"$cfg_logs" \
  || ! grep -qF 'relayhost=[mailpit]:1025' <<<"$cfg_logs"; then
  echo "FAIL ALLOW_GATEWAY_RELAY=1 なら警告して起動する"; tail -8 <<<"$cfg_logs"; exit 1
fi
echo "ok   ALLOW_GATEWAY_RELAY=1 なら警告して起動する"

echo "== notifier → mailserver → Mailpit と DKIM の検証"
"${C[@]}" run --rm -T tester python /t/test_mail.py

echo "== DKIM の署名のログ"
"${C[@]}" logs --no-color mailserver | grep -m 3 'DKIM-Signature field added' | sed 's/^/     /' || true
echo "すべて合格"
