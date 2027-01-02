# sqletch manual

1. [Getting started](01-getting-started.md)
2. [The template language](02-template-language.md)
3. [Type annotations](03-annotations.md)
4. [Dialects](04-dialects.md) — PostgreSQL, MySQL, SQLite
5. [sqletch.yaml reference](05-config.md)
6. [CLI reference](06-cli.md)
7. [Generated code and the runtime](07-runtime-and-generated-code.md)
8. [Diagnostics reference](08-diagnostics.md)
9. [Editor support](09-editors.md)
10. [Coming from sqlc](10-sqlc-migration.md)
11. [Compatibility and versioning](11-compatibility.md)
12. [Cross-query policies](12-policies.md)
13. [Runtime metrics](13-runtime-metrics.md)
14. [Performance lints](14-performance-lints.md) — opt-in `SQLETCHLnnn` warnings
15. [Nullability](15-nullability.md) — when a result column is `T` vs `Option[T]`
16. [Column encryption](16-column-encryption.md) — plaintext in Go, ciphertext in the database

The language specification (rules R1–R9 with their soundness argument)
is [docs/spec.md](../spec.md); the
implementation design series lives in [docs/design](../design/).
