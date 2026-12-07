#!/usr/bin/env bash
# check.sh: prove a running kind demo works end to end, from outside the
# cluster: sign in, create a namespace, append, read back, run SQL.
#
#   deploy/kind/check.sh
#   STATEFS_DEMO_NAME=mine deploy/kind/check.sh
#
# It installs the Python client from this checkout into a virtualenv in the
# demo's state folder (.statefs/<name>/venv) the first time, so nothing is
# installed system-wide.
set -euo pipefail
cd "$(dirname "$0")/../.."

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
case "$NAME" in ""|*[!a-z0-9-]*) echo "STATEFS_DEMO_NAME must be lowercase letters, digits and dashes" >&2; exit 1 ;; esac
STATE=".statefs/$NAME"
[ -f "$STATE/secrets.env" ] && [ -f "$STATE/port" ] || { echo "no demo named $NAME here; run deploy/kind/up.sh first" >&2; exit 1; }
# The Python client needs Python 3.11 or later (macOS's /usr/bin/python3 is older).
PYTHON=""
for p in python3.13 python3.12 python3.11 python3; do
  command -v "$p" >/dev/null 2>&1 || continue
  "$p" -c 'import sys; sys.exit(sys.version_info < (3, 11))' 2>/dev/null && { PYTHON=$p; break; }
done
[ -n "$PYTHON" ] || { echo "missing: Python 3.11 or later (python3.11, python3.12 or python3.13)" >&2; exit 1; }

if [ ! -x "$STATE/venv/bin/python" ]; then
  echo "setting up the Python client in $STATE/venv ($PYTHON)"
  "$PYTHON" -m venv "$STATE/venv"
  "$STATE/venv/bin/pip" install -q --disable-pip-version-check "./clients/python[pandas]"
fi

"$STATE/venv/bin/python" -I deploy/kind/check.py "$STATE" "$(cat "$STATE/port")"
