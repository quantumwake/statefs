#!/usr/bin/env bash
# show.sh — what a running kind demo is: the cluster, its URLs, its
# configuration, and where each local development password is.
#
#   deploy/kind/show.sh                     # passwords hidden: where each one is
#   deploy/kind/show.sh --show-passwords    # the passwords too (local kind demo only)
#   STATEFS_DEMO_NAME=mine deploy/kind/show.sh
#   make show                               # the same, through make
#   make show PASSWORDS=1                   # make show, with --show-passwords
#
# It changes nothing. It reads the cluster through a temporary kubeconfig
# that kind writes for this one cluster; it never reads or uses your
# default kubeconfig or its current context.
#
# --show-passwords is for local development only. It refuses, and prints
# no password, unless every check below passes:
#   - .statefs/<name>/kind-config.yaml exists: up.sh made this cluster
#     from this checkout;
#   - kind runs a cluster with that name;
#   - the cluster's API server is on 127.0.0.1;
#   - every node is a kind node (provider id kind://).
# The passwords come from the cluster's own Secrets, so they are current
# even if .statefs/<name>/secrets.env is old.
set -euo pipefail
cd "$(dirname "$0")/../.."

SHOW_PASSWORDS=no
for arg in "$@"; do
  case "$arg" in
    --show-passwords) SHOW_PASSWORDS=yes ;;
    -h|--help) sed -n '2,22p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument \"$arg\"; the only flag is --show-passwords" >&2; exit 2 ;;
  esac
done

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
case "$NAME" in ""|*[!a-z0-9-]*) echo "STATEFS_DEMO_NAME must be lowercase letters, digits and dashes" >&2; exit 1 ;; esac
DOMAIN="statefs.localhost"
STATE=".statefs/$NAME"
RELEASE="statefs"
CONTEXT="kind-$NAME"

for tool in kind kubectl helm curl; do
  command -v "$tool" >/dev/null 2>&1 || { echo "missing: $tool" >&2; exit 1; }
done

[ -f "$STATE/kind-config.yaml" ] || { echo "no demo named $NAME was made from this checkout ($STATE/kind-config.yaml is missing); run make up" >&2; exit 1; }
clusters=$(kind get clusters 2>/dev/null) || { echo "cannot list kind clusters (is docker running?)" >&2; exit 1; }
printf '%s\n' "$clusters" | grep -qx "$NAME" || { echo "the kind cluster $NAME is not running; run make up" >&2; exit 1; }

PORT=$(cat "$STATE/port" 2>/dev/null || echo 80)
SUFFIX=""
[ "$PORT" = "80" ] || SUFFIX=":$PORT"

# A kubeconfig for this cluster only, from kind, removed on exit.
KC=$(mktemp)
trap 'rm -f "$KC"' EXIT
chmod 600 "$KC"
kind get kubeconfig --name "$NAME" > "$KC"
kubectl() { command kubectl --kubeconfig "$KC" --context "$CONTEXT" "$@"; }
helm() { command helm --kubeconfig "$KC" --kube-context "$CONTEXT" "$@"; }
kubectl version >/dev/null 2>&1 || { echo "cannot reach the $NAME cluster" >&2; exit 1; }

SERVER=$(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}')

# local_dev_only: the gate for --show-passwords. Prints the reason and
# returns 1 when this is not a local kind demo.
local_dev_only() {
  case "$SERVER" in
    https://127.0.0.1:*) ;;
    *) echo "the API server is $SERVER, not 127.0.0.1"; return 1 ;;
  esac
  local providers p
  providers=$(kubectl get nodes -o 'jsonpath={range .items[*]}{.spec.providerID}{"\n"}{end}')
  [ -n "$providers" ] || { echo "the cluster has no nodes"; return 1; }
  while IFS= read -r p; do
    case "$p" in kind://*) ;; *) echo "node provider \"$p\" is not kind"; return 1 ;; esac
  done <<< "$providers"
}

if [ "$SHOW_PASSWORDS" = yes ]; then
  if ! reason=$(local_dev_only); then
    echo "refused: --show-passwords works only on a local kind demo, and $reason." >&2
    echo "No password was printed." >&2
    exit 3
  fi
fi

secret_value() { kubectl get secret "$1" -o "jsonpath={.data.$2}" 2>/dev/null | base64 --decode 2>/dev/null || true; }
probe() { # probe <host> <path>: the HTTP status, or "down"
  local code
  code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 --resolve "$1:$PORT:127.0.0.1" "http://$1:$PORT$2" 2>/dev/null) || code=""
  [ -n "$code" ] && [ "$code" != "000" ] && echo "$code" || echo "down"
}
role_of() {
  case "$1" in
    start.*)     echo "start page" ;;
    home.*)      echo "user console" ;;
    console.*)   echo "operator console" ;;
    directory.*) echo "directory API" ;;
    query.*)     echo "query (SQL)" ;;
    idp.*)       echo "mock IdP" ;;
    s3.*)        echo "S3 (SeaweedFS)" ;;
    group-*|*member*|*-group.*) echo "group / member" ;;
    *)           echo "-" ;;
  esac
}

# ---- cluster ----------------------------------------------------------------
k8s=$(kubectl version -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | tail -1)
nodes=$(kubectl get nodes --no-headers 2>/dev/null | wc -l | tr -d ' ')
cat <<EOF
== cluster
  name             $NAME (kind)
  context          $CONTEXT
  kubeconfig       $STATE/kubeconfig   (kubectl --kubeconfig $STATE/kubeconfig --context $CONTEXT ...)
  API server       $SERVER
  kubernetes       ${k8s:-unknown}, $nodes node(s)
  ingress          http://*.$DOMAIN$SUFFIX -> 127.0.0.1:$PORT (bound to this machine only)
  state folder     $STATE

== helm releases
EOF
helm list -A 2>/dev/null | sed 's/^/  /'

# ---- workloads ---------------------------------------------------------------
total=0; ready=0; notready=""
while read -r ns name rd status _; do
  total=$((total + 1))
  have=${rd%/*}; want=${rd#*/}
  if [ "$have" = "$want" ] && [ "$status" = Running ]; then ready=$((ready + 1)); else notready+="    $ns/$name  $rd  $status"$'\n'; fi
done < <(kubectl get pods -A --no-headers 2>/dev/null | grep -v -E ' (Completed|Succeeded) ')
printf '\n== pods\n  %s of %s ready\n' "$ready" "$total"
[ -z "$notready" ] || printf '  not ready:\n%s' "$notready"
printf '  images (default namespace):\n'
kubectl get pods -o 'jsonpath={range .items[*]}{range .spec.containers[*]}{.image}{"\n"}{end}{end}' 2>/dev/null | sort -u | sed 's/^/    /'

# ---- endpoints ---------------------------------------------------------------
printf '\n== endpoints (HTTP status from this machine)\n'
printf '  %-18s %-48s %s\n' "role" "url" "status"
hosts=$(kubectl get ingress -A -o 'jsonpath={range .items[*]}{range .spec.rules[*]}{.host}{"\n"}{end}{end}' 2>/dev/null | sort -u)
while IFS= read -r h; do
  [ -n "$h" ] || continue
  path="/"
  case "$h" in directory.*) path="/api/v1/version" ;; idp.*) path="/.well-known/openid-configuration" ;; query.*|group-*) path="/health" ;; esac
  printf '  %-18s %-48s %s\n' "$(role_of "$h")" "http://$h$SUFFIX" "$(probe "$h" "$path")"
done <<< "$hosts"
if printf '%s\n' "$hosts" | grep -q '^idp\.'; then
  printf '  %-18s %-48s %s\n' "mock IdP admin" "http://idp.$DOMAIN$SUFFIX/admin" "$(probe "idp.$DOMAIN" /admin)"
fi
if printf '%s\n' "$hosts" | grep -q '^home\.'; then
  printf '  %-18s %-48s\n' "API key sign-in" "http://home.$DOMAIN$SUFFIX/signin/key"
fi
printf '  401 is expected: that page needs a sign-in. The status is for the URL, or its health path.\n'
printf '  Browsers resolve *.localhost to 127.0.0.1. Other tools: --resolve <host>:%s:127.0.0.1.\n' "$PORT"

# ---- configuration -----------------------------------------------------------
printf '\n== configuration\n'
dir="directory.$DOMAIN"
version=$(curl -s --max-time 3 --resolve "$dir:$PORT:127.0.0.1" "http://$dir:$PORT/api/v1/version" 2>/dev/null || true)
providers=$(curl -s --max-time 3 --resolve "$dir:$PORT:127.0.0.1" "http://$dir:$PORT/auth/providers" 2>/dev/null || true)
printf '  directory version  %s\n' "${version:-unreachable}"
printf '  sign-in providers  %s\n' "${providers:-unreachable}"
for f in values-port.yaml values-directory.yaml values-idp.yaml; do
  [ -f "$STATE/$f" ] || continue
  printf '  %s (this demo'"'"'s values; the chart'"'"'s are deploy/charts/statefs/values-kind.yaml):\n' "$STATE/$f"
  # seed users are bcrypt hashes and long; name the users only.
  awk '/^  seedUsers:/{print "    devIdp.seedUsers: (a seed file; users not listed here)"; skip=1; next} skip && /^  [^ ]/{skip=0} !skip{print "    " $0}' "$STATE/$f" | grep -v '^    #'
done

# ---- credentials -------------------------------------------------------------
printf '\n== local development credentials\n'
# what | user | secret | key
creds="tenant admin (demo)|admin|statefs-demo-admin|password
operator console|ops|directory-console-basic-auth|password
mock IdP seed user|check|statefs-localdev-idp-seed|password
mock IdP admin page|admin|statefs-localdev-idp-admin|password
S3 access key|-|statefs-s3|AWS_ACCESS_KEY_ID
S3 secret key|-|statefs-s3|AWS_SECRET_ACCESS_KEY
member register token|-|statefs-secrets|registerToken"
printf '  %-22s %-7s %-44s %s\n' "what" "user" "secret/key" "value"
while IFS='|' read -r what user secret key; do
  kubectl get secret "$secret" >/dev/null 2>&1 || continue
  if [ "$SHOW_PASSWORDS" = yes ]; then
    value=$(secret_value "$secret" "$key")
  else
    value="(hidden)"
  fi
  printf '  %-22s %-7s %-44s %s\n' "$what" "$user" "$secret/$key" "$value"
done <<< "$creds"
if [ "$SHOW_PASSWORDS" = no ]; then
  printf '  Show them: make show PASSWORDS=1   (or deploy/kind/show.sh --show-passwords; local kind demo only)\n'
fi

cat <<EOF

== commands
  pods             make status NAME=$NAME
  prove it works   make check NAME=$NAME
  update           make up NAME=$NAME
  tear down        make down NAME=$NAME
EOF

# What to run next: commands to copy (no password).
STATEFS_DEMO_NAME="$NAME" deploy/kind/next-steps.sh
