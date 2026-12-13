package realtime

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
)

const maintenanceNotice = "Sorry, we are performing a quick update to the editor and need to close it down. Please refresh the page to continue."
const disconnectPoll = 500 * time.Millisecond

// ActiveConnections counts editor sockets after their project has joined.
func (s *Service) ActiveConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int
	for _, room := range s.rooms {
		for _, client := range room.peers {
			if client.ready {
				total++
			}
		}
	}
	return total
}

// ConfigureMaintenance shares editor admission and disconnect commands with all
// Go web processes. Existing connections keep working when admission closes.
func (s *Service) ConfigureMaintenance(site *siteops.Service) {
	s.maintenance = site
	if s.maintenanceWake == nil {
		s.maintenanceWake = make(chan struct{}, 1)
	}
	if s.peerWake == nil {
		s.peerWake = make(chan struct{}, 1)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.watchEditorMaintenance()
	}()
}

// SignalEditorMaintenance wakes local peers promptly after an admin commit.
// Reading the same ordered store on every process also handles remote commits.
func (s *Service) SignalEditorMaintenance() {
	if s.maintenanceWake == nil {
		return
	}
	select {
	case s.maintenanceWake <- struct{}{}:
	default:
	}
}

func (s *Service) signalPeerReady() {
	if s.peerWake == nil {
		return
	}
	select {
	case s.peerWake <- struct{}{}:
	default:
	}
}

func (s *Service) admitEditor(w http.ResponseWriter, r *http.Request) (siteops.EditorState, bool) {
	if s.maintenance == nil {
		return siteops.EditorState{Open: true}, true
	}
	state, err := s.maintenance.EditorState(r.Context())
	if err != nil || !state.Open {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "editor is unavailable for maintenance", http.StatusServiceUnavailable)
		return siteops.EditorState{}, false
	}
	return state, true
}

func (s *Service) watchEditorMaintenance() {
	var ticker *time.Ticker
	var ticks <-chan time.Time
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
			ticks = nil
		}
	}
	defer stopTicker()

	for {
		generation, connected := s.earliestConnectedGeneration()
		if !connected {
			stopTicker()
			select {
			case <-s.lifetime.Done():
				return
			case <-s.peerWake:
			case <-s.maintenanceWake:
			}
			continue
		}
		if ticker == nil {
			ticker = time.NewTicker(disconnectPoll)
			ticks = ticker.C
		}
		ctx, cancel := context.WithTimeout(s.lifetime, 2*time.Second)
		commands, err := s.maintenance.DisconnectsAfter(ctx, generation)
		cancel()
		if err != nil {
			if s.lifetime.Err() == nil {
				slog.WarnContext(s.lifetime, "editor maintenance commands unavailable", "error", err)
			}
		} else {
			for _, command := range commands {
				s.deliverDisconnect(command)
			}
		}
		select {
		case <-s.lifetime.Done():
			return
		case <-ticks:
		case <-s.peerWake:
		case <-s.maintenanceWake:
		}
	}
}

func (s *Service) earliestConnectedGeneration() (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var generation int64
	var connected bool
	for _, room := range s.rooms {
		for _, client := range room.peers {
			if client.ready && (!connected || client.disconnectGeneration < generation) {
				generation, connected = client.disconnectGeneration, true
			}
		}
	}
	return generation, connected
}

func (s *Service) deliverDisconnect(command siteops.Disconnect) {
	deadline := command.IssuedAt.Add(command.Delay)
	if command.Remaining > 0 || command.Delay == 0 {
		deadline = time.Now().Add(command.Remaining)
	}
	s.mu.Lock()
	var peers []*peer
	for _, room := range s.rooms {
		for _, client := range room.peers {
			if !client.ready || client.disconnectGeneration >= command.Generation {
				continue
			}
			client.disconnectGeneration = command.Generation
			if client.disconnectDeadline.IsZero() || deadline.Before(client.disconnectDeadline) {
				client.disconnectDeadline = deadline
				peers = append(peers, client)
			}
		}
	}
	s.mu.Unlock()

	for _, client := range peers {
		go s.notifyAndDisconnect(client, deadline)
	}
}

func (s *Service) notifyAndDisconnect(client *peer, deadline time.Time) {
	client.maintenanceWrites.Lock()
	s.mu.Lock()
	current := client.disconnectDeadline.Equal(deadline)
	s.mu.Unlock()
	if !current {
		client.maintenanceWrites.Unlock()
		return
	}
	delay := max(0, time.Until(deadline))
	err := sendEvent(client.request.Context(), client.socket, "forceDisconnect", maintenanceNotice, delay.Seconds())
	client.maintenanceWrites.Unlock()
	if err != nil {
		_ = client.socket.CloseNow()
		return
	}
	timer := time.NewTimer(max(0, time.Until(deadline)))
	defer timer.Stop()
	select {
	case <-s.lifetime.Done():
	case <-client.request.Context().Done():
	case <-timer.C:
		_ = client.socket.CloseNow()
	}
}
