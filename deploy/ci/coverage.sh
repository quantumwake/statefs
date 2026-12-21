#!/usr/bin/env bash
# coverage.sh: one coverage number for statefs, from every run that executes
# its code: the unit and integration tests of every Go module, and the
# running services of a kind cluster (deploy/kind/coverage.sh).
#
#   deploy/ci/coverage.sh unit    [out]          every module's tests -> one profile (default coverage/unit.txt)
#   deploy/ci/coverage.sh covdata <dir> <out>    binary counters (GOCOVERDIR) -> a profile
#   deploy/ci/coverage.sh merge   <out> <in>...  profiles -> one profile (the counts add)
#   deploy/ci/coverage.sh report  <profile> [n]  the total, then the n packages with most statements uncovered
#   deploy/ci/coverage.sh total   <profile>      the total only, as a number (74.2)
#
# unit runs each module's tests with -coverpkg set to every package of every
# module, so a test counts for each package it runs, not only for its own:
# the node tests that drive the engine count for pkg/engine. GOTESTFLAGS
# adds flags (CI: -race). The Postgres-backed tests run when TEST_PG_DSN is
# set and skip otherwise. The S3 integration tests (build tag integration,
# pkg/tier and pkg/engine) run when COVER_S3_ENDPOINT and COVER_S3_BUCKET
# name an S3 store (CI: a SeaweedFS container); only that one go test sees
# them, as AWS_*.
#
# Every profile is a text profile ("mode: atomic", then one line per block:
# file:start,end statements count). The same block from two runs adds up.
# Generated code (a "// Code generated ... DO NOT EDIT." file: the protobuf
# stubs) is left out of unit and covdata profiles; COVER_GENERATED=keep
# keeps it.
set -euo pipefail
cd "$(dirname "$0")/../.."

MODULES="${MODULES:-. coord replication stats cluster node cli query}"

# merge <out> <in>...: one profile from many. A block seen twice keeps one
# line with the counts added; the order is the order first seen.
merge() {
  local out=$1; shift
  [ $# -gt 0 ] || { echo "merge: no input profiles" >&2; exit 1; }
  mkdir -p "$(dirname "$out")"
  awk '
    /^mode:/ { next }
    NF == 3 {
      k = $1 " " $2
      if (!(k in n)) { order[++len] = k }
      n[k] += $3
    }
    END {
      print "mode: atomic"
      for (i = 1; i <= len; i++) print order[i], n[order[i]]
    }' "$@" > "$out.tmp"
  mv "$out.tmp" "$out"
}

# strip_generated <profile>: drop the blocks of generated files, in place.
strip_generated() {
  [ "${COVER_GENERATED:-}" = keep ] && return 0
  local list
  list=$(grep -rlE '^// Code generated .* DO NOT EDIT\.$' --include='*.go' . | sed 's#^\./##' | grep -v '^demos/' || true)
  [ -n "$list" ] || return 0
  printf '%s\n' "$list" | awk '
    NR == FNR { gen["github.com/quantumwake/statefs/" $0] = 1; next }
    /^mode:/ { print; next }
    { f = $1; sub(/:.*/, "", f); if (!(f in gen)) print }' - "$1" > "$1.tmp"
  mv "$1.tmp" "$1"
}

# total <profile>: covered statements over all statements, one decimal.
total() {
  awk 'NR > 1 && NF == 3 { t += $2; if ($3 > 0) c += $2 } END { printf "%.1f\n", t ? 100 * c / t : 0 }' "$1"
}

# report <profile> [n]: the total, then a table of the n packages with the
# most statements left uncovered (all of them with n = 0).
report() {
  local profile=$1 n=${2:-20}
  local T C
  T=$(awk 'NR > 1 && NF == 3 { t += $2 } END { print t + 0 }' "$profile")
  C=$(awk 'NR > 1 && NF == 3 && $3 > 0 { c += $2 } END { print c + 0 }' "$profile")
  printf 'total: %s%% of %s statements (%s covered)\n\n' "$(total "$profile")" "$T" "$C"
  printf '%-48s %10s %8s %9s\n' package statements covered uncovered
  awk '
    NR > 1 && NF == 3 {
      f = $1; sub(/:.*/, "", f); p = f; sub(/\/[^\/]*$/, "", p)
      sub(/^github\.com\/quantumwake\/statefs\/?/, "", p); if (p == "") p = "."
      t[p] += $2
      if ($3 > 0) c[p] += $2
    }
    END { for (p in t) printf "%d %s %d %.1f\n", t[p] - c[p], p, t[p], 100 * c[p] / t[p] }' "$profile" |
    sort -rn |
    awk -v n="$n" 'n == 0 || NR <= n { printf "%-48s %10d %7.1f%% %9d\n", $2, $3, $4, $1 }'
}

# unit [out]: every module's tests, each with -coverpkg over every package.
unit() {
  local out=${1:-coverage/unit.txt}
  mkdir -p "$(dirname "$out")"
  local dir
  dir="$(cd "$(dirname "$out")" && pwd)/unit"
  rm -rf "$dir" && mkdir -p "$dir"
  # One pattern names every statefs package in the workspace (go.work):
  # a test binary instruments the ones it links. Packages no test links
  # still count, at 0%, through their own module's ./... run.
  local pkgs=github.com/quantumwake/statefs/... m
  for m in $MODULES; do
    echo "== $m"
    # go test names every -coverpkg package on each "ok" line; the sed
    # keeps the lines readable. pipefail keeps a failed test failing.
    # 40m is a reserve. Tests hash passwords at the minimum bcrypt cost.
    # shellcheck disable=SC2086 # GOTESTFLAGS is a list of flags
    (cd "$m" && go test ${GOTESTFLAGS:-} -covermode=atomic -coverpkg="$pkgs" \
      -coverprofile="$dir/$(echo "$m" | tr './' '__').out" -timeout 40m ./... 2>&1) |
      sed -E 's/ of statements in .*/ of all statefs statements/' || exit 1
  done
  s3_integration "$dir/s3.out" "$pkgs"
  merge "$out" "$dir"/*.out
  strip_generated "$out"
  echo "unit: $(total "$out")% -> $out"
}

# s3_integration <out> <coverpkg>: the S3 integration tests, when
# COVER_S3_ENDPOINT and COVER_S3_BUCKET are set. Only the tests that talk
# to S3 run (-run): the same build tag also holds the stress and
# million-row benchmarks.
s3_integration() {
  [ -n "${COVER_S3_ENDPOINT:-}" ] && [ -n "${COVER_S3_BUCKET:-}" ] || { echo "== S3 integration tests: skipped (no COVER_S3_ENDPOINT)"; return 0; }
  echo "== S3 integration tests ($COVER_S3_ENDPOINT)"
  # shellcheck disable=SC2086 # GOTESTFLAGS is a list of flags
  (AWS_ENDPOINT_URL=$COVER_S3_ENDPOINT AWS_BUCKET_NAME=$COVER_S3_BUCKET \
    AWS_ACCESS_KEY_ID=${COVER_S3_ACCESS_KEY:-statefs} AWS_SECRET_ACCESS_KEY=${COVER_S3_SECRET_KEY:-statefs} \
    go test ${GOTESTFLAGS:-} -tags=integration -run '^(TestIntegration|TestS3)' -covermode=atomic -coverpkg="$2" \
      -coverprofile="$1" -timeout 40m ./pkg/tier/ ./pkg/engine/ 2>&1) |
    sed -E 's/ of statements in .*/ of all statefs statements/' || exit 1
}

# covdata <dir> <out>: the counters a -cover binary wrote, as a profile.
covdata() {
  local dir=$1 out=$2
  ls "$dir"/covmeta.* >/dev/null 2>&1 || { echo "covdata: no coverage counters in $dir" >&2; exit 1; }
  mkdir -p "$(dirname "$out")"
  go tool covdata textfmt -i="$dir" -o="$out.raw"
  merge "$out" "$out.raw"
  rm -f "$out.raw"
  strip_generated "$out"
}

cmd=${1:-}; [ $# -gt 0 ] && shift
case "$cmd" in
  unit)    unit "$@" ;;
  covdata) [ $# -eq 2 ] || { echo "usage: coverage.sh covdata <dir> <out>" >&2; exit 2; }; covdata "$@" ;;
  merge)   [ $# -ge 2 ] || { echo "usage: coverage.sh merge <out> <in>..." >&2; exit 2; }; merge "$@" ;;
  report)  [ $# -ge 1 ] || { echo "usage: coverage.sh report <profile> [n]" >&2; exit 2; }; report "$@" ;;
  total)   [ $# -eq 1 ] || { echo "usage: coverage.sh total <profile>" >&2; exit 2; }; total "$1" ;;
  *) sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
