package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

func TestLoad_Encryption(t *testing.T) {
	dir := t.TempDir()
	cfg, diags := Load(write(t, dir, "sqletch.yaml", validYAML+`encryption:
  columns:
    - column: users.email
      purpose: account.email.v1
      key_name: pii
      record: [tenant_id, id]
    - {column: app.users.photo, purpose: account.photo.v1, key_name: pii, record: [id], type: bytes}
  raw_queries: [Rotate]
`))
	if len(diags) != 0 {
		t.Fatal(diags)
	}
	want := Encryption{
		Columns: []EncryptedColumn{
			{Column: "users.email", Purpose: "account.email.v1", KeyName: "pii", Record: []string{"tenant_id", "id"}, Type: PlainString},
			{Column: "app.users.photo", Purpose: "account.photo.v1", KeyName: "pii", Record: []string{"id"}, Type: PlainBytes},
		},
		RawQueries: []string{"Rotate"},
	}
	if !reflect.DeepEqual(cfg.Encryption, want) {
		t.Errorf("got %+v, want %+v", cfg.Encryption, want)
	}
}

func TestLoad_EncryptionRefusals(t *testing.T) {
	entry := func(s string) string { return "encryption:\n  columns:\n    - {" + s + "}\n" }
	const rest = "purpose: p, key_name: k, record: [id]"
	for name, c := range map[string]struct{ yaml, want string }{
		"no table":         {entry("column: email, " + rest), `must be "table.column"`},
		"four parts":       {entry("column: a.b.c.d, " + rest), `must be "table.column"`},
		"empty part":       {entry("column: users., " + rest), `must be "table.column"`},
		"no purpose":       {entry("column: t.c, key_name: k, record: [id]"), "purpose is required"},
		"reserved purpose": {entry("column: t.c, purpose: 'reseal/bound/v1:x', key_name: k, record: [id]"), "go-reseal reserves"},
		"no key_name":      {entry("column: t.c, purpose: p, record: [id]"), "key_name is required"},
		"no record":        {entry("column: t.c, purpose: p, key_name: k"), "record is required"},
		"empty record":     {entry("column: t.c, purpose: p, key_name: k, record: ['']"), "record[0] is empty"},
		"record twice":     {entry("column: t.c, purpose: p, key_name: k, record: [id, id]"), "twice"},
		"record itself":    {entry("column: t.c, purpose: p, key_name: k, record: [c]"), "the encrypted column itself"},
		"type":             {entry("column: t.c, " + rest + ", type: int"), "type must be"},
		"column twice":     {entry("column: t.c, "+rest) + "    - {column: t.c, purpose: q, key_name: k, record: [id]}\n", "declared twice"},
		"shared purpose":   {entry("column: t.c, "+rest) + "    - {column: t.d, " + rest + "}\n", "also the purpose of t.c"},
		"raw alone":        {"encryption:\n  raw_queries: [Q]\n", "has no effect"},
		"raw twice":        {entry("column: t.c, "+rest) + "  raw_queries: [Q, Q]\n", "listed twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, diags := Load(write(t, t.TempDir(), "sqletch.yaml", validYAML+c.yaml))
			if len(diags) != 1 || diags[0].Code != diagnostics.CodeConfigInvalid || !strings.Contains(diags[0].Message, c.want) {
				t.Errorf("want one SQLETCH301 with %q, got %+v", c.want, diags)
			}
		})
	}
}
