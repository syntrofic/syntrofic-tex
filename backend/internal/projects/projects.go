package projects

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/jackc/pgx/v5/pgconn"
)

const maxProjectEntries = 2000

var (
	ErrNotFound   = errors.New("not found")
	ErrForbidden  = errors.New("forbidden")
	ErrInvalid    = errors.New("invalid project or file data")
	ErrConflict   = errors.New("file already exists")
	ErrLimit      = errors.New("project has too many files")
	errRootFolder = errors.New("cannot delete root folder")
	objectID      = regexp.MustCompile("^[0-9a-f]{24}$")
)

//go:embed templates/mainbasic.tex templates/example-project-sp/*
var templates embed.FS

type Service struct {
	db *sql.DB
}

func New(db *sql.DB) *Service {
	return &Service{db: db}
}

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

type projectRecord struct {
	id, name, rootDocID, mainBibliographyDocID, compiler, imageName, spellCheckLanguage, referenceFormat, role string
	png2pdf                                                                                                    bool
	revision                                                                                                   int64
	owner                                                                                                      UserRef
}

type entry struct {
	id, parentID, kind, name, body, asset string
	version                               int64
	created                               time.Time
}

type Document struct {
	ID      string `json:"_id"`
	Name    string `json:"name"`
	Content string `json:"-"`
	Version int64  `json:"-"`
	Role    string `json:"-"`
}

type File struct {
	ID      string `json:"_id"`
	Name    string `json:"name"`
	Created string `json:"created"`
	Hash    string `json:"hash"`
}

type Folder struct {
	ID      string     `json:"_id"`
	Name    string     `json:"name"`
	Folders []Folder   `json:"folders"`
	Files   []File     `json:"fileRefs"`
	Docs    []Document `json:"docs"`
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
	Features                    ProjectFeatures `json:"features"`
	DropboxEnabled              bool            `json:"dropboxEnabled"`
	DeletedByExternalDataSource bool            `json:"deletedByExternalDataSource"`
	PrivilegeLevel              string          `json:"-"`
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

func id() string {
	var bytes [12]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

func upstreamTimestamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

func invalidOwner(userID string) error {
	if !objectID.MatchString(userID) {
		return ErrForbidden
	}
	return nil
}

func utf16Length(value string) int {
	length := 0
	for _, r := range value {
		length += utf16.RuneLen(r)
	}
	return length
}

func projectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf16Length(name) > 150 || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrInvalid
	}
	return name, nil
}

func validEntryName(name string) bool {
	return name != "" && strings.TrimSpace(name) != "" && name != "." && name != ".." &&
		utf16Length(name) < 150 && len(name) <= 255 &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func editorRole(role string) bool {
	return role == "owner" || role == "readAndWrite"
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
		SELECT id, email, first_name, last_name FROM syntrofic_tex.users WHERE id = $1`, userID).
		Scan(&owner.ID, &owner.Email, &owner.FirstName, &owner.LastName)
	if errors.Is(err, sql.ErrNoRows) {
		return CreatedProject{}, ErrForbidden
	}
	if err != nil {
		return CreatedProject{}, err
	}
	projectID, folderID, docID := id(), id(), id()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.projects (id, owner_id, name, last_updated_by)
		VALUES ($1, $2, $3, $2)`, projectID, userID, name); err != nil {
		return CreatedProject{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role)
		VALUES ($1, $2, 'owner')`, projectID, userID); err != nil {
		return CreatedProject{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_entries (project_id, id, kind, name)
		VALUES ($1, $2, 'folder', 'rootFolder')`, projectID, folderID); err != nil {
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

func insertEntry(ctx context.Context, tx *sql.Tx, projectID, entryID, parentID, kind, name string, body, asset any) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_entries (project_id, id, parent_id, kind, name, body, asset)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, projectID, entryID, parentID, kind, name, body, asset)
	return constraintError(err)
}

func constraintError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "project_entries_project_id_parent_id_name_key" {
		return ErrConflict
	}
	return err
}

func readRecord(ctx context.Context, tx *sql.Tx, userID, projectID string) (projectRecord, error) {
	if !objectID.MatchString(projectID) {
		return projectRecord{}, ErrNotFound
	}
	if err := invalidOwner(userID); err != nil {
		return projectRecord{}, err
	}
	var p projectRecord
	err := tx.QueryRowContext(ctx, `
		SELECT p.id, p.name, coalesce(p.root_doc_id, ''), coalesce(p.main_bibliography_doc_id, ''),
		       p.compiler, p.image_name, p.spell_check_language, p.reference_format, p.png2pdf, p.revision,
		       coalesce(m.role, ''), u.id, u.email, u.first_name, u.last_name
		  FROM syntrofic_tex.projects p
		  LEFT JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = $2
		  JOIN syntrofic_tex.users u ON u.id = p.owner_id
		 WHERE p.id = $1`, projectID, userID).Scan(
		&p.id, &p.name, &p.rootDocID, &p.mainBibliographyDocID, &p.compiler, &p.imageName, &p.spellCheckLanguage,
		&p.referenceFormat, &p.png2pdf, &p.revision, &p.role, &p.owner.ID, &p.owner.Email, &p.owner.FirstName, &p.owner.LastName,
	)
	if err != nil {
		return projectRecord{}, notFound(err)
	}
	if p.role == "" {
		return projectRecord{}, ErrForbidden
	}
	return p, nil
}

func readEntries(ctx context.Context, tx *sql.Tx, projectID string, includeBody bool) (string, map[string][]entry, error) {
	query := `
		SELECT id, coalesce(parent_id, ''), kind, name, coalesce(body, ''), coalesce(asset, ''), version, created_at
		  FROM syntrofic_tex.project_entries
		 WHERE project_id = $1
		 ORDER BY created_at, name COLLATE "C", id`
	if !includeBody {
		query = strings.Replace(query, "coalesce(body, '')", "''", 1)
	}
	rows, err := tx.QueryContext(ctx, query, projectID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var rootID string
	children := make(map[string][]entry)
	for rows.Next() {
		var item entry
		if err := rows.Scan(&item.id, &item.parentID, &item.kind, &item.name, &item.body, &item.asset, &item.version, &item.created); err != nil {
			return "", nil, err
		}
		if item.parentID == "" {
			rootID = item.id
		} else {
			children[item.parentID] = append(children[item.parentID], item)
		}
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if rootID == "" {
		return "", nil, errors.New("project root folder missing")
	}
	return rootID, children, nil
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func fileView(item entry) (File, error) {
	_, hash, err := builtinFile(item.asset)
	return File{item.id, item.name, upstreamTimestamp(item.created), hash}, err
}

func buildFolder(children map[string][]entry, id, name string) (Folder, error) {
	folder := Folder{ID: id, Name: name, Folders: []Folder{}, Files: []File{}, Docs: []Document{}}
	for _, item := range children[id] {
		switch item.kind {
		case "folder":
			nested, err := buildFolder(children, item.id, item.name)
			if err != nil {
				return Folder{}, err
			}
			folder.Folders = append(folder.Folders, nested)
		case "file":
			file, err := fileView(item)
			if err != nil {
				return Folder{}, err
			}
			folder.Files = append(folder.Files, file)
		case "doc":
			folder.Docs = append(folder.Docs, Document{ID: item.id, Name: item.name})
		}
	}
	return folder, nil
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
	rootID, children, err := readEntries(ctx, tx, projectID, false)
	if err != nil {
		return ProjectView{}, err
	}
	folder, err := buildFolder(children, rootID, "rootFolder")
	if err != nil {
		return ProjectView{}, err
	}
	members, err := readMembers(ctx, tx, projectID)
	if err != nil {
		return ProjectView{}, err
	}
	return ProjectView{
		ID: p.id, Name: p.name, RootDocID: stringPointer(p.rootDocID),
		MainBibliographyDocID: stringPointer(p.mainBibliographyDocID), RootFolder: []Folder{folder},
		PublicAccessLevel: "private", Compiler: p.compiler, ImageName: imageBaseName(p.imageName),
		SpellCheckLanguage: p.spellCheckLanguage, ReferenceFormat: p.referenceFormat, Png2PDF: p.png2pdf,
		Owner: p.owner.editorUser("owner"), Members: members, Invites: []ProjectInvite{}, PrivilegeLevel: p.role,
		Features: ProjectFeatures{Collaborators: -1, CompileTimeout: 60, CompileGroup: "standard"},
	}, tx.Commit()
}

func readMembers(ctx context.Context, tx *sql.Tx, projectID string) ([]EditorUser, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT u.id, u.email, u.first_name, u.last_name, m.role
		  FROM syntrofic_tex.project_members m
		  JOIN syntrofic_tex.users u ON u.id = m.user_id
		 WHERE m.project_id = $1 AND m.role <> 'owner'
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

type EntityPath struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type locatedEntry struct {
	entry
	path string
}

func walkEntries(rootID string, children map[string][]entry) []locatedEntry {
	files := []locatedEntry{}
	var appendChildren func(string, string)
	appendChildren = func(parent, prefix string) {
		for _, item := range children[parent] {
			filename := path.Join(prefix, item.name)
			if item.kind == "folder" {
				appendChildren(item.id, filename)
				continue
			}
			files = append(files, locatedEntry{item, filename})
		}
	}
	appendChildren(rootID, "")
	slices.SortFunc(files, func(a, b locatedEntry) int { return strings.Compare(a.path, b.path) })
	return files
}

func (s *Service) entities(ctx context.Context, userID, projectID string) ([]EntityPath, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return nil, err
	}
	rootID, children, err := readEntries(ctx, tx, projectID, false)
	if err != nil {
		return nil, err
	}
	files := walkEntries(rootID, children)
	result := make([]EntityPath, 0, len(files))
	for _, file := range files {
		result = append(result, EntityPath{"/" + file.path, file.kind})
	}
	return result, tx.Commit()
}

type SnapshotFile struct {
	ID      string
	Path    string
	Kind    string
	Version int64
	Content []byte
}

type Snapshot struct {
	ProjectID        string
	Name             string
	Revision         int64
	RootDocumentPath string
	Compiler         string
	ImageName        string
	Png2PDF          bool
	Files            []SnapshotFile
}

// Snapshot reads an authorized project's complete set of files in one PostgreSQL snapshot.
// Paths are relative to the compile root. The revision and document versions identify the exact input read.
func (s *Service) Snapshot(ctx context.Context, userID, projectID string) (Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	p, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return Snapshot{}, err
	}
	rootID, children, err := readEntries(ctx, tx, projectID, true)
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{
		ProjectID: p.id, Name: p.name, Revision: p.revision, Compiler: p.compiler, ImageName: p.imageName,
		Png2PDF: p.png2pdf, Files: []SnapshotFile{},
	}
	for _, file := range walkEntries(rootID, children) {
		content := []byte(file.body)
		if file.kind == "file" {
			content, _, err = builtinFile(file.asset)
			if err != nil {
				return Snapshot{}, err
			}
		}
		if file.id == p.rootDocID {
			out.RootDocumentPath = file.path
		}
		out.Files = append(out.Files, SnapshotFile{file.id, file.path, file.kind, file.version, content})
	}
	return out, tx.Commit()
}

func builtinFile(asset string) ([]byte, string, error) {
	if asset != "example-project-sp/frog.jpg" {
		return nil, "", errors.New("unknown bundled project asset")
	}
	data, err := templates.ReadFile("templates/" + asset)
	return data, "5b889ef3cf71c83a4c027c4e4dc3d1a106b27809", err
}

func imageBaseName(name string) string {
	if name == "" {
		return ""
	}
	return path.Base(name)
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
