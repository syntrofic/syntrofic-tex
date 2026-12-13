package admin

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type ProjectQuery struct {
	Paging
	Status string `json:"status"`
	Sort   string `json:"sort"`
	Order  string `json:"order"`
}

type ProjectOwner struct {
	ID    string `json:"id"`
	Email string `json:"email,omitempty"`
	Name  string `json:"name,omitempty"`
}

type ProjectRow struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	LastUpdated time.Time     `json:"lastUpdated"`
	DeletedAt   *time.Time    `json:"deletedAt,omitempty"`
	Status      string        `json:"status"`
	Owner       *ProjectOwner `json:"owner,omitempty"`
	CanOpen     bool          `json:"canOpen"`
}

type ProjectsResult struct {
	Query    ProjectQuery   `json:"query"`
	Total    int            `json:"total"`
	Page     int            `json:"page"`
	Counts   map[string]int `json:"counts"`
	Projects []ProjectRow   `json:"projects"`
}

type ImageName struct {
	ImageName string `json:"imageName"`
	ImageDesc string `json:"imageDesc"`
}

type ProjectEntry struct {
	Path      string     `json:"path"`
	Type      string     `json:"type"`
	ID        string     `json:"id,omitempty"`
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

type ProjectDetails struct {
	ProjectRow
	CreatedAt      time.Time      `json:"createdAt"`
	LinkSharing    bool           `json:"linkSharing"`
	Compiler       string         `json:"compiler"`
	ImageName      string         `json:"imageName,omitempty"`
	TexLiveVersion string         `json:"texLiveVersion,omitempty"`
	MainDocument   string         `json:"mainDocument,omitempty"`
	RootDocID      string         `json:"rootDocId,omitempty"`
	HistoryID      string         `json:"historyId,omitempty"`
	Size           int64          `json:"size"`
	Entries        []ProjectEntry `json:"entries"`
}

type ProjectMember struct {
	projects.UserRef
	Privilege string `json:"privilegeLevel"`
	Source    string `json:"source"`
}

type ProjectInvite struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	Privilege string `json:"privilegeLevel"`
}

type DeletedDoc struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deletedAt"`
}

type ProjectDetailsPage struct {
	Project                ProjectDetails    `json:"project"`
	Owner                  projects.UserRef  `json:"owner"`
	OwnerID                string            `json:"ownerId"`
	Members                []ProjectMember   `json:"members"`
	Invites                []ProjectInvite   `json:"invites"`
	DeletedDocs            []DeletedDoc      `json:"deletedDocs"`
	ImageNames             []ImageName       `json:"imageNames"`
	Deleter                *projects.UserRef `json:"deleter,omitempty"`
	SessionUserID          string            `json:"sessionUserId"`
	LinkSharingEnabled     bool              `json:"linkSharingEnabled"`
	ProjectAdminRestricted bool              `json:"projectAdminRestricted"`
	CanRestoreDocuments    bool              `json:"canRestoreDocuments"`
	CanPurgeProjects       bool              `json:"canPurgeProjects"`
}

const projectStatusSQL = `CASE WHEN p.deleted_at IS NOT NULL THEN 'deleted'
	WHEN m.trashed THEN 'trashed' WHEN m.archived THEN 'archived' ELSE 'active' END`

var projectPath = regexp.MustCompile(`^/(?:admin/)?project/([0-9a-f]{24})/?$`)
var texLiveYear = regexp.MustCompile(`(?:^|[/:-])((?:19|20)[0-9]{2})(?:[-._]|$)`)

func projectIDFromSearch(search string) string {
	if kernel.ValidObjectID(strings.ToLower(search)) {
		return strings.ToLower(search)
	}
	address, err := url.Parse(search)
	if err == nil {
		match := projectPath.FindStringSubmatch(address.Path)
		if len(match) > 1 {
			return match[1]
		}
	}
	return ""
}

func readProjectsQuery(query url.Values) ProjectQuery {
	result := ProjectQuery{
		Paging: readPaging(query),
		Status: cleanChoice(query.Get("status"), "all", "active", "archived", "trashed", "deleted"),
		Sort:   cleanChoice(query.Get("sort"), "lastUpdated", "name", "deletedAt"),
	}
	if result.Sort == "deletedAt" && result.Status != "deleted" {
		result.Sort = "lastUpdated"
	}
	defaultOrder := "desc"
	if result.Sort == "name" {
		defaultOrder = "asc"
	}
	result.Order = readOrder(query.Get("order"), defaultOrder)
	return result
}

func projectListOrder(query ProjectQuery) string {
	field := "last_updated"
	switch query.Sort {
	case "name":
		field = "lower(name)"
	case "deletedAt":
		field = "deleted_at"
	}
	return field + " " + query.Order + " NULLS LAST, id"
}

func (s *Service) ProjectsPage(ctx context.Context) (UsersOptions, error) {
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return UsersOptions{}, err
	}
	return s.usersOptions(actor.ID), nil
}

const projectInventory = `WITH inventory AS (
    SELECT p.id,p.name,p.last_updated,p.deleted_at,p.owner_id,u.email,
           coalesce(nullif(concat_ws(' ',nullif(u.first_name,''),nullif(u.last_name,'')),''),u.display_name) AS owner_name,
           ` + projectStatusSQL + ` AS status
      FROM syntrofic_tex.projects p
      JOIN syntrofic_tex.users u ON u.id=p.owner_id
      LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=p.owner_id
     WHERE ($1='' OR p.owner_id=$1)
       AND ($2='' OR p.id=$3 OR strpos(lower(p.name),lower($2))>0
	        OR ($1='' AND (strpos(lower(u.email),lower($2))>0 OR strpos(lower(u.display_name),lower($2))>0
		    OR strpos(lower(concat_ws(' ',u.first_name,u.last_name)),lower($2))>0)))
)`

func (s *Service) projectList(ctx context.Context, values url.Values, owner, actorID string) (ProjectsResult, error) {
	query := readProjectsQuery(values)
	result := ProjectsResult{Query: query, Projects: []ProjectRow{}, Counts: map[string]int{"all": 0, "active": 0, "archived": 0, "trashed": 0, "deleted": 0}}
	projectID := projectIDFromSearch(query.Search)
	if owner == "" && projectID == "" && s.config.Projects != nil {
		var err error
		projectID, err = s.config.Projects.AdminProjectIDFromLink(ctx, query.Search)
		if err != nil {
			return result, err
		}
	}
	args := []any{owner, query.Search, projectID}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, projectInventory+`SELECT status,count(*) FROM inventory GROUP BY status`, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int
		if err := rows.Scan(&status, &count); err != nil {
			return result, err
		}
		result.Counts[status] = count
		if status != "deleted" {
			result.Counts["all"] += count
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	result.Total = result.Counts[query.Status]
	var offset int
	result.Page, offset = pageOffset(query.Paging, result.Total)
	result.Query.Page = result.Page
	rows, err = tx.QueryContext(ctx, projectInventory+`
		SELECT id,name,last_updated,deleted_at,status,owner_id,email,owner_name,
		       ($8 AND deleted_at IS NULL) OR syntrofic_tex.project_membership_active(id,$7) FROM inventory
		 WHERE ($4='all' AND status<>'deleted') OR status=$4
		 ORDER BY `+projectListOrder(query)+` LIMIT $5 OFFSET $6`, append(args, query.Status, query.PageSize, offset, actorID, s.config.AllowOpenAnyProject)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var row ProjectRow
		var details ProjectOwner
		if err := rows.Scan(&row.ID, &row.Name, &row.LastUpdated, &row.DeletedAt, &row.Status, &details.ID, &details.Email, &details.Name, &row.CanOpen); err != nil {
			return result, err
		}
		if owner == "" {
			row.Owner = &details
		}
		result.Projects = append(result.Projects, row)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (s *Service) ProjectPage(ctx context.Context, id string) (ProjectDetailsPage, error) {
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return ProjectDetailsPage{}, err
	}
	if !kernel.ValidObjectID(id) {
		return ProjectDetailsPage{}, ErrNotFound
	}
	result := ProjectDetailsPage{
		SessionUserID: actor.ID, LinkSharingEnabled: s.config.Projects != nil && s.config.Projects.SharesEnabled(),
		ProjectAdminRestricted: !s.config.AllowOpenAnyProject,
		CanRestoreDocuments:    s.config.History != nil && s.config.Projects != nil,
		CanPurgeProjects:       s.config.Projects != nil,
		ImageNames:             append([]ImageName{}, s.config.ImageNames...), Members: []ProjectMember{}, Invites: []ProjectInvite{}, DeletedDocs: []DeletedDoc{},
	}
	result.Project = ProjectDetails{ProjectRow: ProjectRow{ID: id}, Entries: []ProjectEntry{}}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	project := &result.Project
	var deleter projects.UserRef
	err = tx.QueryRowContext(ctx, `
		SELECT p.name,p.last_updated,p.deleted_at,`+projectStatusSQL+`,
		       coalesce((SELECT changed_at FROM syntrofic_tex.history_revisions WHERE project_id=p.id ORDER BY version LIMIT 1),p.last_updated),
		       p.compiler,p.image_name,coalesce(p.root_doc_id,''),u.id,u.email,u.first_name,u.last_name,
		       coalesce(l.enabled,false) OR sl.role IS NOT NULL,
		       ($3 AND p.deleted_at IS NULL) OR syntrofic_tex.project_membership_active(p.id,$2),
		       coalesce(d.id,''),coalesce(d.email,''),coalesce(d.first_name,''),coalesce(d.last_name,'')
		  FROM syntrofic_tex.projects p
		  JOIN syntrofic_tex.users u ON u.id=p.owner_id
		  LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=p.owner_id
		  LEFT JOIN syntrofic_tex.project_legacy_links l ON l.project_id=p.id
		  LEFT JOIN syntrofic_tex.project_sharing_links sl ON sl.project_id=p.id
		  LEFT JOIN syntrofic_tex.users d ON d.id=p.deleted_by
		 WHERE p.id=$1`, id, actor.ID, s.config.AllowOpenAnyProject).
		Scan(&project.Name, &project.LastUpdated, &project.DeletedAt, &project.Status, &project.CreatedAt, &project.Compiler,
			&project.ImageName, &project.RootDocID, &result.Owner.ID, &result.Owner.Email, &result.Owner.FirstName, &result.Owner.LastName,
			&project.LinkSharing, &project.CanOpen, &deleter.ID, &deleter.Email, &deleter.FirstName, &deleter.LastName)
	if err != nil {
		return result, missingRecord(err)
	}
	result.OwnerID = result.Owner.ID
	if deleter.ID != "" {
		result.Deleter = &deleter
	}
	if match := texLiveYear.FindStringSubmatch(project.ImageName); len(match) > 1 {
		project.TexLiveVersion = match[1]
	}
	if err := readProjectEntries(ctx, tx, id, project); err != nil {
		return result, err
	}
	if project.DeletedAt == nil {
		if err := readProjectPeople(ctx, tx, id, &result); err != nil {
			return result, err
		}
		if err := readDeletedDocs(ctx, tx, id, &result); err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}

func readProjectEntries(ctx context.Context, tx *sql.Tx, id string, result *ProjectDetails) error {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE tree AS (
		SELECT e.id,e.kind,e.created_at,''::text AS path,0 AS depth
		  FROM syntrofic_tex.project_entries e WHERE e.project_id=$1 AND parent_id IS NULL
		UNION ALL
		SELECT e.id,e.kind,e.created_at,t.path || '/' || e.name,t.depth+1
		  FROM syntrofic_tex.project_entries e JOIN tree t ON t.id=e.parent_id WHERE e.project_id=$1
	) SELECT t.id,t.kind,t.path,t.created_at,coalesce(octet_length(e.body),a.byte_size,octet_length(a.content),0)
	    FROM tree t JOIN syntrofic_tex.project_entries e ON e.project_id=$1 AND e.id=t.id
	    LEFT JOIN syntrofic_tex.project_attachments a ON a.project_id=$1 AND a.entry_id=t.id
	    WHERE t.depth>0 ORDER BY t.path`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry ProjectEntry
		var size int64
		var created time.Time
		if err := rows.Scan(&entry.ID, &entry.Type, &entry.Path, &created, &size); err != nil {
			return err
		}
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

func readProjectPeople(ctx context.Context, tx *sql.Tx, id string, result *ProjectDetailsPage) error {
	rows, err := tx.QueryContext(ctx, `SELECT u.id,u.email,u.first_name,u.last_name,m.role,
	  CASE WHEN m.role='owner' THEN 'owner' WHEN l.user_id IS NOT NULL OR g.user_id IS NOT NULL THEN 'token' ELSE 'invite' END
	  FROM syntrofic_tex.project_members m JOIN syntrofic_tex.users u ON u.id=m.user_id
	  LEFT JOIN syntrofic_tex.project_legacy_members l ON (l.project_id,l.user_id)=(m.project_id,m.user_id)
	  LEFT JOIN syntrofic_tex.project_guest_grants g ON (g.project_id,g.user_id)=(m.project_id,m.user_id)
	  WHERE m.project_id=$1 AND (g.user_id IS NULL OR g.expires_at>CURRENT_TIMESTAMP)
	  ORDER BY (m.role='owner') DESC,u.email,u.id`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var member ProjectMember
		if err := rows.Scan(&member.ID, &member.Email, &member.FirstName, &member.LastName, &member.Privilege, &member.Source); err != nil {
			return err
		}
		result.Members = append(result.Members, member)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT id,email,role FROM syntrofic_tex.project_invites
		WHERE project_id=$1 AND expires_at>CURRENT_TIMESTAMP ORDER BY email,id`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var invite ProjectInvite
		if err := rows.Scan(&invite.ID, &invite.Email, &invite.Privilege); err != nil {
			return err
		}
		result.Invites = append(result.Invites, invite)
	}
	return rows.Err()
}

func readDeletedDocs(ctx context.Context, tx *sql.Tx, id string, result *ProjectDetailsPage) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.entry_id,e.name,r.changed_at FROM (
		SELECT DISTINCT ON (h.entry_id) h.entry_id,h.name,h.until_version
		  FROM syntrofic_tex.history_entries h
		 WHERE h.project_id=$1 AND h.kind='doc' AND h.until_version IS NOT NULL
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_entries live
		                   WHERE live.project_id=$1 AND live.id=h.entry_id)
		 ORDER BY h.entry_id,h.until_version DESC
	) e JOIN syntrofic_tex.history_revisions r ON r.project_id=$1 AND r.version=e.until_version
	ORDER BY r.changed_at DESC,e.entry_id`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item DeletedDoc
		if err := rows.Scan(&item.ID, &item.Name, &item.DeletedAt); err != nil {
			return err
		}
		result.DeletedDocs = append(result.DeletedDocs, item)
	}
	return rows.Err()
}
