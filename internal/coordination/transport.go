// Package coordination is the federation layer between the custody
// coordinator and a cell: the coordinator writes handoffs on the Karmada API,
// Karmada delivers each to its cell, and the cell's status comes back through
// Karmada's status reflection. A handoff carries either one admitted
// operation's assignment or a request for a Device's fence report. It is a
// local acceptance transport, not a production admission authority.
package coordination

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/dynamic"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

var Resource = schema.GroupVersionResource{Group: "coordination.fleet.datumapis.com", Version: "v1alpha1", Resource: "machineallocationhandoffs"}

const (
	Kind = "MachineAllocationHandoff"
	// CellLabel selects the handoffs delivered to one cell.
	CellLabel = "coordination.fleet.datumapis.com/cell"
	// RoleLabel is RoleAssignment or RoleReport. Only assignments start a
	// worker.
	RoleLabel      = "coordination.fleet.datumapis.com/role"
	RoleAssignment = "assignment"
	RoleReport     = "report"
	// RolePayload labels the MachineAllocationPayload that carries an
	// assignment's bootstrap payload to its cell, beside the handoff and
	// never inside it.
	RolePayload = "payload"
	// AnsweredLabel marks an assignment whose result the coordinator
	// answered. The cell then deletes its copy of the result.
	AnsweredLabel = "coordination.fleet.datumapis.com/answered"
)

var (
	// ErrConflict means a handoff exists with other contents.
	ErrConflict = errors.New("coordination: the handoff exists with other contents")
	// ErrInvalid means a handoff or its reflected status is malformed, from
	// another cell, or stale.
	ErrInvalid = errors.New("coordination: invalid handoff or reflection")
)

// Spec is a handoff's immutable contents.
type Spec struct {
	Cell string `json:"cell"`
	// Device is "<namespace>/<name>".
	Device string `json:"device"`
	// AssignmentJSON is the exact assignment, as a string so an API server
	// cannot reorder it. A report handoff has none.
	AssignmentJSON string `json:"assignmentJSON,omitempty"`
	// Payload is the name of the MachineAllocationPayload that carries the
	// assignment's bootstrap payload, set exactly when the admitted inputs
	// name one. The site reads exactly that object.
	Payload string `json:"payload,omitempty"`
}

// FenceReport is the highest fence the cell has seen for the Device.
type FenceReport struct {
	Seen int64 `json:"seen"`
}

// Observation is what the cell's site reports for one handoff.
type Observation struct {
	Cell string `json:"cell"`
	// AssignmentDigest is the digest of the assignment observed, empty for a
	// report.
	AssignmentDigest string              `json:"assignmentDigest,omitempty"`
	ObservedAt       time.Time           `json:"observedAt"`
	Fence            FenceReport         `json:"fence"`
	Result           *custody.SiteResult `json:"result,omitempty"`
	// Progress is the running assignment's latest progress result, phase
	// Dispatched or Verifying, until its final Result replaces it. It is
	// never taken for a final result: a site that lost its store runs the
	// assignment's recovery, not a replay of its progress.
	Progress *custody.SiteResult `json:"progress,omitempty"`
	// StepReport is the running assignment's latest step report, on an
	// assignment's handoff, until the site holds its result. It is progress,
	// never evidence, and is separate from Progress: the coordinator copies
	// it to the operation's status and nowhere else.
	StepReport *custody.SiteActivity `json:"stepReport,omitempty"`
	// StepSequence is the number of the last step report written on the
	// handoff. Every later status write carries it forward, with or without
	// a report, so a new site process numbers its reports after it.
	StepSequence int64 `json:"stepSequence,omitempty"`
	// FinalSteps is the run's final step list, written with its Result in
	// the same status write, so a step that began after the last step
	// report is kept. It is progress, never part of the result.
	FinalSteps *custody.SiteSteps `json:"finalSteps,omitempty"`
	// Began is the site's record, on an assignment's handoff, that it began
	// the assignment. Nil means no site process began it.
	Began *Began `json:"began,omitempty"`
	// Delivery is the site enrollment's delivery declaration, on a report
	// handoff. Nil means the site could not read a valid one.
	Delivery *DeliveryDeclaration `json:"delivery,omitempty"`
	Holds    []site.Hold          `json:"holds,omitempty"`
	// Relay is the site's relay endpoint, on a report handoff. Nil means the
	// site reports none.
	Relay *RelayDeclaration `json:"relay,omitempty"`
	// ReleaseWipe is what the site's release wipe erases, on a report
	// handoff. Nil, or a site that never says, means it cannot wipe the
	// Device when it is released.
	ReleaseWipe *custody.WipeCapability `json:"releaseWipe,omitempty"`
	// BurnInImageDigest is, on a report handoff, the "sha256:<hex>" digest a
	// plan pins to run the burn-in image the site's boot endpoint serves.
	// Empty means the site runs no burn-in or does not say.
	BurnInImageDigest string `json:"burnInImageDigest,omitempty"`
	// PublicUserData is true, on a report handoff, when the site runs HTTPS
	// installs that write an installation's public user-data to the disk.
	// False, or a site that never says, means it would drop the data.
	PublicUserData bool `json:"publicUserData,omitempty"`
	// InternetSSH is true, on a report handoff, when the site's settings say
	// that staff tested SSH from the internet to its servers. False, or a
	// site that never says, means nobody did.
	InternetSSH bool `json:"internetSSH,omitempty"`
}

// RelayDeclaration is where a management session's client reaches the
// site's gateway through the session relay: an https URL with a host.
type RelayDeclaration struct {
	Endpoint string `json:"endpoint"`
}

// Began is the site's record that it began one assignment: the operation and
// the fence it ran under, when the record was written, and the site process
// that wrote it. The site writes it, and waits for the API server to confirm
// the write, before the assignment's first effect on a server or a boot
// endpoint. A handoff with no record and no result was begun by no site
// process, so nothing ran.
type Began struct {
	Operation ops.OperationReference `json:"operation"`
	Fence     int64                  `json:"fence"`
	At        time.Time              `json:"at"`
	// Writer is the site process that wrote the record, as NewWriter names
	// it. A process knows a record as its own only by it.
	Writer string `json:"writer,omitempty"`
}

// NewWriter names a site process as the writer of its begun records: its
// host name, which tells a person which Pod wrote a record, and a UUID,
// which tells two site processes apart.
func NewWriter() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", err
	}
	return host + "_" + string(uuid.NewUUID()), nil
}

// DeliveryDeclaration is the delivery methods the site's enrollment
// declares, in its order of preference, as the declaration's JSON. A string
// survives Karmada's status aggregation exactly, where an empty list could
// come back as an object or not at all. "[]" offers none.
type DeliveryDeclaration struct {
	Methods string `json:"methods"`
}

// CellStatus is the status the cell writes.
type CellStatus struct {
	Observation *Observation `json:"observation,omitempty"`
}

// Reflected is one cell's status as Karmada aggregates it on the hub.
type Reflected struct {
	ClusterName string      `json:"clusterName"`
	Observation Observation `json:"observation"`
}

// HubStatus is the status Karmada writes on the hub.
type HubStatus struct {
	Reflected []Reflected `json:"reflected,omitempty"`
}

// AssignmentName is the only name an assignment's handoff may have.
func AssignmentName(assignment site.Assignment) string {
	return "op-" + digest(assignment.Device + "/" + assignment.Key())[:40]
}

// PayloadName is the only name the object carrying an assignment's
// bootstrap payload may have.
func PayloadName(assignment site.Assignment) string { return AssignmentName(assignment) + "-payload" }

// PayloadResource carries bootstrap payloads. It is its own kind, not a
// Secret, so permission on it reaches nothing else.
var PayloadResource = schema.GroupVersionResource{Group: Resource.Group, Version: Resource.Version, Resource: "machineallocationpayloads"}

// PayloadKind is the kind of PayloadResource.
const PayloadKind = "MachineAllocationPayload"

// ReportName is the name of a Device's report handoff at the first cell of a
// hub that serves the Device.
func ReportName(device string) string { return "fence-" + digest(device)[:40] }

// MovedReportName is the name of a Device's report handoff at a cell that
// serves the Device after another cell of the same hub.
func MovedReportName(cell, device string) string { return ReportName(cell + "/" + device) }

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Digest is the digest of an assignment's exact JSON.
func Digest(assignmentJSON string) string { return digest(assignmentJSON) }

func decode(object *unstructured.Unstructured, status any) (Spec, error) {
	var parsed struct {
		Spec   Spec            `json:"spec"`
		Status json.RawMessage `json:"status"`
	}
	data, err := object.MarshalJSON()
	if err != nil {
		return Spec{}, err
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return Spec{}, err
	}
	if status != nil && len(parsed.Status) != 0 {
		if err := json.Unmarshal(parsed.Status, status); err != nil {
			return Spec{}, err
		}
	}
	return parsed.Spec, nil
}

func newObject(namespace, name, role string, spec Spec) *unstructured.Unstructured {
	object := &unstructured.Unstructured{}
	object.SetAPIVersion(Resource.GroupVersion().String())
	object.SetKind(Kind)
	object.SetNamespace(namespace)
	object.SetName(name)
	object.SetLabels(map[string]string{CellLabel: spec.Cell, RoleLabel: role})
	data, _ := json.Marshal(spec)
	var fields map[string]any
	_ = json.Unmarshal(data, &fields)
	object.Object["spec"] = fields
	return object
}

// Hub is the coordinator's view of one cell through Karmada. It implements
// delivery.Site. It writes handoffs and their answered label; it never
// writes status.
type Hub struct {
	// BootstrapPayloads lets the hub carry bootstrap payloads to the cell.
	// Off, an assignment with one is not delivered.
	BootstrapPayloads bool

	API             dynamic.Interface
	ProviderProject string
	Namespace       string
	Cell            string
}

func (h *Hub) api() dynamic.ResourceInterface { return h.API.Resource(Resource).Namespace(h.Namespace) }

// ensure creates the handoff or requires the existing one to be identical.
func (h *Hub) ensure(ctx context.Context, name, role string, spec Spec) (*unstructured.Unstructured, error) {
	object, err := h.api().Create(ctx, newObject(h.Namespace, name, role, spec), metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		object, err = h.api().Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, err
	}
	retained, err := decode(object, nil)
	if err != nil || retained != spec || object.GetLabels()[RoleLabel] != role || object.GetLabels()[CellLabel] != h.Cell {
		return nil, ErrConflict
	}
	return object, nil
}

var ErrBootstrapUnsupported = errors.New("coordination: federated bootstrap delivery is disabled")

func (h *Hub) CarriesPayloads() bool { return h.BootstrapPayloads }

// Deliver writes the payload object, if the assignment's admitted inputs
// name one, and then the handoff that names it, so a cell never sees a
// handoff whose payload was never written.
func (h *Hub) Deliver(ctx context.Context, assignment site.Assignment, payload *site.Payload) error {
	if !h.CarriesPayloads() && (payload != nil || assignment.Sealed() != nil) {
		return ErrBootstrapUnsupported
	}
	spec := Spec{Cell: h.Cell, Device: assignment.Device}
	if (payload != nil) != (assignment.Sealed() != nil) || (payload != nil && !payload.Matches(assignment.Sealed())) {
		return ErrConflict
	}
	if payload != nil {
		spec.Payload = PayloadName(assignment)
		if err := h.ensurePayload(ctx, spec.Payload, *payload); err != nil {
			return err
		}
	}
	data, err := json.Marshal(assignment)
	if err != nil {
		return err
	}
	spec.AssignmentJSON = string(data)
	_, err = h.ensure(ctx, AssignmentName(assignment), RoleAssignment, spec)
	return err
}

// SweepPayloads deletes every payload object of this cell that is not for
// one of the assignments to keep. Deleting the hub's copy deletes the
// cell's. A payload deleted just before its handoff is written is written
// again by the next delivery, and the worker waits for it.
func (h *Hub) SweepPayloads(ctx context.Context, keep []site.Assignment) error {
	names := map[string]bool{}
	for _, assignment := range keep {
		names[PayloadName(assignment)] = true
	}
	list, err := h.payloads().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + h.Cell + "," + RoleLabel + "=" + RolePayload})
	if err != nil {
		return err
	}
	var failed error
	for _, object := range list.Items {
		if names[object.GetName()] {
			continue
		}
		uid := object.GetUID()
		if err := h.payloads().Delete(ctx, object.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

func (h *Hub) payloads() dynamic.ResourceInterface {
	return h.API.Resource(PayloadResource).Namespace(h.Namespace)
}

// ensurePayload creates the payload object, or requires the existing one to
// hold the same payload.
func (h *Hub) ensurePayload(ctx context.Context, name string, payload site.Payload) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": PayloadResource.GroupVersion().String(), "kind": PayloadKind,
		"metadata": map[string]any{"name": name, "namespace": h.Namespace, "labels": map[string]any{CellLabel: h.Cell, RoleLabel: RolePayload}},
		"spec":     map[string]any{"cell": h.Cell, "payload": base64.StdEncoding.EncodeToString(data)},
	}}
	existing, err := h.payloads().Create(ctx, object, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		existing, err = h.payloads().Get(ctx, name, metav1.GetOptions{})
	}
	if err != nil {
		return err
	}
	stored, _, _ := unstructured.NestedString(existing.Object, "spec", "payload")
	cell, _, _ := unstructured.NestedString(existing.Object, "spec", "cell")
	if stored != base64.StdEncoding.EncodeToString(data) || cell != h.Cell || existing.GetLabels()[CellLabel] != h.Cell || existing.GetLabels()[RoleLabel] != RolePayload {
		return ErrConflict
	}
	return nil
}

// reflected returns the one valid observation of this cell. It does not
// compare the observation's time with the hub's clock: the cell writes a
// report or a result once, so a cell clock ahead of the hub must not make
// it invalid.
func (h *Hub) reflected(object *unstructured.Unstructured) (Spec, Observation, error) {
	var status HubStatus
	spec, err := decode(object, &status)
	if err != nil || spec.Cell != h.Cell || len(status.Reflected) != 1 {
		return spec, Observation{}, ErrInvalid
	}
	reflected := status.Reflected[0]
	observation := reflected.Observation
	if reflected.ClusterName != h.Cell || observation.Cell != h.Cell || observation.ObservedAt.IsZero() {
		return spec, Observation{}, ErrInvalid
	}
	return spec, observation, nil
}

// report returns the Device's report handoff at this cell, creating it on
// first use. When another cell of the hub has the report under ReportName,
// this cell's report has its own name.
func (h *Hub) report(ctx context.Context, device string) (*unstructured.Unstructured, error) {
	spec := Spec{Cell: h.Cell, Device: device}
	object, err := h.ensure(ctx, ReportName(device), RoleReport, spec)
	if errors.Is(err, ErrConflict) {
		return h.ensure(ctx, MovedReportName(h.Cell, device), RoleReport, spec)
	}
	return object, err
}

// Fence reads the Device's fence report, creating its report handoff on
// first use. A missing or foreign report is not a report. A report has no
// age limit: the site writes it when its contents change.
func (h *Hub) Fence(ctx context.Context, device string) (custody.SiteFence, bool, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return custody.SiteFence{}, false, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" {
		return custody.SiteFence{}, false, nil
	}
	return custody.SiteFence{Seen: observation.Fence.Seen}, true, nil
}

// DeliveryMethods reads the site's delivery declaration from the Device's
// report handoff. A missing or foreign report, or one with no valid
// declaration, is no declaration: the coordinator then decides nothing.
func (h *Hub) DeliveryMethods(ctx context.Context, device string) ([]custody.OfferedMethod, bool, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return nil, false, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" || observation.Delivery == nil {
		return nil, false, nil
	}
	methods, err := custody.ParseOffered([]byte(observation.Delivery.Methods))
	if err != nil {
		return nil, false, nil
	}
	return methods, true, nil
}

// RelayEndpoint reads the site's relay endpoint from the Device's report
// handoff. A missing or foreign report, or one with no valid endpoint,
// reports none.
func (h *Hub) RelayEndpoint(ctx context.Context, device string) (string, bool, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return "", false, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" || observation.Relay == nil || site.ValidRelayEndpoint(observation.Relay.Endpoint) != nil {
		return "", false, nil
	}
	return observation.Relay.Endpoint, true, nil
}

// ReleaseWipe returns what the site says, on the Device's report handoff,
// its release wipe erases. A report that does not say erases nothing. A missing
// or foreign report is custody.ErrReleaseWipeNotReported.
func (h *Hub) ReleaseWipe(ctx context.Context, device string) (custody.WipeCapability, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return custody.WipeCapability{}, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" {
		return custody.WipeCapability{}, custody.ErrReleaseWipeNotReported
	}
	if observation.ReleaseWipe == nil {
		return custody.WipeCapability{}, nil
	}
	return observation.ReleaseWipe.Clone(), nil
}

// BurnInDigest reads, from the Device's report handoff, the digest of the
// burn-in image the site serves. A missing or foreign report, or one with no
// valid digest, reports "".
func (h *Hub) BurnInDigest(ctx context.Context, device string) (string, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return "", err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" || !httpsboot.ValidDigest(observation.BurnInImageDigest) {
		return "", nil
	}
	return observation.BurnInImageDigest, nil
}

// PublicUserData reports whether the site says, on the Device's report
// handoff, that its installs carry public user-data. A missing or foreign
// report says no.
func (h *Hub) PublicUserData(ctx context.Context, device string) (bool, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return false, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" {
		return false, nil
	}
	return observation.PublicUserData, nil
}

// InternetSSH reports whether the site says, on the Device's report handoff,
// that SSH from the internet to its servers was tested. A missing or foreign
// report says no.
func (h *Hub) InternetSSH(ctx context.Context, device string) (bool, error) {
	object, err := h.report(ctx, device)
	if err != nil {
		return false, err
	}
	spec, observation, err := h.reflected(object)
	if err != nil || spec.Device != device || observation.AssignmentDigest != "" {
		return false, nil
	}
	return observation.InternetSSH, nil
}

// Results returns each unanswered assignment's reflected result, as Reports
// does.
func (h *Hub) Results(ctx context.Context) ([]site.Stored, error) {
	results, _, err := h.Reports(ctx)
	return results, err
}

// Reports returns, from one list, each unanswered assignment's reflected
// result and its reflected step report. Either counts only when it is for
// exactly the assignment the handoff carries. A step report also carries the
// series and sequence the site gave it, and there is none beside a final
// result.
func (h *Hub) Reports(ctx context.Context) ([]site.Stored, []custody.SiteActivity, error) {
	list, err := h.api().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + h.Cell + "," + RoleLabel + "=" + RoleAssignment + "," + AnsweredLabel + "!=true"})
	if err != nil {
		return nil, nil, err
	}
	var results []site.Stored
	var steps []custody.SiteActivity
	for index := range list.Items {
		spec, observation, err := h.reflected(&list.Items[index])
		if err != nil || observation.AssignmentDigest != Digest(spec.AssignmentJSON) {
			continue
		}
		var assignment site.Assignment
		if err := json.Unmarshal([]byte(spec.AssignmentJSON), &assignment); err != nil || assignment.Device != spec.Device || list.Items[index].GetName() != AssignmentName(assignment) {
			continue
		}
		if result, ok := reportedResult(spec, observation, assignment); ok {
			stored := site.Stored{Device: spec.Device, Result: result}
			if final := observation.FinalSteps; final != nil && observation.Result != nil && final.Operation == assignment.Operation && final.Fence == assignment.Fence &&
				spec.Device == namespaceOf(spec.Device)+"/"+final.Device {
				stored.Steps = slices.Clone(final.Steps)
			}
			results = append(results, stored)
		}
		if step, ok := reportedStep(spec, observation, assignment); ok {
			steps = append(steps, step)
		}
	}
	return results, steps, nil
}

// reportedResult is the assignment's result, if the site reports one.
func reportedResult(spec Spec, observation Observation, assignment site.Assignment) (custody.SiteResult, bool) {
	// The final result, when the site holds one, replaces its progress.
	reported := observation.Result
	if reported == nil {
		reported = observation.Progress
		if reported == nil || !site.Progressing(reported.Phase) {
			return custody.SiteResult{}, false
		}
	} else if site.Progressing(reported.Phase) {
		return custody.SiteResult{}, false
	}
	result := *reported
	return result, result.Operation == assignment.Operation && result.Fence == assignment.Fence && spec.Device == namespaceOf(spec.Device)+"/"+result.Device
}

// reportedStep is the running assignment's step report, if the site made one.
func reportedStep(spec Spec, observation Observation, assignment site.Assignment) (custody.SiteActivity, bool) {
	if observation.StepReport == nil || observation.Result != nil {
		return custody.SiteActivity{}, false
	}
	report := *observation.StepReport
	return report, report.Operation == assignment.Operation && report.Fence == assignment.Fence && spec.Device == namespaceOf(spec.Device)+"/"+report.Device &&
		report.Sequence >= 1 && report.Sequence <= observation.StepSequence && !report.Series.IsZero()
}

// Unanswered returns the operation and the fence of each assignment of this
// cell that has no answer, whether or not the site reported a result.
func (h *Hub) Unanswered(ctx context.Context) ([]site.Stored, error) {
	list, err := h.api().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + h.Cell + "," + RoleLabel + "=" + RoleAssignment + "," + AnsweredLabel + "!=true"})
	if err != nil {
		return nil, err
	}
	var out []site.Stored
	for index := range list.Items {
		spec, err := decode(&list.Items[index], nil)
		if err != nil {
			continue
		}
		var assignment site.Assignment
		if err := json.Unmarshal([]byte(spec.AssignmentJSON), &assignment); err != nil || assignment.Device != spec.Device || list.Items[index].GetName() != AssignmentName(assignment) {
			continue
		}
		device := strings.TrimPrefix(spec.Device, namespaceOf(spec.Device)+"/")
		out = append(out, site.Stored{Device: spec.Device, Result: custody.SiteResult{Device: device, Operation: assignment.Operation, Fence: assignment.Fence}})
	}
	return out, nil
}

func namespaceOf(device string) string {
	for index := range device {
		if device[index] == '/' {
			return device[:index]
		}
	}
	return ""
}

// Forget deletes the assignment's payload object, which removes the cell's
// copy too, and then marks the assignment answered, so the cell deletes its
// copy of the result. A crash between the two deletes the Secret again on
// the retry.
//
// A progress result is not answered: the handoff keeps it until the site
// replaces it with the final result, and the coordinator accepts the same
// progress again without a change.
func (h *Hub) Forget(ctx context.Context, stored site.Stored) error {
	if site.Progressing(stored.Result.Phase) {
		return nil
	}
	return h.Answer(ctx, stored)
}

func (h *Hub) Answer(ctx context.Context, stored site.Stored) error {
	assignment := site.Assignment{Device: stored.Device, Operation: stored.Result.Operation, Fence: stored.Result.Fence}
	name := AssignmentName(assignment)
	if err := h.payloads().Delete(ctx, PayloadName(assignment), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	patch := []byte(`{"metadata":{"labels":{"` + AnsweredLabel + `":"true"}}}`)
	_, err := h.api().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
