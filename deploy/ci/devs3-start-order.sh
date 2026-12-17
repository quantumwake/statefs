#!/bin/sh
# The S3 stand-in's bucket loop must finish when its parts start in the
# order that made it hang (deploy/charts/statefs/files/dev-s3-mkbucket.sh):
# master leader, then the filer, then the loop's first `weed shell`, and
# only then the volume server. With SeaweedFS 3.97 that shell waits for
# ever; the loop's time limit ends it.
#
#   deploy/ci/devs3-start-order.sh                 the chart's image, in Docker
#   WEED=/path/to/weed deploy/ci/devs3-start-order.sh
#                                                  a local weed binary, on 127.0.0.1
#   SHELL_TIMEOUT=off ...                          the loop with no time limit:
#                                                  this check must then FAIL
#
# Exit 0: the bucket exists and the loop marked itself ready. Exit 1: it
# did not within READY_WAIT seconds (default 90). It binds 127.0.0.1 only
# (ports 9333, 19333, 8888, 18888, 8080, 18080) and deletes its folder.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
loop="$root/deploy/charts/statefs/files/dev-s3-mkbucket.sh"
SHELL_TIMEOUT="${SHELL_TIMEOUT:-10}"
READY_WAIT="${READY_WAIT:-90}"

if [ -z "${WEED:-}" ]; then
  image=$(sed -n 's/^  image: *\(chrislusf\/seaweedfs:[^ ]*\).*/\1/p' "$root/deploy/charts/statefs/values.yaml" | head -1)
  [ -n "$image" ] || { echo "FAIL: no devS3.image in values.yaml" >&2; exit 1; }
  echo "== in $image"
  exec docker run --rm -v "$root:/src:ro" -e WEED=/usr/bin/weed \
    -e SHELL_TIMEOUT="$SHELL_TIMEOUT" -e READY_WAIT="$READY_WAIT" \
    --entrypoint /bin/sh "$image" /src/deploy/ci/devs3-start-order.sh
fi

PATH="$(dirname "$WEED"):$PATH"
export PATH
work=$(mktemp -d "${TMPDIR:-/tmp}/devs3-order.XXXXXX")
pids=""
cleanup() {
  for p in $pids; do kill "$p" 2>/dev/null || true; done
  # The loop's shells are its children; the loop is gone, so are they.
  pkill -KILL -f "weed shell -master=localhost:9333" 2>/dev/null || true
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT INT TERM
cd "$work"
mkdir m f v

# wait_for <file> <text> <seconds>
wait_for() {
  i=0
  while ! grep -q "$2" "$1" 2>/dev/null; do
    i=$((i + 1))
    [ "$i" -le $(($3 * 2)) ] || { echo "FAIL: no \"$2\" in $1 after $3 s" >&2; tail -20 "$1" >&2; exit 1; }
    sleep 0.5
  done
}

ip="-ip=127.0.0.1 -ip.bind=127.0.0.1"
echo "== master"
weed master $ip -port=9333 -mdir=m >m.log 2>&1 & pids="$pids $!"
wait_for m.log 'becomes leader' 60
echo "== filer, no volume server yet"
weed filer $ip -port=8888 -master=127.0.0.1:9333 -defaultStoreDir=f >f.log 2>&1 & pids="$pids $!"
wait_for m.log 'client .filer@' 60

echo "== the chart's bucket loop (time limit per shell call: $SHELL_TIMEOUT)"
BUCKET=statefs MASTER=localhost:9333 READY_FILE="$work/ready" SHELL_TIMEOUT="$SHELL_TIMEOUT" \
  sh "$loop" >loop.log 2>&1 & pids="$pids $!"
wait_for m.log 'client .adminShell@' 30
sleep 3 # the shell now waits for the master's first message

echo "== volume server joins"
weed volume $ip -port=8080 -mserver=127.0.0.1:9333 -dir=v >v.log 2>&1 & pids="$pids $!"
wait_for m.log 'added volume server' 30

i=0
while [ ! -f "$work/ready" ]; do
  i=$((i + 1))
  if [ "$i" -gt "$READY_WAIT" ]; then
    echo "FAIL: the bucket loop is not ready ${READY_WAIT} s after the volume server joined" >&2
    echo "-- loop.log" >&2; tail -5 loop.log >&2
    echo "-- master: shell clients" >&2; grep -E 'client .adminShell' m.log | tail -6 >&2
    exit 1
  fi
  sleep 1
done
echo "PASS: bucket ready ${i} s after the volume server joined"
