// Package projectmcp exposes project tools over the Model Context Protocol.
package projectmcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/chat"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitaccess"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type Config struct {
	PublicURL   string
	DownloadKey []byte
	IsAdmin     func(string) bool
	EditorOpen  func(context.Context) (bool, error)
	Projects    *projects.Service
	Documents   *collaboration.Store
	Review      *annotations.Service
	History     *history.Service
	Chat        *chat.Service
	Compile     *compilejobs.Service
}

type Service struct {
	db          *sql.DB
	tokens      *gitaccess.Service
	projects    *projects.Service
	documents   *collaboration.Store
	review      *annotations.Service
	history     *history.Service
	chat        *chat.Service
	compile     *compilejobs.Service
	publicURL   string
	downloadKey []byte
	isAdmin     func(string) bool
	editorOpen  func(context.Context) (bool, error)
	transport   http.Handler
}

type actor struct {
	UserID     string
	ProjectID  string
	Role       string
	Restricted bool
	IsAdmin    bool
	Origin     string
	service    *Service
}

type actorKey struct{}

func requestActor(ctx context.Context) actor {
	return ctx.Value(actorKey{}).(actor)
}

func New(db *sql.DB, tokens *gitaccess.Service, config Config) *Service {
	s := &Service{
		db: db, tokens: tokens, projects: config.Projects, documents: config.Documents,
		review: config.Review, history: config.History, chat: config.Chat, compile: config.Compile,
		publicURL: strings.TrimRight(config.PublicURL, "/"), downloadKey: config.DownloadKey, isAdmin: config.IsAdmin,
		editorOpen: config.EditorOpen,
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "overleaf", Version: "1.0.0"}, &mcp.ServerOptions{
		Instructions: "This server works on one project. Use edit_file and write_file for live text edits. Pull the Git clone after a series of edits. Use the Git clone for binary files or bulk changes. Keep downloaded build output outside the clone.",
	})
	s.addProjectTools(server)
	s.addFileTools(server)
	s.addChatTools(server)
	s.addReviewTools(server)
	s.addHistoryTools(server)
	s.addCompileTools(server)
	s.transport = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, CrossOriginProtection: http.NewCrossOriginProtection(),
	})
	return s
}

func (s *Service) Register(router *http.ServeMux) {
	router.HandleFunc("POST /project/{projectID}/mcp", s.serve)
	router.HandleFunc("GET /project/{projectID}/mcp", methodNotAllowed)
	router.HandleFunc("DELETE /project/{projectID}/mcp", methodNotAllowed)
	router.HandleFunc("GET /project/{projectID}/mcp/download/{token}", s.downloadOutputFile)
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	if s.editorOpen != nil {
		open, err := s.editorOpen(r.Context())
		if err != nil || !open {
			writeError(w, http.StatusServiceUnavailable, "Syntrofic TeX is currently down for maintenance.")
			return
		}
	}
	secret := ""
	if values := r.Header.Values("Authorization"); len(values) == 1 {
		if scheme, token, ok := strings.Cut(values[0], " "); ok && strings.EqualFold(scheme, "Bearer") {
			secret = token
		}
	}
	user, err := s.tokens.Authenticate(r.Context(), secret)
	if errors.Is(err, gitaccess.ErrUnauthorized) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Syntrofic TeX Git"`)
		writeError(w, http.StatusUnauthorized, "Unauthorized request: invalid token")
		return
	}
	if err != nil {
		serviceUnavailable(w, r, err)
		return
	}
	projectID := r.PathValue("projectID")
	role, restricted, err := s.projects.ProjectRole(r.Context(), user, projectID)
	if errors.Is(err, projects.ErrNotFound) || errors.Is(err, projects.ErrForbidden) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "restricted"})
		return
	}
	if err != nil {
		serviceUnavailable(w, r, err)
		return
	}
	origin := s.publicURL
	if origin == "" {
		origin = requestOrigin(r)
	}
	caller := actor{UserID: user, ProjectID: projectID, Role: role, Restricted: restricted, Origin: origin, service: s}
	if s.isAdmin != nil {
		caller.IsAdmin = s.isAdmin(user)
	}
	s.transport.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, caller)))
}

func methodNotAllowed(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Allow", "POST")
	writeError(w, http.StatusMethodNotAllowed, "Method not allowed.")
}

func requestOrigin(r *http.Request) string {
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	} else if os.Getenv("SYNTROFIC_TEX_TRUST_PROXY") == "true" {
		proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
		if strings.EqualFold(strings.TrimSpace(proto), "https") {
			scheme = "https://"
		}
	}
	host := strings.TrimSpace(r.Host)
	if host == "" || len(host) > 255 || strings.ContainsAny(host, `/\@?#`) ||
		strings.IndexFunc(host, func(ch rune) bool { return unicode.IsControl(ch) || unicode.IsSpace(ch) }) != -1 {
		return "http://localhost"
	}
	parsed, err := url.Parse(scheme + host)
	if err != nil || parsed.Host != host || parsed.User != nil || parsed.Path != "" {
		return "http://localhost"
	}
	return scheme + host
}

func serviceUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "project MCP authorization failed", "error", err)
	writeError(w, http.StatusServiceUnavailable, "Project tools are unavailable")
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32000, "message": message},
	})
}

type emptyInput struct{}

func addTool[Input any](server *mcp.Server, name, description string, handler func(context.Context, Input) (any, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, any, error) {
			if err := consumeToolRate(ctx, requestActor(ctx), name); err != nil {
				return nil, nil, err
			}
			value, err := handler(ctx, in)
			if err != nil {
				return nil, nil, err
			}
			text, ok := value.(string)
			if !ok {
				encoded, err := json.MarshalIndent(value, "", "  ")
				if err != nil {
					return nil, nil, err
				}
				text = string(encoded)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		})
}

var errRateLimited = errors.New("Rate limit reached, please try again later")

func consumeToolRate(ctx context.Context, a actor, tool string) error {
	limit, seconds := toolLimit(tool)
	result, err := a.service.db.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_mcp_limits (project_id,user_id,tool)
		VALUES ($1,$2,$3) ON CONFLICT (project_id,user_id,tool) DO UPDATE SET
			used=CASE WHEN project_mcp_limits.started_at <= CURRENT_TIMESTAMP - make_interval(secs=>$4) THEN 1 ELSE project_mcp_limits.used+1 END,
			started_at=CASE WHEN project_mcp_limits.started_at <= CURRENT_TIMESTAMP - make_interval(secs=>$4) THEN CURRENT_TIMESTAMP ELSE project_mcp_limits.started_at END
		WHERE project_mcp_limits.used<$5 OR project_mcp_limits.started_at <= CURRENT_TIMESTAMP - make_interval(secs=>$4)`,
		a.ProjectID, a.UserID, tool, seconds, limit)
	if err != nil {
		slog.ErrorContext(ctx, "project MCP rate limit failed", "tool", tool, "error", err)
		return errors.New("Project tools are unavailable")
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errRateLimited
	}
	return err
}

func toolLimit(tool string) (points, seconds int) {
	switch tool {
	case "compile":
		return 200, 600
	case "get_compile_log", "download_output_file":
		return 1000, 3600
	case "restore_project":
		return 10, 60
	case "send_chat_message":
		return 100, 60
	case "update_settings", "edit_file", "write_file", "delete_file", "move_file", "create_folder",
		"reply_to_comment", "resolve_comment", "reopen_comment", "add_comment", "edit_comment_message",
		"delete_comment_message", "accept_tracked_changes", "reject_tracked_changes", "create_version",
		"delete_version", "restore_file", "word_count":
		return 30, 60
	default:
		return 60, 60
	}
}
