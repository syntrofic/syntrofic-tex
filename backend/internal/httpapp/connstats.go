package httpapp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
)

// Group is a snapshot of socket counts displayed by the administrator's original
// diagnostics panel. The labels and details contain only fixed names and counts.
type ConnGroup struct {
	Label   string
	Total   int64
	Details []string
}

type ClientGroup uint8

const (
	ClientCasdoor ClientGroup = iota
	ClientReferences
	ClientDropbox
	ClientAI
	ClientRemoteGit
	clientGroupCount
)

var clientLabels = [clientGroupCount]string{
	ClientCasdoor:    "Outbound ClientCasdoor HTTP sockets",
	ClientReferences: "Outbound reference provider HTTP sockets",
	ClientDropbox:    "Outbound ClientDropbox HTTP sockets",
	ClientAI:         "Outbound ClientAI gateway HTTP sockets",
	ClientRemoteGit:  "Outbound remote Git HTTP sockets",
}

type ConnTracker struct {
	mu       sync.Mutex
	inbound  map[net.Conn]http.ConnState
	states   [http.StateIdle + 1]int64
	outbound [clientGroupCount]atomic.Int64
	tracked  [clientGroupCount]atomic.Bool
}

func NewConnTracker() *ConnTracker {
	return &ConnTracker{inbound: make(map[net.Conn]http.ConnState)}
}

type contextKey struct{}

func WithConnTracker(ctx context.Context, tracker *ConnTracker) context.Context {
	return context.WithValue(ctx, contextKey{}, tracker)
}

func ConnTrackerFromContext(ctx context.Context) *ConnTracker {
	tracker, _ := ctx.Value(contextKey{}).(*ConnTracker)
	return tracker
}

// ConnState counts inbound HTTP sockets until the server closes or hijacks them.
// A hijacked editor connection is counted separately by the realtime service.
func (t *ConnTracker) ConnState(conn net.Conn, state http.ConnState) {
	if t == nil || conn == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inbound == nil {
		t.inbound = make(map[net.Conn]http.ConnState)
	}
	if previous, ok := t.inbound[conn]; ok {
		t.states[previous]--
	}
	switch state {
	case http.StateNew, http.StateActive, http.StateIdle:
		t.inbound[conn] = state
		t.states[state]++
	default:
		delete(t.inbound, conn)
	}
}

func (t *ConnTracker) Snapshot(realtime int) []ConnGroup {
	editors := ConnGroup{Label: "Editor WebSockets", Total: int64(realtime)}
	if t == nil {
		return []ConnGroup{editors}
	}
	t.mu.Lock()
	states := t.states
	t.mu.Unlock()
	groups := []ConnGroup{
		{
			Label: "Inbound HTTP sockets",
			Total: states[http.StateNew] + states[http.StateActive] + states[http.StateIdle],
			Details: []string{
				fmt.Sprintf("Opening : %d", states[http.StateNew]),
				fmt.Sprintf("Active : %d", states[http.StateActive]),
				fmt.Sprintf("Idle : %d", states[http.StateIdle]),
			},
		},
		editors,
	}
	for group, label := range clientLabels {
		if t.tracked[group].Load() {
			groups = append(groups, ConnGroup{Label: label, Total: t.outbound[group].Load()})
		}
	}
	return groups
}

// HTTPClient tracks actual sockets in a clone of the standard default HTTP
// transport, including idle keepalive connections. Custom clients keep their
// existing transports and connection pools.
func (t *ConnTracker) HTTPClient(group ClientGroup, original *http.Client) *http.Client {
	if original == nil {
		original = &http.Client{}
	}
	if t == nil || group >= clientGroupCount {
		return original
	}
	client := *original
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok || transport == nil || transport.DialContext == nil || transport.DialTLSContext != nil || transport.DialTLS != nil {
		return original
	}
	if client.Transport != nil {
		if configured, ok := client.Transport.(*http.Transport); !ok || configured != transport {
			return original
		}
	}
	tracked := transport.Clone()
	dial := tracked.DialContext
	count := &t.outbound[group]
	tracked.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil || conn == nil {
			return conn, err
		}
		count.Add(1)
		return &countedConnection{Conn: conn, count: count}, nil
	}
	client.Transport = tracked
	t.tracked[group].Store(true)
	return &client
}

type countedConnection struct {
	net.Conn
	count *atomic.Int64
	once  sync.Once
}

func (c *countedConnection) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.count.Add(-1) })
	return err
}
