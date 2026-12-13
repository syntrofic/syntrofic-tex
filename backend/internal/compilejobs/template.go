package compilejobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const templatePreviewQueue = "template_preview"

// TemplateBuild reads a successful build and the immutable files used to
// produce it. A publication can keep the same source and preview even when
// the project is edited while templates are being prepared.
func (s *Service) TemplateBuild(ctx context.Context, userID, projectID, buildID string) (projects.Snapshot, []byte, error) {
	var input, pdfInline []byte
	var inputSHA, pdfSHA string
	err := s.db.QueryRowContext(ctx, `SELECT b.input, coalesce(b.input_sha256, ''), a.sha256, a.content`+readableArtifacts+
		` AND b.status = 'success' AND a.name = 'output.pdf'`, buildID, projectID, userID).
		Scan(&input, &inputSHA, &pdfSHA, &pdfInline)
	if errors.Is(err, sql.ErrNoRows) {
		return projects.Snapshot{}, nil, projects.ErrNotFound
	}
	if err != nil {
		return projects.Snapshot{}, nil, err
	}
	pdf, err := s.readArtifactBytes(ctx, pdfSHA, pdfInline)
	if err != nil {
		return projects.Snapshot{}, nil, err
	}
	if inputSHA != "" && len(input) <= 2 && s.blobs != nil {
		compressed, err := s.blobs.ReadCAS(ctx, inputSHA)
		if err != nil {
			return projects.Snapshot{}, nil, err
		}
		input, err = decompressGzip(compressed, maxInputSize)
		if err != nil {
			return projects.Snapshot{}, nil, err
		}
	}
	var captured Input
	if err := json.Unmarshal(input, &captured); err != nil || captured.Snapshot.ProjectID != projectID ||
		!bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return projects.Snapshot{}, nil, errors.New("invalid stored template build")
	}
	if err := resolveSnapshotImages(ctx, s.projects, &captured.Snapshot); err != nil {
		return projects.Snapshot{}, nil, err
	}
	return captured.Snapshot, pdf, nil
}

type templatePreviewArgs struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
	BuildID   string `json:"build_id"`
}

func (templatePreviewArgs) Kind() string { return "render_template_preview" }

type templatePreviewExecutor interface {
	RenderTemplatePreviews(context.Context, []byte) (preview, thumbnail []byte, err error)
}

type templatePreviewResult struct {
	Preview   []byte `json:"preview"`
	Thumbnail []byte `json:"thumbnail"`
}

type templatePreviewWorker struct {
	river.WorkerDefaults[templatePreviewArgs]
	service  *Service
	executor templatePreviewExecutor
}

func (*templatePreviewWorker) Timeout(*river.Job[templatePreviewArgs]) time.Duration {
	return 50 * time.Second
}

func (w *templatePreviewWorker) Work(ctx context.Context, job *river.Job[templatePreviewArgs]) error {
	args := job.Args
	preview, thumbnail, err := w.service.renderTemplatePreviewsWithExecutor(ctx, w.executor, args.UserID, args.ProjectID, args.BuildID)
	if err != nil {
		return err
	}
	return river.RecordOutput(ctx, templatePreviewResult{Preview: preview, Thumbnail: thumbnail})
}

func (s *Service) renderTemplatePreviewsWithExecutor(ctx context.Context, executor templatePreviewExecutor, userID, projectID, buildID string) ([]byte, []byte, error) {
	var pdfSHA string
	var pdfInline []byte
	err := s.db.QueryRowContext(ctx, `SELECT a.sha256, a.content`+readableArtifacts+
		` AND b.status = 'success' AND a.name = 'output.pdf'`, buildID, projectID, userID).Scan(&pdfSHA, &pdfInline)
	if err != nil {
		return nil, nil, errors.New("cannot read authorized template build")
	}
	pdf, err := s.readArtifactBytes(ctx, pdfSHA, pdfInline)
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, nil, errors.New("cannot read authorized template build")
	}
	preview, thumbnail, err := executor.RenderTemplatePreviews(ctx, pdf)
	if err != nil || len(preview) == 0 || len(thumbnail) == 0 || len(preview)+len(thumbnail) > 8<<20 {
		return nil, nil, errors.New("cannot render template preview")
	}
	return preview, thumbnail, nil
}

// RenderTemplatePreviews uses the same stored build as TemplateBuild. When an
// in-process worker is active, it renders directly under the worker semaphore
// without writing a River job row or polling PostgreSQL.
func (s *Service) RenderTemplatePreviews(ctx context.Context, userID, projectID, buildID string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if aw := s.attached.Load(); aw != nil {
		if previewer, ok := aw.exec.(templatePreviewExecutor); ok {
			release, err := aw.acquire(ctx)
			if err != nil {
				return nil, nil, err
			}
			defer release()
			return s.renderTemplatePreviewsWithExecutor(ctx, previewer, userID, projectID, buildID)
		}
	}
	var output templatePreviewResult
	err := s.runTool(ctx, templatePreviewQueue, templatePreviewArgs{
		ProjectID: projectID, UserID: userID, BuildID: buildID,
	}, &output)
	return output.Preview, output.Thumbnail, err
}
