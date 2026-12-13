package projects

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
)

type SnapshotFile struct {
	ID      string
	Path    string
	Kind    string
	Version int64
	Content []byte
	Image   *SnapshotImage `json:"image,omitempty"`
}

type SnapshotImage struct {
	ObjectID string `json:"object_id,omitempty"`
	Builtin  string `json:"builtin,omitempty"`
	SHA256   string `json:"sha256"`
	Size     int    `json:"size"`
}

// Size returns the exact content size, including when only an immutable image
// reference is retained in a queued compile snapshot.
func (f SnapshotFile) Size() int {
	if f.Image != nil {
		return f.Image.Size
	}
	return len(f.Content)
}

type Snapshot struct {
	ProjectID          string
	Name               string
	Revision           int64
	RootDocumentPath   string
	SpellCheckLanguage string
	Folders            []string
	Compiler           string
	ImageName          string
	Png2PDF            bool
	Files              []SnapshotFile

	// Captured for compile submission, which persists its timeout separately.
	CompileTimeoutSeconds int `json:"-"`
}

// Snapshot reads an authorized project's complete set of files in one PostgreSQL snapshot.
// Paths are relative to the compile root. The revision and document versions identify the exact input read.
func (s *Service) Snapshot(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotAll)
}

// SnapshotForCompile retains a verified image reference with a size and SHA-256.
// The worker resolves image bytes in memory immediately before writing them to
// its temporary build directory.
func (s *Service) SnapshotForCompile(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotReferences)
}

// SnapshotForWordCount reads the confirmed source files without retrieving attachments.
func (s *Service) SnapshotForWordCount(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotText)
}

type snapshotMode int

const (
	snapshotAll snapshotMode = iota
	snapshotReferences
	snapshotText
)

func (s *Service) snapshot(ctx context.Context, userID, projectID string, mode snapshotMode) (Snapshot, error) {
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
		Png2PDF: p.png2pdf, SpellCheckLanguage: p.spellCheckLanguage, Files: []SnapshotFile{},
	}
	if mode == snapshotReferences {
		features, err := accountfeatures.ForUser(ctx, tx, p.owner.ID, s.compile.CompileTimeoutSeconds())
		if err != nil {
			return Snapshot{}, err
		}
		out.CompileTimeoutSeconds = features.CompileTimeout
	}
	if mode != snapshotText {
		out.Folders = snapshotFolders(rootID, children)
	}
	for _, file := range walkEntries(rootID, children) {
		if mode == snapshotText && file.kind != "doc" {
			continue
		}
		content := []byte(file.body)
		if file.kind == "file" {
			content, err = s.attachmentBytes(ctx, file.entry)
			if err != nil {
				return Snapshot{}, err
			}
		}
		if file.id == p.rootDocID {
			out.RootDocumentPath = file.path
		}
		item := SnapshotFile{ID: file.id, Path: file.path, Kind: file.kind, Version: file.version, Content: content}
		bundledImage := file.kind == "file" && file.asset != uploadedAsset
		if mode == snapshotReferences && (file.imageObjectID != "" || bundledImage) {
			digest := sha256.Sum256(content)
			item.Image = &SnapshotImage{ObjectID: file.imageObjectID, SHA256: hex.EncodeToString(digest[:]), Size: len(content)}
			if bundledImage {
				item.Image.Builtin = file.asset
			}
			item.Content = nil
		}
		out.Files = append(out.Files, item)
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
