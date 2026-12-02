package projectmcp

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type chatPageInput struct {
	Before *int64 `json:"before,omitempty" jsonschema:"Cursor from the previous page"`
}

type sendChatInput struct {
	Content string `json:"content" jsonschema:"Message to send to the project chat"`
}

func (s *Service) addChatTools(server *mcp.Server) {
	addTool(server, "list_chat_messages", "Read the latest project chat messages or an earlier page.",
		func(ctx context.Context, args chatPageInput) (any, error) {
			a := requestActor(ctx)
			return s.chat.Messages(ctx, a.UserID, a.ProjectID, args.Before)
		})
	addTool(server, "send_chat_message", "Send a live project chat message under your name.",
		func(ctx context.Context, args sendChatInput) (any, error) {
			a := requestActor(ctx)
			return "Sent.", s.chat.Send(ctx, a.UserID, a.ProjectID, args.Content)
		})
}
