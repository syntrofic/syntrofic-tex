package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
)

type TemplateQuery struct {
	Paging
	Sort  string `json:"sort"`
	Order string `json:"order"`
}

type TemplateRow = templates.AdminTemplateRow

type TemplatesResult struct {
	Query     TemplateQuery `json:"query"`
	Total     int           `json:"total"`
	Page      int           `json:"page"`
	Templates []TemplateRow `json:"templates"`
}

func (s *Service) templatesHTTP(_ http.ResponseWriter, r *http.Request, _ iam.User) (any, error) {
	return s.templateList(r.Context(), r.URL.Query())
}

func (s *Service) templateList(ctx context.Context, values url.Values) (TemplatesResult, error) {
	query := TemplateQuery{Paging: readPaging(values), Sort: cleanChoice(values.Get("sort"), "lastUpdated", "name")}
	defaultOrder := "desc"
	if query.Sort == "name" {
		defaultOrder = "asc"
	}
	query.Order = readOrder(values.Get("order"), defaultOrder)
	result := TemplatesResult{Query: query, Templates: []TemplateRow{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	page, err := templates.AdminListTemplatesTx(ctx, tx, query.Search, query.Sort, query.Order, query.Page, query.PageSize)
	if err != nil {
		return result, err
	}
	result.Total = page.Total
	result.Page = page.Page
	result.Query.Page = page.Page
	result.Templates = page.Templates
	return result, tx.Commit()
}

func (s *Service) deleteTemplateHTTP(_ http.ResponseWriter, r *http.Request, actor iam.User) (any, error) {
	id := r.PathValue("templateId")
	err := s.config.Gallery.DeleteAsAdmin(r.Context(), id, func(tx *sql.Tx, name string) error {
		return auditAction(r.Context(), tx, actor, "user", actor.ID, "delete-template", map[string]string{"templateId": id, "name": name})
	})
	if errors.Is(err, projects.ErrNotFound) {
		err = ErrNotFound
	}
	return nil, err
}
