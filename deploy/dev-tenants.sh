#!/bin/sh
# 開発環境（naas-dev）のテナント（NaaS の NetBox と HaaS の Headscale）を止める・起動し直す・消す。
#   sh deploy/dev-tenants.sh stop    make dev-down が使う。動いているテナントを docker stop で止め、止めたものを記録する
#                                    （コンテナ、ボリューム、データは残す）
#   sh deploy/dev-tenants.sh start   make dev-up が使う。stop が記録したテナントだけを docker start で起動し直す
#                                    （dev-down より前から止まっていたテナントは起動しない）
#   sh deploy/dev-tenants.sh reset   make dev-reset が使う（deploy/dev-reset-tenants.sh から呼ぶ）。コンテナ、ボリューム、網を消す
#
# 対象は、テナントのラベルが付いていて、かつ開発環境のものと分かるテナントだけ：
#   - 開発の provisioner / haas-provisioner の記録（ボリューム naas-dev_provisioner-state、naas-dev_haas-provisioner-state）にある ID
#   - 網 naas-tenant-edge / haas-tenant-edge につながっているテナントのコンテナ
# 同じホストで別の試験（provisioner の結合試験など）が作ったテナントには触れない。
#
#   製品   ラベル            compose プロジェクト   記録のボリューム                    網
#   NaaS   io.naas.tenant    naas-t-<netbox_id>     naas-dev_provisioner-state          naas-tenant-edge
#   HaaS   io.haas.tenant    haas-t-<headscale_id>  naas-dev_haas-provisioner-state     haas-tenant-edge
#
# 止めたテナントの記録は STOPPED_FILE（既定は .make/dev-stopped-tenants。git に入れない）に「ラベル ID」の行で書く。
#
# docker の失敗（一覧が取れない、止められないなど）は、その場で非 0 で終える。make dev-reset が続けて記録のボリュームを
# 消したり、make dev-down が記録のないまま先へ進んだりしないように。
set -eu
# ID の一覧は空白で区切って回す（クォートしない）ので、* などが広がらないようにする
set -f
cd "$(dirname "$0")/.."

STATE_VOLUME="${STATE_VOLUME:-naas-dev_provisioner-state}"
EDGE_NETWORK="${EDGE_NETWORK:-naas-tenant-edge}"
HAAS_STATE_VOLUME="${HAAS_STATE_VOLUME:-naas-dev_haas-provisioner-state}"
HAAS_EDGE_NETWORK="${HAAS_EDGE_NETWORK:-haas-tenant-edge}"
STOPPED_FILE="${STOPPED_FILE:-.make/dev-stopped-tenants}"
# netbox は SIGTERM のあと止まるまで 10 秒を超えることがある。待ってから SIGKILL にする
STOP_TIMEOUT="${STOP_TIMEOUT:-30}"

# on_network <網>：「ID 網,網,…」の行を読み、その網の名前があるものの ID を出す
# （関数に分けるのは、bash 3.2 の sh がコマンド置換の中の case を読み違えるため）
on_network() {
  while read -r id nets; do
    case ",$nets," in *",$1,"*) echo "$id" ;; esac
  done
}

# dev_ids <ラベル> <記録のボリューム> <網>：開発のテナントの ID を 1 行ずつ出す。docker ps が失敗したら非 0
dev_ids() {
  label="$1" volume="$2" network="$3"
  ids=""
  if docker volume inspect "$volume" >/dev/null 2>&1; then
    ids="$(docker run --rm --network none -v "$volume:/s:ro" alpine:3.24 ls -1 /s 2>/dev/null || true)"
  fi
  # 網は名前で見る（--filter network は網の ID で比べる。dev-down で網が消えて作り直されると、止まっているテナントが
  # 古い ID のままで当たらないことがある）。.Networks はコンテナがつながる網の名前をカンマで区切ったもの
  more="$(docker ps -a --filter label="$label" --format "{{.Label \"$label\"}} {{.Networks}}")" || return 1
  ids="$ids
$(printf '%s\n' "$more" | on_network "$network")"
  printf '%s\n' "$ids" | sort -u | while read -r id; do
    case "$id" in *[!a-z0-9-]*|"") continue ;; esac
    echo "$id"
  done
}

# tenant_containers <ラベル> <プロジェクトの接頭辞> <ID> [docker ps の引数…]
tenant_containers() {
  label="$1" prefix="$2" id="$3"
  shift 3
  docker ps -aq --filter label="$label=$id" --filter label=com.docker.compose.project="$prefix$id" "$@"
}

# reset_tenants <ラベル> <プロジェクトの接頭辞> <記録のボリューム> <網>
reset_tenants() {
  label="$1" prefix="$2"
  # 一覧はいったん変数に受ける（for の中のコマンド置換だと、失敗しても止まらない）
  ids="$(dev_ids "$1" "$3" "$4")" || return 1
  for id in $ids; do
    p="$prefix$id"
    c="$(tenant_containers "$label" "$prefix" "$id")" || return 1
    # shellcheck disable=SC2086
    [ -z "$c" ] || docker rm -fv $c >/dev/null || return 1
    v="$(docker volume ls -q --filter label=com.docker.compose.project="$p")" || return 1
    # shellcheck disable=SC2086
    [ -z "$v" ] || docker volume rm $v >/dev/null || return 1
    n="$(docker network ls -q --filter label=com.docker.compose.project="$p")" || return 1
    # shellcheck disable=SC2086
    [ -z "$n" ] || docker network rm $n >/dev/null || return 1
    echo "テナント $p を消しました"
  done
}

# stop_tenants <ラベル> <プロジェクトの接頭辞> <記録のボリューム> <網>：動いているもの（再起動中も）を止め、記録に足す
stop_tenants() {
  label="$1" prefix="$2"
  ids="$(dev_ids "$1" "$3" "$4")" || return 1
  for id in $ids; do
    c="$(tenant_containers "$label" "$prefix" "$id" --filter status=running --filter status=restarting)" || return 1
    [ -n "$c" ] || continue
    # 止める途中で落ちても起動し直せるよう、記録を先に書く
    echo "$label $id" >>"$STOPPED_FILE"
    # shellcheck disable=SC2086
    docker stop -t "$STOP_TIMEOUT" $c >/dev/null || return 1
    echo "テナント $prefix$id を止めました"
  done
}

# fix_networks <コンテナ>：作り直された網へのつなぎを直す。
# make dev-down は platform-dev を down するので、テナントが全部止まっていると網 naas-tenant-edge / haas-tenant-edge も消え、
# make dev-up が同じ名前で作り直す。止まっているコンテナは古い網の ID を覚えたままなので、そのままでは docker start が
# 「network … not found」で失敗する。同じ名前の網があって ID が違うときは、古いつなぎを外し、同じ別名で今の網につなぎ直す。
fix_networks() {
  # 1 行が「網|網の ID|別名 別名 …」。止まっているあいだにつなぎ直したコンテナは網の ID が空になる（次の起動で名前から
  # 決まる）ので、区切りを | にして、空の ID を別名と取り違えないようにする
  nets="$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}}|{{$v.NetworkID}}|{{join $v.Aliases " "}}{{"\n"}}{{end}}' "$1")" || return 1
  while IFS='|' read -r net nid aliases; do
    [ -n "$net" ] || continue
    # ID が空：つなぎ直したあとまだ起動していない。起動すれば今の網につながるので、触らない
    [ -n "$nid" ] || continue
    cur="$(docker network inspect -f '{{.Id}}' "$net" </dev/null 2>/dev/null || true)"
    if [ -z "$cur" ]; then
      echo "注意: $1 がつながる網 $net がありません（make dev-up のあとに起動する）" >&2
      continue
    fi
    [ "$cur" != "$nid" ] || continue
    args=""
    for a in $aliases; do
      case "$a" in *[!A-Za-z0-9_.-]*) continue ;; esac
      args="$args --alias $a"
    done
    docker network disconnect -f "$net" "$1" </dev/null >/dev/null || return 1
    # 別名は上で文字を確かめた語だけ。空白で区切って渡す
    # shellcheck disable=SC2086
    docker network connect $args "$net" "$1" </dev/null >/dev/null || return 1
  done <<EOF
$nets
EOF
}

# fix_tenant_networks <ラベル> <プロジェクトの接頭辞> <ID>：テナントのコンテナ全部の網のつなぎを直す
fix_tenant_networks() {
  cs="$(tenant_containers "$1" "$2" "$3")" || return 1
  for c in $cs; do
    fix_networks "$c" || return 1
  done
}

# start_tenants：記録にあるテナントを起動し直す。postgres と redis を先に起こし、ほかはそのあと。
# 記録にない（dev-down より前から止まっていた）開発のテナントは起動しないが、網のつなぎだけは直しておく
start_tenants() {
  naas_ids="$(dev_ids io.naas.tenant "$STATE_VOLUME" "$EDGE_NETWORK")" || return 1
  haas_ids="$(dev_ids io.haas.tenant "$HAAS_STATE_VOLUME" "$HAAS_EDGE_NETWORK")" || return 1
  for id in $naas_ids; do
    fix_tenant_networks io.naas.tenant naas-t- "$id" || echo "注意: テナント naas-t-$id の網のつなぎを直せませんでした" >&2
  done
  for id in $haas_ids; do
    fix_tenant_networks io.haas.tenant haas-t- "$id" || echo "注意: テナント haas-t-$id の網のつなぎを直せませんでした" >&2
  done
  [ -s "$STOPPED_FILE" ] || return 0

  tmp="$(mktemp)"
  trap 'rm -f "$tmp"' EXIT
  sort -u "$STOPPED_FILE" >"$tmp"
  failed="" bad=""
  # 1 行が「ラベル ID」。1 行ずつ読み、形の合わない行があれば記録を残して非 0 で終える
  # （読み込みは fd 3 から。ループの中の docker に記録を読ませない）
  while read -r label id extra <&3; do
    [ -n "$label$id$extra" ] || continue
    case "$label" in
      io.naas.tenant) prefix=naas-t- ids="$naas_ids" ;;
      io.haas.tenant) prefix=haas-t- ids="$haas_ids" ;;
      *) prefix="" ;;
    esac
    case "$id" in *[!a-z0-9-]*) prefix="" ;; esac
    if [ -z "$prefix" ] || [ -z "$id" ] || [ -n "$extra" ]; then
      echo "エラー: $STOPPED_FILE に形の合わない行があります: $label $id $extra" >&2
      bad=1
      continue
    fi
    if ! printf '%s\n' "$ids" | grep -qx -e "$id"; then
      echo "注意: テナント $prefix$id は、いまは開発のテナントの一覧にありません（provisioner の記録にも網にもない）。起動し直しません" >&2
      continue
    fi
    c="$(tenant_containers "$label" "$prefix" "$id")" || return 1
    if [ -z "$c" ]; then
      echo "注意: テナント $prefix$id のコンテナがありません（止めたあとに消されたもの）。起動し直しません" >&2
      continue
    fi
    ok=1
    fix_tenant_networks "$label" "$prefix" "$id" || ok=0
    for svc in postgres redis ""; do
      if [ -n "$svc" ]; then
        c="$(tenant_containers "$label" "$prefix" "$id" --filter label=com.docker.compose.service="$svc" --filter status=exited --filter status=created)" || return 1
      else
        c="$(tenant_containers "$label" "$prefix" "$id" --filter status=exited --filter status=created)" || return 1
      fi
      # shellcheck disable=SC2086
      [ -z "$c" ] || docker start $c >/dev/null || ok=0
    done
    if [ "$ok" = 1 ]; then
      echo "テナント $prefix$id を起動し直しました"
    else
      failed="$failed $prefix$id"
    fi
  done 3<"$tmp"
  if [ -n "$failed" ]; then
    echo "エラー: 起動し直せなかったテナントがあります:${failed}（記録は $STOPPED_FILE に残すので、直してから make dev-up をやり直す）" >&2
    return 1
  fi
  if [ -n "$bad" ]; then
    echo "エラー: $STOPPED_FILE を直すか消してから、make dev-up をやり直す（記録は残しました）" >&2
    return 1
  fi
  rm -f "$STOPPED_FILE"
}

case "${1:-}" in
  stop|start|reset)
    # docker が応えないと、記録のボリュームも網も「無い」に見えて、対象が 0 件のまま 0 で終わってしまう
    if ! docker version --format '{{.Server.Version}}' >/dev/null 2>&1; then
      echo "エラー: docker に接続できません（Docker Desktop が動いているか確かめる）" >&2
      exit 1
    fi
    ;;
esac

case "${1:-}" in
  stop)
    mkdir -p "$(dirname "$STOPPED_FILE")"
    stop_tenants io.naas.tenant naas-t- "$STATE_VOLUME" "$EDGE_NETWORK"
    stop_tenants io.haas.tenant haas-t- "$HAAS_STATE_VOLUME" "$HAAS_EDGE_NETWORK"
    ;;
  start)
    start_tenants
    ;;
  reset)
    reset_tenants io.naas.tenant naas-t- "$STATE_VOLUME" "$EDGE_NETWORK"
    reset_tenants io.haas.tenant haas-t- "$HAAS_STATE_VOLUME" "$HAAS_EDGE_NETWORK"
    # 消したテナントは起動し直せないので、止めた記録も消す
    rm -f "$STOPPED_FILE"
    ;;
  *)
    echo "使い方: sh deploy/dev-tenants.sh stop|start|reset" >&2
    exit 2
    ;;
esac
