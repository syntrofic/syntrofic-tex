package compilejobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

const MaxAuxiliaryBytes = 4 << 20

func IsAuxiliaryFile(name string) bool {
	switch name {
	case "output.aux", "output.bbl", "output.toc", "output.out", "output.lof", "output.lot", "output.nav", "output.snm", "output.fdb_latexmk",
		"output.idx", "output.ind", "output.gls", "output.glo", "output.bcf", "output.acn", "output.acr":
		return true
	default:
		return false
	}
}

func validAuxiliaries(files map[string][]byte) bool {
	remaining := MaxAuxiliaryBytes
	for name, content := range files {
		if !IsAuxiliaryFile(name) || len(content) > remaining {
			return false
		}
		remaining -= len(content)
	}
	return true
}

// Reuse auxiliaries across edits to TeX documents in the same tree. A
// change of toolchain, compiler options, file paths, bib files, packages or
// assets starts a clean build so earlier generated state cannot shadow them.
func auxiliaryKey(input Input) (string, error) {
	snapshot := input.Snapshot
	files := slices.Clone(snapshot.Files)
	slices.SortFunc(files, func(left, right projects.SnapshotFile) int {
		return strings.Compare(left.Path, right.Path)
	})
	type sourceFile struct {
		ID, Path, Kind string
		Image          *projects.SnapshotImage
		SHA256         string
	}
	// StopOnFirstError and FileLineErrors only change how the engine reports
	// errors, not the auxiliary state it produces, so they stay out of the
	// key: toggling them must not discard a warm auxiliary cache.
	config := struct {
		Compiler, Root, ImageName string
		Execution                 texprofiles.Execution
		Draft, Png2PDF            bool
		Files                     []sourceFile
	}{
		Compiler: snapshot.Compiler, Root: snapshot.RootDocumentPath, ImageName: snapshot.ImageName,
		Execution: input.Execution,
		Draft:     input.Draft, Png2PDF: snapshot.Png2PDF,
		Files: make([]sourceFile, 0, len(files)),
	}
	for _, file := range files {
		source := sourceFile{ID: file.ID, Path: file.Path, Kind: file.Kind, Image: file.Image}
		if file.Image == nil && (file.Kind != "doc" || !strings.EqualFold(path.Ext(file.Path), ".tex")) {
			digest := sha256.Sum256(file.Content)
			source.SHA256 = hex.EncodeToString(digest[:])
		}
		config.Files = append(config.Files, source)
	}
	hash := sha256.New()
	hash.Write([]byte("tex-auxiliary-v3\x00"))
	if err := json.NewEncoder(hash).Encode(config); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
