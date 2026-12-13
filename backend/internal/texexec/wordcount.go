package texexec

import (
	"context"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (e *Executor) WordCount(_ context.Context, snapshot projects.Snapshot) (compilejobs.WordCount, error) {
	return compilejobs.EvalWordCount(snapshot)
}
