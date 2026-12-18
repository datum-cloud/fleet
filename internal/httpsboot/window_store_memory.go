package httpsboot

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// memoryWindows is the WindowStore of one process: the windows live in its
// memory and are lost when it stops.
type memoryWindows struct {
	mu       sync.Mutex
	windows  map[string]*memoryWindow
	revision uint64
}

type memoryWindow struct {
	window  Window
	secrets WindowSecrets
}

// NewMemoryWindowStore returns a WindowStore that keeps the windows in the
// process's memory.
func NewMemoryWindowStore() WindowStore {
	return &memoryWindows{windows: map[string]*memoryWindow{}}
}

// keep stores window under a new revision and returns its snapshot. The
// caller holds mu.
func (m *memoryWindows) keep(kept *memoryWindow, window Window) Window {
	m.revision++
	kept.window = window.Clone()
	kept.window.Revision = strconv.FormatUint(m.revision, 10)
	return kept.window.Clone()
}

func (m *memoryWindows) Get(_ context.Context, key string) (Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.windows[key]
	if kept == nil {
		return Window{}, ErrStoreNotFound
	}
	return kept.window.Clone(), nil
}

func (m *memoryWindows) List(_ context.Context, selector WindowSelector) ([]Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var found []Window
	for _, kept := range m.windows {
		if selector.Matches(kept.window) {
			found = append(found, kept.window.Clone())
		}
	}
	return found, nil
}

// Fresh is Get: the process's memory is the state the windows are kept in.
func (m *memoryWindows) Fresh(ctx context.Context, key string, _ time.Time) (Window, error) {
	return m.Get(ctx, key)
}

// FreshList is List, as Fresh is Get.
func (m *memoryWindows) FreshList(ctx context.Context, selector WindowSelector, _ time.Time) ([]Window, error) {
	return m.List(ctx, selector)
}

func (m *memoryWindows) Secrets(_ context.Context, key string) (WindowSecrets, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.windows[key]
	if kept == nil {
		return WindowSecrets{}, ErrStoreNotFound
	}
	return kept.secrets.Clone(), nil
}

func (m *memoryWindows) Create(_ context.Context, window Window, secrets WindowSecrets, admission Admission) (Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.windows[window.Key] != nil {
		return Window{}, ErrStoreExists
	}
	live := 0
	for _, other := range m.windows {
		if !other.window.Live(admission.Now) {
			continue
		}
		if other.window.HoldsSlot(admission.Now) {
			live++
		}
		if other.window.Holds(window.Device, window.MACs) {
			return Window{}, ErrStoreHeld
		}
	}
	if admission.MaxLive > 0 && live >= admission.MaxLive {
		return Window{}, ErrStoreFull
	}
	kept := &memoryWindow{secrets: secrets.Clone()}
	m.windows[window.Key] = kept
	return m.keep(kept, window), nil
}

func (m *memoryWindows) Update(_ context.Context, window Window) (Window, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.windows[window.Key]
	switch {
	case kept == nil:
		return Window{}, ErrStoreNotFound
	case kept.window.Revision != window.Revision:
		return Window{}, ErrStoreConflict
	}
	return m.keep(kept, window), nil
}

func (m *memoryWindows) DropSecrets(_ context.Context, key, bootSHA256 string, parts SecretParts) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kept := m.windows[key]; kept != nil && kept.window.BootSHA256 == bootSHA256 {
		kept.secrets = kept.secrets.Without(parts)
	}
	return nil
}

func (m *memoryWindows) Delete(_ context.Context, key, bootSHA256 string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if kept := m.windows[key]; kept != nil && kept.window.BootSHA256 == bootSHA256 {
		delete(m.windows, key)
	}
	return nil
}
