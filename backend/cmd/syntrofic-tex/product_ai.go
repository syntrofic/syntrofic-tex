package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/errorassistant"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

func newWorkbench(db *sql.DB, client *http.Client) (*workbench.Service, error) {
	var maxSteps int
	var webSearchResults int
	var tokenQuota int64
	var err error
	if steps := os.Getenv("SYNTROFIC_TEX_AI_MAX_STEPS"); steps != "" {
		maxSteps, err = strconv.Atoi(steps)
		if err != nil || maxSteps <= 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_MAX_STEPS must be a positive integer")
		}
	}
	if results := os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_MAX_RESULTS"); results != "" {
		webSearchResults, err = strconv.Atoi(results)
		if err != nil || webSearchResults <= 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_WEB_SEARCH_MAX_RESULTS must be a positive integer")
		}
	}
	if quota := os.Getenv("SYNTROFIC_TEX_AI_TOKEN_QUOTA"); quota != "" {
		tokenQuota, err = strconv.ParseInt(quota, 10, 64)
		if err != nil || tokenQuota < 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_TOKEN_QUOTA must be a nonnegative integer")
		}
	}
	return workbench.New(db, workbench.Config{
		Enabled:          os.Getenv("SYNTROFIC_TEX_AI_ENABLED") == "true",
		BaseURL:          os.Getenv("SYNTROFIC_TEX_AI_BASE_URL"),
		APIKey:           os.Getenv("SYNTROFIC_TEX_AI_API_KEY"),
		Model:            os.Getenv("SYNTROFIC_TEX_AI_MODEL"),
		ImageModel:       os.Getenv("SYNTROFIC_TEX_AI_IMAGE_MODEL"),
		PDFModel:         os.Getenv("SYNTROFIC_TEX_AI_PDF_MODEL"),
		APIMode:          os.Getenv("SYNTROFIC_TEX_AI_API_MODE"),
		ProxyURL:         os.Getenv("SYNTROFIC_TEX_AI_PROXY_URL"),
		HTTPClient:       client,
		MaxSteps:         maxSteps,
		TokenQuota:       tokenQuota,
		TokenQuotaPeriod: os.Getenv("SYNTROFIC_TEX_AI_TOKEN_QUOTA_PERIOD"),
		WebSearchURL:     os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_URL"),
		WebSearchKey:     os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_KEY"),
		WebSearchDepth:   os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_DEPTH"),
		WebSearchResults: webSearchResults,
		DocsMCPURL:       os.Getenv("SYNTROFIC_TEX_AI_DOCS_MCP_URL"),
		WebFetchProxyURL: os.Getenv("SYNTROFIC_TEX_AI_WEB_FETCH_PROXY_URL"),
	})
}

func registerErrorAssistant(router *http.ServeMux, db *sql.DB, projects *projects.Service, ai *workbench.Service) {
	errorassistant.New(projects.SnapshotForWordCount, errorassistant.Gateway{
		Configured: ai.Configured,
		Remaining:  ai.Remaining,
		AuditQuotaBreach: func(ctx context.Context, userID, email string) {
			_ = postgres.RecordAudit(ctx, db, "user", userID, "ai-quota-breach", userID, email, auth.ClientIPFromContext(ctx), map[string]string{"tool": "error-assistant"})
		},
		CanUse: func(ctx context.Context, user string) (bool, error) {
			access, err := ai.Access(ctx, user)
			return access.ErrorAssistant, err
		},
		Stream: func(ctx context.Context, user, system, prompt string, tool errorassistant.Tool, emit func(string, json.RawMessage) error) error {
			tools := []workbench.Tool{{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters}}
			return ai.StreamPrompt(ctx, user, system, prompt, tools, func(event workbench.Event) error {
				switch {
				case event.Type == "text-delta":
					return emit(event.Text, nil)
				case event.Type == "tool-call" && event.ToolName == tool.Name:
					return emit("", event.Input)
				default:
					return nil
				}
			})
		},
	}).Register(router)
}
