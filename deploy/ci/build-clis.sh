#!/usr/bin/env bash
# Cross-compile every CLI under cli/cmd for the six release targets and
# write a SHA256SUMS beside them. The release workflow
# (.github/workflows/release.yml) runs exactly this; run it locally to see
# what a v* tag would attach to its GitHub release.
#
#   deploy/ci/build-clis.sh [out-dir]      # default: dist/cli
#
# Asset names are <tool>-<os>-<arch>, with .exe on windows: today
# statefs-<os>-<arch> and statefs-admin-<os>-<arch>.
# scripts/install-cli.sh fetches these names, so renaming one breaks it.
# The retired names (sfsctl, statefsctl, sfsadm, statefsadm, sfsops,
# statefsops) are not assets. The installer removes them.
#
# Each binary knows its version (`statefs version`, cli/internal/version).
# On a tag build the version is the tag ($GITHUB_REF_NAME); elsewhere it is
# `git describe --tags --always --dirty`. Set STATEFS_CLI_VERSION to
# override it.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
out=${1:-$root/dist/cli}
targets="linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64"

if [ -n "${STATEFS_CLI_VERSION:-}" ]; then
  version=$STATEFS_CLI_VERSION
elif [ "${GITHUB_REF_TYPE:-}" = tag ]; then
  version=$GITHUB_REF_NAME
else
  version=$(git -C "$root" describe --tags --always --dirty 2>/dev/null || echo dev)
fi
commit=$(git -C "$root" rev-parse --short=7 HEAD 2>/dev/null || true)
pkg=github.com/quantumwake/statefs/cli/internal/version
ldflags="-s -w -X $pkg.Version=$version -X $pkg.Commit=$commit -X $pkg.Date=$(date -u +%Y-%m-%d)"
echo "version $version (commit ${commit:-unknown})"

mkdir -p "$out"
out=$(cd "$out" && pwd)
rm -f "$out"/SHA256SUMS

# Every directory under cli/cmd is a CLI; a new one ships without a
# workflow change.
tools=""
for d in "$root"/cli/cmd/*/; do tools="$tools $(basename "$d")"; done
[ -n "$tools" ] || { echo "no CLIs under cli/cmd" >&2; exit 1; }

assets=""
for tool in $tools; do
  for target in $targets; do
    os=${target%/*}
    arch=${target#*/}
    ext=""
    [ "$os" = windows ] && ext=".exe"
    asset="$tool-$os-$arch$ext"
    echo "== $tool $os/$arch"
    (cd "$root/cli" && CGO_ENABLED=0 GOOS=$os GOARCH=$arch \
      go build -trimpath -ldflags="$ldflags" -o "$out/$asset" "./cmd/$tool")
    assets="$assets $asset"
  done
done

# Sums cover exactly what was built this run, whatever the tools are named.
# shellcheck disable=SC2086 # $assets is a list of plain asset names
(cd "$out" && shasum -a 256 $assets > SHA256SUMS)
echo "built $(wc -l < "$out/SHA256SUMS" | tr -d ' ') binaries into $out"
cat "$out/SHA256SUMS"
