#!/usr/bin/env bash
# The CHANGELOG half of the automatic release (.github/workflows/auto-release.yml).
# It reads only the top section of CHANGELOG.md.
#
#   deploy/ci/changelog-release.sh plan   <CHANGELOG> <last-tag> <notes-out>
#   deploy/ci/changelog-release.sh stamp  <CHANGELOG> <tag> <date>
#   deploy/ci/changelog-release.sh rescue <CHANGELOG-before> <CHANGELOG-after>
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
#
# rescue finds the lines that a merge only added (an insert, not an edit)
# under a released version heading, and moves them into "## Unreleased" of
# <CHANGELOG-after>. A pull request branched before a release stamp can
# merge cleanly and land its entry under the version that was just
# released; rescue releases that entry with the next version. It prints the
# number of lines it moved.
#
# A "## " line inside a code fence (``` or ~~~) is not a heading.
set -euo pipefail

usage() { echo "usage: $0 plan <CHANGELOG> <last-tag> <notes-out> | stamp <CHANGELOG> <tag> <date> | rescue <before> <after>" >&2; exit 2; }

# The first "## " heading of the file, or nothing.
top_heading() { awk '/^[[:space:]]*(```|~~~)/{f=!f; next} !f && /^## /{print; exit}' "$1"; }

# The lines between the first "## " heading and the next one, with the
# blank lines at the start and the end removed.
top_body() {
  awk '/^[[:space:]]*(```|~~~)/{f=!f} !f && /^## /{n++; next} n==1{print} n>1{exit}' "$1" |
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
  awk -v new="## $tag ($date)" '/^[[:space:]]*(```|~~~)/{f=!f} !done && !f && /^## /{print "## Unreleased"; print ""; print new; done=1; next} {print}' "$changelog" > "$tmp"
  cat "$tmp" > "$changelog"
  rm -f "$tmp"
}

rescue() {
  local before=$1 after=$2
  if [ ! -f "$before" ] || [ ! -f "$after" ]; then echo "rescue needs two files" >&2; return 1; fi
  python3 - "$before" "$after" <<'PY'
import difflib, re, sys

FENCE = re.compile(r"^\s*(```|~~~)")
UNRELEASED = re.compile(r"^## Unreleased( \((patch|minor|major)\))?$")


def headings(lines):
    """Index -> text of each "## " heading outside a code fence."""
    out, fence = {}, False
    for i, line in enumerate(lines):
        if FENCE.match(line):
            fence = not fence
            continue
        if not fence and line.startswith("## "):
            out[i] = line.rstrip()
    return out


before = open(sys.argv[1]).read().splitlines()
after = open(sys.argv[2]).read().splitlines()
heads = headings(after)


def section_at(i):
    above = [k for k in heads if k < i]
    return heads[max(above)] if above else None


blank = lambda line: not line.strip()
moved, blocks = set(), []
matcher = difflib.SequenceMatcher(None, before, after, autojunk=False)
for op, _, _, j1, j2 in matcher.get_opcodes():
    if op != "insert":
        continue  # an edit of an old line is not a new entry
    section = section_at(j1)
    if section is None or UNRELEASED.match(section):
        continue
    if any(k in heads for k in range(j1, j2)):
        continue  # a new "## " section is not an entry
    lines = [k for k in range(j1, j2) if not blank(after[k])]
    if not lines:
        continue
    a, b = lines[0], lines[-1] + 1
    blocks.append(after[a:b])
    moved.update(range(a, b))
    # Do not leave two blank lines where the block was.
    if a > 0 and blank(after[a - 1]) and (b >= len(after) or blank(after[b])):
        moved.add(a - 1)

if not blocks:
    print(0)
    sys.exit(0)

rest = [line for k, line in enumerate(after) if k not in moved]
order = sorted(headings(rest))
if not order:
    sys.exit("rescue: no '## ' heading left")
if not UNRELEASED.match(rest[order[0]].rstrip()):
    rest = rest[: order[0]] + ["## Unreleased", ""] + rest[order[0]:]
    order = sorted(headings(rest))
first = order[0]
end = order[1] if len(order) > 1 else len(rest)
body = rest[first + 1 : end]
while body and blank(body[0]):
    body.pop(0)
while body and blank(body[-1]):
    body.pop()
for block in blocks:
    if body:
        body.append("")
    body.extend(block)
section = [rest[first], ""] + body + ([""] if end < len(rest) else [])
with open(sys.argv[2], "w") as f:
    f.write("\n".join(rest[:first] + section + rest[end:]) + "\n")
print(sum(len(block) for block in blocks))
PY
}

[ $# -ge 1 ] || usage
cmd=$1; shift
case "$cmd" in
  plan)  [ $# -eq 3 ] || usage; plan "$@" ;;
  stamp) [ $# -eq 3 ] || usage; stamp "$@" ;;
  rescue) [ $# -eq 2 ] || usage; rescue "$@" ;;
  *) usage ;;
esac
