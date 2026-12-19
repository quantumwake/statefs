#!/usr/bin/env bash
# Tests for check-commit-emails.sh, with stand-ins for gh and git on PATH.
# The gh stand-in answers a commit from a JSON fixture through the real jq
# (the same --jq expression the script sends), and a membership question
# from the MEMBERS list. Run: scripts/check-commit-emails_test.sh
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/commits"

cat >"$tmp/bin/gh" <<'STUB'
#!/usr/bin/env bash
[ "$1" = api ] || exit 2
path=$2; shift 2; expr=""
while [ $# -gt 0 ]; do case $1 in --jq) expr=$2; shift 2;; *) shift;; esac; done
case $path in
  repos/*/commits/*) jq -r "$expr" "$FIXTURES/${path##*/}.json" ;;
  orgs/*/members/*|orgs/*/public_members/*) grep -qx "${path##*/}" <<<"$MEMBERS" ;;
  *) exit 2 ;;
esac
STUB
cat >"$tmp/bin/git" <<'STUB'
#!/usr/bin/env bash
[ "$1" = rev-list ] && { printf '%s\n' $SHAS; exit 0; }
exit 2
STUB
chmod +x "$tmp/bin/gh" "$tmp/bin/git"

# commit SHA AUTHOR_LOGIN AUTHOR_TYPE COMMITTER_LOGIN COMMITTER_TYPE: a fixture
# like GET /repos/{r}/commits/{sha}; an empty login is null (no account).
commit() {
  local al=null ct=null
  [ -n "$2" ] && al="{\"login\":\"$2\",\"type\":\"$3\"}"
  [ -n "$4" ] && ct="{\"login\":\"$4\",\"type\":\"$5\"}"
  printf '{"author":%s,"committer":%s,"commit":{"author":{"email":"a@example.test"},"committer":{"email":"c@example.test"}}}\n' "$al" "$ct" >"$tmp/commits/$1.json"
}

fail=0
expect() { # expect WANT_EXIT NAME SHAS [WANT_MESSAGE]
  local want=$1 name=$2 got=0 msg
  msg=$(SHAS=$3 FIXTURES=$tmp/commits MEMBERS=$'krasaee\nmember2' PATH="$tmp/bin:$PATH" \
    REPO=quantumwake/test ORG_MEMBERS_TOKEN= bash "$here/check-commit-emails.sh" HEAD~1..HEAD 2>&1 >/dev/null) || got=$?
  if [ "$got" != "$want" ]; then echo "FAIL $name: exit $got, want $want"; fail=1; return; fi
  if [ -n "${4:-}" ] && ! grep -qF -- "$4" <<<"$msg"; then
    echo "FAIL $name: message does not say: $4"; echo "     got: $msg"; fail=1; return
  fi
  echo "ok   $name"
}

commit c1 krasaee User krasaee User
commit c2 "" "" krasaee User           # author address linked to no account
commit c3 krasaee User outsider User   # committer outside the organization
commit c4 krasaee User web-flow User   # a merge made on github.com
commit c5 outsider User "" ""          # both wrong
commit c6 "" "" "" ""                  # neither linked

expect 0 "member author and committer" c1
expect 1 "unlinked author, member committer" c2 "the author address a@example.test is linked to no GitHub account"
expect 1 "member author, outside committer" c3 "the committer address c@example.test belongs to GitHub user outsider"
expect 0 "member author, web-flow committer" c4
expect 1 "outside author, unlinked committer" c5
expect 1 "neither linked" c6 "the committer address c@example.test is linked to no GitHub account"
expect 1 "one bad commit in a range" "c1 c2 c4"
exit "$fail"
