package connstats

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
type Group struct {
	Label   string
	Total   int64
	Details []string
}

type ClientGroup uint8

const (
	Casdoor ClientGroup = iota
	References
	Dropbox
	AI
	RemoteGit
	clientGroupCount
)

var clientLabels = [clientGroupCount]string{
	Casdoor:    "Outbound Casdoor HTTP sockets",
	References: "Outbound reference provider HTTP sockets",
	Dropbox:    "Outbound Dropbox HTTP sockets",
	AI:         "Outbound AI gateway HTTP sockets",
	RemoteGit:  "Outbound remote Git HTTP sockets",
}

type Tracker struct {
	mu       sync.Mutex
	inbound  map[net.Conn]http.ConnState
	states   [http.StateIdle + 1]int64
	outbound [clientGroupCount]atomic.Int64
	tracked  [clientGroupCount]atomic.Bool
}

func New() *Tracker {
	return &Tracker{inbound: make(map[net.Conn]http.ConnState)}
}

type contextKey struct{}

func WithTracker(ctx context.Context, tracker *Tracker) context.Context {
	return context.WithValue(ctx, contextKey{}, tracker)
}

func FromContext(ctx context.Context) *Tracker {
	tracker, _ := ctx.Value(contextKey{}).(*Tracker)
	return tracker
}

// ConnState counts inbound HTTP sockets until the server closes or hijacks them.
// A hijacked editor connection is counted separately by the realtime service.
func (t *Tracker) ConnState(conn net.Conn, state http.ConnState) {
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

func (t *Tracker) Snapshot(realtime int) []Group {
	editors := Group{Label: "Editor WebSockets", Total: int64(realtime)}
	if t == nil {
		return []Group{editors}
	}
	t.mu.Lock()
	states := t.states
	t.mu.Unlock()
	groups := []Group{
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
			groups = append(groups, Group{Label: label, Total: t.outbound[group].Load()})
		}
	}
	return groups
}

// HTTPClient tracks actual sockets in a clone of the standard default HTTP
// transport, including idle keepalive connections. Custom clients keep their
// existing transports and connection pools.
func (t *Tracker) HTTPClient(group ClientGroup, original *http.Client) *http.Client {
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
