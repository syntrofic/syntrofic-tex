package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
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
	IPAddress      string          `json:"ipAddress,omitempty"`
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
	return postgres.RecordAudit(ctx, tx, targetType, targetID, operation, actor.ID, actor.Email, auth.ClientIPFromContext(ctx), info)
}

func (s *Service) auditList(ctx context.Context, values url.Values, targetType, targetID string) (AuditResult, error) {
	result := AuditResult{Entries: []AuditEntry{}, Counts: AuditCounts{Operations: []OperationCount{}}}
	if !kernel.ValidObjectID(targetID) {
		return result, ErrNotFound
	}
	query := AuditQuery{Paging: readPaging(values), Operation: values.Get("operation")}
	if query.Operation == "" || len(query.Operation) > 200 || strings.ContainsRune(query.Operation, 0) {
		query.Operation = "all"
	}
	result.Query = query
	return postgres.WithReadTx(ctx, s.db, func(tx *sql.Tx) (AuditResult, error) {
		search := strings.Join(strings.Fields(query.Search), "-")
		counts, err := postgres.QueryAuditCounts(ctx, tx, targetType, targetID, search)
		if err != nil {
			return result, err
		}
		for _, operation := range counts {
			result.Counts.Operations = append(result.Counts.Operations, OperationCount{
				Operation: operation.Operation,
				Count:     operation.Count,
			})
			result.Counts.All += operation.Count
			if query.Operation == "all" || query.Operation == operation.Operation {
				result.Total += operation.Count
			}
		}
		var offset int
		result.Page, offset = pageOffset(query.Paging, result.Total)
		result.Query.Page = result.Page
		rows, err := postgres.QueryAuditRows(ctx, tx, targetType, targetID, search, query.Operation, query.PageSize, offset)
		if err != nil {
			return result, err
		}
		for _, row := range rows {
			result.Entries = append(result.Entries, AuditEntry{
				Operation:      row.Operation,
				Timestamp:      row.Timestamp,
				InitiatorID:    row.InitiatorID,
				InitiatorEmail: row.InitiatorEmail,
				IPAddress:      row.IPAddress,
				Info:           row.Info,
			})
		}
		return result, nil
	})
}
