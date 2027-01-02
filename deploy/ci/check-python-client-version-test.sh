#!/usr/bin/env bash
# The cases of check-python-client-version.sh, in a throwaway repository and
# shallow clones of it, as CI has them.
#
#   deploy/ci/check-python-client-version-test.sh
set -euo pipefail

check=$(cd "$(dirname "$0")" && pwd)/check-python-client-version.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com

origin=$work/origin
git init --quiet "$origin"
mkdir -p "$origin/clients/python/statefs_client"

commit() { git -C "$origin" add -A && git -C "$origin" commit --quiet -m "$1"; }
set_version() { printf '[project]\nversion = "%s"\n' "$1" > "$origin/clients/python/pyproject.toml"; }

expect() {
  local want=$1 name=$2 remote=${3:-origin} got=pass
  rm -rf "$work/clone"
  git clone --quiet --depth=1 --no-tags "file://$origin" "$work/clone"
  (cd "$work/clone" && REMOTE=$remote "$check") >"$work/out" 2>&1 || got=fail
  if [ "$got" != "$want" ]; then
    echo "FAIL: $name: want $want, got $got" >&2
    cat "$work/out" >&2
    exit 1
  fi
  echo "ok: $name"
}

set_version 1.0.0
echo "a = 1" > "$origin/clients/python/statefs_client/a.py"
commit "first"
expect pass "the tag does not exist yet"
expect fail "the remote does not answer" "$work/no-such-remote"

git -C "$origin" tag -a py-v1.0.0 -m "1.0.0"
expect pass "the tag is this tree"

echo "notes" > "$origin/clients/python/README.md"
commit "readme"
expect pass "only the README changed"

echo 'dependencies = ["x"]' >> "$origin/clients/python/pyproject.toml"
commit "a dependency"
expect fail "only a dependency changed after the tag"

set_version 1.0.0
printf '[tool.x]\nversion = "9.9"\n' >> "$origin/clients/python/pyproject.toml"
commit "a second version line"
expect fail "two version lines"

set_version 1.0.0
commit "one version line again"
expect pass "the package is the tag again"

echo "b = 1" > "$origin/clients/python/statefs_client/b.py"
commit "new module"
expect fail "the package changed after the tag"

set_version 1.1.0
commit "raise the version"
expect pass "the version went up"
