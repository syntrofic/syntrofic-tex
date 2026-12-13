package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
)

var auditTargetID = regexp.MustCompile(`^[0-9a-f]{24}$`)

type AuditExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func RecordAudit(ctx context.Context, db AuditExecutor, targetType, targetID, operation, initiatorID, initiatorEmail, ipAddress string, info any) error {
	if db == nil || !auditTargetID.MatchString(targetID) {
		return nil
	}
	var details []byte
	if info != nil {
		value, err := json.Marshal(info)
		if err != nil {
			return err
		}
		details = value
	}
	_, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.admin_audit_entries
		(target_type,target_id,operation,initiator_id,initiator_email,ip_address,info) VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb)`,
		targetType, targetID, operation, initiatorID, initiatorEmail, ipAddress, details)
	return err
}
