#!/usr/bin/env bash
# Fail when the Python client changed after the release of its version.
#
#   deploy/ci/check-python-client-version.sh
#
# The version is `version` in clients/python/pyproject.toml, and its release
# is the tag py-v<version>. While that tag does not exist, the version is not
# released and the check passes. When the tag exists, the package at HEAD must
# be the package at the tag: two different packages must not have one version
# number. Tests, notebooks and the README can change without a release.
set -euo pipefail

root=$(git rev-parse --show-toplevel)
cd "$root"
remote=${REMOTE:-origin}
package=(clients/python/statefs_client clients/python/pyproject.toml)

version=$(git show HEAD:clients/python/pyproject.toml | sed -n 's/^version = "\(.*\)"$/\1/p')
if [ -z "$version" ] || [ "$(wc -l <<<"$version")" -ne 1 ]; then
  echo "::error::there must be exactly one version line in clients/python/pyproject.toml" >&2
  exit 1
fi
tag=py-v$version

# Ask the remote: a CI checkout has no tags. ls-remote answers 2 for "no such
# tag"; any other failure must not pass for it.
status=0
git ls-remote --exit-code "$remote" "refs/tags/$tag" >/dev/null || status=$?
if [ "$status" = 2 ]; then
  echo "$tag does not exist yet: version $version is not released"
  exit 0
fi
if [ "$status" != 0 ]; then
  echo "::error::cannot ask $remote for the tag $tag" >&2
  exit 1
fi

# One commit is enough in a shallow checkout. A full clone must stay full.
depth=()
[ "$(git rev-parse --is-shallow-repository)" = true ] && depth=(--depth=1)
git fetch --quiet --no-tags ${depth[@]+"${depth[@]}"} "$remote" "refs/tags/$tag"

if git diff --quiet FETCH_HEAD HEAD -- "${package[@]}"; then
  echo "the package is the one released as $tag"
  exit 0
fi

git --no-pager diff --stat FETCH_HEAD HEAD -- "${package[@]}" >&2
echo "::error::the Python client changed after $tag was released: raise the version in clients/python/pyproject.toml and statefs_client/__init__.py (docs/developers/releasing.md)" >&2
exit 1
