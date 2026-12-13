package admin

import (
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type ProjectQuery struct {
	Paging
	Status string `json:"status"`
	Sort   string `json:"sort"`
	Order  string `json:"order"`
}

type (
	ProjectOwner  = projects.AdminProjectOwner
	ProjectRow    = projects.AdminProjectRow
	ProjectEntry  = projects.AdminProjectEntry
	ProjectMember = projects.AdminProjectMember
	ProjectInvite = projects.AdminProjectInvite
	DeletedDoc    = history.AdminDeletedDoc
)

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

func (s *Service) ProjectsPage(ctx context.Context) (UsersOptions, error) {
	actor, err := s.requireAdmin(ctx)
	if err != nil {
		return UsersOptions{}, err
	}
	return s.usersOptions(actor.ID), nil
}

func (s *Service) projectList(ctx context.Context, values url.Values, owner, actorID string) (ProjectsResult, error) {
	query := readProjectsQuery(values)
	result := ProjectsResult{Query: query}
	projectID := projectIDFromSearch(query.Search)
	if owner == "" && projectID == "" && s.config.Projects != nil {
		var err error
		projectID, err = s.config.Projects.AdminProjectIDFromLink(ctx, query.Search)
		if err != nil {
			return result, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	page, err := projects.AdminListProjectsTx(ctx, tx, projects.AdminProjectListQuery{
		Owner:        owner,
		Search:       query.Search,
		ProjectID:    projectID,
		Status:       query.Status,
		Sort:         query.Sort,
		Order:        query.Order,
		Page:         query.Page,
		PageSize:     query.PageSize,
		ActorID:      actorID,
		AllowOpenAny: s.config.AllowOpenAnyProject,
	})
	if err != nil {
		return result, err
	}
	result.Total = page.Total
	result.Page = page.Page
	result.Query.Page = page.Page
	result.Counts = page.Counts
	result.Projects = page.Projects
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

	detail, err := projects.AdminGetProjectDetailsTx(ctx, tx, id, actor.ID, s.config.AllowOpenAnyProject)
	if err != nil {
		return result, missingRecord(err)
	}
	createdAt := detail.LastUpdated
	if firstRev, err := history.FirstRevisionTime(ctx, tx, id); err != nil {
		return result, err
	} else if firstRev != nil {
		createdAt = *firstRev
	}

	result.Project = ProjectDetails{
		ProjectRow: ProjectRow{
			ID:          detail.ID,
			Name:        detail.Name,
			LastUpdated: detail.LastUpdated,
			DeletedAt:   detail.DeletedAt,
			Status:      detail.Status,
			CanOpen:     detail.CanOpen,
		},
		CreatedAt:    createdAt,
		LinkSharing:  detail.LinkSharing,
		Compiler:     detail.Compiler,
		ImageName:    detail.ImageName,
		MainDocument: detail.MainDocument,
		RootDocID:    detail.RootDocID,
		Size:         detail.Size,
		Entries:      detail.Entries,
	}
	if match := texLiveYear.FindStringSubmatch(result.Project.ImageName); len(match) > 1 {
		result.Project.TexLiveVersion = match[1]
	}
	result.Owner = detail.Owner
	result.OwnerID = detail.Owner.ID
	result.Deleter = detail.Deleter
	result.Members = detail.Members
	result.Invites = detail.Invites

	if detail.DeletedAt == nil {
		result.DeletedDocs, err = history.ListDeletedDocs(ctx, tx, id, detail.LiveEntryIDs)
		if err != nil {
			return result, err
		}
	}
	return result, tx.Commit()
}
