package auth

import "context"

// RecordEditorActivity updates the account's most recent authorized editor visit.
// Repeated visits in the same hour need no write.
func (s *Service) RecordEditorActivity(ctx context.Context) error {
	id, authenticated := UserID(ctx)
	if !authenticated {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE syntrofic_tex.users SET last_active=CURRENT_TIMESTAMP
		WHERE id=$1 AND (last_active IS NULL OR last_active<CURRENT_TIMESTAMP-interval '1 hour')`, id)
	return err
}
