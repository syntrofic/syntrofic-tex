package projects

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

type RequestView struct {
	PrivilegeLevel string `json:"privilegeLevel"`
	RequestedAt    string `json:"requestedAt"`
}

type AccessRequest struct {
	EditorUser
	RequestView
	CurrentPrivilegeLevel string `json:"currentPrivilegeLevel"`
}

func (s *Service) sharingView(ctx context.Context, userID, projectID string, owner bool, load func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	project, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return err
	}
	if owner && project.role != "owner" {
		return ErrForbidden
	}
	if err := load(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func readAccessRequests(ctx context.Context, tx *sql.Tx, projectID string) ([]AccessRequest, error) {
	rows, err := tx.QueryContext(ctx, `SELECT u.id,u.email,u.first_name,u.last_name,r.role,r.requested_at,m.role
		FROM syntrofic_tex.project_access_requests r
		JOIN syntrofic_tex.project_members m ON m.project_id=r.project_id AND m.user_id=r.user_id
		JOIN syntrofic_tex.users u ON u.id=r.user_id
		WHERE r.project_id=$1 ORDER BY r.requested_at,u.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	requests := []AccessRequest{}
	for rows.Next() {
		var request AccessRequest
		var at time.Time
		if err := rows.Scan(&request.ID, &request.Email, &request.FirstName, &request.LastName,
			&request.PrivilegeLevel, &at, &request.CurrentPrivilegeLevel); err != nil {
			return nil, err
		}
		request.RequestedAt = upstreamTimestamp(at)
		requests = append(requests, request)
	}
	return requests, rows.Err()
}

func readMyRequest(ctx context.Context, tx *sql.Tx, projectID, userID string) (*RequestView, error) {
	var request RequestView
	var at time.Time
	err := tx.QueryRowContext(ctx, `SELECT role,requested_at FROM syntrofic_tex.project_access_requests
		WHERE project_id=$1 AND user_id=$2`, projectID, userID).Scan(&request.PrivilegeLevel, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	request.RequestedAt = upstreamTimestamp(at)
	return &request, err
}

func (s *Service) requestAccess(ctx context.Context, userID, projectID, role string) error {
	if role != "review" && role != "readAndWrite" {
		return ErrInvalid
	}
	var notification projectMail
	err := s.modify(ctx, userID, projectID, func(current string) bool {
		return collaborationRole(current) && roleRank(current) < roleRank(role)
	}, func(tx *sql.Tx) error {
		if err := consumeSharingLimit(ctx, tx, "access-request", projectID, userID, 10, 10); err != nil {
			return err
		}
		var existing bool
		if s.sharing.mail != nil {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM syntrofic_tex.project_access_requests
				WHERE project_id=$1 AND user_id=$2)`, projectID, userID).Scan(&existing); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_access_requests (project_id,user_id,role)
			VALUES ($1,$2,$3) ON CONFLICT (project_id,user_id) DO UPDATE SET role=EXCLUDED.role,requested_at=CURRENT_TIMESTAMP
			WHERE syntrofic_tex.project_access_requests.role<>EXCLUDED.role`, projectID, userID, role)
		if err != nil || s.sharing.mail == nil || existing {
			return err
		}
		notification, err = ownerRequestMail(ctx, tx, projectID, userID, role)
		return err
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{AccessRequests: true})
		s.deliverAccessMail(ctx, notification)
	}
	return err
}

func (s *Service) resolveAccessRequest(ctx context.Context, owner, projectID, requester, role string, notify bool) error {
	if !kernel.ValidObjectID(requester) || role != "" && role != "readAndWrite" && role != "review" {
		return ErrInvalid
	}
	var notification projectMail
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		var requestedRole string
		err := tx.QueryRowContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2
			RETURNING role`, projectID, requester).Scan(&requestedRole)
		if role == "" && errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return notFound(err)
		}
		if role != "" {
			if err := s.checkCollaboratorLimit(ctx, tx, projectID, requester, "", role, true); err != nil {
				return err
			}
			if err := changeMemberRole(ctx, tx, projectID, requester, role, true); err != nil {
				return err
			}
		}
		if notify && s.sharing.mail != nil {
			notification, err = accessOutcomeMail(ctx, tx, projectID, requester, role)
			return err
		}
		return nil
	})
	if err == nil {
		change := MembershipChange{Members: role != "", AccessRequests: true}
		if role != "" {
			change.ReconnectUsers = []string{requester}
		}
		s.publishMembership(projectID, change)
		s.deliverAccessMail(ctx, notification)
	}
	return err
}

func ownerRequestMail(ctx context.Context, tx *sql.Tx, projectID, requester, role string) (projectMail, error) {
	var message projectMail
	var projectName, requesterName, requesterEmail string
	err := tx.QueryRowContext(ctx, `SELECT p.name,o.email,coalesce(nullif(r.display_name,''),
		nullif(concat_ws(' ',nullif(r.first_name,''),nullif(r.last_name,'')),''),r.email),r.email
		FROM syntrofic_tex.projects p JOIN syntrofic_tex.users o ON o.id=p.owner_id
		JOIN syntrofic_tex.users r ON r.id=$2 WHERE p.id=$1`, projectID, requester).
		Scan(&projectName, &message.to, &requesterName, &requesterEmail)
	if err != nil {
		return projectMail{}, err
	}
	if requesterName == "" {
		requesterName = "A collaborator"
	}
	if requesterEmail != "" && !strings.EqualFold(requesterName, requesterEmail) {
		requesterName += " (" + requesterEmail + ")"
	}
	message.subject = "Syntrofic TeX project access request"
	message.text = oneLine(requesterName) + " requested " + accessRoleName(role) + " access to " + oneLine(projectName) + ". Open the project sharing settings to respond."
	message.path = "/project/" + projectID + "?share=1"
	return message, nil
}

func accessOutcomeMail(ctx context.Context, tx *sql.Tx, projectID, requester, role string) (projectMail, error) {
	var message projectMail
	var projectName string
	err := tx.QueryRowContext(ctx, `SELECT p.name,r.email FROM syntrofic_tex.projects p
		JOIN syntrofic_tex.users r ON r.id=$2 WHERE p.id=$1`, projectID, requester).Scan(&projectName, &message.to)
	if err != nil {
		return projectMail{}, err
	}
	if role == "" {
		message.subject = "Syntrofic TeX project access request declined"
		message.text = "Your request for additional access to " + oneLine(projectName) + " was declined. You still have your current project access."
	} else {
		message.subject = "Syntrofic TeX project access request granted"
		message.text = "Your access request to " + oneLine(projectName) + " was granted. You now have " + accessRoleName(role) + " access."
		message.path = "/project/" + projectID
	}
	return message, nil
}

func accessRoleName(role string) string {
	if role == "review" {
		return "reviewer"
	}
	return "editor"
}

func (s *Service) deliverAccessMail(ctx context.Context, message projectMail) {
	if message.to != "" {
		if err := s.sharing.mail(ctx, message); err != nil {
			slog.Warn("project access email delivery failed")
		}
	}
}

func requireAffected(result sql.Result) error {
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrNotFound
	}
	return err
}

func changeMemberRole(ctx context.Context, tx *sql.Tx, projectID, member, role string, upgradeOnly bool) error {
	var current string
	err := tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants WHERE project_id=$1 AND user_id=$2)`, projectID, member).Scan(&current)
	if err != nil {
		return notFound(err)
	}
	if current == "owner" || upgradeOnly && roleRank(current) >= roleRank(role) {
		return ErrForbidden
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET role=$3 WHERE project_id=$1 AND user_id=$2`, projectID, member, role); err != nil {
		return err
	}
	if _, err := makeLegacyMemberDirect(ctx, tx, projectID, member); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2
		AND (role=$3 OR $3='readAndWrite')`, projectID, member, role)
	return err
}

func (s *Service) setMemberRole(ctx context.Context, owner, projectID, member, role string) error {
	if !kernel.ValidObjectID(member) || !collaborationRole(role) {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		if err := s.checkCollaboratorLimit(ctx, tx, projectID, member, "", role, true); err != nil {
			return err
		}
		return changeMemberRole(ctx, tx, projectID, member, role, false)
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Members: true, AccessRequests: true, ReconnectUsers: []string{member}})
	}
	return err
}

func (s *Service) removeMember(ctx context.Context, userID, projectID, member string, leave bool) error {
	if !kernel.ValidObjectID(member) {
		return ErrNotFound
	}
	permitted := ownerRole
	if leave {
		permitted = collaborationRole
	}
	err := s.modify(ctx, userID, projectID, permitted, func(tx *sql.Tx) error {
		if !leave && userID == member {
			return ErrForbidden
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_members
			WHERE project_id=$1 AND user_id=$2 AND role<>'owner'`, projectID, member)
		if err != nil {
			return err
		}
		return requireAffected(result)
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Members: true, AccessRequests: true, RevokedUser: member})
	}
	return err
}

func (s *Service) transferOwnership(ctx context.Context, owner, projectID, member string) error {
	if !kernel.ValidObjectID(member) || owner == member {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		var collaborator string
		err := tx.QueryRowContext(ctx, `SELECT m.user_id FROM syntrofic_tex.project_members m
			JOIN syntrofic_tex.users u ON u.id = m.user_id
			WHERE m.project_id=$1 AND m.user_id=$2 AND m.role<>'owner' AND NOT u.suspended
			AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members WHERE project_id=$1 AND user_id=$2)
			AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants WHERE project_id=$1 AND user_id=$2)
			FOR UPDATE OF m`, projectID, member).Scan(&collaborator)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET role='readAndWrite'
			WHERE project_id=$1 AND user_id=$2`, projectID, owner); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET role='owner',archived=false,trashed=false
			WHERE project_id=$1 AND user_id=$2`, projectID, member); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2`, projectID, member); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET owner_id=$2 WHERE id=$1`, projectID, member)
		return err
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Members: true, Invites: true, AccessRequests: true, ReconnectUsers: []string{owner, member}})
	}
	return err
}

// ProjectLock specifies how AuthorizeProjectTx locks the parent project row.
type ProjectLock int

const (
	ProjectNoLock ProjectLock = iota
	ProjectShareLock
	ProjectWriteLock
)

// AccessOptions configures AuthorizeProjectTx row locking and membership rules.
type AccessOptions struct {
	LockProject        ProjectLock
	LockMember         bool
	ForbidLegacyMember bool
	NonMemberErr       error
	LegacyMemberErr    error
	Allowed            func(role string) bool
}

// AuthorizeProjectTx locks (if requested) and verifies an active non-suspended
// project membership inside an existing PostgreSQL transaction.
func AuthorizeProjectTx(ctx context.Context, tx *sql.Tx, projectID, userID string, opts AccessOptions) (string, error) {
	if !kernel.ValidObjectID(projectID) {
		return "", ErrNotFound
	}
	if invalidOwner(userID) != nil {
		return "", ErrForbidden
	}
	if opts.LockProject != ProjectNoLock {
		lockClause := " FOR SHARE"
		if opts.LockProject == ProjectWriteLock {
			lockClause = " FOR UPDATE"
		}
		var lockedID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id = $1 AND deleted_at IS NULL`+lockClause, projectID).Scan(&lockedID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		if err != nil {
			return "", err
		}
	}
	query := `
		SELECT m.role, EXISTS (
			SELECT 1 FROM syntrofic_tex.project_legacy_members l
			 WHERE l.project_id = m.project_id AND l.user_id = m.user_id
		)
		  FROM syntrofic_tex.project_members m
		 WHERE m.project_id = $1 AND m.user_id = $2
		   AND syntrofic_tex.project_membership_active(m.project_id, m.user_id)`
	if opts.LockMember {
		query += ` FOR SHARE`
	}
	var role string
	var restricted bool
	err := tx.QueryRowContext(ctx, query, projectID, userID).Scan(&role, &restricted)
	if errors.Is(err, sql.ErrNoRows) {
		if opts.NonMemberErr != nil {
			return "", opts.NonMemberErr
		}
		return "", ErrForbidden
	}
	if err != nil {
		return "", err
	}
	if opts.ForbidLegacyMember && restricted {
		if opts.LegacyMemberErr != nil {
			return "", opts.LegacyMemberErr
		}
		return "", ErrForbidden
	}
	if opts.Allowed != nil && !opts.Allowed(role) {
		return "", ErrForbidden
	}
	return role, nil
}
