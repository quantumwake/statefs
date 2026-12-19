#!/usr/bin/env bash
# The CHANGELOG half of the automatic release (.github/workflows/auto-release.yml).
# It reads only the top section of CHANGELOG.md.
#
#   deploy/ci/changelog-release.sh plan  <CHANGELOG> <last-tag> <notes-out>
#   deploy/ci/changelog-release.sh stamp <CHANGELOG> <tag> <date>
#
# plan prints one line and exits 0:
#   release vX.Y.Z      the top section is "## Unreleased" with entries;
#                       its body is written to <notes-out>
#   none: <reason>      nothing to release
# It exits 1 on a heading or a tag it does not understand.
#
# The version rule: the next patch of <last-tag>. A heading
# "## Unreleased (minor)" or "## Unreleased (major)" asks for that bump.
#
# stamp renames the top "## Unreleased ..." heading to "## <tag> (<date>)"
# and puts a new, empty "## Unreleased" above it for the next changes. The
# body stays as it is.
set -euo pipefail

usage() { echo "usage: $0 plan <CHANGELOG> <last-tag> <notes-out> | stamp <CHANGELOG> <tag> <date>" >&2; exit 2; }

# The first "## " heading of the file, or nothing.
top_heading() { awk '/^## /{print; exit}' "$1"; }

# The lines between the first "## " heading and the next one, with the
# blank lines at the start and the end removed.
top_body() {
  awk '/^## /{n++; next} n==1{print} n>1{exit}' "$1" |
    awk 'NF{started=1} started{buf[++len]=$0} END{while (len>0 && buf[len] ~ /^[[:space:]]*$/) len--; for (i=1; i<=len; i++) print buf[i]}'
}

# "patch", "minor" or "major" for an Unreleased heading; exit 1 for another heading.
bump_of() {
  case "$1" in
    "## Unreleased") echo patch ;;
    "## Unreleased (patch)") echo patch ;;
    "## Unreleased (minor)") echo minor ;;
    "## Unreleased (major)") echo major ;;
    *) return 1 ;;
  esac
}

next_version() {
  local last=$1 bump=$2 major minor patch
  if ! [[ "$last" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
    echo "last tag '$last' is not vX.Y.Z" >&2
    return 1
  fi
  major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]} patch=${BASH_REMATCH[3]}
  case "$bump" in
    major) echo "v$((major + 1)).0.0" ;;
    minor) echo "v${major}.$((minor + 1)).0" ;;
    patch) echo "v${major}.${minor}.$((patch + 1))" ;;
  esac
}

plan() {
  local changelog=$1 last=$2 notes=$3 heading bump body next
  [ -f "$changelog" ] || { echo "no $changelog" >&2; return 1; }
  heading=$(top_heading "$changelog" | sed 's/[[:space:]]*$//')
  [ -n "$heading" ] || { echo "none: $changelog has no '## ' section"; return 0; }
  case "$heading" in
    "## Unreleased"*) ;;
    *) echo "none: the top section is '$heading', not '## Unreleased'"; return 0 ;;
  esac
  bump=$(bump_of "$heading") || {
    echo "unknown heading '$heading': use '## Unreleased', '## Unreleased (minor)' or '## Unreleased (major)'" >&2
    return 1
  }
  body=$(top_body "$changelog")
  [ -n "$body" ] || { echo "none: '## Unreleased' has no entries"; return 0; }
  next=$(next_version "$last" "$bump")
  printf '%s\n' "$body" > "$notes"
  echo "release $next"
}

stamp() {
  local changelog=$1 tag=$2 date=$3 heading tmp
  heading=$(top_heading "$changelog" | sed 's/[[:space:]]*$//')
  bump_of "$heading" >/dev/null || { echo "the top section is '$heading', not an Unreleased heading" >&2; return 1; }
  [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "tag '$tag' is not vX.Y.Z" >&2; return 1; }
  [[ "$date" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || { echo "date '$date' is not YYYY-MM-DD" >&2; return 1; }
  tmp=$(mktemp)
  awk -v new="## $tag ($date)" '!done && /^## /{print "## Unreleased"; print ""; print new; done=1; next} {print}' "$changelog" > "$tmp"
  cat "$tmp" > "$changelog"
  rm -f "$tmp"
}

[ $# -ge 1 ] || usage
cmd=$1; shift
case "$cmd" in
  plan)  [ $# -eq 3 ] || usage; plan "$@" ;;
  stamp) [ $# -eq 3 ] || usage; stamp "$@" ;;
  *) usage ;;
esac
