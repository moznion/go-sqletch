//go:build devdb

package mysql

// The devdb package imports this one, so the live-server test sits in
// package mysql_test and reads the registry through these.

// NativeTestDDL is the schema the native oracle's tests run on.
const NativeTestDDL = nativeTestDDL

// NativeGap is a statement the native oracle accepts and the server
// refuses with ServerErr, for a parse error at ServerNear.
type NativeGap struct {
	Field, SQL string
	ServerErr  uint16
	ServerNear string
}

func NativeGaps() []NativeGap {
	var out []NativeGap
	for _, field := range sortedKeys(nativeFields) {
		if tc := nativeFields[field]; tc.serverErr != 0 {
			out = append(out, NativeGap{Field: field, SQL: tc.sql, ServerErr: tc.serverErr, ServerNear: tc.serverNear})
		}
	}
	return out
}

// FunctionArity and ProbedArity are the committed table of built-in
// functions and the number of argument counts its masks hold.
var (
	FunctionArity = functionArity
	MaxArguments  = maxArguments
)

const (
	ProbedArity      = probedArity
	QuotedName       = quotedName
	SpacedName       = spacedName
	Windowed         = windowed
	WindowedDistinct = windowedDistinct
	DistinctArgument = distinctArgument
)

// NativeCalls is nativeCalls, statement to answer.
func NativeCalls() map[string]bool {
	out := map[string]bool{}
	for _, tc := range nativeCalls {
		out[tc.sql] = tc.accepted
	}
	return out
}
