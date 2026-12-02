package projects

import (
	"context"
	"database/sql"
	"errors"
	"time"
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
	err := s.modify(ctx, userID, projectID, func(current string) bool {
		return collaborationRole(current) && roleRank(current) < roleRank(role)
	}, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_access_requests (project_id,user_id,role)
			VALUES ($1,$2,$3) ON CONFLICT (project_id,user_id) DO UPDATE SET role=EXCLUDED.role,requested_at=CURRENT_TIMESTAMP
			WHERE syntrofic_tex.project_access_requests.role<>EXCLUDED.role`, projectID, userID, role)
		return err
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{AccessRequests: true})
	}
	return err
}

func (s *Service) resolveAccessRequest(ctx context.Context, owner, projectID, requester, role string) error {
	if !objectID.MatchString(requester) || role != "" && role != "readAndWrite" && role != "review" {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2`, projectID, requester)
		if err != nil || role == "" {
			return err
		}
		if err := requireAffected(result); err != nil {
			return err
		}
		return changeMemberRole(ctx, tx, projectID, requester, role, true)
	})
	if err == nil {
		change := MembershipChange{Members: role != "", AccessRequests: true}
		if role != "" {
			change.ReconnectUsers = []string{requester}
		}
		s.publishMembership(projectID, change)
	}
	return err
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
	err := tx.QueryRowContext(ctx, `SELECT role FROM syntrofic_tex.project_members WHERE project_id=$1 AND user_id=$2`, projectID, member).Scan(&current)
	if err != nil {
		return notFound(err)
	}
	if current == "owner" || upgradeOnly && roleRank(current) >= roleRank(role) {
		return ErrForbidden
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_members SET role=$3 WHERE project_id=$1 AND user_id=$2`, projectID, member, role); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_access_requests WHERE project_id=$1 AND user_id=$2
		AND (role=$3 OR $3='readAndWrite')`, projectID, member, role)
	return err
}

func (s *Service) setMemberRole(ctx context.Context, owner, projectID, member, role string) error {
	if !objectID.MatchString(member) || !collaborationRole(role) {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		return changeMemberRole(ctx, tx, projectID, member, role, false)
	})
	if err == nil {
		s.publishMembership(projectID, MembershipChange{Members: true, AccessRequests: true, ReconnectUsers: []string{member}})
	}
	return err
}

func (s *Service) removeMember(ctx context.Context, userID, projectID, member string, leave bool) error {
	if !objectID.MatchString(member) {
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
	if !objectID.MatchString(member) || owner == member {
		return ErrInvalid
	}
	err := s.modify(ctx, owner, projectID, ownerRole, func(tx *sql.Tx) error {
		var collaborator string
		err := tx.QueryRowContext(ctx, `SELECT user_id FROM syntrofic_tex.project_members
			WHERE project_id=$1 AND user_id=$2 AND role<>'owner' FOR UPDATE`, projectID, member).Scan(&collaborator)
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
