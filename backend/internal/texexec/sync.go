package texexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

const syncPDF = "/input/output.pdf"

func (e *Executor) SyncTeX(ctx context.Context, query compilejobs.SyncQuery, syncMap []byte) (compilejobs.SyncPositions, error) {
	if len(syncMap) == 0 || len(syncMap) > maxOutputBytes {
		return compilejobs.SyncPositions{}, errors.New("invalid SyncTeX artifact")
	}
	var args []string
	if query.File != "" {
		if !validPath(query.File) || query.Line < 0 || query.Column < 0 {
			return compilejobs.SyncPositions{}, errors.New("invalid source position")
		}
		args = []string{"view", "-i", fmt.Sprintf("%d:%d:%s", query.Line, query.Column, query.File), "-o", syncPDF}
	} else {
		if query.Page <= 0 || !finite(query.H) || !finite(query.V) {
			return compilejobs.SyncPositions{}, errors.New("invalid PDF position")
		}
		h := strconv.FormatFloat(query.H, 'f', -1, 64)
		v := strconv.FormatFloat(query.V, 'f', -1, 64)
		args = []string{"edit", "-o", fmt.Sprintf("%d:%s:%s:%s", query.Page, h, v, syncPDF)}
	}
	directory, err := os.MkdirTemp("", "syntrofic-tex-sync-")
	if err != nil {
		return compilejobs.SyncPositions{}, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "input")
	if err := os.Mkdir(input, 0755); err != nil {
		return compilejobs.SyncPositions{}, err
	}
	if err := os.WriteFile(filepath.Join(input, "output.synctex.gz"), syncMap, 0644); err != nil {
		return compilejobs.SyncPositions{}, err
	}
	profile := e.profiles.Default()
	for _, available := range e.profiles.Profiles() {
		if available.Image == query.Execution.Image && available.User == query.Execution.User {
			profile = available
			break
		}
	}
	output, err := e.runSandboxInImage(ctx, directory, 6*time.Second, 256<<10, profile.Image, profile.User, "synctex", args...)
	if err != nil {
		return compilejobs.SyncPositions{}, err
	}
	return parseSyncOutput(output, query.File != "")
}

func parseSyncOutput(output []byte, fromCode bool) (compilejobs.SyncPositions, error) {
	var positions compilejobs.SyncPositions
	var record map[string]string
	flush := func() {
		if record == nil {
			return
		}
		if fromCode {
			page, err := strconv.Atoi(record["Page"])
			h, validH := syncNumber(record["h"])
			v, validV := syncNumber(record["v"])
			width, validWidth := syncNumber(record["W"])
			height, validHeight := syncNumber(record["H"])
			if err == nil && page > 0 && validH && validV && validWidth && validHeight {
				positions.PDF = append(positions.PDF, compilejobs.PDFPosition{
					Page: page, H: h, V: v, Width: width, Height: height,
				})
			}
		} else if file := record["Input"]; file != "" {
			file = path.Clean(strings.TrimPrefix(file, "/work/project/"))
			line, lineErr := strconv.Atoi(record["Line"])
			column, columnErr := strconv.Atoi(record["Column"])
			if validPath(file) && lineErr == nil && line > 0 && columnErr == nil {
				positions.Code = append(positions.Code, compilejobs.CodePosition{File: file, Line: line, Column: column})
			}
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		label, value, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		label = strings.TrimSpace(label)
		switch label {
		case "Output":
			flush()
			record = make(map[string]string)
		case "SyncTeX result end":
			flush()
			record = nil
		default:
			if record != nil {
				record[label] = strings.TrimSpace(value)
			}
		}
	}
	flush()
	return positions, scanner.Err()
}

func syncNumber(value string) (float64, bool) {
	number, err := strconv.ParseFloat(value, 64)
	return number, err == nil && finite(number)
}

func finite(value float64) bool {
	return !math.IsInf(value, 0) && !math.IsNaN(value)
}
