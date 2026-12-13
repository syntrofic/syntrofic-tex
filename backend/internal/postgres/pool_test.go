package postgres

import "testing"

func TestOpenConfiguresBoundedPool(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_DB_MAX_OPEN_CONNS", "")
	t.Setenv("SYNTROFIC_TEX_DB_MAX_IDLE_CONNS", "")

	db, err := Open("postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if got := db.Stats().MaxOpenConnections; got != defaultMaxOpenConns {
		t.Fatalf("default MaxOpenConnections = %d, want %d", got, defaultMaxOpenConns)
	}

	t.Setenv("SYNTROFIC_TEX_DB_MAX_OPEN_CONNS", "8")
	t.Setenv("SYNTROFIC_TEX_DB_MAX_IDLE_CONNS", "12")
	dbOverride, err := Open("postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer dbOverride.Close()
	if got := dbOverride.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("overridden MaxOpenConnections = %d, want 8", got)
	}

	t.Setenv("SYNTROFIC_TEX_DB_MAX_OPEN_CONNS", "invalid")
	dbInvalid, err := Open("postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer dbInvalid.Close()
	if got := dbInvalid.Stats().MaxOpenConnections; got != defaultMaxOpenConns {
		t.Fatalf("invalid env MaxOpenConnections = %d, want %d", got, defaultMaxOpenConns)
	}
}
