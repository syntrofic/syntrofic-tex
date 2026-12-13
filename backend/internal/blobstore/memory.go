package blobstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
)

// Memory is an in-process (optionally directory-backed) blob store for
// tests and local development. Production uses NewS3 or NewDirectory.
type Memory struct {
	mu               sync.Mutex
	Dir              string
	Objects          map[string][]byte
	Writes           int
	SaveID           string
	FailRead         bool
	FailWrite        bool
	FailWriteAfter   int // when > 0, fails on write calls after FailWriteAfter writes
	Remove           func(ctx context.Context, id string) error
}

// NewMemory returns a store backed by mem.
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

// NewDirectory persists original bytes on disk under <dir>/<uuid> for legacy
// keys and <dir>/cas/<h0:2>/<h2:4>/<sha256> for content-addressed blobs.
func NewDirectory(directory string) (*Store, error) {
	if directory == "" {
		return nil, ErrUnavailable
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, ErrUnavailable
	}
	return newStore(&directoryBackend{dir: directory}), nil
}

type directoryBackend struct {
	dir string
}

func (*directoryBackend) fixedSaveID() string { return "" }

func (d *directoryBackend) objectPath(id string) string {
	if IsSHA256Key(id) {
		return filepath.Join(d.dir, "cas", id[:2], id[2:4], id)
	}
	return filepath.Join(d.dir, id)
}

func (d *directoryBackend) put(_ context.Context, id string, data []byte) error {
	target := d.objectPath(id)
	parent := filepath.Dir(target)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return ErrUnavailable
	}
	tmp, err := os.CreateTemp(parent, ".blob-*")
	if err != nil {
		return ErrUnavailable
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return ErrUnavailable
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return ErrUnavailable
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ErrUnavailable
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return ErrUnavailable
	}
	return nil
}

func (d *directoryBackend) putCAS(ctx context.Context, id string, data []byte) error {
	if info, err := os.Stat(d.objectPath(id)); err == nil && !info.IsDir() && info.Size() == int64(len(data)) {
		return nil
	}
	return d.put(ctx, id, data)
}

func (d *directoryBackend) get(_ context.Context, id string, maxBytes int) ([]byte, error) {
	target := d.objectPath(id)
	info, err := os.Stat(target)
	if err != nil || info.IsDir() || info.Size() > int64(maxBytes) {
		return nil, ErrUnavailable
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, ErrUnavailable
	}
	return data, nil
}

func (d *directoryBackend) openReadSeeker(_ context.Context, id string, maxBytes int) (io.ReadSeekCloser, int64, bool, error) {
	file, err := os.Open(d.objectPath(id))
	if err != nil {
		return nil, 0, false, ErrUnavailable
	}
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() > int64(maxBytes) {
		_ = file.Close()
		return nil, 0, false, ErrUnavailable
	}
	return file, info.Size(), true, nil
}

func (d *directoryBackend) delete(_ context.Context, id string) error {
	if err := os.Remove(d.objectPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrUnavailable
	}
	return nil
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

func (m *Memory) writeLocked(id string, data []byte) error {
	if m.FailWrite || (m.FailWriteAfter > 0 && m.Writes >= m.FailWriteAfter) {
		return ErrUnavailable
	}
	copied := append([]byte(nil), data...)
	if m.Dir != "" {
		target := id
		if IsSHA256Key(id) {
			target = filepath.Join("cas", id[:2], id[2:4], id)
		}
		full := filepath.Join(m.Dir, target)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return ErrUnavailable
		}
		if err := os.WriteFile(full, copied, 0o600); err != nil {
			return ErrUnavailable
		}
	}
	if m.Objects == nil {
		m.Objects = map[string][]byte{}
	}
	m.Objects[id] = copied
	m.Writes++
	return nil
}

func (m *Memory) put(_ context.Context, id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writeLocked(id, data)
}

func (m *Memory) putCAS(_ context.Context, id string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailWrite || (m.FailWriteAfter > 0 && m.Writes >= m.FailWriteAfter) {
		return ErrUnavailable
	}
	if existing, ok := m.Objects[id]; ok && bytes.Equal(existing, data) {
		return nil
	}
	return m.writeLocked(id, data)
}

func (m *Memory) get(_ context.Context, id string, _ int) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailRead {
		return nil, ErrUnavailable
	}
	if data, ok := m.Objects[id]; ok {
		return append([]byte(nil), data...), nil
	}
	if m.Dir != "" {
		target := id
		if IsSHA256Key(id) {
			target = filepath.Join("cas", id[:2], id[2:4], id)
		}
		data, err := os.ReadFile(filepath.Join(m.Dir, target))
		if err != nil {
			return nil, ErrUnavailable
		}
		return data, nil
	}
	return nil, ErrUnavailable
}

func (m *Memory) openReadSeeker(context.Context, string, int) (io.ReadSeekCloser, int64, bool, error) {
	return nil, 0, false, nil
}

func (m *Memory) delete(ctx context.Context, id string) error {
	if m.Remove != nil {
		if err := m.Remove(ctx, id); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Dir != "" {
		target := id
		if IsSHA256Key(id) {
			target = filepath.Join("cas", id[:2], id[2:4], id)
		}
		if err := os.Remove(filepath.Join(m.Dir, target)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return ErrUnavailable
		}
	}
	delete(m.Objects, id)
	return nil
}
