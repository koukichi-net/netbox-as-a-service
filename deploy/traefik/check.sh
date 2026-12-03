#!/bin/sh
# Traefik の管理ページ（API とダッシュボード、api@internal）の置き方を、設定のファイルから機械的に確かめる。
# make check-traefik（make dev-up と make prod-up の前）から呼ぶ。docker も Go も使わない（本番のホストでも動く）。
# bash、dash、busybox sh で動く。
#
# 確かめること（docs/design.md 13 章「Traefik の管理ページ」、docs/operations.md 1.8）
#   1. 経路のファイル（deploy/traefik/*.yml）が、このスクリプトが読める書き方だけでできている。
#      Traefik は YAML の別の書き方（flow の {…}、引用符、行末の注釈、大文字のキー、アンカー、エスケープなど）も受け付けるので、
#      読めない書き方の行が 1 つでもあれば失敗にする（見落として PASS にしない）
#   2. 注釈でない行で @internal を含むものは、naas.dev.yml と naas.prod.yml の「      service: api@internal」と
#      「      service: noop@internal」の 1 行ずつだけ
#   3. naas-traefik-dashboard のルーターの中身が、決めたものと 1 字も違わない
#      （rule、entryPoints は [admin] だけ、api@internal、ミドルウェアの並び。本番は先頭が naas-admin-allow）。
#      naas-site-www のルーター（www.SITE_HOST から頂点への転送だけ。noop@internal）とその転送 naas-site-www-redirect も、
#      決めたものと 1 字も違わない（noop@internal はこのルーターだけが使う）
#   4. naas-traefik-authz、naas-traefik-headers、naas-traefik-slash、naas-admin-allow の定義が環境ごとに 1 つだけで、
#      中身が決めたもの。CSP は指示ごとに分けて、許した値（'self'、'none'、data:、'sha256-…'、style-src の 'unsafe-inline'）だけ
#   5. services/ のコード（テナントの経路を書く provisioner など）が *@internal を参照しない（noop@internal を除く）
#   6. platform と compose：TRAEFIK_API* は決めた 4 つだけ（insecure と debug なし）、プロバイダーは file だけ、
#      traefik-config が置くファイル（TRAEFIK_FILES）は決めたものだけ、エントリーポイントと公開するポートは決めたものだけ
set -eu
cd "$(dirname "$0")/../.."

fail=0
err() {
  echo "check-traefik: $*" >&2
  fail=1
}

files=$(ls deploy/traefik/*.yml)

# ---- 1. 読める書き方だけでできているか ----
# 注釈だけの行と空行は飛ばす。それ以外は、決めた形のどれかに当たらなければ「file:行: 中身」を出す
bad=$(awk '
  function out(why) { printf "%s:%d: %s（%s）\n", FILENAME, FNR, $0, why }
  FNR == 1 { sec = ""; tlsblock = 0 }
  /^[ ]*#/ || /^[ ]*$/ { next }
  {
    if ($0 ~ /\t/) { out("タブ"); next }
    if ($0 ~ /\\/) { out("バックスラッシュ"); next }
    if ($0 ~ /!/) { out("タグ（!）"); next }
    if ($0 ~ /<</ || $0 ~ /(^|[ :,\[-])[&*][A-Za-z0-9_]/) { out("アンカー・エイリアス・マージ"); next }
    if ($0 ~ /^(---|\.\.\.)/) { out("文書の区切り"); next }
    s = $0; gsub(/\$\{[A-Z0-9_]+\}/, "", s); sub(/: \{\}$/, "", s)
    if (s ~ /[{}]/) { out("flow の {…}"); next }
    match($0, /^ */); ind = RLENGTH
    if (ind % 2) { out("字下げが奇数"); next }
  }
  ind == 0 { if ($0 != "http:") out("最上位は http: だけ"); sec = ""; next }
  ind == 2 {
    if ($0 == "  routers:") sec = "routers"
    else if ($0 == "  services:" || $0 == "  middlewares:") sec = "other"
    else { out("http: の下は routers・services・middlewares だけ"); sec = "" }
    next
  }
  sec == "routers" && ind == 4 {
    tlsblock = 0
    if ($0 !~ /^    [a-z0-9-]+:$/) out("ルーターの名前の行")
    next
  }
  sec == "routers" && ind == 6 {
    tlsblock = 0
    if ($0 ~ /^      rule: [^"'"'"'#]*[^ ]$/) next
    if ($0 ~ /^      entryPoints: \[[a-z]+(, [a-z]+)*\]$/) next
    if ($0 ~ /^      middlewares: \[[a-z0-9-]+(, [a-z0-9-]+)*\]$/) next
    if ($0 ~ /^      service: [a-z0-9-]+(@internal)?$/) next
    if ($0 == "      tls: {}") next
    if ($0 == "      tls:") { tlsblock = 1; next }
    out("ルーターの項目は rule・entryPoints・service・middlewares・tls を 1 行で")
    next
  }
  sec == "routers" && ind >= 8 {
    if (!tlsblock) out("ルーターの tls の下でない深い行")
    else if ($0 ~ /[Ss]ervice|[Rr]ule|[Ee]ntry[Pp]oints|[Mm]iddlewares/) out("tls の下にルーターの項目")
    next
  }
  sec == "" { out("節の外の行") }
' $files)
if [ -n "$bad" ]; then
  err "経路のファイルに、このスクリプトが読めない書き方の行があります（今の書き方にそろえてください）："
  echo "$bad" | sed 's/^/  /' >&2
fi

# ---- 2. @internal を含む行（注釈だけの行を除く）は、決めた 1 行ずつだけ ----
# noop@internal の行がどのルーターのものかは 3 で確かめる（naas-site-www の中身が決めたとおりで、行は各ファイルに 1 つだけなので、
# noop@internal を使うのは naas-site-www だけになる）
internal=$(grep -n -i '@internal' $files | grep -v '^[^:]*:[0-9]*:[ ]*#' || true)
want_internal=$(LC_ALL=C sort <<'EOF'
deploy/traefik/naas.dev.yml:      service: api@internal
deploy/traefik/naas.dev.yml:      service: noop@internal
deploy/traefik/naas.prod.yml:      service: api@internal
deploy/traefik/naas.prod.yml:      service: noop@internal
EOF
)
got_internal=$(echo "$internal" | sed 's/^\([^:]*\):[0-9]*:/\1:/' | LC_ALL=C sort)
if [ "$got_internal" != "$want_internal" ]; then
  err "@internal を参照してよいのは naas.dev.yml と naas.prod.yml の、naas-traefik-dashboard の「      service: api@internal」と naas-site-www の「      service: noop@internal」の 1 行ずつだけです。いまの行："
  echo "$internal" | sed 's/^/  /' >&2
fi

# ---- 3・4. ルーターとミドルウェアの中身 ----
# block <節> <名前> <ファイル…>：節（routers か middlewares）の下の「    名前:」の項目を、注釈と空行を除いて出す（いくつあっても全部）
block() {
  _sec=$1 _want=$2
  shift 2
  awk -v sec="$_sec" -v want="$_want" '
    /^[ ]*#/ || /^[ ]*$/ { next }
    { match($0, /^ */); ind = RLENGTH }
    ind <= 2 { insec = ($0 == "  " sec ":"); on = 0; next }
    insec && ind == 4 { on = ($0 == "    " want ":") }
    insec && on { print }
  ' "$@"
}
# count <節> <名前> <ファイル…>：その項目の定義の数
count() {
  _sec=$1 _want=$2
  shift 2
  awk -v sec="$_sec" -v want="$_want" '
    /^[ ]*#/ || /^[ ]*$/ { next }
    { match($0, /^ */); ind = RLENGTH }
    ind <= 2 { insec = ($0 == "  " sec ":"); next }
    insec && $0 == "    " want ":" { n++ }
    END { print n + 0 }
  ' "$@"
}
same() { # same <説明> <期待> <実際>
  if [ "$2" != "$3" ]; then
    err "$1 が決めたものと違います。期待："
    echo "$2" | sed 's/^/  | /' >&2
    echo "  いま：" >&2
    echo "$3" | sed 's/^/  | /' >&2
  fi
}

# csp <値>：CSP を指示ごとに確かめる
csp() {
  echo "$1" | awk -v env="$2" '
    function bad(m) { printf "check-traefik: %s：naas-traefik-headers の CSP：%s\n", env, m > "/dev/stderr"; e = 1 }
    {
      n = split($0, ds, ";")
      for (i = 1; i <= n; i++) {
        d = ds[i]; gsub(/^ +| +$/, "", d)
        if (d == "") { if (i != n) bad("空の指示"); continue }
        m = split(d, t, " +"); name = t[1]
        if (name in seen) bad(name " が 2 つあります")
        seen[name] = 1
        if (name ~ /^(default-src|frame-src|frame-ancestors|base-uri|form-action|object-src)$/) {
          if (m != 2 || t[2] != "'\''none'\''") bad(name " は '\''none'\'' だけにしてください（" d "）")
          continue
        }
        if (name !~ /^(script-src|style-src|img-src|font-src|connect-src|manifest-src)$/) { bad("決めていない指示 " name); continue }
        if (m < 2) bad(name " に値がありません")
        for (j = 2; j <= m; j++) {
          v = t[j]
          if (v == "'\''self'\''") continue
          if (v == "data:" && (name == "img-src" || name == "font-src")) continue
          if (v ~ /^'\''sha256-[A-Za-z0-9+\/]+=*'\''$/ && name == "script-src") continue
          if (v == "'\''unsafe-inline'\''" && name == "style-src") continue
          bad(name " に許していない値 " v)
        }
      }
      for (r in need) if (!(r in seen)) bad(r " がありません")
    }
    BEGIN { need["default-src"]; need["connect-src"]; need["frame-ancestors"]; need["script-src"] }
    END { exit e }
  '
}

for env in dev prod; do
  naas="deploy/traefik/naas.$env.yml"
  envfiles=$(ls deploy/traefik/*."$env".yml)
  [ -f "$naas" ] || { err "$naas がありません"; continue; }

  # ルーター
  [ "$(count routers naas-traefik-dashboard $envfiles)" = 1 ] || err "${env}：naas-traefik-dashboard のルーターは 1 つだけにしてください"
  if [ "$env" = prod ]; then
    want=$(cat <<'EOF'
    naas-traefik-dashboard:
      rule: Host(`${ADMIN_HOST}`) && (Path(`/traefik`) || PathPrefix(`/traefik/`))
      entryPoints: [admin]
      service: api@internal
      middlewares: [naas-admin-allow, naas-ratelimit, naas-traefik-authz, naas-headers, naas-traefik-headers, naas-traefik-slash]
      tls: {}
EOF
)
  else
    want=$(cat <<'EOF'
    naas-traefik-dashboard:
      rule: Host(`${BASE_DOMAIN}`) && (Path(`/traefik`) || PathPrefix(`/traefik/`))
      entryPoints: [admin]
      service: api@internal
      middlewares: [naas-traefik-authz, naas-headers, naas-traefik-headers, naas-traefik-slash]
EOF
)
  fi
  same "${env}：$naas の naas-traefik-dashboard" "$want" "$(block routers naas-traefik-dashboard "$naas")"

  # www.SITE_HOST のルーター：中身を返さない noop@internal と、頂点への転送だけ。admin の入口には置かない
  [ "$(count routers naas-site-www $envfiles)" = 1 ] && [ "$(count routers naas-site-www "$naas")" = 1 ] ||
    err "${env}：naas-site-www のルーターは $naas に 1 つだけにしてください"
  if [ "$env" = prod ]; then
    want=$(cat <<'EOF'
    naas-site-www:
      rule: Host(`www.${SITE_HOST}`)
      entryPoints: [websecure]
      service: noop@internal
      middlewares: [naas-ratelimit, naas-headers, naas-site-www-redirect]
      tls: {}
EOF
)
  else
    want=$(cat <<'EOF'
    naas-site-www:
      rule: Host(`www.${SITE_HOST}`)
      entryPoints: [web]
      service: noop@internal
      middlewares: [naas-headers, naas-site-www-redirect]
EOF
)
  fi
  same "${env}：$naas の naas-site-www" "$want" "$(block routers naas-site-www "$naas")"

  # ミドルウェアは環境ごとに 1 つずつ、naas.<環境>.yml に置く
  for m in naas-traefik-authz naas-traefik-headers naas-traefik-slash naas-admin-allow naas-site-www-redirect; do
    n=$(count middlewares "$m" $envfiles)
    inn=$(count middlewares "$m" "$naas")
    if [ "$m" = naas-admin-allow ] && [ "$env" = dev ]; then
      [ "$n" -le 1 ] || err "dev：$m の定義が $n 個あります"
      continue
    fi
    [ "$n" = 1 ] && [ "$inn" = 1 ] || err "${env}：$m の定義は $naas に 1 つだけにしてください（全体で $n 個）"
  done

  want=$(cat <<'EOF'
    naas-traefik-authz:
      forwardAuth:
        address: http://admin-portal:8080/_authz/traefik
        trustForwardHeader: false
        maxResponseBodySize: 4096
EOF
)
  same "${env}：naas-traefik-authz" "$want" "$(block middlewares naas-traefik-authz "$naas")"

  want=$(cat <<'EOF'
    naas-traefik-slash:
      redirectRegex:
        regex: "^(https?://[^/]+)/traefik/$"
        replacement: "$1/traefik/dashboard/"
EOF
)
  same "${env}：naas-traefik-slash" "$want" "$(block middlewares naas-traefik-slash "$naas")"

  # www から頂点への転送。転送先は頂点だけ（本番は https、開発は PUBLIC_SCHEME と PUBLIC_PORT）
  if [ "$env" = prod ]; then
    want=$(cat <<'EOF'
    naas-site-www-redirect:
      redirectRegex:
        regex: "^https?://[^/]+(.*)$"
        replacement: "https://${SITE_HOST}$1"
        permanent: true
EOF
)
  else
    want=$(cat <<'EOF'
    naas-site-www-redirect:
      redirectRegex:
        regex: "^https?://[^/]+(.*)$"
        replacement: "${PUBLIC_SCHEME}://${SITE_HOST}:${PUBLIC_PORT}$1"
        permanent: true
EOF
)
  fi
  same "${env}：naas-site-www-redirect" "$want" "$(block middlewares naas-site-www-redirect "$naas")"

  if [ "$env" = prod ]; then
    want=$(cat <<'EOF'
    naas-admin-allow:
      ipAllowList:
        sourceRange: [${ADMIN_ALLOW_CIDRS_YAML}]
EOF
)
    same "prod：naas-admin-allow" "$want" "$(block middlewares naas-admin-allow "$naas")"
  fi

  # ヘッダー：CSP の行のほかは決めたとおり。CSP は指示ごとに確かめる
  hdr=$(block middlewares naas-traefik-headers "$naas")
  cspline=$(echo "$hdr" | grep '^          Content-Security-Policy: ' || true)
  want=$(cat <<'EOF'
    naas-traefik-headers:
      headers:
        customRequestHeaders:
          X-Forwarded-Prefix: ""
        customResponseHeaders:
          Content-Security-Policy: (CSP)
          X-Frame-Options: DENY
          Referrer-Policy: same-origin
          Cross-Origin-Opener-Policy: same-origin
          Cache-Control: no-store
EOF
)
  same "${env}：naas-traefik-headers" "$want" "$(echo "$hdr" | sed 's/^\(          Content-Security-Policy: \).*$/\1(CSP)/')"
  if [ "$(echo "$cspline" | grep -c .)" != 1 ]; then
    err "${env}：naas-traefik-headers の Content-Security-Policy は 1 行だけにしてください"
  else
    value=$(echo "$cspline" | sed -n 's/^          Content-Security-Policy: "\([^"]*\)"$/\1/p')
    if [ -z "$value" ]; then
      err "${env}：naas-traefik-headers の Content-Security-Policy は \"…\" の 1 行で書いてください"
    elif ! csp "$value" "$env"; then
      fail=1
    fi
  fi
done

# ---- 5. テナントの経路などをコードで書くところが、内部のサービスを参照しない ----
# （busybox の grep には --include が無いので find で選ぶ）
if hits=$( { find services -type f \( -name '*.go' -o -name '*.yml' -o -name '*.yaml' -o -name '*.tmpl' \) \
  -exec grep -H -n -i -e '@internal' {} + 2>/dev/null || true; } | grep -v 'noop@internal' | cut -d: -f1 | sort -u | grep .); then
  err "services/ に *@internal を参照するファイルがあります：$(echo "$hits" | tr '\n' ' ')"
fi

# ---- 6. 静的設定 ----
confs="platform/compose.yaml platform/compose.dev.yaml platform/compose.prod.yaml platform/compose.otel.yaml compose.yaml compose.dev.yaml compose.prod.yaml"
existing=""
for f in $confs; do [ -f "$f" ] && existing="$existing $f"; done

# api.insecure（8080 番の口）と api.debug（pprof）を使わない。コマンドラインの指定（--api…）も使わない
# shellcheck disable=SC2086
if hits=$(grep -n -i -e 'api[._]insecure' -e 'api[._]debug' -e '--api' $existing); then
  err "Traefik の api.insecure・api.debug・--api の指定を使わないでください：$(echo "$hits" | tr '\n' ' ')"
fi
# TRAEFIK_API* は決めた 4 つだけ。プロバイダーは file だけ（docker などのラベルから経路を足させない）
# shellcheck disable=SC2086
got=$(grep -h -o -i 'TRAEFIK_\(API\|PROVIDERS\)[A-Z0-9_]*:.*' $existing | sed 's/ *#.*//' | sort)
want=$(sort <<'EOF'
TRAEFIK_API: "true"
TRAEFIK_API_BASEPATH: /traefik
TRAEFIK_API_DASHBOARD: "true"
TRAEFIK_API_DISABLEDASHBOARDAD: "true"
TRAEFIK_PROVIDERS_FILE_DIRECTORY: /dynamic
TRAEFIK_PROVIDERS_FILE_WATCH: "true"
EOF
)
same "platform の TRAEFIK_API*・TRAEFIK_PROVIDERS*" "$want" "$got"

# traefik-config が置くファイルは、このスクリプトが確かめたものだけ
# shellcheck disable=SC2086
got=$(grep -h 'TRAEFIK_FILES:' $existing | sed 's/^ *//' | sort)
want=$(sort <<'EOF'
TRAEFIK_FILES: naas.dev.yml:naas.yml haas.dev.yml:haas.yml
TRAEFIK_FILES: naas.prod.yml:naas.yml haas.prod.yml:haas.yml
EOF
)
same "compose の TRAEFIK_FILES" "$want" "$got"

# エントリーポイントは web、websecure、admin、ping（127.0.0.1 だけ）
# shellcheck disable=SC2086
grep -h -o -i 'TRAEFIK_ENTRYPOINTS_[A-Z0-9]*_ADDRESS: *.*' $existing | sed 's/ *#.*//' | while IFS= read -r line; do
  case "$line" in
    'TRAEFIK_ENTRYPOINTS_WEB_ADDRESS: ":80"' | 'TRAEFIK_ENTRYPOINTS_WEBSECURE_ADDRESS: ":443"' | \
      'TRAEFIK_ENTRYPOINTS_ADMIN_ADDRESS: ":8443"' | 'TRAEFIK_ENTRYPOINTS_PING_ADDRESS: 127.0.0.1:8082') ;;
    *) echo "check-traefik: 決めていないエントリーポイントがあります：$line" >&2; echo x ;;
  esac
done | grep -q x && fail=1

# 公開するポート（ports:）は決めたものだけ。長い書き方（published:）は使わない
# shellcheck disable=SC2086
ports=$(awk '
  /^[ ]+ports:[ ]*$/ { match($0, /^ +/); ind = RLENGTH; on = 1; next }
  /ports:/ && $0 !~ /^[ ]*#/ { print FILENAME ": " $0 }
  on { match($0, /^ */); if ($0 !~ /^[ ]*#/ && $0 !~ /^[ ]*$/ && RLENGTH <= ind) on = 0 }
  on && /^[ ]+- / { s = $0; sub(/^[ ]+- /, "", s); sub(/[ ]+#.*$/, "", s); gsub(/"/, "", s); print FILENAME ": " s }
  /published:/ { print FILENAME ": " $0 }
' $existing)
echo "$ports" | while IFS= read -r p; do
  [ -n "$p" ] || continue
  case "$p" in
    'platform/compose.dev.yaml: 127.0.0.1:8080:80' | 'platform/compose.dev.yaml: 127.0.0.1:8081:8443' | \
      'platform/compose.dev.yaml: 127.0.0.1:8025:8025' | \
      'platform/compose.prod.yaml: 0.0.0.0:80:80' | 'platform/compose.prod.yaml: 0.0.0.0:443:443' | \
      'platform/compose.prod.yaml: [::]:80:80' | 'platform/compose.prod.yaml: [::]:443:443' | \
      'platform/compose.prod.yaml: 0.0.0.0:8443:8443' | 'platform/compose.prod.yaml: ${PUBLIC_IP}:25:25') ;;
    *) echo "check-traefik: 決めていないポートを公開しています：${p}（足すなら deploy/traefik/check.sh の一覧と docs を直す）" >&2; echo x ;;
  esac
done | grep -q x && fail=1

if [ "$fail" -ne 0 ]; then
  echo "check-traefik: Traefik の管理ページの置き方が決めたとおりではありません（docs/design.md 13 章「Traefik の管理ページ」）" >&2
  exit 1
fi
echo "check-traefik: OK（api@internal は admin の入口の naas-traefik-dashboard だけ。ログインと CSP 付き。insecure なし。ポートは決めたものだけ）"
