package codegen

import (
	"fmt"
	"go/token"
	"strings"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/encryption"
	"github.com/moznion/go-sqletch/internal/template"
)

const resealImport = "github.com/moznion/go-reseal"

func plainType(c *encryption.Column) string {
	if c.Bytes {
		return "[]byte"
	}
	return "string"
}

func joinComment(comment, more string) string {
	if comment == "" {
		return " // " + more
	}
	return comment + "; " + more
}

func (g *queryGen) sealedParam(name string) (encryption.Use, bool) {
	if g.in.Encryption == nil {
		return encryption.Use{}, false
	}
	u, ok := g.in.Encryption.Params[name]
	return u, ok
}

func (g *queryGen) openedColumn(i int) (encryption.Use, bool) {
	if g.in.Encryption == nil {
		return encryption.Use{}, false
	}
	u, ok := g.in.Encryption.Results[i]
	return u, ok
}

func (g *queryGen) opened(i int) bool { _, ok := g.openedColumn(i); return ok }

// encrypts reports whether the method seals a parameter or opens a column.
// An exec method reads no RETURNING row, so it opens none.
func (g *queryGen) encrypts() bool {
	if g.in.Encryption == nil {
		return false
	}
	switch g.in.Q.Annotation {
	case template.AnnotationOne, template.AnnotationMaybeOne, template.AnnotationMany:
		return len(g.in.Encryption.Params)+len(g.in.Encryption.Results) > 0
	}
	return len(g.in.Encryption.Params) > 0
}

// opens returns the indexes of the encrypted result columns in order.
func (g *queryGen) opens() []int {
	var out []int
	for i := range g.in.Columns {
		if g.opened(i) {
			out = append(out, i)
		}
	}
	return out
}

// writeSeals emits the encryption of the parameters, in parameter order,
// and returns the local that holds each stored value. It is part of the
// preamble, so Explain<Query> binds a stored value too.
func (g *queryGen) writeSeals(w *strings.Builder, argExpr map[string]string, fail func(rejected, returned string) string) map[string]string {
	out := map[string]string{}
	for _, name := range g.in.Q.ParamOrder {
		u, ok := g.sealedParam(name)
		if !ok {
			continue
		}
		local := fmt.Sprintf("stored%d", len(out)) // sealed<n> is a scanned column
		out[name] = local
		plain := "&arg." + GoName(name)
		switch optional := g.in.Q.Params[name].Optional; {
		case optional && g.nullableParam(name):
			plain = "arg." + GoName(name) + ".OrZero().UnwrapAsPtr()"
		case optional:
			plain = "arg." + GoName(name) + ".Ptr()"
		case g.nullableParam(name):
			plain = "arg." + GoName(name) + ".UnwrapAsPtr()"
		}
		fmt.Fprintf(w, "\t%s, err := runtime.SealColumn(ctx, q.ciphers.%s, %q, %s%s)\n",
			local, cipherField(u.Column), u.Column.Label, plain, g.recordArgs(u, nil, argExpr))
		fmt.Fprintf(w, "\tif err != nil {\n%s\t}\n", fail("err", fmt.Sprintf("fmt.Errorf(%q, err)", g.in.Q.Name+": %w")))
	}
	return out
}

// writeOpens emits the decryption of the row i.
func (g *queryGen) writeOpens(w *strings.Builder, indent string, rowFields []field, argExpr map[string]string,
	observe func(indent, rows, errExpr string) string) {

	for _, c := range g.opens() {
		u, _ := g.openedColumn(c)
		f := rowFields[c]
		open, assign := "OpenColumnNotNull", fmt.Sprintf("opened%d", c)
		if f.optElem != "" {
			open, assign = "OpenColumn", fmt.Sprintf("optional.FromNillable(opened%d)", c)
		}
		fmt.Fprintf(w, "%sopened%d, err := runtime.%s[%s](ctx, q.ciphers.%s, %q, sealed%d%s)\n",
			indent, c, open, plainType(u.Column), cipherField(u.Column), u.Column.Label, c, g.recordArgs(u, rowFields, argExpr))
		fmt.Fprintf(w, "%sif err != nil {\n%s%s\treturn %s, fmt.Errorf(%q, err)\n%s}\n", indent,
			observe(indent+"\t", "-1", "err"), indent, g.zeroResult(), g.in.Q.Name+": %w", indent)
		fmt.Fprintf(w, "%si.%s = %s\n", indent, f.name, assign)
	}
}

func (g *queryGen) zeroResult() string {
	if g.in.Q.Annotation == template.AnnotationMany {
		return "nil"
	}
	return "zero"
}

// writeOpenRows ends the row loop of a :many query and emits the
// decryption. It runs after the last Next, which closes the rows: a key
// provider may need a connection of the same pool.
func (g *queryGen) writeOpenRows(w *strings.Builder, opens []int, rowFields []field, argExpr map[string]string,
	observe func(indent, rows, errExpr string) string) {

	locals := make([]string, len(opens))
	for k, c := range opens {
		locals[k] = fmt.Sprintf("sealed%d", c)
	}
	fmt.Fprintf(w, "\t\tsealedRows = append(sealedRows, [%d]*[]byte{%s})\n\t}\n", len(opens), strings.Join(locals, ", "))
	fmt.Fprintf(w, "\tif err := rows.Err(); err != nil {\n%s\t\treturn nil, err\n\t}\n", observe("\t\t", "-1", "err"))
	fmt.Fprint(w, "\tfor n := range items {\n\t\ti := &items[n]\n")
	for k := range opens {
		fmt.Fprintf(w, "\t\t%s := sealedRows[n][%d]\n", locals[k], k)
	}
	g.writeOpens(w, "\t\t", rowFields, argExpr, observe)
	fmt.Fprint(w, "\t}\n")
	fmt.Fprint(w, observe("\t", "int64(len(items))", "nil"))
	fmt.Fprint(w, "\treturn items, nil\n")
}

// recordArgs renders the record as trailing arguments.
func (g *queryGen) recordArgs(u encryption.Use, rowFields []field, argExpr map[string]string) string {
	var b strings.Builder
	for _, src := range u.Record {
		var value, elem string // elem: value is a *elem that can be nil
		switch {
		case src.Param == "":
			f := rowFields[src.Result]
			value = "i." + f.name
			if f.optElem != "" {
				value, elem = value+".UnwrapAsPtr()", f.optElem
			}
		case argExpr[src.Param] != "":
			value = argExpr[src.Param]
		default:
			value = "arg." + GoName(src.Param)
			if g.nullableParam(src.Param) {
				t, _, _ := g.resolveType(g.in.ParamTypes[src.Param])
				value, elem = value+".UnwrapAsPtr()", t.Name
			}
		}
		form := recordForm(src, elem)
		if elem != "" {
			fmt.Fprintf(&b, ",\n\t\truntime.RecordNullable(%s, %q, %s)", form, src.Name, value)
		} else {
			fmt.Fprintf(&b, ",\n\t\t%s(%q, %s)", form, src.Name, value)
		}
	}
	return b.String()
}

// recordForm is the runtime function that gives the value its stored form.
func recordForm(src encryption.Source, elem string) string {
	switch src.Kind {
	case dialect.StorageInt:
		form := "runtime.RecordInt"
		if src.NonZero {
			form = "runtime.RecordInsertedInt"
		}
		if elem != "" {
			form += "[" + elem + "]"
		}
		return form
	case dialect.StorageUUID:
		return "runtime.RecordUUID"
	case dialect.StorageBinary:
		return "runtime.RecordBytes"
	case dialect.StorageFixedBinary:
		return fmt.Sprintf("runtime.RecordFixedBytes(%d)", src.Size)
	}
	return "runtime.RecordText"
}

// cipherField is the column's field in Ciphers: its path as sqletch.yaml
// writes it.
func cipherField(c *encryption.Column) string {
	return GoName(strings.ReplaceAll(c.Label, ".", "_"))
}

// cipherFields returns the encrypted columns that the queries use, sorted by
// field name.
func cipherFields(queries []QueryInput) ([]*encryption.Column, []diagnostics.Diagnostic) {
	byField := map[string]*encryption.Column{}
	var diags []diagnostics.Diagnostic
	for _, in := range queries {
		if in.Encryption == nil {
			continue
		}
		var uses []encryption.Use
		for _, name := range sortedKeys(in.Encryption.Params) {
			uses = append(uses, in.Encryption.Params[name])
		}
		for i := range in.Columns {
			if u, ok := in.Encryption.Results[i]; ok {
				uses = append(uses, u)
			}
		}
		for _, u := range uses {
			f := cipherField(u.Column)
			if !token.IsIdentifier(f) || !token.IsExported(f) {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeInvalidColumnIdentifier, in.Q.HeaderSpan,
					"encrypted column %s maps to Go identifier %q, which is not a valid exported field name of Ciphers", u.Column.Label, f))
				continue
			}
			if prev, ok := byField[f]; ok && prev.Label != u.Column.Label {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeNameCollision, in.Q.HeaderSpan,
					"encrypted columns %s and %s both become the field %s of Ciphers; write one of them with its schema in encryption.columns", prev.Label, u.Column.Label, f))
				continue
			}
			byField[f] = u.Column
		}
	}
	out := make([]*encryption.Column, 0, len(byField))
	for _, f := range sortedKeys(byField) {
		out = append(out, byField[f])
	}
	return out, diags
}

// withCiphers adds the ciphers to the Queries of db.gen.go.
func withCiphers(src string) string {
	for _, r := range [][2]string{
		{"type Queries struct {\n\tdb      DBTX\n", "type Queries struct {\n\tdb      DBTX\n\tciphers Ciphers\n"},
		{"func New(db DBTX) *Queries {\n\treturn &Queries{db: db, ",
			"// New returns a Queries that encrypts and decrypts with ciphers (see\n// NewCiphers).\nfunc New(db DBTX, ciphers Ciphers) *Queries {\n\treturn &Queries{db: db, ciphers: ciphers, "},
		{"nq := &Queries{db: tx, ", "nq := &Queries{db: tx, ciphers: q.ciphers, "},
	} {
		if strings.Count(src, r[0]) != 1 {
			panic("internal: db.gen.go template without " + r[0])
		}
		src = strings.Replace(src, r[0], r[1], 1)
	}
	return src
}

// encryptionFile emits encryption.gen.go.
func encryptionFile(pkg string, columns []*encryption.Column) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\npackage %s\n\nimport (\n\t\"fmt\"\n\n\t\"%s\"\n\t\"%s\"\n)\n\n", Header, pkg, resealImport, runtimeImport)
	fmt.Fprint(&b, "// Ciphers holds one cipher per encrypted column that the queries of this\n// package read or write. NewCiphers fills it. A method that needs a cipher\n// that is nil fails with runtime.ErrNoCipher.\ntype Ciphers struct {\n")
	for _, c := range columns {
		fmt.Fprintf(&b, "\t// %s is bound to %s.\n\t%s runtime.ColumnCipher\n", cipherField(c), commentText(strings.Join(recordNames(c), ", ")), cipherField(c))
	}
	fmt.Fprint(&b, "}\n\n")
	fmt.Fprint(&b, "// NewCiphers takes the ciphers from engine, a *reseal.Engine or a\n// *managed.Engine, with the purpose, key name and record of each column\n// from sqletch.yaml.\n")
	fmt.Fprint(&b, "func NewCiphers[C runtime.ColumnCipher](engine interface {\n\tFor(purpose reseal.Scope, names ...string) (C, error)\n}) (Ciphers, error) {\n\tvar c Ciphers\n")
	for _, c := range columns {
		names := make([]string, len(c.Record))
		for i, n := range recordNames(c) {
			names[i] = fmt.Sprintf("%q", n)
		}
		f := cipherField(c)
		fmt.Fprintf(&b, "\tif v, err := engine.For(reseal.Scope{ID: %q, KeyName: %q}, %s); err != nil {\n\t\treturn Ciphers{}, fmt.Errorf(%q, err)\n\t} else {\n\t\tc.%s = v\n\t}\n",
			c.Purpose, c.KeyName, strings.Join(names, ", "), strings.ReplaceAll(c.Label, "%", "%%")+": %w", f)
	}
	fmt.Fprint(&b, "\treturn c, nil\n}\n")
	return b.String()
}

func recordNames(c *encryption.Column) []string {
	out := make([]string, len(c.Record))
	for i, r := range c.Record {
		out[i] = r.Name
	}
	return out
}
