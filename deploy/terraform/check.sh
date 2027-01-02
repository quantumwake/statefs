#!/usr/bin/env bash
# Offline checks of deploy/terraform. No cloud account, no cluster, no
# credentials: every provider in the tests is mocked and every run is a
# plan. Needs terraform >= 1.11.4; runs tflint too when it is installed.
#
#   deploy/terraform/check.sh
set -euo pipefail
cd "$(dirname "$0")"

TF=${TERRAFORM:-terraform}
fail() { echo "FAIL: $*" >&2; exit 1; }

# The configurations must never point at a real cluster by accident.
unset KUBECONFIG KUBE_CONFIG_PATH KUBE_CONFIG_PATHS KUBE_CTX

echo "== terraform fmt"
"$TF" fmt -check -recursive

for dir in digitalocean aws modules/dns/digitalocean modules/dns/aws; do
  echo "== $dir: init, validate, test"
  (
    cd "$dir"
    "$TF" init -backend=false -input=false >/dev/null
    "$TF" validate
    "$TF" test
  )
done

echo "== the guided setup's rendered tfvars pass the checks of variables.tf"
# The golden files of cmd/statefs-clusters (TestRenderGolden). terraform
# console reads them with the type checks and validations of each root.
# The write-only variables get placeholders: nothing here is a secret.
nostate=$(mktemp -d)/none.tfstate
for g in "$PWD"/../../cmd/statefs-clusters/testdata/golden/*/terraform.tfvars; do
  case "$g" in */golden/aws-*) dir=aws ;; *) dir=digitalocean ;; esac
  out=$(cd "$dir" && TF_VAR_dns01_token=placeholder TF_VAR_database_password=placeholder TF_VAR_image_pull_password=placeholder \
    "$TF" console -no-color -var-file="$g" -state="$nostate" <<< 'var.parent_domain' 2>&1) || fail "$g: $out"
  case "$out" in *Error*) fail "$g: $out" ;; esac
done

echo "== the database and the bucket refuse a plain destroy"
for f in modules/database/digitalocean/main.tf modules/database/aws/main.tf \
         modules/storage/digitalocean/main.tf modules/storage/aws/main.tf; do
  grep -q 'prevent_destroy = true' "$f" || fail "$f: no prevent_destroy"
done

echo "== new resources only: no import blocks, no lookups of clusters, databases or buckets"
if grep -rnE '^\s*import\s*\{' --include='*.tf' . ; then fail "import block"; fi
if grep -rnE 'data\s+"(digitalocean_(kubernetes_cluster|database_cluster|spaces_bucket|vpc)|aws_(eks_cluster|db_instance|s3_bucket|vpc))"' --include='*.tf' . ; then
  fail "a data source reads an existing cluster, database, bucket or VPC"
fi

if command -v tflint >/dev/null; then
  echo "== tflint"
  tflint --recursive
fi

echo "PASS: deploy/terraform"
