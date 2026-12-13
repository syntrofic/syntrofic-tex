package projects

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type sharingLink struct {
	ID         string `json:"_id"`
	Token      string `json:"token"`
	Privileges any    `json:"privileges"`
	role       string
	imported   []byte
}

var importedSharingToken = regexp.MustCompile(`^[a-f0-9]{48}$`)

func validSharingToken(token string) bool {
	return validInviteToken(token) || importedSharingToken.MatchString(token)
}

func (s *Service) importedLinkDigest(projectID string, sourceDigest []byte) []byte {
	mac := hmac.New(sha256.New, s.sharing.linkKey)
	mac.Write([]byte("syntrofic-tex:imported-sharing-link:" + projectID + ":"))
	mac.Write(sourceDigest)
	return mac.Sum(nil)
}

func (s *Service) matchesSharingToken(projectID string, link sharingLink, token string) bool {
	if hmac.Equal([]byte(link.Token), []byte(token)) {
		return true
	}
	if len(link.imported) != sha256.Size || !importedSharingToken.MatchString(token) {
		return false
	}
	digest := hmac.New(sha256.New, []byte("overleaf-token-invite"))
	digest.Write([]byte(token))
	return hmac.Equal(link.imported, s.importedLinkDigest(projectID, digest.Sum(nil)))
}

// ImportReusableLink brings an offline snapshot's reusable link into a new
// project without fetching or decrypting any old bearer token.
func (s *Service) ImportReusableLink(ctx context.Context, tx *sql.Tx, projectID, linkID, role, tokenHMAC string, dryRun bool) error {
	sourceDigest, err := hex.DecodeString(tokenHMAC)
	if !s.SharesEnabled() || !kernel.ValidObjectID(linkID) || !collaborationRole(role) || err != nil || len(sourceDigest) != sha256.Size {
		return ErrInvalid
	}
	if dryRun {
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_sharing_links WHERE id=$1)`, linkID).Scan(&exists)
		if err == nil && exists {
			return errors.New("source reusable sharing link conflicts with a target link")
		}
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_sharing_links (project_id,id,role,imported_token_digest)
		VALUES ($1,$2,$3,$4)`, projectID, linkID, role, s.importedLinkDigest(projectID, sourceDigest))
	return err
}

type linkValidation struct {
	Valid       bool   `json:"valid"`
	Redirect    bool   `json:"redirect,omitempty"`
	ProjectName string `json:"projectName,omitempty"`
}

func (s *Service) loadSharingLink(ctx context.Context, tx *sql.Tx, projectID string) (sharingLink, error) {
	if s.sharing.linkKey == nil {
		return sharingLink{}, ErrNotFound
	}
	var link sharingLink
	err := tx.QueryRowContext(ctx, `SELECT id, coalesce(role,''), imported_token_digest FROM syntrofic_tex.project_sharing_links
		WHERE project_id=$1`, projectID).Scan(&link.ID, &link.role, &link.imported)
	if err != nil {
		return sharingLink{}, notFound(err)
	}
	mac := hmac.New(sha256.New, s.sharing.linkKey)
	_, _ = mac.Write([]byte("syntrofic-tex:sharing-link:" + projectID + ":" + link.ID))
	link.Token = base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	link.Privileges = false
	if link.role != "" {
		link.Privileges = link.role
	}
	return link, nil
}

func (s *Service) setSharingLink(ctx context.Context, userID, projectID, role string) (sharingLink, error) {
	var link sharingLink
	var changed bool
	err := s.modify(ctx, userID, projectID, ownerRole, func(tx *sql.Tx) error {
		if s.sharing.linkKey == nil {
			return ErrNotFound
		}
		var previous sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_sharing_links WHERE project_id=$1`, projectID).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		changed = previous.Valid && previous.String != role
		if changed {
			if err := revokeGuestLinks(ctx, tx, projectID, guestModern); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_sharing_links (project_id,id,role)
			VALUES ($1,$2,NULLIF($3,'')) ON CONFLICT (project_id) DO UPDATE SET role=EXCLUDED.role,
			imported_token_digest=CASE WHEN project_sharing_links.role IS NOT DISTINCT FROM EXCLUDED.role
				THEN project_sharing_links.imported_token_digest ELSE NULL END`, projectID, id(), role)
		if err != nil {
			return err
		}
		link, err = s.loadSharingLink(ctx, tx, projectID)
		return err
	})
	if err == nil && changed {
		s.publishMembership(projectID, MembershipChange{GuestsChanged: true})
	}
	return link, err
}

func (s *Service) validateSharingLink(ctx context.Context, userID, projectID, token string) (linkValidation, error) {
	if !kernel.ValidObjectID(projectID) || !validSharingToken(token) {
		return linkValidation{}, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return linkValidation{}, err
	}
	defer tx.Rollback()
	var legacyEnabled bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_links WHERE project_id=$1 AND enabled)`, projectID).Scan(&legacyEnabled); err != nil {
		return linkValidation{}, err
	}
	if legacyEnabled {
		return linkValidation{}, nil
	}
	link, err := s.loadSharingLink(ctx, tx, projectID)
	if errors.Is(err, ErrNotFound) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if !s.matchesSharingToken(projectID, link, token) {
		return linkValidation{}, nil
	}
	var role, name string
	var isLegacy bool
	err = tx.QueryRowContext(ctx, `SELECT p.name, coalesce(m.role,''),
		EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=p.id AND l.user_id=$2)
		FROM syntrofic_tex.projects p
		LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=$2 WHERE p.id=$1 AND p.deleted_at IS NULL`, projectID, userID).Scan(&name, &role, &isLegacy)
	if errors.Is(err, sql.ErrNoRows) {
		return linkValidation{}, nil
	}
	if err != nil {
		return linkValidation{}, err
	}
	if !isLegacy && role != "" && roleRank(role) >= roleRank(link.role) {
		return linkValidation{Valid: true, Redirect: true}, tx.Commit()
	}
	if link.role == "" {
		return linkValidation{}, nil
	}
	return linkValidation{Valid: true, ProjectName: name}, tx.Commit()
}

// SharesEnabled reports whether this instance has a reusable link key.
func (s *Service) SharesEnabled() bool { return s.sharing.linkKey != nil }

func (s *Service) registerSharing(handle func(string, endpoint)) {
	handle("GET /user/contacts", s.contactsHTTP)
	handle("GET /project/{projectID}/members", s.membersHTTP)
	handle("PUT /project/{projectID}/users/{memberID}", s.setMemberRoleHTTP)
	handle("DELETE /project/{projectID}/users/{memberID}", s.removeMemberHTTP(false))
	handle("POST /project/{projectID}/leave", s.removeMemberHTTP(true))
	handle("POST /project/{projectID}/transfer-ownership", s.transferOwnershipHTTP)
	handle("GET /project/{projectID}/invites", s.invitesHTTP)
	handle("POST /project/{projectID}/invite", s.writeInviteHTTP(false))
	handle("DELETE /project/{projectID}/invite/{inviteID}", s.revokeInviteHTTP)
	handle("POST /project/{projectID}/invite/{inviteID}/resend", s.writeInviteHTTP(true))
	handle("POST /project/{projectID}/invite/token/{token}/accept", s.acceptInviteHTTP(false))
	handle("GET /project/{projectID}/sharing-link", s.sharingLinkHTTP)
	handle("POST /project/{projectID}/sharing-link", s.setSharingLinkHTTP)
	handle("POST /project/{projectID}/settings/admin", s.setLegacySharingHTTP)
	handle("POST /project/{projectID}/share", s.acceptInviteHTTP(true))
	handle("POST /project/{projectID}/request-access", s.requestAccessHTTP)
	handle("GET /project/{projectID}/access-requests", s.accessRequestsHTTP)
	handle("DELETE /project/{projectID}/access-requests/{memberID}", s.resolveAccessRequestHTTP(false))
	handle("POST /project/{projectID}/access-requests/{memberID}/grant", s.resolveAccessRequestHTTP(true))
}

func (s *Service) membersHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	var members []EditorUser
	err := s.sharingView(r.Context(), userID, projectID, false, func(tx *sql.Tx) error {
		var restricted bool
		if err := tx.QueryRowContext(r.Context(), `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members
			WHERE project_id=$1 AND user_id=$2)`, projectID, userID).Scan(&restricted); err != nil {
			return err
		}
		if restricted {
			return ErrForbidden
		}
		var err error
		members, err = readMembers(r.Context(), tx, projectID)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		Members []EditorUser `json:"members"`
	}{Members: members})
}

type privilegeInput struct {
	Role string `json:"privilegeLevel"`
}

func (s *Service) setMemberRoleHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input privilegeInput
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	return noContent(w, s.setMemberRole(r.Context(), userID, r.PathValue("projectID"), r.PathValue("memberID"), input.Role))
}

func (s *Service) removeMemberHTTP(leave bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		member := r.PathValue("memberID")
		if leave {
			member = userID
		}
		return noContent(w, s.removeMember(r.Context(), userID, r.PathValue("projectID"), member, leave))
	}
}

func (s *Service) transferOwnershipHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		UserID string `json:"user_id"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	return noContent(w, s.transferOwnership(r.Context(), userID, r.PathValue("projectID"), input.UserID))
}

func (s *Service) invitesHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	var invites []ProjectInvite
	err := s.sharingView(r.Context(), userID, projectID, true, func(tx *sql.Tx) error {
		var err error
		invites, err = readInvites(r.Context(), tx, projectID)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		Invites []ProjectInvite `json:"invites"`
	}{Invites: invites})
}

func (s *Service) writeInviteHTTP(resend bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		var input struct {
			Email      string `json:"email"`
			Privileges string `json:"privileges"`
		}
		previous := r.PathValue("inviteID")
		if !resend {
			if err := readJSON(w, r, &input); err != nil {
				return err
			}
			var valid bool
			if input.Email, valid = normalizeInviteEmail(input.Email); !valid {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				return writeJSON(w, map[string]string{"errorReason": "invalid_email"})
			}
			if !collaborationRole(input.Privileges) {
				return ErrInvalid
			}
		}
		invite, err := s.writeInvite(r.Context(), userID, r.PathValue("projectID"), previous, input.Email, input.Privileges)
		if errors.Is(err, errInviteSelf) {
			return writeJSON(w, map[string]any{"invite": nil, "error": "cannot_invite_self"})
		}
		if err != nil {
			return err
		}
		if resend {
			w.WriteHeader(http.StatusCreated)
			return nil
		}
		return writeJSON(w, struct {
			Invite ProjectInvite `json:"invite"`
		}{Invite: invite})
	}
}

func (s *Service) revokeInviteHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	return noContent(w, s.revokeInvite(r.Context(), userID, r.PathValue("projectID"), r.PathValue("inviteID")))
}

type tokenInput struct {
	Token string `json:"token"`
}

func (s *Service) acceptInviteHTTP(reusable bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		token := r.PathValue("token")
		if reusable {
			var input tokenInput
			if err := readJSON(w, r, &input); err != nil {
				return err
			}
			token = input.Token
		}
		return noContent(w, s.acceptInvite(r.Context(), userID, r.PathValue("projectID"), token, reusable))
	}
}

func (s *Service) sharingLinkHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	var link sharingLink
	err := s.sharingView(r.Context(), userID, projectID, true, func(tx *sql.Tx) error {
		var err error
		link, err = s.loadSharingLink(r.Context(), tx, projectID)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, link)
}

func (s *Service) setSharingLinkHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		Privileges     json.RawMessage `json:"privileges"`
		SubscriptionID string          `json:"subscriptionId"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if input.SubscriptionID != "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusForbidden)
		return writeJSON(w, map[string]string{"errorReason": "subscription_not_eligible"})
	}
	var role string
	if string(input.Privileges) != "false" {
		if json.Unmarshal(input.Privileges, &role) != nil || !collaborationRole(role) {
			return ErrInvalid
		}
	}
	link, err := s.setSharingLink(r.Context(), userID, r.PathValue("projectID"), role)
	if err != nil {
		return err
	}
	return writeJSON(w, link)
}

func (s *Service) validateLinkHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input tokenInput
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	validation, err := s.validateSharingLink(r.Context(), userID, r.PathValue("projectID"), input.Token)
	if err != nil {
		return err
	}
	return writeJSON(w, validation)
}

func (s *Service) legacyTokensHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	tokens, err := s.legacyTokens(r.Context(), userID, r.PathValue("projectID"))
	if err != nil {
		return err
	}
	return writeJSON(w, tokens)
}

func (s *Service) setLegacySharingHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		PublicAccessLevel string `json:"publicAccessLevel"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	return noContent(w, s.setLegacySharing(r.Context(), userID, r.PathValue("projectID"), input.PublicAccessLevel))
}

type legacyGrantInput struct {
	Confirmed       bool   `json:"confirmedByUser"`
	TokenHashPrefix string `json:"tokenHashPrefix"`
}

func (s *Service) grantLegacyHTTP(readOnly bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		var input legacyGrantInput
		if err := readJSON(w, r, &input); err != nil {
			return err
		}
		result, err := s.grantLegacy(r.Context(), userID, r.PathValue("legacyToken"), readOnly, input.Confirmed)
		if err != nil {
			return err
		}
		return writeJSON(w, result)
	}
}

func (s *Service) requestAccessHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input privilegeInput
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	return noContent(w, s.requestAccess(r.Context(), userID, r.PathValue("projectID"), input.Role))
}

func (s *Service) accessRequestsHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	var requests []AccessRequest
	err := s.sharingView(r.Context(), userID, projectID, true, func(tx *sql.Tx) error {
		var err error
		requests, err = readAccessRequests(r.Context(), tx, projectID)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		Requests []AccessRequest `json:"editAccessRequests"`
	}{Requests: requests})
}

func (s *Service) resolveAccessRequestHTTP(grant bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		var input struct {
			Role   string `json:"privilegeLevel"`
			Notify bool   `json:"notify"`
		}
		if err := readOptionalJSON(w, r, &input); err != nil {
			return err
		}
		if grant && input.Role == "" || !grant && input.Role != "" {
			return ErrInvalid
		}
		return noContent(w, s.resolveAccessRequest(r.Context(), userID, r.PathValue("projectID"), r.PathValue("memberID"), input.Role, input.Notify))
	}
}

type contact struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Type      string `json:"type"`
}

func (s *Service) contactsHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	rows, err := s.db.QueryContext(r.Context(), `SELECT DISTINCT other.user_id
		FROM syntrofic_tex.project_members own
		JOIN syntrofic_tex.project_members other ON other.project_id=own.project_id AND other.user_id<>$1
		WHERE own.user_id=$1
		AND syntrofic_tex.project_membership_active(own.project_id,own.user_id)
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=own.project_id AND l.user_id IN (own.user_id,other.user_id))`, userID)
	if err != nil {
		return err
	}
	var otherIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		otherIDs = append(otherIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	profiles, err := iam.LookupProfiles(r.Context(), s.db, otherIDs)
	if err != nil {
		return err
	}
	contacts := make([]contact, 0, len(profiles))
	for _, p := range profiles {
		if p.Email == "" {
			continue
		}
		contacts = append(contacts, contact{ID: p.ID, Email: p.Email, FirstName: p.FirstName, LastName: p.LastName, Type: "user"})
	}
	sort.Slice(contacts, func(i, j int) bool {
		if contacts[i].Email != contacts[j].Email {
			return contacts[i].Email < contacts[j].Email
		}
		return contacts[i].ID < contacts[j].ID
	})
	if len(contacts) > 100 {
		contacts = contacts[:100]
	}
	return writeJSON(w, struct {
		Contacts []contact `json:"contacts"`
	}{Contacts: contacts})
}

func noContent(w http.ResponseWriter, err error) error {
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
	}
	return err
}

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

func (s *Service) legacyCipher() (*kernel.SecretBox, error) {
	return kernel.NewSecretBoxFromBytes(s.legacyDigest("seal", ""))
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

func (s *Service) insertLegacyTokens(ctx context.Context, tx *sql.Tx, seal *kernel.SecretBox, projectID string, tokens legacyTokens) (bool, error) {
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

func (s *Service) legacyProject(ctx context.Context, queryer postgres.DBTX, token string, readOnly bool) (string, error) {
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
		var removed int64
		if prof, ok, err := iam.LookupProfile(ctx, tx, userID); err != nil {
			return legacyGrant{}, err
		} else if ok && prof.EmailVerified && prof.Email != "" {
			result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_invites
				WHERE project_id=$1 AND email=lower($2)`, projectID, prof.Email)
			if err != nil {
				return legacyGrant{}, err
			}
			removed, err = result.RowsAffected()
			if err != nil {
				return legacyGrant{}, err
			}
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
