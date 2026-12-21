#!/usr/bin/env bash
# directory_strategy.sh: the directory chart's strategy, on a cluster
# deploy/kind/up.sh already installed with the default.
#
#   1. Upgrade with directory.strategy=Recreate.
#   2. Upgrade again with the strategy left empty, which is the default.
#
# Each upgrade must succeed. After the second, the directory Deployment's
# strategy is RollingUpdate, and its running pods share one template.
# An old pod still running beside a new one fails the step.
#
# The install is the cluster up.sh made. This script does not create one
# and does not delete one. helm and kubectl are pinned to that cluster's
# kubeconfig and context. They do not read the ambient context.
#
#   STATEFS_DEMO_NAME=statefs-cov deploy/kind/directory_strategy.sh
set -euo pipefail
cd "$(dirname "$0")/../.."

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
case "$NAME" in ""|*[!a-z0-9-]*) echo "STATEFS_DEMO_NAME must be lowercase letters, digits and dashes" >&2; exit 1 ;; esac
STATE=".statefs/$NAME"
KUBECONFIG_FILE="$STATE/kubeconfig"
CHART="deploy/charts/statefs"
RELEASE="statefs"
COVER_VALUES="$STATE/values-coverage.yaml"
[ -f "$KUBECONFIG_FILE" ] || { echo "no kubeconfig at $KUBECONFIG_FILE; run deploy/kind/up.sh first" >&2; exit 1; }
for f in "$CHART/values-kind.yaml" "$STATE/values-port.yaml" "$STATE/values-directory.yaml" "$STATE/values-idp.yaml"; do
  [ -f "$f" ] || { echo "missing $f; run the chart step first" >&2; exit 1; }
done

kubectl() { command kubectl --kubeconfig "$KUBECONFIG_FILE" --context "kind-$NAME" "$@"; }
helm() { command helm --kubeconfig "$KUBECONFIG_FILE" --kube-context "kind-$NAME" "$@"; }

# upgrade <strategy>: empty leaves the chart's default.
upgrade() {
  local strategy=$1
  local cover_values=()
  [ -f "$COVER_VALUES" ] && cover_values=(-f "$COVER_VALUES")
  printf '\n== directory strategy: %s\n' "${strategy:-default}"
  helm dependency build --skip-refresh "$CHART" >/dev/null
  helm upgrade "$RELEASE" "$CHART" \
    -f "$CHART/values-kind.yaml" \
    -f "$STATE/values-port.yaml" -f "$STATE/values-directory.yaml" -f "$STATE/values-idp.yaml" \
    ${cover_values[@]+"${cover_values[@]}"} \
    --set-string "directory.strategy=$strategy" \
    --wait --timeout 10m
}

strategy_type() {
  kubectl get deploy directory -o jsonpath='{.spec.strategy.type}'
}

# one_template: the running directory pods are one template.
one_template() {
  local hashes n
  hashes=$(kubectl get pods -l app=directory --field-selector=status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.labels.pod-template-hash}{"\n"}{end}' | sort -u)
  n=$(printf '%s\n' "$hashes" | grep -c . || true)
  if [ "$n" != 1 ]; then
    echo "directory pods are not one running template (got ${n:-0}):" >&2
    kubectl get pods -l app=directory -o wide >&2 || true
    exit 1
  fi
}

upgrade Recreate
got=$(strategy_type)
[ "$got" = Recreate ] || { echo "after the Recreate upgrade, strategy is ${got:-empty}, want Recreate" >&2; exit 1; }

upgrade ""
got=$(strategy_type)
[ "$got" = RollingUpdate ] || { echo "after the default upgrade, strategy is ${got:-empty}, want RollingUpdate" >&2; exit 1; }
one_template
echo "directory strategy: default, then Recreate, then default"
