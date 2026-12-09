#!/usr/bin/env bash
# down.sh — delete the demo's kind cluster and its local state.
#
#   deploy/kind/down.sh               # cluster "statefs-demo"
#   STATEFS_DEMO_NAME=mine deploy/kind/down.sh
#
# It only deletes a cluster this checkout created: one with a state folder
# under .statefs/. It never deletes a kind cluster it did not make.
set -euo pipefail
cd "$(dirname "$0")/../.."

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
case "$NAME" in ""|*[!a-z0-9-]*) echo "STATEFS_DEMO_NAME must be lowercase letters, digits and dashes" >&2; exit 1 ;; esac
STATE=".statefs/$NAME"

if [ ! -d "$STATE" ]; then
  echo "no demo named $NAME was created from this checkout ($STATE is missing); nothing deleted" >&2
  exit 1
fi

clusters=$(kind get clusters 2>/dev/null) || { echo "cannot list kind clusters (is docker running?); nothing deleted" >&2; exit 1; }
if printf '%s\n' "$clusters" | grep -qx "$NAME"; then
  kind delete cluster --name "$NAME" --kubeconfig "$STATE/kubeconfig"
fi
rm -rf "$STATE"
echo "deleted the $NAME cluster and $STATE"
