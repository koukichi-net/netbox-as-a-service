#!/bin/sh
# 開発環境（naas-dev）のテナントを消す。make dev-reset が使う。NaaS のテナント（NetBox）と HaaS のテナント（Headscale）の両方。
# 対象は、テナントのラベルが付いていて、かつ開発環境のものと分かるテナントだけ：
#   - 開発の provisioner / haas-provisioner の記録（ボリューム naas-dev_provisioner-state、naas-dev_haas-provisioner-state）にある ID
#   - 網 naas-tenant-edge / haas-tenant-edge につながっているテナントのコンテナ
# 同じホストで別の試験（provisioner の結合試験など）が作ったテナントには触れない。
#
#   製品   ラベル            compose プロジェクト   記録のボリューム                    網
#   NaaS   io.naas.tenant    naas-t-<netbox_id>     naas-dev_provisioner-state          naas-tenant-edge
#   HaaS   io.haas.tenant    haas-t-<headscale_id>  naas-dev_haas-provisioner-state     haas-tenant-edge
set -eu
STATE_VOLUME="${STATE_VOLUME:-naas-dev_provisioner-state}"
EDGE_NETWORK="${EDGE_NETWORK:-naas-tenant-edge}"
HAAS_STATE_VOLUME="${HAAS_STATE_VOLUME:-naas-dev_haas-provisioner-state}"
HAAS_EDGE_NETWORK="${HAAS_EDGE_NETWORK:-haas-tenant-edge}"

# reset_tenants <ラベル> <プロジェクトの接頭辞> <記録のボリューム> <網>
reset_tenants() {
  label="$1" prefix="$2" volume="$3" network="$4"
  ids=""
  if docker volume inspect "$volume" >/dev/null 2>&1; then
    ids="$(docker run --rm --network none -v "$volume:/s:ro" alpine:3.24 ls -1 /s 2>/dev/null || true)"
  fi
  if docker network inspect "$network" >/dev/null 2>&1; then
    ids="$ids
$(docker ps -a --filter label="$label" --filter network="$network" --format "{{.Label \"$label\"}}")"
  fi

  # ID の一覧は空白で区切って渡す（クォートしない）
  # shellcheck disable=SC2086
  for id in $(printf '%s\n' "$ids" | sort -u); do
    case "$id" in *[!a-z0-9-]*|"") continue ;; esac
    p="$prefix$id"
    c="$(docker ps -aq --filter label="$label=$id" --filter label=com.docker.compose.project="$p")"
    [ -z "$c" ] || docker rm -fv $c >/dev/null
    v="$(docker volume ls -q --filter label=com.docker.compose.project="$p")"
    [ -z "$v" ] || docker volume rm $v >/dev/null
    n="$(docker network ls -q --filter label=com.docker.compose.project="$p")"
    [ -z "$n" ] || docker network rm $n >/dev/null
    echo "テナント $p を消しました"
  done
}

reset_tenants io.naas.tenant naas-t- "$STATE_VOLUME" "$EDGE_NETWORK"
reset_tenants io.haas.tenant haas-t- "$HAAS_STATE_VOLUME" "$HAAS_EDGE_NETWORK"
