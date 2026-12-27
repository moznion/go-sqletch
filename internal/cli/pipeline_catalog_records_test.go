package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/policy"
)

// A committed catalog that lacks a record the policy checks read is
// treated as missing, so that a run on a warm cache connects and takes
// the snapshot again. Without policies, and on a dialect that has no
// such record, the catalog is used as it is.
func TestCatalogPredatesPolicyRecords(t *testing.T) {
	pols := []policy.Policy{{Name: "tenant", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}}
	plain := []cache.Table{{Schema: "public", Name: "orders", OID: 1}}
	withView := append([]cache.Table{{Schema: "public", Name: "v", OID: 2, IsView: true}}, plain...)
	for _, tc := range []struct {
		name string
		prof dialect.LexerProfile
		pols []policy.Policy
		cat  cache.Catalog
		want bool
	}{
		{"postgres without the inheritance record", postgres.Profile{}, pols, cache.Catalog{Tables: plain}, true},
		{"postgres with it", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, false},
		{"postgres without policies", postgres.Profile{}, nil, cache.Catalog{Tables: plain}, false},
		{"postgres, views without their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: withView}, true},
		{"postgres, views with their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, Tables: withView}, false},
		{"mysql has no inheritance record", mysql.Profile{}, pols, cache.Catalog{Tables: plain}, false},
		{"sqlite has no inheritance record", sqlite.Profile{}, pols, cache.Catalog{Tables: plain}, false},
		{"mysql, views without their reads", mysql.Profile{}, pols, cache.Catalog{Tables: withView}, true},
		{"sqlite, views without their reads, no policies", sqlite.Profile{}, nil, cache.Catalog{Tables: withView}, false},
	} {
		if got := catalogPredatesPolicyRecords(tc.prof, tc.pols, &tc.cat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
