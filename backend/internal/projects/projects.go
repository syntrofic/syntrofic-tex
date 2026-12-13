package projects

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const maxProjectEntries = 2000

var (
	ErrNotFound   = errors.New("not found")
	ErrForbidden  = errors.New("forbidden")
	ErrInvalid    = errors.New("invalid project or file data")
	ErrConflict   = errors.New("file already exists")
	ErrLimit      = errors.New("project has too many files")
	errRootFolder = errors.New("cannot delete root folder")
)

//go:embed templates/mainbasic.tex templates/example-project-sp/*
var templates embed.FS

type Service struct {
	db      *sql.DB
	images  *ImageStore
	sharing sharingSettings
	tree    treeEvents
	compile texprofiles.Catalog
	notify  func(context.Context, string, string, string, map[string]any) error
}

func New(db *sql.DB) *Service {
	return &Service{db: db}
}

func (s *Service) SetNotifier(fn func(context.Context, string, string, string, map[string]any) error) {
	s.notify = fn
}

// SetCompileProfiles configures the trusted compiler catalog before serving projects.
func (s *Service) SetCompileProfiles(catalog texprofiles.Catalog) { s.compile = catalog }

func (s *Service) CompileProfiles() texprofiles.Catalog { return s.compile }

type UserRef struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

type EditorUser struct {
	ID         string `json:"_id"`
	Email      string `json:"email"`
	FirstName  string `json:"first_name"`
	LastName   string `json:"last_name"`
	Privileges string `json:"privileges,omitempty"`
}

func (user UserRef) editorUser(role string) EditorUser {
	return EditorUser{user.ID, user.Email, user.FirstName, user.LastName, role}
}

type DashboardProject struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Owner         UserRef  `json:"owner"`
	LastUpdated   string   `json:"lastUpdated"`
	LastUpdatedBy *UserRef `json:"lastUpdatedBy"`
	Archived      bool     `json:"archived"`
	Trashed       bool     `json:"trashed"`
	AccessLevel   string   `json:"accessLevel"`
	Source        string   `json:"source"`
}

type CreatedProject struct {
	ID       string     `json:"project_id"`
	OwnerRef string     `json:"owner_ref"`
	Owner    EditorUser `json:"owner"`
}

type ProjectView struct {
	ID                          string          `json:"_id"`
	Name                        string          `json:"name"`
	RootDocID                   *string         `json:"rootDoc_id"`
	MainBibliographyDocID       *string         `json:"mainBibliographyDoc_id"`
	RootFolder                  []Folder        `json:"rootFolder"`
	PublicAccessLevel           string          `json:"publicAccesLevel"`
	Compiler                    string          `json:"compiler"`
	ImageName                   string          `json:"imageName,omitempty"`
	SpellCheckLanguage          string          `json:"spellCheckLanguage"`
	ReferenceFormat             string          `json:"referenceFormat"`
	Png2PDF                     bool            `json:"png2pdf"`
	Owner                       EditorUser      `json:"owner"`
	Members                     []EditorUser    `json:"members"`
	Invites                     []ProjectInvite `json:"invites"`
	EditAccessRequests          []AccessRequest `json:"editAccessRequests,omitempty"`
	MyAccessRequest             *RequestView    `json:"myAccessRequest"`
	SharingLinksEnabled         bool            `json:"-"`
	RestrictedTokenMember       bool            `json:"-"`
	Features                    ProjectFeatures `json:"features"`
	DropboxEnabled              bool            `json:"dropboxEnabled"`
	DeletedByExternalDataSource bool            `json:"deletedByExternalDataSource"`
	PrivilegeLevel              string          `json:"-"`

	CompileImages []texprofiles.Option `json:"-"`
	CanUsePNG2PDF bool                 `json:"-"`
}

type ProjectInvite struct {
	ID         string `json:"_id"`
	Email      string `json:"email"`
	Privileges string `json:"privileges"`
}

type ProjectFeatures struct {
	Collaborators       int    `json:"collaborators"`
	Versioning          bool   `json:"versioning"`
	Dropbox             bool   `json:"dropbox"`
	CompileTimeout      int    `json:"compileTimeout"`
	CompileGroup        string `json:"compileGroup"`
	Templates           bool   `json:"templates"`
	References          bool   `json:"references"`
	ReferencesSearch    bool   `json:"referencesSearch"`
	Mendeley            bool   `json:"mendeley"`
	TrackChanges        bool   `json:"trackChanges"`
	TrackChangesVisible bool   `json:"trackChangesVisible"`
	SymbolPalette       bool   `json:"symbolPalette"`
}

// Create creates the project, owner membership, root folder and starter files in one transaction.
func (s *Service) Create(ctx context.Context, userID, name, template string) (CreatedProject, error) {
	name, err := projectName(name)
	if err != nil {
		return CreatedProject{}, err
	}
	if err := invalidOwner(userID); err != nil {
		return CreatedProject{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CreatedProject{}, err
	}
	defer tx.Rollback()

	var owner UserRef
	err = tx.QueryRowContext(ctx, `
		SELECT id, email, first_name, last_name FROM syntrofic_tex.users WHERE id = $1 AND NOT suspended`, userID).
		Scan(&owner.ID, &owner.Email, &owner.FirstName, &owner.LastName)
	if errors.Is(err, sql.ErrNoRows) {
		return CreatedProject{}, ErrForbidden
	}
	if err != nil {
		return CreatedProject{}, err
	}
	projectID, folderID, docID := id(), id(), id()
	if err := s.createEmptyTree(ctx, tx, userID, name, projectID, folderID); err != nil {
		return CreatedProject{}, err
	}

	starter, err := starterFiles(template, name, owner, time.Now().UTC())
	if err != nil {
		return CreatedProject{}, err
	}
	if err := insertEntry(ctx, tx, projectID, docID, folderID, "doc", "main.tex", string(starter["main.tex"]), nil); err != nil {
		return CreatedProject{}, err
	}
	if template == "example" {
		if err := insertEntry(ctx, tx, projectID, id(), folderID, "doc", "sample.bib", string(starter["sample.bib"]), nil); err != nil {
			return CreatedProject{}, err
		}
		if err := insertEntry(ctx, tx, projectID, id(), folderID, "file", "frog.jpg", nil, "example-project-sp/frog.jpg"); err != nil {
			return CreatedProject{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET root_doc_id = $2 WHERE id = $1`, projectID, docID); err != nil {
		return CreatedProject{}, err
	}
	if err := tx.Commit(); err != nil {
		return CreatedProject{}, err
	}
	return CreatedProject{projectID, owner.ID, owner.editorUser("")}, nil
}

func starterFiles(template, name string, owner UserRef, at time.Time) (map[string][]byte, error) {
	if template == "example" {
		files := make(map[string][]byte, 2)
		for _, filename := range []string{"main.tex", "sample.bib"} {
			file, err := templates.ReadFile("templates/example-project-sp/" + filename)
			if err != nil {
				return nil, err
			}
			files[filename] = file
		}
		return files, nil
	}
	starter, err := templates.ReadFile("templates/mainbasic.tex")
	if err != nil {
		return nil, err
	}
	replacer := strings.NewReplacer(
		"<%= project_name %>", name,
		"<%= user.first_name %>", owner.FirstName,
		"<%= user.last_name %>", owner.LastName,
		"<%= month %>", at.Month().String(),
		"<%= year %>", at.Format("2006"),
	)
	return map[string][]byte{"main.tex": []byte(replacer.Replace(string(starter)))}, nil
}

// ProjectRole returns the caller's current role without loading the project tree.
func (s *Service) ProjectRole(ctx context.Context, userID, projectID string) (role string, restricted bool, err error) {
	project, err := readRecord(ctx, s.db, userID, projectID)
	return project.role, project.legacyMember, err
}

// OpenProject returns the editor-facing project tree and the caller's effective role.
func (s *Service) OpenProject(ctx context.Context, userID, projectID string) (ProjectView, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ProjectView{}, err
	}
	defer tx.Rollback()
	p, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return ProjectView{}, err
	}
	features, err := accountfeatures.ForUser(ctx, tx, p.owner.ID, s.compile.CompileTimeoutSeconds())
	if err != nil {
		return ProjectView{}, err
	}
	rootID, children, err := readEntries(ctx, tx, projectID, readEntriesMeta)
	if err != nil {
		return ProjectView{}, err
	}
	folder, err := buildFolder(children, rootID, "rootFolder")
	if err != nil {
		return ProjectView{}, err
	}
	owner := p.owner.editorUser("owner")
	members := []EditorUser{}
	if p.legacyMember {
		owner = EditorUser{ID: owner.ID}
	} else {
		members, err = readMembers(ctx, tx, projectID)
		if err != nil {
			return ProjectView{}, err
		}
	}
	invites := []ProjectInvite{}
	var accessRequests []AccessRequest
	var myRequest *RequestView
	if p.role == "owner" {
		invites, err = readInvites(ctx, tx, projectID)
		if err == nil {
			accessRequests, err = readAccessRequests(ctx, tx, projectID)
		}
	} else {
		myRequest, err = readMyRequest(ctx, tx, projectID, userID)
	}
	if err != nil {
		return ProjectView{}, err
	}
	access := "private"
	if p.legacyLinkEnabled {
		access = "tokenBased"
	}
	imageName := texprofiles.ImageName(p.imageName)
	if imageName == "" {
		imageName = s.compile.Default().Name
	}
	compileImages := s.compile.Options()
	if _, ok := s.compile.Resolve(p.imageName); !ok {
		// An older project can still display its unavailable image and select a replacement.
		compileImages = append(compileImages, texprofiles.Option{Name: imageName, Description: imageName})
	}
	return ProjectView{
		ID: p.id, Name: p.name, RootDocID: stringPointer(p.rootDocID),
		MainBibliographyDocID: stringPointer(p.mainBibliographyDocID), RootFolder: []Folder{folder},
		PublicAccessLevel: access, Compiler: p.compiler, ImageName: imageName,
		CompileImages: compileImages, CanUsePNG2PDF: s.compile.PNG().Image != "",
		SpellCheckLanguage: p.spellCheckLanguage, ReferenceFormat: p.referenceFormat, Png2PDF: p.png2pdf,
		Owner: owner, Members: members, Invites: invites, PrivilegeLevel: p.role,
		EditAccessRequests: accessRequests, MyAccessRequest: myRequest, SharingLinksEnabled: s.sharing.linkKey != nil,
		RestrictedTokenMember: p.legacyMember,
		Features: ProjectFeatures{
			Collaborators:    features.Collaborators,
			Versioning:       features.Versioning && !p.legacyMember,
			Dropbox:          features.Dropbox,
			CompileTimeout:   features.CompileTimeout,
			CompileGroup:     "standard",
			References:       features.Zotero || features.Mendeley,
			ReferencesSearch: features.Zotero || features.Mendeley,
			Mendeley:         features.Mendeley,
			TrackChanges:     features.TrackChanges && !p.legacyMember,
			SymbolPalette:    features.SymbolPalette,
		},
	}, tx.Commit()
}

func readMembers(ctx context.Context, tx *sql.Tx, projectID string) ([]EditorUser, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT u.id, u.email, u.first_name, u.last_name, m.role
		  FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.users u ON u.id = m.user_id
		 WHERE m.project_id = $1 AND m.role <> 'owner'
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id)
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)
		 ORDER BY u.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []EditorUser{}
	for rows.Next() {
		var member EditorUser
		if err := rows.Scan(&member.ID, &member.Email, &member.FirstName, &member.LastName, &member.Privileges); err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
