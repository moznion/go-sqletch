#!/usr/bin/env bash
# The whole SMT placement check (README.md). Run from anywhere.
#
#   SMT_PYTHON         Python with z3-solver installed (default: python3)
#   SMT_RELS           largest join tree, 3 or 4 relations (default: 4)
#   SMT_WORK           directory for the intermediate files (default: a temp dir)
#   SMT_SKIP_POSTGRES  set to skip the replay on PostgreSQL (needs Docker
#                      or SQLETCH_TEST_DSN)
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../.." && pwd)"
py="${SMT_PYTHON:-python3}"
rels="${SMT_RELS:-4}"
# Step 3 moves a conjunct to another join's ON clause, which needs two
# joins; the model has no trees of more than four relations.
case "$rels" in 3|4) ;; *) echo "SMT_RELS must be 3 or 4" >&2; exit 2 ;; esac
work="${SMT_WORK:-$(mktemp -d)}"
mkdir -p "$work"
dialects=(--dialect postgres --dialect sqlite)

judge() { (cd "$here" && "$py" judge.py "$@"); }

# weave N: the join trees of up to N relations, woven by the real weaver
weave() {
  judge cases --rels "$1" > "$work/cases$1.json"
  (cd "$root" && SQLETCH_SMT_CASES="$work/cases$1.json" SQLETCH_SMT_PLACEMENTS="$work/placements$1.json" \
    go test ./internal/cli -run '^TestSMTPlacement_' -count=1 -v | grep -v '^=== ')
}
files() { echo --rels "$1" --cases "$work/cases$1.json" --placements "$work/placements$1.json"; }

echo "== 1. weave every join tree of up to $rels relations"
weave "$rels"
small=3
[ "$small" = "$rels" ] || weave "$small"

echo "== 2. the model evaluates joins like the engines"
judge replay $(files "$rels") "${dialects[@]}" -n 3000 --out "$work/replay.json"
if [ -z "${SMT_SKIP_POSTGRES:-}" ]; then
  (cd "$root" && SQLETCH_SMT_REPLAY="$work/replay.json" \
    go test -tags devdb ./internal/cli -run '^TestSMTPlacement_ReplayPostgres$' -count=1 -v | grep -E '^(---|ok|FAIL|\s+policy_placement)')
fi

echo "== 3. deliberately wrong placements are found"
judge judge $(files "$small") "${dialects[@]}" --mutate where
judge judge $(files "$small") "${dialects[@]}" --mutate swap

echo "== 4. the weaver's placements"
judge judge $(files "$rels") "${dialects[@]}" --min-judged 200
