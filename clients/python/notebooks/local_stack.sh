#!/usr/bin/env bash
# local_stack.sh: a throwaway statefs on this machine for the notebooks.
#
#   ./local_stack.sh up                 build, then start Postgres, the directory,
#                                       one member and the query service
#   ./local_stack.sh enrol <name> [kind] enrol a keypair identity (kind: service,
#                                       agent or person; default service) and
#                                       print the env vars a notebook reads
#   ./local_stack.sh member             restart the member (after changing
#                                       STATEFS_LOCAL_MEMBER_HOST)
#   ./local_stack.sh down               stop the processes and remove the
#                                       Postgres container and the state folder
#
# What runs (clients reach it at 127.0.0.1):
#   Postgres 16      a docker container named statefs-notebooks-pg, 127.0.0.1:55871
#   the directory    go build ./cluster/cmd/statefs-node-cluster, port 28090
#   one member       go build ./node/cmd/statefs-member, port 28876 (feed 28877)
#   query service    go build ./query/cmd/statefs-query, port 28091
# The three Go services take no bind address, so they listen on every
# interface; the data plane refuses any request without a ticket.
#
# The directory routes clients to the member by the URL the member
# advertises, http://$STATEFS_LOCAL_MEMBER_HOST:28876 (default 127.0.0.1).
# A client in a container cannot reach the host's 127.0.0.1; for one, run
# `STATEFS_LOCAL_MEMBER_HOST=host.docker.internal ./local_stack.sh member`
# and give the container STATEFS_DIRECTORY=http://host.docker.internal:28090.
# Until you switch back, clients on the host cannot reach the member.
#
# A tenant named "demo" is created with an admin whose password is generated
# and kept in the state folder (.local-stack/secrets.env, mode 0600). Every
# secret is generated on the first `up` and is good for this machine only.
# Data-plane tickets are ON (the directory holds a vault key and the member
# requires tickets), so the notebooks exercise the same signed path a real
# deployment uses.
#
# Needs: go, docker, openssl, curl, and a python3 with statefs-client[keypair]
# installed for `enrol` (PYTHON=/path/to/python to pick one).
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
STATE="${STATEFS_LOCAL_STATE:-$HERE/.local-stack}"
PG_NAME="${STATEFS_LOCAL_PG:-statefs-notebooks-pg}"
PG_PORT=55871
DIR_PORT=28090
MEMBER_PORT=28876
FEED_PORT=28877
QUERY_PORT=28091
DIRECTORY="http://127.0.0.1:$DIR_PORT"
PYTHON="${PYTHON:-python3}"
MEMBER_HOST="${STATEFS_LOCAL_MEMBER_HOST:-127.0.0.1}"

need() { command -v "$1" >/dev/null 2>&1 || { echo "missing: $1" >&2; exit 1; }; }

wait_for() {
  local what="$1"; shift
  for _ in $(seq 1 60); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 1
  done
  echo "timed out waiting for $what (logs in $STATE/logs)" >&2
  exit 1
}

secrets() {
  mkdir -p "$STATE"
  if [ ! -f "$STATE/secrets.env" ]; then
    umask 077
    {
      for k in REGISTER_TOKEN JWT_SECRET VAULT_SECRET SERVICE_TOKEN PG_PASSWORD ADMIN_PASSWORD; do
        echo "$k=$(openssl rand -hex 24)"
      done
    } > "$STATE/secrets.env"
  fi
  # shellcheck disable=SC1091
  . "$STATE/secrets.env"
}

start() {
  local name="$1"; shift
  if [ -f "$STATE/$name.pid" ] && kill -0 "$(cat "$STATE/$name.pid")" 2>/dev/null; then
    echo "$name already running"
    return
  fi
  # "$1" is the binary, the rest are its VAR=value settings.
  local bin="$1"; shift
  nohup env "$@" "$bin" > "$STATE/logs/$name.log" 2>&1 &
  echo $! > "$STATE/$name.pid"
}

start_member() {
  : > "$STATE/logs/member.log"
  start member "$STATE/bin/member" DIRECTORY_URL="$DIRECTORY" GROUP_ID=group-a INSTANCE_ID=m1 \
    BASE_URL="http://$MEMBER_HOST:$MEMBER_PORT" ADVERTISE_HOST=127.0.0.1 \
    HTTP_PORT=$MEMBER_PORT FEED_PORT=$FEED_PORT DATA_DIR="$STATE/data" \
    CLUSTER_TOKEN="$REGISTER_TOKEN" MEMBER_REQUIRE_TICKETS=true COMPACTION_INTERVAL=30s
}

restart_member() {
  secrets
  if [ -f "$STATE/member.pid" ]; then
    kill "$(cat "$STATE/member.pid")" 2>/dev/null || true
    rm -f "$STATE/member.pid"
    sleep 1
  fi
  start_member
  wait_for "a leader for group-a" sh -c "grep -q 'leading' '$STATE/logs/member.log'"
  echo "member advertises http://$MEMBER_HOST:$MEMBER_PORT"
}

up() {
  need go; need docker; need openssl; need curl
  secrets
  mkdir -p "$STATE/bin" "$STATE/logs" "$STATE/data" "$STATE/query-cache"

  echo "building the directory, member and query service"
  (cd "$REPO" && go build -o "$STATE/bin/directory" ./cluster/cmd/statefs-node-cluster)
  (cd "$REPO" && go build -o "$STATE/bin/member" ./node/cmd/statefs-member)
  (cd "$REPO/query" && go build -o "$STATE/bin/query" ./cmd/statefs-query)

  if ! docker inspect "$PG_NAME" >/dev/null 2>&1; then
    docker run -d --name "$PG_NAME" -e POSTGRES_PASSWORD="$PG_PASSWORD" -e POSTGRES_DB=statefs \
      -p "127.0.0.1:$PG_PORT:5432" postgres:16-alpine >/dev/null
  fi
  docker start "$PG_NAME" >/dev/null
  wait_for "Postgres" docker exec "$PG_NAME" pg_isready -U postgres -d statefs

  start directory "$STATE/bin/directory" PORT=$DIR_PORT \
    DSN="host=127.0.0.1 port=$PG_PORT user=postgres password=$PG_PASSWORD dbname=statefs sslmode=disable" \
    CLUSTER_REGISTER_TOKEN="$REGISTER_TOKEN" CLUSTER_READ_TOKEN="$REGISTER_TOKEN" \
    AUTH_JWT_SECRET="$JWT_SECRET" AUTH_USERS='[]' CLUSTER_VAULT_SECRET="$VAULT_SECRET" \
    CLUSTER_SERVICE_TOKEN="$SERVICE_TOKEN" QUERY_URL_PATTERN="http://127.0.0.1:$QUERY_PORT" \
    CLUSTER_ALLOW_PRIVATE_NODES=true PUBLIC_URL="$DIRECTORY" SWEEP_INTERVAL=2s
  wait_for "the directory" curl -fsS "$DIRECTORY/api/v1/version"

  start_member

  start query "$STATE/bin/query" PORT=$QUERY_PORT DIRECTORY_URL="$DIRECTORY" \
    CLUSTER_TOKEN="$SERVICE_TOKEN" QUERY_CACHE_DIR="$STATE/query-cache"
  wait_for "the query service" curl -fsS "http://127.0.0.1:$QUERY_PORT/health"

  # The member is ready once the directory routes to a leader.
  wait_for "a leader for group-a" sh -c "grep -q 'leading' '$STATE/logs/member.log'"

  local code
  code=$(curl -sS -o "$STATE/tenant.json" -w '%{http_code}' \
    -H "X-Cluster-Token: $REGISTER_TOKEN" -H 'Content-Type: application/json' \
    -X POST "$DIRECTORY/api/v1/cluster/tenants" \
    --data "{\"slug\":\"demo\",\"display_name\":\"Demo\",\"admin\":{\"username\":\"admin\",\"password\":\"$ADMIN_PASSWORD\"}}")
  case "$code" in
    200|201) echo "created tenant demo" ;;
    409)
      if grep -q existing_identity_password "$STATE/tenant.json"; then
        echo "an identity named \"admin\" exists already, so tenant demo was not created" >&2; exit 1
      fi
      echo "tenant demo already exists" ;;
    *)       echo "creating the demo tenant failed (HTTP $code)" >&2; exit 1 ;;
  esac

  echo "statefs is up: directory $DIRECTORY"
  echo "next: $0 enrol notebook-dev"
}

enrol() {
  local name="${1:?usage: $0 enrol <name> [kind]}" kind="${2:-service}"
  secrets
  local key="$STATE/$name.identity"
  ADMIN_PASSWORD="$ADMIN_PASSWORD" "$PYTHON" -I - "$DIRECTORY" "$name" "$kind" "$key" <<'PY'
"""Enrol a keypair identity: the admin adds the member and mints a
single-use enrollment token; this machine generates the key and redeems
the token with the PUBLIC key. The private key never leaves the file."""
import os, sys
from statefs_client import Client
from statefs_client.credentials import IdentityFile

directory, name, kind, out = sys.argv[1:5]
admin = Client(directory, username="admin", password=os.environ["ADMIN_PASSWORD"], tenant="demo")
r = admin._request("POST", directory, "/api/v1/tenant/members", json={"username": name, "kind": kind})
if r.status_code not in (200, 201, 409):
    sys.exit(f"adding member {name} failed: HTTP {r.status_code} {r.text[:200]}")

token = admin._json(admin._request("POST", directory, "/api/v1/tenant/enroll-tokens", json={"username": name}))["token"]
identity = IdentityFile.generate(name)
identity.write(out)
Client(directory).redeem(token, identity, label="local-stack")
print(f"enrolled {name} ({kind}); key file {out}")
PY
  echo
  echo "export STATEFS_DIRECTORY=$DIRECTORY"
  echo "export STATEFS_KEY_FILE=$key"
}

down() {
  for p in query member directory; do
    if [ -f "$STATE/$p.pid" ]; then
      kill "$(cat "$STATE/$p.pid")" 2>/dev/null || true
      rm -f "$STATE/$p.pid"
    fi
  done
  docker rm -f "$PG_NAME" >/dev/null 2>&1 || true
  rm -rf "$STATE"
  echo "stopped; removed $PG_NAME and $STATE"
}

case "${1:-}" in
  up)    up ;;
  enrol) shift; enrol "$@" ;;
  member) restart_member ;;
  down)  down ;;
  *)     sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac
