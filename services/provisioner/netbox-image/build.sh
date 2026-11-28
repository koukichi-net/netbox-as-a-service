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
sha256sum_stdin() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum | cut -d' ' -f1; else shasum -a 256 | cut -d' ' -f1; fi
}
catalog_sha=$(sha256sum_stdin < "$catalog_dir/catalog.yaml")
tag="$repo:$version-$(printf '%s' "$catalog_sha" | cut -c1-12)"
# イメージに焼き込む NaaS のファイル（このディレクトリの Dockerfile と設定）のハッシュ。
# これが変わったら、同じ土台とカタログでも組み直す
src_sha=$(cat Dockerfile catalog_to_requirements.py plugins.py naas_security.py | sha256sum_stdin)

# 同じ土台・カタログ・NaaS のファイルで組んだものが既にあれば組み直さない（組み直すと同じタグが別のイメージ ID に移るため）。
# 組み直したいときは REBUILD=1。既存のテナントはイメージ ID を記録しているので、タグが移っても影響しない
if [ -z "${REBUILD:-}" ] && existing=$("$docker" image inspect --format '{{index .Config.Labels "io.naas.base-image"}} {{index .Config.Labels "io.naas.catalog-sha256"}} {{index .Config.Labels "io.naas.image-src-sha256"}}' "$tag" 2>/dev/null) \
   && [ "$existing" = "$base_digest $catalog_sha $src_sha" ]; then
  "$docker" tag "$tag" "$repo:current"
  echo "同じ土台・カタログ・NaaS のファイルのイメージがあるので組み直しません（REBUILD=1 で組み直す）: NetBox ${version}"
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
  --label io.naas.image-src-sha256="$src_sha" \
  -t "$tag" -t "$repo:current" .
id=$("$docker" image inspect --format '{{.Id}}' "$tag")
echo "組みました: NetBox ${version}"
echo "  $tag"
echo "  $repo:current"
echo "  $id"
