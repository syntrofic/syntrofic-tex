package admin

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/connstats"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

var (
	ErrUnauthorized = errors.New("sign in required")
	ErrForbidden    = errors.New("site administrator access required")
	ErrNotFound     = errors.New("admin record not found")
	errBadRequest   = errors.New("invalid admin request")
	errOwnAI        = errors.New("cannot change personal AI access or usage")
	errOwnFeatures  = errors.New("cannot change the features of your own account")
	localID         = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

const guestIssuer = "syntrofic:project-guest"

type Config struct {
	IDs                 string
	AllowOpenAnyProject bool
	Workbench           *workbench.Service
	Projects            *projects.Service
	History             *history.Service
	Gallery             *templates.Service
	ImageNames          []ImageName
	SiteOperations      *siteops.Service
	DisconnectEditors   func()
	SocketGroups        func() []connstats.Group
}

type Service struct {
	db     *sql.DB
	config Config
	ids    map[string]bool
	idList []string
}

func New(db *sql.DB, config Config) (*Service, error) {
	if db == nil {
		return nil, errors.New("site administration requires PostgreSQL")
	}
	service := &Service{db: db, config: config, ids: make(map[string]bool), idList: []string{}}
	for _, part := range strings.FieldsFunc(config.IDs, func(r rune) bool { return r == ',' || r == '\n' || r == ' ' || r == '\t' || r == '\r' }) {
		if !localID.MatchString(part) {
			return nil, errors.New("site admin IDs must be local 24-character hexadecimal account IDs")
		}
		if !service.ids[part] {
			service.ids[part] = true
			service.idList = append(service.idList, part)
		}
	}
	return service, nil
}

func (s *Service) IsAdmin(id string) bool {
	return s != nil && s.ids[id]
}

func (s *Service) AllowOpenAnyProject() bool {
	return s != nil && s.config.AllowOpenAnyProject
}

func (s *Service) requireAdmin(ctx context.Context) (auth.User, error) {
	user, ok := auth.CurrentUser(ctx)
	switch {
	case !ok:
		return auth.User{}, ErrUnauthorized
	case !s.IsAdmin(user.ID):
		return auth.User{}, ErrForbidden
	default:
		return user, nil
	}
}

func (s *Service) queryUser(ctx context.Context, target string) error {
	if !localID.MatchString(target) {
		return ErrNotFound
	}
	var id string
	return missingRecord(s.db.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 AND issuer<>$2`, target, guestIssuer).Scan(&id))
}

func missingRecord(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

type endpoint func(http.ResponseWriter, *http.Request, auth.User) (any, error)

func (s *Service) api(write bool, handle endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		user, err := s.requireAdmin(r.Context())
		if err == nil && write {
			expected := auth.CSRFToken(r.Context())
			if expected == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(expected)) != 1 {
				err = ErrForbidden
			}
		}
		if err != nil {
			writeAdminError(w, err)
			return
		}
		payload, err := handle(w, r, user)
		if err != nil {
			writeAdminError(w, err)
			return
		}
		if payload == nil {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeJSON(w, http.StatusOK, payload)
	}
}

func writeAdminError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	detail := "site administration is temporarily unavailable"
	switch {
	case errors.Is(err, ErrUnauthorized):
		status, detail = http.StatusUnauthorized, ErrUnauthorized.Error()
	case errors.Is(err, ErrForbidden):
		status, detail = http.StatusForbidden, ErrForbidden.Error()
	case errors.Is(err, ErrNotFound):
		status, detail = http.StatusNotFound, ErrNotFound.Error()
	case errors.Is(err, errBadRequest), errors.Is(err, errOwnAI), errors.Is(err, errOwnFeatures):
		status, detail = http.StatusBadRequest, err.Error()
	}
	writeJSON(w, status, map[string]string{"message": detail})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type Paging struct {
	Page     int    `json:"page"`
	PageSize int    `json:"pageSize"`
	Search   string `json:"search"`
}

var pageSizes = []int{10, 20, 50, 100, 200}

func readPaging(query url.Values) Paging {
	page, _ := strconv.Atoi(query.Get("page"))
	requested, _ := strconv.Atoi(query.Get("pageSize"))
	pageSize := 10
	for _, size := range pageSizes {
		if requested == size {
			pageSize = size
		}
	}
	search := []rune(strings.TrimSpace(strings.ReplaceAll(query.Get("search"), "\x00", "")))
	return Paging{Page: max(1, page), PageSize: pageSize, Search: string(search[:min(len(search), 200)])}
}

func pageOffset(paging Paging, total int) (page, offset int) {
	page = min(paging.Page, max(1, (total+paging.PageSize-1)/paging.PageSize))
	return page, (page - 1) * paging.PageSize
}

func cleanChoice(value, fallback string, allowed ...string) string {
	for _, single := range allowed {
		if single == value {
			return value
		}
	}
	return fallback
}

func readOrder(order, fallback string) string {
	return cleanChoice(order, fallback, "asc", "desc")
}
