"""Runs a concrete sqlmodel.Query on a real engine (the independent oracle)."""
import sqlite3

from dataclasses import replace

from sqlmodel import ABSENT, NULLEXT, explicit, rels


def live_rels(q):
    """Relations present in this shape (a guarded-off join's is not)."""
    toks = q.from_sql()
    return [r for r in rels(q.tree) if f" AS r{r.i}" in " " + toks]


def select_sql(q):
    ids = ", ".join(f"r{r.i}.{r.table}id" for r in live_rels(q))
    return f"SELECT {ids} FROM {q.from_sql()} WHERE {q.where_sql()}"


def as_slots(q, rows):
    live, width = live_rels(q), max(r.i for r in rels(q.tree)) + 1
    out = []
    for row in rows:
        t = [ABSENT] * width
        for r, v in zip(live, row):
            t[r.i] = NULLEXT if v is None else v
        out.append(tuple(t))
    return sorted(out)


def model_slots(q):
    # The model null-extends a guarded-off relation along with its group;
    # the shape does not contain it, so its slot is not observable.
    live = {r.i for r in live_rels(q)}
    return sorted(tuple(s if i in live or s == ABSENT else ABSENT for i, s in enumerate(t))
                  for p, t in q.rows() if p)


def sqlite_db(tables):
    db = sqlite3.connect(":memory:")
    for t in tables.values():
        for s in t.ddl():
            db.execute(s)
    return db


def sqlite_slots(q):
    q = replace(q, tree=explicit(q.tree))
    return as_slots(q, sqlite_db(q.tables).execute(select_sql(q)).fetchall())


def script(q, sql=None):
    """A self-contained reproduction."""
    return ";\n".join([s for t in q.tables.values() for s in t.ddl()] + [sql or select_sql(q)]) + ";"
