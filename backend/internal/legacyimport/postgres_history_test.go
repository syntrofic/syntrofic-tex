package legacyimport

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestReadLegacyHistoryID(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  string
		valid bool
	}{
		{"absent", bson.RawValue{}, "", true},
		{"null", bson.RawValue{Type: bson.TypeNull}, "", true},
		{"mongo object ID string", "5fcf9c3b8067836e79cfca21", "5fcf9c3b8067836e79cfca21", true},
		{"PostgreSQL integer", int32(42), "42", true},
		{"PostgreSQL int64 representation", int64(42), "42", true},
		{"PostgreSQL double representation", float64(42), "42", true},
		{"PostgreSQL decimal string", "42", "42", true},
		{"non-integer", 42.9, "", false},
		{"out of range", int64(2147483648), "", false},
		{"leading zero", "042", "", false},
		{"zero", int32(0), "", false},
		{"non-ID", true, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			raw, ok := tc.value.(bson.RawValue)
			if !ok {
				kind, data, err := bson.MarshalValue(tc.value)
				if err != nil {
					t.Fatal(err)
				}
				raw = bson.RawValue{Type: kind, Value: data}
			}
			id, err := readHistoryID(raw)
			if id != tc.want || (err == nil) != tc.valid {
				t.Fatalf("history ID = %q, %v", id, err)
			}
		})
	}
}
