#!/bin/sh
# 開発環境（naas-dev）のテナントを消す。make dev-reset が使う。
# 対象は、ラベル io.naas.tenant が付いていて、かつ開発環境のものと分かるテナントだけ：
#   - 開発の provisioner の記録（ボリューム naas-dev_provisioner-state）にある netbox_id
#   - 網 naas-tenant-edge につながっている netbox コンテナのテナント
# 同じホストで別の試験（provisioner の結合試験など）が作ったテナントには触れない。
set -eu
STATE_VOLUME="${STATE_VOLUME:-naas-dev_provisioner-state}"
EDGE_NETWORK="${EDGE_NETWORK:-naas-tenant-edge}"

ids=""
if docker volume inspect "$STATE_VOLUME" >/dev/null 2>&1; then
  ids="$(docker run --rm --network none -v "$STATE_VOLUME:/s:ro" alpine:3.24 ls -1 /s 2>/dev/null || true)"
fi
if docker network inspect "$EDGE_NETWORK" >/dev/null 2>&1; then
  ids="$ids
$(docker ps -a --filter label=io.naas.tenant --filter network="$EDGE_NETWORK" --format '{{.Label "io.naas.tenant"}}')"
fi

# ID の一覧は空白で区切って渡す（クォートしない）
# shellcheck disable=SC2086
for id in $(printf '%s\n' "$ids" | sort -u); do
  case "$id" in *[!a-z0-9-]*|"") continue ;; esac
  p="naas-t-$id"
  c="$(docker ps -aq --filter label=io.naas.tenant="$id" --filter label=com.docker.compose.project="$p")"
  [ -z "$c" ] || docker rm -fv $c >/dev/null
  v="$(docker volume ls -q --filter label=com.docker.compose.project="$p")"
  [ -z "$v" ] || docker volume rm $v >/dev/null
  n="$(docker network ls -q --filter label=com.docker.compose.project="$p")"
  [ -z "$n" ] || docker network rm $n >/dev/null
  echo "テナント $id を消しました"
done
