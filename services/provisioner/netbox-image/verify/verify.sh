#!/bin/bash
# カタログのプラグインを実機で確かめる：0 個、1 つずつ、全部同時のそれぞれで、
# 起動時の処理（マイグレーション）が通り、プラグインの一覧画面と本体の詳細画面が 200 を返し、rqworker が動くこと。
# 使い方: make netbox-image && netbox-image/verify/verify.sh
# 素の NetBox を一度だけ移行したテンプレート DB を作り、そこから複製して 1 回あたりの時間を短くする。
set -u
cd "$(dirname "$0")"
# 確かめるプラグインは、イメージに焼き込んだ許可リスト（catalog_to_requirements.py がカタログから作った JSON）から読む
export NETBOX_IMAGE=${NETBOX_IMAGE:-naas-netbox:current}
PLUGINS=$(docker run --rm --entrypoint /opt/netbox/venv/bin/python "$NETBOX_IMAGE" -c \
  'import json; print("\n".join(json.load(open("/opt/netbox/naas/allowed-plugins.json"))["plugins"]))') \
  || { echo "cannot read the plugin list from $NETBOX_IMAGE"; exit 1; }
[ -n "$PLUGINS" ] || { echo "no plugins in $NETBOX_IMAGE"; exit 1; }
export CHECK_PY="$(cat check_plugins.py)"
fail=0
trap 'docker compose down -v -t 5 >/dev/null 2>&1' EXIT
docker compose up -d --wait postgres redis >/dev/null 2>&1 || { echo "cannot start postgres/redis"; exit 1; }
PSQL="docker compose exec -T -e PGOPTIONS=--client-min-messages=warning postgres psql -q -U netbox -d postgres -tAc"

run_one() { # <db> <plugins>
  docker compose run --rm -T --no-deps -e DB_NAME="$1" -e NAAS_PLUGINS="$2" -e CHECK_PY netbox bash -c '
    /opt/netbox/docker-entrypoint.sh true > /tmp/ep.log 2>&1 || { tail -20 /tmp/ep.log; echo "BADCOUNT entrypoint failed"; exit 1; }
    printf "%s" "$CHECK_PY" | /opt/netbox/venv/bin/python /opt/netbox/netbox/manage.py shell --no-startup --no-imports --interface python 2>&1 | grep -E "^(BAD|OK|BADCOUNT)"
    timeout 60 /opt/netbox/venv/bin/python /opt/netbox/netbox/manage.py rqworker --burst > /tmp/rq.log 2>&1 || { tail -5 /tmp/rq.log; echo "BADCOUNT rqworker failed"; }
  ' 2>&1 | grep -E "^(BAD|OK|Traceback|.*Error)" | tee /tmp/naas-verify.$$
  grep -q "^BADCOUNT 0 " /tmp/naas-verify.$$ && ! grep -q "BADCOUNT [a-z]" /tmp/naas-verify.$$ || fail=1
}
clone() { $PSQL "drop database if exists $1" >/dev/null; $PSQL "create database $1 template netbox_base owner netbox" >/dev/null; }

echo "== 0 plugins (fresh DB, also builds the template)"
$PSQL "create database netbox_base owner netbox" >/dev/null
run_one netbox_base ""
for p in $PLUGINS; do
  echo "== $p"
  clone "v_$p"; run_one "v_$p" "$p"; $PSQL "drop database v_$p" >/dev/null
done
ALL=$(echo $PLUGINS | tr ' ' ',')
echo "== all: $ALL"
clone v_all; run_one v_all "$ALL"
echo "== all removed again (tables stay)"
run_one v_all ""
rm -f /tmp/naas-verify.$$
[ $fail = 0 ] && echo "VERIFY OK" || { echo "VERIFY FAILED"; exit 1; }
