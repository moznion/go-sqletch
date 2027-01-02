# sqletch Design — 28: Column encryption

Status: implemented. Adds the `encryption` block to `sqletch.yaml`, one
check to `cli.resolvedChecks`, and encryption to the code of packages that
use an encrypted column. No change to the scanner, the renderings, the
cache or its fingerprint. The user's view is manual chapter 16.

## 1. Scope

A declared column holds ciphertext of
[go-reseal](https://github.com/moznion/go-reseal). Generated code encrypts
what it binds to the column and decrypts what it scans from it. The
compiler's part is to prove, for every shape, that

1. no statement stores anything in the column except one encrypted
   parameter or NULL;
2. no statement gives the stored bytes to the caller, or to an expression,
   as if they were the value;
3. the record a value is bound to is the row that holds it.

`encryption.raw_queries` lists the statements for which none of this holds.
Database-side encryption, searchable encryption and blind indexes are out
of scope.

## 2. Decisions

| | Decision | Reason |
|---|---|---|
| D1 | Columns are declared in `sqletch.yaml`, by table column, not per query | A query that forgets an annotation would store plaintext. |
| D2 | `record` is mandatory | Without it a ciphertext can be copied between rows; go-reseal binds to a record for this reason. |
| D3 | Unknown use is refused, with `raw_queries` as the one way around | The list is a short text to review. |
| D4 | `New` takes a `Ciphers` value, in packages that use an encrypted column only | A missing cipher is a compile error at the one place that creates `Queries`. A field left nil fails the call (`runtime.ErrNoCipher`), never stores plaintext. |
| D5 | `runtime` does not import go-reseal | Only encrypting packages need the dependency. `runtime.ColumnCipher` is the interface both engines' ciphers satisfy (`RecordIdentifier` is an alias of the same unnamed struct type). |
| D6 | Decryption runs after the last row is read | A key provider may use the same pool; with one connection it would deadlock. |
| D7 | One value that does not decrypt fails the whole call | A partial result would hide a changed value. |
| D8 | The purpose, key name and record are constants of the generated code | They are part of the stored data and belong in review. |

## 3. Configuration

`config.validateEncryption` checks what needs no schema (SQLETCH301).
`encryption.Compile` resolves the block against the snapshot once per
catalog, in `pipeline.Run` and in the OfflineChecker's `catalogMemo`.
Its findings are SQLETCH139 at the config path:

- the column exists in exactly one relation, which is a table: the writes
  to the table behind a declared view would go unnoticed. It has a binary type
  (`dialect.StorageBinary`; not MySQL `binary(n)`, which pads) and no
  default, which the server would store as plaintext;
- every record column has a type whose stored value has one form
  (`dialect.StorageKinds`): integers, uuid, binary, and character types
  without padding and with byte equality. MySQL character types are out
  (collation), and so is PostgreSQL `bpchar`. An encrypted column
  identifies no record;
- tables that share rows by inheritance declare the column alike, and any
  other two columns have different purposes;
- the snapshot records inheritance and view reads. `generate` takes an
  older snapshot again (`catalogPredatesPolicyRecords`), `check` and the
  editor report it.

## 4. The check

`(*encryption.Set).Check` runs for each query over **every** verification
rendering and returns a `Plan`: the encrypted parameters and result columns
with, for each record column, the parameter or result column that gives its
value. It uses `dialect.ColumnFlows`, which each facade implements:

- `Writes`: the assignments of VALUES rows, SET lists and conflict arms,
  with the kind of value (one parameter, NULL, other);
- `Equalities`: top-level `column = parameter` conjuncts of WHERE;
- `Items`, `Ordinals`, `Distinct`, `NullTests`, `NestedStar`, `Unlisted`.

The facades are whitelists: what they do not recognize is `WriteOther`, or
is left out, and the check then refuses.

Every reference to an encrypted column (`Tree.ColumnRefs`) has to be
*placed*: a select item or a null test. The rest is SQLETCH137. Names
compare under the "may" folds, and a name with more than one reading counts
as each of them. In a set operation, whose operands `Relations` does not
tell apart, every reference that spells an encrypted column of a named
table counts as one. Whole-row references and nested stars are refused
where they can hold the column.

The engine is asked as a second opinion (`checkSources`): the number of
result columns that it attributes to an encrypted column must be the number
that the text shows. This catches what the text does not say, such as a
view's column. A result of binary type from an undeclared relation that
shares rows with an encrypted table is refused as well.

**Record.** For an INSERT the record is the parameters of the same VALUES
row. For an UPDATE it is the WHERE equalities on the target, which hold for
every updated row. For a result it is result columns of the same table, or
the equalities. The parameter must be in the skeleton, not optional, and of
the column's storage kind. When a table with a returned encrypted column is
named twice, the pairing of value and record is not certain and the
statement is refused. SQLETCH138 reports a missing record and a write to a
record column of an existing row.

An integer key has a second name that can be written: `rowid`, `_rowid_` and
`oid` on SQLite, `_rowid` on MySQL (`dialect.Resolution.RowKey`). A write to it
counts as a write to every record column that can be that key, unless the table
declares a column of the name. The catalog does not name the key, so the check
takes each integer NOT NULL record column, on SQLite one with a default (an
INTEGER PRIMARY KEY is recorded with one). An INSERT that stores a record column
twice in a row is refused: SQLite keeps only one of the values.

On MySQL an inserted 0 in an AUTO_INCREMENT column becomes the next value
(`dialect.ZeroTakesNextValue`), so the generated code refuses 0 there. The catalog
does not tell AUTO_INCREMENT from another default, so it refuses an inserted
0 in every integer record column with a default.

## 5. Generated code

`internal/codegen/encryption.go` holds all of it.

- Parameters are sealed in `writePreamble`, so `Explain<Query>` binds the
  same values. A failure is a rejection (`ObserveReject`).
- Result columns are scanned into `*[]byte` and opened after the rows are
  read, before the exec event, which then reports a failure.
- `encryption.gen.go` declares `Ciphers` and `NewCiphers`. `NewCiphers` is
  generic over the cipher type, so that it accepts `*reseal.Engine` and
  `*managed.Engine`.
- A package without an encrypted value in its queries gets no new byte.

`runtime.RecordInt`, `RecordText`, `RecordUUID`, `RecordBytes` and
`RecordFixedBytes` give a value the form it is bound to. **The forms are
stored data**: a change makes existing values unreadable.
`TestRecordValueForms` pins them.

## 6. Conditions

The guarantees of §1 hold for statements that sqletch generates, under the
committed schema. They do not cover triggers and functions, other programs,
a nondeterministic or case-insensitive collation on a text record column,
a view that computes from the encrypted column,
or a relation outside the snapshot that reaches the encrypted table. Manual chapter 16 states
them for users.

## 7. Tests

- `internal/cli/encryption_test.go`: one table of accepted and refused
  statements for all dialects, through the real pipeline; the accepted
  ones are compiled. The server variants are in
  `encryption_devdb_test.go`.
- `internal/e2e/encryption_devdb_test.go` (`TestEncryptionRoundTrip*`): the
  generated module with the real go-reseal on all three engines, over a
  pool with one connection.
- `internal/dialect/*/columnflow_test.go`: the facades against one table.
