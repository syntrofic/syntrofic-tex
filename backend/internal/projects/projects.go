package projects

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"embed"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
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

	hooksMu        sync.RWMutex
	blobCheckers   []BlobReferenceChecker
	purgeImages    []PurgeImageCollector
	gitHistoryRead GitHistoryReader
}

// BlobReferenceChecker reports whether objectID is referenced outside projects.
type BlobReferenceChecker func(ctx context.Context, q postgres.DBTX, objectID string) (bool, error)

// PurgeImageCollector returns external image object IDs retained for a purged project.
type PurgeImageCollector func(ctx context.Context, tx *sql.Tx, projectID string) ([]string, error)

// GitHistoryEntry is a file or document in a historical snapshot exported over Git.
type GitHistoryEntry struct {
	Path        string
	Kind        string
	Body        string
	Asset       string
	GitHash     string
	ImageObject string
	Content     []byte
}

// GitHistorySnapshot describes a labeled historical snapshot exported over Git.
type GitHistorySnapshot struct {
	Version     int64
	Label       string
	Updated     time.Time
	AuthorName  string
	AuthorEmail string
	Entries     []GitHistoryEntry
}

// GitHistoryReader loads labeled historical snapshots for Git bridge clones.
type GitHistoryReader func(ctx context.Context, tx *sql.Tx, projectID string, beforeRevision int64, fullVersioning bool) ([]GitHistorySnapshot, error)

// RegisterBlobReferenceChecker registers an external blob reference predicate.
func (s *Service) RegisterBlobReferenceChecker(fn BlobReferenceChecker) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	s.blobCheckers = append(s.blobCheckers, fn)
	s.hooksMu.Unlock()
}

// RegisterPurgeImageCollector registers a collector invoked when purging a project.
func (s *Service) RegisterPurgeImageCollector(fn PurgeImageCollector) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	s.purgeImages = append(s.purgeImages, fn)
	s.hooksMu.Unlock()
}

// RegisterGitHistoryReader registers the labeled history reader used by Git exports.
func (s *Service) RegisterGitHistoryReader(fn GitHistoryReader) {
	if s == nil || fn == nil {
		return
	}
	s.hooksMu.Lock()
	s.gitHistoryRead = fn
	s.hooksMu.Unlock()
}

// IsActiveMember reports whether userID has active access to projectID.
func IsActiveMember(ctx context.Context, q postgres.DBTX, projectID, userID string) (bool, error) {
	var active bool
	err := q.QueryRowContext(ctx, `SELECT syntrofic_tex.project_membership_active($1, $2)`, projectID, userID).Scan(&active)
	return active, err
}

// ActiveProjectID returns &projectID if the project exists and is not deleted.
func ActiveProjectID(ctx context.Context, q postgres.DBTX, projectID string) (*string, error) {
	if projectID == "" {
		return nil, nil
	}
	var id string
	err := q.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id=$1 AND deleted_at IS NULL`, projectID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// QueueImageRetirementsTx records objectIDs in project_image_retirements for background cleanup.
func QueueImageRetirementsTx(ctx context.Context, tx *sql.Tx, objectIDs ...string) error {
	filtered := make([]string, 0, len(objectIDs))
	for _, id := range objectIDs {
		if id != "" {
			filtered = append(filtered, id)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_image_retirements(object_id)
		SELECT DISTINCT unnest($1::text[])
		ON CONFLICT DO NOTHING`, filtered)
	return err
}

func New(db *sql.DB) *Service {
	return &Service{db: db}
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

	prof, err := iam.LookupActiveProfile(ctx, tx, userID)
	if errors.Is(err, sql.ErrNoRows) {
		return CreatedProject{}, ErrForbidden
	}
	if err != nil {
		return CreatedProject{}, err
	}
	owner := UserRef{ID: prof.ID, Email: prof.Email, FirstName: prof.FirstName, LastName: prof.LastName}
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
	features, err := iam.FeaturesForUser(ctx, tx, p.owner.ID, s.compile.CompileTimeoutSeconds())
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
		SELECT m.user_id, m.role
		  FROM syntrofic_tex.project_members m
		 WHERE m.project_id = $1 AND m.role <> 'owner'
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE l.project_id=m.project_id AND l.user_id=m.user_id)
		   AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_guest_grants g WHERE g.project_id=m.project_id AND g.user_id=m.user_id)
		 ORDER BY m.user_id`, projectID)
	if err != nil {
		return nil, err
	}
	members := []EditorUser{}
	userIDs := make([]string, 0)
	for rows.Next() {
		var member EditorUser
		if err := rows.Scan(&member.ID, &member.Privileges); err != nil {
			_ = rows.Close()
			return nil, err
		}
		userIDs = append(userIDs, member.ID)
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(userIDs) == 0 {
		return members, nil
	}
	profiles, err := iam.LookupProfiles(ctx, tx, userIDs)
	if err != nil {
		return nil, err
	}
	filtered := members[:0]
	for _, member := range members {
		if p, ok := profiles[member.ID]; ok {
			member.Email, member.FirstName, member.LastName = p.Email, p.FirstName, p.LastName
			filtered = append(filtered, member)
		}
	}
	return filtered, nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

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
	if q.Page.Size != nil && *q.Page.Size < 1 || q.Page.LastID != "" && !kernel.ValidObjectID(q.Page.LastID) {
		return nil, ErrInvalid
	}

	filterTag := ""
	if q.Filters.Tag != nil {
		filterTag = *q.Filters.Tag
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.name, p.last_updated, m.role, m.archived, m.trashed,
		       p.owner_id, p.last_updated_by, l.user_id IS NOT NULL
		  FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.projects p ON p.id = m.project_id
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

	type rawDash struct {
		project       DashboardProject
		ownerID       string
		lastUpdatedBy sql.NullString
		legacyMember  bool
	}
	var rawRows []rawDash
	userSet := map[string]struct{}{}
	search := strings.ToLower(q.Filters.Search)
	for rows.Next() {
		var row rawDash
		var updated time.Time
		if err := rows.Scan(
			&row.project.ID, &row.project.Name, &updated, &row.project.AccessLevel, &row.project.Archived, &row.project.Trashed,
			&row.ownerID, &row.lastUpdatedBy, &row.legacyMember,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		p := &row.project
		p.LastUpdated = upstreamTimestamp(updated)
		p.Trashed = p.Trashed && !p.Archived
		p.Source = "invite"
		switch p.AccessLevel {
		case "owner":
			p.Source = "owner"
		case "readAndWrite":
			p.AccessLevel = "readWrite"
		}
		if row.legacyMember {
			p.Source = "token"
		}
		if q.Filters.OwnedByUser && p.AccessLevel != "owner" || q.Filters.SharedWithUser && p.AccessLevel == "owner" ||
			q.Filters.Archived && !p.Archived || q.Filters.Trashed && !p.Trashed ||
			search != "" && !strings.Contains(strings.ToLower(p.Name), search) {
			continue
		}
		if !row.legacyMember {
			userSet[row.ownerID] = struct{}{}
			if row.lastUpdatedBy.Valid {
				userSet[row.lastUpdatedBy.String] = struct{}{}
			}
		}
		rawRows = append(rawRows, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var profiles map[string]iam.UserProfile
	if len(userSet) > 0 {
		ids := make([]string, 0, len(userSet))
		for id := range userSet {
			ids = append(ids, id)
		}
		profiles, err = iam.LookupProfiles(ctx, s.db, ids)
		if err != nil {
			return nil, err
		}
	}
	projects := make([]DashboardProject, 0, len(rawRows))
	for _, row := range rawRows {
		p := row.project
		if !row.legacyMember {
			if op, ok := profiles[row.ownerID]; ok {
				p.Owner = UserRef{ID: op.ID, Email: op.Email, FirstName: op.FirstName, LastName: op.LastName}
			}
			if row.lastUpdatedBy.Valid {
				if up, ok := profiles[row.lastUpdatedBy.String]; ok {
					p.LastUpdatedBy = &UserRef{ID: up.ID, Email: up.Email, FirstName: up.FirstName, LastName: up.LastName}
				}
			}
		}
		projects = append(projects, p)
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

//go:embed templates/package-metadata.json.gz
var compressedPackageMetadata []byte

var metadataCatalog = sync.OnceValues(func() (map[string]json.RawMessage, error) {
	reader, err := gzip.NewReader(bytes.NewReader(compressedPackageMetadata))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var catalog map[string]json.RawMessage
	err = json.NewDecoder(reader).Decode(&catalog)
	return catalog, err
})

var (
	labelPattern         = regexp.MustCompile(`\\label\{(.{0,80}?)\}`)
	labelOptionPattern   = regexp.MustCompile(`\blabel=\{?(.{0,80}?)[\s},\]]`)
	packagePattern       = regexp.MustCompile(`^\\(?:usepackage|RequirePackage)(?:\[.{0,80}?\])?\{(.{0,80}?)\}`)
	documentClassPattern = regexp.MustCompile(`^\\documentclass(?:\[.{0,80}?\])?\{(.{0,80}?)\}`)
)

type documentMetadata struct {
	Labels        []string                   `json:"labels"`
	Packages      map[string]json.RawMessage `json:"packages"`
	PackageNames  []string                   `json:"packageNames"`
	DocumentClass *string                    `json:"documentClass"`
}

func extractMetadata(content string, catalog map[string]json.RawMessage) documentMetadata {
	metadata := documentMetadata{Labels: []string{}, Packages: map[string]json.RawMessage{}, PackageNames: []string{}}
	for line := range strings.SplitSeq(content, "\n") {
		for i := range len(line) {
			if line[i] == '%' && (i == 0 || line[i-1] != '\\') {
				line = line[:i]
				break
			}
		}
		for _, pattern := range []*regexp.Regexp{labelPattern, labelOptionPattern} {
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				if label := strings.TrimSpace(match[1]); label != "" {
					metadata.Labels = append(metadata.Labels, label)
				}
			}
		}
		if match := packagePattern.FindStringSubmatch(line); match != nil {
			for value := range strings.SplitSeq(match[1], ",") {
				if name := strings.TrimSpace(value); name != "" {
					metadata.PackageNames = append(metadata.PackageNames, name)
					if commands, ok := catalog[name]; ok {
						metadata.Packages[name] = commands
					}
				}
			}
		}
		if metadata.DocumentClass == nil {
			if match := documentClassPattern.FindStringSubmatch(line); match != nil {
				metadata.DocumentClass = &match[1]
			}
		}
	}
	return metadata
}

func (s *Service) metadata(ctx context.Context, userID, projectID string) (map[string]documentMetadata, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return nil, err
	}
	catalog, err := metadataCatalog()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, body FROM syntrofic_tex.project_entries WHERE project_id = $1 AND kind = 'doc'`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string]documentMetadata{}
	for rows.Next() {
		var id, body string
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		result[id] = extractMetadata(body, catalog)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

type docMetadataResponse struct {
	DocID string           `json:"docId"`
	Meta  documentMetadata `json:"meta"`
}

func (s *Service) refreshDocumentMetadata(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		Broadcast *bool `json:"broadcast"`
	}
	if err := readOptionalJSON(w, r, &input); err != nil {
		return err
	}
	projectID, docID := r.PathValue("projectID"), r.PathValue("entityID")
	broadcast := input.Broadcast == nil || *input.Broadcast
	if broadcast {
		role, _, err := s.ProjectRole(r.Context(), userID, projectID)
		if err != nil {
			return err
		}
		if role != "owner" && role != "readAndWrite" && role != "review" {
			return ErrForbidden
		}
		defer s.lockTree(projectID)()
	}
	meta, err := s.documentMetadata(r.Context(), userID, projectID, docID)
	if err != nil {
		return err
	}
	result := docMetadataResponse{DocID: docID, Meta: meta}
	if !broadcast {
		return writeJSON(w, result)
	}
	s.publishTree(r.Context(), projectID, "broadcastDocMeta", result)
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Service) documentMetadata(ctx context.Context, userID, projectID, docID string) (documentMetadata, error) {
	var body string
	err := s.db.QueryRowContext(ctx, `
		SELECT e.body FROM syntrofic_tex.project_entries e
		  JOIN syntrofic_tex.project_members m ON m.project_id = e.project_id
		 WHERE e.project_id = $1 AND e.id = $2 AND e.kind = 'doc' AND m.user_id = $3
		   AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)`,
		projectID, docID, userID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return documentMetadata{}, ErrNotFound
	}
	if err != nil {
		return documentMetadata{}, err
	}
	catalog, err := metadataCatalog()
	if err != nil {
		return documentMetadata{}, err
	}
	return extractMetadata(body, catalog), nil
}

var tagColor = regexp.MustCompile(`^(#[a-fA-F0-9]{6}|hsl\([0-9]{1,3}, 70%, 45%\))$`)

type Tag struct {
	ID         string   `json:"_id"`
	UserID     string   `json:"user_id"`
	Name       string   `json:"name"`
	Color      *string  `json:"color,omitempty"`
	ProjectIDs []string `json:"project_ids"`
}

type tagRequest struct {
	Name  string  `json:"name"`
	Color *string `json:"color"`
}

func validTag(in tagRequest) bool {
	return strings.TrimSpace(in.Name) != "" && utf16Length(in.Name) <= 50 &&
		strings.IndexFunc(in.Name, unicode.IsControl) < 0 &&
		(in.Color == nil || tagColor.MatchString(*in.Color))
}

func (s *Service) ListTags(ctx context.Context, userID string) ([]Tag, error) {
	return s.listTags(ctx, userID, "")
}

func (s *Service) listTags(ctx context.Context, userID, tagID string) ([]Tag, error) {
	if err := invalidOwner(userID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id,t.user_id,t.name,t.color,
		       coalesce(json_agg(m.project_id ORDER BY m.project_id) FILTER (WHERE m.project_id IS NOT NULL),'[]'::json)
		FROM syntrofic_tex.project_tags t
		LEFT JOIN syntrofic_tex.project_tag_members m ON m.tag_id=t.id AND m.user_id=t.user_id
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		WHERE t.user_id=$1 AND ($2='' OR t.id=$2)
		GROUP BY t.id ORDER BY t.id`, userID, tagID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var tag Tag
		var ids []byte
		if err := rows.Scan(&tag.ID, &tag.UserID, &tag.Name, &tag.Color, &ids); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ids, &tag.ProjectIDs); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	return tags, rows.Err()
}

func (s *Service) listTagsHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	tags, err := s.ListTags(r.Context(), userID)
	if err != nil {
		return err
	}
	return writeJSON(w, tags)
}

func (s *Service) createTagHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input tagRequest
	if err := readJSON(w, r, &input); err != nil || !validTag(input) {
		return ErrInvalid
	}
	var tagID string
	err := s.db.QueryRowContext(r.Context(), `
		INSERT INTO syntrofic_tex.project_tags(id,user_id,name,color) VALUES ($1,$2,$3,$4)
		ON CONFLICT(user_id,name) DO UPDATE SET name=excluded.name RETURNING id`, id(), userID, input.Name, input.Color).Scan(&tagID)
	if err != nil {
		return err
	}
	found, err := s.listTags(r.Context(), userID, tagID)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return ErrNotFound
	}
	return writeJSON(w, found[0])
}

func (s *Service) editTagHTTP(rename bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		tagID := r.PathValue("tagID")
		if !kernel.ValidObjectID(tagID) {
			return ErrNotFound
		}
		var input tagRequest
		if err := readJSON(w, r, &input); err != nil || !validTag(input) || rename && input.Color != nil {
			return ErrInvalid
		}
		res, err := s.db.ExecContext(r.Context(), `
			UPDATE syntrofic_tex.project_tags SET name=$3,color=CASE WHEN $5 THEN color ELSE $4 END WHERE user_id=$1 AND id=$2`,
			userID, tagID, input.Name, input.Color, rename)
		if postgres.IsUniqueViolation(err) {
			return ErrConflict
		}
		return writeTagMutation(w, res, err)
	}
}

func (s *Service) deleteTagHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	tagID := r.PathValue("tagID")
	if !kernel.ValidObjectID(tagID) {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(r.Context(), `DELETE FROM syntrofic_tex.project_tags WHERE user_id=$1 AND id=$2`, userID, tagID)
	return writeTagMutation(w, res, err)
}

func writeTagMutation(w http.ResponseWriter, res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) updateTagProjectsHTTP(add, multiple bool) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		tagID := r.PathValue("tagID")
		if !kernel.ValidObjectID(tagID) {
			return ErrNotFound
		}
		var input struct {
			IDs []string `json:"projectIds"`
		}
		if multiple {
			if err := readJSON(w, r, &input); err != nil {
				return err
			}
		} else {
			input.IDs = []string{r.PathValue("projectID")}
		}
		for _, projectID := range input.IDs {
			if !kernel.ValidObjectID(projectID) {
				return ErrInvalid
			}
		}
		slices.Sort(input.IDs)
		input.IDs = slices.Compact(input.IDs)
		if err := s.updateTagProjects(r.Context(), userID, tagID, input.IDs, add); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) updateTagProjects(ctx context.Context, userID, tagID string, projectIDs []string, add bool) error {
	return postgres.ExecTx(ctx, s.db, func(tx *sql.Tx) error {
		var ownedTagID string
		err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.project_tags WHERE user_id=$1 AND id=$2 FOR UPDATE`, userID, tagID).Scan(&ownedTagID)
		if err != nil {
			return notFound(err)
		}
		if len(projectIDs) == 0 {
			return nil
		}
		if add {
			var count int
			err = tx.QueryRowContext(ctx, `
				SELECT count(*) FROM syntrofic_tex.project_members WHERE user_id=$1 AND project_id=ANY($2::text[])
				AND syntrofic_tex.project_membership_active(project_id,user_id)`, userID, projectIDs).Scan(&count)
			if err != nil {
				return err
			}
			if count != len(projectIDs) {
				return ErrNotFound
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO syntrofic_tex.project_tag_members(user_id,tag_id,project_id)
				SELECT $1,$2,unnest($3::text[]) ON CONFLICT(tag_id,project_id) DO NOTHING`, userID, tagID, projectIDs)
			return err
		}
		_, err = tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_tag_members WHERE user_id=$1 AND tag_id=$2 AND project_id=ANY($3::text[])`, userID, tagID, projectIDs)
		return err
	})
}
