package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"golang.org/x/sys/unix"
)

type MemberBinding struct {
	EnrollmentID string `json:"enrollmentID,omitempty"`
	Device       string `json:"device"`
	UID          string `json:"deviceUID"`
	Cell         string `json:"cell"`
	Project      string `json:"providerProject"`
}

func (s *Store) BoundTo(binding MemberBinding) bool {
	return s != nil && s.binding != nil && *s.binding == binding
}

func (binding MemberBinding) Accepts(assignment Assignment) bool {
	extra := assignment.Snapshot.Extra
	if binding.Device != assignment.Device || binding.UID == "" || extra[custody.PhysicalDeviceUIDKey] != binding.UID || extra[custody.PhysicalRouteKey] == "" || extra[custody.PhysicalOperationUIDKey] == "" || extra[custody.PhysicalCustodyUIDKey] == "" || assignment.Sealed() != nil {
		return false
	}
	switch assignment.Operation.Kind {
	case "DeviceCommissioning":
		return true
	case "DeviceRecovery":
		var spec ops.DeviceRecoverySpec
		if json.Unmarshal(assignment.Inputs, &spec) != nil || !spec.ResolvesToNone() || deviceName(assignment.Device) != spec.DeviceRef.Name || spec.Authority.AllocationRef != nil || spec.Authority.ServiceRequest == nil || spec.Authority.ServiceRequest.Reason == "" || spec.Creator.UID == "" || spec.Creator.Username == "" {
			return false
		}
		digest, err := custody.SpecDigest(spec)
		return err == nil && digest == assignment.InputDigest
	}
	return false
}

func (s *Store) RetainCommissioning(assignment Assignment) error {
	return s.retainCommissioning(context.Background(), assignment, nil)
}

func (s *Store) retainCommissioning(ctx context.Context, assignment Assignment, authorize func() error) error {
	if err := assignment.Validate(); err != nil {
		return err
	}
	if s.binding == nil || !s.binding.Accepts(assignment) {
		return errors.New("site: scoped commissioning assignment required")
	}
	sum := sha256.Sum256(assignment.Inputs)
	if assignment.InputDigest != "sha256:"+hex.EncodeToString(sum[:]) {
		return errors.New("site: altered commissioning inputs")
	}
	var publication *os.File
	var exclusion *os.File
	defer func() {
		if exclusion != nil {
			exclusion.Close()
		}
		if publication != nil {
			publication.Close()
		}
	}()
	return s.lockedContext(ctx, assignment.Device, func(state *deviceState) (bool, error) {
		if strings.HasPrefix(state.Claim, approvalClaimPrefix) || s.approvalIdentity != nil {
			return false, errJournalHeld
		}
		if s.binding.EnrollmentID != "" {
			if s.memberLedger == "" {
				return false, errors.New("site: missing member ledger")
			}
			var err error
			publication, err = os.Open(filepath.Join(s.memberLedger, "owner.lock"))
			if err != nil {
				return false, err
			}
			if err := unix.Flock(int(publication.Fd()), unix.LOCK_SH); err != nil {
				return false, err
			}
			entries, err := readLedger(s.memberLedger)
			if err != nil {
				return false, err
			}
			if !slices.ContainsFunc(entries, func(entry MemberEnrollment) bool {
				return s.BoundTo(entry.RetainedBinding()) && entry.AcceptsSnapshot(assignment)
			}) {
				return false, errors.New("site: current owner decision does not authorize admission")
			}
		}
		if authorize != nil {
			if err := authorize(); err != nil {
				return false, err
			}
		}
		if assignment.Fence < state.Fence {
			return false, ErrStaleFence
		}
		if s.remote != nil {
			identity, err := identify(assignment)
			if err != nil {
				return false, err
			}
			if state.Fence == assignment.Fence {
				if state.Identity != nil && *state.Identity == identity {
					return false, nil
				}
				return false, ErrStaleFence
			}
			if identity.Kind == "DeviceCommissioning" && len(state.Completions) >= 1024 {
				return false, errors.New("site: commissioning completion history is full")
			}
			pending := slices.ContainsFunc(state.Journal, func(e Entry) bool { return e.State == StepIntended })
			recovered := state.Identity != nil && state.Identity.Kind == "DeviceRecovery" && state.Finished && state.RecoveryDigest == state.Identity.Digest && state.Stopped == state.Fence
			missingReceipt := state.Finished && state.Identity != nil && state.Identity.Kind == "DeviceCommissioning" && state.Completions[state.Identity.Digest] == ""
			if state.Claim != "" || state.Unknown || missingReceipt || (!recovered && (pending || state.Review != "")) {
				if identity.Kind != "DeviceRecovery" || authorize == nil || state.Identity == nil || identity.CustodyUID != state.Identity.CustodyUID {
					return false, errJournalHeld
				}
				exclusion, err = s.executorGate(true)
				if err != nil {
					return false, err
				}
				state.Review, err = s.checkQuiescence(state, identity.Digest)
				if err != nil {
					return false, err
				}
			} else {
				state.Journal, state.Review = nil, ""
			}
			state.Fence, state.Identity, state.Claim, state.Finished, state.Unknown, state.RecoveryDigest = assignment.Fence, &identity, "", false, false, ""
			return true, nil
		}
		if assignment.Fence == state.Fence {
			if state.Admission != nil {
				before, err := state.Admission.Digest()
				after, nextErr := assignment.Digest()
				if err == nil && nextErr == nil && before == after {
					return false, nil
				}
			}
			return false, errors.New("site: fence is not retained for this exact admission")
		}
		state.Fence, state.Admission = assignment.Fence, &assignment
		state.RecoveryDigest = ""
		return true, nil
	})
}

func (s *Store) validBinding(state *deviceState, data []byte) bool {
	return validBinding(s.binding, state, data)
}
