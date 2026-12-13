package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

const (
	maxProviderRun = 2 * time.Minute
	maxModelOutput = 8 << 20
)

var (
	ErrUnavailable   = errors.New("AI gateway is unavailable")
	errBadStream     = errors.New("unexpected AI gateway response")
	errQuotaExceeded = errors.New("AI token quota exceeded")
)

type Config struct {
	Enabled          bool
	BaseURL          string
	APIKey           string
	Model            string
	ImageModel       string
	PDFModel         string
	APIMode          string
	ProxyURL         string
	MaxSteps         int
	TokenQuota       int64
	TokenQuotaPeriod string
	HTTPClient       *http.Client
	WebSearchURL     string
	WebSearchKey     string
	WebSearchDepth   string
	WebSearchResults int
	DocsMCPURL       string
	WebFetchProxyURL string
}

type Access struct {
	Allowed        bool `json:"allowed"`
	ErrorAssistant bool `json:"errorAssistant"`
}

type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
}

type Event struct {
	Type         string
	Text         string
	ToolID       string
	ToolName     string
	FinishReason string
	Input        json.RawMessage
	itemID       string
}

type Service struct {
	db       *sql.DB
	config   Config
	gateway  *modelGateway
	toolHTTP *http.Client
}

type modelGateway struct {
	chat      openai.ChatCompletionService
	responses responses.ResponseService
}

func New(db *sql.DB, cfg Config) (*Service, error) {
	if db == nil {
		return nil, errors.New("AI workbench requires PostgreSQL")
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = 20
	}
	if cfg.TokenQuotaPeriod != "week" {
		cfg.TokenQuotaPeriod = "month"
	}
	if cfg.APIMode != "responses" {
		cfg.APIMode = "chat"
	}
	s := &Service{db: db, config: cfg}
	if !cfg.Enabled || cfg.APIKey == "" || cfg.BaseURL == "" || cfg.Model == "" {
		return s, nil
	}
	baseURL, err := configuredURL(cfg.BaseURL)
	if err != nil {
		return nil, errors.New("invalid AI gateway URL")
	}
	client := &http.Client{}
	if cfg.HTTPClient != nil {
		*client = *cfg.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	toolHTTP := *client
	if cfg.ProxyURL != "" {
		proxy, err := url.Parse(cfg.ProxyURL)
		if err != nil || proxy.Hostname() == "" || (proxy.Scheme != "http" && proxy.Scheme != "https") ||
			proxy.RawQuery != "" || proxy.Fragment != "" {
			return nil, errors.New("invalid AI gateway proxy URL")
		}
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		transport, ok := base.(*http.Transport)
		if !ok {
			return nil, errors.New("AI gateway proxy requires an HTTP transport")
		}
		transport = transport.Clone()
		transport.Proxy = http.ProxyURL(proxy)
		client.Transport = transport
	}
	options := []option.RequestOption{option.WithBaseURL(baseURL), option.WithAPIKey(cfg.APIKey),
		option.WithHTTPClient(client), option.WithMaxRetries(0)}
	s.gateway = &modelGateway{
		chat:      openai.NewChatCompletionService(options...),
		responses: responses.NewResponseService(options...),
	}
	s.toolHTTP = &toolHTTP
	return s, nil
}

func configuredURL(raw string) (string, error) {
	address, err := url.Parse(raw)
	if err != nil || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || address.Fragment != "" ||
		(address.Scheme != "http" && address.Scheme != "https") {
		return "", errors.New("invalid configured HTTP URL")
	}
	return strings.TrimRight(address.String(), "/"), nil
}

func (s *Service) Configured() bool { return s != nil && s.gateway != nil }

func (s *Service) Access(ctx context.Context, userID string) (Access, error) {
	var access Access
	if s == nil || !s.config.Enabled || userID == "" {
		return access, nil
	}
	exists, err := iam.UserExists(ctx, s.db, userID)
	if err != nil || !exists {
		return Access{}, err
	}
	allowed, err := ReadUserAccess(ctx, s.db, userID)
	if err != nil {
		return Access{}, err
	}
	access.Allowed = allowed
	access.ErrorAssistant = allowed
	return access, nil
}

// ReadUserAccess returns whether AI workbench access is enabled for userID (default true).
func ReadUserAccess(ctx context.Context, q postgres.DBTX, userID string) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT coalesce((SELECT enabled FROM syntrofic_tex.user_ai_access WHERE user_id=$1), true)`, userID).Scan(&enabled)
	return enabled, err
}

// SetUserAccessTx updates user_ai_access inside tx and reports whether the setting changed.
func SetUserAccessTx(ctx context.Context, tx *sql.Tx, userID string, enabled bool) (bool, error) {
	previous, err := ReadUserAccess(ctx, tx, userID)
	if err != nil {
		return false, err
	}
	if previous == enabled {
		return false, nil
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.user_ai_access(user_id, enabled)
		VALUES ($1, $2) ON CONFLICT (user_id) DO UPDATE SET enabled = excluded.enabled`, userID, enabled)
	return err == nil, err
}

// ReadUserUsage returns recorded AI token consumption for userID in the quota window.
func ReadUserUsage(ctx context.Context, q postgres.DBTX, userID, period string, startsOn time.Time) (int64, error) {
	var used int64
	err := q.QueryRowContext(ctx, `
		SELECT tokens FROM syntrofic_tex.user_ai_usage
		 WHERE user_id=$1 AND period=$2 AND starts_on=$3`, userID, period, startsOn.Format(time.DateOnly)).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// ResetUserUsageTx deletes the token usage record for userID in the specified quota window.
func ResetUserUsageTx(ctx context.Context, tx *sql.Tx, userID, period string, startsOn time.Time) error {
	_, err := tx.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.user_ai_usage
		 WHERE user_id=$1 AND period=$2 AND starts_on=$3`, userID, period, startsOn.Format(time.DateOnly))
	return err
}

func (s *Service) Remaining(ctx context.Context, userID string) (remaining int64, reset int, enabled bool, err error) {
	if s.config.TokenQuota <= 0 {
		return 0, 0, false, nil
	}
	now := time.Now().UTC()
	from, to := quotaDates(now, s.config.TokenQuotaPeriod)
	reset = int((to.Sub(now) + time.Second - 1) / time.Second)
	var used int64
	err = s.db.QueryRowContext(ctx, `SELECT tokens FROM syntrofic_tex.user_ai_usage WHERE user_id=$1 AND period=$2 AND starts_on=$3`,
		userID, s.config.TokenQuotaPeriod, from.Format(time.DateOnly)).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return max(0, s.config.TokenQuota-used), reset, true, err
}

func quotaDates(now time.Time, period string) (time.Time, time.Time) {
	year, month, day := now.UTC().Date()
	if period == "week" {
		sinceMonday := (int(now.Weekday()) + 6) % 7
		start := time.Date(year, month, day-sinceMonday, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 0, 7)
	}
	start := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

func (s *Service) record(ctx context.Context, userID string, tokens int64) {
	if tokens <= 0 || userID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	from, _ := quotaDates(time.Now().UTC(), s.config.TokenQuotaPeriod)
	_, _ = s.db.ExecContext(ctx, `INSERT INTO syntrofic_tex.user_ai_usage (user_id, period, starts_on, tokens)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (user_id, period, starts_on) DO UPDATE
		SET tokens = least(9007199254740991, syntrofic_tex.user_ai_usage.tokens + excluded.tokens)`,
		userID, s.config.TokenQuotaPeriod, from.Format(time.DateOnly), min(tokens, 9007199254740991))
}

// StreamPrompt sends one shared gateway response and charges reported usage.
func (s *Service) StreamPrompt(ctx context.Context, userID, system, prompt string, tools []Tool, emit func(Event) error) error {
	ctx, cancel := context.WithTimeout(ctx, maxProviderRun)
	defer cancel()
	messages := []modelMessage{{role: "user", parts: []modelPart{{kind: "text", content: prompt}}}}
	return s.stream(ctx, userID, s.config.Model, system, messages, tools, emit)
}
