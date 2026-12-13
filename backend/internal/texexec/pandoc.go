package texexec

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

const PandocImage = "docker.io/pandoc/core:3.9@sha256:bfca0ecc070ece31b6f56ba668446ab2dc9c973047eebb57b4d0710de8b91d0b"

//go:embed pandoc.sh
var pandocScript string

func (e *Executor) CheckPandoc(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := e.docker(ctx, "image", "inspect", "--format", "{{.ID}}", "--", PandocImage); err != nil {
		return fmt.Errorf("pinned Pandoc image must be present locally: %w", err)
	}
	return nil
}

func (e *Executor) ConvertDocument(ctx context.Context, input compilejobs.ConversionInput) (compilejobs.ConversionOutput, error) {
	var zero compilejobs.ConversionOutput
	mode, mainFile := "export", ""
	switch input.Format {
	case "docx":
		mainFile = "result.docx"
	case "markdown":
		mainFile = "main.md"
	case "html":
		mainFile = "main.html"
	default:
		return zero, errors.New("invalid document conversion format")
	}
	var directory string
	var err error
	if input.Document != nil {
		if input.Format == "html" || len(input.Document) == 0 || len(input.Document) > compilejobs.MaxConversionBytes {
			return zero, errors.New("invalid input document")
		}
		mode, mainFile = "import", "main.tex"
		directory, err = os.MkdirTemp("", "syntrofic-tex-pandoc-")
		if err != nil {
			return zero, err
		}
		defer os.RemoveAll(directory)
		in := filepath.Join(directory, "input")
		if err := os.Mkdir(in, 0755); err != nil {
			return zero, err
		}
		if err := os.WriteFile(filepath.Join(in, "document"), input.Document, 0644); err != nil {
			return zero, err
		}
	} else {
		directory, err = stage(input.Snapshot)
		if err != nil {
			return zero, err
		}
		defer os.RemoveAll(directory)
	}
	output, err := e.runSandboxInImage(ctx, directory, time.Minute, compilejobs.MaxConversionBytes+(4<<20),
		PandocImage, "65534:65534", "/bin/sh", "-c", pandocScript, "syntrofic-pandoc",
		mode, input.Format, input.Snapshot.RootDocumentPath)
	switch {
	case errors.Is(err, errOutputLimit):
		return compilejobs.ConversionOutput{Message: "The converted document is too large"}, nil
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return compilejobs.ConversionOutput{Message: "Document conversion timed out"}, nil
	case err != nil:
		return zero, err
	}
	return unpackPandoc(output, mainFile, mode == "export" && input.Format == "docx")
}

func unpackPandoc(output []byte, mainFile string, singleFile bool) (compilejobs.ConversionOutput, error) {
	var result compilejobs.ConversionOutput
	reader := tar.NewReader(bytes.NewReader(output))
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	files := make(map[string]struct{})
	total := int64(0)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return compilejobs.ConversionOutput{}, err
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return compilejobs.ConversionOutput{}, errors.New("invalid entry in document conversion output")
		}
		if header.Name == "error" {
			message, err := io.ReadAll(io.LimitReader(reader, 8192))
			if err != nil || len(files) != 0 {
				return compilejobs.ConversionOutput{}, errors.New("invalid document conversion diagnostics")
			}
			if result.Message = strings.TrimSpace(string(message)); result.Message == "" {
				result.Message = "Pandoc could not convert the document"
			}
			return result, nil
		}
		name, hasPrefix := strings.CutPrefix(header.Name, "result/")
		_, duplicate := files[name]
		if !hasPrefix || !validPath(name) || duplicate || (singleFile && name != mainFile) {
			return compilejobs.ConversionOutput{}, errors.New("invalid converted document artifact")
		}
		if header.Size > compilejobs.MaxConversionBytes-total || len(files) >= 4096 {
			return compilejobs.ConversionOutput{Message: "The converted document is too large"}, nil
		}
		total += header.Size
		files[name] = struct{}{}
		if singleFile {
			result.Artifact, err = io.ReadAll(reader)
		} else {
			var entry io.Writer
			entry, err = writer.Create(name)
			if err == nil {
				_, err = io.Copy(entry, reader)
			}
		}
		if err != nil {
			return compilejobs.ConversionOutput{}, err
		}
	}
	if _, ok := files[mainFile]; !ok {
		return compilejobs.ConversionOutput{Message: "Pandoc did not produce a converted document"}, nil
	}
	if singleFile {
		return result, nil
	}
	if err := writer.Close(); err != nil {
		return compilejobs.ConversionOutput{}, err
	}
	return compilejobs.ConversionOutput{Artifact: archive.Bytes()}, nil
}
