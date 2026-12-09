#!/usr/bin/env bash
# on-create.sh: the tools the kind demo needs that the dev container's
# features do not install. Runs once, when the container is created.
#
#   kind     a pinned release, checked against its published SHA-256
#   python3-venv, lsof   check.sh makes a virtualenv; up.sh checks the port
#
# The features install docker (docker-in-docker), kubectl, helm and Go
# (.devcontainer/devcontainer.json).
set -euo pipefail

# kind v0.26.0 makes Kubernetes 1.32 nodes, the version the demo's
# ingress-nginx manifest (controller-v1.12.1, deploy/kind/up.sh) supports.
KIND_VERSION=v0.26.0
case "$(uname -m)" in
  x86_64)        arch=amd64; sum=d445b44c28297bc23fd67e51cc24bb294ae7b977712be2d4d312883d0835829b ;;
  aarch64|arm64) arch=arm64; sum=53fffdc37bd7149ccea440b1bdde2464f517d2c462dc8913ad37e7939e7f422d ;;
  *) echo "on-create: no kind build for $(uname -m)" >&2; exit 1 ;;
esac

if ! kind version 2>/dev/null | grep -q "$KIND_VERSION"; then
  tmp=$(mktemp)
  curl -fsSL -o "$tmp" "https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-$arch"
  echo "$sum  $tmp" | sha256sum -c --quiet - || { echo "on-create: kind checksum mismatch" >&2; rm -f "$tmp"; exit 1; }
  sudo install -m 0755 "$tmp" /usr/local/bin/kind
  rm -f "$tmp"
fi

if ! python3 -c 'import ensurepip, venv' 2>/dev/null || ! command -v lsof >/dev/null; then
  sudo apt-get update -qq
  sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq python3-venv lsof >/dev/null
fi

kind version
