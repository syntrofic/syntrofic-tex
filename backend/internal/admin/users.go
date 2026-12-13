package admin

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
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

type Provider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type AuthMethod struct {
	Type           string `json:"type"`
	ProviderID     string `json:"providerId"`
	Name           string `json:"name"`
	ExternalUserID string `json:"externalUserId,omitempty"`
}

type UserRow struct {
	ID           string       `json:"id"`
	Email        string       `json:"email"`
	FirstName    string       `json:"firstName,omitempty"`
	LastName     string       `json:"lastName,omitempty"`
	IsAdmin      bool         `json:"isAdmin"`
	Suspended    bool         `json:"suspended"`
	LoginCount   int64        `json:"loginCount"`
	SignUpDate   time.Time    `json:"signUpDate"`
	LastLoggedIn *time.Time   `json:"lastLoggedIn,omitempty"`
	LastActive   *time.Time   `json:"lastActive,omitempty"`
	AuthMethods  []AuthMethod `json:"authMethods"`
	Deleted      bool         `json:"deleted"`
}

type UsersQuery struct {
	Paging
	Status string `json:"status"`
	Auth   string `json:"auth"`
	Role   string `json:"role"`
	Sort   string `json:"sort"`
	Order  string `json:"order"`
}

type UserCounts struct {
	Auth   map[string]int `json:"auth"`
	Status map[string]int `json:"status"`
	Role   map[string]int `json:"role"`
	Users  int            `json:"users"`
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

type GitToken struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

type Integrations struct {
	GitTokens []GitToken      `json:"gitTokens"`
	Linked    map[string]bool `json:"linked"`
}

type BrowserSession struct {
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"session_created"`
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

func usersOrder(query UsersQuery) string {
	order := " " + query.Order + " NULLS LAST"
	switch query.Sort {
	case "name":
		return "lower(last_name)" + order + ", lower(first_name)" + order + ", lower(email)" + order + ", id"
	case "email":
		return "lower(email)" + order + ", id"
	case "lastLoggedIn":
		return "last_logged_in" + order + ", id"
	case "lastActive":
		return "last_active" + order + ", id"
	default:
		return "created_at" + order + ", id"
	}
}

const filteredUsers = `
WITH inventory AS (
	SELECT u.id, u.email, u.first_name, u.last_name, u.issuer, u.created_at,
	       u.login_count, u.last_logged_in, u.last_active, u.suspended,
	       CASE WHEN u.id = ANY($1::text[]) THEN 'admin' ELSE 'user' END AS role,
	       CASE
	         WHEN u.suspended THEN 'suspended'
	         WHEN u.login_count = 0 THEN 'never_logged_in'
	         WHEN greatest(u.last_logged_in,u.last_active) >= CURRENT_TIMESTAMP - interval '1 year' THEN 'active'
	         ELSE 'inactive'
	       END AS status,
	       'oidc:' || u.issuer AS auth_method
	  FROM syntrofic_tex.users u
	 WHERE u.issuer <> $2
), filtered AS (
	SELECT *, ($4 = 'all' OR status=$4) AS status_match,
	          ($5 = 'all' OR role=$5) AS role_match,
	          ($6 = 'all' OR auth_method=$6) AS auth_match
	FROM inventory
	WHERE $3 = '' OR strpos(lower(concat_ws(' ', first_name,last_name)),lower($3)) > 0
	   OR strpos(lower(concat_ws(' ', last_name,first_name)),lower($3)) > 0
	   OR strpos(lower(email),lower($3)) > 0 OR lower(id)=lower($3)
)`

func (s *Service) UsersPage(ctx context.Context, values url.Values) (UsersResult, UsersOptions, error) {
	var result UsersResult
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return result, UsersOptions{}, err
	}
	options := s.usersOptions(actor.ID)
	query := readUsersQuery(values)
	result = UsersResult{
		Query: query, Users: []UserRow{}, Providers: []Provider{},
		Counts: UserCounts{
			Auth:   map[string]int{"all": 0, "local": 0, "ldap": 0, "saml": 0, "pending": 0},
			Status: map[string]int{"all": 0, "active": 0, "suspended": 0, "never_logged_in": 0, "inactive": 0, "deleted": 0},
			Role:   map[string]int{"all": 0, "admin": 0, "user": 0},
		},
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, options, err
	}
	defer tx.Rollback()
	args := []any{s.idList, guestIssuer, query.Search, query.Status, query.Role, query.Auth}
	err = tx.QueryRowContext(ctx, filteredUsers+`
		SELECT (SELECT count(*) FROM inventory),
		       (SELECT count(*) FROM inventory WHERE status='active'),
		       count(*) FILTER (WHERE status_match AND role_match AND auth_match)
		  FROM filtered`, args...).Scan(&result.Counts.Users, &options.ActiveUsersCount, &result.Total)
	if err != nil {
		return result, options, err
	}
	if err := readUserCounts(ctx, tx, args, &result); err != nil {
		return result, options, err
	}
	var offset int
	result.Page, offset = pageOffset(query.Paging, result.Total)
	result.Query.Page = result.Page
	rows, err := tx.QueryContext(ctx, filteredUsers+`
		SELECT id,email,first_name,last_name,issuer,login_count,created_at,last_logged_in,last_active,suspended,role='admin'
		  FROM filtered WHERE status_match AND role_match AND auth_match
		 ORDER BY `+usersOrder(query)+` LIMIT $7 OFFSET $8`, append(args, query.PageSize, offset)...)
	if err != nil {
		return result, options, err
	}
	defer rows.Close()
	for rows.Next() {
		var row UserRow
		var issuer string
		if err := rows.Scan(&row.ID, &row.Email, &row.FirstName, &row.LastName, &issuer, &row.LoginCount, &row.SignUpDate, &row.LastLoggedIn, &row.LastActive, &row.Suspended, &row.IsAdmin); err != nil {
			return result, options, err
		}
		row.AuthMethods = []AuthMethod{{Type: "oidc", ProviderID: issuer, Name: "Casdoor"}}
		result.Users = append(result.Users, row)
	}
	if err := rows.Err(); err != nil {
		return result, options, err
	}
	return result, options, tx.Commit()
}

func readUserCounts(ctx context.Context, tx *sql.Tx, args []any, result *UsersResult) error {
	rows, err := tx.QueryContext(ctx, filteredUsers+`
		SELECT 'auth', auth_method, count(*) FROM filtered WHERE status_match AND role_match GROUP BY auth_method
		UNION ALL SELECT 'role', role, count(*) FROM filtered WHERE status_match AND auth_match GROUP BY role
		UNION ALL SELECT 'status', status, count(*) FROM filtered WHERE role_match AND auth_match GROUP BY status
		UNION ALL SELECT 'provider', issuer, 0 FROM inventory GROUP BY issuer
		ORDER BY 1, 2`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var dimension, key string
		var count int
		if err := rows.Scan(&dimension, &key, &count); err != nil {
			return err
		}
		var options map[string]int
		switch dimension {
		case "auth":
			options = result.Counts.Auth
		case "role":
			options = result.Counts.Role
		case "status":
			options = result.Counts.Status
		case "provider":
			result.Providers = append(result.Providers, Provider{ID: key, Name: "Casdoor"})
			if _, exists := result.Counts.Auth["oidc:"+key]; !exists {
				result.Counts.Auth["oidc:"+key] = 0
			}
			continue
		}
		options[key] = count
		options["all"] += count
	}
	return rows.Err()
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
	var issuer, subject string
	var verified bool
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `
		SELECT u.email,u.first_name,u.last_name,u.issuer,u.subject,u.email_verified,u.login_count,u.created_at,
		       u.last_logged_in,u.last_active,u.last_login_ip,u.suspended,coalesce(ai.enabled,true)
		  FROM syntrofic_tex.users u LEFT JOIN syntrofic_tex.user_ai_access ai ON ai.user_id=u.id
		 WHERE u.id=$1 AND u.issuer<>$2`, id, guestIssuer).
		Scan(&target.Email, &target.FirstName, &target.LastName, &issuer, &subject, &verified, &target.LoginCount, &target.SignUpDate,
			&target.LastLoggedIn, &target.LastActive, &target.LastLoginIP, &target.Suspended, &target.AIEnabled)
	if err != nil {
		return result, missingRecord(err)
	}
	target.Features, err = s.userFeatures(ctx, tx, id)
	if err != nil {
		return result, err
	}
	target.AuthMethods = []AuthMethod{{Type: "oidc", ProviderID: issuer, Name: "Casdoor"}}
	target.Identifiers = []AuthMethod{{Type: "oidc", ProviderID: issuer, Name: "Casdoor", ExternalUserID: subject}}
	if target.Email != "" {
		target.Emails = append(target.Emails, Email{Email: target.Email, Primary: true, Confirmed: verified})
	}
	result.Integrations, err = userIntegrations(ctx, tx, id)
	if err != nil {
		return result, err
	}
	result.Sessions, err = userSessions(ctx, tx, id)
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func userIntegrations(ctx context.Context, tx *sql.Tx, id string) (Integrations, error) {
	result := Integrations{GitTokens: []GitToken{}, Linked: map[string]bool{"github": false, "gitlab": false, "gitea": false, "dropbox": false, "zotero": false, "mendeley": false}}
	rows, err := tx.QueryContext(ctx, `
		SELECT provider FROM syntrofic_tex.remote_git_credentials WHERE user_id=$1
		UNION ALL SELECT provider FROM syntrofic_tex.reference_accounts WHERE user_id=$1
		UNION ALL SELECT 'dropbox' FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, id)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var provider string
		if err := rows.Scan(&provider); err != nil {
			rows.Close()
			return result, err
		}
		result.Linked[provider] = true
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	rows.Close()
	rows, err = tx.QueryContext(ctx, `
		SELECT id,token_partial,created_at,expires_at,last_used_at
		  FROM syntrofic_tex.git_access_tokens WHERE user_id=$1 ORDER BY created_at DESC,id`, id)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var token GitToken
		if err := rows.Scan(&token.ID, &token.Prefix, &token.CreatedAt, &token.ExpiresAt, &token.LastUsedAt); err != nil {
			return result, err
		}
		result.GitTokens = append(result.GitTokens, token)
	}
	return result, rows.Err()
}

func userSessions(ctx context.Context, tx *sql.Tx, id string) ([]BrowserSession, error) {
	result := []BrowserSession{}
	rows, err := tx.QueryContext(ctx, `SELECT ip_address,created_at FROM syntrofic_tex.sessions
		WHERE user_id=$1 AND expires_at>CURRENT_TIMESTAMP ORDER BY created_at DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var session BrowserSession
		if err := rows.Scan(&session.IPAddress, &session.CreatedAt); err != nil {
			return nil, err
		}
		if session.IPAddress == "" {
			session.IPAddress = "—"
		}
		result = append(result, session)
	}
	return result, rows.Err()
}
