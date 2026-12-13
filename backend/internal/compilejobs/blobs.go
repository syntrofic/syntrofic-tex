package compilejobs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func docPathsFromSnapshot(snap projects.Snapshot) []string {
	paths := make([]string, 0, len(snap.Files))
	for _, file := range snap.Files {
		if file.Kind == "doc" {
			paths = append(paths, file.Path)
		}
	}
	return paths
}

func compressGzip(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decompressGzip(compressed []byte, maxBytes int64) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	data, err := io.ReadAll(io.LimitReader(gr, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, errors.New("compressed payload exceeds limit")
	}
	return data, nil
}

func packAuxTarGz(files map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		content := files[name]
		hdr := &tar.Header{
			Name:    name,
			Mode:    0o644,
			Size:    int64(len(content)),
			ModTime: time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func unpackAuxTarGz(compressed []byte) (map[string][]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	tr := tar.NewReader(io.LimitReader(gr, maxOutputSize+1))
	files := make(map[string][]byte)
	total := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		if hdr.Size < 0 || hdr.Size > int64(maxOutputSize-total) {
			return nil, errors.New("auxiliary archive exceeds size limit")
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size+1))
		if err != nil || int64(len(data)) != hdr.Size {
			return nil, errors.New("corrupt auxiliary archive entry")
		}
		total += len(data)
		files[hdr.Name] = data
	}
	if !validAuxiliaries(files) {
		return nil, errors.New("invalid auxiliary archive")
	}
	return files, nil
}

func (s *Service) readArtifactBytes(ctx context.Context, sha256Hex string, inline []byte) ([]byte, error) {
	if len(inline) > 0 {
		return inline, nil
	}
	if sha256Hex == "" || s.blobs == nil {
		return nil, errors.New("missing artifact content")
	}
	return s.blobs.ReadCAS(ctx, sha256Hex)
}

func (s *Service) openArtifactReadSeeker(ctx context.Context, sha256Hex string, hasInline bool) (io.ReadSeekCloser, int64, bool, error) {
	if hasInline || sha256Hex == "" || s.blobs == nil {
		return nil, 0, false, nil
	}
	return s.blobs.OpenReadSeeker(ctx, sha256Hex)
}
