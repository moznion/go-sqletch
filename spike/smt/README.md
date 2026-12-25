# Bounded checking of the nullability and policy-placement rules

A spike: does Z3 find soundness bugs in `internal/nullability` and
`internal/policy` that the existing tests and fuzzers do not? Nothing here
is part of the build or of CI.

## Files

| File | Content |
| --- | --- |
| `sqlmodel.py` | Bounded SQL: tables, three-valued predicates, join trees, evaluation, SQL text. The same code runs on Z3 variables and on plain values. |
| `nullability.py` | Model 1: the analyzer's narrowing rules, wrong variants of them, and the query "a column judged non-null is NULL". |
| `placement.py` | Model 2: the weaver's WHERE/ON placement, its historic variants, and the queries "another tenant's row influences the result" and "weaving changes the result when no other tenant exists". |
| `validate.py` | The model against SQLite, and PostgreSQL with `--pg DSN`. |
| `random_baseline.py` | The same trees and bounds with random draws and SQLite as the judge, without a solver. |
| `conformance_test.go` | The rules restated in Python against the real analyzer and weaver. |
| `repro_devdb_test.go` | The findings on PostgreSQL and MySQL through the real weaver. |

## Running

Needs `uv`; `z3-solver` is fetched into a throwaway environment.

```console
cd spike/smt
alias py='uv run --no-project --with z3-solver python'
py validate.py -n 40000
py nullability.py --show
py placement.py --show
py random_baseline.py
py placement.py --dump > /tmp/p.json
py nullability.py --dump 6000 > /tmp/n.json
SMT_PLACEMENT_CASES=/tmp/p.json SMT_NULLABILITY_CASES=/tmp/n.json \
  go test -tags smtspike -v ./...
go test -tags 'smtspike devdb' -run Findings -v ./...   # needs Docker
```

`placement.py` prints `BAD` and exits 1 when the current rules have a
counterexample; `repro_devdb_test.go` asserts the correct behavior, so it
fails while the weaver has these defects.

## Bounds

- 1 to 3 relations, every binary tree over INNER, LEFT, RIGHT, FULL, CROSS
  and NATURAL variants of the first four; self-joins included. `placement.py --min-rels 4 --rels 4`
  covers four relations with one designated table and no NATURAL join.
- 2 row slots per table (`--rows` changes it), columns `k`, `v` (and
  `tid` on the designated table), values NULL or 0 to 3.
- Each ON, WHERE and guarded predicate is `[NOT] a AND|OR b`, where an atom
  is TRUE, a comparison (`=`, `<>`, `<`) of a column with a column or 0/1, or a
  null test.
- Trees and guard positions are enumerated. Data, NOT NULL flags,
  predicates and guard values are chosen by the solver.

"No counterexample" means none within these bounds. The non-vacuity count of
`placement.py` needs two row slots (one per tenant); it means nothing with `--rows 1`.

## Not covered

- Anything lexical except join keywords, parentheses and the end of an ON
  text: OR-wrapping, CASE, keyword-named columns, comments, quoting,
  identifier case.
- Provenance: what an engine reports as the source of a column (derived
  tables, CTEs, views, set operations, sublinks), plain inheritance,
  GROUPING SETS, FILTER and OVER.
- Name resolution, USING, comma joins, LATERAL, subqueries, set operations,
  HAVING, several policies, policy placement in UPDATE and DELETE.
- Parser differences between a frontend and its engine.
- Which source row an UPDATE uses when several match: the model allows any.
- The rules are restated in Python. A change in Go is noticed only when the
  conformance test is run.
