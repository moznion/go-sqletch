"""Bounded model of SQL FROM/WHERE evaluation, shared by every script here.

One code path serves both uses: every quantity comes from a *source*. A
SymSource yields Z3 variables (bounded checking), a RandomSource or
FixedSource yields plain Python values. The connectives below fold
constants, so with plain values the evaluator is an ordinary interpreter:
`judge.py replay` compares exactly the code the solver reasons about
with real engines.
"""
import itertools
import random
from dataclasses import dataclass, field, replace

import z3

# --- constant-folding connectives -----------------------------------------


def AND(*xs):
    ys = []
    for x in xs:
        if x is False:
            return False
        if x is not True:
            ys.append(x)
    return True if not ys else ys[0] if len(ys) == 1 else z3.And(ys)


def OR(*xs):
    ys = []
    for x in xs:
        if x is True:
            return True
        if x is not False:
            ys.append(x)
    return False if not ys else ys[0] if len(ys) == 1 else z3.Or(ys)


def NOT(x):
    return (not x) if isinstance(x, bool) else z3.Not(x)


def ITE(c, a, b):
    if isinstance(c, bool):
        return a if c else b
    if isinstance(a, bool) or isinstance(b, bool) or z3.is_bool(a):
        return OR(AND(c, a), AND(NOT(c), b))
    if isinstance(a, int) and isinstance(b, int) and a == b:
        return a
    if isinstance(a, int):
        a = z3.BitVecVal(a, VBITS)
    return z3.If(c, a, b)


def EQ(a, b):
    r = a == b
    return r


def LT(a, b):
    if isinstance(a, int) and isinstance(b, int):
        return a < b
    a = z3.BitVecVal(a, VBITS) if isinstance(a, int) else a
    b = z3.BitVecVal(b, VBITS) if isinstance(b, int) else b
    return z3.ULT(a, b)


VBITS = 2  # column values are 0..3, plus NULL
SBITS = 4  # selector width; an out-of-range selector means option 0

# --- sources ---------------------------------------------------------------


class SymSource:
    def bool(self, name, p=0.5):
        return z3.Bool(name)

    def val(self, name):
        return z3.BitVec(name, VBITS)

    def sel(self, name, n):
        return z3.BitVec(name, SBITS)


class RandomSource:
    def __init__(self, seed):
        self.r = random.Random(seed)

    def bool(self, name, p=0.5):
        return self.r.random() < p

    def val(self, name):
        return self.r.randrange(1 << VBITS)

    def sel(self, name, n):
        return self.r.randrange(n)


class FixedSource:
    """Replays a solver model (variables it left open become False/0)."""

    def __init__(self, model):
        self.m = model

    def bool(self, name, p=0.5):
        return z3.is_true(self.m.eval(z3.Bool(name), model_completion=True))

    def val(self, name):
        return self.m.eval(z3.BitVec(name, VBITS), model_completion=True).as_long()

    def sel(self, name, n):
        v = self.m.eval(z3.BitVec(name, SBITS), model_completion=True).as_long()
        return v if v < n else 0


def mux(sel, opts):
    """opts: list of (null, val); option 0 is the default."""
    n, v = opts[0]
    for i in range(1, len(opts)):
        c = EQ(sel, i)
        n, v = ITE(c, opts[i][0], n), ITE(c, opts[i][1], v)
    return n, v


# --- tables ----------------------------------------------------------------


class Table:
    """nrows row slots; a slot may be unused (exists=False)."""

    def __init__(self, src, name, cols, nrows, notnull=True):
        self.name, self.cols = name, cols
        self.nn = {c: src.bool(f"nn_{name}_{c}", 0.4) if notnull else False for c in cols}
        self.exists = [src.bool(f"ex_{name}_{r}", 0.8) for r in range(nrows)]
        self.data = [
            {c: (AND(NOT(self.nn[c]), src.bool(f"null_{name}_{r}_{c}", 0.3)),
                 src.val(f"val_{name}_{r}_{c}")) for c in cols}
            for r in range(nrows)]

    def restricted(self, keep):
        """The same table with only the rows for which keep(row) holds."""
        t = object.__new__(Table)
        t.name, t.cols, t.nn, t.data = self.name, self.cols, self.nn, self.data
        t.exists = [AND(e, keep(d)) for e, d in zip(self.exists, self.data)]
        return t

    # physical column names: only k is shared, so NATURAL joins on k alone
    def phys(self, c):
        return c if c in ("k", "tid") else self.name + c

    def ddl(self):
        cs = [f"{self.name}id INTEGER"]
        cs += [f"{self.phys(c)} INTEGER" + (" NOT NULL" if self.nn[c] else "") for c in self.cols]
        out = [f"CREATE TEMP TABLE {self.name} ({', '.join(cs)})"]
        for r, (e, d) in enumerate(zip(self.exists, self.data)):
            if e:
                vs = [str(r)] + ["NULL" if d[c][0] else str(d[c][1]) for c in self.cols]
                out.append(f"INSERT INTO {self.name} VALUES ({', '.join(vs)})")
        return out


# --- join trees ------------------------------------------------------------

INNER, LEFT, RIGHT, FULL, CROSS = "INNER", "LEFT", "RIGHT", "FULL", "CROSS"


@dataclass(frozen=True)
class Rel:
    i: int
    table: str


@dataclass(frozen=True)
class Join:
    nid: int
    kind: str
    natural: bool
    L: object
    R: object
    guard: bool = False   # @if-present join: guard variable g<nid>
    paren: bool = True    # textual form only: parenthesize a nested operand

    @property
    def has_on(self):
        return self.kind != CROSS and not self.natural


def rels(n):
    return [n] if isinstance(n, Rel) else rels(n.L) + rels(n.R)


def nodes(n):
    return [] if isinstance(n, Rel) else nodes(n.L) + [n] + nodes(n.R)


def skeleton_rels(n):
    if isinstance(n, Rel):
        return [n]
    return skeleton_rels(n.L) + ([] if n.guard else skeleton_rels(n.R))


def natural_ok(n):
    """k must be unambiguous on both sides of a NATURAL join, and k the
    only common column (no self-join across it, no guarded operand)."""
    def exposes(n):  # number of distinct visible k columns
        if isinstance(n, Rel):
            return 1
        return 1 if n.natural else exposes(n.L) + exposes(n.R)
    for j in nodes(n):
        if j.natural:
            if j.guard or any(x.guard for x in nodes(j)):
                return False
            if exposes(j.L) != 1 or exposes(j.R) != 1:
                return False
            if {r.table for r in rels(j.L)} & {r.table for r in rels(j.R)}:
                return False
    return True


JOINS = [(INNER, False), (LEFT, False), (RIGHT, False), (FULL, False), (CROSS, False),
         (INNER, True), (LEFT, True), (RIGHT, True), (FULL, True)]


def trees(tables, forms=False, joins=JOINS):
    """Every join tree over the given relation list, in textual order.
    forms adds the textual variants the lexical rules can distinguish:
    a parenthesized left operand, and PostgreSQL's unparenthesized right
    operand (a LEFT JOIN b JOIN c ON p ON q)."""
    def build(lo, hi):
        if hi - lo == 1:
            yield Rel(lo, tables[lo])
            return
        for mid in range(lo + 1, hi):
            for L, R in itertools.product(list(build(lo, mid)), list(build(mid, hi))):
                for k, n in joins:
                    has_on = k != CROSS and not n
                    ls = [L] if isinstance(L, Rel) else [replace(L, paren=p) for p in ([False, True] if forms else [False])]
                    rs = [R] if isinstance(R, Rel) else [replace(R, paren=p) for p in ([True, False] if forms and has_on else [True])]
                    for l, r in itertools.product(ls, rs):
                        yield Join(mid - 1, k, n, l, r)
    yield from build(0, len(tables))


def explicit(n):
    """The same tree with every right operand parenthesized (SQLite)."""
    if isinstance(n, Rel):
        return n
    r = explicit(n.R)
    return replace(n, L=explicit(n.L), R=r if isinstance(r, Rel) else replace(r, paren=True))


# --- predicates (three-valued: a pair (is_true, is_false)) -----------------

OPS = ["TRUE", "=", "<>", "<", "IS NULL", "IS NOT NULL"]


class Atom:
    def __init__(self, src, name, cols):
        self.cols = cols  # [(rel index, column)]
        self.op = src.sel(name + "_op", len(OPS))
        self.l = src.sel(name + "_l", len(cols))
        self.r = src.sel(name + "_r", len(cols) + 2)  # columns, or literal 0/1

    def eval(self, val):
        ln, lv = mux(self.l, [val(c) for c in self.cols])
        rn, rv = mux(self.r, [val(c) for c in self.cols] + [(False, 0), (False, 1)])
        ok = AND(NOT(ln), NOT(rn))
        t = f = False
        cases = [(1, EQ(lv, rv)), (2, NOT(EQ(lv, rv))), (3, LT(lv, rv))]
        for i, c in cases:
            t, f = OR(t, AND(EQ(self.op, i), ok, c)), OR(f, AND(EQ(self.op, i), ok, NOT(c)))
        for i, c in [(4, ln), (5, NOT(ln))]:
            t, f = OR(t, AND(EQ(self.op, i), c)), OR(f, AND(EQ(self.op, i), NOT(c)))
        other = AND(*[NOT(EQ(self.op, i)) for i in range(1, 6)])
        return OR(t, other), f

    def is_op(self, op, lcol):
        """The atom is syntactically '<lcol> <op> ...'."""
        return AND(EQ(self.op, OPS.index(op)), self._side(self.l, lcol))

    def eq_mentions(self, col):
        """'x = y' with col on either side."""
        return AND(EQ(self.op, 1), OR(self._side(self.l, col), self._side(self.r, col, 2)))

    def _side(self, sel, col, extra=0):
        if col not in self.cols:
            return False
        i = self.cols.index(col)
        if i:
            return EQ(sel, i)
        return AND(*[NOT(EQ(sel, j)) for j in range(1, len(self.cols) + extra)])

    def sql(self, name):
        l = name(self.cols[self.l])
        if self.op == 0:
            return "1=1"
        if self.op >= 4:
            return f"{l} {OPS[self.op]}"
        n = len(self.cols)
        r = name(self.cols[self.r]) if self.r < n else str(self.r - n)
        return f"{l} {OPS[self.op]} {r}"


class Pred:
    """[NOT] a1 (AND|OR) a2"""

    def __init__(self, src, name, cols):
        self.a, self.b = Atom(src, name + "_a", cols), Atom(src, name + "_b", cols)
        self.neg, self.conj = src.bool(name + "_neg", 0.2), src.bool(name + "_and", 0.7)

    def eval(self, val):
        (at, af), (bt, bf) = self.a.eval(val), self.b.eval(val)
        at, af = ITE(self.neg, af, at), ITE(self.neg, at, af)
        return (ITE(self.conj, AND(at, bt), OR(at, bt)),
                ITE(self.conj, OR(af, bf), AND(af, bf)))

    def top_conjuncts(self):
        """(condition, atom): the atom is a top-level conjunct."""
        return [(AND(self.conj, NOT(self.neg)), self.a), (self.conj, self.b)]

    def sql(self, name):
        a = self.a.sql(name)
        a = f"NOT ({a})" if self.neg else a
        return f"{a} {'AND' if self.conj else 'OR'} {self.b.sql(name)}"


# --- evaluation ------------------------------------------------------------

NULLEXT, ABSENT = -1, -2


@dataclass
class Query:
    tree: object
    tables: dict
    on: dict                                   # nid -> Pred
    where: list = field(default_factory=list)  # [(guard, Pred)]; None: skeleton
    guards: dict = field(default_factory=dict)  # nid -> guard value
    on_extra: dict = field(default_factory=dict)    # nid -> [(rel, col, const)]
    where_extra: list = field(default_factory=list)

    def val(self, tup):
        by = {r.i: self.tables[r.table] for r in rels(self.tree)}

        def f(c):
            s = tup[c[0]]
            return (True, 0) if s < 0 else by[c[0]].data[s][c[1]]
        return f

    def _natk(self, n, tup):
        if isinstance(n, Rel):
            return self.val(tup)((n.i, "k"))
        if not n.natural:
            raise ValueError("ambiguous k")
        (ln, lv), (rn, rv) = self._natk(n.L, tup), self._natk(n.R, tup)
        return AND(ln, rn), ITE(ln, rv, lv)

    def _on(self, j, tup):
        if j.kind == CROSS:
            t = True
        elif j.natural:
            (ln, lv), (rn, rv) = self._natk(j.L, tup), self._natk(j.R, tup)
            t = AND(NOT(ln), NOT(rn), EQ(lv, rv))
        else:
            t = self.on[j.nid].eval(self.val(tup))[0]
        return AND(t, self._extra(self.on_extra.get(j.nid, []), tup))

    def _extra(self, conjs, tup):
        out = True
        for r, c, k in conjs:
            n, v = self.val(tup)((r, c))
            out = AND(out, NOT(n), EQ(v, k))
        return out

    def _from(self, n):
        """[(present, slots)]: each result row is identified by the row slot
        it takes from every relation, so the list is exact as a multiset."""
        width = max(r.i for r in rels(self.tree)) + 1
        if isinstance(n, Rel):
            return [(e, tuple(s if i == n.i else ABSENT for i in range(width)))
                    for s, e in enumerate(self.tables[n.table].exists)]
        L, Rr = self._from(n.L), self._from(n.R)

        def merge(l, r):
            return tuple(b if a == ABSENT else a for a, b in zip(l, r))
        nl = tuple(NULLEXT if any(r.i == i for r in rels(n.L)) else ABSENT for i in range(width))
        nr = tuple(NULLEXT if any(r.i == i for r in rels(n.R)) else ABSENT for i in range(width))
        m = [[AND(lp, rp, self._on(n, merge(l, r))) for rp, r in Rr] for lp, l in L]
        out = [(m[i][j], merge(L[i][1], Rr[j][1])) for i in range(len(L)) for j in range(len(Rr))]
        if n.kind in (LEFT, FULL):
            out += [(AND(lp, NOT(OR(*m[i]))), merge(l, nr)) for i, (lp, l) in enumerate(L)]
        if n.kind in (RIGHT, FULL):
            out += [(AND(rp, NOT(OR(*[m[i][j] for i in range(len(L))]))), merge(nl, r))
                    for j, (rp, r) in enumerate(Rr)]
        if n.guard:
            g = self.guards[n.nid]
            out = [(AND(g, p), t) for p, t in out] + [(AND(NOT(g), p), t) for p, t in L]
        return [(p, t) for p, t in out if p is not False]

    def rows(self):
        out = []
        for p, t in self._from(self.tree):
            w = AND(*[OR(g is not None and NOT(g), q.eval(self.val(t))[0]) for g, q in self.where])
            out.append((AND(p, w, self._extra(self.where_extra, t)), t))
        return out

    # --- text (concrete sources only) ---
    def colname(self, c):
        t = next(r.table for r in rels(self.tree) if r.i == c[0])
        return f"r{c[0]}.{self.tables[t].phys(c[1])}"

    def from_sql(self, on=None, guard=None):
        on = on or (lambda j: self.on[j.nid].sql(self.colname) + self._extra_sql(self.on_extra.get(j.nid, [])))
        return "".join(t[1] for t in tokens(self.tree, on, self.guards, guard)).strip()

    def _extra_sql(self, conjs):
        # callers parenthesize; see where_sql/tokens
        return "".join(f" /*+*/ AND {self.colname((r, c))} = {k}" for r, c, k in conjs)

    def where_sql(self):
        ps = [f"({q.sql(self.colname)})" for g, q in self.where if g is None or g]
        ps += [f"{self.colname((r, c))} = {k}" for r, c, k in self.where_extra]
        return " AND ".join(ps) or "1=1"


def tokens(n, on, guards=None, guard=None):
    """The FROM clause as (kind, text, payload) tokens. guard, when given,
    renders a guarded join as a template construct instead of resolving it."""
    if isinstance(n, Rel):
        return [("REL", f" {n.table} AS r{n.i}", n.i)]

    def operand(c, right):
        ts = tokens(c, on, guards, guard)
        live = isinstance(c, Join) and (guard or not c.guard or guards[c.nid])
        if live and c.paren:
            return [("(", " (", None)] + ts + [(")", " )", None)]
        return ts
    left = operand(n.L, False)
    if n.guard and guard is None and not guards[n.nid]:
        return left
    kws = (["NATURAL"] if n.natural else []) + ([] if n.kind == INNER else [n.kind]) + ["JOIN"]
    out = [("KW", " " + k, k) for k in kws] + operand(n.R, True)
    if n.has_on:
        out += [("ON", " ON", n.nid), ("PRED", " " + _paren_or(on(n)), n.nid)]
    if n.guard and guard is not None:
        out = [("GUARD", f"\n@if-present(g{n.nid})\n", None)] + out + [("GUARD", "\n@endif\n", None)]
    return left + out


def _paren_or(s):
    # an appended conjunct must bind above the author's OR
    base, sep, extra = s.partition(" /*+*/")
    return f"({base}){extra.replace(' /*+*/', '')}" if sep else base


def nullable_sides(n, nullable=False, own="BASE", out=None):
    """Port of the frontends' collectFromItem: rel index -> (NullableSide, Join)."""
    out = {} if out is None else out
    if isinstance(n, Rel):
        out[n.i] = (nullable, own)
        return out
    nullable_sides(n.L, nullable or n.kind in (RIGHT, FULL), own, out)
    nullable_sides(n.R, nullable or n.kind in (LEFT, FULL), n.kind, out)
    return out


def mk_preds(src, tree, cols_of, only_skeleton=True):
    """A symbolic ON predicate per join; a guarded relation is visible only
    to its own join (R3)."""
    on = {}
    for j in nodes(tree):
        if j.has_on:
            vis = skeleton_rels(j.L) + skeleton_rels(j.R)
            on[j.nid] = Pred(src, f"on{j.nid}", [(r.i, c) for r in vis for c in cols_of(r)])
    return on
