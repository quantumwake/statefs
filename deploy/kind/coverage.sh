#!/usr/bin/env bash
# coverage.sh: the coverage of the running services on kind, merged with
# the unit tests' (make coverage-integration).
#
#   deploy/kind/coverage.sh                      # cluster statefs-cov on 127.0.0.1:8491
#   STATEFS_DEMO_NAME=x STATEFS_DEMO_PORT=8492 deploy/kind/coverage.sh
#   COVER_CHECKS="check trash" deploy/kind/coverage.sh   # fewer drills
#   KEEP=yes deploy/kind/coverage.sh             # leave the cluster up
#
# What it does, in order:
#   1. up.sh with STATEFS_DEMO_COVERAGE=yes: a NEW kind cluster whose
#      directory, query and member images are built with go build -cover;
#      their pods write coverage counters to .statefs/<name>/coverage/raw.
#   1b. directory_strategy.sh: upgrade the directory to Recreate with a
#      pod annotation, then back to the default. Each must succeed.
#      During Recreate, an old pod beside a new one fails the step.
#   2. the smoke drills named in COVER_CHECKS (default: check trash
#      accounts): check.py, trash_check.py, accounts_check.py.
#   3. scales every covered Deployment and StatefulSet to zero: a Go binary
#      writes its counters when it exits, so each pod must stop cleanly.
#   4. coverage/kind.txt from the counters; then, when coverage/unit.txt
#      exists (make coverage-unit), coverage/total.txt (both merged) and
#      coverage/total-packages.txt (every package).
#   5. down.sh, unless KEEP=yes.
#
# It only ever uses a cluster it creates: it refuses the demo's name
# (statefs-demo) and a cluster made without STATEFS_DEMO_COVERAGE, and every
# kubectl call is pinned to this cluster's own kubeconfig and context.
set -euo pipefail
cd "$(dirname "$0")/../.."

export STATEFS_DEMO_NAME="${STATEFS_DEMO_NAME:-statefs-cov}"
export STATEFS_DEMO_PORT="${STATEFS_DEMO_PORT:-8491}"
export STATEFS_DEMO_COVERAGE=yes
NAME=$STATEFS_DEMO_NAME
STATE=".statefs/$NAME"
OUT="${COVER_OUT:-coverage}"
CHECKS="${COVER_CHECKS:-check trash accounts}"

[ "$NAME" != statefs-demo ] || { echo "coverage.sh deletes its cluster when it is done; pick another name than statefs-demo" >&2; exit 1; }
for c in $CHECKS; do
  case "$c" in check|trash|accounts) ;; *) echo "COVER_CHECKS: unknown drill \"$c\" (check, trash, accounts)" >&2; exit 1 ;; esac
done
kubectl() { command kubectl --kubeconfig "$STATE/kubeconfig" --context "kind-$NAME" "$@"; }

# On a failure, what the cluster looked like, before it is deleted.
diagnose() {
  printf '\n== diagnostics (the run failed)\n'
  df -h . || true
  kubectl get pods -A -o wide || true
  kubectl get events -A --sort-by=.lastTimestamp | tail -n 40 || true
}

teardown() {
  local status=$?
  [ "$status" -eq 0 ] || diagnose
  [ "${KEEP:-no}" = yes ] && { echo "KEEP=yes: $NAME is still up (make down NAME=$NAME)"; return 0; }
  deploy/kind/down.sh || true
}
trap teardown EXIT

# 1. the cluster
STATEFS_DEMO_NEXT_STEPS=no deploy/kind/up.sh

# 1b. the directory strategy, on the cluster just installed
deploy/kind/directory_strategy.sh

# 2. the drills; a failure is reported, and the counters are still kept
failed=""
port=$(cat "$STATE/port")
for c in $CHECKS; do
  printf '\n== drill: %s\n' "$c"
  case "$c" in
    check)    deploy/kind/check.sh || failed="$failed $c" ;;
    trash)    "$STATE/venv/bin/python" -I deploy/kind/trash_check.py "$STATE" "$port" || failed="$failed $c" ;;
    # The demo's virtualenv (check.sh made it), with the client's keypair
    # extra: the sponsored-agent step needs the cryptography package.
    accounts) "$STATE/venv/bin/pip" install -q --disable-pip-version-check "./clients/python[keypair]" &&
                "$STATE/venv/bin/python" -I deploy/kind/accounts_check.py "$STATE" "$port" || failed="$failed $c" ;;
  esac
done

# 3. stop every covered workload cleanly: the counters are written on exit
printf '\n== stopping the covered services (their counters are written on exit)\n'
covered=$(kubectl get deployments,statefulsets -o json | python3 -I -c '
import json, sys
for item in json.load(sys.stdin)["items"]:
    vols = item["spec"]["template"]["spec"].get("volumes") or []
    if any(v.get("name") == "coverage" for v in vols):
        print(item["kind"].lower() + "/" + item["metadata"]["name"], item["spec"]["selector"]["matchLabels"]["app"])
')
[ -n "$covered" ] || { echo "no covered workloads in $NAME" >&2; exit 1; }
while read -r workload app; do
  kubectl scale "$workload" --replicas=0 >/dev/null
  kubectl wait --for=delete pod -l "app=$app" --timeout=180s >/dev/null
  echo "stopped $workload"
done <<< "$covered"

# 4. the profiles
mkdir -p "$OUT"
deploy/ci/coverage.sh covdata "$STATE/coverage/raw" "$OUT/kind.txt"
deploy/ci/coverage.sh report "$OUT/kind.txt" 0 > "$OUT/kind-packages.txt"
echo "kind (services alone): $(deploy/ci/coverage.sh total "$OUT/kind.txt")% -> $OUT/kind.txt"
if [ -f "$OUT/unit.txt" ]; then
  deploy/ci/coverage.sh merge "$OUT/total.txt" "$OUT/unit.txt" "$OUT/kind.txt"
  deploy/ci/coverage.sh report "$OUT/total.txt" 0 > "$OUT/total-packages.txt"
  echo "unit:                  $(deploy/ci/coverage.sh total "$OUT/unit.txt")%"
  echo "unit + kind:           $(deploy/ci/coverage.sh total "$OUT/total.txt")% -> $OUT/total.txt ($OUT/total-packages.txt per package)"
else
  echo "no $OUT/unit.txt: run make coverage-unit for the combined number"
fi

[ -z "$failed" ] || { echo "drills failed:$failed" >&2; exit 1; }
