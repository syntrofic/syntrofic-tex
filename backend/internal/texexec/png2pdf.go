package texexec

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const pngConverter = `
set -eu
cd /work
for candidate; do
  source=${candidate%%:*}
  size=${candidate#*:}
  output="$source.pdf"
  if ! img2pdf --engine internal --nodate --rotation none --first-frame-only \
      --imgsize "$size" "/input/$source" -o "$output" >/dev/null 2>&1; then
    rm -f -- "$output"
  fi
done
set -- *.pdf
if [ ! -f "$1" ]; then exit 0; fi
exec tar -cf - "$@"
`

type pngCandidate struct {
	path string
	key  pngCacheKey
}

type pngPlan struct {
	cached   map[string]pngCacheKey
	fallback map[string][]byte
}

func (p *pngPlan) lookup(cache *pngCache, filePath string) ([]byte, bool) {
	if p == nil {
		return nil, false
	}
	if raw, ok := p.fallback[filePath]; ok {
		return raw, true
	}
	if key, ok := p.cached[filePath]; ok {
		if raw := cache.get(key); raw != nil {
			return raw, true
		}
	}
	return nil, false
}

func (e *Executor) preparePNGOverlays(
	ctx context.Context,
	config texprofiles.PNG,
	snapshot projects.Snapshot,
	resolve func(context.Context, projects.SnapshotFile) ([]byte, error),
) (*pngPlan, error) {
	plan := &pngPlan{
		cached:   make(map[string]pngCacheKey),
		fallback: make(map[string][]byte),
	}
	candidates := make(map[string]pngCandidate)
	args := []string{"-c", pngConverter, "png2pdf"}
	var conversionDir, inputDir string
	defer func() {
		if conversionDir != "" {
			_ = os.RemoveAll(conversionDir)
		}
	}()

	for i, file := range snapshot.Files {
		if !strings.EqualFold(path.Ext(file.Path), ".png") {
			continue
		}
		content, err := resolveSnapshotFile(ctx, file, resolve)
		if err != nil {
			return nil, err
		}
		if len(content) < config.MinBytes {
			continue
		}
		if slow, xdpi, ydpi := inspectPNG(content); slow {
			key := pngCacheKey{
				project: snapshot.ProjectID, converter: config.Image, source: sha256.Sum256(content),
			}
			if e.pngCache.has(key) {
				plan.cached[file.Path] = key
				continue
			}
			if conversionDir == "" {
				conversionDir, err = os.MkdirTemp("", "syntrofic-tex-png-")
				if err != nil {
					return nil, err
				}
				inputDir = filepath.Join(conversionDir, "input")
				if err := os.Mkdir(inputDir, 0755); err != nil {
					return nil, err
				}
			}
			name := fmt.Sprintf("%d.png", i)
			if err := os.WriteFile(filepath.Join(inputDir, name), content, 0644); err != nil {
				return nil, err
			}
			candidates[name] = pngCandidate{path: file.Path, key: key}
			args = append(args, fmt.Sprintf("%s:%ddpix%ddpi", name, xdpi, ydpi))
		}
	}
	if len(candidates) > 0 {
		output, err := e.runSandboxTiered(ctx, conversionDir, 18*time.Second, maxInputBytes/4,
			config.Image, "65534:65534", tierLightTool(), "/bin/sh", args...)
		if err != nil {
			return nil, err
		}
		if len(output) > 0 {
			err = readPNGArchive(output, candidates, func(candidate pngCandidate, data []byte) error {
				e.pngCache.put(candidate.key, data)
				if e.pngCache.has(candidate.key) {
					plan.cached[candidate.path] = candidate.key
				} else {
					plan.fallback[candidate.path] = data
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	if len(plan.cached) == 0 && len(plan.fallback) == 0 {
		return nil, nil
	}
	return plan, nil
}

func (e *Executor) unpackPNGConversions(archive []byte, overlay string, candidates map[string]pngCandidate) error {
	return readPNGArchive(archive, candidates, func(candidate pngCandidate, data []byte) error {
		if err := writePNGConversion(overlay, candidate.path, data); err != nil {
			return err
		}
		e.pngCache.put(candidate.key, data)
		return nil
	})
}

func readPNGArchive(archive []byte, candidates map[string]pngCandidate, onFile func(candidate pngCandidate, data []byte) error) error {
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name, ok := strings.CutSuffix(header.Name, ".pdf")
		candidate, known := candidates[name]
		if !ok || !known || header.Typeflag != tar.TypeReg || header.Size < 5 || header.Size > int64(len(archive)) {
			return errors.New("invalid PNG converter output")
		}
		delete(candidates, name)
		data, err := io.ReadAll(reader)
		if err != nil || !bytes.HasPrefix(data, []byte("%PDF-")) {
			return errors.New("PNG conversion did not produce a PDF")
		}
		if err := onFile(candidate, data); err != nil {
			return err
		}
	}
}

func writePNGConversion(overlay, target string, data []byte) error {
	filename := filepath.Join(overlay, target)
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filename, data, 0644); err != nil {
		return err
	}
	stamp := stagedFileTime.Add(time.Duration(crc32.ChecksumIEEE(data)%86400) * time.Second)
	return os.Chtimes(filename, stamp, stamp)
}

// Identify PNGs that won't use pdfTeX's compressed-data copy path. Reading the
// container headers keeps pixel decompression inside the sandbox.
func inspectPNG(data []byte) (slow bool, xdpi, ydpi int) {
	if len(data) < 33 || string(data[:8]) != "\x89PNG\r\n\x1a\n" ||
		binary.BigEndian.Uint32(data[8:12]) != 13 || string(data[12:16]) != "IHDR" {
		return false, 0, 0
	}
	colorType, interlaced := data[25], data[28]
	slow = colorType == 3 || colorType == 4 || colorType == 6 || interlaced != 0
	xdpi, ydpi = 72, 72
	for data = data[33:]; len(data) >= 12; {
		size := binary.BigEndian.Uint32(data[:4])
		if uint64(size) > uint64(len(data)-12) {
			break
		}
		switch string(data[4:8]) {
		case "tRNS":
			slow = true
		case "pHYs":
			if size == 9 && data[16] == 1 {
				x := int(math.Round(float64(binary.BigEndian.Uint32(data[8:12])) * 0.0254))
				y := int(math.Round(float64(binary.BigEndian.Uint32(data[12:16])) * 0.0254))
				if x > 0 && y > 0 && x <= 65535 && y <= 65535 {
					xdpi, ydpi = x, y
				}
			}
		case "IDAT":
			return slow, xdpi, ydpi
		}
		data = data[12+int(size):]
	}
	return false, 0, 0
}
