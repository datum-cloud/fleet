package site

import (
	"context"
	"sync"
	"time"
)

type Hold struct {
	Name    string    `json:"name"`
	Setting string    `json:"setting,omitempty"`
	Digest  string    `json:"digest"`
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
}

type Holds interface {
	Held(ctx context.Context, device, name string) (Hold, bool, error)
	Hold(ctx context.Context, device string, hold Hold) error
	Release(ctx context.Context, device, name string) error
}

const holdRecords = "holds"

type storeHolds struct{ store *Store }

func (s storeHolds) Held(_ context.Context, device, name string) (Hold, bool, error) {
	var hold Hold
	found, err := s.store.GetRecord(device, holdRecords, name, &hold)
	return hold, found, err
}

func (s storeHolds) Hold(_ context.Context, device string, hold Hold) error {
	fence, err := s.store.Current(device)
	if err != nil {
		return err
	}
	return s.store.PutRecord(device, fence, holdRecords, hold.Name, hold)
}

func (s storeHolds) Release(_ context.Context, device, name string) error {
	return s.store.DeleteRecord(device, holdRecords, name)
}

type MemoryHolds struct {
	mu    sync.Mutex
	holds map[string]Hold
}

func (m *MemoryHolds) Held(_ context.Context, device, name string) (Hold, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hold, found := m.holds[device+"/"+name]
	return hold, found, nil
}

func (m *MemoryHolds) Hold(ctx context.Context, device string, hold Hold) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.holds == nil {
		m.holds = map[string]Hold{}
	}
	m.holds[device+"/"+hold.Name] = hold
	return nil
}

func (m *MemoryHolds) Release(_ context.Context, device, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.holds, device+"/"+name)
	return nil
}

func (w *Work) holdsOf() Holds {
	if w.holds != nil {
		return w.holds
	}
	return storeHolds{w.store}
}

func (w *Work) Held(ctx context.Context, name string) (Hold, bool, error) {
	return w.holdsOf().Held(ctx, w.Device, name)
}

func (w *Work) Hold(ctx context.Context, hold Hold) error {
	fence, err := w.store.Current(w.Device)
	if err != nil {
		return err
	}
	if fence > w.Fence {
		return errSuperseded
	}
	hold.Since = w.store.Now().UTC()
	return w.holdsOf().Hold(ctx, w.Device, hold)
}

func (w *Work) Release(ctx context.Context, name string) error {
	return w.holdsOf().Release(ctx, w.Device, name)
}
