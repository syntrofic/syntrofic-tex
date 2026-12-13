package projects

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
)

type AdminProjectOwner struct {
	ID    string `json:"id"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
}

type AdminProjectRow struct {
	ID          string             `json:"id"`
	Name        string             `json:"name"`
	LastUpdated time.Time          `json:"lastUpdated"`
	DeletedAt   *time.Time         `json:"deletedAt,omitempty"`
	Status      string             `json:"status"`
	Owner       *AdminProjectOwner `json:"owner,omitempty"`
	CanOpen     bool               `json:"canOpen"`
}

type AdminProjectListQuery struct {
	Owner        string
	Search       string
	ProjectID    string
	Status       string
	Sort         string
	Order        string
	Page         int
	PageSize     int
	ActorID      string
	AllowOpenAny bool
}

type AdminProjectListPage struct {
	Total    int
	Page     int
	Counts   map[string]int
	Projects []AdminProjectRow
}

type AdminProjectEntry struct {
	Path      string     `json:"path"`
	Type      string     `json:"type"`
	ID        string     `json:"id,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

type AdminProjectMember struct {
	UserRef
	Privilege string `json:"privilegeLevel"`
	Source    string `json:"source"`
}

type AdminProjectInvite struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Privilege string `json:"privilegeLevel"`
}

type AdminProjectDetailRecord struct {
	ID           string
	Name         string
	LastUpdated  time.Time
	DeletedAt    *time.Time
	Status       string
	Compiler     string
	ImageName    string
	RootDocID    string
	LinkSharing  bool
	CanOpen      bool
	Owner        UserRef
	Deleter      *UserRef
	MainDocument string
	Size         int64
	Entries      []AdminProjectEntry
	LiveEntryIDs map[string]bool
	Members      []AdminProjectMember
	Invites      []AdminProjectInvite
}

const adminProjectStatusSQL = `CASE WHEN p.deleted_at IS NOT NULL THEN 'deleted'
	WHEN m.trashed THEN 'trashed' WHEN m.archived THEN 'archived' ELSE 'active' END`

const adminProjectInventorySQL = `WITH inventory AS (
    SELECT p.id, p.name, p.last_updated, p.deleted_at, p.owner_id,
           ` + adminProjectStatusSQL + ` AS status
      FROM syntrofic_tex.projects p
      LEFT JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = p.owner_id
     WHERE ($1 = '' OR p.owner_id = $1)
       AND ($2 = '' OR p.id = $3 OR strpos(lower(p.name), lower($2)) > 0
            OR ($1 = '' AND p.owner_id = ANY($4::text[])))
)`

func adminProjectListOrderSQL(sortField, order string) string {
	field := "last_updated"
	switch sortField {
	case "name":
		field = "lower(name)"
	case "deletedAt":
		field = "deleted_at"
	}
	dir := "desc"
	if order == "asc" {
		dir = "asc"
	}
	return field + " " + dir + " NULLS LAST, id"
}

// AdminListProjectsTx returns a paginated project listing for site administration.
func AdminListProjectsTx(ctx context.Context, tx *sql.Tx, q AdminProjectListQuery) (AdminProjectListPage, error) {
	result := AdminProjectListPage{
		Projects: []AdminProjectRow{},
		Counts:   map[string]int{"all": 0, "active": 0, "archived": 0, "trashed": 0, "deleted": 0},
	}
	matchingOwners := []string{}
	if q.Owner == "" && q.Search != "" {
		var err error
		matchingOwners, err = iam.SearchUserIDs(ctx, tx, q.Search)
		if err != nil {
			return result, err
		}
	}
	args := []any{q.Owner, q.Search, q.ProjectID, matchingOwners}
	rows, err := tx.QueryContext(ctx, adminProjectInventorySQL+`SELECT status, count(*) FROM inventory GROUP BY status`, args...)
	if err != nil {
		return result, err
	}
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			_ = rows.Close()
			return result, err
		}
		result.Counts[status] = count
		if status != "deleted" {
			result.Counts["all"] += count
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return result, err
	}
	_ = rows.Close()

	result.Total = result.Counts[q.Status]
	pageSize := max(1, q.PageSize)
	result.Page = min(max(1, q.Page), max(1, (result.Total+pageSize-1)/pageSize))
	offset := (result.Page - 1) * pageSize

	listRows, err := tx.QueryContext(ctx, adminProjectInventorySQL+`
		SELECT id, name, last_updated, deleted_at, status, owner_id,
		       ($9 AND deleted_at IS NULL) OR syntrofic_tex.project_membership_active(id, $8)
		  FROM inventory
		 WHERE ($5 = 'all' AND status <> 'deleted') OR status = $5
		 ORDER BY `+adminProjectListOrderSQL(q.Sort, q.Order)+` LIMIT $6 OFFSET $7`,
		append(args, q.Status, pageSize, offset, q.ActorID, q.AllowOpenAny)...)
	if err != nil {
		return result, err
	}
	ownerSet := map[string]struct{}{}
	ownerIDs := make([]string, 0)
	for listRows.Next() {
		var row AdminProjectRow
		var ownerID string
		if err := listRows.Scan(&row.ID, &row.Name, &row.LastUpdated, &row.DeletedAt, &row.Status, &ownerID, &row.CanOpen); err != nil {
			_ = listRows.Close()
			return result, err
		}
		ownerIDs = append(ownerIDs, ownerID)
		ownerSet[ownerID] = struct{}{}
		result.Projects = append(result.Projects, row)
	}
	if err := listRows.Err(); err != nil {
		_ = listRows.Close()
		return result, err
	}
	_ = listRows.Close()

	if q.Owner == "" && len(ownerSet) > 0 {
		uniqueIDs := make([]string, 0, len(ownerSet))
		for id := range ownerSet {
			uniqueIDs = append(uniqueIDs, id)
		}
		profiles, err := iam.LookupProfiles(ctx, tx, uniqueIDs)
		if err != nil {
			return result, err
		}
		for i := range result.Projects {
			oid := ownerIDs[i]
			p := profiles[oid]
			result.Projects[i].Owner = &AdminProjectOwner{
				ID:    oid,
				Email: p.Email,
				Name:  p.FullName(),
			}
		}
	}
	return result, nil
}

// AdminGetProjectDetailsTx loads project metadata, file tree, members, and invites for site administration.
func AdminGetProjectDetailsTx(ctx context.Context, tx *sql.Tx, projectID, actorID string, allowOpenAny bool) (AdminProjectDetailRecord, error) {
	result := AdminProjectDetailRecord{
		ID:           projectID,
		Entries:      []AdminProjectEntry{},
		LiveEntryIDs: map[string]bool{},
		Members:      []AdminProjectMember{},
		Invites:      []AdminProjectInvite{},
	}
	var deleterID string
	err := tx.QueryRowContext(ctx, `
		SELECT p.name, p.last_updated, p.deleted_at, `+adminProjectStatusSQL+`,
		       p.compiler, p.image_name, coalesce(p.root_doc_id, ''), p.owner_id,
		       coalesce(l.enabled, false) OR sl.role IS NOT NULL,
		       ($3 AND p.deleted_at IS NULL) OR syntrofic_tex.project_membership_active(p.id, $2),
		       coalesce(p.deleted_by, '')
		  FROM syntrofic_tex.projects p
		  LEFT JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = p.owner_id
		  LEFT JOIN syntrofic_tex.project_legacy_links l ON l.project_id = p.id
		  LEFT JOIN syntrofic_tex.project_sharing_links sl ON sl.project_id = p.id
		 WHERE p.id = $1`, projectID, actorID, allowOpenAny).
		Scan(&result.Name, &result.LastUpdated, &result.DeletedAt, &result.Status, &result.Compiler,
			&result.ImageName, &result.RootDocID, &result.Owner.ID, &result.LinkSharing, &result.CanOpen, &deleterID)
	if err != nil {
		return result, err
	}

	userIDSet := map[string]struct{}{result.Owner.ID: {}}
	if deleterID != "" {
		userIDSet[deleterID] = struct{}{}
	}

	if err := readAdminProjectEntriesTx(ctx, tx, projectID, &result); err != nil {
		return result, err
	}

	if result.DeletedAt == nil {
		rows, err := tx.QueryContext(ctx, `
			SELECT m.user_id, m.role,
			       CASE WHEN m.role = 'owner' THEN 'owner'
			            WHEN l.user_id IS NOT NULL OR g.user_id IS NOT NULL THEN 'token'
			            ELSE 'invite' END
			  FROM syntrofic_tex.project_members m
			  LEFT JOIN syntrofic_tex.project_legacy_members l ON (l.project_id, l.user_id) = (m.project_id, m.user_id)
			  LEFT JOIN syntrofic_tex.project_guest_grants g ON (g.project_id, g.user_id) = (m.project_id, m.user_id)
			 WHERE m.project_id = $1 AND (g.user_id IS NULL OR g.expires_at > CURRENT_TIMESTAMP)`, projectID)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var member AdminProjectMember
			if err := rows.Scan(&member.ID, &member.Privilege, &member.Source); err != nil {
				_ = rows.Close()
				return result, err
			}
			userIDSet[member.ID] = struct{}{}
			result.Members = append(result.Members, member)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return result, err
		}
		_ = rows.Close()

		inviteRows, err := tx.QueryContext(ctx, `
			SELECT id, email, role FROM syntrofic_tex.project_invites
			 WHERE project_id = $1 AND expires_at > CURRENT_TIMESTAMP ORDER BY email, id`, projectID)
		if err != nil {
			return result, err
		}
		for inviteRows.Next() {
			var invite AdminProjectInvite
			if err := inviteRows.Scan(&invite.ID, &invite.Email, &invite.Privilege); err != nil {
				_ = inviteRows.Close()
				return result, err
			}
			result.Invites = append(result.Invites, invite)
		}
		if err := inviteRows.Err(); err != nil {
			_ = inviteRows.Close()
			return result, err
		}
		_ = inviteRows.Close()
	}

	ids := make([]string, 0, len(userIDSet))
	for id := range userIDSet {
		ids = append(ids, id)
	}
	profiles, err := iam.LookupProfiles(ctx, tx, ids)
	if err != nil {
		return result, err
	}
	if p, ok := profiles[result.Owner.ID]; ok {
		result.Owner = UserRef{ID: p.ID, Email: p.Email, FirstName: p.FirstName, LastName: p.LastName}
	}
	if deleterID != "" {
		if p, ok := profiles[deleterID]; ok {
			result.Deleter = &UserRef{ID: p.ID, Email: p.Email, FirstName: p.FirstName, LastName: p.LastName}
		}
	}
	for i := range result.Members {
		if p, ok := profiles[result.Members[i].ID]; ok {
			result.Members[i].UserRef = UserRef{ID: p.ID, Email: p.Email, FirstName: p.FirstName, LastName: p.LastName}
		}
	}
	sort.Slice(result.Members, func(i, j int) bool {
		io := result.Members[i].Privilege == "owner"
		jo := result.Members[j].Privilege == "owner"
		if io != jo {
			return io
		}
		if result.Members[i].Email != result.Members[j].Email {
			return result.Members[i].Email < result.Members[j].Email
		}
		return result.Members[i].ID < result.Members[j].ID
	})
	return result, nil
}

func readAdminProjectEntriesTx(ctx context.Context, tx *sql.Tx, projectID string, result *AdminProjectDetailRecord) error {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE tree AS (
			SELECT e.id, e.kind, e.created_at, ''::text AS path, 0 AS depth
			  FROM syntrofic_tex.project_entries e WHERE e.project_id = $1 AND parent_id IS NULL
			UNION ALL
			SELECT e.id, e.kind, e.created_at, t.path || '/' || e.name, t.depth + 1
			  FROM syntrofic_tex.project_entries e JOIN tree t ON t.id = e.parent_id WHERE e.project_id = $1
		)
		SELECT t.id, t.kind, t.path, t.created_at, coalesce(octet_length(e.body), a.byte_size, octet_length(a.content), 0)
		  FROM tree t
		  JOIN syntrofic_tex.project_entries e ON e.project_id = $1 AND e.id = t.id
		  LEFT JOIN syntrofic_tex.project_attachments a ON a.project_id = $1 AND a.entry_id = t.id
		 WHERE t.depth > 0 ORDER BY t.path`, projectID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry AdminProjectEntry
		var size int64
		var created time.Time
		if err := rows.Scan(&entry.ID, &entry.Type, &entry.Path, &created, &size); err != nil {
			return err
		}
		result.LiveEntryIDs[entry.ID] = true
		if entry.ID == result.RootDocID {
			result.MainDocument = entry.Path
		}
		if entry.Type != "doc" {
			entry.ID = ""
		}
		if entry.Type == "file" {
			entry.CreatedAt = &created
		}
		result.Size += size
		result.Entries = append(result.Entries, entry)
	}
	return rows.Err()
}
