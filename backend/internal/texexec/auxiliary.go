package texexec

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

func stageAuxiliaries(directory string, files map[string][]byte) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	cache := filepath.Join(directory, "auxiliary")
	if err := os.Mkdir(cache, 0755); err != nil {
		return nil, err
	}
	remaining := compilejobs.MaxAuxiliaryBytes
	for name, content := range files {
		if !compilejobs.IsAuxiliaryFile(name) || len(content) > remaining {
			return nil, errors.New("invalid compile auxiliary cache")
		}
		if err := os.WriteFile(filepath.Join(cache, name), content, 0644); err != nil {
			return nil, err
		}
		remaining -= len(content)
	}
	return []string{"--mount", "type=bind,source=" + cache + ",target=/auxiliary,readonly"}, nil
}
