package realtime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestClusterOriginDeduplication(t *testing.T) {
	svc := New(context.Background(), nil, nil, nil)
	raw, err := svc.encodeClusterEnvelope(clusterEnvelope{
		Kind:    "reconnect",
		Project: "0123456789abcdef01234567",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Self-originated events must be ignored even with empty/nil dependencies.
	svc.handleClusterPayload(context.Background(), string(raw))
}

func TestClusterOversizedPayloadDegradesToReconnect(t *testing.T) {
	svc := New(context.Background(), nil, nil, nil)
	bigText := strings.Repeat("a", maxClusterNotifyBytes+500)
	wire, err := svc.encodeClusterEnvelope(clusterEnvelope{
		Kind:    "ot",
		Project: "0123456789abcdef01234567",
		Payload: json.RawMessage(`{"doc":"d","v":1,"op":[{"p":0,"i":"` + bigText + `"}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(wire) > maxClusterNotifyBytes {
		t.Fatalf("degraded payload exceeded notify budget: %d > %d", len(wire), maxClusterNotifyBytes)
	}
	var decoded clusterEnvelope
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Kind != "reconnect" || decoded.Project != "0123456789abcdef01234567" {
		t.Fatalf("unexpected fallback envelope: %+v", decoded)
	}
}

func TestClusterPublishAndHandleRoundTrip(t *testing.T) {
	sender := New(context.Background(), nil, nil, nil)
	receiver := New(context.Background(), nil, nil, nil)

	var sent []string
	sender.notifyFn = func(_ context.Context, payload string) error {
		sent = append(sent, payload)
		return nil
	}

	hi := "hi"
	sender.publishCluster(context.Background(), "ot", "0123456789abcdef01234567", "c1", "u1", "", false, clusterOTPayload{
		Document: "doc1", Version: 2, Operations: []textops.Operation{{Position: 0, Insert: &hi}}, ResultVersion: 3,
	})
	sender.publishCluster(context.Background(), "cursor", "0123456789abcdef01234567", "c1", "u1", "", false, clusterCursorPayload{
		Position: cursor{DocumentID: "doc1", Row: 1, Column: 2}, Email: "a@b.c", Name: "Alice",
	})
	sender.publishCluster(context.Background(), "disconnect", "0123456789abcdef01234567", "c1", "", "", false, clusterDisconnectPayload{})
	sender.publishCluster(context.Background(), "project_event", "0123456789abcdef01234567", "", "", "new-chat-message", false, []any{map[string]string{"id": "m1"}})
	sender.publishCluster(context.Background(), "membership", "0123456789abcdef01234567", "", "", "", false, toClusterMembershipPayload(projects.MembershipChange{
		Members: true, RevokedUser: "u2", PublicAccess: "private", Deleted: false,
	}))

	if len(sent) != 5 {
		t.Fatalf("expected 5 published cluster messages, got %d", len(sent))
	}
	for _, msg := range sent {
		receiver.handleClusterPayload(context.Background(), msg)
	}
}

func TestRealtimeClusterPostgreSQLTicketsAndNotify(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL realtime cluster test")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}

	var b [12]byte
	_, _ = rand.Read(b[:])
	ticketID := "ticket-" + hex.EncodeToString(b[:])
	projectID := hex.EncodeToString(b[:])

	replicaA := New(ctx, nil, nil, nil)
	replicaB := New(ctx, nil, nil, nil)
	replicaA.ConfigureCluster(db, "")
	replicaB.ConfigureCluster(db, "")

	if !replicaA.storeTicket(ctx, ticketID, projectID, "user-1", time.Now().Add(time.Minute)) {
		t.Fatal("storeTicket failed")
	}
	if got := replicaB.ticketProjectDB(ctx, ticketID); got != projectID {
		t.Fatalf("cross-replica ticketProjectDB = %q, want %q", got, projectID)
	}
	consumed, ok := replicaB.takeTicketDB(ctx, ticketID, "user-1")
	if !ok || consumed.project != projectID {
		t.Fatalf("cross-replica takeTicketDB = (%+v, %v)", consumed, ok)
	}
	if _, second := replicaA.takeTicketDB(ctx, ticketID, "user-1"); second {
		t.Fatal("ticket was not single-use")
	}

	listenConn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer listenConn.Close(context.Background())
	if _, err := listenConn.Exec(ctx, "LISTEN "+realtimeChannel); err != nil {
		t.Fatal(err)
	}
	replicaA.publishCluster(ctx, "reconnect", projectID, "", "", "", false, nil)
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	note, err := listenConn.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("WaitForNotification: %v", err)
	}
	var env clusterEnvelope
	if err := json.Unmarshal([]byte(note.Payload), &env); err != nil {
		t.Fatal(err)
	}
	if env.Kind != "reconnect" || env.Project != projectID || env.Origin != replicaA.instanceID {
		t.Fatalf("unexpected PG notification payload: %+v", env)
	}
	replicaB.handleClusterPayload(ctx, note.Payload)

	// Verify >3.6 KB document Wasm edits remain compact ("wasm", NOT "reconnect")
	// and >7.5 KB payloads spill cleanly through syntrofic_tex.realtime_cluster_events ("outbox").
	largeDocBefore := strings.Repeat("LaTeX paragraph content.\n", 800) // ~20 KB document
	smallEdit := "Added sentence."
	replicaA.publishCluster(ctx, "wasm", projectID, "c1", "u1", "", false, clusterWasmPayload{
		Document:   "doc1",
		UpdateB64:  "AQID",
		Operations: textops.Replacement(largeDocBefore, largeDocBefore+smallEdit),
		Version:    4,
	})
	note, err = listenConn.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("WaitForNotification compact wasm: %v", err)
	}
	if err := json.Unmarshal([]byte(note.Payload), &env); err != nil {
		t.Fatal(err)
	}
	if env.Kind != "wasm" || env.Seq <= 0 {
		t.Fatalf("20KB doc edit degraded to %q (seq=%d) instead of compact wasm", env.Kind, env.Seq)
	}
	replicaB.handleClusterPayload(ctx, note.Payload)

	// Oversized (>7.5 KB) chat/edit payload spills via Kind=="outbox" and replays without reconnect.
	hugeInsert := strings.Repeat("大段文本🧪", 1200)
	replicaA.PublishTrackedChanges(ctx, projectID, "doc1", "u1", collaboration.CommitResult{
		Version: 5,
		Changed: true,
		Before:  "",
		After:   hugeInsert,
		Update:  []byte{1, 2, 3, 4},
	})
	note, err = listenConn.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("WaitForNotification outbox spill: %v", err)
	}
	if err := json.Unmarshal([]byte(note.Payload), &env); err != nil {
		t.Fatal(err)
	}
	if env.Kind != "outbox" || env.Seq <= 0 {
		t.Fatalf("expected outbox spill envelope, got %+v", env)
	}
	replicaB.handleClusterPayload(ctx, note.Payload)

	// Gap replay: if replicaC missed a notification after seeding, syncClusterOutbox catches up.
	replicaC := New(ctx, nil, nil, nil)
	replicaC.ConfigureCluster(db, "")
	replicaC.syncClusterOutbox(ctx) // seeds lastClusterSeq
	seededSeq := replicaC.lastClusterSeq
	replicaA.publishCluster(ctx, "project_event", projectID, "", "", "new-chat-message", false, []any{map[string]string{"id": "missed-1"}})
	_, _ = listenConn.WaitForNotification(waitCtx)
	replicaC.syncClusterOutbox(ctx)
	if replicaC.lastClusterSeq <= seededSeq {
		t.Fatalf("syncClusterOutbox did not advance sequence (%d -> %d)", seededSeq, replicaC.lastClusterSeq)
	}
}

func TestTicketMemoryExpiryCheck(t *testing.T) {
	svc := New(context.Background(), nil, nil, nil)
	if !svc.storeTicket(context.Background(), "expired-t", "proj-1", "u-1", time.Now().Add(-time.Second)) {
		t.Fatal("storeTicket failed")
	}
	if got := svc.ticketProject(context.Background(), "expired-t"); got != "" {
		t.Fatalf("expired in-memory ticket returned project %q", got)
	}
}

func TestSingleNodeInMemoryTicketsAndZeroOutbox(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL outbox check")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM syntrofic_tex.realtime_tickets`)
	_, _ = db.ExecContext(ctx, `DELETE FROM syntrofic_tex.realtime_cluster_events`)

	// Default Service without ConfigureCluster must keep handshakes and broadcasts purely in memory.
	svc := New(ctx, nil, nil, nil)
	if svc.clusterEnabled() {
		t.Fatal("expected single-node Service to have clusterEnabled=false")
	}
	if !svc.storeTicket(ctx, "single-ticket-1", "0123456789abcdef01234567", "user-1", time.Now().Add(time.Minute)) {
		t.Fatal("in-memory storeTicket failed")
	}
	if got := svc.ticketProject(ctx, "single-ticket-1"); got != "0123456789abcdef01234567" {
		t.Fatalf("ticketProject = %q, want 0123456789abcdef01234567", got)
	}
	if item, ok := svc.takeTicket(ctx, "single-ticket-1", "user-1"); !ok || item.project != "0123456789abcdef01234567" {
		t.Fatalf("takeTicket = (%+v, %v)", item, ok)
	}
	svc.publishCluster(ctx, "reconnect", "0123456789abcdef01234567", "", "", "", false, nil)

	var ticketRows, outboxRows int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.realtime_tickets`).Scan(&ticketRows); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.realtime_cluster_events`).Scan(&outboxRows); err != nil {
		t.Fatal(err)
	}
	if ticketRows != 0 || outboxRows != 0 {
		t.Fatalf("single-node mode wrote DB rows: tickets=%d outbox=%d", ticketRows, outboxRows)
	}
}
