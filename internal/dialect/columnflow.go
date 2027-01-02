package dialect

// ColumnFlows is an optional Tree capability: where the values of single
// columns enter and leave the statement. The column encryption check
// (design 28) reads it. A column is encrypted and decrypted outside the
// engine, so the check must know that a written value is exactly one bind
// and that a returned value is exactly the stored one. A facade reports
// a position only when the text proves it; the check refuses every
// reference to an encrypted column that the facade does not account for.
type ColumnFlows interface {
	ColumnFlow() ColumnFlow
}

// ColumnFlow is what ColumnFlows reports of one statement. Every Loc is a
// byte offset in the parsed SQL.
type ColumnFlow struct {
	// Writes are the column assignments of the statement itself: the
	// items of an INSERT with a column list, of an UPDATE's SET, and of a
	// conflict arm. Data-modifying CTEs are not among them (NestedDML).
	Writes []ColumnWrite
	// Unlisted reports an INSERT that takes its values by position
	// without a column list. Its columns are not in Writes.
	Unlisted bool
	// Equalities are the conjuncts of the statement's own WHERE clause
	// that compare one column with one bind by `=`, in either order and
	// without a cast.
	Equalities []ParamEquality
	// Items are the items of the statement's own select list or RETURNING
	// list, in order.
	Items []FlowItem
	// NullTests are the locations of the column references that are the
	// whole operand of IS NULL or IS NOT NULL, at any depth.
	NullTests []int
	// Distinct reports SELECT DISTINCT without ON.
	Distinct bool
	// Ordinals are the integers among the statement's own ORDER BY and
	// GROUP BY items, which name a select item by its position.
	Ordinals []int
	// NestedStar reports a star in the select list of a subquery, a
	// derived table, a CTE or a set operation's operand.
	NestedStar bool
}

// WriteKind says what a ColumnWrite stores.
type WriteKind int

const (
	WriteOther WriteKind = iota // any expression, DEFAULT, a query's column
	WriteParam                  // one bind without a cast
	WriteNull                   // the literal NULL
)

// ColumnWrite is one assignment to one column.
type ColumnWrite struct {
	Column    string
	Qualifier string // `SET u.email = …` (MySQL), "" when unqualified
	// Row is the index of the VALUES row; 0 for every other form.
	Row  int
	Kind WriteKind
	Loc  int // the bind's offset for WriteParam, else -1
	// Arm marks an assignment of a conflict arm (ON CONFLICT … DO UPDATE,
	// ON DUPLICATE KEY UPDATE).
	Arm bool
}

// ParamEquality is one `column = bind` conjunct.
type ParamEquality struct {
	Fields []string // the column's qualified parts
	Loc    int      // the bind's offset
}

// FlowItem is one item of a select or RETURNING list.
type FlowItem struct {
	Name string // alias, "" without one
	// Column is the qualified path when the item is one column and nothing
	// else, parentheses apart; nil otherwise.
	Column []string
	// Star marks `*` and `t.*`, and Qualifier is the path before the star.
	Star      bool
	Qualifier []string
	// Loc is the location of the column reference or star (ColRef.Loc); -1
	// for another item.
	Loc int
}
