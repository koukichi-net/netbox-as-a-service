#!/bin/sh
# サービスごとに DB とユーザーを作る。あれば何もしない（何度実行してもよい）。
#   - 初回の起動（データが空のとき）に、MySQL の公式イメージの entrypoint が /docker-entrypoint-initdb.d から実行する
#   - make dev-up / prod-up が、データが空でなくても新しい DB を足せるよう、起動のたびに標準入力で渡して実行する
#     （作業ツリーのファイルのモードによらず、コンテナの mysql ユーザーが読めるように。Makefile の DB_INIT）：
#       docker compose ... exec -T mysql sh -s < deploy/mysql/init/01-databases.sh
# パスワードは compose の secrets（/run/secrets/db_<秘密の名前>_password。deploy/gen-secrets.sh が作る）から読む。
# 既にあるユーザーのパスワードは変えない（CREATE USER IF NOT EXISTS）。
# パスワードは SQL の文字列に埋め込むので、16 進の文字（gen-secrets.sh が作る形）だけを受け付け、ほかは何もせずに止める。
#
# 「DB とユーザーの名前:秘密の名前」の一覧。DB とユーザーは同じ名前にする
#   naas_auth / naas_tenant / naas_notify   NaaS（auth、tenant、notifier）
#   haas_tenant                              HaaS（haas-tenant。docs/haas-design.md 2.1）
set -eu
root_pw="$(cat /run/secrets/mysql_root_password)"
for pair in naas_auth:auth naas_tenant:tenant naas_notify:notify haas_tenant:haas_tenant; do
  db="${pair%%:*}"
  pw="$(cat "/run/secrets/db_${pair#*:}_password")"
  case "$pw" in
    "" | *[!0123456789abcdef]*)
      echo "01-databases.sh: db_${pair#*:}_password が 16 進の文字だけではありません（' などを SQL に入れないため止めます）" >&2
      exit 1 ;;
  esac
  # root のパスワードはコマンドラインに載せない（MYSQL_PWD で渡す）
  MYSQL_PWD="${root_pw}" mysql -uroot <<SQL
CREATE DATABASE IF NOT EXISTS ${db} CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE USER IF NOT EXISTS '${db}'@'%' IDENTIFIED BY '${pw}';
GRANT ALL PRIVILEGES ON ${db}.* TO '${db}'@'%';
SQL
done
