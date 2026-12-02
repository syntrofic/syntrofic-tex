package projects

import (
	"context"
	"database/sql"
	"hash/fnv"
	"sync"
	"time"
)

type treeEvents struct {
	publish    func(context.Context, string, string, ...any)
	replaceDoc func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
	locks      [64]sync.Mutex
}

// ConfigureTreeEvents connects committed project mutations to the editor room.
// Configure it before serving project requests.
func (s *Service) ConfigureTreeEvents(publish func(context.Context, string, string, ...any)) {
	s.tree.publish = publish
}

// ConfigureUploadDocumentWriter makes editor uploads join the same CRDT
// transaction as live document edits. Configure it before serving requests.
func (s *Service) ConfigureUploadDocumentWriter(replace func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) {
	s.tree.replaceDoc = replace
}

// LockProjectEvents shares upload and WebSocket commit ordering.
func (s *Service) LockProjectEvents(projectID string) func() {
	return s.lockTree(projectID)
}

// Lock across commit and publish so one process sends dependent tree mutations
// (such as creating a parent and moving a file into it) in commit order.
func (s *Service) lockTree(projectID string) func() {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(projectID))
	lock := &s.tree.locks[hash.Sum32()%uint32(len(s.tree.locks))]
	lock.Lock()
	return lock.Unlock
}

func (s *Service) publishTree(ctx context.Context, projectID, event string, args ...any) {
	if s.tree.publish == nil {
		return
	}
	send, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.tree.publish(send, projectID, event, args...)
}

func (s *Service) publishSettings(ctx context.Context, projectID string, settings settingsRequest) {
	events := []struct {
		name  string
		value *string
	}{
		{"projectNameUpdated", settings.Name},
		{"compilerUpdated", settings.Compiler},
		{"imageNameUpdated", settings.ImageName},
		{"rootDocUpdated", settings.RootDocID},
		{"mainBibliographyDocUpdated", settings.MainBibliographyDocID},
		{"spellCheckLanguageUpdated", settings.SpellCheckLanguage},
		{"referenceFormatUpdated", settings.ReferenceFormat},
	}
	for _, event := range events {
		if event.value != nil {
			s.publishTree(ctx, projectID, event.name, *event.value)
		}
	}
	if settings.Png2PDF != nil {
		s.publishTree(ctx, projectID, "png2pdfUpdated", *settings.Png2PDF)
	}
}
