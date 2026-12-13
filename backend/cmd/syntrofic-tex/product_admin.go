package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/admin"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
	"github.com/syntrofic/syntrofic-tex/backend/internal/webpages"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

func newAdmin(db *sql.DB, projectService *projects.Service, ai *workbench.Service, gallery *templates.Service,
	projectHistory *history.Service, siteOperations *siteops.Service, disconnectEditors func(),
	socketGroups func() []httpapp.ConnGroup,
) (*admin.Service, error) {
	ids := os.Getenv("SYNTROFIC_TEX_ADMIN_USER_IDS")
	if strings.TrimSpace(ids) == "" {
		return nil, nil
	}
	profiles := projectService.CompileProfiles().Options()
	images := make([]admin.ImageName, 0, len(profiles))
	for _, profile := range profiles {
		images = append(images, admin.ImageName{ImageName: profile.Name, ImageDesc: profile.Description})
	}
	return admin.New(db, admin.Config{
		IDs: ids, AllowOpenAnyProject: os.Getenv("SYNTROFIC_TEX_ADMIN_OPEN_ANY_PROJECT") == "true",
		Projects: projectService, Workbench: ai, Gallery: gallery, History: projectHistory, ImageNames: images,
		SiteOperations: siteOperations, DisconnectEditors: disconnectEditors, SocketGroups: socketGroups,
	})
}

func registerAdminPages(router *http.ServeMux, pages *webpages.Service, admins *admin.Service) error {
	return pages.RegisterAdminPages(router, admins.IsAdmin,
		func(ctx context.Context, view, id string, query url.Values) (webpages.AdminView, error) {
			var page webpages.AdminView
			var err error
			switch view {
			case "admin-site":
				var site admin.SiteView
				site, err = admins.SitePage(ctx)
				page.Detail, page.Options = site.Messages, site.SocketGroups
			case "admin-users":
				page.Result, page.Options, err = admins.UsersPage(ctx, query)
			case "admin-user":
				var user admin.UserDetailsPage
				user, err = admins.UserPage(ctx, id)
				page.Detail = user
				page.Options = admin.UsersOptions{
					SessionUserID: user.SessionUserID, CasdoorManaged: true, ProjectAdminRestricted: !admins.AllowOpenAnyProject(),
					CanPurgeProjects: true,
				}
			case "admin-projects":
				page.Options, err = admins.ProjectsPage(ctx)
			case "admin-project":
				page.Detail, err = admins.ProjectPage(ctx, id)
			}
			if errors.Is(err, admin.ErrNotFound) {
				return webpages.AdminView{}, fs.ErrNotExist
			}
			return page, err
		})
}
