package projects

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// MemoryImages is an in-process (optionally directory-backed) image store for
// tests and local development. Production uses NewS3ImageStore.
type MemoryImages struct {
	mu       sync.Mutex
	Dir      string
	Objects  map[string][]byte
	Writes   int
	SaveID   string
	FailRead bool
	Remove   func(ctx context.Context, id string) error
}

// NewMemoryImageStore returns a private image store backed by mem.
// Callers may inspect or hook mem after construction.
func NewMemoryImageStore(mem *MemoryImages) *ImageStore {
	if mem == nil {
		mem = &MemoryImages{}
	}
	if mem.Objects == nil {
		mem.Objects = map[string][]byte{}
	}
	return newImageStore(mem)
}

// NewDirectoryImageStore persists original bytes as one file per object id.
func NewDirectoryImageStore(directory string) (*ImageStore, error) {
	if directory == "" {
		return nil, ErrImageStoreUnavailable
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, ErrImageStoreUnavailable
	}
	return NewMemoryImageStore(&MemoryImages{Dir: directory, Objects: map[string][]byte{}}), nil
}

func (m *MemoryImages) fixedSaveID() string { return m.SaveID }

func (m *MemoryImages) put(_ context.Context, id string, data []byte) error {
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
			return ErrImageStoreUnavailable
		}
	}
	return nil
}

func (m *MemoryImages) get(_ context.Context, id string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailRead {
		return nil, ErrImageStoreUnavailable
	}
	if data, ok := m.Objects[id]; ok {
		return append([]byte(nil), data...), nil
	}
	if m.Dir != "" {
		data, err := os.ReadFile(filepath.Join(m.Dir, id))
		if err != nil {
			return nil, ErrImageStoreUnavailable
		}
		return data, nil
	}
	return nil, ErrImageStoreUnavailable
}

func (m *MemoryImages) delete(ctx context.Context, id string) error {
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
