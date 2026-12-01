#!/bin/sh
# New Relic へ送る量を開発環境で見積もる（docs/otel-design.md 8 章、docs/operations.md 8.4）。
# make dev-up OTEL_ENABLED=true で起動した開発の Collector が、ボリューム naas-dev_otel-output に書く
# traces.jsonl、metrics.jsonl、logs.jsonl（OTLP の JSON。exporters.dev.yaml）の増え方を測る。
# ファイルは追記だけなので、測る前と後の差が、その間に送ったぶんになる。
#
#   measure.sh size               いまの大きさ（バイト）と件数（span、データポイント、ログ）を信号ごとに出す
#   measure.sh idle [分]          何もしないで待つ（既定 10 分）。差と、30 日に伸ばした量を出す（8 章の 1）
#   measure.sh during <コマンド>   コマンド（例 make e2e）を流す間の差を出す（8 章の 2）。終わってから 30 秒待って測る
#                                 （tail_sampling の判定待ち 10 秒と、まとめて送る間隔のぶん）
#   measure.sh estimate <idle の 10 分のバイト> <during のバイト> <1 日に during と同じ利用が何回あるか>
#                                 月の量（GB）を出す。10GB を超えたら、メトリクスの数とラベルを減らす
#
# 出力のファイルは 256MB ごとに回転し、古いものは 3 つまで残す（exporters.dev.yaml）。測っている間に古いファイルが消えると
# 差が正しくなくなるので、そのときは注意を出す（測り直すか、ボリューム naas-dev_otel-output のファイルを消してから測る）。
#
# 要るもの：docker、python3（JSON の件数を数える）。JSON のバイト数は New Relic の取り込み量そのものではない
# （New Relic は属性を 1 件ずつに持たせて数える）。有効にしたあと、New Relic の Data management の実際の値と比べて補正する
set -eu

VOLUME="${OTEL_OUTPUT_VOLUME:-naas-dev_otel-output}"
# compose.dev.yaml の otel-output-init と同じイメージ
IMAGE="alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf"
MONTH_DAYS=30

die() { echo "measure.sh: エラー: $*" >&2; exit 1; }

check() {
  command -v python3 >/dev/null 2>&1 || die "python3 がありません"
  docker volume inspect "$VOLUME" >/dev/null 2>&1 || die "ボリューム $VOLUME がありません（make dev-up OTEL_ENABLED=true で Collector を起動してから）"
}

# 「信号 バイト 件数 ファイル名の一覧」を 3 行出す。回転したファイル（traces-<時刻>.jsonl）も足す
snapshot() {
  for sig in traces metrics logs; do
    files="$(docker run --rm -v "${VOLUME}:/v:ro" "${IMAGE}" sh -c "cd /v && ls ${sig}*.jsonl 2>/dev/null | tr '\\n' ',' || true")"
    docker run --rm -v "${VOLUME}:/v:ro" "${IMAGE}" sh -c "cat /v/${sig}*.jsonl 2>/dev/null || true" |
      python3 -c '
import json, sys
sig = sys.argv[1]
size = count = 0
for line in sys.stdin.buffer:
    size += len(line)
    try:
        d = json.loads(line)
    except ValueError:
        continue
    for r in d.get("resourceSpans", []):
        for s in r.get("scopeSpans", []):
            count += len(s.get("spans", []))
    for r in d.get("resourceMetrics", []):
        for s in r.get("scopeMetrics", []):
            for m in s.get("metrics", []):
                for kind in ("sum", "gauge", "histogram", "exponentialHistogram", "summary"):
                    count += len(m.get(kind, {}).get("dataPoints", []))
    for r in d.get("resourceLogs", []):
        for s in r.get("scopeLogs", []):
            count += len(s.get("logRecords", []))
print(sig, size, count, sys.argv[2] or "-")
' "${sig}" "${files}"
  done
}

# $1 前の snapshot、$2 後の snapshot。信号ごとの差と合計を出し、合計のバイトを最後の行（total=）に出す
diff_snap() {
  python3 -c '
import sys
def parse(s):
    out = {}
    for l in s.strip().splitlines():
        f = l.split()
        out[f[0]] = (int(f[1]), int(f[2]), set(x for x in f[3].split(",") if x and x != "-"))
    return out
a, b = parse(sys.argv[1]), parse(sys.argv[2])
for sig in ("traces", "metrics", "logs"):
    gone = a[sig][2] - b[sig][2]
    if gone:
        print("注意: 測っている間に %s の古いファイル（%s）が回転で消えたので、%s の差は正しくない。測り直す" % (sig, ", ".join(sorted(gone)), sig), file=sys.stderr)
unit = {"traces": "span", "metrics": "データポイント", "logs": "ログ"}
total = 0
for sig in ("traces", "metrics", "logs"):
    db, dc = b[sig][0] - a[sig][0], b[sig][1] - a[sig][1]
    total += db
    print("%-8s %12d バイト %8d %s" % (sig, db, dc, unit[sig]))
print("total=%d" % total)
' "$1" "$2"
}

cmd="${1:-}"
[ $# -gt 0 ] && shift
case "$cmd" in
  size)
    check
    snapshot
    ;;
  idle)
    check
    min="${1:-10}"
    case "$min" in ''|*[!0-9]*) die "分は整数で書いてください" ;; esac
    before="$(snapshot)"
    echo "何もしないで ${min} 分待ちます（画面や E2E を動かさない）"
    sleep $((min * 60))
    after="$(snapshot)"
    out="$(diff_snap "$before" "$after")"
    echo "$out" | grep -v '^total='
    total="$(echo "$out" | sed -n 's/^total=//p')"
    python3 -c 'import sys; t, m, d = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]); print("%d 分で %d バイト → 10 分あたり %d バイト、%d 日で %.2f GB" % (m, t, t * 10 // m, d, t * (d * 24 * 60 / m) / 1e9))' "$total" "$min" "$MONTH_DAYS"
    ;;
  during)
    check
    [ $# -gt 0 ] || die "測るコマンドを書いてください（例 measure.sh during make e2e）"
    before="$(snapshot)"
    rc=0
    "$@" || rc=$?
    echo "コマンドが終わりました（終了コード ${rc}）。送り終えるまで 30 秒待ちます"
    sleep 30
    after="$(snapshot)"
    diff_snap "$before" "$after" | sed -e 's/^total=/合計（バイト）: /'
    echo "注意: この間のメトリクス（ホストなど、何もしなくても出るもの）も入っている。idle の量と比べて差し引く"
    ;;
  estimate)
    [ $# -eq 3 ] || die "使い方: measure.sh estimate <idle の 10 分のバイト> <during のバイト> <1 日の回数>"
    python3 -c '
import sys
idle10, run, per_day = float(sys.argv[1]), float(sys.argv[2]), float(sys.argv[3])
days = int(sys.argv[4])
base = idle10 * 6 * 24 * days
use = run * per_day * days
total = base + use
print("何もしなくても出る量  %.2f GB / %d 日" % (base / 1e9, days))
print("利用のぶん            %.2f GB / %d 日（1 日 %g 回）" % (use / 1e9, days, per_day))
print("合計                  %.2f GB / 月（目安 10GB 以下。無料枠は 100GB）" % (total / 1e9))
if total > 10e9:
    print("10GB を超えています。メトリクスの数とラベルを減らす（docs/otel-design.md 8 章）")
' "$1" "$2" "$3" "$MONTH_DAYS"
    ;;
  *)
    sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//'
    exit 2
    ;;
esac
