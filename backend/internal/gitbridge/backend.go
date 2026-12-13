// Package gitbridge serves private project repositories over Git smart HTTP.
package gitbridge

import (
	"context"
	"errors"
	"time"
)

var (
	ErrForbidden = errors.New("forbidden")
	ErrNotFound  = errors.New("project not found")
	ErrConflict  = errors.New("project changed; pull before pushing")
	ErrInvalid   = errors.New("invalid files")
)

// Authenticate resolves an account's Git personal access token. Return
// ErrForbidden for invalid, revoked or expired tokens.
type Authenticate func(ctx context.Context, token string) (userID string, err error)

// State identifies the Git tip and the application revision it represents.
// The empty branch is treated as main. Persisted legacy repositories can use
// master. An empty head identifies a project with no Git history yet.
type State struct {
	Head, Branch string
	Revision     int64
}

// File is an ordinary Git blob in a complete project tree.
type File struct {
	Path    string
	Content []byte
}

// HistoryCommit captures a labeled historical snapshot replayed onto an initial clone.
type HistoryCommit struct {
	Revision                int64
	Label                   string
	Files                   []File
	Updated                 time.Time
	AuthorName, AuthorEmail string
}

// Snapshot returns project files, revision and Git state from one consistent
// database view. Updated and author metadata describe the current project revision.
type Snapshot struct {
	State                   State
	Revision                int64
	Files                   []File
	History                 []HistoryCommit
	Updated                 time.Time
	AuthorName, AuthorEmail string
}

// Push carries the previously observed state, new commit ID and its complete tree.
type Push struct {
	Before State
	Head   string
	Files  []File
}

// Backend owns authorization and transaction boundaries for live project data.
type Backend interface {
	// Snapshot checks read or write permission before returning project data.
	Snapshot(ctx context.Context, projectID, userID string, write bool) (Snapshot, error)
	// RecordHead checks current read permission and atomically advances the Git
	// state from expected only when the current project revision equals next.Revision.
	RecordHead(ctx context.Context, projectID, userID string, expected, next State) error
	// Apply checks current write permission and atomically writes both the
	// project tree and Git state. Both the current project revision and the
	// previous Git state must match Push.Before. Return ErrConflict on mismatch.
	Apply(ctx context.Context, projectID, userID string, push Push) error
}
