"""The comparison that decides whether the solver earns its keep.

The same tree generator and the same data bounds, but random draws and
SQLite as the judge, no solver: how many random cases until each known bug
shows? Reported over independent runs.
"""
import argparse
import multiprocessing as mp
import random
import statistics
import time

import engine
import nullability as nb
import placement as pl
from sqlmodel import RandomSource


def placement_hit(seed, variant, prop, pool):
    rnd = random.Random(seed)
    tree = rnd.choice(pool)
    W, W2, O2 = pl.build(RandomSource(seed), tree, 2, pl.place(tree, variant))
    a, b = (W, W2) if prop == "leak" else (W2, O2)
    return engine.sqlite_slots(a) != engine.sqlite_slots(b)


def nullability_hit(seed, variant, mode, pool):
    src = RandomSource(seed)
    q = nb.build(src, random.Random(seed).choice(pool), 2, mode == "update")
    # no replay without a judged column; replay() runs the statements on SQLite
    return bool(nb.replay(q, src, mode, variant))


def pool_for(kind, variant, x):
    if kind == "nullability":
        return list(nb.specs(x, range(1, 4)))
    trs = list(pl.specs(range(1, 4)))
    woven = [t for t in trs if pl.place(t, variant)]
    if variant != "current":  # only the trees the historic fix changed count
        cur = {t: pl.place(t) for t in woven}
        # but refused/unchanged trees still cost a draw, as they would a fuzzer
        return [t if pl.place(t, variant) != cur[t] else None for t in woven]
    return woven


def run(job):
    kind, name, variant, x, start, cap = job
    pool = POOLS.setdefault((kind, variant, x), pool_for(kind, variant, x))
    t0 = time.time()
    for i in range(cap):
        seed = start + i
        if kind == "nullability":
            hit = nullability_hit(seed, variant, x, pool)
        else:
            hit = random.Random(seed).choice(pool) is not None and placement_hit(seed, variant, x, pool)
        if hit:
            return i + 1, time.time() - t0
    return None, time.time() - t0


POOLS = {}
JOBS = [("nullability", "F1a", "F1a", "select"), ("nullability", "F1b", "F1b", "select"),
        ("nullability", "UPDATE..RETURNING", "UPDATE", "update"),
        ("placement", "first ON (01863b6e)", "first-on", "leak"),
        ("placement", "CROSS left operand (3807e7a1)", "pre-cross-left", "leak"),
        ("placement", "CROSS/NATURAL right operand (1d87892e)", "pre-cross-right", "leak"),
        ("placement", "current rules: leak", "current", "leak"),
        ("placement", "current rules: over-restriction", "current", "over-restrict")]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--runs", type=int, default=24)
    ap.add_argument("--cap", type=int, default=200000)
    a = ap.parse_args()
    with mp.Pool() as p:
        for kind, name, variant, x in JOBS:
            res = p.map(run, [(kind, name, variant, x, r * 10**7, a.cap) for r in range(a.runs)], chunksize=1)
            hits = [r for r in res if r[0]]
            print(f"{kind} {name}: found in {len(hits)}/{a.runs} runs; cases to first hit median "
                  f"{statistics.median(r[0] for r in hits):.0f}, max {max(r[0] for r in hits)};"
                  f" single-core seconds median {statistics.median(r[1] for r in hits):.2f}, max {max(r[1] for r in hits):.2f}",
                  flush=True)


if __name__ == "__main__":
    main()
