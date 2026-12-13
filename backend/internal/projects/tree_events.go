package projects

import (
	"context"
	"database/sql"
	"sync"
	"time"
)

type projectEventLock struct {
	mu   sync.Mutex
	refs int
}

type treeEvents struct {
	publish    func(context.Context, string, string, ...any)
	replaceDoc func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
	mu         sync.Mutex
	locks      map[string]*projectEventLock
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
// (such as creating a parent and moving a file into it) in commit order,
// isolated per projectID so unrelated projects never contend.
func (s *Service) lockTree(projectID string) func() {
	s.tree.mu.Lock()
	if s.tree.locks == nil {
		s.tree.locks = make(map[string]*projectEventLock)
	}
	entry := s.tree.locks[projectID]
	if entry == nil {
		entry = &projectEventLock{}
		s.tree.locks[projectID] = entry
	}
	entry.refs++
	s.tree.mu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			s.tree.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(s.tree.locks, projectID)
			}
			s.tree.mu.Unlock()
		})
	}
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
