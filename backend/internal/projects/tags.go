package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
)

var tagColor = regexp.MustCompile(`^(#[a-fA-F0-9]{6}|hsl\([0-9]{1,3}, 70%, 45%\))$`)

type Tag struct {
	ID         string   `json:"_id"`
	UserID     string   `json:"user_id"`
	Name       string   `json:"name"`
	Color      *string  `json:"color,omitempty"`
	ProjectIDs []string `json:"project_ids"`
}

type tagRequest struct {
	Name  string  `json:"name"`
	Color *string `json:"color"`
}

func validTag(in tagRequest) bool {
	return strings.TrimSpace(in.Name) != "" && utf16Length(in.Name) <= 50 &&
		strings.IndexFunc(in.Name, unicode.IsControl) < 0 &&
		(in.Color == nil || tagColor.MatchString(*in.Color))
}

func (s *Service) ListTags(ctx context.Context, userID string) ([]Tag, error) {
	return s.listTags(ctx, userID, "")
}

func (s *Service) listTags(ctx context.Context, userID, tagID string) ([]Tag, error) {
	if err := invalidOwner(userID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id,t.user_id,t.name,t.color,
		       coalesce(json_agg(m.project_id ORDER BY m.project_id) FILTER (WHERE m.project_id IS NOT NULL),'[]'::json)
		FROM syntrofic_tex.project_tags t
		LEFT JOIN syntrofic_tex.project_tag_members m ON m.tag_id=t.id AND m.user_id=t.user_id
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		WHERE t.user_id=$1 AND ($2='' OR t.id=$2)
		GROUP BY t.id ORDER BY t.id`, userID, tagID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var tag Tag
		var ids []byte
		if err := rows.Scan(&tag.ID, &tag.UserID, &tag.Name, &tag.Color, &ids); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ids, &tag.ProjectIDs); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func (s *Service) listTagsHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	tags, err := s.ListTags(r.Context(), userID)
	if err != nil {
		return err
	}
	return writeJSON(w, tags)
}

func (s *Service) createTagHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input tagRequest
	if err := readJSON(w, r, &input); err != nil || !validTag(input) {
		return ErrInvalid
	}
	var tagID string
	err := s.db.QueryRowContext(r.Context(), `
		INSERT INTO syntrofic_tex.project_tags(id,user_id,name,color) VALUES ($1,$2,$3,$4)
		ON CONFLICT(user_id,name) DO UPDATE SET name=excluded.name RETURNING id`, id(), userID, input.Name, input.Color).Scan(&tagID)
	if err != nil {
		return err
	}
	found, err := s.listTags(r.Context(), userID, tagID)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return ErrNotFound
	}
	return writeJSON(w, found[0])
}

func (s *Service) editTagHTTP(rename bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		tagID := r.PathValue("tagID")
		if !objectid.Valid(tagID) {
			return ErrNotFound
		}
		var input tagRequest
		if err := readJSON(w, r, &input); err != nil || !validTag(input) || rename && input.Color != nil {
			return ErrInvalid
		}
		res, err := s.db.ExecContext(r.Context(), `
			UPDATE syntrofic_tex.project_tags SET name=$3,color=CASE WHEN $5 THEN color ELSE $4 END WHERE user_id=$1 AND id=$2`,
			userID, tagID, input.Name, input.Color, rename)
		var constraint *pgconn.PgError
		if errors.As(err, &constraint) && constraint.Code == "23505" {
			return ErrConflict
		}
		return writeTagMutation(w, res, err)
	}
}

func (s *Service) deleteTagHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	tagID := r.PathValue("tagID")
	if !objectid.Valid(tagID) {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(r.Context(), `DELETE FROM syntrofic_tex.project_tags WHERE user_id=$1 AND id=$2`, userID, tagID)
	return writeTagMutation(w, res, err)
}

func writeTagMutation(w http.ResponseWriter, res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) updateTagProjectsHTTP(add, multiple bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		tagID := r.PathValue("tagID")
		if !objectid.Valid(tagID) {
			return ErrNotFound
		}
		var input struct {
			IDs []string `json:"projectIds"`
		}
		if multiple {
			if err := readJSON(w, r, &input); err != nil {
				return err
			}
		} else {
			input.IDs = []string{r.PathValue("projectID")}
		}
		for _, projectID := range input.IDs {
			if !objectid.Valid(projectID) {
				return ErrInvalid
			}
		}
		slices.Sort(input.IDs)
		input.IDs = slices.Compact(input.IDs)
		if err := s.updateTagProjects(r.Context(), userID, tagID, input.IDs, add); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) updateTagProjects(ctx context.Context, userID, tagID string, projectIDs []string, add bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var ownedTagID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.project_tags WHERE user_id=$1 AND id=$2 FOR UPDATE`, userID, tagID).Scan(&ownedTagID)
	if err != nil {
		return notFound(err)
	}
	if len(projectIDs) == 0 {
		return tx.Commit()
	}
	if add {
		var count int
		err = tx.QueryRowContext(ctx, `
			SELECT count(*) FROM syntrofic_tex.project_members WHERE user_id=$1 AND project_id=ANY($2::text[])
			AND syntrofic_tex.project_membership_active(project_id,user_id)`, userID, projectIDs).Scan(&count)
		if err != nil {
			return err
		}
		if count != len(projectIDs) {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.project_tag_members(user_id,tag_id,project_id)
			SELECT $1,$2,unnest($3::text[]) ON CONFLICT(tag_id,project_id) DO NOTHING`, userID, tagID, projectIDs)
	} else {
		_, err = tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_tag_members WHERE user_id=$1 AND tag_id=$2 AND project_id=ANY($3::text[])`, userID, tagID, projectIDs)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}
