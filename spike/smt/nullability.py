"""Model 1: can a column the analyzer judges non-null be NULL?

judged_*() restate the rules of internal/nullability/nullability.go
(conformance_test.go checks the restatement against the real analyzer).
Trees, guarded-join positions and self-join patterns are enumerated;
data, NOT NULL flags, predicates and guards are left to the solver.
"""
import argparse
import itertools
import json
import multiprocessing as mp
import random
import sqlite3
import time
from dataclasses import replace

import z3

import engine
from sqlmodel import (AND, CROSS, EQ, FULL, INNER, LEFT, NOT, OR, Atom, FixedSource, Join, Pred,
                      Query, RandomSource, Rel, RIGHT, SymSource, Table, mk_preds, mux, natural_ok, nodes,
                      nullable_sides, rels, skeleton_rels, trees)

COLS = ["k", "v"]
PATTERNS = {1: ["A"], 2: ["AB", "AA"], 3: ["ABC", "AAB", "ABA", "ABB", "AAA"]}


# --- the analyzer's rules --------------------------------------------------

def filtered(q, r, c, variant):
    """Skeleton 'r.c IS NOT NULL' as a top-level WHERE conjunct."""
    out = False
    for guard, p in q.where:
        if guard is not None and variant != "F1a":
            continue
        for cond, atom in p.top_conjuncts():
            out = OR(out, AND(cond, atom.is_op("IS NOT NULL", (r.i, c))))
    return out


def judged_src(q, variant="current", update=False):
    """(rel, col) -> non-null verdict for a direct column reference."""
    side = nullable_sides(q.tree)
    skel = skeleton_rels(q.tree)
    out = {}
    for r, c in itertools.product(skel, COLS):
        inst = [x for x in skel if x.table == r.table]
        one = len(inst) == 1 or variant == "no-count"
        ext = any(side[x.i][0] for x in inst)
        if variant == "first-instance":
            ext = side[inst[0].i][0]
        if variant == "left-only":  # forgets that RIGHT/FULL null-extend the left operand
            ext = any(_right_only(q.tree, x.i) for x in inst)
        nn = AND(not ext, q.tables[r.table].nn[c])
        if one and (not update or variant == "UPDATE" or (variant == "UPDATE-from" and r.i != 0)):
            for x in inst:
                nn = OR(nn, filtered(q, x, c, variant))
        if one and variant in ("F1b", "inner-join"):
            nn = OR(nn, inner_join_implies(q, r, c, guarded=variant == "F1b"))
        out[r, c] = nn
    return out


def _right_only(n, i, nullable=False):
    if isinstance(n, Rel):
        return nullable and n.i == i
    return _right_only(n.L, i, nullable) or _right_only(n.R, i, nullable or n.kind in (LEFT, FULL))


def inner_join_implies(q, r, c, guarded):
    """'x = y' in an INNER join's ON makes both non-null, unless an enclosing
    join null-extends the group. NOT a rule sqletch has: sound for skeleton
    joins (variant inner-join), F1b when guarded joins count too."""
    def walk(n, nullable):
        if isinstance(n, Rel):
            return False
        hit = False
        if n.kind == INNER and n.has_on and not nullable and (guarded or not n.guard):
            for cond, atom in q.on[n.nid].top_conjuncts():
                hit = OR(hit, AND(cond, atom.eq_mentions((r.i, c))))
        return OR(hit, walk(n.L, nullable or n.kind in (RIGHT, FULL)),
                  walk(n.R, nullable or n.kind in (LEFT, FULL)))
    return walk(q.tree, False)


def judged_agg(q, variant="current"):
    """(rel, col) -> sum/min/max/avg(col) under GROUP BY judged non-null."""
    side = nullable_sides(q.tree)
    return {(r, c): AND(variant == "agg-null-side" or not side[r.i][0], q.tables[r.table].nn[c])
            for r in skeleton_rels(q.tree) for c in COLS}


# --- query construction and violation formulas ----------------------------

def build(src, spec, nrows, update=False):
    tree = spec
    tabs = {t: Table(src, t, COLS, nrows) for t in sorted({r.table for r in rels(tree)})}
    skel = [(r.i, c) for r in skeleton_rels(tree) for c in COLS]
    q = Query(tree, tabs, mk_preds(src, tree, lambda r: COLS),
              where=[(None, Pred(src, "w", skel)), (src.bool("gw"), Pred(src, "gp", skel))],
              guards={j.nid: src.bool(f"g{j.nid}") for j in nodes(tree) if j.guard})
    if update:
        q.set_col = src.sel("setcol", 2)
        q.set_val = src.sel("setval", len(skel) + 2)  # NULL, 1, or a column
    return q


def group_by(src, q):
    skel = [(r.i, c) for r in skeleton_rels(q.tree) for c in COLS]
    return lambda val, s=src.sel("group", len(skel)): mux(s, [val(c) for c in skel])


def new_value(q, tup, c):
    """RETURNING's view of the target (relation 0): the NEW row."""
    val = q.val(tup)
    skel = [(r.i, x) for r in skeleton_rels(q.tree) for x in COLS]
    n, v = mux(q.set_val, [(True, 0), (False, 1)] + [val(x) for x in skel])
    hit = EQ(q.set_col, 1) if c == "v" else NOT(EQ(q.set_col, 1))
    on, ov = val((0, c))
    return OR(AND(hit, n), AND(NOT(hit), on))


def violation(q, src, mode, variant):
    rows = q.rows()
    if mode in ("select", "update"):
        j = judged_src(q, variant, update=mode == "update")
        legal, bad = True, []
        for p, t in rows:
            for (r, c), nn in j.items():
                isnull = q.val(t)((r.i, c))[0]
                if mode == "update" and r.i == 0:
                    isnull = new_value(q, t, c)
                    # the engine rejects a new row violating NOT NULL
                    legal = AND(legal, OR(NOT(p), NOT(q.tables[r.table].nn[c]), NOT(isnull)))
                bad.append(AND(p, nn, isnull))
        return AND(legal, OR(*bad))
    # aggregates: the witness row's whole group has a NULL argument
    key, bad = group_by(src, q), []
    keys = [key(q.val(t)) for _, t in rows]
    for (r, c), nn in judged_agg(q, variant).items():
        nul = [q.val(t)((r.i, c))[0] for _, t in rows]
        if variant == "agg-no-group":  # one group, possibly empty
            bad.append(AND(nn, *[OR(NOT(p), n) for (p, _), n in zip(rows, nul)]))
            continue
        for a, (p, _) in enumerate(rows):
            same = [OR(AND(keys[a][0], kb[0]),
                       AND(NOT(keys[a][0]), NOT(kb[0]), EQ(keys[a][1], kb[1]))) for kb in keys]
            bad.append(AND(nn, p, *[OR(NOT(pb), NOT(s), n)
                                    for (pb, _), s, n in zip(rows, same, nul)]))
    return OR(*bad)


def specs(mode, nrels):
    for n in nrels:
        for pat in PATTERNS[n]:
            if mode == "update":
                # UPDATE t ... FROM <tree of the rest>: target x source rows
                if n == 1:
                    yield Rel(0, pat[0])
                    continue
                for sub in (trees(pat[1:]) if n > 2 else [Rel(0, pat[1])]):
                    t = Join(9, CROSS, False, Rel(0, pat[0]), _shift(sub))
                    if natural_ok(t):
                        yield t
                continue
            for t in trees(pat):
                if not natural_ok(t):
                    continue
                yield t
                yield from guarded_forms(t)


def _shift(n):
    if isinstance(n, Rel):
        return Rel(n.i + 1, n.table)
    return replace(n, L=_shift(n.L), R=_shift(n.R))


def guarded_forms(t):
    """R2: a guarded join is INNER or LEFT and adds one relation."""
    ok = lambda j: isinstance(j, Join) and isinstance(j.R, Rel) and j.kind in (INNER, LEFT) and j.has_on
    if not isinstance(t, Join) or not isinstance(t.R, Rel):
        return
    inner = t.L if ok(t.L) else None
    out = [replace(t, guard=True)] if ok(t) else []
    if inner is not None:
        out += [replace(x, L=replace(inner, guard=True)) for x in [t] + out]
    yield from (x for x in out if natural_ok(x))


# --- driver ----------------------------------------------------------------

def update_sql(q):
    """UPDATE <relation 0> SET .. FROM <the rest> WHERE .."""
    join = nodes(q.tree)
    tgt = q.tree.L if join else q.tree
    skel = [(r.i, c) for r in skeleton_rels(q.tree) for c in COLS]
    val = (["NULL", "1"] + [q.colname(c) for c in skel])[q.set_val]
    frm = q.from_sql().split(" CROSS JOIN ", 1)[1].strip() if join else ""
    if join and isinstance(q.tree.R, Join):
        frm = frm[1:-1].strip()
    return (f"UPDATE {tgt.table} AS r0 SET {q.tables[tgt.table].phys(COLS[q.set_col])} = {val}"
            f"{' FROM ' + frm if frm else ''} WHERE {q.where_sql()}")


def probe_sql(q, src, mode, variant, r, c):
    """The statement whose first column was judged non-null."""
    col = q.colname((r.i, c))
    if mode == "update":  # SQLite's RETURNING sees the target only
        return f"{update_sql(q)} RETURNING {q.tables[r.table].phys(c)}" if r.i == 0 else None
    if mode == "agg":
        skel = [(x.i, y) for x in skeleton_rels(q.tree) for y in COLS]
        grp = "" if variant == "agg-no-group" else f" GROUP BY {q.colname(skel[src.sel('group', len(skel))])}"
        return f"SELECT min({col}) FROM {q.from_sql()} WHERE {q.where_sql()}{grp}"
    return f"SELECT {col} FROM {q.from_sql()} WHERE {q.where_sql()}"


def replay(q, src, mode, variant):
    """Runs the counterexample on SQLite: the statement returning NULL in a
    column judged non-null, or None if the engine shows no such NULL."""
    j = judged_agg(q, variant) if mode == "agg" else judged_src(q, variant, mode == "update")
    for (r, c), nn in j.items():
        sql = probe_sql(q, src, mode, variant, r, c) if nn else None
        try:
            if sql and any(v is None for (v,) in engine.sqlite_db(q.tables).execute(sql).fetchall()):
                return sql
        except sqlite3.IntegrityError:
            pass  # the UPDATE violates NOT NULL: no result at all
    return None


def check(job):
    spec, nrows, mode, variant = job
    t0 = time.time()
    src = SymSource()
    q = build(src, spec, nrows, mode == "update")
    s = z3.Solver()
    s.add(violation(q, src, mode, variant))
    r = s.check()
    dt = time.time() - t0
    if r != z3.sat:
        return str(r), dt, None
    m = s.model()
    if mode == "update":
        # When a target row matches several source rows, the engine updates it
        # with any one of them. Prefer a witness that leaves it no choice.
        rows = q.rows()
        s.add(*[NOT(AND(p, p2)) for i, (p, t) in enumerate(rows) for p2, t2 in rows[:i] if t[0] == t2[0]])
        if s.check() == z3.sat:
            m = s.model()
    fs = FixedSource(m)
    cq = build(fs, spec, nrows, mode == "update")
    sql = replay(cq, fs, mode, variant)
    return "sat", dt, f"-- replayed on SQLite: {bool(sql)}\n{engine.script(cq, sql)}"


def reachable(job):
    """Non-vacuity: a row with a column judged non-null exists, and so does a
    null-extended or NULL-carrying row in the same result."""
    spec, nrows, mode, _ = job
    src = SymSource()
    q = build(src, spec, nrows, mode == "update")
    j = judged_agg(q) if mode == "agg" else judged_src(q, update=mode == "update")
    rows = q.rows()
    s = z3.Solver()
    s.add(OR(*j.values()))
    judged = s.check() == z3.sat
    s.add(OR(*[AND(p, nn) for p, _ in rows for nn in j.values()]))
    a = s.check() == z3.sat
    s.add(OR(*[AND(p, q.val(t)((r.i, c))[0]) for p, t in rows for r in skeleton_rels(spec) for c in COLS]))
    return a, s.check() == z3.sat, judged


CHECKS = [  # name, mode, variant, expected
    ("current rules, SELECT/DELETE columns", "select", "current", "unsat"),
    ("current rules, UPDATE..RETURNING", "update", "current", "unsat"),
    ("current rules, strict aggregates", "agg", "current", "unsat"),
    ("known right: skeleton INNER JOIN implies non-null", "select", "inner-join", "unsat"),
    ("candidate: UPDATE filter narrows FROM relations only", "update", "UPDATE-from", "unsat"),
    ("F1a: guarded IS NOT NULL narrows", "select", "F1a", "sat"),
    ("F1b: guarded INNER JOIN implies non-null FK", "select", "F1b", "sat"),
    ("UPDATE..RETURNING narrowed by WHERE IS NOT NULL", "update", "UPDATE", "sat"),
    ("mutant: single-instance check dropped", "select", "no-count", "sat"),
    ("mutant: hazard of first instance only", "select", "first-instance", "sat"),
    ("mutant: RIGHT/FULL left operand not null-extended", "select", "left-only", "sat"),
    ("mutant: aggregate ignores null-extension", "agg", "agg-null-side", "sat"),
    ("mutant: aggregate without GROUP BY", "agg", "agg-no-group", "sat"),
]


def case(seed, mode, spec):
    """A template, its catalog flags and the restated rules' verdicts."""
    src = RandomSource(seed)
    q = build(src, spec, 1, mode == "update")
    # bias towards the shape the rules look at
    if seed % 2:
        q.where[seed // 2 % 2][1].a.op = 5
    skel = skeleton_rels(q.tree)
    cols = [(r, c) for r in skel for c in COLS]

    def pred(p, name):
        s = p.sql(name)
        return s if p.conj else f"({s})"
    where = pred(q.where[0][1], q.colname) + f"\n@if-present(gp)\nAND {pred(q.where[1][1], q.colname)}\n@endif\n"
    frm = q.from_sql(guard=True)
    names = [q.colname((r.i, c)) for r, c in cols]
    if mode == "update":
        head = update_sql(q)
        sql = head[:head.index(" WHERE ")] + f" WHERE {where} RETURNING {', '.join(names)}"
    elif mode == "agg":
        sql = f"SELECT {', '.join(f'min({n})' for n in names)} FROM {frm} WHERE {where} GROUP BY {names[seed % len(names)]}"
    else:
        sql = f"SELECT {', '.join(names)} FROM {frm} WHERE {where}"
    j = judged_agg(q) if mode == "agg" else judged_src(q, update=mode == "update")
    return {"mode": mode, "sql": sql, "notnull": {t.name: t.nn for t in q.tables.values()},
            "cols": [{"table": r.table, "col": c, "nonnull": bool(j[r, c])} for r, c in cols]}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rows", type=int, default=2)
    ap.add_argument("--rels", type=int, default=3)
    ap.add_argument("--only", default="")
    ap.add_argument("--show", action="store_true", help="print one counterexample per check")
    ap.add_argument("--dump", type=int, default=0, metavar="N", help="print N random conformance cases as JSON")
    a = ap.parse_args()
    if a.dump:
        sp = {m: list(specs(m, range(1, a.rels + 1))) for m in ("select", "update", "agg")}
        modes = ["select", "agg", "select", "update"]
        print(json.dumps([case(s, modes[s % 4], random.Random(s).choice(sp[modes[s % 4]])) for s in range(a.dump)]))
        return
    bad = 0
    with mp.Pool() as pool:
        for name, mode, variant, want in CHECKS:
            if a.only not in name:
                continue
            jobs = [(s, a.rows, mode, variant) for s in specs(mode, range(1, a.rels + 1))]
            t0 = time.time()
            res = pool.map(check, jobs, chunksize=1)
            wall = time.time() - t0
            sat = [r for r in res if r[0] == "sat"]
            unk = sum(r[0] not in ("sat", "unsat") for r in res)
            got = "sat" if sat else "unknown" if unk else "unsat"
            unrep = sum("SQLite: False" in r[2] for r in sat)
            bad += got != want or unrep > 0
            print(f"{'ok ' if got == want and not unrep else 'BAD'} {name}: "
                  f"{'FOUND' if sat else 'not found'} in {len(sat)}/{len(jobs)} trees"
                  f" (unknown {unk}, not replayed {unrep}); wall {wall:.1f}s, summed over checks {sum(r[1] for r in res):.1f}s,"
                  f" max {max(r[1] for r in res):.2f}s", flush=True)
            if a.show and sat:
                print(min((r[2] for r in sat), key=len))
        for mode in ("select", "update", "agg"):
            if a.only:
                break
            jobs = [(s, a.rows, mode, "current") for s in specs(mode, range(1, a.rels + 1))]
            res = pool.map(reachable, jobs, chunksize=1)
            print(f"non-vacuity {mode}: row with a non-null verdict reachable in {sum(r[0] for r in res)}"
                  f" of the {sum(r[2] for r in res)} trees where the rules can judge one at all ({len(res)} in total);"
                  f" together with a NULL elsewhere in {sum(r[1] for r in res)}")
    raise SystemExit(bool(bad))


if __name__ == "__main__":
    main()
