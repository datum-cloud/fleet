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
type Results struct{ store *Store }

func NewResults(store *Store) *Results { return &Results{store: store} }

// Stored is one result the site holds, with its "<namespace>/<name>" Device.
type Stored struct {
	Device string             `json:"device"`
	Result custody.SiteResult `json:"result"`
}

// Put stores a result, named by its operation UID and fence, unless one is
// already stored for them. A stored result is final: a redelivered
// assignment never replaces it, so a success still waiting for delivery
// cannot be lost, and Deliver never deletes a result it did not offer. Put
// returns the result that is stored.
func (r *Results) Put(device string, result custody.SiteResult) (custody.SiteResult, error) {
	if r.store.remote != nil {
		err := r.store.locked(device, func(state *deviceState) (bool, error) {
			if state.Claim == "" || state.Claim != r.store.claim || state.Fence != result.Fence || state.Identity == nil || state.Identity.Digest != result.AssignmentDigest {
				return false, errJournalHeld
			}
			return false, nil
		})
		if err != nil {
			return result, err
		}
	}
	data, err := json.Marshal(Stored{Device: device, Result: result})
	if err != nil {
		return result, err
	}
	taken, err := r.store.backing.putResult(device, resultName(result), data)
	if err != nil || !taken {
		return result, err
	}
	stored, found, err := r.Get(device, result.Operation, result.Fence)
	if err != nil || !found {
		return result, errors.New("site: a stored result is unreadable")
	}
	return stored, nil
}

// Get returns the stored result for an operation and fence.
func (r *Results) Get(device string, operation ops.OperationReference, fence int64) (custody.SiteResult, bool, error) {
	data, found, err := r.store.backing.result(device, resultName(custody.SiteResult{Operation: operation, Fence: fence}))
	if err != nil || !found {
		return custody.SiteResult{}, false, err
	}
	var stored Stored
	if err := json.Unmarshal(data, &stored); err != nil {
		return custody.SiteResult{}, false, errors.New("site: a stored result is unreadable")
	}
	if r.store.remote != nil {
		err := r.store.locked(device, func(state *deviceState) (bool, error) {
			if stored.Device != device || stored.Result.Operation != operation || stored.Result.Fence != fence || state.Fence < fence || (state.Fence == fence && (state.Identity == nil || state.Identity.Digest != stored.Result.AssignmentDigest || !state.Finished)) {
				return false, errJournalHeld
			}
			encoded, err := json.Marshal(stored.Result)
			if err != nil || state.Completions[stored.Result.AssignmentDigest] != journalDigest(encoded) {
				return false, errJournalHeld
			}
			return false, nil
		})
		if err != nil {
			return custody.SiteResult{}, false, err
		}
	}
	return stored.Result, true, nil
}

func resultName(result custody.SiteResult) string {
	return custody.OperationKey(result.Operation, result.Fence)
}

func jsonInt(value int64) string { data, _ := json.Marshal(value); return string(data) }

// Pending returns every stored result, in a stable order.
func (r *Results) Pending() ([]Stored, error) {
	all, err := r.store.backing.results()
	if err != nil {
		return nil, err
	}
	var out []Stored
	for _, data := range all {
		var stored Stored
		if err := json.Unmarshal(data, &stored); err != nil {
			return nil, errors.New("site: a stored result is unreadable")
		}
		if r.store.remote != nil {
			result, ok, err := r.Get(stored.Device, stored.Result.Operation, stored.Result.Fence)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			stored.Result = result
		}
		out = append(out, stored)
	}
	return out, nil
}

// Forget deletes the site's copy of a result after the coordinator accepted
// it or rejected it for a stale fence.
func (r *Results) Forget(device string, result custody.SiteResult) error {
	return r.store.backing.forgetResult(device, resultName(result))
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
