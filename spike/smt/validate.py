"""Independence check: the model's evaluation against a real engine.

Random tables, trees, predicates and guards are evaluated by the code the
solver uses (sqlmodel, with plain values) and by SQLite, and optionally
PostgreSQL (--pg DSN, needs psycopg). Any difference is printed.
"""
import argparse
import collections
import random
import sqlite3

import engine
import nullability as nb
import placement as pl
from sqlmodel import RandomSource, nodes, rels


def select_case(seed, forms):
    rnd = random.Random(seed)
    if seed % 2:
        spec = rnd.choice(NB_SPECS)
        return nb.build(RandomSource(seed), spec, 3)
    tree = rnd.choice(PL_FORMS if forms else PL_SPECS)
    p = pl.place(tree) or {}
    return pl.build(RandomSource(seed), tree, 3, p)[rnd.randrange(3)]


def agg_case(seed):
    """min(col) per group: NULL exactly when the model says so."""
    src = RandomSource(seed)
    q = nb.build(src, random.Random(seed).choice(NB_SPECS), 3)
    cols = [(r.i, c) for r in nb.skeleton_rels(q.tree) for c in nb.COLS]
    s = src.sel("group", len(cols))
    x = cols[src.sel("arg", len(cols))]
    model = collections.defaultdict(list)
    for p, t in q.rows():
        if p:
            n, v = q.val(t)(cols[s])
            model[None if n else v].append(q.val(t)(x)[0])
    want = {k: all(ns) for k, ns in model.items()}
    sql = (f"SELECT {q.colname(cols[s])}, min({q.colname(x)}) IS NULL FROM {q.from_sql()}"
           f" WHERE {q.where_sql()} GROUP BY {q.colname(cols[s])}")
    return q, sql, want


def update_case(seed):
    src = RandomSource(seed)
    q = nb.build(src, random.Random(seed).choice(UP_SPECS), 3, update=True)
    tgt = q.tree.L if nodes(q.tree) else q.tree
    return q, tgt, nb.update_sql(q)


def run_update(q, tgt, sql, db, returning_all):
    """Each returned row must be one the model allows, each matched target row
    returned once (the engine picks any one of several matching source rows)."""
    want, legal = collections.defaultdict(set), True
    live = [r for r in rels(q.tree)] if returning_all else [tgt]
    for p, t in q.rows():
        if not p:
            continue
        nulls = {}
        for r in live:
            for c in nb.COLS:
                nulls[r.i, c] = nb.new_value(q, t, c) if r.i == 0 else q.val(t)((r.i, c))[0]
        if any(q.tables[tgt.table].nn[c] and nulls[0, c] for c in nb.COLS):
            legal = False
        want[t[0]].add(tuple(sorted(nulls.items())))
    if not legal:
        return None  # the engine may or may not pick the row that violates NOT NULL
    sel = ", ".join([f"{'r0.' if returning_all else ''}{tgt.table}id"] + [
        f"{q.colname((r.i, c)) if returning_all else q.tables[r.table].phys(c)} IS NULL" for r in live for c in nb.COLS])
    got = collections.defaultdict(set)
    n = 0
    for row in db.execute(sql + " RETURNING " + sel).fetchall():
        n += 1
        keys = [(r.i, c) for r in live for c in nb.COLS]
        got[row[0]].add(tuple(sorted((k, bool(b)) for k, b in zip(keys, row[1:]))))
    return n == len(want) and got.keys() == want.keys() and all(got[k] <= want[k] for k in got)


NB_SPECS = PL_SPECS = PL_FORMS = UP_SPECS = None


def main():
    global NB_SPECS, PL_SPECS, PL_FORMS, UP_SPECS
    ap = argparse.ArgumentParser()
    ap.add_argument("-n", type=int, default=20000)
    ap.add_argument("--pg", default="")
    a = ap.parse_args()
    NB_SPECS = list(nb.specs("select", range(1, 4)))
    UP_SPECS = list(nb.specs("update", range(1, 4)))
    PL_FORMS = list(pl.specs(range(1, 4)))
    # SQLite has no "a LEFT JOIN b JOIN c ON p ON q" form
    PL_SPECS = [t for t in PL_FORMS if all(x.paren for j in nodes(t) for x in [j.R] if nodes(x))]
    stats = collections.Counter()

    def report(kind, engine_name, ok, q, sql, got, want):
        stats[engine_name, kind, "cases"] += 1
        if not ok:
            stats[engine_name, kind, "MISMATCH"] += 1
            if stats[engine_name, kind, "MISMATCH"] <= 3:
                print(f"MISMATCH {engine_name} {kind}\n{engine.script(q, sql)}\n-- engine {got}\n-- model  {want}")

    print("sqlite", sqlite3.sqlite_version)
    kinds = collections.Counter()
    for seed in range(a.n):
        q = select_case(seed, False)
        got, want = engine.sqlite_slots(q), engine.model_slots(q)
        report("select", "sqlite", got == want, q, None, got, want)
        stats["sqlite", "select", "non-empty"] += bool(want)
        stats["sqlite", "select", "null-extended"] += any(-1 in t for t in want)
        for j in nodes(q.tree):
            kinds[("NATURAL " if j.natural else "") + j.kind] += 1
        if seed % 4 == 0:
            q, sql, want = agg_case(seed)
            got = {k: bool(v) for k, v in engine.sqlite_db(q.tables).execute(sql).fetchall()}
            report("group-by", "sqlite", got == want, q, sql, got, want)
            stats["sqlite", "group-by", "non-empty"] += bool(want)
            q, tgt, sql = update_case(seed)
            ok = run_update(q, tgt, sql, engine.sqlite_db(q.tables), False)
            if ok is not None:
                report("update", "sqlite", ok, q, sql, "", "")
                stats["sqlite", "update", "non-empty"] += bool(engine.model_slots(q))
    if a.pg:
        import psycopg
        db = psycopg.connect(a.pg, autocommit=True)
        print(db.execute("show server_version").fetchone())

        def setup(q):
            for t in "ABCOPQ":
                db.execute(f"DROP TABLE IF EXISTS {t}")
            for t in q.tables.values():
                for s in t.ddl():
                    db.execute(s)
        for seed in range(a.n // 10):
            q = select_case(seed, True)
            setup(q)
            try:
                got = engine.as_slots(q, db.execute(engine.select_sql(q)).fetchall())
            except psycopg.errors.FeatureNotSupported:
                stats["postgres", "select", "skipped (FULL JOIN condition)"] += 1
                continue
            want = engine.model_slots(q)
            report("select", "postgres", got == want, q, None, got, want)
            q, tgt, sql = update_case(seed)
            setup(q)
            try:
                ok = run_update(q, tgt, sql, db, True)
            except psycopg.errors.FeatureNotSupported:
                stats["postgres", "update", "skipped (FULL JOIN condition)"] += 1
                continue
            if ok is not None:
                report("update", "postgres", ok, q, sql, "", "")
    for k in sorted(stats):
        print(*k, stats[k])
    print("joins in select cases:", dict(kinds))
    raise SystemExit(any(k[2] == "MISMATCH" for k in stats))


if __name__ == "__main__":
    main()
