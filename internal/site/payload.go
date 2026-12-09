package site

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
)

// Payload is an operation's sealed bootstrap data, delivered to the site
// beside its assignment and never inside it. Only that operation's worker
// reads it, and the site deletes it when the operation ends.
type Payload struct {
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
	Salt   []byte `json:"salt"`
	Data   []byte `json:"data"`
}

// Payloads is where a site keeps delivered payloads. A Kubernetes site
// keeps each in its own Secret, which only that operation's worker may get.
type Payloads interface {
	// Get returns the assignment's payload, or nil if none was delivered.
	Get(ctx context.Context, assignment Assignment) (*Payload, error)
	// Delete removes the assignment's payload. It is idempotent.
	Delete(ctx context.Context, assignment Assignment) error
	// Prune removes every payload of the Device delivered below its stored
	// fence. The site calls it whenever it raises a fence, so a superseded
	// operation whose worker never ran leaves no payload behind.
	Prune(ctx context.Context, device string) error
}

// Sealed returns the sealed reference in an assignment's admitted inputs,
// or nil. The reference is read from the inputs, whose digest the
// coordinator admitted, so a transport cannot substitute another payload.
// For inputs that name a bootstrap Secret, it is derived from the digest
// custody recorded in the admission snapshot and the operation's name.
func (a Assignment) Sealed() *ops.SealedInput {
	var inputs struct {
		Bootstrap          *ops.SealedInput              `json:"bootstrap"`
		BootstrapSecretRef *ops.BootstrapSecretReference `json:"bootstrapSecretRef"`
	}
	if json.Unmarshal(a.Inputs, &inputs) != nil {
		return nil
	}
	if inputs.BootstrapSecretRef != nil && inputs.Bootstrap == nil {
		record := sealed.RecordFromSnapshot(&a.Snapshot)
		if record == nil {
			return nil
		}
		return &ops.SealedInput{Ref: sealed.Name(a.Operation.Name, record.Digest), Digest: record.Digest}
	}
	return inputs.Bootstrap
}

// Matches reports whether a payload is the one a reference names: the
// same name, and a digest recomputed from its salt and data.
func (p *Payload) Matches(reference *ops.SealedInput) bool {
	if p == nil || reference == nil || p.Ref != reference.Ref || p.Digest != reference.Digest || len(p.Salt) != 32 {
		return false
	}
	hash := sha256.New()
	hash.Write(p.Salt)
	hash.Write(p.Data)
	return subtle.ConstantTimeCompare([]byte("sha256:"+hex.EncodeToString(hash.Sum(nil))), []byte(reference.Digest)) == 1
}

// Bootstrap returns the operation's verified bootstrap data, or nil if it
// has none.
func (w *Work) Bootstrap() *Payload { return w.payload }

// ReasonBootstrapUnsupported is refused by a site that cannot receive or
// hand on bootstrap data.
const ReasonBootstrapUnsupported = custody.ReasonBootstrapUnsupported

// payload reads and verifies the assignment's payload before anything is
// sent. A missing or altered payload refuses the operation.
func (r *Runner) payload(ctx context.Context, assignment Assignment) (*Payload, *custody.Refusal) {
	reference := assignment.Sealed()
	if reference == nil {
		return nil, nil
	}
	if r.Payloads == nil {
		return nil, &custody.Refusal{Reason: ReasonBootstrapUnsupported, Message: "this site cannot receive bootstrap data"}
	}
	payload, err := r.Payloads.Get(ctx, assignment)
	if err != nil || payload == nil {
		return nil, &custody.Refusal{Reason: ReasonInputMismatch, Message: "the bootstrap payload was not delivered"}
	}
	if !payload.Matches(reference) {
		return nil, &custody.Refusal{Reason: ReasonInputMismatch, Message: "the bootstrap payload does not match the admitted digest"}
	}
	return payload, nil
}

// Scrubber is implemented by a kind that keeps copies of a payload in its
// own site records, such as a boot admission's seed. Scrub removes every
// such copy for the Device's operations below the fence. The site calls it
// when an assignment's result is stored or it is passed, with the fence
// just above it, and whenever it raises the Device's fence.
type Scrubber interface {
	Scrub(store *Store, device string, below int64) error
}

// dropPayload deletes the assignment's payload, and every kind's copy of
// it, once nothing can need it.
func (r *Runner) dropPayload(ctx context.Context, assignment Assignment) {
	if r.Payloads != nil && assignment.Sealed() != nil {
		_ = r.Payloads.Delete(context.WithoutCancel(ctx), assignment)
	}
	r.scrub(assignment.Device, assignment.Fence+1)
}

// scrub asks every kind to remove its payload copies below the fence.
func (r *Runner) scrub(device string, below int64) error {
	var failed error
	for _, kind := range r.Kinds {
		if scrubber, ok := kind.(Scrubber); ok {
			failed = errors.Join(failed, scrubber.Scrub(r.Store, device, below))
		}
	}
	return failed
}

const payloadRecords = "payload"

// StorePayloads keeps delivered payloads in the site store, one record per
// operation, for a site that receives them over its own API.
type StorePayloads struct{ Store *Store }

func payloadKey(assignment Assignment) string {
	sum := sha256.Sum256([]byte(assignment.Key()))
	return hex.EncodeToString(sum[:])[:32]
}

// storedPayload is a payload with the fence of the assignment it came
// with, so a newer fence can remove it.
type storedPayload struct {
	Fence   int64   `json:"fence"`
	Payload Payload `json:"payload"`
}

// Put stores a delivered payload. It refuses one that does not match the
// assignment's admitted reference, and one below the Device's stored fence.
// It deletes every payload of the Device below the stored fence first, so
// a superseded operation that never ran leaves none behind.
func (s StorePayloads) Put(assignment Assignment, payload Payload) error {
	if !payload.Matches(assignment.Sealed()) {
		return errors.New("site: the payload does not match the assignment")
	}
	if err := s.Prune(context.Background(), assignment.Device); err != nil {
		return err
	}
	return s.Store.PutRecord(assignment.Device, assignment.Fence, payloadRecords, payloadKey(assignment), storedPayload{Fence: assignment.Fence, Payload: payload})
}

func (s StorePayloads) Get(_ context.Context, assignment Assignment) (*Payload, error) {
	var stored storedPayload
	found, err := s.Store.GetRecord(assignment.Device, payloadRecords, payloadKey(assignment), &stored)
	if err != nil || !found || stored.Fence != assignment.Fence {
		return nil, err
	}
	return &stored.Payload, nil
}

// Prune deletes the Device's payloads below its stored fence.
func (s StorePayloads) Prune(_ context.Context, device string) error {
	fence, err := s.Store.Peek(device)
	if err != nil {
		return err
	}
	records, err := s.Store.Records(payloadRecords)
	if err != nil {
		return err
	}
	for _, record := range records {
		var stored storedPayload
		if record.Device != device || json.Unmarshal(record.Data, &stored) == nil && stored.Fence >= fence {
			continue
		}
		if err := s.Store.DeleteRecord(device, payloadRecords, record.Name); err != nil {
			return err
		}
	}
	return nil
}

func (s StorePayloads) Delete(_ context.Context, assignment Assignment) error {
	return s.Store.DeleteRecord(assignment.Device, payloadRecords, payloadKey(assignment))
}
