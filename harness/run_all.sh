#!/bin/sh
# Runs the whole harness against a running stack.
#   Local:   cd harness && ./run_all.sh            (needs python3 and go)
#   Docker:  docker compose --profile harness run --rm harness
# Env: LB_URL (default http://localhost:8080), REPLICA_URLS (default
# http://localhost:8081,http://localhost:8082), LOAD_SECONDS (default 60).
set -u
cd "$(dirname "$0")"
LOAD_SECONDS="${LOAD_SECONDS:-60}"
fail=0
step() { echo; echo "=================== $1 ==================="; }

step "waiting for replicas"
python3 -c 'import common; common.wait_ready([common.LB] + common.REPLICAS)' || exit 1

step "golden pack: oracle check of the hand-computed totals"
python3 golden/build_golden.py || fail=1

step "golden pack against the service + determinism x1000"
python3 run_golden.py || fail=1

step "invariants: customer limits under concurrency, idempotency, returns, replay"
python3 check_invariants.py || fail=1

step "load: 500 rules, 30-line carts, 200 rps, publish mid-load, replay 200"
python3 gen_data.py || fail=1
if command -v loadgen >/dev/null 2>&1; then
  loadgen -data out -rps 200 -duration "${LOAD_SECONDS}s" > out/load_report.txt 2>&1; rc=$?
else
  go -C loadgen run . -data ../out -rps 200 -duration "${LOAD_SECONDS}s" > out/load_report.txt 2>&1; rc=$?
fi
cat out/load_report.txt
[ "$rc" = 0 ] || fail=1

echo
if [ "$fail" = 0 ]; then echo "HARNESS RESULT: ALL PASSED"; else echo "HARNESS RESULT: FAILURES (see above)"; fi
exit $fail
