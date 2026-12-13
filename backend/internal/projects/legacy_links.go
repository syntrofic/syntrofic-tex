package projects

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/secretbox"
)

var (
	legacyReadPattern = regexp.MustCompile(`^[a-z]{12}$`)
	legacyEditPattern = regexp.MustCompile(`^[0-9]{1,32}[a-z]{6,12}$`)
)

// ValidLegacyShareToken follows the upstream path format for the original
// read-only and edit links.
func ValidLegacyShareToken(token string, readOnly bool) bool {
	if readOnly {
		return legacyReadPattern.MatchString(token)
	}
	return legacyEditPattern.MatchString(token)
}

type legacyTokens struct {
	ReadOnly         string `json:"readOnly,omitempty"`
	ReadOnlyHash     string `json:"readOnlyHashPrefix,omitempty"`
	ReadAndWrite     string `json:"readAndWrite,omitempty"`
	ReadAndWriteHash string `json:"readAndWriteHashPrefix,omitempty"`
	EditPrefix       string `json:"readAndWritePrefix,omitempty"`
}

type legacyRequireAccept struct {
	ProjectName string `json:"projectName"`
}

type legacyGrant struct {
	RequireAccept         *legacyRequireAccept `json:"requireAccept,omitempty"`
	Redirect              string               `json:"redirect,omitempty"`
	HigherAccess          bool                 `json:"higherAccess,omitempty"`
	TokenAccessGranted    string               `json:"tokenAccessGranted,omitempty"`
	GrantAnonymousAccess  string               `json:"grantAnonymousAccess,omitempty"`
	AnonWriteAccessDenied bool                 `json:"anonWriteAccessDenied,omitempty"`
}

func randomTokenCharacters(length int, alphabet string) string {
	var random [32]byte
	output := make([]byte, 0, length)
	bound := 256 / len(alphabet) * len(alphabet)
	for len(output) < length {
		rand.Read(random[:])
		for _, value := range random {
			if int(value) < bound {
				output = append(output, alphabet[int(value)%len(alphabet)])
				if len(output) == length {
					break
				}
			}
		}
	}
	return string(output)
}

func newLegacyTokens() legacyTokens {
	const lower = "abcdefghijklmnopqrstuvwxyz"
	read := randomTokenCharacters(12, lower)
	prefix := randomTokenCharacters(10, "0123456789")
	edit := prefix + randomTokenCharacters(12, lower)
	return legacyTokens{ReadOnly: read, ReadOnlyHash: tokenHashPrefix(read),
		ReadAndWrite: edit, ReadAndWriteHash: tokenHashPrefix(edit), EditPrefix: prefix}
}

func tokenHashPrefix(token string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:3])
}

func (s *Service) legacyDigest(domain, token string) []byte {
	mac := hmac.New(sha256.New, s.sharing.linkKey)
	_, _ = mac.Write([]byte("syntrofic-tex:legacy-link:" + domain + ":" + token))
	return mac.Sum(nil)
}

func (s *Service) legacyCipher() (*secretbox.Box, error) {
	return secretbox.NewFromBytes(s.legacyDigest("seal", ""))
}

// ImportLegacyLinks stores established source links with the same key and
// encryption format used when the project owner creates links in the editor.
func (s *Service) ImportLegacyLinks(ctx context.Context, tx *sql.Tx, projectID, read, edit, prefix string, dryRun bool) error {
	if !s.SharesEnabled() || !ValidLegacyShareToken(read, true) || !ValidLegacyShareToken(edit, false) ||
		prefix != strings.TrimRight(edit, "abcdefghijklmnopqrstuvwxyz") {
		return ErrInvalid
	}
	if dryRun {
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links
			WHERE read_digest=$1 OR edit_digest=$2)`, s.legacyDigest("read", read), s.legacyDigest("edit", edit)).Scan(&exists)
		if err == nil && exists {
			return errors.New("source project sharing links collide with existing links")
		}
		return err
	}
	tokens := legacyTokens{ReadOnly: read, ReadOnlyHash: tokenHashPrefix(read), ReadAndWrite: edit,
		ReadAndWriteHash: tokenHashPrefix(edit), EditPrefix: prefix}
	seal, err := s.legacyCipher()
	if err != nil {
		return err
	}
	created, err := s.insertLegacyTokens(ctx, tx, seal, projectID, tokens)
	if err == nil && !created {
		return errors.New("source project sharing links collide with existing links")
	}
	return err
}

func (s *Service) insertLegacyTokens(ctx context.Context, tx *sql.Tx, seal *secretbox.Box, projectID string, tokens legacyTokens) (bool, error) {
	encoded, err := json.Marshal(tokens)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_links (project_id,read_digest,edit_digest,sealed_tokens)
		VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, projectID, s.legacyDigest("read", tokens.ReadOnly),
		s.legacyDigest("edit", tokens.ReadAndWrite), seal.Seal(encoded, []byte(projectID)))
	if err != nil {
		return false, err
	}
	created, err := result.RowsAffected()
	return created == 1, err
}

func (s *Service) ensureLegacyTokens(ctx context.Context, tx *sql.Tx, projectID string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links WHERE project_id=$1)`, projectID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		_, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_legacy_links SET enabled=true WHERE project_id=$1`, projectID)
		return err
	}
	seal, err := s.legacyCipher()
	if err != nil {
		return err
	}
	for range 4 {
		created, err := s.insertLegacyTokens(ctx, tx, seal, projectID, newLegacyTokens())
		if err != nil {
			return err
		}
		if created {
			return nil
		}
	}
	return errors.New("could not allocate unique legacy sharing links")
}

func (s *Service) legacyTokens(ctx context.Context, userID, projectID string) (legacyTokens, error) {
	var tokens legacyTokens
	if !s.SharesEnabled() {
		return tokens, ErrForbidden
	}
	err := s.sharingView(ctx, userID, projectID, false, func(tx *sql.Tx) error {
		var sealed []byte
		var owner, restricted bool
		err := tx.QueryRowContext(ctx, `SELECT l.sealed_tokens,p.owner_id=$2,EXISTS (SELECT 1
			FROM syntrofic_tex.project_legacy_members WHERE project_id=l.project_id AND user_id=$2) OR EXISTS (
			SELECT 1 FROM syntrofic_tex.project_guest_grants WHERE project_id=l.project_id AND user_id=$2 AND link_kind='legacy-read')
			FROM syntrofic_tex.project_legacy_links l JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.project_id=$1 AND l.enabled`, projectID, userID).Scan(&sealed, &owner, &restricted)
		if err != nil {
			return notFound(err)
		}
		if !owner && !restricted {
			return nil
		}
		seal, err := s.legacyCipher()
		if err != nil {
			return err
		}
		plain, err := seal.Open(sealed, []byte(projectID))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(plain, &tokens); err != nil {
			return err
		}
		if !owner {
			tokens.ReadAndWrite, tokens.ReadAndWriteHash, tokens.EditPrefix = "", "", ""
		}
		return nil
	})
	return tokens, err
}

func (s *Service) setLegacySharing(ctx context.Context, owner, projectID, access string) error {
	if access != "private" && access != "tokenBased" {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		if access == "tokenBased" {
			if !s.SharesEnabled() {
				return ErrForbidden
			}
			if err := s.ensureLegacyTokens(ctx, tx, projectID); err != nil {
				return err
			}
			return revokeGuestLinks(ctx, tx, projectID, guestModern)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_legacy_links SET enabled=false WHERE project_id=$1`, projectID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members m USING syntrofic_tex.project_legacy_members l
			WHERE l.project_id=$1 AND m.project_id=l.project_id AND m.user_id=l.user_id AND m.role<>'owner'`, projectID)
		if err != nil {
			return err
		}
		return revokeGuestLinks(ctx, tx, projectID, guestRead, guestEdit)
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{PublicAccess: access, GuestsChanged: true})
	}
	return err
}

type legacyQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) legacyProject(ctx context.Context, queryer legacyQueryer, token string, readOnly bool) (string, error) {
	if !s.SharesEnabled() || !ValidLegacyShareToken(token, readOnly) {
		return "", ErrNotFound
	}
	scope := "edit"
	lookup := `SELECT l.project_id FROM syntrofic_tex.project_legacy_links l JOIN syntrofic_tex.projects p ON p.id=l.project_id
		WHERE l.enabled AND l.edit_digest=$1 AND p.deleted_at IS NULL`
	if readOnly {
		scope = "read"
		lookup = `SELECT l.project_id FROM syntrofic_tex.project_legacy_links l JOIN syntrofic_tex.projects p ON p.id=l.project_id
			WHERE l.enabled AND l.read_digest=$1 AND p.deleted_at IS NULL`
	}
	var projectID string
	err := queryer.QueryRowContext(ctx, lookup, s.legacyDigest(scope, token)).Scan(&projectID)
	return projectID, notFound(err)
}

func (s *Service) grantLegacy(ctx context.Context, userID, token string, readOnly, confirm bool) (legacyGrant, error) {
	role := "readAndWrite"
	if readOnly {
		role = "readOnly"
	}
	projectID, err := s.legacyProject(ctx, s.db, token, readOnly)
	if err != nil {
		return legacyGrant{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return legacyGrant{}, err
	}
	defer tx.Rollback()
	var projectName, currentRole string
	err = tx.QueryRowContext(ctx, `SELECT name FROM syntrofic_tex.projects WHERE id=$1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&projectName)
	if err != nil {
		return legacyGrant{}, notFound(err)
	}
	var enabled bool
	err = tx.QueryRowContext(ctx, `SELECT enabled FROM syntrofic_tex.project_legacy_links WHERE project_id=$1`, projectID).Scan(&enabled)
	if err != nil {
		return legacyGrant{}, notFound(err)
	}
	if !enabled {
		return legacyGrant{}, ErrNotFound
	}
	err = tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, projectID, userID).Scan(&currentRole)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return legacyGrant{}, err
	}
	if roleRank(currentRole) >= roleRank(role) {
		return legacyGrant{Redirect: "/project/" + projectID, HigherAccess: true}, tx.Commit()
	}
	if !confirm {
		return legacyGrant{RequireAccept: &legacyRequireAccept{ProjectName: projectName}}, tx.Commit()
	}
	if err := s.checkCollaboratorLimit(ctx, tx, projectID, userID, "", role, false); err != nil {
		return legacyGrant{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id,user_id,role) VALUES ($1,$2,$3)
		ON CONFLICT (project_id,user_id) DO UPDATE SET role=EXCLUDED.role`, projectID, userID, role); err != nil {
		return legacyGrant{}, err
	}
	grant := legacyGrant{Redirect: "/project/" + projectID}
	change := MembershipChange{Members: !readOnly}
	if readOnly {
		if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_members (project_id,user_id) VALUES ($1,$2)`, projectID, userID); err != nil {
			return legacyGrant{}, err
		}
		grant.TokenAccessGranted = role
	} else {
		if _, err := makeLegacyMemberDirect(ctx, tx, projectID, userID); err != nil {
			return legacyGrant{}, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_invites i USING syntrofic_tex.users u
			WHERE i.project_id=$1 AND u.id=$2 AND u.email_verified AND i.email=lower(u.email)`, projectID, userID)
		if err != nil {
			return legacyGrant{}, err
		}
		removed, err := result.RowsAffected()
		if err != nil {
			return legacyGrant{}, err
		}
		change.Invites = removed > 0
		if currentRole != "" {
			change.ReconnectUsers = []string{userID}
		}
	}
	if err := tx.Commit(); err != nil {
		return legacyGrant{}, err
	}
	if change.Members || change.Invites {
		s.publishMembership(projectID, change)
	}
	return grant, nil
}

func makeLegacyMemberDirect(ctx context.Context, tx *sql.Tx, projectID, userID string) (bool, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_legacy_members WHERE project_id=$1 AND user_id=$2`, projectID, userID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count > 0, err
}
