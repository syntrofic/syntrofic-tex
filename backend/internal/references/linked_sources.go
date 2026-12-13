package references

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
)

const (
	LinkedURL           = "url"
	LinkedProjectFile   = "project_file"
	LinkedProjectOutput = "project_output_file"
)

var (
	errLinkRate    = errors.New("too many linked file requests")
	errLinkCompile = errors.New("the source project could not be compiled")
)

type fileSources struct {
	enabled map[string]bool
	compile *compilejobs.Service
	fetch   func(context.Context, string, int64) ([]byte, error)
}

func (s *Service) ConfigureLinkedFiles(value string, compile *compilejobs.Service, fetch func(context.Context, string, int64) ([]byte, error)) error {
	enabled := make(map[string]bool)
	for _, name := range strings.Split(value, ",") {
		switch name = strings.TrimSpace(name); name {
		case LinkedURL, LinkedProjectFile, LinkedProjectOutput:
			enabled[name] = true
		case "":
		default:
			return fmt.Errorf("unknown linked file type %q", name)
		}
	}
	if fetch == nil {
		fetch = remotefiles.Fetch
	}
	if enabled[LinkedProjectOutput] && compile == nil {
		return errors.New("linked project output requires a compile service")
	}
	s.fileSources = fileSources{enabled: enabled, compile: compile, fetch: fetch}
	return nil
}

func (s *Service) LinkedFileEnabled(name string) bool { return s.fileSources.enabled[name] }

func (s *Service) allowUserLinkedOperation(user, action string) error {
	if user == "" {
		return nil
	}
	const maxPerMinute = 120
	now := time.Now()
	key := user + ":" + action
	s.userLimitsMu.Lock()
	defer s.userLimitsMu.Unlock()
	if s.userLimits == nil {
		s.userLimits = make(map[string]userRateWindow)
	}
	if len(s.userLimits) > 2048 {
		for k, win := range s.userLimits {
			if now.Sub(win.started) >= time.Minute {
				delete(s.userLimits, k)
			}
		}
	}
	win, ok := s.userLimits[key]
	if !ok || now.Sub(win.started) >= time.Minute {
		s.userLimits[key] = userRateWindow{started: now, used: 1}
		return nil
	}
	if win.used >= maxPerMinute {
		return errLinkRate
	}
	win.used++
	s.userLimits[key] = win
	return nil
}

func (s *Service) allowLinkedOperation(ctx context.Context, user, project, action string) error {
	if err := s.allowUserLinkedOperation(user, action); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO syntrofic_tex.linked_file_limits(project_id,action)
		VALUES ($1,$2) ON CONFLICT (project_id,action) DO UPDATE SET
		used=CASE WHEN linked_file_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute' THEN 1 ELSE linked_file_limits.used+1 END,
		started_at=CASE WHEN linked_file_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute' THEN CURRENT_TIMESTAMP ELSE linked_file_limits.started_at END
		WHERE linked_file_limits.used<100 OR linked_file_limits.started_at<=CURRENT_TIMESTAMP-interval '1 minute'`, project, action)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return errLinkRate
	}
	return err
}

func (s *Service) loadLinkedFile(ctx context.Context, user string, source *projects.LinkedReference, refresh bool) ([]byte, error) {
	switch source.Provider {
	case LinkedURL:
		address := strings.TrimSpace(source.URL)
		if address == "" {
			return nil, projects.ErrInvalid
		}
		if !strings.Contains(address, "://") {
			address = "http://" + address
		}
		source.URL = address
		return s.fileSources.fetch(ctx, address, projects.MaxArchiveBytes)
	case LinkedProjectFile:
		if !projectID.MatchString(source.SourceProject) || source.SourceEntity == "" {
			return nil, projects.ErrInvalid
		}
		return s.projects.LinkedSourceFile(ctx, user, source.SourceProject, source.SourceEntity)
	case LinkedProjectOutput:
		if !projectID.MatchString(source.SourceProject) || source.SourceOutput == "" || !refresh && !projectID.MatchString(source.BuildID) {
			return nil, projects.ErrInvalid
		}
		if _, _, err := s.projects.ProjectRole(ctx, user, source.SourceProject); err != nil {
			return nil, err
		}
		if refresh {
			build, err := s.fileSources.compile.CompileProjectCached(ctx, user, source.SourceProject)
			if err != nil {
				return nil, err
			}
			if build.Status != compilejobs.StatusSuccess {
				return nil, errLinkCompile
			}
			source.BuildID = build.BuildID
		}
		body, err := s.fileSources.compile.ProjectBuildArtifact(ctx, user, source.SourceProject, source.BuildID, source.SourceOutput)
		if errors.Is(err, sql.ErrNoRows) {
			err = projects.ErrNotFound
		}
		return body, err
	default:
		return nil, projects.ErrInvalid
	}
}
