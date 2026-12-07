#!/usr/bin/env bash
# Install the two statefs CLIs from the latest GitHub release:
#
#   statefs        developers and tenant users (and `statefs local`)
#   statefs-admin  operators of an installation
#
# The installer removes the retired names from the install directory:
# sfsctl, statefsctl (now statefs); sfsadm, statefsadm, sfsops, statefsops
# (now statefs-admin). It removes a name when it is an old binary or a
# link to one of the two tools. It keeps a link to anything else.
#
# The release workflow (.github/workflows/release.yml) attaches the
# binaries on every v* tag, built by deploy/ci/build-clis.sh; the asset
# names below are its.
#
#   curl -fsSL https://raw.githubusercontent.com/quantumwake/statefs/main/scripts/install-cli.sh | bash
#
# The download goes through `gh` when it is installed (it uses your gh
# sign-in), and through plain HTTPS when it is not. Picks the binary for this
# OS/arch, verifies its SHA-256 against the release's SHA256SUMS, installs
# to $STATEFS_INSTALL_DIR (default ~/.local/bin).
#
#   STATEFS_VERSION=v0.7.0 ./scripts/install-cli.sh      # pin a release
#   STATEFS_INSTALL_DIR=/usr/local/bin ./scripts/install-cli.sh
set -euo pipefail

REPO="${STATEFS_REPO:-quantumwake/statefs}"
VERSION="${STATEFS_VERSION:-latest}"
INSTALL_DIR="${STATEFS_INSTALL_DIR:-$HOME/.local/bin}"

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo "unsupported architecture: $arch" >&2; exit 1 ;;
esac
case "$os" in
  darwin|linux) ;;
  *) echo "unsupported OS: $os (on Windows, download statefs-windows-<arch>.exe and statefs-admin-windows-<arch>.exe from the release page)" >&2; exit 1 ;;
esac

tools="statefs statefs-admin"
# retired name → the tool that replaced it; the install removes these
retired="sfsctl:statefs statefsctl:statefs sfsadm:statefs-admin statefsadm:statefs-admin sfsops:statefs-admin statefsops:statefs-admin"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

fetch() {
  # gh uses its own sign-in; without gh, fetch anonymously from GitHub (a
  # GH_TOKEN in the environment is sent when set).
  if command -v gh >/dev/null 2>&1; then
    local tag=("--pattern" "$1")
    if [ "$VERSION" = "latest" ]; then gh release download "${tag[@]}" --repo "$REPO" --dir "$tmp" --clobber
    else gh release download "$VERSION" "${tag[@]}" --repo "$REPO" --dir "$tmp" --clobber; fi
    return
  fi

  local base="https://github.com/$REPO/releases"
  local url
  if [ "$VERSION" = "latest" ]; then url="$base/latest/download/$1"; else url="$base/download/$VERSION/$1"; fi
  curl -fsSL ${GH_TOKEN:+-H "Authorization: token $GH_TOKEN"} -o "$tmp/$1" "$url"
}

fetch "SHA256SUMS"
mkdir -p "$INSTALL_DIR"
for tool in $tools; do
  asset="$tool-$os-$arch"
  echo "statefs cli: fetching $asset ($VERSION)…"
  fetch "$asset"
  want=$(grep " $asset\$" "$tmp/SHA256SUMS" | awk '{print $1}')
  got=$(shasum -a 256 "$tmp/$asset" | awk '{print $1}')
  if [ -z "$want" ] || [ "$want" != "$got" ]; then
    echo "checksum mismatch for $asset (want $want, got $got)" >&2
    exit 1
  fi
  install -m 0755 "$tmp/$asset" "$INSTALL_DIR/$tool"
  echo "installed $INSTALL_DIR/$tool"
done
for pair in $retired; do
  path="$INSTALL_DIR/${pair%%:*}"
  if [ -L "$path" ]; then
    # A link stays unless it points at statefs or statefs-admin.
    case "$(basename "$(readlink "$path")")" in
      statefs|statefs-admin) ;;
      *) continue ;;
    esac
  elif [ ! -f "$path" ]; then
    continue
  fi
  rm -f -- "$path"
  echo "removed $path (retired name; use ${pair#*:})"
done
case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *) echo "note: $INSTALL_DIR is not on your PATH — add it, e.g.  export PATH=\"$INSTALL_DIR:\$PATH\"" ;;
esac
echo "next: statefs login <enrollment-url> --username <you>   # a tenant seat; operators: statefs-admin login <console-url> --user ops, or statefs-admin login --kube-context <ctx>"
