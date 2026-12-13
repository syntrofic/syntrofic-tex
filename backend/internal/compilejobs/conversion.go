package compilejobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	conversionQueue    = "document_conversion"
	MaxConversionBytes = 50 << 20
)

var errConversionLimit = errors.New("document conversion rate limit reached")

type ConversionInput struct {
	Format   string
	Document []byte
	Snapshot projects.Snapshot
}

type ConversionOutput struct {
	Artifact []byte
	Message  string
}

type conversionExecutor interface {
	ConvertDocument(context.Context, ConversionInput) (ConversionOutput, error)
}

type conversionArgs struct {
	ID string `json:"id"`
}

func (conversionArgs) Kind() string { return "convert_document" }

type conversionWorker struct {
	river.WorkerDefaults[conversionArgs]
	service  *Service
	executor conversionExecutor
}

func (*conversionWorker) Timeout(*river.Job[conversionArgs]) time.Duration { return 85 * time.Second }

func (w *conversionWorker) Work(ctx context.Context, job *river.Job[conversionArgs]) error {
	id := job.Args.ID
	var input ConversionInput
	var projectID sql.NullString
	var data []byte
	err := w.service.db.QueryRowContext(ctx, `
		SELECT c.format, c.project_id, c.input FROM syntrofic_tex.document_conversions c
		WHERE c.id = $1 AND c.input IS NOT NULL AND c.expires_at > CURRENT_TIMESTAMP
		  AND (c.project_id IS NULL OR EXISTS (
		    SELECT 1 FROM syntrofic_tex.project_members m
		    WHERE m.project_id = c.project_id AND m.user_id = c.user_id
		    AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)))`, id).Scan(&input.Format, &projectID, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("cannot load saved document conversion input")
	}
	if projectID.Valid {
		if err := json.Unmarshal(data, &input.Snapshot); err != nil || input.Snapshot.ProjectID != projectID.String {
			return errors.New("invalid saved project conversion input")
		}
		if err := resolveSnapshotImages(ctx, w.service.projects, &input.Snapshot); err != nil {
			return errors.New("cannot load project media for conversion")
		}
	} else {
		input.Document = data
	}
	artifact, message, err := w.service.executeConversion(ctx, w.executor, input)
	if err != nil {
		return err
	}
	if _, err := w.service.db.ExecContext(ctx, `
		UPDATE syntrofic_tex.document_conversions
		SET input = NULL, artifact = $2, failure = $3, expires_at = CURRENT_TIMESTAMP + interval '1 minute'
		WHERE id = $1 AND input IS NOT NULL`, id, artifact, message); err != nil {
		return errors.New("cannot publish converted document")
	}
	return nil
}

func (s *Service) executeConversion(ctx context.Context, executor conversionExecutor, input ConversionInput) ([]byte, string, error) {
	output, err := executor.ConvertDocument(ctx, input)
	if err != nil {
		return nil, "", errors.New("document conversion runtime unavailable")
	}
	size := len(output.Artifact)
	if size > MaxConversionBytes {
		output = ConversionOutput{Message: "The converted document is too large"}
		size = 0
	}
	if (size == 0) == (output.Message == "") {
		return nil, "", errors.New("invalid document conversion result")
	}
	message := strings.ToValidUTF8(strings.TrimSpace(output.Message), "\uFFFD")
	message = strings.ReplaceAll(message, "\x00", "")
	if size == 0 && message == "" {
		message = "Document conversion failed"
	}
	if size == 0 {
		output.Artifact = nil
	}
	for len(message) > 8192 {
		_, last := utf8.DecodeLastRuneInString(message)
		message = message[:len(message)-last]
	}
	return output.Artifact, message, nil
}

type savedConversion struct {
	ID           string
	DownloadName string
	Data         []byte
	Message      string
}

type conversionCleanupArgs struct{}

func (conversionCleanupArgs) Kind() string { return "expire_document_conversions" }

type conversionCleanupWorker struct {
	river.WorkerDefaults[conversionCleanupArgs]
	db *sql.DB
}

func (w *conversionCleanupWorker) Work(ctx context.Context, _ *river.Job[conversionCleanupArgs]) error {
	_, err := w.db.ExecContext(ctx, `DELETE FROM syntrofic_tex.document_conversions WHERE expires_at <= CURRENT_TIMESTAMP`)
	if err != nil {
		return err
	}
	_, err = w.db.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.document_conversion_limits
		WHERE window_start <= CURRENT_TIMESTAMP - interval '1 minute'`)
	return err
}

func (s *Service) consumeConversionLimit(ctx context.Context, userID, scope string, maximum int) error {
	var allowed int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.document_conversion_limits AS previous (user_id, scope, window_start, hits)
		VALUES ($1, $2, CURRENT_TIMESTAMP, 1)
		ON CONFLICT (user_id, scope) DO UPDATE SET
		  window_start = CASE WHEN previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute'
		     THEN CURRENT_TIMESTAMP ELSE previous.window_start END,
		  hits = CASE WHEN previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute'
		     THEN 1 ELSE previous.hits + 1 END
		WHERE previous.window_start <= CURRENT_TIMESTAMP - interval '1 minute' OR previous.hits < $3
		RETURNING hits`, userID, scope, maximum).Scan(&allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return errConversionLimit
	}
	return err
}

func conversionID() string {
	var value [16]byte
	rand.Read(value[:])
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:])
}

func (s *Service) startConversion(ctx context.Context, userID, projectID, format, name string, data []byte) (string, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	if projectID != "" {
		if err := lockMembership(ctx, tx, userID, projectID); err != nil {
			return "", 0, err
		}
	}
	id := conversionID()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.document_conversions (id, user_id, project_id, format, download_name, input, expires_at)
		VALUES ($1, $2, nullif($3, ''), $4, $5, $6, CURRENT_TIMESTAMP + interval '5 minutes')`, id, userID, projectID, format, name, data); err != nil {
		return "", 0, err
	}
	job, err := s.queue.InsertTx(ctx, tx, conversionArgs{ID: id}, &river.InsertOpts{Queue: conversionQueue, MaxAttempts: 1})
	if err != nil {
		return "", 0, err
	}
	return id, job.Job.ID, tx.Commit()
}

func (s *Service) convert(ctx context.Context, userID, projectID, format, name string, data []byte) (savedConversion, error) {
	ctx, cancel := context.WithTimeout(ctx, 95*time.Second)
	defer cancel()
	if aw := s.attached.Load(); aw != nil {
		if pandoc, ok := aw.exec.(conversionExecutor); ok {
			return s.convertDirect(ctx, aw, pandoc, userID, projectID, format, name, data)
		}
	}
	id, jobID, err := s.startConversion(ctx, userID, projectID, format, name, data)
	if err != nil {
		return savedConversion{}, err
	}
	if err := s.waitTool(ctx, jobID, nil); err != nil {
		s.removeConversion(ctx, id)
		return savedConversion{}, err
	}
	result, err := s.getConversion(ctx, userID, projectID, format, id)
	if projectID == "" || err != nil || result.Message != "" {
		s.removeConversion(ctx, id)
	}
	return result, err
}

func (s *Service) convertDirect(ctx context.Context, aw *attachedWorker, pandoc conversionExecutor, userID, projectID, format, name string, data []byte) (savedConversion, error) {
	input := ConversionInput{Format: format}
	if projectID != "" {
		var member bool
		if err := s.db.QueryRowContext(ctx, `SELECT syntrofic_tex.project_membership_active($1,$2)`, projectID, userID).Scan(&member); err != nil {
			return savedConversion{}, err
		}
		if !member {
			return savedConversion{}, projects.ErrForbidden
		}
		if err := json.Unmarshal(data, &input.Snapshot); err != nil || input.Snapshot.ProjectID != projectID {
			return savedConversion{}, errors.New("invalid project conversion input")
		}
		if err := resolveSnapshotImages(ctx, s.projects, &input.Snapshot); err != nil {
			return savedConversion{}, err
		}
	} else {
		input.Document = data
	}

	release, err := aw.acquire(ctx)
	if err != nil {
		return savedConversion{}, err
	}
	artifact, message, err := s.executeConversion(ctx, pandoc, input)
	release()
	if err != nil {
		return savedConversion{}, err
	}
	result := savedConversion{DownloadName: name, Data: artifact, Message: message}
	if projectID != "" && message == "" {
		id := conversionID()
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.document_conversions (id, user_id, project_id, format, download_name, artifact, failure, expires_at)
			SELECT $1, $2, $3, $4, $5, $6, '', CURRENT_TIMESTAMP + interval '1 minute'
			WHERE syntrofic_tex.project_membership_active($3,$2)`,
			id, userID, projectID, format, name, artifact); err != nil {
			return savedConversion{}, err
		}
		result.ID = id
	}
	return result, nil
}

func (s *Service) getConversion(ctx context.Context, userID, projectID, format, id string) (savedConversion, error) {
	result := savedConversion{ID: id}
	err := s.db.QueryRowContext(ctx, `
		SELECT c.download_name, c.artifact, c.failure FROM syntrofic_tex.document_conversions c
		WHERE c.id = $1 AND c.project_id IS NOT DISTINCT FROM nullif($3, '')
		  AND c.format = $4 AND c.input IS NULL AND c.expires_at > CURRENT_TIMESTAMP
		  AND ((c.project_id IS NULL AND c.user_id = $2) OR EXISTS (
		    SELECT 1 FROM syntrofic_tex.project_members m
		    WHERE m.project_id = c.project_id AND m.user_id = $2
		    AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)))`, id, userID, projectID, format).
		Scan(&result.DownloadName, &result.Data, &result.Message)
	return result, err
}

func (s *Service) removeConversion(ctx context.Context, id string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(cleanup, `DELETE FROM syntrofic_tex.document_conversions WHERE id = $1`, id)
}

func conversionDownloadName(name, extension string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, name) + extension
}
