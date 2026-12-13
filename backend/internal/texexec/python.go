package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

//go:embed python_runner.py
var pythonScript string

const (
	PythonImage         = "quay.io/jupyter/scipy-notebook:python-3.13.14@sha256:85973d03f05c14f4da9c07b65e1eb24e05c4fa2cc40bf1092bcd18a7ea086945"
	pythonDuration      = 45 * time.Second
	pythonArchiveBytes  = 102 << 20
	pythonOutputBytes   = 100 << 20
	pythonOneFileBytes  = 50 << 20
	maxPythonFrameBytes = 128 << 10
)

var pythonImageReference = regexp.MustCompile(`^(?:[a-zA-Z0-9][a-zA-Z0-9_./:-]*@)?sha256:[a-f0-9]{64}$`)

// CheckPython selects only a locally installed, immutable Python image.
// The default is a pinned upstream Scientific Python stack. The worker runs
// the interpreter directly, without starting Jupyter or loading extensions.
func (e *Executor) CheckPython(ctx context.Context, image string) error {
	if image == "" {
		image = PythonImage
	}
	if !pythonImageReference.MatchString(image) {
		return errors.New("Python image must be pinned by SHA-256 digest")
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := e.api().imageExists(probe, image); err != nil {
		return fmt.Errorf("pinned Python image must be present locally: %w", err)
	}
	e.pythonImage = image
	return nil
}

func (e *Executor) RunPython(ctx context.Context, input compilejobs.PythonInput, publish func(compilejobs.PythonLine) error) (compilejobs.PythonResult, error) {
	if !validPath(input.Script) || !strings.HasSuffix(strings.ToLower(input.Script), ".py") {
		return compilejobs.PythonResult{}, errors.New("invalid Python script path")
	}
	// Copy the snapshot value and set the root so staging validates that
	// the exact selected script is inside the mounted project.
	snapshot := input.Snapshot
	snapshot.RootDocumentPath = input.Script
	directory, err := stage(snapshot)
	if err != nil {
		return compilejobs.PythonResult{}, err
	}
	defer os.RemoveAll(directory)
	image, user := e.pythonImage, "65532:65532"
	if image == "" {
		image = PythonImage
	}
	if image == Image {
		user = "tex"
	}
	logs := &pythonLogStream{publish: publish}
	output, err := e.runSandboxCustom(ctx, directory, pythonDuration, pythonArchiveBytes, image, user, tierPythonTool(), logs,
		sandboxExtra{
			tmpfs: map[string]string{"/project": "rw,nosuid,nodev,noexec,size=192m,mode=1777"},
			env:   []string{"HOME=/tmp"},
		},
		"python3", "-I", "-u", "-B", "-c", pythonScript, input.Script)
	if err != nil {
		return compilejobs.PythonResult{}, err
	}
	if logs.err != nil {
		return compilejobs.PythonResult{}, logs.err
	}
	return readPythonResult(output)
}

type pythonLogStream struct {
	pending []byte
	discard bool
	publish func(compilejobs.PythonLine) error
	err     error
}

func (s *pythonLogStream) Write(raw []byte) (int, error) {
	n := len(raw)
	for len(raw) > 0 {
		line, tail, ended := bytes.Cut(raw, []byte{'\n'})
		if len(line)+len(s.pending) > maxPythonFrameBytes {
			s.pending = s.pending[:0]
			s.discard = true
		}
		if !s.discard {
			s.pending = append(s.pending, line...)
		}
		if !ended {
			break
		}
		if !s.discard && s.publish != nil && s.err == nil {
			var event compilejobs.PythonLine
			if json.Unmarshal(s.pending, &event) == nil {
				s.err = s.publish(event)
			}
		}
		s.pending = s.pending[:0]
		s.discard = false
		raw = tail
	}
	return n, nil
}

func readPythonResult(data []byte) (compilejobs.PythonResult, error) {
	var result compilejobs.PythonResult
	archive := tar.NewReader(bytes.NewReader(data))
	first, err := archive.Next()
	if err != nil || first.Name != "result.json" || first.Typeflag != tar.TypeReg ||
		first.Size <= 0 || first.Size > 1<<20 {
		return result, errors.New("invalid Python result")
	}
	var metadata struct {
		Status    string   `json:"status"`
		ErrorType string   `json:"errorType"`
		Imports   []string `json:"imports"`
		Paths     []string `json:"paths"`
	}
	if err := json.NewDecoder(archive).Decode(&metadata); err != nil {
		return result, errors.New("invalid Python result metadata")
	}
	if metadata.Status != compilejobs.StatusSuccess && metadata.Status != compilejobs.StatusFailure {
		return result, errors.New("invalid Python result status")
	}
	if len(metadata.Paths) > 50 || (metadata.Status != compilejobs.StatusSuccess && len(metadata.Paths) != 0) {
		return result, errors.New("invalid Python result files")
	}
	result.Status, result.ErrorType, result.Imports = metadata.Status, metadata.ErrorType, metadata.Imports
	total := 0
	for number, name := range metadata.Paths {
		output, err := archive.Next()
		if err != nil || output.Name != "outputs/"+strconv.Itoa(number) || output.Typeflag != tar.TypeReg ||
			output.Size < 0 || output.Size > pythonOneFileBytes || output.Size > int64(pythonOutputBytes-total) ||
			!validPath(name) {
			return compilejobs.PythonResult{}, errors.New("invalid generated Python file")
		}
		body, err := io.ReadAll(archive)
		if err != nil {
			return compilejobs.PythonResult{}, errors.New("cannot read generated Python file")
		}
		total += len(body)
		result.Files = append(result.Files, compilejobs.PythonFile{Path: name, Content: body})
	}
	if _, err := archive.Next(); !errors.Is(err, io.EOF) {
		return compilejobs.PythonResult{}, errors.New("unexpected Python output files")
	}
	return result, nil
}
