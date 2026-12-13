package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

// AuditExecutor accepts any database handle capable of running ExecContext.
type AuditExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// AuditRecord represents one persisted row from syntrofic_tex.admin_audit_entries.
type AuditRecord struct {
	Operation      string
	Timestamp      time.Time
	InitiatorID    string
	InitiatorEmail string
	IPAddress      string
	Info           json.RawMessage
}

// AuditOperationCount holds the count of audit rows for one operation name.
type AuditOperationCount struct {
	Operation string
	Count     int
}

// RecordAudit writes one entry to syntrofic_tex.admin_audit_entries when db is non-nil
// and targetID is a valid 24-hex identifier.
func RecordAudit(ctx context.Context, db AuditExecutor, targetType, targetID, operation, initiatorID, initiatorEmail, ipAddress string, info any) error {
	if db == nil || !kernel.ValidObjectID(targetID) {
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

// DeleteAuditEntries deletes all audit entries targeting (targetType, targetID).
func DeleteAuditEntries(ctx context.Context, db AuditExecutor, targetType, targetID string) error {
	if db == nil {
		return nil
	}
	_, err := db.ExecContext(ctx, `DELETE FROM syntrofic_tex.admin_audit_entries WHERE target_type=$1 AND target_id=$2`, targetType, targetID)
	return err
}

const auditMatchFilter = ` FROM syntrofic_tex.admin_audit_entries
	WHERE target_type=$1 AND target_id=$2 AND ($3='' OR strpos(lower(operation),lower($3))>0 OR strpos(lower(ip_address),lower($3))>0)`

// QueryAuditCounts returns per-operation entry counts for a filtered audit target.
func QueryAuditCounts(ctx context.Context, q DBTX, targetType, targetID, search string) ([]AuditOperationCount, error) {
	rows, err := q.QueryContext(ctx, `SELECT operation,count(*)`+auditMatchFilter+` GROUP BY operation ORDER BY operation`,
		targetType, targetID, search)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var counts []AuditOperationCount
	for rows.Next() {
		var c AuditOperationCount
		if err := rows.Scan(&c.Operation, &c.Count); err != nil {
			return nil, err
		}
		counts = append(counts, c)
	}
	return counts, rows.Err()
}

// QueryAuditRows returns one ordered page of audit rows matching the filter and operation.
func QueryAuditRows(ctx context.Context, q DBTX, targetType, targetID, search, operation string, limit, offset int) ([]AuditRecord, error) {
	rows, err := q.QueryContext(ctx, `SELECT operation,timestamp,initiator_id,initiator_email,ip_address,info`+auditMatchFilter+`
		AND ($4='all' OR operation=$4) ORDER BY timestamp DESC,id DESC LIMIT $5 OFFSET $6`,
		targetType, targetID, search, operation, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var records []AuditRecord
	for rows.Next() {
		var rec AuditRecord
		var info []byte
		if err := rows.Scan(&rec.Operation, &rec.Timestamp, &rec.InitiatorID, &rec.InitiatorEmail, &rec.IPAddress, &info); err != nil {
			return nil, err
		}
		rec.Info = info
		records = append(records, rec)
	}
	return records, rows.Err()
}
