package texexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"math"
	"path"
	"strconv"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

func (e *Executor) SyncTeX(_ context.Context, query compilejobs.SyncQuery, syncMap []byte) (compilejobs.SyncPositions, error) {
	if len(syncMap) == 0 || len(syncMap) > maxOutputBytes {
		return compilejobs.SyncPositions{}, errors.New("invalid SyncTeX artifact")
	}
	return compilejobs.EvalSyncTeX(syncMap, query)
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
