// Package custody implements Device custody and coordinator admission, as
// proposed in datum-cloud/fleet#174 at d4d17f9.
//
// The Coordinator is the only writer of DeviceCustody and of operation status.
// Every custody change is one Update carrying the resourceVersion it read; on
// a conflict it reads again and decides again. Operation kinds plug in through
// a Registry entry (Kind) and rows of the admission Rules table, so a new kind
// changes neither the core nor how existing rows are evaluated.
//
// Increment A is inert: nothing wires this package into a deployment root.
package custody

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/sealed"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Naming is how an operation kind's objects are named.
type Naming int

const (
	// KindNaming, on a row, means the kind's own naming rule applies. A kind
	// must name a rule of its own.
	KindNaming Naming = iota
	// DeterministicName kinds are named from their authority and request, so
	// a retried create collides instead of making a second operation.
	DeterministicName
	// GeneratedName kinds are staff requests. Each one is new, so each must
	// be created with metadata.generateName.
	GeneratedName
)

// Kind is the registry entry for one operation kind. The core reads only
// these fields; it never switches on a kind name.
type Kind struct {
	GVK schema.GroupVersionKind
	// New returns an empty object of the kind, and NewList an empty list.
	New     func() ops.Operation
	NewList func() client.ObjectList
	// Items returns the operations in a list made by NewList.
	Items func(client.ObjectList) []ops.Operation
	// Digest returns the digest of the operation's exact inputs.
	Digest func(ops.Operation) (string, error)
	Naming Naming
	// Name returns the only name a DeterministicName operation may have.
	Name func(ops.Operation) string
	// Deadline is how long the site may work on an admitted operation.
	Deadline time.Duration
	// DeadlineFor, when set and positive for an operation, replaces Deadline
	// with one derived from the operation's own inputs, such as a
	// commissioning plan's burn-in duration or an installation's virtual
	// media phases.
	DeadlineFor func(ops.Operation) time.Duration
	// Supersedes means a newer pending operation of this kind for the same
	// authority cancels an older pending one.
	Supersedes bool
	// Stoppable means the coordinator stops a running operation of this
	// kind when its requester asks or when the holder no longer matches its
	// authority. Its objects implement ops.Stoppable, and its digest covers
	// only their InputSpec. See Coordinator.stopActive.
	Stoppable bool
	BMCOnly   bool
	// AdmitWithin, when positive, is how long after its create an operation
	// of this kind may wait for admission. One still pending then is
	// cancelled with Expired.
	AdmitWithin time.Duration
	// BootInterface names the Device interface whose MAC the snapshot
	// captures, if the kind boots the server.
	BootInterface func(ops.Operation) string
	// Check runs kind-specific admission checks after the shared
	// preconditions pass and before the custody update. A non-nil refusal
	// ends the operation Failed with that reason, and nothing is sent,
	// unless the refusal sets Wait and the operation's row queues.
	Check func(context.Context, *Admission) *Refusal
	// Reasons are the kind's own refusal reasons. A refusal with a reason
	// that is neither shared nor declared here ends the operation Failed with
	// UndeclaredReason.
	Reasons []Reason
	// SnapshotExtra adds bounded fields to the Device snapshot at admission.
	// It sees the same Device the checks saw.
	SnapshotExtra func(*Admission) map[string]string
	// Evidence validates the kind's typed, bounded result evidence against
	// the operation it is for, and returns it in canonical form. It sees
	// every phase's evidence, so it checks only what holds for all of them.
	// Nil means the kind's results carry none.
	Evidence func(ops.Operation, []byte) ([]byte, error)
	// EvidenceRequired means a Succeeded result without evidence proves
	// nothing and ends Failed with InvalidEvidence.
	EvidenceRequired bool
	// ProvesSuccess, when set, checks that a Succeeded result's canonical
	// evidence proves the success, such as reset proof for a restart. An
	// error ends the operation Failed with InvalidEvidence, so a
	// success it cannot prove never counts as one. It needs
	// EvidenceRequired.
	ProvesSuccess func(ops.Operation, []byte) error
	// Outcome names the cause list and disk rules the kind's outcome uses.
	// A kind with none records no outcome, only its final power reading.
	Outcome OutcomeFamily
	// Disk is what an operation of the kind does to the server's boot disk,
	// for the record custody keeps of it. A kind whose outcome records a
	// disk effect names one; any other kind leaves the record as it is.
	Disk DiskRole
	// Steps are the progress steps a site may report for a running
	// operation of this kind, with whether the server reports in each and
	// the staff sentences each shows. A kind with none takes no progress
	// reports, keeps no step record and records no Events.
	Steps []ops.DeclaredStep
}

// Step is the kind's declaration of a step, if it declares it.
func (k *Kind) Step(name string) (ops.DeclaredStep, bool) {
	if k == nil {
		return ops.DeclaredStep{}, false
	}
	for _, step := range k.Steps {
		if step.Name == name {
			return step, true
		}
	}
	return ops.DeclaredStep{}, false
}

// ReasonSource is where a refusal reason is raised.
type ReasonSource string

const (
	RaisedByCoordinator ReasonSource = "Coordinator"
	RaisedByWorker      ReasonSource = "Worker"
	RaisedByBoth        ReasonSource = "Both"
)

// Reason is one refusal reason a kind declares.
type Reason struct {
	Name     string
	RaisedBy ReasonSource
}

// Admission is what a kind-specific check sees.
type Admission struct {
	Operation ops.Operation
	Custody   *ops.DeviceCustody
	Device    *inventory.Device
	Row       Rule
	Registry  *Registry
	// Reader reads the provider project. A check must not write. It reads
	// through to the API server, so a missing object is missing now.
	Reader client.Reader
	// Sites are the sites the coordinator delivers to.
	Sites Sites
	// Now is the coordinator's injected clock, read once per decision.
	Now time.Time
	// DiscoveryInterval is how often BMC discovery reads each BMC.
	DiscoveryInterval time.Duration
	// SkewMargin is the coordinator's Config.SkewMargin.
	SkewMargin time.Duration
	// Offered is the boot delivery methods every site serving the Device
	// offers, in the first site's order of preference. OfferedKnown is
	// false while a serving site has not reported a current declaration.
	Offered      []OfferedMethod
	OfferedKnown bool
	// DigestKey is the coordinator's bootstrap digest key, or nil when it
	// holds none.
	DigestKey *sealed.DigestKey
	// AdmitBootstrapSecrets is the coordinator's Config.AdmitBootstrapSecrets.
	AdmitBootstrapSecrets bool
	// UnverifiedHandoff is the coordinator's Config.UnverifiedHandoff.
	UnverifiedHandoff bool
	// Bootstrap is set by a check that resolved a bootstrap Secret. The
	// operation's status shows its record whether or not the operation is
	// admitted, and admission writes its sealed copy before custody.
	Bootstrap *sealed.Resolved
}

// Refusal is a named reason an operation was not admitted.
type Refusal struct {
	Reason  string
	Message string
	// Wait, on a Check refusal, means the condition can clear by itself,
	// such as discovery that has not read the BMC lately. An operation on a
	// queue row then waits in Pending with the reason, for at most Wait
	// after it was created or the Device's last operation finished,
	// whichever is later, and only then ends Failed. A waiting
	// operation holds back later queued operations on the Device, as one
	// waiting for current discovery does. Any other row's operation ends
	// Failed at once. Zero never waits.
	Wait time.Duration
	// Retry means the check could not decide, for example because a service
	// it reads is unreachable. The operation stays Pending and is checked
	// again; it is never admitted on an undecided check.
	Retry bool
	Cause error
	// Detail is what staff need that the operation's status must not say,
	// because a customer can read it: whatever names another server,
	// allocation, operation or drive. Custody logs it.
	Detail string
}

func (r *Refusal) Error() string { return r.Reason + ": " + r.Message }

func refuse(reason, format string, args ...any) *Refusal {
	return &Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// Shared refusal and cancellation reasons. Kinds add their own; the set is
// open.
const (
	// The shared admission reasons of #174, named as it names them, with
	// the rule each refuses. NameMismatch and the outcome reasons below are
	// this implementation's additions.
	ReasonCreatorNotPermitted    = "CreatorNotPermitted"    // rule 2
	ReasonHolderMismatch         = "HolderMismatch"         // rule 2 or 3
	ReasonOperationInProgress    = "OperationInProgress"    // rule 4
	ReasonDeviceIdentityMismatch = "DeviceIdentityMismatch" // rule 5
	ReasonSharedPublicKey        = "SharedPublicKey"
	ReasonDeviceUnplaced         = "DeviceUnplaced"
	ReasonNameMismatch           = "NameMismatch"
	ReasonExpired                = "Expired"
	ReasonSuperseded             = "Superseded"
	ReasonWithdrawn              = "Withdrawn"
	ReasonDeadlineExceeded       = "DeadlineExceeded"
	ReasonInvalidEvidence        = "InvalidEvidence"
	ReasonUndeclared             = "UndeclaredReason"
	ReasonSnapshotInvalid        = "SnapshotInvalid"
	// ReasonStopped ends a stoppable operation that was stopped: cancelled
	// while pending, or settled by the site after the stop.
	ReasonStopped = "Stopped"
	// ReasonStopping is the status reason of an operation the coordinator
	// is stopping. It is never a result reason.
	ReasonStopping = "Stopping"
)

// Reasons the site framework raises for any kind.
const (
	ReasonUnsupportedKind   = "UnsupportedKind"
	ReasonInputMismatch     = "InputMismatch"
	ReasonCredentialMissing = "CredentialMissing"
	ReasonPinNotApproved    = "PinNotApproved"
	ReasonPublicKeyMismatch = "PublicKeyMismatch"
	ReasonNotEnrolled       = "NotEnrolled"
	ReasonBMCUnavailable    = "BMCUnavailable"
	ReasonWorkerRunning     = "OlderWorkerRunning"
	ReasonStale             = "Stale"
	ReasonStepFailed        = "StepFailed"
)

const ReasonBMCSystemUnanswered = "BMCSystemUnanswered"

const ReasonBMCRedfishStuck = "BMCRedfishStuck"

// Unproven reports an operation that ended Failed after it was admitted
// without proof that nothing ran: a failed or unobserved step, a passed
// deadline, or a result custody could not accept. One whose custody was lost
// after it was admitted counts too, whatever reason ended it. Its effects, such
// as a published boot reservation, may still be in place.
func Unproven(status ops.OperationStatus) bool {
	if CustodyWasLost(status) {
		return true
	}
	if status.Phase != ops.PhaseFailed || (status.Admission == nil && status.AdmittedAt == nil) {
		return false
	}
	switch status.Reason {
	case ReasonStepFailed, ReasonDeadlineExceeded, ReasonInvalidEvidence, ReasonUndeclared:
		return true
	}
	return false
}

// CustodyWasLost reports an operation that the coordinator refused after its
// custody was lost. It was admitted before that, so its site may have run it, and
// may go on until the operation's deadline. One that custody holds the server
// for instead ends DeadlineExceeded at that deadline, and is not reported.
//
// Only the coordinator's own condition shows this. The coordinator gives the
// same reasons to an operation it never admitted, and a site to one it refused
// before it sent anything. A site's failure can read Interrupted too.
func CustodyWasLost(status ops.OperationStatus) bool {
	return status.Phase.Ended() && (status.Admission != nil || status.AdmittedAt != nil) && meta.IsStatusConditionTrue(status.Conditions, ops.ConditionCustodyLost)
}

// custodyLost is the conditions of an operation the coordinator ends at now
// because its custody was lost after it was admitted.
func custodyLost(operation ops.Operation, reason string, now metav1.Time) []metav1.Condition {
	return []metav1.Condition{{Type: ops.ConditionCustodyLost, Status: metav1.ConditionTrue, ObservedGeneration: operation.GetGeneration(), LastTransitionTime: now,
		Reason: reason, Message: "Fleet lost its custody record after the operation was admitted, so its site may have run it."}}
}

// sharedReasons are the reasons every kind may raise.
var sharedReasons = []string{ReasonUnsupportedKind, ReasonInputMismatch, ReasonCredentialMissing, ReasonPinNotApproved, ReasonPublicKeyMismatch,
	ReasonNotEnrolled, ReasonBMCUnavailable, ReasonBMCSystemUnanswered, ReasonWorkerRunning, ReasonStale, ReasonStepFailed, ReasonCreatorNotPermitted, ReasonHolderMismatch, ReasonOperationInProgress, ReasonDeviceIdentityMismatch,
	ReasonSharedPublicKey, ReasonDeviceUnplaced, ReasonNameMismatch, ReasonExpired, ReasonSuperseded, ReasonWithdrawn, ReasonDeadlineExceeded,
	ReasonInvalidEvidence, ReasonUndeclared, ReasonSnapshotInvalid, ReasonStopped, ReasonAdoptedDevice, ReasonExternalWorkload}

var reasonPattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)

// Registry holds the operation kinds, the admission rules, and the checks
// for each kind of boot address claim.
type Registry struct {
	kinds      map[string]*Kind
	order      []string
	rules      []Rule
	bootClaims map[schema.GroupKind]BootAddressCheck
}

func NewRegistry() *Registry {
	return &Registry{kinds: map[string]*Kind{}, bootClaims: map[schema.GroupKind]BootAddressCheck{}}
}

// BootAddressCheck checks at admission that an operation's boot address
// claim is the operation's own and holds exactly the input's address. kind
// is the operation's kind. It must not write. It returns an error wrapping
// bootaddress.ErrUnreachable when the claim's source cannot be read, so the
// operation waits, and any other error when the claim does not hold the
// address, so the operation fails.
type BootAddressCheck func(ctx context.Context, reader client.Reader, operation ops.Operation, kind string, input ops.BootNetworkInput) error

// RegisterBootAddressClaim adds the check for one kind of boot address
// claim. Registering a claim kind twice is an error.
func (r *Registry) RegisterBootAddressClaim(apiGroup, kind string, check BootAddressCheck) error {
	key := schema.GroupKind{Group: apiGroup, Kind: kind}
	if apiGroup == "" || kind == "" || check == nil {
		return errors.New("a boot address claim check needs an API group, a kind and a check")
	}
	if _, ok := r.bootClaims[key]; ok {
		return fmt.Errorf("boot address claim %s/%s is already registered", apiGroup, kind)
	}
	r.bootClaims[key] = check
	return nil
}

// BootAddressClaim returns the check for a boot address claim kind, or nil.
func (r *Registry) BootAddressClaim(apiGroup, kind string) BootAddressCheck {
	return r.bootClaims[schema.GroupKind{Group: apiGroup, Kind: kind}]
}

// Register adds a kind. Registering a kind twice is an error.
func (r *Registry) Register(kind Kind) error {
	name := kind.GVK.Kind
	if name == "" || kind.New == nil || kind.NewList == nil || kind.Items == nil || kind.Digest == nil || kind.Deadline <= 0 {
		return errors.New("a kind needs a GVK, constructors, a digest and a deadline")
	}
	if kind.Naming != DeterministicName && kind.Naming != GeneratedName {
		return fmt.Errorf("%s: a kind names a deterministic or a generated naming rule", name)
	}
	if kind.Naming == DeterministicName && kind.Name == nil {
		return fmt.Errorf("%s: a deterministic name rule is required", name)
	}
	if kind.EvidenceRequired && kind.Evidence == nil {
		return fmt.Errorf("%s: required evidence needs a validator", name)
	}
	if kind.ProvesSuccess != nil && !kind.EvidenceRequired {
		return fmt.Errorf("%s: proof of success needs required evidence", name)
	}
	if kind.Outcome.setsDisk() != (kind.Disk != "") || kind.Disk != "" && !kind.Disk.known() {
		return fmt.Errorf("%s: a kind names a disk role exactly when its outcome records a disk effect", name)
	}
	if _, ok := kind.New().(ops.Stoppable); kind.Stoppable && !ok {
		return fmt.Errorf("%s: a stoppable kind's objects implement ops.Stoppable", name)
	}
	if _, ok := r.kinds[name]; ok {
		return fmt.Errorf("%s is already registered", name)
	}
	seen := map[string]bool{}
	for _, reason := range kind.Reasons {
		switch {
		case !reasonPattern.MatchString(reason.Name):
			return fmt.Errorf("%s: reason %q is not a CamelCase name", name, reason.Name)
		case slices.Contains(sharedReasons, reason.Name):
			return fmt.Errorf("%s: reason %s is shared and needs no declaration", name, reason.Name)
		case seen[reason.Name]:
			return fmt.Errorf("%s: reason %s is declared twice", name, reason.Name)
		case reason.RaisedBy != RaisedByCoordinator && reason.RaisedBy != RaisedByWorker && reason.RaisedBy != RaisedByBoth:
			return fmt.Errorf("%s: reason %s needs a source", name, reason.Name)
		}
		seen[reason.Name] = true
	}
	r.kinds[name] = &kind
	r.order = append(r.order, name)
	sort.Strings(r.order)
	return nil
}

// AddRule appends an admission row. Rows are evaluated independently, so
// adding one never changes how another is evaluated.
func (r *Registry) AddRule(rule Rule) error {
	if _, ok := r.kinds[rule.Kind]; !ok {
		return fmt.Errorf("rule for unregistered kind %s", rule.Kind)
	}
	if rule.Creator == "" || (rule.Authority != AuthorityAllocation && rule.Authority != AuthorityService) {
		return errors.New("a rule needs a creator class and an authority type")
	}
	if rule.Queue && rule.Creator == CreatorStaff {
		return errors.New("staff operations never queue")
	}
	if rule.Naming == DeterministicName && rule.Name == nil {
		return errors.New("a row with a deterministic name rule needs its Name function")
	}
	r.rules = append(r.rules, rule)
	return nil
}

func (r *Registry) Kind(name string) *Kind {
	if r == nil {
		return nil
	}
	return r.kinds[name]
}

// Reasons returns every reason an operation of the kind may carry: the
// shared ones and the kind's own.
func (r *Registry) Reasons(kind string) []string {
	out := slices.Clone(sharedReasons)
	if entry := r.kinds[kind]; entry != nil {
		for _, reason := range entry.Reasons {
			out = append(out, reason.Name)
		}
	}
	return out
}

// Declared reports whether a reason is shared or declared by the kind for
// the given source.
func (r *Registry) Declared(kind, reason string, source ReasonSource) bool {
	if slices.Contains(sharedReasons, reason) {
		return true
	}
	entry := r.kinds[kind]
	if entry == nil {
		return false
	}
	return slices.ContainsFunc(entry.Reasons, func(declared Reason) bool {
		return declared.Name == reason && (declared.RaisedBy == source || declared.RaisedBy == RaisedByBoth)
	})
}

// declaredRefusal returns the refusal unchanged when the kind declared its
// reason, and UndeclaredReason otherwise. Every recorded reason is one a kind
// registered.
func (r *Registry) declaredRefusal(kind string, refusal *Refusal) *Refusal {
	if refusal == nil || r.Declared(kind, refusal.Reason, RaisedByCoordinator) {
		return refusal
	}
	return refuse(ReasonUndeclared, "%s refused with %s, which it does not declare", kind, refusal.Reason)
}

// Kinds returns every registered kind, sorted by name.
func (r *Registry) Kinds() []*Kind {
	out := make([]*Kind, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.kinds[name])
	}
	return out
}

func (r *Registry) Rules() []Rule { return append([]Rule(nil), r.rules...) }

// SpecDigest is the default input digest: sha256 over the canonical JSON of
// the object's spec. encoding/json orders struct fields and sorts map keys, so
// the encoding is stable.
func SpecDigest(spec any) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// TypedProof returns a ProvesSuccess function that decodes canonical evidence
// into T and runs prove with the operation the evidence is for.
func TypedProof[T any](prove func(ops.Operation, *T) error) func(ops.Operation, []byte) error {
	return func(operation ops.Operation, canonical []byte) error {
		value := new(T)
		if err := json.Unmarshal(canonical, value); err != nil {
			return fmt.Errorf("evidence does not match the kind's schema: %w", err)
		}
		return prove(operation, value)
	}
}

// StrictEvidence returns an Evidence function that decodes into T, rejecting
// unknown fields and anything over maxBytes, then runs validate with the
// operation the evidence is for.
func StrictEvidence[T any](maxBytes int, validate func(ops.Operation, *T) error) func(ops.Operation, []byte) ([]byte, error) {
	return func(operation ops.Operation, raw []byte) ([]byte, error) {
		if len(raw) > maxBytes {
			return nil, fmt.Errorf("evidence is %d bytes; the limit is %d", len(raw), maxBytes)
		}
		// JSON null decodes into the zero value without an error, so it
		// would pass as evidence that says nothing.
		if strings.TrimSpace(string(raw)) == "null" {
			return nil, errors.New("evidence is null")
		}
		value := new(T)
		decoder := json.NewDecoder(bytesReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(value); err != nil {
			return nil, fmt.Errorf("evidence does not match the kind's schema: %w", err)
		}
		if decoder.More() {
			return nil, errors.New("evidence has trailing data")
		}
		if validate != nil {
			if err := validate(operation, value); err != nil {
				return nil, err
			}
		}
		return json.Marshal(value)
	}
}
