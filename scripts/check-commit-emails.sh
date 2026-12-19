#!/usr/bin/env bash
# check-commit-emails.sh RANGE: fail when a commit in RANGE was not made by a
# member of the quantumwake organization. GitHub links a commit to an
# account by its address; a commit with an address that is linked to no
# account, or to someone outside the organization, is shown on GitHub as
# that person's work (the 2026-12-14 kasra@users.noreply.github.com slip),
# and main is never rewritten. So the check runs on each pull request.
#
# Needs: GH_TOKEN (the workflow token reads the commits), REPO (owner/name).
# Membership: with ORG_MEMBERS_TOKEN (a token with organization Members:
# read) every member counts; without it only PUBLIC members count, because
# the workflow token cannot read private membership.
set -euo pipefail
range="${1:?usage: check-commit-emails.sh <range>}"
org="${ORG:-quantumwake}"
: "${REPO:?set REPO=owner/name}"

member() {
  local login=$1
  if [ -n "${ORG_MEMBERS_TOKEN:-}" ]; then
    GH_TOKEN="$ORG_MEMBERS_TOKEN" gh api "orgs/$org/members/$login" --silent >/dev/null 2>&1
    return
  fi
  gh api "orgs/$org/public_members/$login" --silent >/dev/null 2>&1
}

bad=0
for sha in $(git rev-list "$range"); do
  # One field per value, split on the unit separator (0x1f). Not tabs: a tab
  # is IFS white space, so bash merges two tabs and an empty login (an
  # address linked to no account) would shift the committer's login into
  # the author's place, and an unlinked author would pass as the committer.
  info=$(gh api "repos/$REPO/commits/$sha" --jq '[.author.login // "", .author.type // "", .committer.login // "", .committer.type // "", .commit.author.email // "", .commit.committer.email // ""] | join("\u001f")')
  IFS=$'\x1f' read -r alogin atype clogin ctype aemail cemail <<<"$info"
  for pair in "author|$alogin|$atype|$aemail" "committer|$clogin|$ctype|$cemail"; do
    IFS='|' read -r role login type email <<<"$pair"
    if [ "$type" = "Bot" ] || [ "$login" = "web-flow" ]; then
      continue
    fi
    if [ -z "$login" ]; then
      echo "commit ${sha:0:7}: the $role address $email is linked to no GitHub account. Use the address of your GitHub account (git -c user.email=<it> commit)." >&2
      bad=1
      continue
    fi
    if ! member "$login"; then
      echo "commit ${sha:0:7}: the $role address $email belongs to GitHub user $login, who is not a member of $org." >&2
      bad=1
    fi
  done
done
exit "$bad"
