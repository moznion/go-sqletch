package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// ColumnCipher encrypts and decrypts the values of one column for one
// record each. *reseal.Cipher and *managed.Cipher of
// github.com/moznion/go-reseal implement it, bound to the names of the
// record's columns; this package does not import that module.
type ColumnCipher interface {
	Encrypt(ctx context.Context, plaintext []byte, record ...RecordIdentifier) ([]byte, error)
	Decrypt(ctx context.Context, ciphertext []byte, record ...RecordIdentifier) ([]byte, error)
	// NeedsRotation and Reencrypt serve a key rotation job. Generated code
	// does not call them.
	NeedsRotation(ctx context.Context, ciphertext []byte) (bool, error)
	Reencrypt(ctx context.Context, ciphertext []byte, record ...RecordIdentifier) ([]byte, error)
}

// RecordIdentifier is one column of a record and its value. It is the same
// type as go-reseal's Identifier.
type RecordIdentifier = struct{ Name, Value string }

var (
	// ErrNoCipher is returned by a generated method that has to encrypt or
	// decrypt a column for which New got no cipher.
	ErrNoCipher = errors.New("sqletch: no cipher for the column")
	// ErrRecordValue is returned when a value cannot identify the record
	// that an encrypted value is bound to.
	ErrRecordValue = errors.New("sqletch: value does not identify a record")
	// ErrStoredNull is returned when an encrypted column that the query's
	// row type declares as never NULL is NULL.
	ErrStoredNull = errors.New("sqletch: the stored value is NULL")
)

// RecordValue is the value of one record column in the form that
// encryption binds to. The forms below are part of the stored data: a value
// written under one form cannot be decrypted under another.
type RecordValue struct {
	id  RecordIdentifier
	err error
}

func recordError(name, why string) RecordValue {
	return RecordValue{err: fmt.Errorf("record column %s: %w: %s", name, ErrRecordValue, why)}
}

// RecordInt is the decimal form of an integer, the same for every width.
func RecordInt[T ~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64](name string, v T) RecordValue {
	if v < 0 {
		return RecordValue{id: RecordIdentifier{Name: name, Value: strconv.FormatInt(int64(v), 10)}}
	}
	return RecordValue{id: RecordIdentifier{Name: name, Value: strconv.FormatUint(uint64(v), 10)}}
}

// RecordInsertedInt is RecordInt for a value that the statement inserts into
// a generated column, where MySQL stores the next value instead of 0.
func RecordInsertedInt[T ~int8 | ~int16 | ~int32 | ~int64 | ~uint8 | ~uint16 | ~uint32 | ~uint64](name string, v T) RecordValue {
	if v == 0 {
		return recordError(name, "the database replaces an inserted 0 with a generated value")
	}
	return RecordInt(name, v)
}

// RecordText is a string as it is.
func RecordText(name, v string) RecordValue {
	return RecordValue{id: RecordIdentifier{Name: name, Value: v}}
}

// RecordUUID is a UUID in lower case with hyphens, whichever of PostgreSQL's
// input forms v has: upper case, braces, other hyphens or none.
func RecordUUID(name, v string) RecordValue {
	s := v
	if len(s) > 1 && s[0] == '{' && s[len(s)-1] == '}' {
		s = s[1 : len(s)-1]
	}
	digits := make([]byte, 0, 32)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
			digits = append(digits, c)
		case c >= 'A' && c <= 'F':
			digits = append(digits, c+'a'-'A')
		case c == '-' && len(digits) > 0 && len(digits)%4 == 0 && s[i-1] != '-':
		default:
			return recordError(name, "not a UUID")
		}
	}
	if len(digits) != 32 || s[len(s)-1] == '-' {
		return recordError(name, "not a UUID")
	}
	d := string(digits)
	return RecordText(name, d[:8]+"-"+d[8:12]+"-"+d[12:16]+"-"+d[16:20]+"-"+d[20:])
}

// RecordBytes is a byte string in lower-case hexadecimal.
func RecordBytes(name string, v []byte) RecordValue {
	return RecordText(name, hex.EncodeToString(v))
}

// RecordFixedBytes is RecordBytes for a column of exactly size bytes. MySQL
// pads a shorter value of a BINARY(n) column, so the stored value would be
// another one.
func RecordFixedBytes(size int) func(name string, v []byte) RecordValue {
	return func(name string, v []byte) RecordValue {
		if len(v) != size {
			return recordError(name, fmt.Sprintf("%d bytes for a column of %d", len(v), size))
		}
		return RecordBytes(name, v)
	}
}

// RecordNullable applies form to *v. NULL identifies no record.
func RecordNullable[T any](form func(name string, v T) RecordValue, name string, v *T) RecordValue {
	if v == nil {
		return recordError(name, "NULL")
	}
	return form(name, *v)
}

// RecordIdentifiers returns the record in the form that the methods of a
// ColumnCipher take, for a job that calls them itself.
func RecordIdentifiers(record ...RecordValue) ([]RecordIdentifier, error) {
	ids := make([]RecordIdentifier, len(record))
	for i, r := range record {
		if r.err != nil {
			return nil, r.err
		}
		ids[i] = r.id
	}
	return ids, nil
}

// SealColumn encrypts *plain for the record and returns what the column
// stores. A nil plain is NULL, which is stored as it is. column names the
// column in errors, which never hold the value.
func SealColumn[T ~string | ~[]byte](ctx context.Context, c ColumnCipher, column string, plain *T, record ...RecordValue) (*[]byte, error) {
	if plain == nil {
		return nil, nil
	}
	if c == nil {
		return nil, fmt.Errorf("encrypt %s: %w", column, ErrNoCipher)
	}
	ids, err := RecordIdentifiers(record...)
	if err != nil {
		return nil, fmt.Errorf("encrypt %s: %w", column, err)
	}
	stored, err := c.Encrypt(ctx, []byte(*plain), ids...)
	if err != nil {
		return nil, fmt.Errorf("encrypt %s: %w", column, err)
	}
	return &stored, nil
}

// OpenColumn decrypts what the column stores for the record. NULL is nil.
func OpenColumn[T ~string | ~[]byte](ctx context.Context, c ColumnCipher, column string, stored *[]byte, record ...RecordValue) (*T, error) {
	if stored == nil {
		return nil, nil
	}
	if c == nil {
		return nil, fmt.Errorf("decrypt %s: %w", column, ErrNoCipher)
	}
	ids, err := RecordIdentifiers(record...)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", column, err)
	}
	plain, err := c.Decrypt(ctx, *stored, ids...)
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", column, err)
	}
	v := T(plain)
	return &v, nil
}

// OpenColumnNotNull is OpenColumn for a column that is never NULL.
func OpenColumnNotNull[T ~string | ~[]byte](ctx context.Context, c ColumnCipher, column string, stored *[]byte, record ...RecordValue) (T, error) {
	v, err := OpenColumn[T](ctx, c, column, stored, record...)
	if err == nil && v == nil {
		err = fmt.Errorf("decrypt %s: %w", column, ErrStoredNull)
	}
	if err != nil {
		var zero T
		return zero, err
	}
	return *v, nil
}
