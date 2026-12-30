package site

import (
	"context"
	"encoding/json"
	"errors"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// Results is the site's copy of each result until the coordinator accepts or
// rejects it. Results live in the store, beside the Device's journal.
type Results struct {
	store *Store
	// activity is each running assignment's step report, in memory only.
	activity activities
}

func NewResults(store *Store) *Results { return &Results{store: store} }

// Stored is one result the site holds, with its "<namespace>/<name>" Device.
type Stored struct {
	Device string             `json:"device"`
	Result custody.SiteResult `json:"result"`
	// Steps is the run's final step list, which a handoff carries with a
	// final result. It is progress, never part of the result: the
	// coordinator merges it into the operation's kept step record before it
	// accepts the result.
	Steps []custody.SiteStep `json:"steps,omitempty"`
}

// Put stores a result, named by its operation UID and fence, unless one is
// already stored for them. A stored result is final: a redelivered
// assignment never replaces it, so a success still waiting for delivery
// cannot be lost, and Deliver never deletes a result it did not offer. Put
// returns the result that is stored.
func (r *Results) Put(device string, result custody.SiteResult) (custody.SiteResult, error) {
	data, err := json.Marshal(Stored{Device: device, Result: result})
	if err != nil {
		return result, err
	}
	if !r.store.backing.putResult(device, resultName(result), data) {
		return result, nil
	}
	stored, found, err := r.Get(device, result.Operation, result.Fence)
	if err != nil || !found {
		return result, errors.New("site: a stored result is unreadable")
	}
	return stored, nil
}

// Get returns the stored result for an operation and fence.
func (r *Results) Get(device string, operation ops.OperationReference, fence int64) (custody.SiteResult, bool, error) {
	data, found := r.store.backing.result(device, resultName(custody.SiteResult{Operation: operation, Fence: fence}))
	if !found {
		return custody.SiteResult{}, false, nil
	}
	var stored Stored
	if err := json.Unmarshal(data, &stored); err != nil {
		return custody.SiteResult{}, false, errors.New("site: a stored result is unreadable")
	}
	return stored.Result, true, nil
}

func resultName(result custody.SiteResult) string {
	return custody.OperationKey(result.Operation, result.Fence)
}

// Pending returns every stored result, in a stable order.
func (r *Results) Pending() ([]Stored, error) {
	var out []Stored
	for _, data := range r.store.backing.results() {
		var stored Stored
		if err := json.Unmarshal(data, &stored); err != nil {
			return nil, errors.New("site: a stored result is unreadable")
		}
		out = append(out, stored)
	}
	return out, nil
}

// Progress stores a running operation's progress result: phase Dispatched
// or Verifying, with the evidence the kind publishes while it runs, such as
// a management session's connection details. It replaces the operation's
// earlier progress, and stores nothing once the final result is stored,
// which deletes it. Pending offers it until then, so it reaches the
// coordinator on the same path as a final result.
func (r *Results) Progress(device string, result custody.SiteResult) error {
	if !Progressing(result.Phase) {
		return errors.New("site: a progress result is Dispatched or Verifying")
	}
	data, err := json.Marshal(Stored{Device: device, Result: result})
	if err != nil {
		return err
	}
	r.store.backing.putProgress(device, resultName(result), data)
	return nil
}

// Progressed returns the stored progress result for an operation and
// fence, which exists only until its final result is stored.
func (r *Results) Progressed(device string, operation ops.OperationReference, fence int64) (custody.SiteResult, bool, error) {
	data, found := r.store.backing.progressOf(device, resultName(custody.SiteResult{Operation: operation, Fence: fence}))
	if !found {
		return custody.SiteResult{}, false, nil
	}
	var stored Stored
	if err := json.Unmarshal(data, &stored); err != nil {
		return custody.SiteResult{}, false, errors.New("site: a stored result is unreadable")
	}
	return stored.Result, true, nil
}

// Progressing reports whether a site result of this phase is progress,
// not a final result.
func Progressing(phase ops.Phase) bool {
	return phase == ops.PhaseDispatched || phase == ops.PhaseVerifying
}

// Forget deletes the site's copy of a result after the coordinator accepted
// it or rejected it for a stale fence. Forgetting a progress result deletes
// only the progress; forgetting a final result deletes both.
func (r *Results) Forget(device string, result custody.SiteResult) error {
	if Progressing(result.Phase) {
		r.store.backing.forgetProgress(device, resultName(result))
		return nil
	}
	r.store.backing.forgetResult(device, resultName(result))
	r.forgetActivity(device, result.Operation, result.Fence)
	return nil
}

// Deliver offers every stored result to accept, which reports it to the
// coordinator. The site deletes its copy once the coordinator accepts it or
// rejects it for a stale fence. Any other error keeps the copy for the next
// delivery.
func (r *Results) Deliver(ctx context.Context, accept func(context.Context, custody.SiteResult) error) error {
	pending, err := r.Pending()
	if err != nil {
		return err
	}
	var failed error
	for _, stored := range pending {
		err := accept(ctx, stored.Result)
		if err != nil && !errors.Is(err, custody.ErrStaleFence) {
			failed = errors.Join(failed, err)
			continue
		}
		if err := r.Forget(stored.Device, stored.Result); err != nil {
			return err
		}
	}
	return failed
}
