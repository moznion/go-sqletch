package runtime

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// prefixCipher stores the record in front of the plaintext.
type prefixCipher struct{ calls int }

func (c *prefixCipher) Encrypt(_ context.Context, p []byte, r ...RecordIdentifier) ([]byte, error) {
	c.calls++
	return append([]byte(recordString(r)+"|"), p...), nil
}

func (c *prefixCipher) Decrypt(_ context.Context, p []byte, r ...RecordIdentifier) ([]byte, error) {
	c.calls++
	rest, ok := strings.CutPrefix(string(p), recordString(r)+"|")
	if !ok {
		return nil, errors.New("another record")
	}
	return []byte(rest), nil
}

func (*prefixCipher) NeedsRotation(context.Context, []byte) (bool, error) { return false, nil }
func (*prefixCipher) Reencrypt(_ context.Context, c []byte, _ ...RecordIdentifier) ([]byte, error) {
	return c, nil
}

func recordString(r []RecordIdentifier) string {
	var b strings.Builder
	for _, id := range r {
		b.WriteString(id.Name + "=" + id.Value + ";")
	}
	return b.String()
}

// The forms are stored data: every want below is fixed for good.
func TestRecordValueForms(t *testing.T) {
	const id = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	cases := []struct {
		name string
		got  RecordValue
		want string // "" = ErrRecordValue
	}{
		{"int8", RecordInt("c", int8(-128)), "-128"},
		{"int32", RecordInt("c", int32(7)), "7"},
		{"int64 min", RecordInt("c", int64(-1<<63)), "-9223372036854775808"},
		{"uint64 max", RecordInt("c", ^uint64(0)), "18446744073709551615"},
		{"zero", RecordInt("c", int64(0)), "0"},
		{"inserted", RecordInsertedInt("c", int64(1)), "1"},
		{"inserted zero", RecordInsertedInt("c", int64(0)), ""},
		{"text", RecordText("c", " É\x00"), " É\x00"},
		{"uuid", RecordUUID("c", id), id},
		{"uuid upper", RecordUUID("c", strings.ToUpper(id)), id},
		{"uuid braces", RecordUUID("c", "{"+id+"}"), id},
		{"uuid bare", RecordUUID("c", strings.ReplaceAll(id, "-", "")), id},
		{"uuid fours", RecordUUID("c", "a0ee-bc99-9c0b-4ef8-bb6d-6bb9-bd38-0a11"), id},
		{"uuid short", RecordUUID("c", id[:35]), ""},
		{"uuid long", RecordUUID("c", id+"0"), ""},
		{"uuid letter", RecordUUID("c", "g"+id[1:]), ""},
		{"uuid hyphen", RecordUUID("c", id+"-"), ""},
		{"uuid empty", RecordUUID("c", ""), ""},
		{"uuid brace", RecordUUID("c", "{"+id), ""},
		{"bytes", RecordBytes("c", []byte{0, 0xAB}), "00ab"},
		{"fixed", RecordFixedBytes(2)("c", []byte{1, 2}), "0102"},
		{"fixed short", RecordFixedBytes(2)("c", []byte{1}), ""},
		{"nullable", RecordNullable(RecordInt[int64], "c", new(int64)), "0"},
		{"null", RecordNullable(RecordText, "c", nil), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ids, err := RecordIdentifiers(c.got)
			if c.want == "" {
				if !errors.Is(err, ErrRecordValue) {
					t.Fatalf("got %v, %v; want ErrRecordValue", ids, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(ids, []RecordIdentifier{{Name: "c", Value: c.want}}) {
				t.Fatalf("got %v, %v; want %q", ids, err, c.want)
			}
		})
	}
}

func TestSealAndOpenColumn(t *testing.T) {
	ctx := context.Background()
	c := &prefixCipher{}
	plain := "s3cret"
	stored, err := SealColumn(ctx, c, "t.c", &plain, RecordInt("id", int64(1)))
	if err != nil || string(*stored) != "id=1;|s3cret" {
		t.Fatalf("seal: %v, %v", stored, err)
	}
	if got, err := OpenColumnNotNull[string](ctx, c, "t.c", stored, RecordInt("id", int16(1))); err != nil || got != plain {
		t.Fatalf("open: %q, %v", got, err)
	}
	if got, err := OpenColumn[[]byte](ctx, c, "t.c", stored, RecordInt("id", int64(1))); err != nil || string(*got) != plain {
		t.Fatalf("open bytes: %v, %v", got, err)
	}
	empty := ""
	if stored, err = SealColumn(ctx, c, "t.c", &empty, RecordInt("id", int64(1))); err != nil || stored == nil {
		t.Fatalf("an empty value is not NULL: %v, %v", stored, err)
	}

	calls := c.calls
	if s, err := SealColumn[string](ctx, nil, "t.c", nil, RecordText("id", "")); s != nil || err != nil {
		t.Fatalf("NULL: %v, %v", s, err)
	}
	if p, err := OpenColumn[string](ctx, c, "t.c", nil, recordError("id", "x")); p != nil || err != nil {
		t.Fatalf("NULL: %v, %v", p, err)
	}
	if _, err := OpenColumnNotNull[string](ctx, c, "t.c", nil); !errors.Is(err, ErrStoredNull) {
		t.Fatalf("NULL in a NOT NULL column: %v", err)
	}
	if c.calls != calls {
		t.Fatal("NULL reached the cipher")
	}
}

func TestSealAndOpenColumn_Errors(t *testing.T) {
	ctx := context.Background()
	c := &prefixCipher{}
	plain := "s3cret"
	stored := []byte("id=1;|s3cret")
	_, noCipher := SealColumn(ctx, nil, "t.c", &plain)
	_, noCipherOpen := OpenColumn[string](ctx, nil, "t.c", &stored)
	_, badRecord := SealColumn(ctx, c, "t.c", &plain, RecordUUID("id", plain))
	_, moved := OpenColumn[string](ctx, c, "t.c", &stored, RecordInt("id", int64(2)))
	for name, err := range map[string]error{"no cipher": noCipher, "no cipher open": noCipherOpen, "bad record": badRecord, "moved": moved} {
		if err == nil || !strings.Contains(err.Error(), "t.c") || strings.Contains(err.Error(), plain) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if !errors.Is(noCipher, ErrNoCipher) || !errors.Is(noCipherOpen, ErrNoCipher) || !errors.Is(badRecord, ErrRecordValue) {
		t.Errorf("errors: %v; %v; %v", noCipher, noCipherOpen, badRecord)
	}
	if c.calls != 1 {
		t.Errorf("the cipher was called %d times, want once", c.calls)
	}
}
