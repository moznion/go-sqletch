# sqletch Design — 01: Template Scanner (Phase P1)

Deliverable: `internal/template` — turn template text (a `.sql` file,
or the view of a `.go` file that `internal/gosrc` makes, 13) into
`[]*QueryTemplate` (skeleton chunks + construct blocks with exact
spans), with all lexical-level errors reported. No database, no SQL
parser; this phase must be fully unit-testable in isolation.

Prerequisites: none (first phase).
Depends on: `internal/dialect` (the `LexerProfile` interface only),
`internal/diagnostics`.

## 1. Lexer profile

The scanner walks dialect SQL without parsing it. Everything
dialect-specific about *lexing* is captured in:

```go
// internal/dialect
type LexerProfile interface {
    // NextToken returns the next raw token starting at src[pos:].
    // Kinds: EOF, Whitespace, LineComment, BlockComment, String,
    // QuotedIdent, Ident, Number, ParamRef, PositionalParam, Cast,
    // Variable, Operator, LParen, RParen, Comma, Semicolon, Other.
    // A keyword is an Ident; the scanner compares its text.
    NextToken(src []byte, pos int) (Token, error)
}

type Token struct {
    Kind  TokenKind
    Start, End int
    Text  string // verbatim
}
```

The postgres profile (in `dialect/postgres/lexer.go`) handles:
single-quoted strings with `''` escapes and `E'...'`, dollar-quoted
strings (`$tag$ ... $tag$`), `--` line comments, nested `/* */`
comments, double-quoted identifiers, `::` casts (so `:param::text`
lexes as ParamRef + Cast + Ident), `:name` param refs, and operators
(`@>`, `<@`, `@@` come out as Operator tokens and can never be
mistaken for constructs, which are matched *before* operator lexing —
see §2).

The profile is intentionally *not* a full SQL lexer: it only needs to
be correct about token *boundaries* (so constructs, params, and clause
keywords are never found inside strings/comments/identifiers).

Where a literal, comment, or whitespace starts and ends must match
PostgreSQL's `scan.l` byte for byte, because the lexical policy
scanners read everything outside them as SQL (F16): dollar-quote tags
use `dolq_start [A-Za-z\200-\377_]` / `dolq_cont` (so `$é$…$é$` is one
string), whitespace is `[ \t\n\r\f\v]`, and an `E'…'` string absorbs
its quote continuations (`E'a'<newline>'\''` is one literal whose
continued segments keep backslash escapes). Numeric literals follow
`decinteger`/`hexinteger`/`octinteger`/`bininteger` (`_` separators,
`0x`/`0o`/`0b`), `numeric` takes at most one `.`, and `numericfail`
(`1..`) is the integer alone — absorbing `0..E0` as one number left
`$$` to open a dollar quote where PostgreSQL scans identifier `E0$$`.
The profile keeps `..` as two `.` tokens (DOT_DOT parses nowhere in
SQL; the policy scanners key qualified names on `.`), which is
byte-class identical. Trailing-junk forms (`1x`, `1_0$$`) are scan
errors to PostgreSQL. `FuzzLexerVsPgScan` checks these classes against
`pg_query.Scan`.

The Tier 2 profiles lex numbers the way their ground truth does, pinned
by engine-readings tests (`TestLexer_NumericLiterals*Readings`) rather
than a byte-class fuzzer. SQLite follows `tokenize.c` (bundled engine):
`_` only between digits, `0x` needs a hex digit, at most one `.`, an
exponent only before a digit; trailing identifier characters (`1x`) are
an illegal token to the engine and are not modeled. MySQL follows the
TiDB frontend (= the server's `MY_LEX_NUMBER_IDENT`): a digit run
continued by an identifier character is ONE identifier (`1abc`,
`1_000`, `1e`), `0x…`/`0b…` are numbers only when no identifier
character continues them, an exponent ends the number (`1e5abc` =
`1e5` + `abc`), and at most one `.`. A dot directly after a name
separates a qualified name, and what follows it is a name whatever it
looks like (`o.1limit`, `o.1e5`); after white space, `.1` is a number. No number form on either dialect
moves a literal/comment boundary (none of them opens with a digit
character), so these are token-boundary fidelity fixes, not class
fixes.

The MySQL profile's white space is space and `\t` to `\r`, form feed and
vertical tab included: the bytes that the server and TiDB skip. Both
refuse every other control byte between tokens
(`TestLexer_SpaceMatchesParser`, `TestMySQLLexer_SpaceMatchesServer`).

The MySQL profile lexes strings under the default `sql_mode`: a
backslash escapes the next character, and both `'` and `"` delimit a
string. `NO_BACKSLASH_ESCAPES` and `ANSI_QUOTES` move where a string
ends, and the session mode of the connection that finally runs a query
is not visible at generation time, so neither is modeled: the manual
requires connections without them (manual 04, manual 12 Boundary), the
generated `CheckSQLMode` method tests a session for them (design 06
§2.1), and a dev database session that has one is refused (design 04
§2.3).

SQLite unquoted identifiers continue through `$` (the engine's IdChar:
`SELECT a$b FROM t` runs); a leading `$` still opens an engine variable,
and a sqletch `:name` ends before `$` on every dialect (the template
parameter grammar is sqletch's). SQLite's IdChar also admits EVERY byte
>= 0x80 (accented letters, CJK, U+3000, invalid UTF-8). The frontend does
not rely on the rqlite/sql scanner to accept the same bytes; it bridges
both (`sqlite/ident_rewrite.go`): in every profile identifier, each `$`
and each non-ASCII rune is replaced by ONE `_` for the parse only. Byte
lengths may change but rune counts do not, and rqlite reports RUNE
offsets, so every position maps through the original's rune table to
the original bytes (runes decoded as rqlite's ReadRune does: an invalid
byte is one RuneError). A reflection walk over the WHOLE AST (no
hand-written walker to miss a node kind) then restores the name of every
unquoted `*rsql.Ident` spanning a rewritten word from the original bytes.
Fail-closed: a rewrite that becomes an rqlite keyword (`current$date` →
CURRENT_DATE) or a rewritten word not covered by an identifier node is a
parse error, so a rewritten name (which could collide with a real `a_b`)
never reaches a facade. The engine always receives the original SQL.

**Identifier comparison keys** (`dialect.IdentFolds`, owner decision
2026-11-17). Every engine-side name comparison goes
through a profile-supplied key, never a Go Unicode fold:

- `ColumnFold` — column names and output aliases. SQLite: ASCII letters
  only (sqlite3StrICmp: `É` ≠ `é`, the Kelvin sign is not `k`). MySQL:
  utf8mb3_general_ci's own lower-case table (`identfold_table.go`,
  extracted from the server by `TestMySQLIdentFoldTableMatchesServer`,
  `SQLETCH_UPDATE_IDENTFOLD=1` rewrites it) — Go's `strings.ToLower`
  merges strictly more (486 BMP pairs, e.g. `ẞ`/`ß`). PostgreSQL:
  identity (the facade already folds).
- `RelationFolds` → (may, must) — table names and aliases. MySQL's
  depend on `lower_case_table_names`, invisible offline: exact under 0
  (Linux default, the devdb container), case-insensitive under 1/2. The
  "may" key (MySQL: the column fold) joins names that could be one
  relation under SOME configuration; "must" (MySQL: exact) only those
  that are under EVERY one. SQLite/PostgreSQL: both keys equal their
  column key.

Fail-closed use: R3/R2 check a qualifier against EVERY relation it
may name (`resolver.byMay` is a multimap; a guard on any candidate must
cover the reference), and an unqualified column against every table a
relation may name (`mayTables`). Decisions that SKIP a check — subquery
shadowing (`scopeContains`), parameter nullability (doc 20 §3.3), the
L005 lint's `ColumnResolver` — use "must". The native MySQL oracle
accepts only what every configuration runs: qualifiers match exactly,
alias uniqueness uses the "may" key, columns the server fold
(`TestNativeDifferential` pins it against the server). The previous
single Unicode-folded slot let an unguarded `a` (or `é` on SQLite)
overwrite a guarded `A` (`É`) and let `a` shadow a guarded `A` in a
subquery — missed SQLETCH115, pinned by `TestF3_MySQLCaseVariant*` /
`TestF3_SQLiteNonASCII*`. Policy designation keys on "may" too (doc 14
§11.10): `strings.EqualFold` UNDER-matched MySQL — `İTEMS` reads `items`
under lower_case_table_names=1 but was not designated, so it shipped
unscoped. The nullability analyzer applies hazards through "may" and
non-null grants through "must" (design 05 §2b).

**Keywords are recognized ASCII-only** (`dialect.ASCIIUpper`), as every
engine's keyword lookup does: MySQL 8.4 and SQLite accept `lımıt`,
`unıon`, `offſet` as ordinary identifiers (even as table aliases), and
PostgreSQL's lookup downcases ASCII only. `strings.ToUpper` maps `ı`→`I`
and `ſ`→`S`, so every lexical scanner (template, policy, rules, lint,
the MySQL relation locator, SQLite's RIGHT/FULL JOIN detector) used to
read them as LIMIT/UNION/OFFSET/CASE/RIGHT. Never upper-case a token
with `strings.ToUpper` to compare it with a keyword. Builtin function
names likewise (`TargetItem.FuncName`, design 05 §2): PostgreSQL exact,
MySQL/SQLite `dialect.ASCIILower`.
Type names likewise (each dialect's `TypeMap.TypeByName` for `-- @param`
/ `-- @column` hints, and SQLite's `AffinityRef` over engine decltypes)
fold with `dialect.ASCIILower`/`ASCIIUpper`: PG 16 says `type "İnt4" does
not exist`, MySQL 8.4 rejects `bİgint` (ERROR 1064), and
sqlite3AffinityType matches its substrings ASCII-only — `ıntext` is TEXT
affinity, which `strings.ToUpper` used to read as INTEGER.
Whitespace around and inside a type name is ASCII too
(`dialect.ASCIITrimSpace`/`ASCIIFields`): `bigint<U+00A0>unsigned` is one
word to MySQL, `DATE<U+00A0>` no DATE to SQLite.

Downstream limits stay: a `$` result-column name is SQLETCH307 (no
collision-free Go spelling; alias it), as is a caseless one like `名前`
(no exported Go spelling); accented names become exported fields
(`prénom` → `Prénom`). A `$` or non-ASCII alias bound to a policy
placeholder is SQLETCH125 (doc 14 §11.3, no quoting facility).

**Line comments end where the dialect's engine ends them** (security
audit F11/F12, owner decision 2026-10-21). PostgreSQL's scanner (and
pg_query, which shares it) ends a `--` comment at `\n` **or** `\r`
(`scan.l`: `non_newline [^\n\r]`), so the postgres profile does too.
The MySQL server, the TiDB frontend, SQLite and the rqlite frontend end
`--` (and MySQL `#`) comments **only at `\n`**, so those profiles do
too. MySQL's `--` opens a comment only before a whitespace/control byte
or at end of input; the server's test is `my_isspace || my_iscntrl`
(0x00–0x20, 0x7F) and TiDB's is `unicode.IsSpace` on the byte (`\t`
`\n` `\v` `\f` `\r` space, 0x85, 0xA0). The profile opens a comment on
the bytes both agree on (`\t`–`\r`, space, EOF) and **refuses** the
disputed ones (other control bytes, 0x7F, 0x85, 0xA0) with a lex error
(SQLETCH001): no reading can match both, so it fails closed. The same
test applies inside a run of operator characters, because the server
lexes each `-` on its own: `1+--<VT>:x` is `1+` followed by a comment,
and `:x` is no parameter.

**Comments whose content is SQL to one side only are refused** on MySQL
(`SQLETCH001`). The server executes the content of `/*! … */`, where the
profile would see a comment. The TiDB parser reads the content of
`/*T! … */` as SQL, with or without a feature list, where the server sees
a comment; an opening quote in it would make the parser take the SQL
after the comment for a string. Every check that reads the tree would then
judge another statement than the one that runs.

**A lone `\r` (CR not followed by LF) outside a string literal or
quoted identifier is SQLETCH024, on every dialect.** The engines
disagree on whether it ends a line comment, and sqletch's readers of a
query (weave idempotence, Enforce, `WhereKwEnd`/`TailStart`, relation
location, placeholder counting, the diagnostic line map, the LSP's
line model, and the Go compiler, which discards CRs from raw string
literals) need not agree with the engine either. Before the fix the
MySQL/SQLite profiles ended comments at a lone CR, so
`WHERE o.status = :status -- open only<CR> AND o.tenant_id = :tid` had a
tenant conjunct that sqletch credited but the engine read as comment
text, and `FROM orders -- newest<CR>ORDER BY id` had the woven `WHERE`
land inside the engine's comment — silent cross-tenant leaks. Rejecting
the byte removes the disagreement instead of picking a side; the check
is applied uniformly (PostgreSQL included) because a CR-only file is
the only legitimate source and converting it to LF is trivial. CRLF is
unaffected (CR then LF; on MySQL/SQLite the CR is part of the comment
text, on PostgreSQL it ends it — the following LF ends the line either
way). The check (`fileScan.checkLoneCR`) is a separate pass over the
profile's token stream, so quoting is the profile's own; a CR inside a
string or quoted identifier is data and stays legal.

This **replaces** the earlier (2026-08-19, audit LOW) behavior of
ending line comments at a lone `\r` in all three profiles so CR-only
(classic-Mac) files would scan: such a file is now SQLETCH024 (one
diagnostic per lone CR, capped per code), never silently zero queries.

A single leading UTF-8 BOM (`EF BB BF`) is skipped as leading trivia at
the scan entry point (`ScanFile`) **without rewriting the buffer**, so
all spans keep indexing the original bytes (the LSP's UTF-16 mapping
relies on this). Only the first BOM is skipped; a second, or a BOM
anywhere but the very start, is ordinary content, read as the engine
reads it. To SQLite, U+FEFF is white space where a token can start and an
identifier character inside one: `FROM <U+FEFF>orders` reads the table
`orders`, and `FROM x<U+FEFF>` a table of another name. The SQLite
profile lexes both that way, so policies and R1–R9 see the relation the
engine reads, and the parse gets a blank in place of a U+FEFF between
tokens. SQLite's other white-space bytes are `\t`, `\n`, `\f`, `\r` and
the blank; a vertical tab continues such a run but cannot start one.
`TestLexer_WhitespaceMatchesSQLite` checks the profile against the
bundled engine.

## 2. Construct recognition

Constructs are matched at token boundaries, before the profile's
operator rule, by exact lowercase match against the fixed vocabulary:

```
@if-present( ident ("," ident)* )   ... @endif
@when( ident op literal )           ... @end
@choose( ident )                    @case( ident ) ... [@default ...] @end
@order-by( ident )                  @key( ident ) ... [@default ...] @end
@filter-tree[!]( ident )            @predicate( ident ) ... @end
@in( :ident )
```

Anything else starting with `@` falls through to the profile
(PostgreSQL operators, MySQL and SQLite variables).

Matching rule: `@` followed immediately by a known keyword followed by
`(` or a token boundary. `@if-presentx` is not a construct (falls
through). Where the engine reads `@name` as a variable
(`dialect.AtVariables`), a word that goes on as such a name is none
either: `@end_date` and `@in1` on MySQL and SQLite, `@end.x` on MySQL.
Elsewhere `@default.5` is the construct with the body `.5`.
`@if-present (` with a space is diagnostic `SQLETCH001`
("construct arguments must follow immediately") — strictness keeps the
grammar unambiguous and formattable.

Inside a construct body only the words that end that body are markers,
and a word that opens or closes a block, or `@in`, is a diagnostic. `@case`,
`@default`, `@key` and `@predicate` in the body of another construct are
SQL text, which the profile lexes: an operator and a name on PostgreSQL
(`@key` is an absolute value), a user variable on MySQL, and on SQLite a
bind variable, refused as `SQLETCH011` like any other (§7).

Guard-argument idents must be `snake_case` (`[a-z][a-z0-9_]*`);
violations are `SQLETCH002`.

## 3. Query splitting and annotations

A file is split on `-- name: <Name> :<annotation>` header comments
(sqlc-compatible). Rules:

- Header must precede any non-comment token of its query. Statements
  without a header: `SQLETCH003`.
- `<Name>` starts with a letter and holds letters, digits and `_`;
  duplicates within one target: `SQLETCH004` (within a file here,
  across files by the pipeline and the offline checker).
- One statement per query (a single `;` terminator, optional for the
  last query in a file). Multiple statements under one header:
  `SQLETCH005`.

## 4. Clause-context tracking

The scanner maintains a coarse clause context to (a) record where each
construct appeared, (b) lift separators correctly, and (c) reject
constructs at non-slot positions *early* with good messages (the
authoritative check is R1 in P2; the scanner's rejection is a fast
path covering the obvious cases).

Context is tracked only at paren depth 0 (top level of the statement),
transitioning on keywords:

| Keyword seen (depth 0) | Context becomes |
|---|---|
| `SELECT` | `Projection` |
| `FROM` | `From` |
| `JOIN` / `LEFT` / `RIGHT` / `FULL` / `CROSS` / `INNER` | stays `From` |
| `WHERE` | `Where` |
| `GROUP` | `GroupBy` |
| `HAVING` | `Having` |
| `ORDER` | `OrderBy` |
| `LIMIT` / `OFFSET` / `FETCH` / `FOR` | `Tail` |
| `UPDATE` | `UpdateTarget` → `Set` after `SET` |
| `INSERT` | `InsertTarget` → `InsertColumns` after `(` … |
| `VALUES` | `Values` → `InsertValueRow` after `(` |
| `RETURNING` | `Returning` |

A word is a name, not a keyword, whatever its spelling, when it stands

- directly after `AS` (`o.id AS where`, PostgreSQL;
  `dialect.NameAfterAS`),
- after a dot (`f.select`, PostgreSQL and MySQL), or
- directly before a dot (`select.id`, MySQL).

Such a word leaves the context and the recorded clause offsets alone.
Read as a keyword, `f.select` in a WHERE would open a `Projection`. A
`@choose` behind it would be accepted as an expression of the select
list, and a case body with an OR would stand unparenthesized beside the
other conjuncts, a woven policy conjunct (design 14) included.

Inside parens (subqueries, function calls) the context is `Nested`,
and **any construct there is `SQLETCH006`** — constructs are top-level
only (R1); the optional items of an `INSERT` column list and of a
`VALUES` row are the exception. This is precise at scanner level because
paren depth is exact even without parsing.

Constructs are accepted in these contexts:

| Context | Constructs |
|---|---|
| `From` | `@if-present`/`@when` join item |
| `Where`, `Having` | `@if-present`/`@when` conjunct, `@filter-tree`, `@in` |
| `Set`, `InsertColumns`, `InsertValueRow` | `@if-present`/`@when` item |
| `Projection` | `@choose` over one expression |
| where an `ORDER BY` or `GROUP BY` clause can start | `@choose` over the whole clause, `@order-by` (`ORDER BY` only) |

Constructs in any other context: `SQLETCH007` with a message naming the
allowed slots (this also cleanly rejects the projection example from
the spec's Rejected Examples).

## 5. Separator lifting

Per P2 (spec premise), the leading separator belongs to the composer,
not the fragment. In a `Where` block the scanner requires the body to
start with `AND` (token, not substring) and strips it (`Sep = SepAnd`).
Bodies not starting with `AND`: `SQLETCH008` ("write the conjunct as
`AND <predicate>`; sqletch owns the separator"). Join items have
`SepNone`; `checkJoinFront` anchors them instead, below. `SET` and
`INSERT` items start with a comma, which is stripped the same way
(`SepComma`).

A guarded join stands between two FROM items, so both sides of its
start are checked (`checkJoinFront`, `SQLETCH008`):

- The skeleton text before the marker must not end in a word that a
  following join completes: `INNER`, `LEFT`, `RIGHT`, `CROSS`,
  `NATURAL`, `OUTER` or `AS`. In `a LEFT @if-present(x) JOIN b …
  @endif JOIN c …` the `LEFT` binds to `c` when the guard is off. A
  word is a name, and accepted, where the token in front of it needs a
  name or an operand: behind a dot, `AS` (unless that `AS` is a name
  behind a dot itself, `FROM public.as LEFT`), `INDEXED BY` or an
  operator (`INDEXED BY left`, `ON a.x = left` on SQLite). SQLite takes
  `LIKE`, `GLOB`, `REGEXP` and `MATCH` as operators and as names: behind
  an operand, or behind one and `NOT`, they are operators, and behind a
  relation or an operator names (`operatorAt`). The skeleton
  text must not end in such a token either (`ON a.x =`): the join's
  first word would be read as the name.
- `only` is an alias or a table on SQLite, and PostgreSQL's keyword only
  at the start of a FROM item. There the scanner cannot tell the two
  apart and refuses both readings: `FROM ONLY indexed by` (a table
  `indexed` with the alias `by`; `AS by` passes) and `FROM only INDEXED BY
  left` (a table `only`; `FROM main.only` passes) in front of an optional
  join.
- The body must start with `JOIN`, `INNER`, `LEFT`, `RIGHT`, `CROSS`,
  `NATURAL`, `FULL` or `STRAIGHT_JOIN` (a comma passes here; R2 refuses
  it). Any other first token (an alias, call arguments,
  `TABLESAMPLE`) belongs to the relation before the marker, which would
  be another relation when the guard is off. An index hint (`USE`,
  `FORCE`, `IGNORE`, `INDEXED`, `NOT`) in front of the join keyword is
  accepted, because it changes only the plan. `FULL`, `STRAIGHT_JOIN`
  and the hint words are aliases on the dialects that do not have the
  syntax; there the join probe refuses the body (02 §4).

The end of a guarded fragment is anchored the same way
(`checkGuardTail`, run when the query is finalized). The first
significant skeleton token after the end marker — comments skipped,
identifiers ASCII-uppercased, quoted identifiers and strings never
keywords — must be one that cannot extend the fragment's last node.
Anything else is `SQLETCH008`: the text would attach to the fragment
when its guard is on and to the item before it when the guard is off,
and both shapes can be valid SQL (`AND b = :x @endif IS NOT TRUE`).

| Slot | Tokens accepted after the end marker |
|---|---|
| WHERE/HAVING conjunct | `AND`, `GROUP`, `HAVING`, `WINDOW`, `ORDER`, `LIMIT`, `OFFSET`, `FETCH`, `FOR`, `UNION`, `INTERSECT`, `EXCEPT`, `RETURNING`, `ON`, `LOCK`, `;` |
| Join item | `JOIN`, `INNER`, `LEFT`, `RIGHT`, `CROSS`, `NATURAL`, `FULL`, `STRAIGHT_JOIN`, `,`, `WHERE`, the clause keywords of the conjunct row except `ON` and `LOCK`, `;` |
| SET item | `,`, `WHERE`, `FROM`, `RETURNING`, `ORDER`, `LIMIT`, `;` |
| INSERT column / VALUES item | `)` (a comma is left to R7, `SQLETCH119`) |

The end of the statement and a following guarded fragment,
`@choose` or `@order-by` are accepted in every slot: each emits a
complete clause item of its own. A `@choose` with an empty `@default`
and an `@order-by` without a non-empty `@default` can emit nothing, so
the token behind them is judged as well, as if the construct were not
there. A following inline `@in` is refused,
because it renders an operator applied to the fragment's last operand.

`checkSortTail` anchors the end of these constructs themselves
(`SQLETCH008`). After an `@order-by`, and after an `ORDER BY` or
`GROUP BY` `@choose` with an empty `@default`, the next token must be a
clause keyword, `;` or the end: in the shape where the construct emits
nothing, other text continues the clause in front of it
(`WHERE p @order-by … @end OR q`). An `@order-by` with a `@default` is
held to it too, because a selected key can carry its own `DESC`.

None of the conjunct and SET tokens is an operator in any dialect, so
after a complete expression none of them continues it, reserved or
not. A join item can end in a relation name (`CROSS JOIN v`), where a
word the dialect does not reserve is read as that relation's alias. A
join-slot keyword is therefore accepted unconditionally only when it
can never be an alias: `JOIN`, `INNER`, `LEFT`, `RIGHT`, `CROSS`,
`NATURAL`, `WHERE`, and the clause keywords the profile reports
through `dialect.ReservedClauseKeywords`. Any other listed keyword
(`FULL` on MySQL, `OFFSET` on MySQL and SQLite, …) is accepted only
when the fragment holds an `ON` or `USING` at paren depth 0, after
which no identifier can follow. A comma is accepted after every join
item: it ends the FROM item in every dialect (it binds looser than a
join on PostgreSQL and MySQL and is a join operator of its own on
SQLite), so it extends neither a join qualification nor a relation
name. `@filter-tree` shares the conjunct
row and the `@in` refusal (`checkFilterTreeTail`).

The tail check judges only the token after the fragment. That the
fragment itself is one complete node is R1's probe (02 §4).

The stored `Body` is the verbatim bytes after the lifted separator,
trimmed of leading/trailing white space but **not** re-indented
(fragment bytes are sacred; P2 premise).

A body whose last token is a line comment keeps the newline that ends
the comment (`closeLineComment`, every body kind: guarded fragments,
`@case`/`@default`, `@key`, `@predicate`). The renderer and the
runtime put text directly after a body (`)`, `, `, ` DESC`, the
skeleton text on the terminator's line); without the newline the engine
reads that text as part of the comment. The body's span names the
trimmed text, and the formatter writes the body without this newline.

Nested constructs inside a body (a guard within a guard, R5) are
`SQLETCH012`, with the multi-parameter-guard rewrite as the hint; the
scanner skips the nested block with a marker stack so one mistake does
not cascade.

## 6. `@choose` block structure

Grammar checks done here (lexically):

- At least one `@case`. `@default` at most once, last. `SQLETCH009`.
- Case names unique per block, `snake_case`. `SQLETCH002`/`SQLETCH009`.
- In a clause position, every case body must itself start with
  `ORDER BY`, or every one with `GROUP BY` (token check); only
  `@default` may be empty. Otherwise `SQLETCH009`. The composer owns
  nothing inside a case body: the whole clause text is the case body,
  and clause omission (R6) = emitting an empty default.
- In the projection, every body is one expression, and none may be
  empty, `@default` included (`SQLETCH009`): an empty one would change
  the result shape (R2).

## 7. Parameter collection

Every `ParamRef` token inside skeleton and bodies is recorded into
`QueryTemplate.Params` with the spans of all its occurrences and
whether each occurrence is inside a guarded block (and which guards).
This is raw data for R9 (P3); the scanner itself only rejects
malformed names (`SQLETCH002`) and positional refs (`$1`, `?` —
`SQLETCH011`, "named parameters only"). The token kind is the lexer
profile's to assign, and a profile gives it to every spelling its
engine reads as a bind variable. For SQLite that is `?` with digits,
and `$`, `@`, `#` or `:` followed by identifier characters, with `::`
allowed among them and an optional parenthesized suffix (`$name`,
`@name`, `#name`, `:1`, `$::name`, `$name(x)`); a `:` directly before
an identifier start is a sqletch parameter. A `@` ends the SQLite
profile's operator run, because no SQLite operator holds one: `=@name`
is `=` and a variable, and a construct can directly follow an operator.
SQLite binds NULL to a variable that sqletch did not bind instead of
failing, and the variable takes a bind index of its own, which shifts
the values behind it. So the profile follows the engine's tokenizer, and
a test prepares every spelling class on the bundled engine to compare
the two.

The composer writes a placeholder where the template has a `:name`, and
the placeholder must stay a token of its own: the rules and the policy
weaver read the template's tokens, the engine the composed text's.
PostgreSQL's `$1` joins a name before it (`AND:a` would be the name
`AND$1`) and a `$`, with which it opens a dollar quote. In
`$:a$$ <> '' OR TRUE --$$` the scanner sees one string where the server
would see an `OR`. `checkParamBoundaries` lexes the token before each
parameter together with the placeholder and refuses the template with
`SQLETCH001` when they are one token. A `?` joins nothing before it, so on
MySQL and SQLite `AND:a` stays legal. Behind it MySQL accepts no
identifier character: in `:a$b` the `?` would be no parameter, and that is
`SQLETCH001` too.

The same holds around a construct. An inactive fragment emits nothing,
so the text before it and the text after it touch, and a body is
trimmed, so the text after the end marker touches the body's last word:
`r@if-present(q) AND … @endifAND (…)` would be composed as `rAND (…)`
when `q` is absent, a function call.
`checkConstructBoundaries` walks the items with every way the text so
far can end (each case, sort key with and without `DESC`, default, the
empty fragment) and lexes that end together with the start of each text
that can follow. Two tokens that would be read as others are
`SQLETCH001` at the construct, and so are a name and a quote that the
engine reads as the start of one literal where the profile has two tokens
(`dialect.LiteralPrefixes`: `x'…'`, `U&"…"`), and a token that the engine
ends elsewhere, or refuses, because of what follows it
(`dialect.TokenTail`: `1.5AND` is an error to PostgreSQL and SQLite and two
tokens to MySQL, `?AND` is an error to MySQL). Only combinations that some
call composes count: fragments with one guard are on or off together, and
a `@when` parameter has one value. White space before the construct and after
its end marker always keeps them apart, and a composed text never gets a
separator of its own for this. The WHERE that the policy weaver synthesizes in
front of a clause construct gets a blank when it would join the word
before it (`orders o@order-by(…)`).

## 8. Guard-bit assignment and encoding limits

Guard atoms get bits in first-appearance document order (stable across
runs by construction). >64 atoms: `SQLETCH010`. Multiple blocks with
the same guard *set* share nothing structurally (they remain separate
fragments) but naturally share bits per atom.

`checkEncodingLimits` enforces the shape key's other two bounds under
the same code: **≤64 `@order-by` keys per block** (sequence elements
pack as `key<<1|desc` into a uint8, and the used-key masks in
`shape.orderOptions` and `runtime.OrderSeq` are 64 bits) and **≤255
`@choose` ordinals per block**, counting the `@default` body
(`ShapeKey.Choices` is one uint8 per block). It also bounds the *bind
plan*: **≤32767 parameters per query** (`SQLETCH013`), because
`runtime.Bind.Idx` is an int16.

These are refusals, not policy knobs: past them the encoding truncates
and composes a *different* query — the wrong `@choose` case, the wrong
sort column, the wrong bound value — with no error at any layer.
`runtime` re-checks the shape-key bounds (`ErrShapeKeyLimit`) so a
codegen/scanner disagreement surfaces as an error instead of wrong SQL,
and `internal/codegen` pins the two ends' constants against each other.

## 9. Output invariants (checked by debug assertions + tests)

- Concatenating `Skeleton.Text` and construct raw spans in order
  reproduces the input file byte-for-byte (nothing lost, nothing
  invented).
- Every `Span` is within file bounds, non-overlapping, ordered.
- No construct tokens remain inside any `Skeleton.Text` or `Body`.
- **Diagnostic spans are in bounds too**, not just item spans. Several
  "empty body" diagnostics point at the character *after* a marker
  (`span(p, p+1)`); when the marker ends at EOF there is no such
  character. Because consumers index the source with these spans — the
  excerpt renderer, and the LSP's UTF-16 position conversion — the
  clamp lives in `fileScan.span`, the single span constructor, making
  the invariant structural rather than a per-call-site obligation.

## 10. Testing & acceptance criteria

- Table-driven token tests for the postgres lexer profile: strings
  (incl. dollar-quoted with tags), nested comments, `::` vs `:name`,
  `@>` vs `@if-present`.
- Table-driven scanner tests (`scanner_*_test.go`): the accepted
  templates scan into the expected items, and each rejected one yields
  its documented diagnostic where the scanner is the detecting layer.
- Fuzz test: `FuzzScan` must never panic and must uphold the §9
  invariants on arbitrary input — item-span contiguity on input that
  scans successfully, and in-bounds diagnostic spans (plus a panic-free
  `RenderExcerpt`, whose caret geometry does rune arithmetic over bytes
  that need not be valid UTF-8) on input that does not. It runs **every
  lexer profile** per input: the quoting rules are what differ between
  dialects (dollar quoting, backticks, bracket quoting) and are exactly
  where a scanner mis-tracks state, so a postgres-only target left two
  of the three unexercised. Crashing inputs are committed under
  `testdata/fuzz/FuzzScan/` to pin the regression; CI uploads any it
  finds as an artifact, since the runner's copy is otherwise discarded.
- Acceptance: all Use Case 1/3 templates scan into the expected
  structure; diagnostics carry correct spans.
