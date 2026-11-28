#!/bin/sh
# サービスごとに DB とユーザーを作る。初回起動（データが空のとき）だけ実行される。
set -eu
root_pw="$(cat /run/secrets/mysql_root_password)"
for svc in auth tenant notify; do
  pw="$(cat "/run/secrets/db_${svc}_password")"
  mysql -uroot -p"${root_pw}" <<SQL
CREATE DATABASE IF NOT EXISTS naas_${svc} CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE USER IF NOT EXISTS 'naas_${svc}'@'%' IDENTIFIED BY '${pw}';
GRANT ALL PRIVILEGES ON naas_${svc}.* TO 'naas_${svc}'@'%';
SQL
done
