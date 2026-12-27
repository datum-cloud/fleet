package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// ErrBegun is wrapped by a Beginnings error that itself shows a site
// process began the assignment, such as a result already published for it.
var ErrBegun = errors.New("site: a site process began the assignment")

// ErrRecordInDoubt is wrapped by a Beginnings error that says the record is
// absent and that its absence proves nothing, because it may have been lost.
var ErrRecordInDoubt = errors.New("site: the begun record may have been lost")

type (
	finishFunc func(phase ops.Phase, reason, message string, evidence []byte) (custody.SiteResult, error)
	failFunc   func(reason, message string, cause error, evidence []byte) (custody.SiteResult, error)
)

// settle runs a stop assignment once it holds the run lock, so the run it
// stops has stopped and its journal is final. It never runs the kind. It
// observes each step the run journaled and did not mark done, and stores
// the result at the stop's fence: Succeeded with reason Stopped when every
// step is proven, and Failed when one is not or the run's outcome is
// unknown. Like any worker, a settle stopped from outside stores nothing.
func (r *Runner) settle(parent context.Context, assignment Assignment, finish finishFunc, failWith failFunc) (custody.SiteResult, error) {
	fail := func(reason, message string, cause error) (custody.SiteResult, error) {
		return failWith(reason, message, cause, nil)
	}
	ctx, cancel := context.WithTimeout(parent, r.settleWithin())
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		r.watch(ctx, assignment, stop)
	}()
	defer func() {
		stop(nil)
		<-watching
	}()

	stopper, ok := r.Kinds[assignment.Operation.Kind].(Stopper)
	if !ok {
		return fail(ReasonUnsupportedKind, "this site runs no stoppable worker for the kind", nil)
	}
	run := assignment.Run()
	journal, err := r.Store.Journal(assignment.Device)
	if err != nil {
		return custody.SiteResult{}, err
	}
	var entries []Entry
	for _, entry := range journal {
		if entry.Operation == run.Key() {
			entries = append(entries, entry)
		}
	}
	// With no journal of the run here, the begun record says whether any
	// site process began it. None did: nothing was sent. One did and this
	// process did not: its journal is lost, and so is what it sent. The
	// runner never runs such a run again, so a journal here is the whole
	// record of the run.
	if len(entries) == 0 && !r.Store.begunHere(assignment.Device, run.Key()) {
		began, err := r.Begun.Began(ctx, run)
		switch {
		case err != nil && parent.Err() != nil:
			return custody.SiteResult{}, context.Cause(parent)
		case errors.Is(err, ErrBegun):
			began = true
		case errors.Is(err, ErrRecordInDoubt):
			return fail(ReasonStep, "the stopped run's begun record may have been lost; the outcome is unknown", err)
		case err != nil:
			return custody.SiteResult{}, fmt.Errorf("site: the stopped run's begun record could not be read: %w", err)
		}
		if began {
			return fail(ReasonStep, "an earlier site process began the stopped run and its journal is lost; the outcome is unknown", nil)
		}
	}
	work := &Work{Assignment: assignment, store: r.Store, holds: r.Holds}
	settled := make([]SettledStep, 0, len(entries))
	var unproven error
	prepared := false
	for _, entry := range entries {
		step := SettledStep{Name: entry.Step, Payload: entry.Payload, At: entry.At, Proven: entry.State == StepDone}
		if !step.Proven {
			if !prepared {
				if refusal := r.prepareSettle(ctx, work); refusal != nil {
					if parent.Err() != nil {
						return custody.SiteResult{}, context.Cause(parent)
					}
					unproven = errors.Join(unproven, refusal)
				}
				prepared = true
			}
			if work.Connection != nil {
				done, err := stopper.ObserveStep(ctx, work, entry.Step, entry.Payload)
				if parent.Err() != nil {
					return custody.SiteResult{}, context.Cause(parent)
				}
				step.Proven = err == nil && done
				if !step.Proven {
					unproven = errors.Join(unproven, fmt.Errorf("%w: %s", errStepUnobserved, entry.Step), err)
				} else if err := r.Store.Done(assignment.Device, assignment.Fence, run.Key(), entry.Step); err != nil && !errors.Is(err, ErrStaleFence) {
					return custody.SiteResult{}, err
				}
			} else if unproven == nil {
				unproven = fmt.Errorf("%w: %s", errStepUnobserved, entry.Step)
			}
		}
		settled = append(settled, step)
	}
	evidence, err := stopper.Stopped(work, settled)
	if parent.Err() != nil {
		return custody.SiteResult{}, context.Cause(parent)
	}
	if err != nil {
		return fail(ReasonStep, sanitize(err), err)
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return fail(ReasonStep, "the evidence could not be encoded", err)
	}
	if unproven != nil {
		return failWith(ReasonStep, "the stopped run sent a step whose outcome could not be observed", unproven, data)
	}
	return finish(ops.PhaseSucceeded, custody.ReasonStopped, "the run was stopped and every step it sent was proven", data)
}

// prepareSettle runs the framework's checks before a stop reads the server:
// the inputs match the admitted digest, and Access prepares the connection.
// The kind's own pre-effect checks do not run, because a stop sends nothing.
func (r *Runner) prepareSettle(ctx context.Context, work *Work) *custody.Refusal {
	if sum := sha256.Sum256(work.Inputs); "sha256:"+hex.EncodeToString(sum[:]) != work.InputDigest {
		return &custody.Refusal{Reason: ReasonInputMismatch, Message: "the inputs do not match the admitted digest"}
	}
	connection, refusal := r.Access.Prepare(ctx, work.Assignment)
	if refusal != nil {
		return refusal
	}
	work.Connection = connection
	return nil
}
