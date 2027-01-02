package config

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// reservedPurposePrefix begins the purposes that go-reseal derives itself
// when a cipher binds to record names.
const reservedPurposePrefix = "reseal/bound/v1:"

// validateEncryption checks what the `encryption` block says by itself and
// sets the default type. What needs the schema is SQLETCH139
// (encryption.Compile).
func (c *Config) validateEncryption(span diagnostics.Span) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	seen := map[string]bool{}
	purposes := map[[2]string]string{} // table, purpose -> column
	for i := range c.Encryption.Columns {
		e := &c.Encryption.Columns[i]
		invalid := func(format string, args ...any) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
				"encryption.columns[%d]: %s", i, fmt.Sprintf(format, args...)))
		}
		table, column, ok := e.Split()
		if !ok {
			invalid("column must be \"table.column\" or \"schema.table.column\" (got %q)", e.Column)
			continue
		}
		if seen[e.Column] {
			invalid("column %s is declared twice", e.Column)
		}
		seen[e.Column] = true
		switch {
		case e.Purpose == "":
			invalid("purpose is required: it names what the value is for (e.g. \"account.email.v1\") and separates the ciphertexts of one key")
		case !utf8.ValidString(e.Purpose):
			invalid("purpose must be valid UTF-8")
		case strings.HasPrefix(e.Purpose, reservedPurposePrefix):
			invalid("purpose must not begin with %q, which go-reseal reserves", reservedPurposePrefix)
		default:
			key := [2]string{table, e.Purpose}
			if prev, dup := purposes[key]; dup {
				invalid("purpose %q is also the purpose of %s: a value of one column would decrypt in the other", e.Purpose, prev)
			}
			purposes[key] = e.Column
		}
		if e.KeyName == "" || !utf8.ValidString(e.KeyName) {
			invalid("key_name is required and must be valid UTF-8")
		}
		if len(e.Record) == 0 {
			invalid("record is required: list the columns of %s that identify the row, so that a stored value cannot be moved to another row", table)
		}
		for k, r := range e.Record {
			switch {
			case r == "" || !utf8.ValidString(r):
				invalid("record[%d] is empty or not valid UTF-8", k)
			case r == column:
				invalid("record cannot name the encrypted column itself")
			case slices.Contains(e.Record[:k], r):
				invalid("record lists %q twice", r)
			}
		}
		switch e.Type {
		case "":
			e.Type = PlainString
		case PlainString, PlainBytes:
		default:
			invalid("type must be %q or %q (got %q)", PlainString, PlainBytes, e.Type)
		}
	}
	for i, q := range c.Encryption.RawQueries {
		if q == "" || slices.Contains(c.Encryption.RawQueries[:i], q) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
				"encryption.raw_queries[%d]: %q is empty or listed twice", i, q))
		}
	}
	if len(c.Encryption.RawQueries) > 0 && len(c.Encryption.Columns) == 0 {
		diags = append(diags, diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
			"encryption.raw_queries without encryption.columns has no effect; remove it or declare the columns"))
	}
	return diags
}

// Split returns the table, with its schema when one is written, and the
// column that e.Column names.
func (e EncryptedColumn) Split() (table, column string, ok bool) {
	parts := strings.Split(e.Column, ".")
	if len(parts) < 2 || len(parts) > 3 || slices.Contains(parts, "") {
		return "", "", false
	}
	return strings.Join(parts[:len(parts)-1], "."), parts[len(parts)-1], true
}
