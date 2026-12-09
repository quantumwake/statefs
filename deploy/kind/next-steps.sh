#!/usr/bin/env bash
# next-steps.sh — what to run after the kind demo is up: the consoles, the
# statefs CLI, parley and the Python client, as commands to copy.
#
#   deploy/kind/next-steps.sh
#   STATEFS_DEMO_NAME=mine deploy/kind/next-steps.sh
#
# up.sh prints it at the end of a full run, make install prints it after
# the check, and show.sh prints it last. It changes nothing and prints no
# password: it says where the passwords are (make show PASSWORDS=1).
set -euo pipefail
cd "$(dirname "$0")/../.."

NAME="${STATEFS_DEMO_NAME:-statefs-demo}"
case "$NAME" in ""|*[!a-z0-9-]*) echo "STATEFS_DEMO_NAME must be lowercase letters, digits and dashes" >&2; exit 1 ;; esac
DOMAIN="statefs.localhost"
STATE=".statefs/$NAME"

PORT=$(cat "$STATE/port" 2>/dev/null || echo 80)
SUFFIX=""
[ "$PORT" = "80" ] || SUFFIX=":$PORT"
DIR="http://directory.$DOMAIN$SUFFIX"
INGRESS="127.0.0.1:$PORT"

# NAME= on the make commands only when it is not the default demo.
MAKE_NAME=""
[ "$NAME" = "statefs-demo" ] || MAKE_NAME=" NAME=$NAME"

# missing <tool> <how to install it>: a hint when the tool is not on PATH.
missing() { command -v "$1" >/dev/null 2>&1 || printf '  (not installed: %s)' "$2"; }

PY="$STATE/venv/bin/python"
PY_SETUP=""
[ -x "$PY" ] || PY_SETUP="python3.11 -m venv $STATE/venv && $STATE/venv/bin/pip install './clients/python[pandas]'
       "

cat <<NEXT

== What to run next
  Run these from this folder. The passwords: make show PASSWORDS=1$MAKE_NAME

  0. Start here: http://start.$DOMAIN$SUFFIX
     A page in the cluster with every link below and commands to copy.

  1. Open the consoles in a browser
       user console      http://home.$DOMAIN$SUFFIX      "Sign in with SSO", or admin at /signin/key
       operator console  http://console.$DOMAIN$SUFFIX   user ops

  2. The statefs CLI$(missing statefs "make install-cli")
     login shows a code: open http://idp.$DOMAIN$SUFFIX/device, type the code,
     and sign in as the seed user check
       statefs login --directory $DIR \\
         --ingress $INGRESS --domain $DOMAIN
       statefs whoami
       printf 'sym,px\nAAPL,191\nMSFT,415\n' > rows.csv
       ns=\$(statefs create -s demo=hello)
       statefs load -n "\$ns" rows.csv
       statefs export -n "\$ns"
       statefs find -s demo=hello

  3. parley$(missing parley "https://github.com/quantumwake/parley")
     login shows a code: the same page and user as step 2
       parley profile create kind --directory $DIR --auth oidc --use
       parley login
       parley create hello --description "my first channel"
       parley post hello --text "hello from the kind demo"
       parley read hello

  4. The Python client (it uses the statefs sign-in from step 2)
       ${PY_SETUP}$PY - <<'EOF'
from statefs_client import Client
c = Client("$DIR", ingress="$INGRESS", id_token_command="statefs auth id-token")
ns = c.create_namespace(scope={"demo": "python"})
c.append(ns, [{"sym": "AAPL", "px": 191.0}, {"sym": "MSFT", "px": 415.0}])
print(list(c.scan(ns)))
# SQL answers a few seconds after the append:
# print(c.query(ns, "SELECT sym, avg(px) FROM rows GROUP BY sym"))
EOF

  More: INSTALL.md (step 5), docs/guides/local-dev-idp.md, cli/README.md, clients/python/README.md
NEXT
