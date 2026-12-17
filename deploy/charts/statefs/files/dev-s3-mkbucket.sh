#!/bin/sh
# LOCAL DEVELOPMENT ONLY. The mkbucket container of the S3 stand-in
# (templates/dev-s3.yaml): create the bucket, then mark the container
# ready and idle. deploy/ci/devs3-start-order.sh runs this same file.
#
# Every `weed shell` call has a time limit. SeaweedFS 3.97 has a shell
# that waits forever for the master's first message. That happens when
# the shell connects after the filer has joined but before a volume
# server has: a volume server that joins later does not free it
# (seaweedfs/seaweedfs#7710, fixed in 4.03). A new shell started after
# the volume server joined answers at once, so killing the call and
# trying again ends the wait.
#
#   BUCKET          the bucket to create (required)
#   MASTER          the master, default localhost:9333
#   READY_FILE      made once the bucket exists, default /tmp/bucket-ready
#   SHELL_TIMEOUT   seconds for one shell call, default 20; "off" removes
#                   the limit (only so the check can show the hang)
set -u
: "${BUCKET:?set BUCKET}"
MASTER="${MASTER:-localhost:9333}"
READY_FILE="${READY_FILE:-/tmp/bucket-ready}"
SHELL_TIMEOUT="${SHELL_TIMEOUT:-20}"

weed_shell() {
  if [ "$SHELL_TIMEOUT" = off ]; then
    weed shell -master="$MASTER"
  else
    timeout -s KILL "$SHELL_TIMEOUT" weed shell -master="$MASTER"
  fi
}

# Creating an existing bucket is reported and the loop goes on.
until echo "s3.bucket.list" | weed_shell 2>/dev/null | grep -q "$BUCKET"; do
  echo "s3.bucket.create -name $BUCKET" | weed_shell >/dev/null 2>&1
  sleep 2
done
echo "bucket $BUCKET ready"
touch "$READY_FILE"
while true; do sleep 3600; done
