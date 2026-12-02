package history

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var errLabelOwner = errors.New("cannot delete another user's version")

func insertLabel(ctx context.Context, tx *sql.Tx, access projectAccess, version int64, comment string) (label, error) {
	comment = strings.TrimSpace(comment)
	if version < 0 || comment == "" || len(comment) > 512 || strings.ContainsRune(comment, 0) {
		return label{}, projects.ErrInvalid
	}
	if _, err := readRevision(ctx, tx, access.id, version); err != nil {
		return label{}, err
	}
	id := newID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.history_labels (id, project_id, version, user_id, comment)
		VALUES ($1, $2, $3, $4, $5)`, id, access.id, version, access.userID, comment); err != nil {
		return label{}, err
	}
	result, err := readLabels(ctx, tx, access.id)
	if err != nil {
		return label{}, err
	}
	index := slices.IndexFunc(result, func(item label) bool { return item.ID == id })
	if index < 0 {
		return label{}, projects.ErrNotFound
	}
	return result[index], tx.Commit()
}

func removeLabel(ctx context.Context, tx *sql.Tx, access projectAccess, id string) error {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT coalesce(user_id,'') FROM syntrofic_tex.history_labels
		WHERE project_id=$1 AND id=$2 FOR UPDATE`, access.id, id).Scan(&owner)
	if err != nil {
		return normalizeMissing(err)
	}
	if owner != access.userID && access.role != "owner" {
		return errLabelOwner
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.history_labels WHERE project_id=$1 AND id=$2`, access.id, id); err != nil {
		return err
	}
	return tx.Commit()
}
