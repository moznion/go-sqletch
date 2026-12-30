package postgres

import (
	"math"

	"github.com/moznion/go-sqletch/internal/cache"
)

// unknownRelation stands for a user-range relation OID the catalog does
// not list (a foreign table, a materialized view): no snapshot can name
// it, so one epoch's value cannot be told from another's.
const unknownRelation = math.MaxUint32

// EpochNeutral returns a copy of cat, and a function copying an oracle
// entry described against cat, with every identity a database reset
// reassigns replaced by a value that depends only on what the snapshot
// says about the object (design 04 §4.1):
//
//   - a relation OID (Table.OID, an entry column's SrcRel) becomes the
//     relation's position in the snapshot, which is ordered by schema
//     and name, offset into the user OID range so that it cannot
//     collide with a system relation's fixed OID;
//   - a user-defined type OID becomes firstNormalObjectID: the type's
//     name, schema, kind and labels stay and identify it.
//
// Built-in OIDs are the same in every database and are kept. Two
// snapshots of one schema taken in different epochs are byte-identical
// after this rewrite, and so are two descriptions of one statement;
// anything else that differs still differs.
func EpochNeutral(cat *cache.Catalog) (*cache.Catalog, func(*cache.OracleEntry) *cache.OracleEntry) {
	neutral := *cat
	neutral.Tables = make([]cache.Table, len(cat.Tables))
	position := make(map[uint32]uint32, len(cat.Tables))
	for i, t := range cat.Tables {
		pos := uint32(firstNormalObjectID + i)
		if _, dup := position[t.OID]; !dup {
			position[t.OID] = pos
		}
		t.OID = pos
		cols := make([]cache.Column, len(t.Cols))
		for j, c := range t.Cols {
			c.TypeOID = neutralTypeOID(c.TypeOID)
			cols[j] = c
		}
		t.Cols = cols
		neutral.Tables[i] = t
	}
	entry := func(e *cache.OracleEntry) *cache.OracleEntry {
		out := *e
		out.Params = make([]cache.EntryType, len(e.Params))
		for i, p := range e.Params {
			p.OID = neutralTypeOID(p.OID)
			out.Params[i] = p
		}
		out.Columns = make([]cache.EntryColumn, len(e.Columns))
		for i, c := range e.Columns {
			c.OID = neutralTypeOID(c.OID)
			if pos, ok := position[c.SrcRel]; ok {
				c.SrcRel = pos
			} else if c.SrcRel >= firstNormalObjectID {
				c.SrcRel = unknownRelation
			}
			out.Columns[i] = c
		}
		return &out
	}
	return &neutral, entry
}

func neutralTypeOID(oid uint32) uint32 {
	if oid >= firstNormalObjectID {
		return firstNormalObjectID
	}
	return oid
}
