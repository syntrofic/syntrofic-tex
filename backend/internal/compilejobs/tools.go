package compilejobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

func (s *Service) runTool(ctx context.Context, queue string, args river.JobArgs, output any) error {
	inserted, err := s.queue.Insert(ctx, args, &river.InsertOpts{Queue: queue, MaxAttempts: 1})
	if err != nil {
		return err
	}
	return s.waitTool(ctx, inserted.Job.ID, output)
}

func (s *Service) waitTool(ctx context.Context, id int64, output any) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		job, err := s.queue.JobGet(ctx, id)
		if err != nil {
			s.cancelTool(ctx, id)
			return err
		}
		switch job.State {
		case rivertype.JobStateCancelled, rivertype.JobStateDiscarded:
			return errors.New("sandboxed tool failed")
		case rivertype.JobStateCompleted:
			if output == nil {
				return nil
			}
			var meta struct {
				Output json.RawMessage `json:"output"`
			}
			if err := json.Unmarshal(job.Metadata, &meta); err != nil {
				return err
			}
			return json.Unmarshal(meta.Output, output)
		}
		select {
		case <-ctx.Done():
			s.cancelTool(ctx, id)
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Service) cancelTool(ctx context.Context, id int64) {
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer stop()
	_, _ = s.queue.JobCancel(cleanup, id)
}
