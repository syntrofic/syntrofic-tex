// Package templates implements the public gallery and its restricted publishing workflow.
package templates

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type Build func(ctx context.Context, userID, projectID, buildID string) (projects.Snapshot, []byte, error)
type RenderPreviews func(ctx context.Context, userID, projectID, buildID string) ([]byte, []byte, error)

type Service struct {
	db       *sql.DB
	projects *projects.Service
	build    Build
	render   RenderPreviews
	managers map[string]struct{}
	links    []Category
}

type Category struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

type Details struct {
	ID          string    `json:"id"`
	Version     string    `json:"version"`
	Name        string    `json:"name"`
	Category    string    `json:"category"`
	Language    string    `json:"language"`
	License     string    `json:"license"`
	Author      string    `json:"author"`
	AuthorMD    string    `json:"authorMD"`
	Description string    `json:"description"`
	DescMD      string    `json:"descriptionMD"`
	Compiler    string    `json:"compiler"`
	ImageName   string    `json:"imageName"`
	MainFile    string    `json:"mainFile"`
	Owner       string    `json:"owner"`
	ProjectID   *string   `json:"project_id"`
	LastUpdated time.Time `json:"lastUpdated"`
}

type ListItem struct {
	ID          string    `json:"id"`
	Version     string    `json:"version"`
	Name        string    `json:"name"`
	Author      string    `json:"author"`
	Description string    `json:"description"`
	LastUpdated time.Time `json:"lastUpdated"`
}

type Form struct {
	Name     *string `json:"name"`
	Category *string `json:"category"`
	Language *string `json:"language"`
	License  *string `json:"license"`
	Author   *string `json:"authorMD"`
	Desc     *string `json:"descriptionMD"`
}

var (
	categoryName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
	errConflict  = errors.New("template title already exists")
	errNoMain    = errors.New("please set the main file")
	errNoBuild   = errors.New("recompile from scratch")
)

func New(db *sql.DB, projectService *projects.Service, build Build, render RenderPreviews, managers, categories string) (*Service, error) {
	if db == nil || projectService == nil || build == nil || render == nil {
		return nil, errors.New("template gallery requires projects, compile output and preview renderer")
	}
	s := &Service{db: db, projects: projectService, build: build, render: render, managers: map[string]struct{}{}}
	for _, userID := range fields(managers) {
		if !objectid.Valid(userID) {
			return nil, errors.New("invalid template manager identity")
		}
		s.managers[userID] = struct{}{}
	}
	seen := map[string]bool{"all": true}
	for _, slug := range fields(categories) {
		if !categoryName.MatchString(slug) {
			return nil, errors.New("invalid template category")
		}
		if !seen[slug] {
			s.links = append(s.links, Category{Name: slug, URL: "/templates/" + slug})
			seen[slug] = true
		}
	}
	s.links = append(s.links, Category{Name: "All templates", URL: "/templates/all"})
	return s, nil
}

func fields(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func (s *Service) CanManage(userID string) bool {
	_, ok := s.managers[userID]
	return ok
}

func (s *Service) Categories() []Category {
	return s.links
}

func (s *Service) Category(slug string) string {
	for _, category := range s.links {
		if category.URL == "/templates/"+slug {
			return category.Name
		}
	}
	return ""
}

type scanner interface {
	Scan(...any) error
}

const detailColumns = `id,version::text,name,category,language,license,author_markdown,description_markdown,
	compiler,image_name,main_file,coalesce(owner_id,''),
	(SELECT p.id FROM syntrofic_tex.projects p WHERE p.id=source_project_id AND p.deleted_at IS NULL),updated_at`

func readDetails(row scanner) (Details, error) {
	var detail Details
	err := row.Scan(&detail.ID, &detail.Version, &detail.Name, &detail.Category, &detail.Language, &detail.License,
		&detail.AuthorMD, &detail.DescMD, &detail.Compiler, &detail.ImageName, &detail.MainFile,
		&detail.Owner, &detail.ProjectID, &detail.LastUpdated)
	if errors.Is(err, sql.ErrNoRows) {
		return Details{}, projects.ErrNotFound
	}
	if err != nil {
		return Details{}, err
	}
	detail.Author = markdown(detail.AuthorMD, linksOnly)
	detail.Description = markdown(detail.DescMD, richText)
	if index := strings.LastIndexByte(detail.ImageName, '/'); index >= 0 {
		detail.ImageName = detail.ImageName[index+1:]
	}
	return detail, nil
}

func (s *Service) Detail(ctx context.Context, userID, key, value string) (Details, error) {
	column := "name"
	switch key {
	case "name":
		if len(value) > 600 {
			return Details{}, projects.ErrNotFound
		}
	case "_id":
		if !objectid.Valid(value) {
			return Details{}, projects.ErrNotFound
		}
		column = "id"
	default:
		return Details{}, projects.ErrNotFound
	}
	template, err := readDetails(s.db.QueryRowContext(ctx, `SELECT `+detailColumns+
		` FROM syntrofic_tex.templates WHERE `+column+`=$1`, value))
	if !s.CanManage(userID) {
		template.ProjectID = nil
	}
	return template, err
}

type listQuery struct {
	Category, Sort, Order, Search string
	Page, Size                    int
}

func (s *Service) list(ctx context.Context, sort listQuery) (int, []ListItem, error) {
	column, order := "updated_at", "DESC"
	if sort.Sort == "name" {
		column = "lower(name)"
	}
	if sort.Order == "asc" {
		order = "ASC"
	}
	const predicate = `($1='all' OR category='/templates/'||$1)
		AND ($2='' OR strpos(lower(name), lower($2))>0 OR strpos(lower(author_markdown), lower($2))>0
			OR strpos(lower(description_markdown), lower($2))>0)`
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.templates WHERE `+predicate,
		sort.Category, sort.Search).Scan(&count); err != nil {
		return 0, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,version::text,name,author_markdown,description_markdown,updated_at
		FROM syntrofic_tex.templates WHERE `+predicate+` ORDER BY `+column+` `+order+`,id `+order+
		` LIMIT $3 OFFSET $4`, sort.Category, sort.Search, sort.Size, (sort.Page-1)*sort.Size)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	items := []ListItem{}
	for rows.Next() {
		var item ListItem
		if err := rows.Scan(&item.ID, &item.Version, &item.Name, &item.Author, &item.Description, &item.LastUpdated); err != nil {
			return 0, nil, err
		}
		item.Author, item.Description = markdown(item.Author, plainText), markdown(item.Description, plainText)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	return count, items, tx.Commit()
}

func length(text string) int {
	var n int
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

func (form *Form) validate() error {
	if form.Name != nil {
		name := strings.TrimSpace(*form.Name)
		if name == "" || length(name) > 150 || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return fmt.Errorf("%w: Invalid template title.", projects.ErrInvalid)
		}
		form.Name = &name
	}
	for _, field := range []struct {
		name string
		text *string
		max  int
	}{
		{"category", form.Category, 80}, {"language", form.Language, 80}, {"license", form.License, 512},
		{"author", form.Author, 512}, {"description", form.Desc, 4096},
	} {
		if field.text != nil && (length(*field.text) > field.max || strings.ContainsRune(*field.text, 0)) {
			return fmt.Errorf("%w: Invalid template %s.", projects.ErrInvalid, field.name)
		}
	}
	return nil
}

func valueOr(value *string, fallback string) string {
	if value == nil {
		return fallback
	}
	return *value
}

func randomID() string {
	var id [12]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func uniqueConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "templates_name_key" {
		return errConflict
	}
	return err
}

func encodeSnapshot(snapshot projects.Snapshot) ([]byte, error) {
	snapshot.ProjectID, snapshot.Name, snapshot.Revision = "", "", 0
	snapshot.Files = slices.Clone(snapshot.Files)
	for i := range snapshot.Files {
		file := &snapshot.Files[i]
		file.ID, file.Version = "", 0
		if file.Image != nil {
			file.Content = nil
		}
	}
	var result bytes.Buffer
	writer := gzip.NewWriter(&result)
	if err := json.NewEncoder(writer).Encode(snapshot); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return result.Bytes(), nil
}

func decodeSnapshot(data []byte) (projects.Snapshot, error) {
	var snapshot projects.Snapshot
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return snapshot, err
	}
	defer reader.Close()
	err = json.NewDecoder(io.LimitReader(reader, 64<<20)).Decode(&snapshot)
	return snapshot, err
}
