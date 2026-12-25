"""Model 2: does the woven tenant conjunct isolate tenants?

place() restates joinOn/onGates/naturalIntroducesRight of
internal/policy/splice.go and the WHERE-vs-ON split of weave.go
(conformance_test.go checks it against the real weaver). For every tree
that is woven, two properties of the woven query W and the original O,
with D' = D minus the designated table's other-tenant rows:

  leak          W(D) != W(D')   other tenants' rows influence the result
  over-restrict W(D') != O(D')  weaving changed the query's meaning
"""
import argparse
import json
import multiprocessing as mp
import time

import z3

import engine
from sqlmodel import (AND, CROSS, EQ, FULL, INNER, JOINS, LEFT, NOT, OR, FixedSource, Pred, Query, Rel,
                      RIGHT, SymSource, Table, explicit, mk_preds, natural_ok, nullable_sides, rels, tokens,
                      trees)

TENANT = 1
ASSIGN = {1: ["O"], 2: ["OP", "PO", "OO"],
          3: ["OPQ", "POQ", "PQO", "OOP", "OPO", "POO", "OOO"],
          4: ["OPQR", "POQR", "PQOR", "PQRO"]}


def cols_of(r):
    return ["k", "v", "tid"] if r.table == "O" else ["k", "v"]


# --- the weaver's placement rule -------------------------------------------

def locate_on(toks, i, own, variant):
    """joinOn: the nid whose ON receives relation i's conjunct, or a refusal."""
    start = next(n for n, t in enumerate(toks) if t[0] == "REL" and t[2] == i)
    run = []  # the join keywords right before the reference
    for t in reversed(toks[:start]):
        if t[0] != "KW":
            break
        run.append(t[2])
    depth, crossed, anchored, second, cross_first = 0, None, False, False, False
    for n, (kind, _, p) in enumerate(toks[start + 1:], start + 1):
        if kind == "(":
            depth += 1
        elif kind == ")":
            if depth == 0:
                return None
            depth -= 1
        elif depth:
            continue
        elif kind == "KW":
            if p == "NATURAL":
                return None
            if crossed is None:
                crossed, anchored = (p if p in (LEFT, RIGHT, FULL) else INNER), p == "JOIN"
                cross_first = p == CROSS
            elif not anchored:
                anchored = p == "JOIN"
            else:
                second = True
        elif kind == "ON":
            # The conjunct goes to the end of the ON text, and a stacked ON
            # ("a J b K c ON p ON q") does not end it: q's join receives it.
            first = p
            for k, _, nid in toks[n + 1:]:
                if k == "ON":
                    p = nid
                elif k != "PRED":
                    break
            if variant == "candidate-fix":
                p = first  # end the ON text at a stacked ON
            if variant == "first-on":  # before 01863b6e
                return p
            gates = crossed in (INNER, RIGHT) if crossed else own in (INNER, LEFT)
            if variant == "candidate-fix" and (cross_first or crossed and "NATURAL" in run):
                return None
            if variant in ("pre-cross-left", "pre-cross-right"):  # before 1d87892e
                gates = gates or (crossed is None and own == CROSS)
            elif crossed is None and "NATURAL" in run:
                gates = False
            if second and variant != "pre-cross-left":  # before 3807e7a1
                gates = False
            return p if gates else None
    return None


def place(tree, variant="current"):
    """{occurrence: "WHERE" | nid}, or None when the weaver refuses."""
    toks = tokens(tree, lambda j: "")
    side = nullable_sides(tree)
    out = {}
    for r in rels(tree):
        if r.table != "O":
            continue
        if not side[r.i][0] or variant == "where-always":
            out[r.i] = "WHERE"
            continue
        out[r.i] = locate_on(toks, r.i, side[r.i][1], variant)
        if out[r.i] is None:
            return None
    return out


# --- queries ----------------------------------------------------------------

def build(src, tree, nrows, placement):
    """(W on D, W on D', O on D')"""
    tabs = {t: Table(src, t, cols_of(Rel(0, t)), nrows, notnull=False)
            for t in sorted({r.table for r in rels(tree)})}
    mine = dict(tabs, O=tabs["O"].restricted(lambda d: AND(NOT(d["tid"][0]), EQ(d["tid"][1], TENANT))))
    on = mk_preds(src, tree, cols_of)
    where = [(None, Pred(src, "w", [(r.i, c) for r in rels(tree) for c in cols_of(r)]))]
    extra, wextra = {}, []
    for i, p in placement.items():
        (wextra if p == "WHERE" else extra.setdefault(p, [])).append((i, "tid", TENANT))
    return (Query(tree, tabs, on, where, {}, extra, wextra),
            Query(tree, mine, on, where, {}, extra, wextra),
            Query(tree, mine, on, where))


def differ(a, b):
    """The same tree enumerates the same slot tuples in the same order."""
    ra, rb = dict((t, p) for p, t in a.rows()), dict((t, p) for p, t in b.rows())
    out = []
    for t in list(ra) + [t for t in rb if t not in ra]:
        x, y = ra.get(t, False), rb.get(t, False)
        out.append(OR(AND(x, NOT(y)), AND(y, NOT(x))))
    return OR(*out)


def check(job):
    tree, nrows, variant = job
    pl = place(tree, variant)
    if pl is None:
        return "refused", None, None, 0, None, None
    t0 = time.time()
    W, W2, O2 = build(SymSource(), tree, nrows, pl)
    res, txt = [], []
    for name, a, b in (("leak", W, W2), ("over-restrict", W2, O2)):
        s = z3.Solver()
        s.add(differ(a, b))
        r = s.check()
        res.append(str(r))
        if r == z3.sat:
            cw, cw2, co2 = build(FixedSource(s.model()), tree, nrows, pl)
            x, y = (cw, cw2) if name == "leak" else (cw2, co2)
            sx, sy = engine.sqlite_slots(x), engine.sqlite_slots(y)
            ok = sx != sy and sx == engine.model_slots(x) and sy == engine.model_slots(y)
            txt.append(f"-- {name}; replayed: {ok}\n{engine.script(x)}\n-- {sx}\n"
                       f"-- versus {'without other-tenant rows' if name == 'leak' else engine.select_sql(y)}: {sy}")
        else:
            txt.append(None)
    # non-vacuity: the woven query returns a designated row while another
    # tenant's row exists
    s = z3.Solver()
    other = [AND(e, NOT(d["tid"][0]), EQ(d["tid"][1], 2)) for e, d in zip(W.tables["O"].exists, W.tables["O"].data)]
    s.add(OR(*other), OR(*[AND(p, OR(*[t[i] >= 0 for i in pl])) for p, t in W.rows()]))
    return "woven", res[0], res[1], time.time() - t0, txt, s.check() == z3.sat


VARIANTS = [  # name, variant, leak expected, over-restriction expected
    ("current rules", "current", False, False),
    ("wrong join: first ON found (before 01863b6e)", "first-on", True, None),
    ("wrong join: CROSS left operand (before 3807e7a1)", "pre-cross-left", True, None),
    ("wrong join: CROSS/NATURAL right operand (before 1d87892e)", "pre-cross-right", True, None),
    ("mutant: always WHERE", "where-always", False, True),
    ("candidate fix", "candidate-fix", False, False),
]


def specs(nrels):
    for n in nrels:
        for a in ASSIGN[n]:
            # four relations: one designated table, no NATURAL joins
            for t in trees(a, forms=True, joins=JOINS if n < 4 else JOINS[:5]):
                if natural_ok(t):
                    yield t


def case(tree):
    """FROM clause (marker ON predicates) and the expected woven text."""
    pl = place(tree)

    def text(mark):
        return "".join(t[1] for t in tokens(tree, mark)).strip()

    def woven(j):
        return f"{j.nid}={j.nid}" + "".join(f" AND (r{i}.tid = ?)" for i, p in sorted(pl.items()) if p == j.nid)
    out = {"from": text(lambda j: f"{j.nid}={j.nid}"), "explicit": explicit(tree) == tree, "want": ""}
    if pl is not None:
        w = "".join(f"(r{i}.tid = ?) AND " for i, p in sorted(pl.items()) if p == "WHERE")
        out["want"] = f"SELECT 1 AS one FROM {text(woven)} WHERE {w}TRUE"
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rows", type=int, default=2)
    ap.add_argument("--rels", type=int, default=3)
    ap.add_argument("--min-rels", type=int, default=1)
    ap.add_argument("--dump", action="store_true", help="print conformance cases as JSON")
    ap.add_argument("--only", default="")
    ap.add_argument("--show", action="store_true")
    a = ap.parse_args()
    if a.dump:
        print(json.dumps([case(t) for t in specs(range(a.min_rels, a.rels + 1))]))
        return
    bad, known = 0, {}
    with mp.Pool() as pool:
        for name, variant, want_leak, want_over in VARIANTS:
            if a.only not in name:
                continue
            trs = list(specs(range(a.min_rels, a.rels + 1)))
            t0 = time.time()
            res = pool.map(check, [(t, a.rows, variant) for t in trs], chunksize=1)
            wall = time.time() - t0
            woven = [(t, r) for t, r in zip(trs, res) if r[0] == "woven"]
            for i, (prop, want) in enumerate((("leak", want_leak), ("over-restrict", want_over)), 1):
                hits = [(t, r) for t, r in woven if r[i] == "sat"]
                unk = sum(r[i] not in ("sat", "unsat") for _, r in woven)
                unrep = sum("replayed: False" in r[4][i - 1] for _, r in hits)
                ok = want is None or bool(hits) == want
                bad += not ok or unrep > 0 or unk > 0
                print(f"{'ok ' if ok and not unrep and not unk else 'BAD'} {name}: {prop} "
                      f"{'FOUND' if hits else 'not found'} in {len(hits)}/{len(woven)} woven trees"
                      f" (refused {len(trs) - len(woven)}, unknown {unk}, not replayed {unrep})")
                if a.show and hits:
                    print(min((r[4][i - 1] for _, r in hits), key=len))
                if name == "current rules":
                    known[prop] = {t for t, _ in hits}
                elif hits:
                    print(f"      of these, {sum(t not in known.get(prop, ()) for t, _ in hits)} are not hits of the current rules")
                if a.show and variant == "current":
                    print("   all:", *sorted({"".join(x[1] for x in tokens(t, lambda j: "p")) for t, _ in hits}), sep="\n   ")
            print(f"    wall {wall:.1f}s, summed over checks {sum(r[3] for _, r in woven):.1f}s, max {max(r[3] for _, r in woven):.2f}s;"
                  f" non-vacuous {sum(bool(r[5]) for _, r in woven)}/{len(woven)}", flush=True)
    raise SystemExit(bool(bad))


if __name__ == "__main__":
    main()
