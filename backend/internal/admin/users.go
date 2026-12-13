package admin

import (
	"context"
	"database/sql"
	"net/url"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/references"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotesync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

type UsersOptions struct {
	SessionUserID          string          `json:"sessionUserId"`
	EnabledAuth            map[string]bool `json:"enabledAuth"`
	PageSizes              []int           `json:"pageSizes"`
	ActiveUsersCount       int             `json:"activeUsersCount"`
	TemplatesEnabled       bool            `json:"templatesEnabled,omitempty"`
	CasdoorManaged         bool            `json:"casdoorManaged"`
	ProjectAdminRestricted bool            `json:"projectAdminRestricted"`
	CanPurgeProjects       bool            `json:"canPurgeProjects"`
}

type (
	Provider       = iam.AdminProvider
	AuthMethod     = iam.AdminAuthMethod
	UserRow        = iam.AdminUserRow
	UserCounts     = iam.AdminUserCounts
	GitToken       = iam.AdminPATSummary
	BrowserSession = iam.AdminBrowserSession
)

type UsersQuery struct {
	Paging
	Status string `json:"status"`
	Auth   string `json:"auth"`
	Role   string `json:"role"`
	Sort   string `json:"sort"`
	Order  string `json:"order"`
}

type UsersResult struct {
	Users     []UserRow  `json:"users"`
	Total     int        `json:"total"`
	Page      int        `json:"page"`
	Query     UsersQuery `json:"query"`
	Counts    UserCounts `json:"counts"`
	Providers []Provider `json:"providers"`
}

type Email struct {
	Email     string `json:"email"`
	Primary   bool   `json:"primary"`
	Confirmed bool   `json:"confirmed"`
}

type UserDetails struct {
	UserRow
	HasPassword bool            `json:"hasPassword"`
	LastLoginIP string          `json:"lastLoginIp,omitempty"`
	Emails      []Email         `json:"emails"`
	Identifiers []AuthMethod    `json:"identifiers"`
	Locked      map[string]bool `json:"locked"`
	Features    userFeatures    `json:"features"`
	AIEnabled   bool            `json:"aiEnabled"`
}

type Integrations struct {
	GitTokens []GitToken      `json:"gitTokens"`
	Linked    map[string]bool `json:"linked"`
}

type UserDetailsPage struct {
	User           UserDetails      `json:"user"`
	SessionUserID  string           `json:"sessionUserId"`
	Integrations   Integrations     `json:"integrations"`
	Sessions       []BrowserSession `json:"sessions"`
	CasdoorManaged bool             `json:"casdoorManaged"`
}

func (s *Service) usersOptions(actor string) UsersOptions {
	return UsersOptions{
		SessionUserID: actor, EnabledAuth: map[string]bool{"oidc": true, "ldap": false, "saml": false},
		PageSizes: append([]int(nil), pageSizes...), TemplatesEnabled: s.config.Gallery != nil,
		CasdoorManaged: true, ProjectAdminRestricted: !s.config.AllowOpenAnyProject, CanPurgeProjects: s.config.Projects != nil,
	}
}

func readUsersQuery(values url.Values) UsersQuery {
	query := UsersQuery{
		Paging: readPaging(values),
		Status: cleanChoice(values.Get("status"), "all", "active", "suspended", "never_logged_in", "inactive", "deleted"),
		Role:   cleanChoice(values.Get("role"), "all", "admin", "user"),
		Sort:   cleanChoice(values.Get("sort"), "signUpDate", "name", "email", "lastLoggedIn", "lastActive", "deletedAt"),
	}

	if query.Sort == "deletedAt" && query.Status != "deleted" {
		query.Sort = "signUpDate"
	}
	if auth := values.Get("auth"); strings.HasPrefix(auth, "oidc:") && len(auth) > len("oidc:") && len(auth) <= 4096 && !strings.ContainsRune(auth, 0) {
		query.Auth = auth
	} else {
		query.Auth = cleanChoice(auth, "all", "local", "ldap", "saml", "pending")
	}
	defaultOrder := "desc"
	if query.Sort == "name" || query.Sort == "email" {
		defaultOrder = "asc"
	}
	query.Order = readOrder(values.Get("order"), defaultOrder)
	return query
}

func (s *Service) UsersPage(ctx context.Context, values url.Values) (UsersResult, UsersOptions, error) {
	var result UsersResult
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return result, UsersOptions{}, err
	}
	options := s.usersOptions(actor.ID)
	query := readUsersQuery(values)
	result = UsersResult{Query: query}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, options, err
	}
	defer tx.Rollback()

	list, err := iam.AdminListUsersTx(ctx, tx, s.idList, iam.AdminUsersQuery{
		Search:   query.Search,
		Status:   query.Status,
		Auth:     query.Auth,
		Role:     query.Role,
		Sort:     query.Sort,
		Order:    query.Order,
		Page:     query.Page,
		PageSize: query.PageSize,
	})
	if err != nil {
		return result, options, err
	}
	result.Users = list.Users
	result.Total = list.Total
	result.Page = list.Page
	result.Query.Page = list.Page
	result.Counts = list.Counts
	result.Providers = list.Providers
	options.ActiveUsersCount = list.ActiveUsersCount
	return result, options, tx.Commit()
}

func (s *Service) UserPage(ctx context.Context, id string) (UserDetailsPage, error) {
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return UserDetailsPage{}, err
	}
	if !kernel.ValidObjectID(id) {
		return UserDetailsPage{}, ErrNotFound
	}
	result := UserDetailsPage{SessionUserID: actor.ID, CasdoorManaged: true}
	result.User = UserDetails{
		UserRow: UserRow{ID: id, IsAdmin: s.IsAdmin(id)},
		Emails:  []Email{},
		Locked:  map[string]bool{"details": true, "isAdmin": true},
	}
	target := &result.User
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	rec, err := iam.AdminGetUserTx(ctx, tx, id)
	if err != nil {
		return result, missingRecord(err)
	}
	target.Email = rec.Email
	target.FirstName = rec.FirstName
	target.LastName = rec.LastName
	target.LoginCount = rec.LoginCount
	target.SignUpDate = rec.SignUpDate
	target.LastLoggedIn = rec.LastLoggedIn
	target.LastActive = rec.LastActive
	target.LastLoginIP = rec.LastLoginIP
	target.Suspended = rec.Suspended

	target.AIEnabled, err = workbench.ReadUserAccess(ctx, tx, id)
	if err != nil {
		return result, err
	}
	target.Features, err = s.userFeatures(ctx, tx, id)
	if err != nil {
		return result, err
	}
	target.AuthMethods = []AuthMethod{{Type: "oidc", ProviderID: rec.Issuer, Name: "Casdoor"}}
	target.Identifiers = []AuthMethod{{Type: "oidc", ProviderID: rec.Issuer, Name: "Casdoor", ExternalUserID: rec.Subject}}
	if target.Email != "" {
		target.Emails = append(target.Emails, Email{Email: target.Email, Primary: true, Confirmed: rec.EmailVerified})
	}
	result.Integrations, err = userIntegrations(ctx, tx, id)
	if err != nil {
		return result, err
	}
	result.Sessions, err = iam.ListActiveBrowserSessions(ctx, tx, id)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func userIntegrations(ctx context.Context, tx *sql.Tx, id string) (Integrations, error) {
	result := Integrations{
		GitTokens: []GitToken{},
		Linked:    map[string]bool{"github": false, "gitlab": false, "gitea": false, "dropbox": false, "zotero": false, "mendeley": false},
	}
	gitProviders, err := remotesync.ListLinkedProviders(ctx, tx, id)
	if err != nil {
		return result, err
	}
	for _, provider := range gitProviders {
		result.Linked[provider] = true
	}
	refProviders, err := references.ListLinkedProviders(ctx, tx, id)
	if err != nil {
		return result, err
	}
	for _, provider := range refProviders {
		result.Linked[provider] = true
	}
	dropboxLinked, err := dropboxsync.IsUserLinked(ctx, tx, id)
	if err != nil {
		return result, err
	}
	if dropboxLinked {
		result.Linked["dropbox"] = true
	}
	result.GitTokens, err = iam.ListUserPATs(ctx, tx, id)
	return result, err
}
