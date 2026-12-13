package legacyimport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const maxFileBytes = 50 << 20

var (
	gitHash    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
)

func validID(id string) bool { return kernel.ValidObjectID(id) && id != strings.Repeat("0", 24) }

type Importer struct {
	source         *mongo.Database
	files          *os.Root
	db             *sql.DB
	projects       *projects.Service
	historyDB      *sql.DB
	historyAuthors map[string]string
	name, issuer   string
	users          map[string]string
}

func New(source *mongo.Database, files *os.Root, db *sql.DB, projectService *projects.Service, name, issuer string, users map[string]string) (*Importer, error) {
	if !sourceName.MatchString(name) || issuer == "" {
		return nil, errors.New("invalid source name or target OIDC issuer")
	}
	targets := make(map[string]bool, len(users))
	for from, to := range users {
		if !validID(from) || !validID(to) || targets[to] {
			return nil, errors.New("user mapping must contain distinct 24-character source and target user IDs")
		}
		targets[to] = true
	}
	return &Importer{source: source, files: files, db: db, projects: projectService, name: name, issuer: issuer, users: users}, nil
}

type Result struct {
	Project         string          `json:"project"`
	Status          string          `json:"status"`
	Members         int             `json:"members"`
	Documents       int             `json:"documents"`
	Attachments     int             `json:"attachments"`
	History         int             `json:"history_revisions"`
	Labels          int             `json:"labels"`
	Tags            int             `json:"tags"`
	Messages        int             `json:"messages"`
	ShareLinks      int             `json:"share_links,omitempty"`
	SharedAccounts  int             `json:"link_members,omitempty"`
	SharingWarnings []string        `json:"sharing_warnings,omitempty"`
	LinkedFiles     int             `json:"linked_files,omitempty"`
	LinkedWarnings  []linkedWarning `json:"linked_file_warnings,omitempty"`
	UnmappedAuthors []string        `json:"unmapped_authors,omitempty"`
	Error           string          `json:"error,omitempty"`
}

type importPlan struct {
	ID, Name, Owner, UpdatedBy        string
	Compiler, Image, Spell, Reference string
	PNGToPDF                          bool
	Updated, Created                  time.Time
	Root, Bibliography                string
	Tree                              []entry
	Members                           []member
	Tracking                          map[string]bool
	Rooms                             []room
	Messages                          []sourceMessage
	History                           []version
	Labels                            []sourceLabel
	Tags                              []sourceTag
	AuthorMapping                     map[string]string
	UnknownAuthors                    []string       `json:"-"`
	Sharing                           projectSharing `json:"-"`
	linkedWarnings                    map[linkedWarning]bool
}

type entry struct {
	ID, Parent, Kind, Path, Name string
	Version                      int64
	Created                      time.Time
	Body                         string
	Hash                         string
	Data                         []byte `json:"-"`
	DataDigest                   string
	Ranges                       documentRanges
	Linked                       *projects.LinkedReference `json:"Linked,omitempty"`
}

type member struct {
	ID, Role          string
	Archived, Trashed bool
}

func (p *importPlan) status() Result {
	result := Result{Project: p.ID, Members: len(p.Members), History: len(p.History), Labels: len(p.Labels), Tags: len(p.Tags), Messages: len(p.Messages), UnmappedAuthors: uniqueIDs(p.UnknownAuthors),
		ShareLinks: p.Sharing.linkCount(), SharedAccounts: len(p.Sharing.members), SharingWarnings: p.Sharing.warnings}
	for _, item := range p.Tree {
		if item.Linked != nil {
			result.LinkedFiles++
		}
		switch item.Kind {
		case "doc":
			result.Documents++
		case "file":
			result.Attachments++
		}
	}
	for warning := range p.linkedWarnings {
		result.LinkedWarnings = append(result.LinkedWarnings, warning)
	}
	slices.SortFunc(result.LinkedWarnings, func(a, b linkedWarning) int {
		if order := strings.Compare(a.FileID, b.FileID); order != 0 {
			return order
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return result
}

func (p *importPlan) author(users map[string]string, source string) string {
	if source == "" {
		return ""
	}
	if target := users[source]; target != "" {
		p.AuthorMapping[source] = target
		return target
	}
	p.UnknownAuthors = append(p.UnknownAuthors, source)
	return ""
}

func (i *Importer) build(ctx context.Context, id string) (*importPlan, error) {
	mongoID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		return nil, errors.New("invalid source project ID")
	}
	var src sourceProject
	err = i.source.Collection("projects").FindOne(ctx, bson.M{"_id": mongoID}, findProjectOptions()).Decode(&src)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errors.New("source project not found")
	}
	if err != nil {
		return nil, errors.New("read source project")
	}
	if len(src.Root) != 1 || src.Owner.IsZero() || src.Name == "" || strings.ContainsRune(src.Name, 0) {
		return nil, errors.New("invalid source project root, owner or name")
	}
	p := &importPlan{ID: id, Name: src.Name, Root: sourceKey(src.RootDoc), Bibliography: sourceKey(src.Bibliography), Created: src.ID.Timestamp(), Updated: src.Updated,
		Compiler: src.Compiler, Image: src.Image, Spell: src.Spell, Reference: src.Reference, PNGToPDF: src.PNGToPDF, AuthorMapping: map[string]string{}}
	if p.Updated.IsZero() {
		p.Updated = p.Created
	}
	p.Compiler = defaultValue(p.Compiler, "pdflatex")
	p.Reference = defaultValue(p.Reference, "bibtex")
	p.Spell = defaultValue(p.Spell, "en_US")
	if !slices.Contains([]string{"pdflatex", "latex", "xelatex", "lualatex"}, p.Compiler) || !slices.Contains([]string{"bibtex", "biblatex"}, p.Reference) {
		return nil, errors.New("source compiler or bibliography setting is unsupported")
	}
	if err := i.mapMembers(p, src); err != nil {
		return nil, err
	}
	if err := i.readTags(ctx, p); err != nil {
		return nil, err
	}
	if err := i.readSharing(ctx, p, src); err != nil {
		return nil, err
	}
	p.UpdatedBy = p.author(i.users, sourceKey(src.UpdatedBy))
	docs, err := query[sourceDoc](ctx, i.source, "docs", bson.M{"project_id": mongoID}, "_id", "lines", "ranges", "version")
	if err != nil {
		return nil, err
	}
	byID := make(map[bson.ObjectID]sourceDoc, len(docs))
	for _, doc := range docs {
		byID[doc.ID] = doc
	}
	historyID, err := readHistoryID(src.Overleaf.History.ID)
	if err != nil {
		return nil, err
	}
	if _, numeric := parseLegacyHistoryID(historyID); numeric && i.historyDB == nil {
		return nil, errHistorySourceRequired
	}
	if err := i.flatten(p, historyID, src.Root[0], "", "", byID); err != nil {
		return nil, err
	}
	if err := p.validateTree(); err != nil {
		return nil, err
	}
	if err := i.readDiscussions(ctx, p, mongoID); err != nil {
		return nil, err
	}
	if err := i.readHistory(ctx, p, historyID); err != nil {
		return nil, err
	}
	p.Labels, err = query[sourceLabel](ctx, i.source, "projectHistoryLabels", bson.M{"project_id": mongoID}, "_id", "user_id", "version", "comment", "created_at")
	if err != nil {
		return nil, err
	}
	for _, label := range p.Labels {
		p.author(i.users, sourceKey(label.User))
		if label.Version < 0 || label.Version > p.History[len(p.History)-1].Number || label.Comment == "" || len(label.Comment) > 512 || strings.ContainsRune(label.Comment, 0) || label.Created.IsZero() {
			return nil, fmt.Errorf("invalid label %s or unavailable history version", label.ID.Hex())
		}
	}
	return p, nil
}

func defaultValue(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (i *Importer) mapMembers(p *importPlan, src sourceProject) error {
	roles := []struct {
		role string
		ids  []bson.ObjectID
	}{
		{"owner", []bson.ObjectID{src.Owner}}, {"readAndWrite", src.Editors}, {"review", src.Reviewers}, {"readOnly", src.Readers},
	}
	seen := map[bson.ObjectID]bool{}
	p.Tracking = make(map[string]bool)
	for _, role := range roles {
		for _, id := range role.ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			target := p.author(i.users, id.Hex())
			if target == "" {
				return fmt.Errorf("missing explicit account mapping for %s %s", role.role, id.Hex())
			}
			if role.role == "owner" {
				p.Owner = target
			}
			p.Members = append(p.Members, member{target, role.role, slices.Contains(src.Archived, id), slices.Contains(src.Trashed, id)})
			tracking, _ := src.Tracking.BooleanOK()
			if config, ok := src.Tracking.DocumentOK(); ok {
				tracking, _ = config.Lookup(id.Hex()).BooleanOK()
			}
			if tracking {
				p.Tracking[target] = true
			}
		}
	}
	slices.SortFunc(p.Members, func(a, b member) int { return strings.Compare(a.ID, b.ID) })
	return nil
}

func (i *Importer) flatten(p *importPlan, historyID string, current folder, parent, prefix string, docs map[bson.ObjectID]sourceDoc) error {
	folderID := sourceKey(current.Entity.ID)
	p.Tree = append(p.Tree, entry{ID: folderID, Parent: parent, Kind: "folder", Path: prefix, Name: current.Entity.Name, Created: current.Entity.ID.Timestamp()})
	for _, e := range current.Docs {
		doc, ok := docs[e.ID]
		if !ok || doc.Lines == nil || doc.Version < 0 {
			return fmt.Errorf("missing or invalid source document %s", e.ID.Hex())
		}
		body := strings.Join(doc.Lines, "\n")
		if !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
			return fmt.Errorf("invalid source document text %s", e.ID.Hex())
		}
		for _, c := range doc.Ranges.Changes {
			p.author(i.users, c.Meta.User)
		}
		for _, c := range doc.Ranges.Comments {
			p.author(i.users, c.Meta.User)
		}
		p.Tree = append(p.Tree, entry{ID: sourceKey(e.ID), Parent: folderID, Kind: "doc", Path: path.Join(prefix, e.Name), Name: e.Name, Created: e.ID.Timestamp(), Version: doc.Version, Body: body, Ranges: doc.Ranges})
	}
	for _, e := range current.Files {
		if !gitHash.MatchString(e.Hash) {
			return fmt.Errorf("attachment %s has no valid upstream Git blob hash", e.ID.Hex())
		}
		data, err := i.blob(historyID, e.Hash)
		if err != nil {
			return fmt.Errorf("read attachment %s: %w", e.ID.Hex(), err)
		}
		if e.Revision < 0 {
			return fmt.Errorf("invalid attachment revision %s", e.ID.Hex())
		}
		created := e.Created
		if created.IsZero() {
			created = e.ID.Timestamp()
		}
		fileID := sourceKey(e.ID)
		linked := mongoLinked(e.Linked)
		if linked == nil && e.Linked.Type != 0 && e.Linked.Type != bson.TypeNull {
			p.noteLinkedWarning(fileID, "invalid linked file metadata omitted")
		}
		p.Tree = append(p.Tree, entry{ID: fileID, Parent: folderID, Kind: "file", Path: path.Join(prefix, e.Name), Name: e.Name, Created: created,
			Version: e.Revision, Hash: e.Hash, Data: data, DataDigest: digest(data), Linked: i.readLinkedReference(p, fileID, linked)})
	}
	for _, f := range current.Children {
		if err := i.flatten(p, historyID, f, folderID, path.Join(prefix, f.Entity.Name), docs); err != nil {
			return err
		}
	}
	return nil
}

func (p *importPlan) validateTree() error {
	paths, ids := map[string]bool{}, map[string]string{}
	for _, e := range p.Tree {
		if !validID(e.ID) || !validName(e.Name) || paths[e.Path] || ids[e.ID] != "" {
			return fmt.Errorf("invalid or duplicate source tree entry %s", e.ID)
		}
		paths[e.Path], ids[e.ID] = true, e.Kind
	}
	for _, target := range []string{p.Root, p.Bibliography} {
		if target != "" && ids[target] != "doc" {
			return fmt.Errorf("main or bibliography document %s is missing", target)
		}
	}
	return nil
}

func validName(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && utf8.ValidString(s) && !strings.ContainsAny(s, "/\\") && strings.IndexFunc(s, unicode.IsControl) < 0
}

func digest(data []byte) string {
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func diskProjectKey(id string) string {
	if len(id) < 9 {
		id = strings.Repeat("0", 9-len(id)) + id
	}
	key := []byte(id)
	slices.Reverse(key)
	return path.Join(string(key[:3]), string(key[3:6]), string(key[6:]))
}

func (i *Importer) blob(project, hash string) ([]byte, error) {
	if !gitHash.MatchString(hash) || !validHistoryID(project) {
		return nil, errors.New("invalid upstream blob reference")
	}
	name := path.Join("history", "overleaf-project-blobs", diskProjectKey(project), hash[:2], hash[2:])
	data, err := i.readFile(name, maxFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		data, err = i.readFile(path.Join("history", "overleaf-global-blobs", hash[:2], hash[2:4], hash[4:]), maxFileBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("read upstream blob %s: %w", hash, err)
	}
	if projects.GitBlobHash(data) != hash {
		return nil, fmt.Errorf("upstream blob %s failed byte integrity check", hash)
	}
	return data, nil
}

func (i *Importer) readFile(name string, limit int64) ([]byte, error) {
	file, err := i.files.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("upstream object exceeds size limit or is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("upstream object exceeds size limit")
	}
	return data, err
}
