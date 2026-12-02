package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
)

type TemplateQuery struct {
	Paging
	Sort  string `json:"sort"`
	Order string `json:"order"`
}

type TemplateRow struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Author      string       `json:"author"`
	Owner       ProjectOwner `json:"owner"`
	LastUpdated time.Time    `json:"lastUpdated"`
}

type TemplatesResult struct {
	Query     TemplateQuery `json:"query"`
	Total     int           `json:"total"`
	Page      int           `json:"page"`
	Templates []TemplateRow `json:"templates"`
}

func (s *Service) templatesHTTP(_ http.ResponseWriter, r *http.Request, _ auth.User) (any, error) {
	return s.templateList(r.Context(), r.URL.Query())
}

func (s *Service) templateList(ctx context.Context, values url.Values) (TemplatesResult, error) {
	query := TemplateQuery{Paging: readPaging(values), Sort: cleanChoice(values.Get("sort"), "lastUpdated", "name")}
	orderBy, defaultOrder := "t.updated_at", "desc"
	if query.Sort == "name" {
		orderBy, defaultOrder = "lower(t.name)", "asc"
	}
	query.Order = readOrder(values.Get("order"), defaultOrder)
	result := TemplatesResult{Query: query, Templates: []TemplateRow{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	const match = `WHERE $1='' OR strpos(lower(t.name),lower($1))>0
	   OR strpos(lower(t.author_markdown),lower($1))>0 OR strpos(lower(t.description_markdown),lower($1))>0`
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.templates t `+match, query.Search).Scan(&result.Total); err != nil {
		return result, err
	}
	var offset int
	result.Page, offset = pageOffset(query.Paging, result.Total)
	result.Query.Page = result.Page
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id,t.name,t.author_markdown,t.updated_at,
		       coalesce(u.id,''),coalesce(u.email,''),
		       coalesce(nullif(concat_ws(' ',nullif(u.first_name,''),nullif(u.last_name,'')),''),u.display_name,'')
		  FROM syntrofic_tex.templates t LEFT JOIN syntrofic_tex.users u ON u.id=t.owner_id `+match+
		` ORDER BY `+orderBy+" "+query.Order+`,t.id LIMIT $2 OFFSET $3`, query.Search, query.PageSize, offset)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var row TemplateRow
		if err := rows.Scan(&row.ID, &row.Name, &row.Author, &row.LastUpdated, &row.Owner.ID, &row.Owner.Email, &row.Owner.Name); err != nil {
			return result, err
		}
		row.Author = templates.PlainText(row.Author)
		result.Templates = append(result.Templates, row)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (s *Service) deleteTemplateHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	id := r.PathValue("templateId")
	err := s.config.Gallery.DeleteAsAdmin(r.Context(), id, func(tx *sql.Tx, name string) error {
		return auditAction(r.Context(), tx, actor, "user", actor.ID, "delete-template", map[string]string{"templateId": id, "name": name})
	})
	if errors.Is(err, projects.ErrNotFound) {
		err = ErrNotFound
	}
	return nil, err
}
