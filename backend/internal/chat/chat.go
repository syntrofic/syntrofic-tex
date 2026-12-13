package chat

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	newMessageEvent    = "new-chat-message"
	editMessageEvent   = "edit-global-message"
	deleteMessageEvent = "delete-global-message"
)

var (
	errRateLimit = errors.New("chat message rate limit reached")
)

type publishEvent func(context.Context, string, string, ...any)

type Service struct {
	db      *sql.DB
	publish publishEvent
}

func New(db *sql.DB, publish publishEvent) *Service {
	return &Service{db: db, publish: publish}
}

type author struct {
	ID        string `json:"id,omitempty"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
}

type message struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id,omitempty"`
	User      author `json:"user"`
	Timestamp int64  `json:"timestamp"`
	EditedAt  *int64 `json:"edited_at,omitempty"`
	Content   string `json:"content"`
}

type access struct {
	project string
	user    string
	role    string
}

// The project and membership are locked in the same order as project
// mutations. A concurrent removal or token-access change therefore cannot
// race the authorization check and a chat write.
func lockAccess(ctx context.Context, tx *sql.Tx, a access, send bool) (string, error) {
	lock := " FOR SHARE"
	if send {
		lock = " FOR UPDATE"
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id = $1 AND deleted_at IS NULL`+lock, a.project).Scan(&id)
	if err != nil {
		return "", notFound(err)
	}
	var role string
	var restricted bool
	err = tx.QueryRowContext(ctx, `
		SELECT m.role, EXISTS (
		    SELECT 1 FROM syntrofic_tex.project_legacy_members l
		    WHERE l.project_id = m.project_id AND l.user_id = m.user_id
		)
		FROM syntrofic_tex.project_members m
		WHERE m.project_id = $1 AND m.user_id = $2
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id) FOR SHARE`, a.project, a.user).Scan(&role, &restricted)
	if err != nil {
		return "", notFound(err)
	}
	if restricted {
		return "", projects.ErrForbidden
	}
	return role, nil
}

func readMessages(ctx context.Context, tx *sql.Tx, project string, limit int, before *int64) ([]message, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.id, m.content, m.sent_at, m.edited_at,
		       coalesce(u.id, ''), coalesce(u.email, ''), coalesce(u.first_name, ''), coalesce(u.last_name, '')
		FROM syntrofic_tex.project_chat_messages m
		LEFT JOIN syntrofic_tex.users u ON u.id = m.user_id
		WHERE m.project_id = $1 AND ($2::bigint IS NULL OR m.sent_at < $2)
		ORDER BY m.sent_at DESC LIMIT $3`, project, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make([]message, 0, limit)
	for rows.Next() {
		var m message
		if err := rows.Scan(&m.ID, &m.Content, &m.Timestamp, &m.EditedAt,
			&m.User.ID, &m.User.Email, &m.User.FirstName, &m.User.LastName); err != nil {
			return nil, err
		}
		m.UserID = m.User.ID
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

func takeSendSlot(ctx context.Context, tx *sql.Tx, user string) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_chat_send_limits AS limits (user_id, started_at, messages)
		VALUES ($1, CURRENT_TIMESTAMP, 1)
		ON CONFLICT (user_id) DO UPDATE SET
		  started_at = CASE WHEN limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP
		               THEN CURRENT_TIMESTAMP ELSE limits.started_at END,
		  messages = CASE WHEN limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP
		             THEN 1 ELSE limits.messages + 1 END
		WHERE limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP OR limits.messages < 100`, user)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return errRateLimit
	}
	return nil
}

func createMessage(ctx context.Context, tx *sql.Tx, a access, content string) (message, error) {
	if err := takeSendSlot(ctx, tx, a.user); err != nil {
		return message{}, err
	}
	var entropy [12]byte
	rand.Read(entropy[:])
	m := message{ID: hex.EncodeToString(entropy[:]), UserID: a.user, Content: content}
	// The upstream browser paginates by millisecond timestamp alone. Allocate
	// distinct timestamps even when two collaborators send in the same tick.
	err := tx.QueryRowContext(ctx, `
		WITH now_ms AS (
		    SELECT (extract(epoch FROM clock_timestamp()) * 1000)::bigint AS ts
		), created AS (
		    INSERT INTO syntrofic_tex.project_chat_messages (project_id, id, user_id, content, sent_at)
		    SELECT $1, $2, $3, $4, greatest(now_ms.ts, coalesce((
		        SELECT sent_at+1 FROM syntrofic_tex.project_chat_messages
		        WHERE project_id = $1 ORDER BY sent_at DESC LIMIT 1
		    ), now_ms.ts))
		    FROM now_ms
		    RETURNING sent_at, user_id
		)
		SELECT created.sent_at, u.id, u.email, u.first_name, u.last_name
		FROM created JOIN syntrofic_tex.users u ON u.id = created.user_id`,
		a.project, m.ID, a.user, content).Scan(
		&m.Timestamp, &m.User.ID, &m.User.Email, &m.User.FirstName, &m.User.LastName)
	return m, err
}

func messageAuthor(ctx context.Context, tx *sql.Tx, a access, id string) error {
	var user sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT user_id FROM syntrofic_tex.project_chat_messages
		WHERE project_id = $1 AND id = $2 FOR UPDATE`, a.project, id).Scan(&user)
	if err != nil {
		return notFound(err)
	}
	if !user.Valid || user.String != a.user {
		return projects.ErrForbidden
	}
	return nil
}

func canDeleteMessage(ctx context.Context, tx *sql.Tx, a access, id string) error {
	var user sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT user_id FROM syntrofic_tex.project_chat_messages
		WHERE project_id = $1 AND id = $2 FOR UPDATE`, a.project, id).Scan(&user)
	if err != nil {
		return notFound(err)
	}
	if a.role == "owner" || (user.Valid && user.String == a.user) {
		return nil
	}
	return projects.ErrForbidden
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return projects.ErrNotFound
	}
	return err
}
