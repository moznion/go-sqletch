# Column encryption

sqletch can encrypt the values of a column in the application, with
[go-reseal](https://github.com/moznion/go-reseal). You declare the column
in `sqletch.yaml`; the generated code then takes and returns the
plaintext, and the database holds only ciphertext. Every query that would
store plaintext in the column, or use the ciphertext as if it were the
value, is an error at `generate` and `check`.

## Setting it up

The column has a binary type: `bytea` on PostgreSQL, `varbinary(n)` or a
blob type on MySQL, `BLOB` on SQLite. A stored value is 45 bytes longer
than the plaintext, which may have up to 1 MiB.

```sql
CREATE TABLE users (
    tenant_id  bigint NOT NULL,
    id         bigint NOT NULL,
    email      bytea,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);
```

```yaml
encryption:
  columns:
    - column: users.email          # [schema.]table.column
      purpose: account.email.v1    # the ID of the reseal scope
      key_name: pii                # the key set of the engine
      record: [tenant_id, id]      # columns that identify the row
      type: string                 # Go type of the plaintext: string (default) or bytes
  raw_queries: [RawUserEmails, RotateUserEmail]   # queries that see the stored bytes
```

`record` is required. A value is bound to the row it was written for, so a
ciphertext that someone copies to another row, or to another column, does
not decrypt there. List the columns of a unique key that never change.

**`purpose`, `key_name`, the `record` names and their order are part of
the stored data.** After a change of one of them, existing values no longer
decrypt: decrypt them with a cipher of the old settings and encrypt them
with one of the new, through a [raw
query](#key-rotation-and-other-work-on-the-stored-bytes). Give every column
a purpose of its own; only tables that share rows, such as the partitions of
one table, have the same one.

At start-up, pass the engine to the generated `NewCiphers`:

```go
engine, err := reseal.NewStatic(reseal.StaticConfig{ /* key metadata, KeyProvider */ })
if err != nil { … }
ciphers, err := gen.NewCiphers(engine) // a *managed.Engine works too
if err != nil { … }
q := gen.New(pool, ciphers)
```

`New` takes the ciphers only in a package whose queries use an encrypted
column. Other packages are generated as before.

## Queries

```sql
-- name: AddUser :exec
INSERT INTO users (tenant_id, id, email) VALUES (:tenant_id, :id, :email);

-- name: GetUser :one
SELECT id, tenant_id, email FROM users WHERE tenant_id = :tenant_id AND id = :id;

-- name: PatchUser :execrows
UPDATE users SET updated_at = now()
@if-present(email)
  , email = :email
@endif
WHERE tenant_id = :tenant_id AND id = :id;
```

`AddUserParams.Email` and `GetUserRow.Email` are `optional.Option[string]`
here, because the column is nullable. SQL NULL is stored and returned as
NULL and is not encrypted: who reads the database sees which values are
missing.

On MySQL and SQLite the parameter needs an annotation, as always. Name the
type of the *column*: `-- @param email: blob`.

### What a query has to give

To encrypt or decrypt, the generated code needs the value of every
`record` column:

| Statement | Where the record comes from |
|---|---|
| `INSERT` | the parameters that the same row stores in the record columns |
| `UPDATE` | `column = :param` conditions of the `WHERE` clause, joined by `AND`, outside of any optional block |
| `SELECT`, `RETURNING` | the record columns among the result columns, or such conditions of the `WHERE` clause |

A condition that a [policy](12-policies.md) adds counts like one you wrote.
Anything less is `SQLETCH138`. Two cases need another shape:

- **The database generates the id.** The id is not known when the value is
  encrypted. Generate the id in the application. If the column is nullable,
  you can also insert the row without the value, with `RETURNING id`, and set
  the value with an `UPDATE` in the same transaction.
- **An upsert that sets the encrypted column.** The row that the conflict
  arm updates is found by the database, so the statement does not say which
  record it is. Update it in a statement of its own. An upsert whose
  conflict arm sets other columns is fine.

A statement that changes a record column of an existing row is refused too:
the value could not be decrypted afterwards. That includes a write to SQLite's
`rowid`, `_rowid_` or `oid`, or MySQL's `_rowid`, where it can be another name
of an integer record column.

### What a query cannot do

Two encryptions of one plaintext give different bytes. So the database
cannot search, sort, group, compare, or deduplicate by the column, and a
UNIQUE constraint on it has no effect. sqletch refuses every use of the
column except these (`SQLETCH137`):

- storing exactly one parameter, or `NULL`, in it;
- returning it as a result column of the statement's own select list or
  `RETURNING`, by its name or through `*`;
- `IS NULL` and `IS NOT NULL`.

That refuses, among others, `WHERE email = :email`, `ORDER BY email`,
`lower(email)`, `DISTINCT` and `UNION` over it, reading it through a view,
CTE or derived table, a literal as the stored value, and a second use of
the parameter. To look rows up by the value, store a keyed hash (HMAC) in a
column of its own. Such a hash shows which rows have equal values.

### Types of the record columns

| Column type | Form that the value is bound to |
|---|---|
| integer types | decimal |
| `uuid` | lower case with hyphens |
| `text`, `varchar` (PostgreSQL), `TEXT` (SQLite) | the string as it is |
| `bytea`, `varbinary`, `BLOB` | lower-case hexadecimal |
| `binary(n)` (MySQL) | the same; a parameter has to have exactly n bytes |

Other types are refused (`SQLETCH139`), because the database changes their
values or treats different ones as equal. That includes MySQL's character
types, whose usual collations ignore case. On PostgreSQL and SQLite, do not
give a text record column a case-insensitive collation: a query that finds
the row by `'ABC'` instead of the stored `'abc'` fails to decrypt.

An integer is bound to its value, so changing `int` to `bigint` later is
safe.

## Errors at run time

A value that cannot be encrypted is not stored, and a query whose result
holds a value that cannot be decrypted returns an error and no rows. The
error names the query and the column and never holds the value:

| `errors.Is` | Meaning |
|---|---|
| `reseal.ErrAuthenticationFailed` | the stored bytes were changed, belong to another row or column, or `purpose`, `key_name` or `record` changed |
| `runtime.ErrNoCipher` | `New` got a `Ciphers` value with no cipher for the column |
| `runtime.ErrStoredNull` | the database returned NULL for a column that the schema calls NOT NULL |
| `runtime.ErrRecordValue` | a record column's value identifies no row: NULL, not a UUID, the wrong length for `binary(n)`, or an inserted 0 for a MySQL `AUTO_INCREMENT` column or another one with a default, which sqletch cannot tell apart |

The other errors of go-reseal are wrapped in the same way. Values are
encrypted before the query is sent and decrypted after all rows are read,
so a key provider that uses the same connection pool does not block. An
observer sees a failed encryption as a rejection and a failed decryption as
a failed execution.

`Explain<Query>` encrypts its parameters too, so the plan is that of the
real statement, and it needs the key.

## Key rotation and other work on the stored bytes

A query listed in `raw_queries` is not checked and not changed: its
parameters and results are the stored bytes. Use it with the cipher's
`NeedsRotation` and `Reencrypt`:

```sql
-- name: RawUserEmails :many
SELECT tenant_id, id, email FROM users WHERE email IS NOT NULL ORDER BY tenant_id, id LIMIT :limit;

-- name: RotateUserEmail :execrows
UPDATE users SET email = :new
WHERE tenant_id = :tenant_id AND id = :id AND email = :old;
```

```go
old := row.Email.Unwrap()
if stale, err := ciphers.UsersEmail.NeedsRotation(ctx, old); err != nil || !stale { … }
record, err := runtime.RecordIdentifiers(
    runtime.RecordInt("tenant_id", row.TenantID), runtime.RecordInt("id", row.ID)) // the order of sqletch.yaml
fresh, err := ciphers.UsersEmail.Reencrypt(ctx, old, record...)
n, err := q.RotateUserEmail(ctx, gen.RotateUserEmailParams{ …, New: optional.Some(fresh), Old: old })
```

The condition `email = :old` keeps a value that another writer stored in the
meantime. A raw query can store plaintext: keep the list short and review
it. An entry that names no query is an error.

To encrypt an existing plaintext column, add a second, binary column, fill
it through an ordinary generated `UPDATE`, switch the readers, then drop
the old column.

## What it protects, and what not

The database, its backups and its replicas hold ciphertext, and a value
moved to another row, column or purpose is detected. Not protected:

- the length of a value, and whether it is NULL;
- an older ciphertext of the **same** row and column that someone puts back;
- the plaintext in the application, and in anything else that it writes;
- statements that do not go through sqletch. Triggers, functions and other
  programs read and write the stored bytes, and nothing stops another
  program from storing plaintext. Reading such a value is an error.

sqletch reads the schema snapshot to find views, partitions and inherited
tables that share rows with an encrypted table. It refuses to write through
them. You can declare the column of a partition or an inherited table too,
with the same settings; the column of a view cannot be declared. An expression over a view's
column is not followed: declare no view that computes from the encrypted
column.
A relation that the snapshot does not hold, such as a view in another MySQL
database or a PostgreSQL foreign table, is not recognized: do not reach the
encrypted table through one.

On MySQL in a non-strict `sql_mode`, a `varbinary(n)` that is too short
truncates the value with a warning, and the value is lost. Keep strict mode,
and size the column for the longest plaintext in bytes plus 45.
