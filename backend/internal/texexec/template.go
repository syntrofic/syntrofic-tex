package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type TemplateExecutor struct {
	*Executor
	popplerImage string
}

func (e *Executor) WithTemplatePreviews(ctx context.Context, image string) (*TemplateExecutor, error) {
	digest := image
	if _, right, found := strings.Cut(image, "@"); found {
		digest = right
	}
	hash, ok := strings.CutPrefix(digest, "sha256:")
	if _, err := hex.DecodeString(hash); !ok || len(hash) != 64 || err != nil {
		return nil, errors.New("Poppler image requires an immutable image ID or digest")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := e.docker(ctx, "image", "inspect", "--format", "{{.ID}}", image); err != nil {
		return nil, fmt.Errorf("pinned Poppler image must be present locally: %w", err)
	}
	return &TemplateExecutor{Executor: e, popplerImage: image}, nil
}

const templatePreviewScript = `
set -eu
pdftocairo -f 1 -l 1 -singlefile -scale-to-x 794 -scale-to-y -1 -jpeg -jpegopt quality=90 /input/output.pdf /work/preview
pdftocairo -f 1 -l 1 -singlefile -scale-to-x 190 -scale-to-y -1 -jpeg -jpegopt quality=50 /input/output.pdf /work/thumbnail
exec tar -cf - -C /work preview.jpg thumbnail.jpg
`

func (e *TemplateExecutor) RenderTemplatePreviews(ctx context.Context, pdf []byte) (preview, thumbnail []byte, err error) {
	if len(pdf) > maxOutputBytes || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, nil, errors.New("invalid PDF input for template preview")
	}
	input := projects.Snapshot{
		RootDocumentPath: "output.pdf",
		Files:            []projects.SnapshotFile{{Path: "output.pdf", Content: pdf}},
	}
	directory, err := stage(input)
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(directory)
	archive, err := e.runSandboxInImage(ctx, directory, 30*time.Second, 8<<20,
		e.popplerImage, "65534:65534", "/bin/sh", "-c", templatePreviewScript)
	if err != nil {
		return nil, nil, err
	}
	files := map[string][]byte{}
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		name := header.Name
		if header.Typeflag != tar.TypeReg || (name != "preview.jpg" && name != "thumbnail.jpg") ||
			files[name] != nil || header.Size > 7<<20 {
			return nil, nil, errors.New("invalid template preview artifact")
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, nil, err
		}
		config, err := jpeg.DecodeConfig(bytes.NewReader(data))
		expectedWidth := 794
		if name == "thumbnail.jpg" {
			expectedWidth = 190
		}
		if err != nil || config.Width != expectedWidth || config.Height <= 0 {
			return nil, nil, errors.New("template preview is not a JPEG at the expected width")
		}
		files[name] = data
	}
	preview, thumbnail = files["preview.jpg"], files["thumbnail.jpg"]
	if preview == nil || thumbnail == nil {
		return nil, nil, errors.New("missing rendered template preview")
	}
	return preview, thumbnail, nil
}
