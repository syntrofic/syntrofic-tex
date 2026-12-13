package chat

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const pageSize = 50

type MessageSummary struct {
	Author    *string `json:"author"`
	Content   string  `json:"content"`
	Timestamp string  `json:"timestamp"`
}

type MessagePage struct {
	Messages []MessageSummary `json:"messages"`
	Before   *int64           `json:"before"`
}

func (s *Service) Messages(ctx context.Context, userID, projectID string, before *int64) (MessagePage, error) {
	if before != nil && *before < 0 {
		return MessagePage{}, projects.ErrInvalid
	}
	result, err := s.transaction(ctx, access{project: projectID, user: userID}, false, func(tx *sql.Tx, _ access) (chatResponse, error) {
		messages, err := readMessages(ctx, tx, projectID, pageSize, before)
		return chatResponse{messages: messages}, err
	})
	if err != nil {
		return MessagePage{}, err
	}
	page := MessagePage{Messages: make([]MessageSummary, 0, len(result.messages))}
	for _, msg := range result.messages {
		value := MessageSummary{Content: msg.Content, Timestamp: time.UnixMilli(msg.Timestamp).UTC().Format("2006-01-02T15:04:05.000Z")}
		if email := msg.User.Email; email != "" {
			person := email
			if name := strings.TrimSpace(msg.User.FirstName + " " + msg.User.LastName); name != "" {
				person = name + " <" + email + ">"
			}
			value.Author = &person
		}
		page.Messages = append(page.Messages, value)
	}
	if len(result.messages) == pageSize {
		page.Before = &result.messages[pageSize-1].Timestamp
	}
	return page, nil
}

func (s *Service) Send(ctx context.Context, userID, projectID, content string) error {
	if !validContent(content) {
		return projects.ErrInvalid
	}
	a := access{project: projectID, user: userID}
	result, err := s.transaction(ctx, a, true, func(tx *sql.Tx, locked access) (chatResponse, error) {
		return sendMessage(ctx, tx, locked, chatInput{Content: content})
	})
	if err == nil {
		s.publishMessage(ctx, projectID, result)
	}
	return err
}

func (s *Service) publishMessage(ctx context.Context, projectID string, result chatResponse) {
	if s.publish == nil {
		return
	}
	// The database commit may have completed just before the client cancelled.
	send, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.publish(send, projectID, result.event, result.payload)
}
