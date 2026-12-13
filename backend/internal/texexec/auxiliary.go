package texexec

import (
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

func validateAuxiliaries(files map[string][]byte) error {
	if len(files) == 0 {
		return nil
	}
	remaining := compilejobs.MaxAuxiliaryBytes
	for name, content := range files {
		if !compilejobs.IsAuxiliaryFile(name) || len(content) > remaining {
			return errors.New("invalid compile auxiliary cache")
		}
		remaining -= len(content)
	}
	return nil
}
