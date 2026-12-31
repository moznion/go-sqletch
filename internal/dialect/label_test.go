package dialect_test

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

func TestNameAfterAS(t *testing.T) {
	cases := []struct {
		src  string
		want []string
	}{
		{"SELECT a AS where, b FROM t WHERE c", []string{"where"}},
		{"SELECT a as /* x */ -- y\n group FROM t", []string{"group"}},
		{"SELECT t.as FROM t WHERE c", nil},
		{"SELECT t . as FROM t WHERE c", nil},
		{"SELECT a AS as FROM t WHERE c", []string{"as"}},
		{"SELECT a AS as, b AS as WHERE c", []string{"as", "as"}},
		{`SELECT a AS "x" FROM t`, nil},
		{"SELECT * FROM f() AS (a int) WHERE c", nil},
		{"SELECT a where FROM t", nil},
	}
	for _, tc := range cases {
		var n dialect.NameAfterAS
		var got []string
		for pos := 0; ; {
			tok, err := postgres.Profile{}.NextToken([]byte(tc.src), pos)
			if err != nil {
				t.Fatal(err)
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
			if n.Next(tok) {
				got = append(got, tok.Text)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q: names after AS = %q, want %q", tc.src, got, tc.want)
		}
	}

	var n dialect.NameAfterAS
	n.Next(dialect.Token{Kind: dialect.KindIdent, Text: "AS"})
	n.Reset()
	if n.Next(dialect.Token{Kind: dialect.KindIdent, Text: "where"}) {
		t.Error("Reset keeps the AS before a construct")
	}
}
