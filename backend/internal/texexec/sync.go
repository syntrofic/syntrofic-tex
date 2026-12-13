package texexec

import (
	"context"
	"errors"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
)

func (e *Executor) SyncTeX(_ context.Context, query compilejobs.SyncQuery, syncMap []byte) (compilejobs.SyncPositions, error) {
	if len(syncMap) == 0 || len(syncMap) > maxOutputBytes {
		return compilejobs.SyncPositions{}, errors.New("invalid SyncTeX artifact")
	}
	return compilejobs.EvalSyncTeX(syncMap, query)
}
