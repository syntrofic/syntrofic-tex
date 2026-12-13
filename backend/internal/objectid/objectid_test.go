package objectid

import "testing"

func TestValidAndNew(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 64; i++ {
		id := New()
		if !Valid(id) {
			t.Fatalf("generated ID %q is not valid", id)
		}
		if seen[id] {
			t.Fatalf("duplicate generated ID %q", id)
		}
		seen[id] = true
	}
	for _, valid := range []string{
		"0123456789abcdef01234567",
		"000000000000000000000000",
		"ffffffffffffffffffffffff",
	} {
		if !Valid(valid) {
			t.Fatalf("expected Valid(%q) == true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"0123456789abcdef0123456",
		"0123456789abcdef012345678",
		"0123456789ABCDEF01234567",
		"0123456789abcdef0123456g",
		" 123456789abcdef01234567",
	} {
		if Valid(invalid) {
			t.Fatalf("expected Valid(%q) == false", invalid)
		}
	}
}
