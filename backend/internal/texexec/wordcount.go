package texexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (e *Executor) WordCount(ctx context.Context, snapshot projects.Snapshot) (compilejobs.WordCount, error) {
	profile, ok := e.profiles.Resolve(snapshot.ImageName)
	if !ok {
		return compilejobs.WordCount{}, errors.New("project TeX Live image is not configured")
	}
	directory, err := stage(snapshot)
	if err != nil {
		return compilejobs.WordCount{}, err
	}
	defer os.RemoveAll(directory)
	output, err := e.runSandboxTiered(ctx, directory, 45*time.Second, 512<<10, profile.Image, profile.User, tierLightTool(),
		"/bin/sh", "-c", "cd /input && exec texcount -nocol -inc \"./$1\"", "texcount", snapshot.RootDocumentPath)
	if err != nil {
		return compilejobs.WordCount{}, err
	}
	return parseWordCount(output)
}

func parseWordCount(output []byte) (compilejobs.WordCount, error) {
	var count compilejobs.WordCount
	var messages strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "!!! ") {
			messages.WriteString(line)
			messages.WriteByte('\n')
		}
		label, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.Contains(label, "Encoding") {
			count.Encoding = value
			continue
		}
		number, err := strconv.Atoi(strings.TrimSuffix(value, ")"))
		if err != nil || number < 0 {
			continue
		}
		switch {
		case strings.Contains(label, "in text"):
			count.TextWords = number
		case strings.Contains(label, "in head"):
			count.HeadWords = number
		case strings.Contains(label, "outside"):
			count.Outside = number
		case strings.Contains(label, "of head"):
			count.Headers = number
		case strings.Contains(label, "Number of floats/tables/figures"):
			count.Elements = number
		case strings.Contains(label, "Number of math inlines"):
			count.MathInline = number
		case strings.Contains(label, "Number of math displayed"):
			count.MathDisplay = number
		case label == "(errors":
			count.Errors = number
		}
	}
	count.Messages = messages.String()
	return count, scanner.Err()
}
