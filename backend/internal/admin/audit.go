package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
)

type AuditQuery struct {
	Paging
	Operation string `json:"operation"`
}

type AuditEntry struct {
	Operation      string          `json:"operation"`
	Timestamp      time.Time       `json:"timestamp"`
	InitiatorID    string          `json:"initiatorId"`
	InitiatorEmail string          `json:"initiatorEmail"`
	Info           json.RawMessage `json:"info,omitempty"`
}

type OperationCount struct {
	Operation string `json:"operation"`
	Count     int    `json:"count"`
}

type AuditCounts struct {
	All        int              `json:"all"`
	Operations []OperationCount `json:"operations"`
}

type AuditResult struct {
	Query   AuditQuery   `json:"query"`
	Total   int          `json:"total"`
	Page    int          `json:"page"`
	Counts  AuditCounts  `json:"counts"`
	Entries []AuditEntry `json:"entries"`
}

func auditAction(ctx context.Context, tx *sql.Tx, actor auth.User, targetType, targetID, operation string, info any) error {
	var details []byte
	if info != nil {
		value, err := json.Marshal(info)
		if err != nil {
			return err
		}
		details = value
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.admin_audit_entries
		(target_type,target_id,operation,initiator_id,initiator_email,info) VALUES ($1,$2,$3,$4,$5,$6::jsonb)`,
		targetType, targetID, operation, actor.ID, actor.Email, details)
	return err
}

func (s *Service) auditList(ctx context.Context, values url.Values, targetType, targetID string) (AuditResult, error) {
	result := AuditResult{Entries: []AuditEntry{}, Counts: AuditCounts{Operations: []OperationCount{}}}
	if !localID.MatchString(targetID) {
		return result, ErrNotFound
	}
	query := AuditQuery{Paging: readPaging(values), Operation: values.Get("operation")}
	if query.Operation == "" || len(query.Operation) > 200 || strings.ContainsRune(query.Operation, 0) {
		query.Operation = "all"
	}
	result.Query = query
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	const matches = ` FROM syntrofic_tex.admin_audit_entries
		WHERE target_type=$1 AND target_id=$2 AND ($3='' OR strpos(lower(operation),lower($3))>0)`
	args := []any{targetType, targetID, strings.Join(strings.Fields(query.Search), "-")}
	rows, err := tx.QueryContext(ctx, `SELECT operation,count(*)`+matches+` GROUP BY operation ORDER BY operation`, args...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var operation OperationCount
		if err := rows.Scan(&operation.Operation, &operation.Count); err != nil {
			return result, err
		}
		result.Counts.Operations = append(result.Counts.Operations, operation)
		result.Counts.All += operation.Count
		if query.Operation == "all" || query.Operation == operation.Operation {
			result.Total += operation.Count
		}
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	var offset int
	result.Page, offset = pageOffset(query.Paging, result.Total)
	result.Query.Page = result.Page
	rows, err = tx.QueryContext(ctx, `SELECT operation,timestamp,initiator_id,initiator_email,info`+matches+`
		AND ($4='all' OR operation=$4) ORDER BY timestamp DESC,id DESC LIMIT $5 OFFSET $6`,
		append(args, query.Operation, query.PageSize, offset)...)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry AuditEntry
		var info []byte
		if err := rows.Scan(&entry.Operation, &entry.Timestamp, &entry.InitiatorID, &entry.InitiatorEmail, &info); err != nil {
			return result, err
		}
		entry.Info = info
		result.Entries = append(result.Entries, entry)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	return result, tx.Commit()
}
