package main

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strconv"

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
