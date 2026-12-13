package projectmcp

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type listCommentsInput struct {
	IncludeResolved bool `json:"includeResolved,omitempty" jsonschema:"Also list resolved comments (defaults to false)."`
}

type addCommentInput struct {
	Path    string  `json:"path" jsonschema:"Project-relative text file path such as sections/intro.tex."`
	Text    string  `json:"text" jsonschema:"The exact text to comment on."`
	Context *string `json:"context,omitempty" jsonschema:"Unique surrounding text if the selection occurs more than once."`
	Content string  `json:"content" jsonschema:"The comment."`
}

type replyCommentInput struct {
	ThreadID string `json:"threadId" jsonschema:"Thread ID returned by list_comments."`
	Content  string `json:"content" jsonschema:"The reply."`
}

type commentThreadInput struct {
	ThreadID string `json:"threadId" jsonschema:"Thread ID returned by list_comments."`
}

type editCommentInput struct {
	ThreadID  string `json:"threadId" jsonschema:"Thread ID returned by list_comments."`
	MessageID string `json:"messageId" jsonschema:"Message ID returned by list_comments."`
	Content   string `json:"content" jsonschema:"The new text of an existing message."`
}

type deleteCommentInput struct {
	ThreadID  string `json:"threadId" jsonschema:"Thread ID returned by list_comments."`
	MessageID string `json:"messageId" jsonschema:"Message ID returned by list_comments."`
}

type changeIDsInput struct {
	IDs []string `json:"ids" jsonschema:"IDs of the changes returned by list_tracked_changes."`
}

type commentMessageResult struct {
	ID        string  `json:"id"`
	Author    *string `json:"author"`
	Content   string  `json:"content"`
	Timestamp string  `json:"timestamp"`
}

type commentResult struct {
	ThreadID   string                 `json:"threadId"`
	File       *string                `json:"file"`
	Text       string                 `json:"text"`
	Resolved   bool                   `json:"resolved"`
	ResolvedBy any                    `json:"resolvedBy,omitempty"`
	Messages   []commentMessageResult `json:"messages"`
}

type changeResult struct {
	ID        string  `json:"id"`
	File      *string `json:"file"`
	Type      string  `json:"type"`
	Text      string  `json:"text"`
	Author    *string `json:"author"`
	Timestamp string  `json:"timestamp"`
}

func (s *Service) addReviewTools(server *mcp.Server) {
	addTool(server, "list_comments", "List project comments, selected text and messages. Optionally include resolved comments.", s.listReviewComments)
	addTool(server, "add_comment", "Comment on a unique piece of file text and publish it live in the editor.", s.addReviewComment)
	addTool(server, "reply_to_comment", "Reply to a project comment in the editor under the caller's name.", s.replyReviewComment)
	addTool(server, "edit_comment_message", "Edit the text of one of your own comment messages.", s.editReviewComment)
	addTool(server, "delete_comment_message", "Delete a comment message. Deleting the first message removes the thread.", s.deleteReviewComment)
	addTool(server, "resolve_comment", "Resolve a project comment.", s.resolveReviewComment(true))
	addTool(server, "reopen_comment", "Reopen a resolved project comment.", s.resolveReviewComment(false))
	addTool(server, "list_tracked_changes", "List pending tracked text insertions and deletions with their author and time.", s.listReviewChanges)
	addTool(server, "accept_tracked_changes", "Accept the selected tracked changes while keeping the current text.", s.resolveReviewChanges(false))
	addTool(server, "reject_tracked_changes", "Reject the selected tracked changes and undo their text edits.", s.resolveReviewChanges(true))
}

func (s *Service) listReviewComments(ctx context.Context, input listCommentsInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You cannot see the comments of this project")
	}
	comments, err := s.review.ProjectComments(ctx, actor.UserID, actor.ProjectID, input.IncludeResolved)
	if err != nil {
		return nil, reviewToolError(err, "You cannot see the comments of this project", "No comments are available")
	}
	result := make([]commentResult, 0, len(comments))
	for _, comment := range comments {
		item := commentResult{ThreadID: comment.ThreadID, File: reviewFile(comment.File),
			Text: comment.Text, Resolved: comment.Resolved, Messages: make([]commentMessageResult, 0, len(comment.Messages))}
		if comment.Resolved {
			var resolver *string
			if author := comment.ResolvedBy; author != nil {
				resolver = reviewAuthor(author.FirstName, author.LastName, author.Email)
			}
			item.ResolvedBy = resolver
		}
		for _, message := range comment.Messages {
			item.Messages = append(item.Messages, commentMessageResult{
				ID: message.ID, Author: reviewAuthor(message.User.FirstName, message.User.LastName, message.User.Email),
				Content: message.Content, Timestamp: reviewTimestamp(time.UnixMilli(message.Timestamp)),
			})
		}
		result = append(result, item)
	}
	return result, nil
}

func (s *Service) addReviewComment(ctx context.Context, input addCommentInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You cannot comment on this project")
	}
	id, err := s.review.AddProjectComment(ctx, actor.UserID, actor.ProjectID, input.Path, input.Text, input.Context, input.Content)
	if err != nil {
		return nil, reviewToolError(err, "You cannot comment on this project", "File not found, read_file again")
	}
	return struct {
		ThreadID string `json:"threadId"`
	}{ThreadID: id}, nil
}

func (s *Service) replyReviewComment(ctx context.Context, input replyCommentInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You cannot comment on this project")
	}
	err := s.review.ReplyProjectComment(ctx, actor.UserID, actor.ProjectID, input.ThreadID, input.Content)
	return "Replied.", reviewToolError(err, "You cannot comment on this project", "Comment not found, list_comments again")
}

func (s *Service) editReviewComment(ctx context.Context, input editCommentInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You can only edit your own messages")
	}
	err := s.review.UpdateProjectComment(ctx, actor.UserID, actor.ProjectID, input.ThreadID, input.MessageID, input.Content)
	return "Edited.", reviewToolError(err, "You can only edit your own messages", "Message not found, list_comments again")
}

func (s *Service) deleteReviewComment(ctx context.Context, input deleteCommentInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You cannot delete this comment")
	}
	wholeThread, err := s.review.DeleteProjectComment(ctx, actor.UserID, actor.ProjectID, input.ThreadID, input.MessageID)
	if err != nil {
		return nil, reviewToolError(err, "You cannot delete this comment", "Message not found, list_comments again")
	}
	if wholeThread {
		return "Deleted the comment.", nil
	}
	return "Deleted the message.", nil
}

func (s *Service) resolveReviewComment(resolved bool) func(context.Context, commentThreadInput) (any, error) {
	return func(ctx context.Context, input commentThreadInput) (any, error) {
		actor := requestActor(ctx)
		if actor.Restricted {
			return nil, errors.New("You cannot resolve or reopen this comment")
		}
		err := s.review.ResolveProjectComment(ctx, actor.UserID, actor.ProjectID, input.ThreadID, resolved)
		if err != nil {
			return nil, reviewToolError(err, "You cannot resolve or reopen this comment", "Comment not found, list_comments again")
		}
		if resolved {
			return "Resolved.", nil
		}
		return "Reopened.", nil
	}
}

func (s *Service) listReviewChanges(ctx context.Context, _ emptyInput) (any, error) {
	actor := requestActor(ctx)
	if actor.Restricted {
		return nil, errors.New("You cannot see the tracked changes of this project")
	}
	changes, err := s.review.ProjectTrackedChanges(ctx, actor.UserID, actor.ProjectID)
	if err != nil {
		return nil, reviewToolError(err, "You cannot see the tracked changes of this project", "No tracked changes are available")
	}
	result := make([]changeResult, 0, len(changes))
	for _, item := range changes {
		kind, value := "insert", item.Change.Op.Insert
		if value == nil {
			kind, value = "delete", item.Change.Op.Delete
		}
		if value != nil {
			result = append(result, changeResult{ID: item.Change.ID, File: reviewFile(item.File), Type: kind, Text: *value,
				Author:    reviewAuthor(item.Author.FirstName, item.Author.LastName, item.Author.Email),
				Timestamp: reviewTimestamp(item.Change.Metadata.At)})
		}
	}
	return result, nil
}

func (s *Service) resolveReviewChanges(reject bool) func(context.Context, changeIDsInput) (any, error) {
	return func(ctx context.Context, input changeIDsInput) (any, error) {
		actor := requestActor(ctx)
		action, done := "accept", "Accepted."
		if reject {
			action, done = "reject", "Rejected."
		}
		if actor.Restricted {
			return nil, errors.New("You cannot " + action + " tracked changes in this project")
		}
		err := s.review.ResolveProjectChanges(ctx, actor.UserID, actor.ProjectID, input.IDs, reject)
		if err != nil {
			return nil, reviewToolError(err, "You cannot "+action+" tracked changes in this project", "Tracked change not found, list_tracked_changes again")
		}
		return done, nil
	}
}

func reviewAuthor(first, last, email string) *string {
	if email == "" {
		return nil
	}
	name := strings.TrimSpace(first + " " + last)
	if name != "" {
		email = name + " <" + email + ">"
	}
	return &email
}

func reviewFile(path string) *string {
	if path == "" {
		return nil
	}
	return &path
}

func reviewTimestamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

func reviewToolError(err error, forbidden, missing string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, projects.ErrForbidden):
		return errors.New(forbidden)
	case errors.Is(err, projects.ErrNotFound):
		return errors.New(missing)
	case errors.Is(err, projects.ErrInvalid):
		return errors.New("Invalid review tool arguments")
	case errors.Is(err, annotations.ErrEmptySelection), errors.Is(err, annotations.ErrAmbiguousSelection), errors.Is(err, annotations.ErrSelectionContext):
		return err
	case errors.Is(err, anchors.ErrRange), errors.Is(err, projects.ErrConflict):
		return errors.New("Comment selection is unavailable, read_file again")
	default:
		return errors.New("Project review is unavailable")
	}
}
