package iam

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type AdminProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type AdminAuthMethod struct {
	Type           string `json:"type"`
	ProviderID     string `json:"providerId"`
	Name           string `json:"name"`
	ExternalUserID string `json:"externalUserId,omitempty"`
}

type AdminUserRow struct {
	ID           string            `json:"id"`
	Email        string            `json:"email"`
	FirstName    string            `json:"firstName,omitempty"`
	LastName     string            `json:"lastName,omitempty"`
	IsAdmin      bool              `json:"isAdmin"`
	Suspended    bool              `json:"suspended"`
	LoginCount   int64             `json:"loginCount"`
	SignUpDate   time.Time         `json:"signUpDate"`
	LastLoggedIn *time.Time        `json:"lastLoggedIn,omitempty"`
	LastActive   *time.Time        `json:"lastActive,omitempty"`
	AuthMethods  []AdminAuthMethod `json:"authMethods"`
	Deleted      bool              `json:"deleted"`
}

type AdminUsersQuery struct {
	Search   string
	Status   string
	Auth     string
	Role     string
	Sort     string
	Order    string
	Page     int
	PageSize int
}

type AdminUserCounts struct {
	Auth   map[string]int `json:"auth"`
	Status map[string]int `json:"status"`
	Role   map[string]int `json:"role"`
	Users  int            `json:"users"`
}

type AdminUsersList struct {
	Users            []AdminUserRow
	Total            int
	Page             int
	ActiveUsersCount int
	Counts           AdminUserCounts
	Providers        []AdminProvider
}

type AdminUserRecord struct {
	Email         string
	FirstName     string
	LastName      string
	Issuer        string
	Subject       string
	EmailVerified bool
	LoginCount    int64
	SignUpDate    time.Time
	LastLoggedIn  *time.Time
	LastActive    *time.Time
	LastLoginIP   string
	Suspended     bool
}

type AdminPATSummary struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

type AdminBrowserSession struct {
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"session_created"`
}

// ErrSessionUnauthorized indicates a missing or inactive current session during admin self-session cleanup.
var ErrSessionUnauthorized = errors.New("session unauthorized")

const adminFilteredUsersSQL = `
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

func adminUsersOrderSQL(q AdminUsersQuery) string {
	dir := "desc"
	if q.Order == "asc" {
		dir = "asc"
	}
	order := " " + dir + " NULLS LAST"
	switch q.Sort {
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

// AdminListUsersTx executes the paginated admin user inventory query inside tx.
func AdminListUsersTx(ctx context.Context, tx *sql.Tx, adminIDs []string, q AdminUsersQuery) (AdminUsersList, error) {
	result := AdminUsersList{
		Users:     []AdminUserRow{},
		Providers: []AdminProvider{},
		Counts: AdminUserCounts{
			Auth:   map[string]int{"all": 0, "local": 0, "ldap": 0, "saml": 0, "pending": 0},
			Status: map[string]int{"all": 0, "active": 0, "suspended": 0, "never_logged_in": 0, "inactive": 0, "deleted": 0},
			Role:   map[string]int{"all": 0, "admin": 0, "user": 0},
		},
	}
	args := []any{adminIDs, GuestIssuer, q.Search, q.Status, q.Role, q.Auth}
	err := tx.QueryRowContext(ctx, adminFilteredUsersSQL+`
		SELECT (SELECT count(*) FROM inventory),
		       (SELECT count(*) FROM inventory WHERE status='active'),
		       count(*) FILTER (WHERE status_match AND role_match AND auth_match)
		  FROM filtered`, args...).Scan(&result.Counts.Users, &result.ActiveUsersCount, &result.Total)
	if err != nil {
		return result, err
	}
	rows, err := tx.QueryContext(ctx, adminFilteredUsersSQL+`
		SELECT 'auth', auth_method, count(*) FROM filtered WHERE status_match AND role_match GROUP BY auth_method
		UNION ALL SELECT 'role', role, count(*) FROM filtered WHERE status_match AND auth_match GROUP BY role
		UNION ALL SELECT 'status', status, count(*) FROM filtered WHERE role_match AND auth_match GROUP BY status
		UNION ALL SELECT 'provider', issuer, 0 FROM inventory GROUP BY issuer
		ORDER BY 1, 2`, args...)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var dimension, key string
		var count int
		if err := rows.Scan(&dimension, &key, &count); err != nil {
			_ = rows.Close()
			return result, err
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
			result.Providers = append(result.Providers, AdminProvider{ID: key, Name: "Casdoor"})
			if _, exists := result.Counts.Auth["oidc:"+key]; !exists {
				result.Counts.Auth["oidc:"+key] = 0
			}
			continue
		}
		options[key] = count
		options["all"] += count
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return result, err
	}
	_ = rows.Close()

	pageSize := max(1, q.PageSize)
	result.Page = min(max(1, q.Page), max(1, (result.Total+pageSize-1)/pageSize))
	offset := (result.Page - 1) * pageSize
	userRows, err := tx.QueryContext(ctx, adminFilteredUsersSQL+`
		SELECT id,email,first_name,last_name,issuer,login_count,created_at,last_logged_in,last_active,suspended,role='admin'
		  FROM filtered WHERE status_match AND role_match AND auth_match
		 ORDER BY `+adminUsersOrderSQL(q)+` LIMIT $7 OFFSET $8`, append(args, pageSize, offset)...)
	if err != nil {
		return result, err
	}
	defer userRows.Close()
	for userRows.Next() {
		var row AdminUserRow
		var issuer string
		if err := userRows.Scan(&row.ID, &row.Email, &row.FirstName, &row.LastName, &issuer, &row.LoginCount, &row.SignUpDate, &row.LastLoggedIn, &row.LastActive, &row.Suspended, &row.IsAdmin); err != nil {
			return result, err
		}
		row.AuthMethods = []AdminAuthMethod{{Type: "oidc", ProviderID: issuer, Name: "Casdoor"}}
		result.Users = append(result.Users, row)
	}
	return result, userRows.Err()
}

// AdminGetUserTx reads a non-guest user record inside tx.
func AdminGetUserTx(ctx context.Context, tx *sql.Tx, userID string) (AdminUserRecord, error) {
	var rec AdminUserRecord
	err := tx.QueryRowContext(ctx, `
		SELECT email,first_name,last_name,issuer,subject,email_verified,login_count,created_at,
		       last_logged_in,last_active,last_login_ip,suspended
		  FROM syntrofic_tex.users
		 WHERE id=$1 AND issuer<>$2`, userID, GuestIssuer).
		Scan(&rec.Email, &rec.FirstName, &rec.LastName, &rec.Issuer, &rec.Subject, &rec.EmailVerified,
			&rec.LoginCount, &rec.SignUpDate, &rec.LastLoggedIn, &rec.LastActive, &rec.LastLoginIP, &rec.Suspended)
	return rec, err
}

// ListUserPATs returns personal access tokens owned by userID ordered newest-first.
func ListUserPATs(ctx context.Context, q postgres.DBTX, userID string) ([]AdminPATSummary, error) {
	tokens := []AdminPATSummary{}
	rows, err := q.QueryContext(ctx, `
		SELECT id,token_partial,created_at,expires_at,last_used_at
		  FROM syntrofic_tex.git_access_tokens WHERE user_id=$1 ORDER BY created_at DESC,id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var token AdminPATSummary
		if err := rows.Scan(&token.ID, &token.Prefix, &token.CreatedAt, &token.ExpiresAt, &token.LastUsedAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, rows.Err()
}

// ListActiveBrowserSessions lists unexpired browser sessions for userID.
func ListActiveBrowserSessions(ctx context.Context, q postgres.DBTX, userID string) ([]AdminBrowserSession, error) {
	result := []AdminBrowserSession{}
	rows, err := q.QueryContext(ctx, `
		SELECT ip_address,created_at FROM syntrofic_tex.sessions
		 WHERE user_id=$1 AND expires_at>CURRENT_TIMESTAMP ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var session AdminBrowserSession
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

// AdminClearUserSessionsTx deletes sessions for userID (excluding preserveHash when set)
// and returns the active sessions revoked and remaining active sessions.
func AdminClearUserSessionsTx(ctx context.Context, tx *sql.Tx, userID string, preserveHash []byte) (revoked, remaining []AdminBrowserSession, err error) {
	if preserveHash != nil {
		var active bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM syntrofic_tex.sessions
			 WHERE user_id=$1 AND token_hash=$2 AND expires_at>CURRENT_TIMESTAMP)`, userID, preserveHash).Scan(&active); err != nil {
			return nil, nil, err
		}
		if !active {
			return nil, nil, ErrSessionUnauthorized
		}
	}
	rows, err := tx.QueryContext(ctx, `
		DELETE FROM syntrofic_tex.sessions WHERE user_id=$1 AND ($2::bytea IS NULL OR token_hash<>$2)
		RETURNING coalesce(ip_address,''), created_at, expires_at > CURRENT_TIMESTAMP`, userID, preserveHash)
	if err != nil {
		return nil, nil, err
	}
	revoked = []AdminBrowserSession{}
	for rows.Next() {
		var session AdminBrowserSession
		var active bool
		if err := rows.Scan(&session.IPAddress, &session.CreatedAt, &active); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		if active {
			revoked = append(revoked, session)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, err
	}
	_ = rows.Close()
	remaining, err = ListActiveBrowserSessions(ctx, tx, userID)
	return revoked, remaining, err
}
