#!/usr/bin/env bash
# Build the Python client's sdist and wheel, check them, and run the
# client's tests against the BUILT wheel (not the source tree). The release
# workflow (.github/workflows/release.yml) runs exactly this; run it locally
# to see what a py-v* tag would publish.
#
#   deploy/ci/build-python-client.sh [out-dir]                 # default: dist/python
#   RELEASE_TAG=py-v0.5.0 deploy/ci/build-python-client.sh     # also checks the tag
#
# With RELEASE_TAG set, the tag must be py-v<pyproject version> exactly; a
# mismatch fails before anything is built.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
src=$root/clients/python
out=${1:-$root/dist/python}
python=${PYTHON:-python3}

version=$("$python" -c 'import sys, tomllib; print(tomllib.load(open(sys.argv[1], "rb"))["project"]["version"])' "$src/pyproject.toml")
echo "pyproject version: $version"

if [ -n "${RELEASE_TAG:-}" ]; then
  case "$RELEASE_TAG" in
    py-v*) ;;
    *) echo "::error::RELEASE_TAG '$RELEASE_TAG' is not a py-v tag" >&2; exit 1 ;;
  esac
  if [ "${RELEASE_TAG#py-v}" != "$version" ]; then
    echo "::error::tag $RELEASE_TAG asks for ${RELEASE_TAG#py-v} but clients/python/pyproject.toml says $version: bump pyproject in a PR and tag its merge, or tag py-v$version" >&2
    exit 1
  fi
  echo "tag $RELEASE_TAG matches pyproject"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
"$python" -m venv "$work/venv"
venv=$work/venv/bin
"$venv/pip" install --quiet --upgrade pip
"$venv/pip" install --quiet "build==1.6.1" "twine==7.0.0"

mkdir -p "$out"
out=$(cd "$out" && pwd)
rm -f "$out"/statefs_client-*
# No --sdist/--wheel flags: build makes the sdist, then the wheel FROM the
# sdist, which proves the sdist carries everything the package needs.
"$venv/python" -m build --outdir "$out" "$src"
"$venv/twine" check --strict "$out"/*

whl=$(ls "$out"/statefs_client-"$version"-*.whl)
ls "$out"/statefs_client-"$version".tar.gz >/dev/null

# Tests run from a copy outside the source tree, so `import statefs_client`
# can only resolve to the installed wheel.
"$venv/pip" install --quiet "${whl}[pandas,keypair]" pytest
cp -R "$src/tests" "$work/tests"
(cd "$work" && "$venv/python" -c 'import statefs_client, sys; print("testing", statefs_client.__file__)' \
  && "$venv/pytest" -q -p no:cacheprovider tests)

echo "built into $out:"
ls -l "$out"
