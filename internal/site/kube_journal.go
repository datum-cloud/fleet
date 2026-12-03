package site

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.datum.net/fleet/internal/custody"
	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"
	strictjson "sigs.k8s.io/json"
)

var JournalResource = schema.GroupVersionResource{Group: "coordination.fleet.datumapis.com", Version: "v1alpha1", Resource: "devicecommissioningjournals"}
var errJournalHeld = errors.New("site: commissioning execution is held; reconcile the retained journal")
var errRecoveryAlreadyFinished = errors.New("site: exact recovery already finished")
var errJournalWrite = errors.New("site: commissioning journal write unconfirmed")

type journalIdentity struct {
	Kind        string `json:"kind"`
	Name        string `json:"name"`
	Digest      string `json:"assignmentDigest"`
	InputDigest string `json:"inputDigest"`
}

func identify(a Assignment) (journalIdentity, error) {
	digest, err := a.Digest()
	return journalIdentity{a.Operation.Kind, a.Operation.Name, digest, a.InputDigest}, err
}

type kubeJournal struct {
	ctx context.Context
	api dynamic.ResourceInterface
	uid string
}

func CheckSSHIntent(ctx context.Context, api dynamic.ResourceInterface, entry MemberEnrollment, assignment Assignment) error {
	return CheckBoundSSHIntent(ctx, api, entry.RetainedBinding(), entry.JournalUID, assignment)
}

func CheckBoundSSHIntent(ctx context.Context, api dynamic.ResourceInterface, binding MemberBinding, journalUID string, assignment Assignment) error {
	return checkBoundClaim(ctx, api, binding, journalUID, assignment, true)
}

func CheckBoundBMCClaim(ctx context.Context, api dynamic.ResourceInterface, binding MemberBinding, journalUID string, assignment Assignment) error {
	return checkBoundClaim(ctx, api, binding, journalUID, assignment, false)
}

func checkBoundClaim(ctx context.Context, api dynamic.ResourceInterface, binding MemberBinding, journalUID string, assignment Assignment, requireSSHIntent bool) error {
	if journalUID == "" || binding.EnrollmentID == "" || !binding.Accepts(assignment) {
		return errJournalHeld
	}
	identity, err := identify(assignment)
	if err != nil {
		return err
	}
	journal := kubeJournal{ctx, api, journalUID}
	return journal.change(ctx, &Store{binding: &binding}, assignment.Device, func(state *deviceState) (bool, error) {
		if state.Identity == nil || *state.Identity != identity || state.Claim == "" || state.Finished || state.Unknown || state.Fence != assignment.Fence || state.Stopped >= assignment.Fence {
			return false, errJournalHeld
		}
		if !requireSSHIntent {
			return false, nil
		}
		if len(state.Journal) == 0 {
			return false, errJournalHeld
		}
		last := state.Journal[len(state.Journal)-1]
		if last.Operation != assignment.Key() || last.Fence != assignment.Fence || last.Step != "ssh-burnin" || last.State != StepIntended {
			return false, errJournalHeld
		}
		return false, nil
	})
}

func journalName(deviceUID string) string {
	digest := journalDigest([]byte(deviceUID))
	return "device-" + digest[:32] + "." + digest[32:]
}

func journalStatus(state deviceState) (map[string]any, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	var status map[string]any
	if err = kubejson.Unmarshal(data, &status); err != nil {
		return nil, err
	}
	status["claim"], status["finished"] = state.Claim, state.Finished
	if len(state.Completions) == 0 {
		status["completions"] = map[string]any{}
	}
	if len(state.Journal) == 0 {
		status["journal"] = []any{}
	}
	return status, nil
}

func initializeJournal(ctx context.Context, api dynamic.ResourceInterface, entry MemberEnrollment) (MemberEnrollment, error) {
	obj, err := api.Create(ctx, &unstructured.Unstructured{Object: map[string]any{"apiVersion": JournalResource.GroupVersion().String(), "kind": "DeviceCommissioningJournal", "metadata": map[string]any{"name": journalName(entry.Binding.UID)}, "spec": map[string]any{"deviceUID": entry.Binding.UID}}}, metav1.CreateOptions{})
	if err != nil {
		return entry, err
	}
	entry.JournalUID = string(obj.GetUID())
	if entry.JournalUID == "" || obj.GetResourceVersion() == "" {
		return entry, errors.New("incomplete journal creation receipt")
	}
	binding := entry.RetainedBinding()
	status, err := journalStatus(deviceState{Binding: &binding, Device: binding.Device})
	if err != nil {
		return entry, err
	}
	obj.Object["status"] = status
	_, err = api.UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	return entry, err
}

func SelectJournalMember(ctx context.Context, api dynamic.ResourceInterface, ledger, evidenceRoot, project, cell, device string) (MemberEnrollment, *Store, error) {
	return selectMember(ledger, evidenceRoot, project, cell, device, func(entry MemberEnrollment) (*Store, error) {
		if entry.JournalUID == "" {
			return nil, errors.New("site: owner has not pinned a journal incarnation")
		}
		store, err := OpenStore(evidenceRoot, nil)
		if err != nil {
			return nil, err
		}
		binding := entry.RetainedBinding()
		store.binding = &binding
		store.memberLedger = ledger
		store.remote = &kubeJournal{ctx, api, entry.JournalUID}
		_, _, err = store.Peek(device)
		return store, err
	})
}

const approvalClaimPrefix = "approval:"

func (journal *kubeJournal) change(parent context.Context, store *Store, device string, change func(*deviceState) (bool, error)) error {
	if device != store.binding.Device {
		return errors.New("site: unenrolled Device")
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(journal.ctx, cancel)
	defer stop()
	obj, err := journal.api.Get(ctx, journalName(store.binding.UID), metav1.GetOptions{})
	if err != nil {
		return err
	}
	uid, _, _ := unstructured.NestedString(obj.Object, "spec", "deviceUID")
	if uid != store.binding.UID || string(obj.GetUID()) != journal.uid || obj.GetResourceVersion() == "" || obj.GetDeletionTimestamp() != nil {
		return errors.New("site: journal incarnation changed")
	}
	status, ok := obj.Object["status"].(map[string]any)
	if !ok || status["journal"] == nil || status["claim"] == nil || status["finished"] == nil {
		return errors.New("site: missing journal history")
	}
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var state deviceState
	if json.Unmarshal(data, &state) != nil || !store.validBinding(&state, data) || state.Admission != nil || (state.Fence > 0 && state.Identity == nil) || (state.Fence == 0 && (state.Identity != nil || state.Claim != "" || state.Finished || len(state.Journal) > 0)) {
		return errors.New("site: uninitialized or invalid journal")
	}
	if state.Finished && state.Claim != "" {
		return errors.New("site: finished journal still has a claim")
	}
	if state.RecoveryDigest != "" && (state.Identity == nil || state.Identity.Kind != "DeviceRecovery" || state.Identity.Digest != state.RecoveryDigest || (state.Finished && state.Stopped != state.Fence) || (!state.Finished && state.Claim == "")) {
		return errors.New("site: inconsistent recovery proof")
	}
	state.revision = obj.GetResourceVersion()
	state.observedStatus = status
	save, err := change(&state)
	if err != nil || !save {
		return err
	}
	if store.inspectionOnly {
		return errJournalHeld
	}
	status, err = journalStatus(state)
	if err != nil {
		return err
	}
	obj.Object["status"] = status
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := journal.ctx.Err(); err != nil {
		return err
	}
	_, err = journal.api.UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	if err != nil || ctx.Err() != nil {
		return errors.Join(errJournalWrite, err, ctx.Err())
	}
	return nil
}

func (store *Store) executorGate(exclusive bool) (*os.File, error) {
	file, err := os.Open(store.memberLedger)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_SH
	if exclusive {
		mode = unix.LOCK_EX
	}
	if err := unix.Flock(int(file.Fd()), mode|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.Join(errJournalHeld, err)
	}
	return file, nil
}

func (store *Store) checkQuiescence(state *deviceState, digest string) (string, error) {
	data, err := os.ReadFile(filepath.Join(store.memberLedger, "quiescence", digest+".json"))
	if err != nil {
		return "", errors.Join(errJournalHeld, err)
	}
	var review struct {
		JournalUID                  string         `json:"journalUID"`
		ResourceVersion             string         `json:"resourceVersion"`
		RecoveryDigest              string         `json:"recoveryDigest"`
		Evidence                    string         `json:"evidence"`
		ExecutorAndEffectsQuiescent bool           `json:"executorAndEffectsQuiescent"`
		Status                      map[string]any `json:"status"`
	}
	violations, err := strictjson.UnmarshalStrict(data, &review)
	if err != nil || len(violations) != 0 || review.JournalUID != store.remote.uid || review.ResourceVersion != state.revision || review.RecoveryDigest != digest || !review.ExecutorAndEffectsQuiescent || strings.TrimSpace(review.Evidence) == "" || !reflect.DeepEqual(review.Status, state.observedStatus) {
		return "", errJournalHeld
	}
	return journalDigest(data), nil
}

func (store *Store) claimAssignment(ctx context.Context, assignment Assignment) (*runLock, error) {
	claim := uuid.NewString()
	identity, err := identify(assignment)
	if err != nil {
		return nil, err
	}
	gate, err := store.executorGate(false)
	if err != nil {
		return nil, err
	}
	err = store.lockedContext(ctx, assignment.Device, func(state *deviceState) (bool, error) {
		if state.Identity == nil || *state.Identity != identity || state.Fence != assignment.Fence {
			return false, ErrStaleFence
		}
		if state.Claim != "" || state.Finished {
			if identity.Kind == "DeviceRecovery" && state.Finished && state.Claim == "" && state.Stopped == assignment.Fence && state.RecoveryDigest == identity.Digest {
				return false, errRecoveryAlreadyFinished
			}
			return false, errJournalHeld
		}
		state.Claim = claim
		return true, nil
	})
	if err != nil {
		if gate != nil {
			gate.Close()
		}
		return nil, err
	}
	return &runLock{file: gate, claim: claim, finishClaim: func(ctx context.Context, result *custody.SiteResult) error {
		return store.lockedContext(ctx, assignment.Device, func(state *deviceState) (bool, error) {
			if state.Claim != claim || state.Fence != assignment.Fence || state.Identity == nil || *state.Identity != identity {
				return false, errJournalHeld
			}
			if identity.Kind == "DeviceRecovery" {
				if state.RecoveryDigest != identity.Digest || result != nil {
					return false, errJournalHeld
				}
				state.Stopped = state.Fence
			} else {
				if result == nil || result.Operation != assignment.Operation || result.Fence != state.Fence {
					return false, errJournalHeld
				}
				data, err := json.Marshal(result)
				if err != nil {
					return false, err
				}
				if state.Completions == nil {
					state.Completions = make(map[string]string)
				}
				state.Completions[identity.Digest] = journalDigest(data)
			}
			state.Claim = ""
			state.Finished = true
			return true, nil
		})
	}}, nil
}
