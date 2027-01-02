package runtime_test

import (
	"github.com/moznion/go-reseal"
	"github.com/moznion/go-reseal/managed"

	"github.com/moznion/go-sqletch/runtime"
)

// What generated code relies on: both engines of go-reseal give ciphers
// that runtime accepts without an adapter.
var (
	_ runtime.ColumnCipher     = (*reseal.Cipher)(nil)
	_ runtime.ColumnCipher     = (*managed.Cipher)(nil)
	_ runtime.RecordIdentifier = reseal.Identifier{}

	_ interface {
		For(purpose reseal.Scope, names ...string) (*reseal.Cipher, error)
	} = (*reseal.Engine)(nil)
	_ interface {
		For(purpose reseal.Scope, names ...string) (*managed.Cipher, error)
	} = (*managed.Engine)(nil)
)
