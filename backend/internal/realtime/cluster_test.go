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
}
