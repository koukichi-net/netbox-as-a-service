#!/bin/sh
# traefik-config コンテナが実行する。NaaS の経路の設定（/src/$NAAS_TRAEFIK_FILE）の ${名前} を環境変数で置き換え、
# Traefik の動的設定の置き場（/dynamic、ボリューム edge-dynamic）に naas.yml として置く。
#
# - 置き換えるのは ${英大文字・数字・_} の形だけ。値が空の変数があれば何も置かずに失敗する
# - ADMIN_ALLOW_CIDRS（カンマ区切り）からは YAML の並び ADMIN_ALLOW_CIDRS_YAML（"a", "b"）を作る
# - 一時ファイルに書いてから mv で置き換える（Traefik が書きかけのファイルを読まないように。
#   Traefik は拡張子が .yml・.yaml・.toml のファイルだけを読むので、一時ファイルは .tmp で終える）
set -eu
src="/src/${NAAS_TRAEFIK_FILE:?NAAS_TRAEFIK_FILE が未設定です}"
dst=/dynamic/naas.yml
tmp=/dynamic/.naas.yml.tmp

if [ -n "${ADMIN_ALLOW_CIDRS:-}" ]; then
  list=""
  for c in $(echo "$ADMIN_ALLOW_CIDRS" | tr ',' ' '); do
    case "$c" in
      *[!0-9a-fA-F:./]*) echo "traefik-config: ADMIN_ALLOW_CIDRS に CIDR でない値があります: $c" >&2; exit 1 ;;
    esac
    list="${list:+$list, }\"$c\""
  done
  [ -n "$list" ] || { echo "traefik-config: ADMIN_ALLOW_CIDRS が空です" >&2; exit 1; }
  export ADMIN_ALLOW_CIDRS_YAML="$list"
fi

awk '
{
  line = $0; out = ""
  while (match(line, /\$\{[A-Z0-9_]+\}/)) {
    name = substr(line, RSTART + 2, RLENGTH - 3)
    if (!(name in ENVIRON) || ENVIRON[name] == "") {
      printf "traefik-config: %s が未設定です（%d 行目）\n", name, NR > "/dev/stderr"; bad = 1
    }
    out = out substr(line, 1, RSTART - 1) ENVIRON[name]
    line = substr(line, RSTART + RLENGTH)
  }
  print out line
}
END { exit bad }
' "$src" > "$tmp" || { rm -f "$tmp"; exit 1; }
mv -f "$tmp" "$dst"
echo "traefik-config: $src を $dst に置きました"
