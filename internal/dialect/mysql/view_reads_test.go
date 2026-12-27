package mysql

import (
	"reflect"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

// A view that names a relation of another database is unknown: that
// relation may be a view, and the snapshot holds one database.
func TestViewReadsOf(t *testing.T) {
	views := map[string]uint32{"v_local": 10, "v_cross": 11}
	direct, unknown := viewReadsOf(views, []viewUsage{
		{view: "v_local", schema: "app", name: "orders", local: true},
		{view: "v_cross", schema: "app", name: "orders", local: true},
		{view: "v_cross", schema: "reporting", name: "all_orders"},
		{view: "not_in_catalog", schema: "app", name: "orders", local: true},
	})
	wantDirect := map[uint32][]cache.RelName{
		10: {{Schema: "app", Name: "orders"}},
		11: {{Schema: "app", Name: "orders"}, {Schema: "reporting", Name: "all_orders"}},
	}
	if !reflect.DeepEqual(direct, wantDirect) {
		t.Errorf("direct %v, want %v", direct, wantDirect)
	}
	if !reflect.DeepEqual(unknown, map[uint32]bool{11: true}) {
		t.Errorf("unknown %v, want only the cross-database view", unknown)
	}
}
