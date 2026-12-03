// Package site runs admitted Device operations at the site that can reach the
// server, as proposed in datum-cloud/fleet#174 at d4d17f9.
//
// The framework owns everything a kind must not implement itself: the
// per-Device fence, the per-Device journal, stopping older workers, the
// credential lookup, the TLS pin and identity checks, the deadline, and the
// result that carries the fence. A kind supplies only its pre-effect checks,
// its journaled steps, how it observes after a lost response, and its typed
// evidence.
//
// Increment B is inert: nothing delivers assignments to it until the cutover
// in Increment C.
package site

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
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
	CutoverLineage  string `json:"cutoverLineage,omitempty"`
	cutoverBaseline bool
	Completions     map[string]string `json:"completions,omitempty"`
	observedStatus  map[string]any
	revision        string
	Unknown         bool             `json:"outcomeUnknown,omitempty"`
	Review          string           `json:"quiescenceReview,omitempty"`
	Claim           string           `json:"claim,omitempty"`
	Finished        bool             `json:"finished,omitempty"`
	Identity        *journalIdentity `json:"identity,omitempty"`
	RecoveryDigest  string           `json:"recoveryDigest,omitempty"`
	Admission       *Assignment      `json:"commissioningAdmission,omitempty"`
	Binding         *MemberBinding   `json:"memberBinding,omitempty"`
	Device          string           `json:"device"`
	// Fence is the highest fence the site has seen for the Device.
	Fence int64 `json:"fence"`
	// Stopped is the highest fence for which every older worker is known to
	// have stopped. The coordinator reads it as the site's fence report.
	Stopped int64   `json:"stopped"`
	Journal []Entry `json:"journal,omitempty"`
}

// Store is the site's per-Device fence store and journal. NewStore keeps it
// in the process's memory: a site that restarts forgets every fence, journal,
// record and result, and any run in progress. A DeviceRecovery restores
// service to a Device the site forgot.
type Store struct {
	approvalIdentity  *journalIdentity
	successor         *custody.CutoverSuccessor
	approvalAuthorize func(context.Context) error
	inspectionOnly    bool
	claim             string
	remote            *kubeJournal
	memberLedger      string
	binding           *MemberBinding
	// root is the shared directory of a store OpenStore opened. It is
	// empty for a store in memory.
	root    string
	backing backing
	now     func() time.Time
}

// backing is where a store keeps its state. Every method is safe for
// concurrent use.
type backing interface {
	// change runs change on the Device's state, alone, and keeps the result
	// only when change returns true.
	change(ctx context.Context, device string, binding *MemberBinding, change func(*deviceState) (bool, error)) error
	// peek returns the Device's state, or nil if it has none.
	peek(device string, binding *MemberBinding) (*deviceState, error)
	// tryRunLock returns nil if a worker already runs for the Device.
	tryRunLock(device string) (*runLock, error)
	putRecord(device, collection, name string, data []byte) error
	// replaceRecord writes nothing if there is no such record.
	replaceRecord(device, collection, name string, data []byte) error
	deleteRecord(device, collection, name string) error
	record(device, collection, name string) ([]byte, bool, error)
	// records returns a collection's records, of one Device if only is set.
	records(collection, only string) ([]Record, error)
	// putResult stores data unless the name is taken, and reports that.
	putResult(device, name string, data []byte) (taken bool, err error)
	result(device, name string) ([]byte, bool, error)
	results() ([][]byte, error)
	forgetResult(device, name string) error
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
	if s.remote != nil {
		return s.remote.change(ctx, s, device, change)
	}
	if device == "" {
		return errors.New("site: a Device is required")
	}
	if s.binding != nil && device != s.binding.Device {
		return errors.New("site: unenrolled Device")
	}
	return s.backing.change(ctx, device, s.binding, change)
}

// Raise stores fence as the Device's highest fence. A fence below the stored
// one is refused. An equal fence is accepted again: delivery is replayed from
// custody after a crash.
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
		if s.remote != nil {
			return false, ErrStaleFence
		}
		state.Fence = fence
		return true, nil
	})
}

// Current returns the Device's stored fence and the fence for which older
// workers are confirmed stopped.
func (s *Store) Current(device string) (fence, stopped int64, err error) {
	err = s.locked(device, func(state *deviceState) (bool, error) {
		fence, stopped = state.Fence, state.Stopped
		return false, nil
	})
	return fence, stopped, err
}

// Peek reads a Device's fences.
func (s *Store) Peek(device string) (fence, stopped int64, err error) {
	report, err := s.PeekFence(device)
	return report.Seen, report.Stopped, err
}

func (s *Store) PeekFence(device string) (custody.SiteFence, error) {
	if s.remote != nil {
		var report custody.SiteFence
		err := s.locked(device, func(state *deviceState) (bool, error) {
			report = custody.SiteFence{Seen: state.Fence, Stopped: state.Stopped}
			if state.Finished {
				report.RecoveryDigest = state.RecoveryDigest
			}
			return false, nil
		})
		return report, err
	}
	state, err := s.backing.peek(device, s.binding)
	if err != nil || state == nil {
		return custody.SiteFence{}, err
	}
	report := custody.SiteFence{Seen: state.Fence, Stopped: state.Stopped}
	if admission := state.Admission; state.RecoveryDigest != "" && s.binding != nil && admission != nil && admission.Operation.Kind == "DeviceRecovery" && admission.Fence == state.Stopped && state.Fence == state.Stopped && s.binding.Accepts(*admission) {
		digest, err := admission.Digest()
		if err != nil {
			return custody.SiteFence{}, err
		}
		if digest == state.RecoveryDigest {
			report.RecoveryDigest = digest
		}
	}
	return report, nil
}

// ConfirmStopped records that no worker below fence still runs for the
// Device. It is refused if fence is no longer the stored fence.
func (s *Store) ConfirmStopped(device string, fence int64) error {
	return s.confirmStopped(context.Background(), device, fence, "")
}

func (s *Store) confirmStopped(ctx context.Context, device string, fence int64, recoveryDigest string) error {
	return s.lockedContext(ctx, device, func(state *deviceState) (bool, error) {
		if s.remote != nil && (s.claim == "" || state.Claim != s.claim) {
			return false, errJournalHeld
		}
		if fence != state.Fence {
			return false, ErrStaleFence
		}
		if recoveryDigest != "" && s.remote != nil {
			if state.Identity == nil || state.Identity.Kind != "DeviceRecovery" || state.Identity.Digest != recoveryDigest {
				return false, ErrStaleFence
			}
		} else if recoveryDigest != "" {
			if state.Admission == nil {
				return false, ErrStaleFence
			}
			retained, err := state.Admission.Digest()
			if err != nil || retained != recoveryDigest {
				return false, ErrStaleFence
			}
		}
		if state.Stopped >= fence && (recoveryDigest == "" || state.RecoveryDigest == recoveryDigest) {
			return false, nil
		}
		if s.remote == nil || recoveryDigest == "" {
			state.Stopped = fence
		}
		state.RecoveryDigest = recoveryDigest
		return true, nil
	})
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
	return s.intend(device, fence, operation, step, payload, "")
}

func (s *Store) intend(device string, fence int64, operation, step string, payload json.RawMessage, claim string) (StepState, json.RawMessage, error) {
	if len(payload) > maxPayload {
		return "", nil, fmt.Errorf("site: a step payload is at most %d bytes", maxPayload)
	}
	var prior StepState
	var recorded json.RawMessage
	err := s.locked(device, func(state *deviceState) (bool, error) {
		if s.remote != nil && (claim == "" || state.Claim != claim || state.Identity == nil || operation != custody.OperationKey(ops.OperationReference{Kind: state.Identity.Kind, Name: state.Identity.Name}, fence)) {
			return false, errJournalHeld
		}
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
	return s.done(device, fence, operation, step, "")
}

func (s *Store) done(device string, fence int64, operation, step, claim string) error {
	return s.locked(device, func(state *deviceState) (bool, error) {
		if s.remote != nil && (state.Claim != claim || claim == "" || fence != state.Fence) {
			return false, errJournalHeld
		}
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
		if s.remote == nil {
			state.Journal[index].At = s.now().UTC()
		}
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
type runLock struct {
	claim       string
	file        *os.File
	unlock      func()
	finishClaim func(context.Context, *custody.SiteResult) error
}

func (s *Store) tryRunLock(device string) (*runLock, error) {
	return s.backing.tryRunLock(device)
}

func (l *runLock) release() {
	if l.file != nil {
		l.file.Close()
	}
	if l.unlock != nil {
		l.unlock()
	}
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
		if s.remote != nil && (s.claim == "" || state.Claim != s.claim || fence != state.Fence) {
			return false, errJournalHeld
		}
		if fence < state.Fence {
			return false, ErrStaleFence
		}
		return false, s.backing.putRecord(device, collection, name, data)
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
		if s.remote != nil && (s.claim == "" || state.Claim != s.claim) {
			return false, errJournalHeld
		}
		return false, s.backing.deleteRecord(device, collection, name)
	})
}

// GetRecord reads a kind's record. It returns false if there is none.
func (s *Store) GetRecord(device, collection, name string, into any) (bool, error) {
	if !validRecordName(collection) || !validRecordName(name) {
		return false, errors.New("site: invalid record name")
	}
	data, found, err := s.backing.record(device, collection, name)
	if err != nil || !found {
		return false, err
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
	only := ""
	if s.remote != nil {
		only = s.binding.Device
	}
	return s.backing.records(collection, only)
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
		if s.remote != nil && (s.claim == "" || state.Claim != s.claim) {
			return false, errJournalHeld
		}
		return false, s.backing.replaceRecord(device, collection, name, data)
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
	state   *deviceState
	running bool
	records map[string]map[string][]byte
	results map[string][]byte
}

// device returns the Device's entry, creating it. The caller holds side.
func (m *memory) device(name string) *memoryDevice {
	found := m.devices[name]
	if found == nil {
		found = &memoryDevice{records: make(map[string]map[string][]byte), results: make(map[string][]byte)}
		m.devices[name] = found
	}
	return found
}

// clone copies the state deeply enough that a refused change leaves the
// stored state as it was.
func (state *deviceState) clone() *deviceState {
	out := *state
	out.Completions = maps.Clone(state.Completions)
	out.Journal = slices.Clone(state.Journal)
	if state.Identity != nil {
		identity := *state.Identity
		out.Identity = &identity
	}
	if state.Admission != nil {
		admission := *state.Admission
		out.Admission = &admission
	}
	return &out
}

func (m *memory) change(ctx context.Context, device string, _ *MemberBinding, change func(*deviceState) (bool, error)) error {
	m.states.Lock()
	defer m.states.Unlock()
	state, err := m.peek(device, nil)
	if err != nil {
		return err
	}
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

func (m *memory) peek(device string, _ *MemberBinding) (*deviceState, error) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.state != nil {
		return found.state.clone(), nil
	}
	return nil, nil
}

func (m *memory) tryRunLock(device string) (*runLock, error) {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.running {
		return nil, nil
	}
	found.running = true
	var once sync.Once
	return &runLock{unlock: func() {
		once.Do(func() {
			m.side.Lock()
			defer m.side.Unlock()
			found.running = false
		})
	}}, nil
}

func (m *memory) putRecord(device, collection, name string, data []byte) error {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.records[collection] == nil {
		found.records[collection] = make(map[string][]byte)
	}
	found.records[collection][name] = data
	return nil
}

func (m *memory) replaceRecord(device, collection, name string, data []byte) error {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.records[collection][name] != nil {
		found.records[collection][name] = data
	}
	return nil
}

func (m *memory) deleteRecord(device, collection, name string) error {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		delete(found.records[collection], name)
	}
	return nil
}

func (m *memory) record(device, collection, name string) ([]byte, bool, error) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.records[collection][name] != nil {
		return found.records[collection][name], true, nil
	}
	return nil, false, nil
}

func (m *memory) records(collection, only string) ([]Record, error) {
	m.side.Lock()
	defer m.side.Unlock()
	var out []Record
	for _, device := range slices.Sorted(maps.Keys(m.devices)) {
		if only != "" && device != only {
			continue
		}
		records := m.devices[device].records[collection]
		for _, name := range slices.Sorted(maps.Keys(records)) {
			out = append(out, Record{Device: device, Name: name, Data: slices.Clone(records[name])})
		}
	}
	return out, nil
}

func (m *memory) putResult(device, name string, data []byte) (bool, error) {
	m.side.Lock()
	defer m.side.Unlock()
	found := m.device(device)
	if found.results[name] != nil {
		return true, nil
	}
	found.results[name] = data
	return false, nil
}

func (m *memory) result(device, name string) ([]byte, bool, error) {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil && found.results[name] != nil {
		return found.results[name], true, nil
	}
	return nil, false, nil
}

func (m *memory) results() ([][]byte, error) {
	m.side.Lock()
	defer m.side.Unlock()
	var out [][]byte
	for _, device := range slices.Sorted(maps.Keys(m.devices)) {
		results := m.devices[device].results
		for _, name := range slices.Sorted(maps.Keys(results)) {
			out = append(out, results[name])
		}
	}
	return out, nil
}

func (m *memory) forgetResult(device, name string) error {
	m.side.Lock()
	defer m.side.Unlock()
	if found := m.devices[device]; found != nil {
		delete(found.results, name)
	}
	return nil
}
