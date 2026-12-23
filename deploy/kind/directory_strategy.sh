#!/usr/bin/env bash
# directory_strategy.sh: the directory chart's strategy, on a cluster
# deploy/kind/up.sh already installed with the default.
#
#   1. Upgrade with directory.strategy=Recreate and a pod annotation.
#      The annotation changes the pod template. While the upgrade runs,
#      this script reads the directory pods once a second. Two templates
#      at once fails the step. After it, the running template is a new one.
#   2. Upgrade again with the strategy left empty, which is the default,
#      and with the annotation removed.
#
# Each upgrade must succeed. After the second, the directory Deployment's
# strategy is RollingUpdate, and its running pods share one new template.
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

# upgrade <strategy> [annotation]
# Empty strategy leaves the chart's default. An annotation is written to
# the directory pod as strategy-case, so the pod template changes.
upgrade() {
  local strategy=$1
  local annotation=${2:-}
  local cover_values=()
  local sets=()
  [ -f "$COVER_VALUES" ] && cover_values=(-f "$COVER_VALUES")
  sets=(--set-string "directory.strategy=$strategy")
  if [ -n "$annotation" ]; then
    sets+=(--set-string "directory.podAnnotations.strategy-case=$annotation")
    printf '\n== directory strategy: %s, annotation %s\n' "${strategy:-default}" "$annotation"
  else
    printf '\n== directory strategy: %s\n' "${strategy:-default}"
  fi
  helm dependency build --skip-refresh "$CHART" >/dev/null
  helm upgrade "$RELEASE" "$CHART" \
    -f "$CHART/values-kind.yaml" \
    -f "$STATE/values-port.yaml" -f "$STATE/values-directory.yaml" -f "$STATE/values-idp.yaml" \
    ${cover_values[@]+"${cover_values[@]}"} \
    "${sets[@]}" \
    --wait --timeout 10m
}

strategy_type() {
  kubectl get deploy directory -o jsonpath='{.spec.strategy.type}'
}

pod_annotation() {
  kubectl get deploy directory -o jsonpath="{.spec.template.metadata.annotations['strategy-case']}"
}

# template_hashes: one pod-template-hash per directory pod. A pod that is
# stopping is included.
template_hashes() {
  kubectl get pods -l app=directory \
    -o jsonpath='{range .items[*]}{.metadata.labels.pod-template-hash}{"\n"}{end}'
}

# hash_count: how many pod templates are present.
hash_count() {
  local hashes
  hashes=$(template_hashes | sed '/^$/d' | sort -u)
  if [ -z "$hashes" ]; then
    printf '0\n'
    return 0
  fi
  printf '%s\n' "$hashes" | wc -l | tr -d ' '
}

# running_hash: the pod template of the running directory pods.
# Zero or two templates fails the step.
running_hash() {
  local hashes n
  hashes=$(kubectl get pods -l app=directory --field-selector=status.phase=Running \
    -o jsonpath='{range .items[*]}{.metadata.labels.pod-template-hash}{"\n"}{end}' | sed '/^$/d' | sort -u)
  if [ -z "$hashes" ]; then
    n=0
  else
    n=$(printf '%s\n' "$hashes" | wc -l | tr -d ' ')
  fi
  if [ "$n" != 1 ]; then
    echo "directory pods are not one running template (got ${n:-0}):" >&2
    kubectl get pods -l app=directory -o wide >&2 || true
    exit 1
  fi
  printf '%s\n' "$hashes"
}

# recreate_upgrade: Recreate, plus a pod annotation. While the upgrade
# runs, two pod templates at once fails the step.
recreate_upgrade() {
  local hp n overlap=0 helm_rc=0
  upgrade Recreate recreate &
  hp=$!
  while kill -0 "$hp" 2>/dev/null; do
    n=$(hash_count)
    if [ "$n" -gt 1 ]; then
      echo "an old directory pod is beside a new one:" >&2
      kubectl get pods -l app=directory -o wide >&2 || true
      overlap=1
      break
    fi
    sleep 1
  done
  wait "$hp" || helm_rc=$?
  if [ "$overlap" = 1 ]; then
    exit 1
  fi
  if [ "$helm_rc" != 0 ]; then
    exit "$helm_rc"
  fi
}

old=$(running_hash)
recreate_upgrade
got=$(strategy_type)
[ "$got" = Recreate ] || { echo "after the Recreate upgrade, strategy is ${got:-empty}, want Recreate" >&2; exit 1; }
ann=$(pod_annotation)
[ "$ann" = recreate ] || { echo "after the Recreate upgrade, strategy-case is ${ann:-empty}, want recreate" >&2; exit 1; }
new=$(running_hash)
[ "$new" != "$old" ] || { echo "the Recreate upgrade did not change the pod template" >&2; exit 1; }

upgrade ""
got=$(strategy_type)
[ "$got" = RollingUpdate ] || { echo "after the default upgrade, strategy is ${got:-empty}, want RollingUpdate" >&2; exit 1; }
ann=$(pod_annotation)
[ -z "$ann" ] || { echo "after the default upgrade, strategy-case is ${ann}, want empty" >&2; exit 1; }
back=$(running_hash)
[ "$back" != "$new" ] || { echo "the default upgrade did not change the pod template" >&2; exit 1; }
echo "directory strategy: default, then Recreate, then default"
