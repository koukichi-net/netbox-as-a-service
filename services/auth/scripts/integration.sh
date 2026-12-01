#!/bin/sh
# MySQL 8.4 のコンテナを立てて結合テストを実行し、終わったら片付ける。
# ホスト側のポートは 18700〜18799 の範囲だけを使い、コンテナ名は naas-id-test を前置する
# （ローカルの Docker を他の担当と共有しているため）。
set -eu

NAME="${AUTH_IT_CONTAINER:-naas-id-test-mysql}"
PORT="${AUTH_IT_PORT:-18706}"
IMAGE="${AUTH_IT_IMAGE:-mysql:8.4}"
# テスト専用のダミー値
ROOT_PW="it-root-dummy"

case "$NAME" in
  naas-id-test*) ;;
  *) echo "AUTH_IT_CONTAINER は naas-id-test で始めてください: $NAME" >&2; exit 2 ;;
esac

case "$PORT" in
  187[0-9][0-9]) ;;
  *) echo "AUTH_IT_PORT は 18700〜18799 にしてください: $PORT" >&2; exit 2 ;;
esac

cleanup() {
  docker rm -f -v "$NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

cleanup
# データは tmpfs に置き、ボリュームを残さない
docker run -d --name "$NAME" \
  -e MYSQL_ROOT_PASSWORD="$ROOT_PW" \
  -p "127.0.0.1:${PORT}:3306" \
  --tmpfs /var/lib/mysql:rw \
  "$IMAGE" >/dev/null

echo "MySQL の起動を待っています（${NAME}, 127.0.0.1:${PORT}）..."
i=0
# 初期化の途中で一度再起動するため、TCP で root の認証が通るまで待つ
until docker exec "$NAME" mysql -h127.0.0.1 -uroot -p"$ROOT_PW" -e 'SELECT 1' >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -gt 90 ]; then
    echo "MySQL が起動しませんでした" >&2
    docker logs "$NAME" 2>&1 | tail -n 30 >&2
    exit 1
  fi
  sleep 1
done

AUTH_TEST_MYSQL_DSN="root:${ROOT_PW}@tcp(127.0.0.1:${PORT})/" \
  go test -tags "integration no_otel" -count=1 "$@" ./...
