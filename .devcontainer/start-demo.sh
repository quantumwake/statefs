#!/usr/bin/env bash
# start-demo.sh: start the kind demo when the dev container starts.
#
#   first start          make install (about ten minutes: it builds the images)
#   later starts         start the stopped kind node again; nothing is rebuilt
#   STATEFS_DEVCONTAINER_DEMO=off   do nothing (set it as a Codespaces secret
#                        or in containerEnv to keep the container light)
#   STATEFS_DEVCONTAINER_PRUNE=no   keep the image build cache after the
#                        first install (faster rebuilds, about 6 GB more disk)
#
# The output also goes to .statefs/devcontainer.log. make install runs again
# on the next start until it succeeds once (every step is safe to re-run).
# It works only on the demo's own kubeconfig (.statefs/<name>/kubeconfig),
# like every deploy/kind script.
set -euo pipefail
cd "$(dirname "$0")/.."

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
PORT="${STATEFS_DEMO_PORT:-8480}"
STATE=".statefs/$NAME"
mkdir -p .statefs
chmod 700 .statefs
exec > >(tee -a .statefs/devcontainer.log) 2>&1
echo "== start-demo $(date -u +%Y-%m-%dT%H:%M:%SZ)"

if [ "${STATEFS_DEVCONTAINER_DEMO:-on}" = off ]; then
  echo "STATEFS_DEVCONTAINER_DEMO=off: the demo is not started. Run: make install"
  exit 0
fi

# Tools in this container (the CLIs, curl, the Python client) resolve the
# demo's names here. Docker rewrites /etc/hosts when the container starts,
# so this runs on every start. It changes only this container's file.
hosts="start directory home query console idp group-a-0 group-a-1"
for h in $hosts; do
  grep -q "[[:space:]]$h.statefs.localhost\$" /etc/hosts 2>/dev/null ||
    echo "127.0.0.1 $h.statefs.localhost" | sudo tee -a /etc/hosts >/dev/null
done

# docker-in-docker starts its daemon with the container; wait for it.
for _ in $(seq 60); do docker info >/dev/null 2>&1 && break; sleep 2; done
docker info >/dev/null 2>&1 || { echo "docker is not running in this container" >&2; exit 1; }

if [ -f "$STATE/devcontainer-installed" ] && kind get clusters 2>/dev/null | grep -qx "$NAME"; then
  echo "restarting the $NAME kind node"
  docker start "$NAME-control-plane" >/dev/null
  kind get kubeconfig --name "$NAME" > "$STATE/kubeconfig"
  chmod 600 "$STATE/kubeconfig"
  k() { kubectl --kubeconfig "$STATE/kubeconfig" --context "kind-$NAME" "$@"; }
  for _ in $(seq 60); do k get --raw /readyz >/dev/null 2>&1 && break; sleep 2; done
  # The directory restarts a few times until cluster DNS and Postgres are
  # back (about a minute); wait for every pod before saying it is up.
  echo "waiting for every pod to be ready"
  k wait --for=condition=Ready pod --all --all-namespaces \
    --field-selector=status.phase!=Succeeded --timeout=600s >/dev/null
  echo "every pod is ready; group-a can need about a minute more to choose its primary"
else
  make install
  touch "$STATE/devcontainer-installed"
  # The image build cache is about 6 GB, and a codespace pays for its disk.
  # kind keeps its own copy of the images, so the demo does not need it.
  # STATEFS_DEVCONTAINER_PRUNE=no keeps it, for fast rebuilds.
  if [ "${STATEFS_DEVCONTAINER_PRUNE:-yes}" != no ]; then
    docker builder prune -af >/dev/null
    echo "removed the image build cache (STATEFS_DEVCONTAINER_PRUNE=no keeps it)"
  fi
fi

cat <<EOF

== statefs demo is up in this container, on port $PORT.
Open it from YOUR machine: forward port $PORT to local port $PORT, then
browse to http://start.statefs.localhost:$PORT (the start page: every link
and command), or http://home.statefs.localhost:$PORT (the home portal)
  VS Code desktop: the Ports view forwards $PORT for you.
  Browser only:    run on your machine: gh codespace ports forward $PORT:$PORT
Passwords: make show PASSWORDS=1    Log: .statefs/devcontainer.log
EOF
