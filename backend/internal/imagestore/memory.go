package imagestore

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// Memory is an in-process (optionally directory-backed) image store for
// tests and local development. Production uses NewS3.
type Memory struct {
	mu       sync.Mutex
	Dir      string
	Objects  map[string][]byte
	Writes   int
	SaveID   string
	FailRead bool
	Remove   func(ctx context.Context, id string) error
}

// NewMemory returns a private image store backed by mem.
// Callers may inspect or hook mem after construction.
func NewMemory(mem *Memory) *Store {
	if mem == nil {
		mem = &Memory{}
	}
	if mem.Objects == nil {
		mem.Objects = map[string][]byte{}
	}
	return newStore(mem)
}

// NewDirectory persists original bytes as one file per object id.
func NewDirectory(directory string) (*Store, error) {
	if directory == "" {
		return nil, ErrUnavailable
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, ErrUnavailable
	}
	return NewMemory(&Memory{Dir: directory, Objects: map[string][]byte{}}), nil
}

// Lock locks the in-memory store for inspecting fields safely in tests.
func (m *Memory) Lock() { m.mu.Lock() }

// Unlock unlocks the in-memory store after test inspection.
func (m *Memory) Unlock() { m.mu.Unlock() }

func (m *Memory) fixedSaveID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.SaveID
}

func (m *Memory) put(_ context.Context, id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := append([]byte(nil), data...)
	if m.Objects == nil {
		m.Objects = map[string][]byte{}
	}
	m.Objects[id] = copied
	m.Writes++
	if m.Dir != "" {
		if err := os.WriteFile(filepath.Join(m.Dir, id), copied, 0o600); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}

func (m *Memory) get(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailRead {
		return nil, ErrUnavailable
	}
	if data, ok := m.Objects[id]; ok {
		return append([]byte(nil), data...), nil
	}
	if m.Dir != "" {
		data, err := os.ReadFile(filepath.Join(m.Dir, id))
		if err != nil {
			return nil, ErrUnavailable
		}
		return data, nil
	}
	return nil, ErrUnavailable
}

func (m *Memory) delete(ctx context.Context, id string) error {
	if m.Remove != nil {
		if err := m.Remove(ctx, id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.Objects, id)
	if m.Dir != "" {
		_ = os.Remove(filepath.Join(m.Dir, id))
	}
	return nil
}
