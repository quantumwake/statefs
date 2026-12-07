#!/usr/bin/env bash
# coverage-badge.sh: write a flat "coverage: N%" badge as SVG, with no
# network call. CI runs it on main to redraw badges/coverage.svg.
#
#   deploy/ci/coverage-badge.sh 74.2 badges/coverage.svg
#   deploy/ci/coverage-badge.sh 76.0 badges/coverage.svg coverage+e2e   # another label
set -euo pipefail
pct="${1:?usage: coverage-badge.sh <percent> <out.svg>}"
out="${2:?usage: coverage-badge.sh <percent> <out.svg>}"
printf '%s' "$pct" | grep -Eq '^[0-9]+([.][0-9]+)?$' || { echo "not a percentage: $pct" >&2; exit 1; }

color="#e05d44"                                          # < 50
awk "BEGIN{exit !($pct>=50)}" && color="#fe7d37"
awk "BEGIN{exit !($pct>=60)}" && color="#dfb317"
awk "BEGIN{exit !($pct>=70)}" && color="#a4a61d"
awk "BEGIN{exit !($pct>=80)}" && color="#4c1"

label="${3:-coverage}"
printf '%s' "$label" | grep -Eq '^[a-z0-9+ -]+$' || { echo "not a plain label: $label" >&2; exit 1; }
value="${pct}%"
lw=$(( ${#label} * 13 / 2 + 9 ))                         # 11px Verdana, plus padding: 61 for "coverage"
vw=$(( ${#value} * 7 + 10 ))
w=$(( lw + vw ))
mkdir -p "$(dirname "$out")"
cat > "$out" <<SVG
<svg xmlns="http://www.w3.org/2000/svg" width="$w" height="20" role="img" aria-label="$label: $value"><title>$label: $value</title><linearGradient id="s" x2="0" y2="100%"><stop offset="0" stop-color="#bbb" stop-opacity=".1"/><stop offset="1" stop-opacity=".1"/></linearGradient><clipPath id="r"><rect width="$w" height="20" rx="3" fill="#fff"/></clipPath><g clip-path="url(#r)"><rect width="$lw" height="20" fill="#555"/><rect x="$lw" width="$vw" height="20" fill="$color"/><rect width="$w" height="20" fill="url(#s)"/></g><g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" font-size="11"><text x="$(( lw / 2 ))" y="15" fill="#010101" fill-opacity=".3">$label</text><text x="$(( lw / 2 ))" y="14">$label</text><text x="$(( lw + vw / 2 ))" y="15" fill="#010101" fill-opacity=".3">$value</text><text x="$(( lw + vw / 2 ))" y="14">$value</text></g></svg>
SVG
echo "wrote $out ($value)"
