package projects

import (
	"context"
	"database/sql"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"slices"
	"strings"
	"time"
)

type dashboardFilter struct {
	OwnedByUser    bool    `json:"ownedByUser"`
	SharedWithUser bool    `json:"sharedWithUser"`
	Archived       bool    `json:"archived"`
	Trashed        bool    `json:"trashed"`
	Tag            *string `json:"tag"`
	Search         string  `json:"search"`
}

type dashboardQuery struct {
	Filters dashboardFilter `json:"filters"`
	Sort    struct {
		By    string `json:"by"`
		Order string `json:"order"`
	} `json:"sort"`
	Page struct {
		Size   *int   `json:"size"`
		LastID string `json:"lastId"`
	} `json:"page"`
}

func (s *Service) dashboard(ctx context.Context, userID string, q dashboardQuery) ([]DashboardProject, error) {
	if err := invalidOwner(userID); err != nil {
		return nil, err
	}
	switch q.Sort.By {
	case "", "lastUpdated", "title", "owner":
	default:
		return nil, ErrInvalid
	}
	if q.Sort.Order != "" && q.Sort.Order != "asc" && q.Sort.Order != "desc" {
		return nil, ErrInvalid
	}
	if q.Page.Size != nil && *q.Page.Size < 1 || q.Page.LastID != "" && !objectid.Valid(q.Page.LastID) {
		return nil, ErrInvalid
	}

	filterTag := ""
	if q.Filters.Tag != nil {
		filterTag = *q.Filters.Tag
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.name, p.last_updated, m.role, m.archived, m.trashed,
		       o.id, o.email, o.first_name, o.last_name,
		       u.id, coalesce(u.email, ''), coalesce(u.first_name, ''), coalesce(u.last_name, ''),
		       l.user_id IS NOT NULL
		  FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.projects p ON p.id = m.project_id
		  JOIN syntrofic_tex.users o ON o.id = p.owner_id
		  LEFT JOIN syntrofic_tex.users u ON u.id = p.last_updated_by
		  LEFT JOIN syntrofic_tex.project_legacy_members l ON l.project_id=p.id AND l.user_id=m.user_id
		 WHERE m.user_id = $1 AND p.deleted_at IS NULL
		   AND ($2='' OR EXISTS (
		       SELECT 1 FROM syntrofic_tex.project_tag_members tm
		       JOIN syntrofic_tex.project_tags t ON t.id=tm.tag_id AND t.user_id=tm.user_id
		       WHERE tm.user_id=$1 AND tm.project_id=p.id AND t.name=$2
		   ))
		 ORDER BY p.id`, userID, filterTag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	projects := []DashboardProject{}
	search := strings.ToLower(q.Filters.Search)
	for rows.Next() {
		var p DashboardProject
		var updatedBy UserRef
		var updateID sql.NullString
		var updated time.Time
		var legacyMember bool
		if err := rows.Scan(
			&p.ID, &p.Name, &updated, &p.AccessLevel, &p.Archived, &p.Trashed,
			&p.Owner.ID, &p.Owner.Email, &p.Owner.FirstName, &p.Owner.LastName,
			&updateID, &updatedBy.Email, &updatedBy.FirstName, &updatedBy.LastName,
			&legacyMember,
		); err != nil {
			return nil, err
		}
		if updateID.Valid {
			updatedBy.ID = updateID.String
			p.LastUpdatedBy = &updatedBy
		}
		p.LastUpdated = upstreamTimestamp(updated)
		p.Trashed = p.Trashed && !p.Archived
		p.Source = "invite"
		switch p.AccessLevel {
		case "owner":
			p.Source = "owner"
		case "readAndWrite":
			p.AccessLevel = "readWrite"
		}
		if legacyMember {
			p.Source = "token"
			p.Owner = UserRef{}
			p.LastUpdatedBy = nil
		}
		if q.Filters.OwnedByUser && p.AccessLevel != "owner" || q.Filters.SharedWithUser && p.AccessLevel == "owner" ||
			q.Filters.Archived && !p.Archived || q.Filters.Trashed && !p.Trashed ||
			search != "" && !strings.Contains(strings.ToLower(p.Name), search) {
			continue
		}
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(projects, func(a, b DashboardProject) int {
		var order int
		switch q.Sort.By {
		case "title":
			order = strings.Compare(a.Name, b.Name)
		case "owner":
			order = strings.Compare(a.Owner.FirstName+" "+a.Owner.LastName, b.Owner.FirstName+" "+b.Owner.LastName)
		default:
			order = strings.Compare(a.LastUpdated, b.LastUpdated)
		}
		if q.Sort.Order != "asc" {
			return -order
		}
		return order
	})
	// Ayakaleaf returns the entire sorted result, including when a page is supplied.
	return projects, nil
}
