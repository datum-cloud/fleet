// Package site runs admitted Device operations at the site that can reach the
// server, as proposed in datum-cloud/fleet#174 at d4d17f9.
//
// The framework owns everything a kind must not implement itself: the
// per-Device fence, the per-Device journal, stopping older workers, the
// credential lookup, the TLS pin and identity checks, the deadline, and the
// result that carries the fence. A kind supplies only its pre-effect checks,
// its journaled steps, how it observes after a lost response, and its typed
// evidence.
package site

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

var (
	// ErrStaleFence means a fence is below the Device's stored fence. The
	// site refuses the assignment, the step or the result.
	ErrStaleFence = errors.New("site: fence is below the Device's stored fence")
	// ErrStepReplayed means a step was journaled before and its outcome
	// must be observed, not sent again.
	ErrStepReplayed = errors.New("site: step was journaled before; observe it instead of sending again")
)

// StepState is how far a journaled step got.
type StepState string

const (
	// StepIntended is journaled before the step is sent. Finding it again
	// means the step may or may not have reached the server.
	StepIntended StepState = "Intended"
	StepDone     StepState = "Done"
)

// Entry is one journaled step.
type Entry struct {
	Operation string    `json:"operation"`
	Fence     int64     `json:"fence"`
	Step      string    `json:"step"`
	State     StepState `json:"state"`
	At        time.Time `json:"at"`
	// Payload is the kind's bounded record of the step, such as the send
	// time or the power state before it. It is journaled before the step is
	// sent and read back when the step is observed.
	Payload json.RawMessage `json:"payload,omitempty"`
}

// maxPayload bounds a journaled step's payload.
const maxPayload = 1024

// deviceState is what the site knows about one Device.
type deviceState struct {
	Device string `json:"device"`
	// Fence is the highest fence the site has seen for the Device. The
	// coordinator reads it as the site's fence report.
	Fence   int64   `json:"fence"`
	Journal []Entry `json:"journal,omitempty"`
}

// Store is the site's per-Device fence store and journal, kept in the
// process's memory. A site that restarts forgets every fence, journal,
// record and result, and any run in progress. What outlives it is the
// runner's Beginnings: when the coordinator delivers an assignment again,
// the runner runs it from its first step if no site process began it, and
// recovers it if one did and its kind must not run twice.
type Store struct {
	backing *memory
	now     func() time.Time
}

// NewStore returns an empty store kept in memory.
func NewStore(now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{now: now, backing: &memory{devices: make(map[string]*memoryDevice)}}
}

// locked runs change on the Device's state, alone, and keeps the result when
// change returns save=true.
func (s *Store) locked(device string, change func(*deviceState) (bool, error)) error {
	return s.lockedContext(context.Background(), device, change)
}

func (s *Store) lockedContext(ctx context.Context, device string, change func(*deviceState) (bool, error)) error {
	if device == "" {
		return errors.New("site: a Device is required")
	}
	return s.backing.change(ctx, device, change)
}

// Raise stores fence as the Device's highest fence. A fence below the stored
// one is refused. An equal fence is accepted again, because the coordinator
// delivers an assignment more than once.
func (s *Store) Raise(device string, fence int64) error {
	if fence < 1 {
		return errors.New("site: a fence is at least 1")
	}
	return s.locked(device, func(state *deviceState) (bool, error) {
		if fence < state.Fence {
			return false, ErrStaleFence
		}
		if fence == state.Fence {
			return false, nil
		}
		state.Fence = fence
		return true, nil
	})
}

// Current returns the highest fence the site has seen for the Device.
func (s *Store) Current(device string) (fence int64, err error) {
	err = s.locked(device, func(state *deviceState) (bool, error) {
		fence = state.Fence
		return false, nil
	})
	return fence, err
}

// Peek reads a Device's fence without waiting for a change in progress.
func (s *Store) Peek(device string) (int64, error) {
	state := s.backing.peek(device)
	if state == nil {
		return 0, nil
	}
	return state.Fence, nil
}

// Intend journals a step before it is sent. It refuses a fence below the
// stored fence. A step already journaled for the operation returns
// ErrStepReplayed if it was only intended, so the caller observes it, and
// its state if it was done.
func (s *Store) Intend(device string, fence int64, operation, step string) (StepState, error) {
	prior, _, err := s.IntendWithPayload(device, fence, operation, step, nil)
	return prior, err
}

// IntendWithPayload is Intend with a payload. For a step journaled before, it
// returns the payload recorded then.
func (s *Store) IntendWithPayload(device string, fence int64, operation, step string, payload json.RawMessage) (StepState, json.RawMessage, error) {
	if len(payload) > maxPayload {
		return "", nil, fmt.Errorf("site: a step payload is at most %d bytes", maxPayload)
	}
	var prior StepState
	var recorded json.RawMessage
	err := s.locked(device, func(state *deviceState) (bool, error) {
		if fence < state.Fence {
			return false, ErrStaleFence
		}
		if fence > state.Fence {
			return false, fmt.Errorf("site: fence %d was never raised", fence)
		}
		for _, entry := range state.Journal {
			if entry.Operation == operation && entry.Step == step {
				prior, recorded = entry.State, entry.Payload
				if entry.State == StepIntended {
					return false, ErrStepReplayed
				}
				return false, nil
			}
		}
		state.Journal = append(state.Journal, Entry{Operation: operation, Fence: fence, Step: step, State: StepIntended, At: s.now().UTC(), Payload: payload})
		recorded = payload
		return true, nil
	})
	return prior, recorded, err
}

// Done marks a journaled step done. It refuses a fence below the stored
// fence, so an older worker cannot record progress after a newer admission.
func (s *Store) Done(device string, fence int64, operation, step string) error {
	return s.locked(device, func(state *deviceState) (bool, error) {
		if fence < state.Fence {
			return false, ErrStaleFence
		}
		index := slices.IndexFunc(state.Journal, func(entry Entry) bool { return entry.Operation == operation && entry.Step == step })
		if index < 0 {
			return false, errors.New("site: a step must be journaled before it is done")
		}
		if state.Journal[index].State == StepDone {
			return false, nil
		}
		state.Journal[index].State = StepDone
		state.Journal[index].At = s.now().UTC()
		return true, nil
	})
}

// Journal returns the Device's journal.
func (s *Store) Journal(device string) ([]Entry, error) {
	var out []Entry
	err := s.locked(device, func(state *deviceState) (bool, error) {
		out = slices.Clone(state.Journal)
		return false, nil
	})
	return out, err
}

// runLock is held by the one worker running for a Device. A worker that
// raises the fence waits for it, so an older worker has stopped before the
// newer one starts.
type runLock struct{ unlock func() }

// tryRunLock takes the Device's run lock for the admission key names, or
// returns nil if a worker already runs for the Device.
func (s *Store) tryRunLock(device, key string) *runLock {
	return s.backing.tryRunLock(device, key)
}

// running returns the admission key of the worker that runs for the Device,
// or "" if none does.
func (s *Store) running(device string) string {
	return s.backing.running(device)
}

func (l *runLock) release() { l.unlock() }

// markBegun records that this process began the admission key names, after
// its begun record was confirmed and before the kind ran.
func (s *Store) markBegun(device, key string) {
	s.backing.side.Lock()
	defer s.backing.side.Unlock()
	found := s.backing.device(device)
	if found.begun == nil {
		found.begun = map[string]bool{}
	}
	found.begun[key] = true
}

// begunHere reports whether this process began the admission key names, so
// its journal is this process's whole record of it.
func (s *Store) begunHere(device, key string) bool {
	s.backing.side.Lock()
	defer s.backing.side.Unlock()
	found := s.backing.devices[device]
	return found != nil && found.begun[key]
}

// Now is the store's clock, which stamps the journal. A kind records
// times it compares with journal times on it.
func (s *Store) Now() time.Time { return s.now() }

// PutRecord stores a kind's per-operation record for a Device, such as its
// boot admission, beside the journal. A record below the stored fence is
// refused.
func (s *Store) PutRecord(device string, fence int64, collection, name string, value any) error {
	if !validRecordName(collection) || !validRecordName(name) {
		return errors.New("site: invalid record name")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.locked(device, func(state *deviceState) (bool, error) {
		if fence < state.Fence {
			return false, ErrStaleFence
		}
		s.backing.putRecord(device, collection, name, data)
		return false, nil
	})
}

// DeleteRecord removes a kind's record, such as a rendered config medium
// once its operation ended. Removing never needs the fence: a worker a newer
// fence stopped still deletes what it rendered.
func (s *Store) DeleteRecord(device, collection, name string) error {
	if !validRecordName(collection) || !validRecordName(name) {
		return errors.New("site: invalid record name")
	}
	return s.locked(device, func(state *deviceState) (bool, error) {
		s.backing.deleteRecord(device, collection, name)
		return false, nil
	})
}

// GetRecord reads a kind's record. It returns false if there is none.
func (s *Store) GetRecord(device, collection, name string, into any) (bool, error) {
	if !validRecordName(collection) || !validRecordName(name) {
		return false, errors.New("site: invalid record name")
	}
	data, found := s.backing.record(device, collection, name)
	if !found {
		return false, nil
	}
	return true, json.Unmarshal(data, into)
}

func validRecordName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.') || name == "." || name == ".." {
			return false
		}
	}
	return true
}

// Record is one stored per-operation record.
type Record struct {
	Device string
	Name   string
	Data   []byte
}

// Records returns every Device's records in a collection.
func (s *Store) Records(collection string) ([]Record, error) {
	if !validRecordName(collection) {
		return nil, errors.New("site: invalid record name")
	}
	return s.backing.records(collection), nil
}

// RewriteRecord replaces a kind's existing record whatever the stored fence,
// so a newer fence can remove secret material from a superseded one. It
// writes nothing if there is no record.
func (s *Store) RewriteRecord(device, collection, name string, value any) error {
	if !validRecordName(collection) || !validRecordName(name) {
		return errors.New("site: invalid record name")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.locked(device, func(state *deviceState) (bool, error) {
		s.backing.replaceRecord(device, collection, name, data)
		return false, nil
	})
}

// memory is a store's state in the process's memory.
type memory struct {
	// states guards each Device's state. It is taken before side.
	states sync.Mutex
	// side guards records, results and run locks, which a change in
	// progress also reads and writes.
	side    sync.Mutex
	devices map[string]*memoryDevice
}

type memoryDevice struct {
	state *deviceState
	// running is the admission key of the worker that holds the run lock.
	running string
	// begun holds the admission keys this process began.
	begun   map[string]bool
	records map[string]map[string][]byte
	results map[string][]byte
	// progress holds each running operation's latest progress result,
	// until its final result is stored.
	progress map[string][]byte
}

// device returns the Device's entry, creating it. The caller holds side.
func (m *memory) device(name string) *memoryDevice {
	found := m.devices[name]
	if found == nil {
		found = &memoryDevice{records: make(map[string]map[string][]byte), results: make(map[string][]byte), progress: make(map[string][]byte)}
		m.devices[name] = found
	}
	return found
}

// clone copies the state deeply enough that a refused change leaves the
// stored state as it was.
func (state *deviceState) clone() *deviceState {
	out := *state
	out.Journal = slices.Clone(state.Journal)
	return &out
}

// change runs change on the Device's state, alone, and keeps the result
// only when change returns true.
func (m *memory) change(ctx context.Context, device string, change func(*deviceState) (bool, error)) error {
	m.states.Lock()
	defer m.states.Unlock()
	state := m.peek(device)
	if state == nil {
		state = &deviceState{Device: device}
	}
	save, err := change(state)
	if err != nil || !save {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.side.Lock()
	defer m.side.Unlock()
	m.device(device).state = state
	return nil
}

// peek returns the Device's state, or nil if it has none.
func (m *memory) peek(device string) *deviceState {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.state != nil {
		return found.state.clone()
	}
	return nil
}

// tryRunLock returns nil if a worker already runs for the Device.
func (m *memory) tryRunLock(device, key string) *runLock {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.running != "" {
		return nil
	}
	found.running = key
	var once sync.Once
	return &runLock{unlock: func() {
		once.Do(func() {
			m.side.Lock()
			defer m.side.Unlock()
			found.running = ""
		})
	}}
}

func (m *memory) running(device string) string {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		return found.running
	}
	return ""
}

func (m *memory) putRecord(device, collection, name string, data []byte) {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.records[collection] == nil {
		found.records[collection] = make(map[string][]byte)
	}
	found.records[collection][name] = data
}

// replaceRecord writes nothing if there is no such record.
func (m *memory) replaceRecord(device, collection, name string, data []byte) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.records[collection][name] != nil {
		found.records[collection][name] = data
	}
}

func (m *memory) deleteRecord(device, collection, name string) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		delete(found.records[collection], name)
	}
}

func (m *memory) record(device, collection, name string) ([]byte, bool) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.records[collection][name] != nil {
		return found.records[collection][name], true
	}
	return nil, false
}

func (m *memory) records(collection string) []Record {
	m.side.Lock()
	defer m.side.Unlock()
	var out []Record
	for _, device := range slices.Sorted(maps.Keys(m.devices)) {
		records := m.devices[device].records[collection]
		for _, name := range slices.Sorted(maps.Keys(records)) {
			out = append(out, Record{Device: device, Name: name, Data: slices.Clone(records[name])})
		}
	}
	return out
}

// putResult stores data unless the name is taken, and reports that.
func (m *memory) putResult(device, name string, data []byte) (taken bool) {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.results[name] != nil {
		return true
	}
	found.results[name] = data
	delete(found.progress, name)
	return false
}

// putProgress stores data unless a final result is stored under the name,
// and reports whether it stored it.
func (m *memory) putProgress(device, name string, data []byte) bool {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.results[name] != nil {
		return false
	}
	found.progress[name] = data
	return true
}

func (m *memory) progressOf(device, name string) ([]byte, bool) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.progress[name] != nil {
		return found.progress[name], true
	}
	return nil, false
}

func (m *memory) forgetProgress(device, name string) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		delete(found.progress, name)
	}
}

func (m *memory) result(device, name string) ([]byte, bool) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.results[name] != nil {
		return found.results[name], true
	}
	return nil, false
}

func (m *memory) results() [][]byte {
	m.side.Lock()
	defer m.side.Unlock()
	var out [][]byte
	for _, device := range slices.Sorted(maps.Keys(m.devices)) {
		results := m.devices[device].results
		for _, name := range slices.Sorted(maps.Keys(results)) {
			out = append(out, results[name])
		}
		// A progress record is offered only until its final result is
		// stored, which deletes it.
		progress := m.devices[device].progress
		for _, name := range slices.Sorted(maps.Keys(progress)) {
			out = append(out, progress[name])
		}
	}
	return out
}

func (m *memory) forgetResult(device, name string) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		delete(found.results, name)
		delete(found.progress, name)
	}
}
