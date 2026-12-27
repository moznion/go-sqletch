"""Does a woven tenant conjunct isolate tenants? The bounded question.

A case is a join tree over the designated table O and the undesignated
tables P, Q, R, plus a placement: for every occurrence of O, the place
the weaver put its conjunct (the WHERE clause, or the ON clause of one
join). build() returns three queries, with D' = D minus the designated
table's rows of other tenants:

  W on D, W on D', O on D'      (W: woven, O: original)

  leak          W(D) != W(D')   another tenant's rows influence the result
  over-restrict W(D') != O(D')  weaving changed what the tenant itself sees

ON and WHERE predicates are symbolic, so one check covers every
predicate the model can express.
"""
from sqlmodel import (AND, EQ, JOINS, NOT, OR, Pred, Query, Rel, Table, explicit, mk_preds, natural_ok, rels,
                      tokens, trees)

TENANT = 1
ASSIGN = {1: ["O"], 2: ["OP", "PO", "OO"],
          3: ["OPQ", "POQ", "PQO", "OOP", "OPO", "POO", "OOO"],
          4: ["OPQR", "POQR", "PQOR", "PQRO"]}


def cols_of(r):
    return ["k", "v", "tid"] if r.table == "O" else ["k", "v"]


def build(src, tree, nrows, placement):
    """(W on D, W on D', O on D')"""
    tabs = {t: Table(src, t, cols_of(Rel(0, t)), nrows, notnull=False)
            for t in sorted({r.table for r in rels(tree)})}
    mine = dict(tabs, O=tabs["O"].restricted(lambda d: AND(NOT(d["tid"][0]), EQ(d["tid"][1], TENANT))))
    on = mk_preds(src, tree, cols_of)
    where = [(None, Pred(src, "w", [(r.i, c) for r in rels(tree) for c in cols_of(r)]))]
    extra, wextra = {}, []
    for i, p in sorted(placement.items()):
        (wextra if p == "WHERE" else extra.setdefault(p, [])).append((i, "tid", TENANT))
    return (Query(tree, tabs, on, where, {}, extra, wextra),
            Query(tree, mine, on, where, {}, extra, wextra),
            Query(tree, mine, on, where))


def differ(a, b):
    """The two queries return different multisets. The same tree
    enumerates the same slot tuples in the same order."""
    ra, rb = dict((t, p) for p, t in a.rows()), dict((t, p) for p, t in b.rows())
    out = []
    for t in list(ra) + [t for t in rb if t not in ra]:
        x, y = ra.get(t, False), rb.get(t, False)
        out.append(OR(AND(x, NOT(y)), AND(y, NOT(x))))
    return OR(*out)


def specs(nrels):
    """Every join tree with the given numbers of relations."""
    for n in nrels:
        for a in ASSIGN[n]:
            # four relations: one designated table, no NATURAL joins
            for t in trees(a, forms=True, joins=JOINS if n < 4 else JOINS[:5]):
                if natural_ok(t):
                    yield t


def case(tree):
    """The FROM clause handed to the weaver. Join n's ON predicate is the
    marker "n=n", which says where a conjunct landed."""
    text = "".join(t[1] for t in tokens(tree, lambda j: f"{j.nid}={j.nid}")).strip()
    return {"from": text, "explicit": explicit(tree) == tree}
