"""Z3 judges where the real weaver put each tenant conjunct.

  cases   the join trees, as FROM clauses for the weaver
  judge   leak / over-restriction for every woven tree, for all data of
          the bounded size and every predicate of the model
  replay  the model's own evaluation against real engines

See README.md.
"""
import argparse
import json
import multiprocessing as mp
import sys
import time

import z3

import engine
import placement as P
from sqlmodel import NULLEXT, FixedSource, RandomSource, SymSource, nodes

PROPS = ("leak", "over-restrict")


def trees_for(a):
    return list(P.specs(range(a.min_rels, a.rels + 1)))


def load(a, dialect):
    """[(tree, placement)] for the trees the weaver wove on this dialect."""
    trs = trees_for(a)
    cases, wov = json.load(open(a.cases)), json.load(open(a.placements))
    if len(trs) != len(cases) or any(P.case(t)["from"] != c["from"] for t, c in zip(trs, cases)):
        sys.exit("the cases file does not belong to these --rels/--min-rels")
    out = []
    for t, pl in zip(trs, wov[dialect]):
        if isinstance(pl, dict):
            out.append((t, {int(k): (v if v == "WHERE" else int(v)) for k, v in pl.items()}))
    return out


def mutate(tree, pl, how):
    """A deliberately wrong placement, or None when the tree has none."""
    ons = {i: p for i, p in pl.items() if p != "WHERE"}
    if not ons:
        return None
    if how == "where":
        return {i: "WHERE" for i in pl}
    out = dict(pl)
    for i, p in ons.items():
        other = [j.nid for j in nodes(tree) if j.has_on and j.nid != p]
        if not other:
            return None
        out[i] = other[0]
    return out


def check(job):
    tree, nrows, pl, timeout = job
    W, W2, O2 = P.build(SymSource(), tree, nrows, pl)
    out = []
    for name, a, b in zip(PROPS, (W, W2), (W2, O2)):
        s = z3.Solver()
        s.set("timeout", timeout * 1000)
        s.add(P.differ(a, b))
        r = s.check()
        txt = None
        if r == z3.sat:
            x, y = [q for q, keep in zip(P.build(FixedSource(s.model()), tree, nrows, pl),
                                         (name == "leak", True, name != "leak")) if keep]
            txt = f"{engine.script(x)}\n-- model: {engine.model_slots(x)}\n-- versus: {engine.model_slots(y)}"
        out.append((str(r), txt))
    return out


def cmd_cases(a):
    json.dump([P.case(t) for t in trees_for(a)], sys.stdout)


def cmd_judge(a):
    bad = 0
    with mp.Pool() as pool:
        for d in a.dialect:
            cases = load(a, d)
            if a.mutate:
                cases = [(t, m) for t, pl in cases for m in [mutate(t, pl, a.mutate)] if m]
            t0 = time.time()
            res = pool.map(check, [(t, a.rows, pl, a.timeout) for t, pl in cases], chunksize=4)
            hits = {p: [(c, r[i]) for c, r in zip(cases, res) if r[i][0] == "sat"] for i, p in enumerate(PROPS)}
            unknown = sum(r[i][0] not in ("sat", "unsat") for r in res for i in range(2))
            flagged = sum(any(x[0] == "sat" for x in r) for r in res)
            print(f"{d}: {len(cases)} woven trees judged in {time.time() - t0:.0f}s:"
                  f" leak {len(hits['leak'])}, over-restrict {len(hits['over-restrict'])}, unknown {unknown}", flush=True)
            if len(cases) < a.min_judged:
                print(f"  FAIL: fewer than {a.min_judged} trees judged")
                bad += 1
            if unknown:
                print("  FAIL: the solver gave no answer for some trees (raise --timeout)")
                bad += 1
            if a.mutate == "where" and flagged != len(cases):
                print(f"  FAIL: only {flagged} of {len(cases)} wrong placements were found")
                bad += 1
            elif a.mutate == "swap" and not hits["leak"]:
                print("  FAIL: no wrong placement was found to leak")
                bad += 1
            elif not a.mutate and flagged:
                bad += 1
                for p in PROPS:
                    for (t, pl), r in hits[p][:5]:
                        print(f"  {p.upper()}: {P.case(t)['from']}  placement={pl}")
                    if hits[p]:
                        print(min((r[1] for _, r in hits[p]), key=len))
    sys.exit(bool(bad))


def cmd_replay(a):
    """Random data: the model's result must be the engine's. SQLite runs
    here; the PostgreSQL cases are written out for the Go replay test."""
    out, bad, n, rows = [], 0, 0, 0
    for d in a.dialect:
        cases = load(a, d)
        for i in range(a.n):
            tree, pl = cases[i * 7919 % len(cases)]
            # Most random tables give an empty result, which compares
            # nothing: two cases in three take the first of 30 seeds
            # that returns rows.
            for seed in range(i * 30, i * 30 + (30 if i % 3 else 1)):
                q = P.build(RandomSource(seed), tree, 3, pl)[i % 3]
                want = engine.model_slots(q)
                if want:
                    break
            if d == "sqlite":
                n += 1
                got = engine.sqlite_slots(q)
                if got != want:
                    bad += 1
                    if bad <= 3:
                        print(f"MISMATCH sqlite\n{engine.script(q)}\n-- engine {got}\n-- model  {want}")
            else:
                out.append({"setup": [s for t in q.tables.values() for s in t.ddl()],
                            "tables": sorted(q.tables), "sql": engine.select_sql(q),
                            "want": [[None if v == NULLEXT else v for v in row] for row in want]})
            if d == "sqlite":
                rows += bool(want)
    if n:
        print(f"sqlite: {n} cases replayed ({rows} with rows), {bad} mismatches")
        bad += rows < n // 2
    if a.out:
        json.dump(out, open(a.out, "w"))
        print(f"{len(out)} cases written to {a.out}")
    sys.exit(bool(bad))


def main():
    ap = argparse.ArgumentParser()
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("cases", "judge", "replay"):
        p = sub.add_parser(name)
        p.add_argument("--rels", type=int, default=3)
        p.add_argument("--min-rels", type=int, default=1)
        if name == "cases":
            continue
        p.add_argument("--cases", required=True)
        p.add_argument("--placements", required=True)
        p.add_argument("--dialect", action="append", required=True)
    j = sub.choices["judge"]
    j.add_argument("--rows", type=int, default=2, help="rows per table")
    j.add_argument("--timeout", type=int, default=300, help="seconds per check")
    j.add_argument("--min-judged", type=int, default=1)
    j.add_argument("--mutate", choices=["where", "swap"],
                   help="judge deliberately wrong placements; succeed when they are found")
    r = sub.choices["replay"]
    r.add_argument("-n", type=int, default=2000)
    r.add_argument("--out", help="write the cases of the other dialects here")
    a = ap.parse_args()
    {"cases": cmd_cases, "judge": cmd_judge, "replay": cmd_replay}[a.cmd](a)


if __name__ == "__main__":
    main()
