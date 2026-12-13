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

func (e *Executor) optimizePNG(ctx context.Context, config texprofiles.PNG, snapshot projects.Snapshot, directory string) ([]string, error) {
	candidates := make(map[string]pngCandidate)
	args := []string{"-c", pngConverter, "png2pdf"}
	overlay := filepath.Join(directory, "converted")
	for i, file := range snapshot.Files {
		if !strings.EqualFold(path.Ext(file.Path), ".png") || len(file.Content) < config.MinBytes {
			continue
		}
		if slow, xdpi, ydpi := inspectPNG(file.Content); slow {
			candidate := pngCandidate{path: filepath.FromSlash(file.Path), key: pngCacheKey{
				project: snapshot.ProjectID, converter: config.Image, source: sha256.Sum256(file.Content),
			}}
			if optimized := e.pngCache.get(candidate.key); optimized != nil {
				if err := writePNGConversion(overlay, candidate.path, optimized); err != nil {
					return nil, err
				}
				continue
			}
			name := fmt.Sprintf("%d.png", i)
			candidates[name] = candidate
			args = append(args, fmt.Sprintf("%s:%ddpix%ddpi", name, xdpi, ydpi))
		}
	}
	if len(candidates) > 0 {
		if err := e.convertPNGs(ctx, config, directory, overlay, candidates, args); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(overlay); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return []string{"--mount", "type=bind,source=" + overlay + ",target=/converted,readonly"}, nil
}

func (e *Executor) convertPNGs(ctx context.Context, config texprofiles.PNG, directory, overlay string, candidates map[string]pngCandidate, args []string) error {
	conversion, err := os.MkdirTemp("", "syntrofic-tex-png-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(conversion)
	input := filepath.Join(conversion, "input")
	if err := os.Mkdir(input, 0755); err != nil {
		return err
	}
	for name, candidate := range candidates {
		if err := os.Link(filepath.Join(directory, "input", candidate.path), filepath.Join(input, name)); err != nil {
			return err
		}
	}
	output, err := e.runSandboxInImage(ctx, conversion, 18*time.Second, maxInputBytes/4,
		config.Image, "65534:65534", "/bin/sh", args...)
	if err != nil || len(output) == 0 {
		return err
	}
	return e.unpackPNGConversions(output, overlay, candidates)
}

func (e *Executor) unpackPNGConversions(archive []byte, overlay string, candidates map[string]pngCandidate) error {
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
		if err := writePNGConversion(overlay, candidate.path, data); err != nil {
			return err
		}
		e.pngCache.put(candidate.key, data)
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
