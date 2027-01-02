package dialect

// StorageKind classifies a column type by what the column encryption
// check (design 28) asks of it: can it hold a stored value of any bytes,
// and does a value have exactly one representation that an encryption can
// be bound to.
type StorageKind int

const (
	// StorageOther: none of the kinds below. A type whose values compare equal
	// without being equal (a MySQL string under its collation, numeric) is
	// one of these.
	StorageOther StorageKind = iota
	StorageBinary
	// StorageFixedBinary: the engine pads the value to the declared length
	// (MySQL BINARY(n)).
	StorageFixedBinary
	StorageInt
	StorageText
	StorageUUID
)

// StorageKinds is an optional TypeMap capability.
type StorageKinds interface {
	StorageKind(oid uint32) StorageKind
}

// StorageKindOf is tm's classification of oid, StorageOther without one.
func StorageKindOf(tm TypeMap, oid uint32) StorageKind {
	if k, ok := tm.(StorageKinds); ok {
		return k.StorageKind(oid)
	}
	return StorageOther
}
