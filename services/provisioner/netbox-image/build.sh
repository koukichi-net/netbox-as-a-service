#!/bin/sh
# NaaS の NetBox イメージを組む（make netbox-image から呼ぶ）。
#   1. 土台を pull して digest に固定し、その中の NetBox の版を読む
#   2. 変わらないタグ <repo>:<NetBox の版>-<カタログのハッシュ先頭 12 桁> と <repo>:current を付けて組む
# 使い方: build.sh <土台のイメージ> <リポジトリ名（例 naas-netbox）> <カタログのディレクトリ>
set -eu
base="$1"
repo="$2"
catalog_dir="$3"
docker="${DOCKER:-docker}"
cd "$(dirname "$0")"

"$docker" pull --quiet "$base" >/dev/null
base_digest=$("$docker" image inspect --format '{{index .RepoDigests 0}}' "$base")
version=$("$docker" run --rm --entrypoint cat "$base_digest" /opt/netbox/netbox/release.yaml \
  | sed -n 's/^version:[[:space:]]*"\{0,1\}\([0-9][^"[:space:]]*\)"\{0,1\}.*/\1/p' | head -1)
[ -n "$version" ] || { echo "土台のイメージから NetBox の版を読めません: ${base_digest}" >&2; exit 1; }
if command -v sha256sum >/dev/null 2>&1; then
  catalog_sha=$(sha256sum "$catalog_dir/catalog.yaml" | cut -d' ' -f1)
else
  catalog_sha=$(shasum -a 256 "$catalog_dir/catalog.yaml" | cut -d' ' -f1)
fi
tag="$repo:$version-$(printf '%s' "$catalog_sha" | cut -c1-12)"

# 同じ土台とカタログで組んだものが既にあれば組み直さない（組み直すと同じタグが別のイメージ ID に移るため）。
# 組み直したいときは REBUILD=1。既存のテナントはイメージ ID を記録しているので、タグが移っても影響しない
if [ -z "${REBUILD:-}" ] && existing=$("$docker" image inspect --format '{{index .Config.Labels "io.naas.base-image"}} {{index .Config.Labels "io.naas.catalog-sha256"}}' "$tag" 2>/dev/null) \
   && [ "$existing" = "$base_digest $catalog_sha" ]; then
  "$docker" tag "$tag" "$repo:current"
  echo "同じ土台とカタログのイメージがあるので組み直しません（REBUILD=1 で組み直す）: NetBox ${version}"
  echo "  $tag"
  echo "  $repo:current"
  echo "  $("$docker" image inspect --format '{{.Id}}' "$tag")"
  exit 0
fi

echo "NetBox ${version} を土台に組みます（${base_digest}）"
"$docker" build \
  --build-arg NETBOX_BASE="$base_digest" \
  --build-context catalog="$catalog_dir" \
  --label io.naas.netbox-version="$version" \
  --label io.naas.catalog-sha256="$catalog_sha" \
  --label io.naas.base-image="$base_digest" \
  -t "$tag" -t "$repo:current" .
id=$("$docker" image inspect --format '{{.Id}}' "$tag")
echo "組みました: NetBox ${version}"
echo "  $tag"
echo "  $repo:current"
echo "  $id"
