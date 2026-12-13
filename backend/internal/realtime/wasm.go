package realtime

import (
	"context"
	"encoding/base64"
	"encoding/json"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
)

func (s *Service) joinDocument(ctx context.Context, client *peer, args []json.RawMessage) []any {
	if !s.activeSession(ctx, client) {
		return editorError("editor session expired")
	}
	var id string
	if len(args) == 0 || json.Unmarshal(args[0], &id) != nil {
		return editorError("invalid document")
	}
	document, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, id)
	if err != nil {
		return editorError("document is unavailable")
	}
	var requested struct {
		Wasm bool `json:"supportsWasmCollaboration"`
	}
	if len(args) >= 2 && args[len(args)-1][0] == '{' {
		if err := json.Unmarshal(args[len(args)-1], &requested); err != nil {
			return editorError("invalid document options")
		}
	}
	options := map[string]any{"canSkipLeaveDoc": true}
	var lines []string
	var state []byte
	version := document.Version
	if requested.Wasm {
		name := collaboration.Name(client.project, id)
		if err := s.documents.Seed(ctx, name); err != nil {
			return editorError("document state is unavailable")
		}
		version, state, err = s.documents.ReadState(ctx, name)
		if err != nil {
			return editorError("document state is unavailable")
		}
		options["wasmState"] = base64.StdEncoding.EncodeToString(state)
		options["canSkipLeaveDoc"] = false
	} else {
		if len(args) > 1 && args[1][0] != '{' {
			var requestedVersion int64
			if json.Unmarshal(args[1], &requestedVersion) != nil || (requestedVersion != -1 && requestedVersion != version) {
				return editorError("document version needs a fresh connection")
			}
		}
		lines = wireLines(document.Content)
	}
	var ranges any = map[string]any{"comments": []any{}, "changes": []any{}}
	if s.review != nil && !client.restricted {
		commentRanges, err := s.review.DocumentRanges(ctx, client.project, id, state)
		if err != nil {
			return editorError("document review ranges are unavailable")
		}
		if requested.Wasm {
			options["commentAnchors"] = commentRanges.Anchors
			options["trackedChanges"] = commentRanges.Tracked
		} else {
			for i := range commentRanges.Comments {
				op := &commentRanges.Comments[i].Op
				op.Content = wireText(op.Content)
			}
			for i := range commentRanges.Changes {
				op := &commentRanges.Changes[i].Op
				if op.Insert != nil {
					value := wireText(*op.Insert)
					op.Insert = &value
				}
				if op.Delete != nil {
					value := wireText(*op.Delete)
					op.Delete = &value
				}
			}
		}
		ranges = commentRanges
	}
	s.mu.Lock()
	if requested.Wasm {
		client.wasmDocs[id] = true
	} else {
		delete(client.wasmDocs, id)
	}
	s.mu.Unlock()
	return []any{nil, lines, version, []any{}, ranges, "sharejs-text-ot", options}
}

func (s *Service) isWasmPeer(client *peer, document string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return client.wasmDocs[document]
}

func (s *Service) applyWasm(ctx context.Context, client *peer, args []json.RawMessage) []any {
	if !s.activeSession(ctx, client) {
		return editorError("editor session expired")
	}
	var document string
	var encoded string
	var mode collaboration.EditorUpdateMode
	if (len(args) != 2 && len(args) != 3) || json.Unmarshal(args[0], &document) != nil || json.Unmarshal(args[1], &encoded) != nil ||
		(len(args) == 3 && json.Unmarshal(args[2], &mode) != nil) ||
		!s.isWasmPeer(client, document) {
		return editorError("invalid document update")
	}
	update, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(update) > 8<<20 {
		return editorError("invalid document update")
	}
	unlock := s.projects.LockProjectEvents(client.project)
	defer unlock()
	result, err := s.documents.CommitEditorUpdate(ctx, collaboration.Name(client.project, document), client.user.ID, update, mode)
	if err != nil {
		return editorError("document update was not saved")
	}
	if result.Changed || len(result.Update) > 0 {
		s.publishWasm(ctx, client, document, update, result)
	}
	s.sendTrackedChanges(ctx, client, document, result)
	return []any{nil, result.Version}
}

func (s *Service) publishWasm(ctx context.Context, client *peer, document string, update []byte, result collaboration.CommitResult) {
	rawAuthor := client.authorID()
	var legacy []textops.Operation
	if result.Changed {
		legacy = textops.Replacement(result.Before, result.After)
	}
	changed := result.Changed
	s.deliverWasmOps(ctx, client.project, client.id, rawAuthor, document, update, result, legacy, false)
	s.publishCluster(ctx, "wasm", client.project, client.id, rawAuthor, "", false, clusterWasmPayload{
		Document:       document,
		Changed:        &changed,
		UpdateB64:      base64.StdEncoding.EncodeToString(update),
		Operations:     legacy,
		Version:        result.Version,
		Tracked:        result.Tracked,
		TrackedChanged: result.TrackedChanged,
	})
}

func (s *Service) deliverWasm(ctx context.Context, projectID, sourceID, rawAuthor, document string, update []byte, result collaboration.CommitResult, remote bool) {
	if !result.Changed && len(result.Update) == 0 && result.Before != result.After {
		result.Changed = true
	}
	s.deliverWasmOps(ctx, projectID, sourceID, rawAuthor, document, update, result, nil, remote)
}

func (s *Service) deliverWasmOps(ctx context.Context, projectID, sourceID, rawAuthor, document string, update []byte, result collaboration.CommitResult, legacy []textops.Operation, remote bool) {
	for _, other := range s.roomPeers(projectID) {
		if !remote && other.id == sourceID {
			continue
		}
		if !s.activeSession(ctx, other) {
			continue
		}
		if _, err := s.projects.ReadDocument(ctx, other.user.ID, other.project, document); err != nil {
			continue
		}
		author := other.visibleAuthor(rawAuthor)
		if s.isWasmPeer(other, document) {
			s.sendWasmUpdate(ctx, other, document, result.Version, update, author)
		} else if result.Changed {
			if legacy == nil {
				legacy = textops.Replacement(result.Before, result.After)
			}
			_ = sendEvent(ctx, other.socket, "otUpdateApplied", map[string]any{
				"v": result.Version - 1, "doc": document, "op": legacy,
				"meta": map[string]string{"source": sourceID, "user_id": author},
			})
		}
		s.sendTrackedChanges(ctx, other, document, result)
	}
}

func (s *Service) sendWasmUpdate(ctx context.Context, client *peer, document string, version int64, update []byte, user string) {
	_ = sendEvent(ctx, client.socket, "wasmUpdateApplied", document, version, base64.StdEncoding.EncodeToString(update), user)
}
