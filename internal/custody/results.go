package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const maxConflicts = 8

var (
	// ErrStaleFence means the result's fence or operation does not match
	// the active operation. The site deletes its copy; custody does not
	// change.
	ErrStaleFence = errors.New("result does not match the active operation's fence")
	// ErrUnavailable means custody does not allow the holder change now.
	ErrUnavailable = errors.New("custody does not allow this change")
	// errContended means custody kept changing under every attempt.
	errContended = errors.New("custody changed under every attempt")
)

// SiteResult is what a site reports for one operation. It always carries the
// operation's fence.
type SiteResult struct {
	Site      string                 `json:"site"`
	Device    string                 `json:"device"`
	Operation ops.OperationReference `json:"operation"`
	Fence     int64                  `json:"fence"`
	// Phase is Dispatched, Verifying, Succeeded or Failed.
	Phase   ops.Phase `json:"phase"`
	Reason  string    `json:"reason,omitempty"`
	Message string    `json:"message,omitempty"`
	// Evidence is the kind's typed evidence as JSON.
	Evidence json.RawMessage `json:"evidence,omitempty"`
	// Cause is the cause the site observed for a failure, from the causes
	// its kind's outcome family declares. The coordinator reads a cause
	// from here, never from the message; one not on the list reads Unknown.
	// A site never names a cause it did not observe.
	Cause ops.CauseReason `json:"cause,omitempty"`
	// StoppedAt is the last declared step the run reached. It chooses
	// words, and is never a proof.
	StoppedAt string `json:"stoppedAt,omitempty"`
	// Unsent means the site's journal holds no step of this run: the site
	// sent the server and the boot endpoint nothing, so no boot window was
	// opened and no media mounted.
	Unsent bool `json:"unsent,omitempty"`
	// FinalPower is the site's one read of the server's power after the
	// operation's last effect, a failed one's after its undo. It is absent
	// when the BMC did not answer. It is a reading, never evidence.
	FinalPower *ops.PowerObservation `json:"finalPower,omitempty"`
}

// update reads custody, applies change and writes it with the
// resourceVersion just read. On a conflict it reads again and calls change
// again on the new custody: it never retries a stale decision.
func (c *Coordinator) update(ctx context.Context, name string, change func(*ops.DeviceCustody) error) error {
	for range maxConflicts {
		custody := &ops.DeviceCustody{}
		if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: name}, custody); err != nil {
			return err
		}
		if err := change(custody); err != nil {
			return err
		}
		if err := c.Client.Update(ctx, custody); err == nil {
			return nil
		} else if !apierrors.IsConflict(err) {
			return err
		}
	}
	return errContended
}

// errNoChange stops update without writing.
var errNoChange = errors.New("no change")

func ignoreNoChange(err error) error {
	if errors.Is(err, errNoChange) {
		return nil
	}
	return err
}

// OperationKey is the site's name for one admission of an operation: its
// lowercased kind, name and fence. A same-name operation admitted later has
// a higher fence and so another key. It is a valid site record and file
// name: a name too long for that is replaced by its digest.
func OperationKey(reference ops.OperationReference, fence int64) string {
	kind, suffix := strings.ToLower(reference.Kind), "."+strconv.FormatInt(fence, 10)
	if key := kind + "." + reference.Name + suffix; len(key) <= maxOperationKey {
		return key
	}
	sum := sha256.Sum256([]byte(reference.Name))
	return kind + "." + hex.EncodeToString(sum[:])[:32] + suffix
}

// maxOperationKey is the site store's limit on a record name.
const maxOperationKey = 128

// AcceptResult records a site result in custody. A result whose fence or
// operation does not match the active operation changes nothing and returns
// ErrStaleFence, so the site deletes its copy. A final result whose evidence
// is missing or invalid ends the operation Failed with InvalidEvidence.
func (c *Coordinator) AcceptResult(ctx context.Context, result SiteResult) error {
	// The evidence hook validates against the operation it is for. It is
	// read only when there is evidence to check; a result for an
	// unregistered kind is rejected as stale below.
	// The operation is read by name here and matched to custody's admission
	// fence below: a stopped operation's result carries the stop's fence,
	// not the fence it was admitted at.
	var operation ops.Operation
	if kind := c.Registry.Kind(result.Operation.Kind); kind != nil && len(result.Evidence) != 0 {
		found := kind.New()
		if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: result.Operation.Name}, found); err == nil {
			operation = found
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	// A success of a kind that writes the boot disk records the drives
	// discovery last read in the server on its boot disk record. No other
	// result reads the Device.
	var device *inventory.Device
	if kind := c.Registry.Kind(result.Operation.Kind); result.Phase == ops.PhaseSucceeded && kind != nil && kind.Disk != "" {
		found, err := c.device(ctx, result.Device)
		if err != nil {
			return err
		}
		device = found
	}
	var err error
	stale := false
	err = c.update(ctx, result.Device, func(custody *ops.DeviceCustody) error {
		stale = false
		spec := &custody.Spec
		active := spec.ActiveOperation
		kind := c.Registry.Kind(result.Operation.Kind)
		// A retry after a lost response to an accepted result is accepted
		// again without a write.
		if last := *c.resultSlot(spec, result.Operation.Kind); active == nil && last != nil && last.OperationReference == result.Operation && last.Fence == result.Fence && last.Phase == result.Phase {
			return errNoChange
		}
		// A stopping operation accepts only a result at the stop's fence, so
		// nothing the stopped worker reports under the old fence counts.
		if staleFor(active, result, kind) {
			stale = true
			return errNoChange
		}
		operation := operation
		if operation != nil && !admittedAt(operation, active.Fence) {
			operation = nil
		}
		switch result.Phase {
		case ops.PhaseDispatched, ops.PhaseVerifying:
			if progressRank(result.Phase) <= progressRank(active.Phase) {
				return errNoChange
			}
			// Progress evidence is checked as a final result's is. Evidence
			// the coordinator cannot accept ends the operation, so a
			// requester never reads what the kind's check refused.
			if len(result.Evidence) != 0 {
				if kind.Evidence == nil || operation == nil {
					c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the site sent progress evidence that cannot be checked", nil)
					return nil
				}
				canonical, err := kind.Evidence(operation, result.Evidence)
				if err != nil {
					c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the progress evidence is invalid: "+err.Error(), nil)
					return nil
				}
				active.Progress = &runtime.RawExtension{Raw: canonical}
			}
			active.Phase = result.Phase
			return nil
		case ops.PhaseSucceeded, ops.PhaseFailed:
		default:
			return fmt.Errorf("a site cannot report phase %q", result.Phase)
		}
		// A worker reports only reasons that are shared or that its kind
		// declares.
		reason, message := result.Reason, result.Message
		if reason != "" && !c.Registry.Declared(kind.GVK.Kind, reason, RaisedByWorker) {
			reason, message = ReasonUndeclared, fmt.Sprintf("the site reported %s, which %s does not declare", reason, kind.GVK.Kind)
		}
		// A stopped operation that the site settled says so. A failure keeps
		// the site's reason, which says what could not be proven.
		if active.Stop != nil && result.Phase == ops.PhaseSucceeded {
			reason, message = ReasonStopped, stopMessage(active.Stop.Reason)
		}
		result.Reason, result.Message = reason, message
		var evidence []byte
		if result.Phase == ops.PhaseSucceeded && kind.EvidenceRequired && len(result.Evidence) == 0 {
			c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the kind requires evidence, and the site sent none", &result)
			return nil
		}
		if len(result.Evidence) != 0 {
			if kind.Evidence == nil {
				c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the kind records no evidence, and the site sent some", &result)
				return nil
			}
			if operation == nil {
				c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the operation is missing, so its evidence cannot be checked", &result)
				return nil
			}
			canonical, err := kind.Evidence(operation, result.Evidence)
			if err != nil {
				c.failActive(ctx, custody, *active, ReasonInvalidEvidence, err.Error(), &result)
				return nil
			}
			evidence = canonical
		}
		if result.Phase == ops.PhaseSucceeded && kind.ProvesSuccess != nil {
			if err := kind.ProvesSuccess(c.asFinished(operation, *active), evidence); err != nil {
				c.failActive(ctx, custody, *active, ReasonInvalidEvidence, "the evidence does not prove the success: "+err.Error(), &result)
				return nil
			}
		}
		device := device
		if device != nil && custody.Labels[ops.LabelDeviceUID] != string(device.UID) {
			device = nil
		}
		c.finishActive(ctx, custody, *active, result.Phase, result.Reason, result.Message, evidence, &result, operation, device)
		return nil
	})
	if err := ignoreNoChange(err); err != nil {
		return err
	}
	if stale {
		return ErrStaleFence
	}
	return nil
}

// ResultStale reports whether AcceptResult would refuse the result as
// stale, and reads custody without changing it. A result for a Device with
// no custody is stale.
func (c *Coordinator) ResultStale(ctx context.Context, result SiteResult) (bool, error) {
	state := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.config().Namespace, Name: result.Device}, state); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return staleFor(state.Spec.ActiveOperation, result, c.Registry.Kind(result.Operation.Kind)), nil
}

func staleFor(active *ops.ActiveOperation, result SiteResult, kind *Kind) bool {
	return active == nil || active.OperationReference != result.Operation || active.CurrentFence() != result.Fence || kind == nil
}

// asFinished is the operation a proof of success checks: a copy whose
// admission time, deadline and snapshot come from custody, the authoritative
// record, rather than from status, and whose finish time is now.
func (c *Coordinator) asFinished(operation ops.Operation, active ops.ActiveOperation) ops.Operation {
	proof := operation.DeepCopyObject().(ops.Operation)
	status := proof.OperationStatus()
	admitted, deadline, finished, snapshot := active.AdmittedAt, active.Deadline, metav1.NewTime(c.now()), active.Snapshot
	status.AdmittedAt, status.Deadline, status.FinishedAt, status.Snapshot = &admitted, &deadline, &finished, &snapshot
	return proof
}

func progressRank(phase ops.Phase) int {
	return slices.Index([]ops.Phase{ops.PhaseAdmitted, ops.PhaseDispatched, ops.PhaseVerifying}, phase)
}

// Claim moves a free Device to the allocation with one conditional update.
// The allocator decides with this update, never with the advisory Available
// condition. A claim that already names the allocation succeeds, so a retry
// after a lost response does not claim a second server.
//
// deviceUID is the Device incarnation the allocation was made against, from
// its device-uid label. Each attempt of the conditional update reads the
// Device again and requires both it and custody's label to name that
// incarnation, so a Device recreated after selection is never claimed for an
// allocation made against the earlier one.
//
// Each took is called just before each write that takes the Device. The write
// may still fail, or succeed and lose its answer. None is called when the
// allocation already held the Device. The claim records custody's fence on
// the holder, so Unclaim can later show that nothing ran since.
func (c *Coordinator) Claim(ctx context.Context, deviceName string, deviceUID types.UID, allocation string, took ...func()) error {
	return c.claim(ctx, deviceName, deviceUID, allocation, "", 0, claimPlain, took)
}

// ClaimAdopted claims a Device for an allocation that adopts its server, as
// Claim does, and records in the same write that the boot disk holds a
// workload Fleet did not install.
func (c *Coordinator) ClaimAdopted(ctx context.Context, deviceName string, deviceUID types.UID, allocation string, took ...func()) error {
	return c.claim(ctx, deviceName, deviceUID, allocation, "", 0, claimAdopted, took)
}

// claimMode is what a claim checks and records beyond taking the Device.
type claimMode int

const (
	claimPlain claimMode = iota
	// claimNeverHeld requires that no record shows an earlier holder.
	claimNeverHeld
	// claimAdopted records the adopted workload on the boot disk.
	claimAdopted
)

// ClaimNeverHeld claims a Device with no verified wipe, and only while no
// record shows that it, or one of its drives, served another allocation. The
// records are read in the same conditional update that takes the Device. It
// returns ErrHeldMarkDropped while the stored definition drops the marks,
// because their absence then shows nothing.
func (c *Coordinator) ClaimNeverHeld(ctx context.Context, deviceName string, deviceUID types.UID, allocation string, took ...func()) error {
	return c.claim(ctx, deviceName, deviceUID, allocation, "", 0, claimNeverHeld, took)
}

// ClaimAfterWipe claims a Device on the verified wipe admitted at fence, and
// records that wipe, so its proof can still end while the allocation holds the
// Device. It returns ErrHeldMarkDropped while the stored definition drops the
// record.
func (c *Coordinator) ClaimAfterWipe(ctx context.Context, deviceName string, deviceUID types.UID, allocation, wipe string, fence int64, took ...func()) error {
	if wipe == "" || fence < 1 {
		return fmt.Errorf("%w: no verified wipe", ErrUnavailable)
	}
	return c.claim(ctx, deviceName, deviceUID, allocation, wipe, fence, claimPlain, took)
}

func (c *Coordinator) claim(ctx context.Context, deviceName string, deviceUID types.UID, allocation, wipe string, fence int64, mode claimMode, took []func()) error {
	neverHeld := mode == claimNeverHeld
	if deviceUID == "" {
		return fmt.Errorf("%w: the allocation names no Device incarnation", ErrUnavailable)
	}
	return ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		device, err := c.device(ctx, deviceName)
		if err != nil {
			return err
		}
		switch {
		case device == nil, device.UID != deviceUID:
			return fmt.Errorf("%w: the Device is not the incarnation the allocation names", ErrUnavailable)
		case Ending(custody):
			return fmt.Errorf("%w: custody is being deleted", ErrUnavailable)
		case custody.Labels[ops.LabelDeviceUID] != string(deviceUID):
			return fmt.Errorf("%w: custody is for another Device incarnation", ErrUnavailable)
		}
		spec := &custody.Spec
		if spec.Holder.Type == ops.HolderAllocation && spec.Holder.AllocationRef != nil && spec.Holder.AllocationRef.Name == allocation {
			return errNoChange
		}
		if wipe != "" {
			last := CurrentResult(spec)
			if last == nil || last.Kind != "DeviceWipe" || last.Name != wipe || last.Phase != ops.PhaseSucceeded || last.Fence != fence {
				return fmt.Errorf("%w: the verified wipe is no longer current", ErrUnavailable)
			}
			proof := wipeProof(wipe, fence, last.Evidence, last.FinishedAt)
			if moved, err := movedSince(ctx, c.Client, device, proof, false); err != nil {
				return err
			} else if moved != "" {
				return fmt.Errorf("%w: %s", ErrUnavailable, moved)
			}
			spec.WipeProof = proof
		}
		switch {
		case inventory.LifecycleOf(device) != inventory.DeviceActive:
			return fmt.Errorf("%w: the Device is not Active", ErrUnavailable)
		case spec.Holder.Type != ops.HolderNone:
			return fmt.Errorf("%w: the holder is %s", ErrUnavailable, spec.Holder.Type)
		case spec.ActiveOperation != nil:
			return fmt.Errorf("%w: an operation is running on the Device", ErrUnavailable)
		}
		if err := c.claimsExternalWorkload(ctx, device, allocation); err != nil {
			return err
		}
		if runs, err := c.readEarlierRuns(ctx); err != nil {
			return err
		} else if earlier := runs.For(device, c.now()); earlier != nil {
			return fmt.Errorf("%w: %s", ErrUnavailable, earlier)
		}
		// Custody with no holder does not show the server is free while an
		// allocation that held it has not been Released.
		if occupant, err := Occupant(ctx, c.Client, device); err != nil {
			return err
		} else if occupant != "" && occupant != allocation {
			return fmt.Errorf("%w: allocation %s still names the Device", ErrUnavailable, occupant)
		}
		if neverHeld {
			if earlier, err := EarlierHolder(ctx, c.Client, device, allocation); errors.Is(err, ErrServerUnknown) {
				return fmt.Errorf("%w: %w", ErrUnavailable, err)
			} else if err != nil {
				return err
			} else if earlier != "" {
				return fmt.Errorf("%w: %s shows the server had an earlier holder, and no verified wipe since is named", ErrUnavailable, earlier)
			}
		}
		claimFence := spec.Fence
		holder := ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: allocation}, ClaimFence: &claimFence}
		if spec.Held == nil {
			if spec.Held, err = c.heldMark(ctx, deviceName, holder, device); err != nil {
				return err
			}
		} else if _, err := mergeServer(spec.Held, serverOf(device)); err != nil {
			return err
		}
		spec.Holder = holder
		if mode == claimAdopted {
			spec.OperatingSystem = diskAdopted(spec.OperatingSystem, allocation, c.now(), cleanDrives(device))
		}
		if neverHeld || wipe != "" {
			if err := c.keepsMark(ctx, custody); err != nil {
				return err
			}
		}
		for _, report := range took {
			report()
		}
		return nil
	}))
}

// TakeOver lets an allocation go on with a claim that it did not make itself,
// because custody already named it: an earlier attempt, or a deleted allocation
// of the same name, claimed the Device. uid is the allocation as the API server
// returned it, so it existed before custody is written here. An Unclaim that
// looked for the allocation before it existed then fails to write, and looks
// again. It returns ErrUnavailable once custody no longer names the allocation.
func (c *Coordinator) TakeOver(ctx context.Context, deviceName, allocation string, uid types.UID) error {
	return ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		holder := custody.Spec.Holder
		switch {
		case holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != allocation:
			return fmt.Errorf("%w: the claim was undone", ErrUnavailable)
		case custody.Labels[ops.LabelAllocationUID] == string(uid):
			return errNoChange
		}
		if custody.Labels == nil {
			custody.Labels = map[string]string{}
		}
		custody.Labels[ops.LabelAllocationUID] = string(uid)
		return nil
	}))
}

// Unclaim gives back a Device that a claim took for an allocation that is
// over: Released, deleted, or naming another Device. Nothing releases the
// Device otherwise: the allocation's release is over. It is safe to call at any
// time, and again after a crash: it changes nothing while the allocation still
// holds the Device, or once custody names another holder.
//
// The claim recorded custody's fence on the holder. While the fence has not
// moved, no operation was admitted since the Device was free, so the server is
// as clean as it was then and no wipe is skipped. When custody cannot show
// that, because the fence moved, an operation runs, or the holder records no
// claim fence, the Device stays held and Unclaim returns ErrUnavailable. Staff
// then recover it with a DeviceReleaseRecovery.
//
// The allocation is read after custody, so one that is created later must write
// custody before it becomes Active; see TakeOver.
//
// The mark of the server's use stays: custody does not show which claim wrote
// it, and it may name an earlier customer. So it can stay on a server nobody
// used.
func (c *Coordinator) Unclaim(ctx context.Context, deviceName, allocation string) error {
	return client.IgnoreNotFound(ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		spec := &custody.Spec
		holder := spec.Holder
		if holder.Type != ops.HolderAllocation || holder.AllocationRef == nil || holder.AllocationRef.Name != allocation {
			return errNoChange
		}
		if over, err := c.allocationOver(ctx, custody, allocation); err != nil {
			return err
		} else if !over {
			return errNoChange
		}
		if holder.ClaimFence == nil || *holder.ClaimFence != spec.Fence || spec.ActiveOperation != nil {
			return fmt.Errorf("%w: custody does not show that nothing ran since the claim, so it stays held for allocation %s", ErrUnavailable, allocation)
		}
		spec.Holder = ops.Holder{Type: ops.HolderNone}
		// Nothing ran since the claim, so an adoption it recorded is
		// undone with it.
		spec.OperatingSystem = diskUnadopted(spec.OperatingSystem, allocation)
		return nil
	})))
}

// allocationOver reports whether the allocation is Released, deleted, or names
// another Device, so that it no longer holds this one.
func (c *Coordinator) allocationOver(ctx context.Context, custody *ops.DeviceCustody, allocation string) (bool, error) {
	current := &metal.MachineAllocation{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: custody.Namespace, Name: allocation}, current); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return current.Status.Phase == metal.AllocationReleased || current.Spec.DeviceRef.Name != custody.Name, nil
}

// BeginRelease moves an allocated Device to Release with every gate open. An
// active operation keeps running under the same fence.
func (c *Coordinator) BeginRelease(ctx context.Context, deviceName, allocation string) error {
	return ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		spec := &custody.Spec
		if spec.Holder.AllocationRef == nil || spec.Holder.AllocationRef.Name != allocation {
			return fmt.Errorf("%w: the allocation does not hold the Device", ErrUnavailable)
		}
		switch spec.Holder.Type {
		case ops.HolderRelease:
			return errNoChange
		case ops.HolderAllocation:
		default:
			return fmt.Errorf("%w: the holder is %s", ErrUnavailable, spec.Holder.Type)
		}
		spec.Holder = ops.Holder{Type: ops.HolderRelease, AllocationRef: spec.Holder.AllocationRef, OpenGates: slices.Clone(ops.ReleaseGates)}
		return nil
	}))
}

// CloseGate removes one release gate after the release controller reports
// its evidence. A gate the coordinator does not know stays open. The Device
// returns to None on a later reconcile, once no gate or operation remains.
func (c *Coordinator) CloseGate(ctx context.Context, deviceName, allocation string, gate ops.ReleaseGate) error {
	if !slices.Contains(ops.ReleaseGates, gate) {
		return fmt.Errorf("%w: unknown release gate %q stays open", ErrUnavailable, gate)
	}
	return ignoreNoChange(c.update(ctx, deviceName, func(custody *ops.DeviceCustody) error {
		spec := &custody.Spec
		if spec.Holder.Type != ops.HolderRelease || spec.Holder.AllocationRef == nil || spec.Holder.AllocationRef.Name != allocation {
			return fmt.Errorf("%w: the allocation is not releasing the Device", ErrUnavailable)
		}
		if !slices.Contains(spec.Holder.OpenGates, gate) {
			return errNoChange
		}
		// Only the recovery that holds the Device shows it clean.
		if gate == ops.GateCleaning && spec.Holder.Recovery != nil {
			return fmt.Errorf("%w: recovery %s holds the Device, so only it closes the Cleaning gate", ErrUnavailable, spec.Holder.Recovery.Name)
		}
		spec.Holder.OpenGates = slices.DeleteFunc(slices.Clone(spec.Holder.OpenGates), func(open ops.ReleaseGate) bool { return open == gate })
		return nil
	}))
}

// finalPower is the site's final power reading when it fits the schema, or
// nil.
func (r *SiteResult) finalPower() *ops.PowerObservation {
	if r == nil || r.FinalPower == nil || r.FinalPower.State == "" || len(r.FinalPower.State) > 32 || r.FinalPower.ObservedAt.IsZero() {
		return nil
	}
	power := *r.FinalPower
	return &power
}
