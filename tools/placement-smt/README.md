# SMT check of policy conjunct placement

This directory checks one decision of the policy weaver with an SMT
solver (Z3): for a designated table inside a join tree, does the place
the weaver puts the scoping conjunct (the WHERE clause, or the ON clause
of one join) isolate tenants? The policy is `docs/development/testing.md`
§7.4; this file says how the check works and how to run it.

It is a verification tool. Nothing here is part of the Go module, of
`go test ./...`, or of the per-PR CI. It runs in
`.github/workflows/smt-nightly.yml` and on demand.

## What is checked

```
 judge.py cases          every join tree of up to 4 relations over the
        │                designated table O and the tables P, Q, R
        ▼
 TestSMTPlacement_Dump   policy.Weave on each tree: where did each
 (internal/cli)          conjunct land, or did the weaver refuse?
        │
        ▼
 judge.py judge          Z3, per woven tree: can any data and any
                         ON/WHERE predicates make the woven query
                         leak or over-restrict?
```

For a woven query W and the original O, with D' = the data D minus the
designated table's rows of other tenants:

| Property | Definition | Meaning |
|---|---|---|
| leak | W(D) ≠ W(D') | another tenant's rows change the result |
| over-restriction | W(D') ≠ O(D') | weaving changed what the tenant itself reads |

Z3 searches all tables of two rows each (column values 0–3 or NULL)
and every ON and WHERE predicate of the form `[NOT] a (AND|OR) b` over
comparisons and NULL tests. `unsat` for both properties means no such
data and predicates exist within those bounds.

The solver is given the placements the real weaver produced. It does
not contain a copy of the weaver's rules.

## What makes the verdict trustworthy

A verdict is about the model in `sqlmodel.py`, so two more steps run
every time:

1. **The model against real engines.** `judge.py replay` evaluates
   3000 random cases with the model and with SQLite;
   `TestSMTPlacement_ReplayPostgres` does the same on PostgreSQL. The
   code that evaluates random data is the code Z3 reasons about (one
   evaluator, symbolic or concrete values).
2. **Wrong placements are found.** `judge.py judge --mutate where`
   moves every ON conjunct to WHERE and requires each tree to be
   reported; `--mutate swap` moves it to another join's ON and requires
   a leak.

## Scope

- Dialects: PostgreSQL and SQLite. MySQL is excluded: the model's
  reading of `CROSS JOIN` followed by stacked `ON` clauses differs from
  MySQL's, so a verdict would not hold for the engine.
- Statements: a SELECT with one join tree; INNER, LEFT, RIGHT, FULL,
  CROSS and (up to three relations) NATURAL joins; parenthesized and
  unparenthesized nested operands.
- Not modeled: subqueries, CTEs, set operations, template constructs,
  DML. The leak fuzzers and the enumerations in `internal/cli` cover
  those on real engines.

## Running it

```console
python3 -m venv .venv
.venv/bin/pip install --require-hashes -r tools/placement-smt/requirements.txt
SMT_PYTHON=$PWD/.venv/bin/python tools/placement-smt/run.sh
```

`run.sh` runs the four steps and fails on any finding. Variables:
`SMT_RELS` (largest tree, 3 or 4, default 4), `SMT_WORK` (where the
intermediate files go), `SMT_SKIP_POSTGRES` (skip the PostgreSQL
replay, which needs Docker or `SQLETCH_TEST_DSN`).

A finding prints the tree, the placement and a self-contained SQL
script (tables, rows, statement) with the two results that differ.
Reproduce it on the engine first; then fix the weaver and add the
statement to the leak tests.

## Files

| File | Content |
|---|---|
| `sqlmodel.py` | bounded model of FROM/WHERE evaluation; symbolic or concrete |
| `placement.py` | the join trees and the three queries W(D), W(D'), O(D') |
| `engine.py` | runs a concrete query on SQLite |
| `judge.py` | `cases`, `judge`, `replay` |
| `run.sh` | the whole check |
| `requirements.txt` | Z3, pinned with hashes |
