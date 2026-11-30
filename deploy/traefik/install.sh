#!/bin/sh
# traefik-config コンテナが実行する。経路の設定（/src/<元>）の ${名前} を環境変数で置き換え、
# Traefik の動的設定の置き場（/dynamic、ボリューム edge-dynamic）に <置く名前> として置く。
#
# 置くファイルは TRAEFIK_FILES に「元:置く名前」を空白で区切って並べる
#   例 "naas.prod.yml:naas.yml haas.prod.yml:haas.yml"（compose.dev.yaml / compose.prod.yaml）
#
# - 置き換えるのは ${英大文字・数字・_} の形だけ。値が空の変数があれば、どのファイルも置かずに失敗する
# - ADMIN_ALLOW_CIDRS（カンマ区切り）からは YAML の並び ADMIN_ALLOW_CIDRS_YAML（"a", "b"）を作る
# - 全部のファイルを一時ファイルに書き終えてから、mv で順に置き換える（Traefik が書きかけのファイルを読まないように。
#   Traefik は拡張子が .yml・.yaml・.toml のファイルだけを読むので、一時ファイルは .tmp で終える）
set -eu
files="${TRAEFIK_FILES:?TRAEFIK_FILES が未設定です}"

die() { echo "traefik-config: $*" >&2; exit 1; }

if [ -n "${ADMIN_ALLOW_CIDRS:-}" ]; then
  list=""
  for c in $(echo "$ADMIN_ALLOW_CIDRS" | tr ',' ' '); do
    case "$c" in
      *[!0-9a-fA-F:./]*) die "ADMIN_ALLOW_CIDRS に CIDR でない値があります: $c" ;;
    esac
    list="${list:+$list, }\"$c\""
  done
  [ -n "$list" ] || die "ADMIN_ALLOW_CIDRS が空です"
  export ADMIN_ALLOW_CIDRS_YAML="$list"
fi

# 「元:置く名前」を検査する。どちらも英数字と . _ - だけで、置く名前は .yml で終える
check_pair() {
  src="${1%%:*}"
  name="${1#*:}"
  [ "$src" != "$1" ] && [ -n "$src" ] && [ -n "$name" ] || die "TRAEFIK_FILES の項目は「元:置く名前」の形にしてください: $1"
  case "$src$name" in
    *[!A-Za-z0-9._-]*) die "TRAEFIK_FILES に使えない文字があります: $1" ;;
  esac
  case "$src" in .*) die "元のファイル名が . で始まっています: $1" ;; esac
  case "$name" in
    .*) die "置く名前が . で始まっています: $1" ;;
    *.yml) ;;
    *) die "置く名前は .yml で終えてください: $1" ;;
  esac
}

tmps=""
cleanup() {
  for t in $tmps; do rm -f "$t"; done
}

for pair in $files; do
  check_pair "$pair"
  src="/src/${pair%%:*}"
  tmp="/dynamic/.${pair#*:}.tmp"
  [ -f "$src" ] || { cleanup; die "$src がありません"; }
  tmps="$tmps $tmp"
  awk '
  {
    line = $0; out = ""
    while (match(line, /\$\{[A-Z0-9_]+\}/)) {
      name = substr(line, RSTART + 2, RLENGTH - 3)
      if (!(name in ENVIRON) || ENVIRON[name] == "") {
        printf "traefik-config: %s が未設定です（%s の %d 行目）\n", name, FILENAME, NR > "/dev/stderr"; bad = 1
      }
      out = out substr(line, 1, RSTART - 1) ENVIRON[name]
      line = substr(line, RSTART + RLENGTH)
    }
    print out line
  }
  END { exit bad }
  ' "$src" > "$tmp" || { cleanup; exit 1; }
done

for pair in $files; do
  src="/src/${pair%%:*}"
  dst="/dynamic/${pair#*:}"
  mv -f "/dynamic/.${pair#*:}.tmp" "$dst"
  echo "traefik-config: $src を $dst に置きました"
done
