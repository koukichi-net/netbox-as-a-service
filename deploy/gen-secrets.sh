#!/bin/sh
# NaaS の秘密の値を乱数で作る。すでにあるファイルは作り直さない（作り直すと DB やセッションが使えなくなるため）。
# 使い方: deploy/gen-secrets.sh [出力先（既定 ./secrets）]
#
# 作るもの（ファイル名 = compose の secrets の名前）
#   mysql_root_password、db_{auth,tenant,notify}_password、db_{auth,tenant,notify}_dsn
#   internal_api_token        auth・tenant・provisioner が notifier に送信を頼むとき
#   user_portal_api_token     user-portal → tenant（利用者向けの経路だけ）
#   admin_portal_api_token    admin-portal → tenant（管理向け）、auth の管理 API、notifier の一覧（読み取りだけ）
#   provisioner_api_token     provisioner → tenant（ジョブの経路だけ）
#   oidc_user_portal_secret、oidc_admin_portal_secret   OIDC のクライアントの秘密（auth と各 portal で同じ値）
#   user_portal_session_key、admin_portal_session_key  portal のセッション鍵（別の値）
#   auth_master_key           auth の MASTER_KEY。変えると auth が起動できなくなる。DB とは別にバックアップする
#   bootstrap_admin_password  最初の管理者のパスワード
# Cloudflare の API トークン（cf_dns_api_token）は作らない。本番のサーバーで手で置く（docs/operations.md）。
set -eu
dir="${1:-./secrets}"
mkdir -p "$dir"
chmod 700 "$dir"
# コンテナの中の非 root ユーザーが読めるよう 0644 で作る。ほかの利用者からはディレクトリの 0700 で守る
umask 022

rand() { LC_ALL=C tr -dc 'a-f0-9' < /dev/urandom | head -c "$1"; }
put() { [ -s "$dir/$1" ] || printf '%s' "$2" > "$dir/$1"; }

put mysql_root_password "$(rand 40)"
for t in internal_api_token user_portal_api_token admin_portal_api_token provisioner_api_token; do
  put "$t" "$(rand 64)"
done
put oidc_user_portal_secret "$(rand 64)"
put oidc_admin_portal_secret "$(rand 64)"
put user_portal_session_key "$(rand 64)"
put admin_portal_session_key "$(rand 64)"
put auth_master_key "$(rand 64)"
put bootstrap_admin_password "$(rand 24)"
for svc in auth tenant notify; do
  put "db_${svc}_password" "$(rand 40)"
  pw="$(cat "$dir/db_${svc}_password")"
  # multiStatements は付けない（SQL の注入を複文に広げないため）
  put "db_${svc}_dsn" "naas_${svc}:${pw}@tcp(mysql:3306)/naas_${svc}?parseTime=true&charset=utf8mb4&loc=UTC"
done

# 古い版で作った DSN に multiStatements が残っていれば外す（パスワードは変えない）
for f in "$dir"/db_*_dsn; do
  if grep -q 'multiStatements' "$f"; then
    sed -e 's/[&?]multiStatements=[a-z]*//' "$f" > "$f.new" && mv "$f.new" "$f"
    echo "$f から multiStatements を外しました"
  fi
done
# 同じ値が 2 つのトークンに入っていないか確かめる（呼び出し元ごとの制限が効かなくなる）
dups="$(for t in internal_api_token user_portal_api_token admin_portal_api_token provisioner_api_token; do
  cat "$dir/$t"; echo
done | sort | uniq -d)"
if [ -n "$dups" ]; then
  echo "エラー: $dir のトークンに同じ値のものがあります。別の値にしてください" >&2
  exit 1
fi
echo "秘密の値を $dir に用意しました"
