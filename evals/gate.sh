#!/bin/sh
# evals/gate.sh — release gate: recall on BOTH eval sets + 10 feature probes.
# Usage: BASE=http://localhost:8091 EVAL_MIN_RECALL=0.8 evals/gate.sh
# CI spins up docker-compose.ci.yml first, then runs this against it.
set -eu
BASE="${BASE:-http://localhost:8091}"
MIN="${EVAL_MIN_RECALL:-0.8}"

recall_of() {
  # $1 = eval file; echoes "<hit> <denom> <ratio>" or fails
  OUT="$(go run evals/run.go -base "$BASE" -file "$1" 2>&1)"
  # Log to stderr: stdout is the machine-readable "<hit> <denom> <ratio>".
  echo "$OUT" >&2
  RECALL="$(printf '%s\n' "$OUT" | sed -n 's/.*recall \([0-9]*\)\/\([0-9]*\) = \([0-9.]*\).*/\1 \2 \3/p' | tail -1)"
  if [ -z "$RECALL" ]; then
    echo "gate: could not parse recall from harness output ($1)" >&2
    exit 1
  fi
  printf '%s' "$RECALL"
}

echo "gate: waiting for $BASE/api/v1/health (embedding ok)"
health_json() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsS "$BASE/api/v1/health" 2>/dev/null
  else
    wget -qO- "$BASE/api/v1/health" 2>/dev/null
  fi
}
READY=0
for _ in $(seq 1 60); do
  if health_json | grep -q '"embedding":"ok"'; then
    READY=1
    break
  fi
  sleep 5
done
if [ "$READY" != "1" ]; then
  echo "gate: server never became ready at $BASE" >&2
  exit 1
fi

FAIL=0
for F in evals/data/sample.jsonl evals/data/longmemeval_slice.jsonl; do
  echo "gate: running $F"
  R="$(recall_of "$F")"
  set -- $R
  echo "gate: $F recall $1/$2 = $3 (min $MIN)"
  # shellcheck disable=SC1102
  if ! awk -v r="$3" -v m="$MIN" 'BEGIN { exit !(r + 0 >= m + 0) }'; then
    echo "gate: $F recall $3 < min $MIN" >&2
    FAIL=1
  fi
done

echo "gate: running feature probes"
if ! python3 evals/probe_gate.py; then
  echo "gate: probe_gate.py failed" >&2
  FAIL=1
fi

if [ "$FAIL" = "1" ]; then
  echo "gate: FAIL" >&2
  exit 1
fi
echo "gate: PASS"
