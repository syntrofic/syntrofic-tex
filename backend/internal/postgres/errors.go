package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// PgCode returns the 5-character PostgreSQL SQLSTATE code when err wraps a pgconn.PgError.
func PgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// IsUniqueViolation reports whether err is PostgreSQL SQLSTATE 23505 (unique_violation).
func IsUniqueViolation(err error) bool {
	return PgCode(err) == "23505"
}

// IsForeignKeyViolation reports whether err is PostgreSQL SQLSTATE 23503 (foreign_key_violation).
func IsForeignKeyViolation(err error) bool {
	return PgCode(err) == "23503"
}

// IsConstraintViolation reports whether err matches SQLSTATE code and constraint name.
func IsConstraintViolation(err error, code, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code && pgErr.ConstraintName == constraint
}
