package projects

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
)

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
	handle("GET /project/{projectID}/tokens", s.legacyTokensHTTP)
	handle("POST /project/{projectID}/settings/admin", s.setLegacySharingHTTP)
	handle("POST /read/{legacyToken}/grant", s.grantLegacyHTTP(true))
	handle("POST /{legacyToken}/grant", s.grantLegacyHTTP(false))
	handle("POST /project/{projectID}/share/validate", s.validateLinkHTTP)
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

func (s *Service) grantLegacyHTTP(readOnly bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		var input struct {
			Confirmed       bool   `json:"confirmedByUser"`
			TokenHashPrefix string `json:"tokenHashPrefix"`
		}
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
		if r.ContentLength != 0 {
			if err := readJSON(w, r, &input); err != nil {
				return err
			}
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
	rows, err := s.db.QueryContext(r.Context(), `SELECT DISTINCT u.id,u.email,u.first_name,u.last_name
		FROM syntrofic_tex.project_members own
		JOIN syntrofic_tex.project_members other ON other.project_id=own.project_id AND other.user_id<>$1
		JOIN syntrofic_tex.users u ON u.id=other.user_id
		WHERE own.user_id=$1 AND u.email<>''
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=own.project_id AND l.user_id IN (own.user_id,other.user_id))
		ORDER BY u.email,u.id LIMIT 100`, userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	contacts := []contact{}
	for rows.Next() {
		person := contact{Type: "user"}
		if err := rows.Scan(&person.ID, &person.Email, &person.FirstName, &person.LastName); err != nil {
			return err
		}
		contacts = append(contacts, person)
	}
	if err := rows.Err(); err != nil {
		return err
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
