package legacyimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var tagColor = regexp.MustCompile(`^(#[a-fA-F0-9]{6}|hsl\([0-9]{1,3}, 70%, 45%\))$`)

func (i *Importer) readTags(ctx context.Context, p *importPlan) error {
	var err error
	p.Tags, err = i.readSourceTags(ctx, bson.M{"project_ids": p.ID, "user_id": bson.M{"$in": sortedKeys(p.AuthorMapping)}})
	return err
}

func (i *Importer) readSourceTags(ctx context.Context, filter bson.M) ([]sourceTag, error) {
	tags, err := query[sourceTag](ctx, i.source, "tags", filter, "_id", "user_id", "name", "color")
	if err != nil {
		return nil, err
	}
	for _, tag := range tags {
		if tag.Name == "" || strings.ContainsRune(tag.Name, 0) || tag.Color != "" && !tagColor.MatchString(tag.Color) {
			return nil, fmt.Errorf("invalid project tag %s", tag.ID.Hex())
		}
	}
	return tags, nil
}

func (w *projectWriter) writeTags(ctx context.Context, dryRun bool) error {
	p := w.plan
	for _, tag := range p.Tags {
		if err := writeTag(ctx, w.tx, tag, p.AuthorMapping[tag.User], p.ID, dryRun); err != nil {
			return err
		}
	}
	return nil
}

func writeTag(ctx context.Context, tx *sql.Tx, tag sourceTag, user, project string, dryRun bool) error {
	sourceID := tag.ID.Hex()
	if dryRun {
		var collision bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_tags WHERE id=$1 AND user_id<>$2)`, sourceID, user).Scan(&collision)
		if err == nil && collision {
			return fmt.Errorf("target tag %s belongs to a different user", sourceID)
		}
		return err
	}
	// Several independently imported projects may share the same personal tag.
	if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_tags(id,user_id,name,color) VALUES($1,$2,$3,NULLIF($4,'')) ON CONFLICT DO NOTHING`, sourceID, user, tag.Name, tag.Color); err != nil {
		return err
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.project_tags WHERE user_id=$1 AND (id=$2 OR name=$3) ORDER BY (id=$2) DESC LIMIT 1 FOR KEY SHARE`, user, sourceID, tag.Name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("target tag %s belongs to a different user", sourceID)
	}
	if err != nil || project == "" {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_tag_members (user_id,tag_id,project_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, user, id, project)
	return err
}
