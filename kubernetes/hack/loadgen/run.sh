#!/bin/bash
# Runs a series of the one worker's benchmark
# (docs/misc/2026-12-11-one-worker-work-plan.md) on the bench of
# bench.sh, with the controller of this worktree: builds the programs,
# brings the bench up or keeps the one that runs, starts the controller
# and the fake nodes on an empty namespace, runs loadgen, stops them and
# prints analyze.py's tables. Needs go and python3.
#
#   hack/loadgen/run.sh <out-dir> <series> [repeats]
#
# Each repeat writes <out-dir>/<series>-<n>/, n the next free number (a
# POP or RATES other than the series' own names it after them, below):
# loadgen's rows (sandboxes.csv, metrics.jsonl, meta.json), its progress,
# the controller's log, the commit (commit) and the tables (summary.txt).
#
#   W1  creates at 5, 10, 20, 40 a second, 60 s each, from empty, no
#       deletes; it stops 5 minutes after the last step, drained or not
#   W2  POP (60) running sandboxes, all deleted at once; meanwhile a create
#       every 5 s until the last is gone, at least 60 s
#   W3  the same with POP (60) paused sandboxes
#   W4  a create a second for 5 minutes, each deleted when the watch sees
#       it Ready; the run stops at the end of the 5 minutes
#   W5  POP (2000) running sandboxes, 30 s quiet, then creates at 5 a
#       second for 60 s
#   W0  the control of W2: POP (60) running sandboxes, 30 s quiet, a
#       create every 5 s for 60 s, nothing deleted
#
# Environment: as bench.sh (LOADTEST_DIR, KUBEBUILDER_ASSETS, NODES, ...),
# POP for the population of W0, W2, W3 and W5, and RATES for W1's rates
# (W1r<rates> then, 7,8 makes W1r7-8). Afterwards the bench
# runs on, without controller and nodes; bench.sh down ends it.
set -euo pipefail
out=${1:?usage: run.sh <out-dir> <series> [repeats]}
series=${2:?usage: run.sh <out-dir> <series> [repeats]}
repeats=${3:-1}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
dir=${LOADTEST_DIR:-/tmp/feos-loadtest}
export LOADTEST_DIR=$dir
base=${PORT_BASE:-21000}

case $series in
W0) args=(-pop "${POP:-60}" -pop-rate 10 -pop-phase Running -quiet 30s -rates 0.2 -step 60s -delete none -settle 10m) ;;
W1) args=(-rates "${RATES:-5,10,20,40}" -step 60s -delete none -settle 5m) ;;
W2) args=(-pop "${POP:-60}" -pop-rate 10 -pop-phase Running -pop-delete -rates 0.2 -step 60s -until-pop-gone -delete none -settle 15m) ;;
W3) args=(-pop "${POP:-60}" -pop-rate 10 -pop-phase Paused -pop-pause-after 2s -pop-delete -rates 0.2 -step 60s -until-pop-gone -delete none -settle 10m) ;;
W4) args=(-rates 1 -step 300s -delete ready -settle 0) ;;
W5) args=(-pop "${POP:-2000}" -pop-rate 15 -pop-phase Running -quiet 30s -rates 5 -step 60s -delete none -settle 15m) ;;
*) echo "series: W0, W1, W2, W3, W4 or W5, not $series" >&2; exit 2 ;;
esac

# A population other than the series' own is a series of its own.
case $series in
W0 | W2 | W3) own=60 ;;
W5) own=2000 ;;
*) own= ;;
esac
label=$series
if [ -n "${POP:-}" ] && [ -n "$own" ] && [ "$POP" != "$own" ]; then
  label=${series}p$POP
fi
if [ "$series" = W1 ] && [ -n "${RATES:-}" ] && [ "$RATES" != 5,10,20,40 ]; then
  label=W1r${RATES//,/-}
fi

"$here/bench.sh" build
"$here/bench.sh" up
trap '"$here/bench.sh" stop' EXIT
export KUBECONFIG=$dir/bench/kubeconfig
for _ in $(seq 1 "$repeats"); do
  n=1
  while [ -e "$out/$label-$n" ]; do n=$((n + 1)); done
  d=$out/$label-$n
  mkdir -p "$d"
  echo "== $label-$n: $d"
  "$here/bench.sh" start
  bench_pid=$(cat "$dir/run/bench.pid")
  pids=(-pid "controller=$(cat "$dir/run/controller.pid")")
  for c in $(pgrep -P "$bench_pid"); do
    case $(cat "/proc/$c/comm") in
    etcd) pids+=(-pid "etcd=$c") ;;
    kube-apiserver) pids+=(-pid "apiserver=$c") ;;
    esac
  done
  for i in $(seq 0 $((${NODES:-10} - 1))); do
    f=$dir/run/$(printf 'bench-node-%02d' "$i").pid
    [ -f "$f" ] && pids+=(-pid "$(printf 'node%02d' "$i")=$(cat "$f")")
  done
  { git -C "$root" rev-parse HEAD; git -C "$root" status --short -- kubernetes go | head -20; } >"$d/commit"
  printf '%s\n' "${CTRL_ARGS:-}" >"$d/ctrl-args"
  "$dir/bin/loadgen" -out "$d" -series "$label" -image "$(cat "$dir/bench/image")" -prefix "$(echo "$series" | tr 'A-Z' 'a-z')" \
    -metrics "http://127.0.0.1:$((base + 80))/metrics" "${pids[@]}" "${args[@]}" 2> >(tee "$d/progress.log" >&2)
  "$here/bench.sh" stop
  cp "$dir/run/controller.log" "$d/controller.log"
  cp "$dir/run/bench-node-00.log" "$d/node-00.log" 2>/dev/null || true
  python3 "$here/analyze.py" "$d" | tee "$d/summary.txt"
done
