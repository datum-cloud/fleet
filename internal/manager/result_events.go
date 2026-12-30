package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// Result Events Datum records on a Machine in the customer's project. The
// Machine policy's event rules turn each into a History sentence, and the
// cloud portal folds an install's result with its request by the
// Installation the Event relates.
const (
	EventInstallSucceeded    = "InstallSucceeded"
	EventInstallFailed       = "InstallFailed"
	EventInstallNotAccepted  = "InstallNotAccepted"
	EventInstallNotConfirmed = "InstallNotConfirmed"
	EventInstallInterrupted  = "InstallInterrupted"
	EventInstallCancelled    = "InstallCancelled"
	// EventInstallReplaced follows a later install that succeeded on the
	// same server.
	EventInstallReplaced = "InstallReplaced"
	// EventDisksErased follows a release wipe whose evidence custody
	// accepted. Progress and an unverified wipe never record it.
	EventDisksErased = "DisksErased"
	// EventReleased is recorded once the release ended, before the
	// Machine's finalizer is removed.
	EventReleased = "Released"
)

// Annotations a result Event carries for its sentence and its row. They are
// display text: nothing decides from them.
const (
	// AnnotationRequester and AnnotationRequesterUID copy the
	// Installation's spec.creator, which admission set from the caller.
	AnnotationRequester    = "metal.datumapis.com/requester"
	AnnotationRequesterUID = "metal.datumapis.com/requester-uid"
	// AnnotationImageDisplayName is the image's label, or its name when it
	// has none.
	AnnotationImageDisplayName = "metal.datumapis.com/image-display-name"
	// AnnotationReinstall is "true" when the Installation named a
	// predecessor other than None.
	AnnotationReinstall = "metal.datumapis.com/reinstall"
	// AnnotationSteps is the customer steps as JSON, so a row opens them
	// after its Installation or Machine is gone. History only, never
	// evidence.
	AnnotationSteps = "metal.datumapis.com/steps"
)

// resultEventTimeout bounds one result Event's read and write.
const resultEventTimeout = 2 * time.Second

// maxResultSteps is how many steps a result Event keeps.
const maxResultSteps = 5

// ResultEvent is one result Datum records on a Machine.
type ResultEvent struct {
	// Namespace, Machine and MachineUID name the Machine the Event
	// regards. MachineUID is empty for an Installation that never recorded
	// its Machine.
	Namespace  string
	Machine    string
	MachineUID types.UID
	// Installation is the Installation an install result relates.
	Installation *corev1.ObjectReference
	Reason       string
	Type         string
	Message      string
	// Key tells apart Events of one reason on one Machine: the
	// Installation's UID for install reasons, empty for the rest.
	Key         string
	At          time.Time
	Annotations map[string]string
}

// Name is the Event's object name: the Machine's name and a digest of the
// Machine's UID, the reason and the key. A retry and a restarted manager
// derive the same name.
func (e ResultEvent) Name() string {
	prefix := e.Machine
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	return strings.TrimRight(prefix, ".-") + "." + hex.EncodeToString(e.digest())[:16]
}

// UID is a UUID made from the same digest, so a store that keeps a
// client-set UID drops a retried copy.
func (e ResultEvent) UID() types.UID { return digestUID(e.digest()) }

// digestUID is a version 5 style UUID made from the first 16 bytes of an
// Event's name digest.
func digestUID(digest []byte) types.UID {
	sum := make([]byte, 16)
	copy(sum, digest)
	sum[6] = sum[6]&0x0f | 0x50
	sum[8] = sum[8]&0x3f | 0x80
	return types.UID(fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16]))
}

func (e ResultEvent) digest() []byte {
	sum := sha256.Sum256([]byte(string(e.MachineUID) + "/" + e.Reason + "/" + e.Key))
	return sum[:]
}

// RecordResult writes the result Event once. It reads the name first through
// live, past any cache, because Milo's Events API does not refuse a second
// Event of one name; a nil live skips the read. A create that finds the name
// taken is done too. It returns the error of a read or write that failed, so
// the caller can hold the status that records the result.
func RecordResult(ctx context.Context, live client.Reader, writer client.Client, e ResultEvent) error {
	ctx, cancel := context.WithTimeout(ctx, resultEventTimeout)
	defer cancel()
	at := e.At
	if at.IsZero() {
		at = time.Now()
	}
	stamp := metav1.NewTime(at.UTC().Truncate(time.Second))
	event := &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{Namespace: e.Namespace, Name: e.Name(), UID: e.UID(), Annotations: e.Annotations},
		InvolvedObject:      corev1.ObjectReference{APIVersion: fleetv1.GroupVersion.String(), Kind: "Machine", Namespace: e.Namespace, Name: e.Machine, UID: e.MachineUID},
		Related:             e.Installation,
		Reason:              e.Reason,
		Message:             e.Message,
		Type:                e.Type,
		Source:              corev1.EventSource{Component: PowerEventReporter},
		ReportingController: PowerEventReporter,
		ReportingInstance:   PowerEventReporter,
		FirstTimestamp:      stamp,
		LastTimestamp:       stamp,
		Count:               1,
	}
	return recordOnce(ctx, live, writer, event)
}

// recordOnce creates an Event that carries its own name and UID, unless live
// finds the name. Milo's Events API does not refuse a second Event of one
// name, so the read is what keeps a retry from recording a copy; a nil live
// skips it, and a create that finds the name taken is done too.
func recordOnce(ctx context.Context, live client.Reader, writer client.Client, event *corev1.Event) error {
	if live != nil {
		if err := live.Get(ctx, client.ObjectKeyFromObject(event), &corev1.Event{}); err == nil {
			return nil
		} else if !apierrors.IsNotFound(err) {
			return err
		}
	}
	if err := writer.Create(ctx, event); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// installReasons maps an Installation's outcome result to its Event reason.
var installReasons = map[string]string{
	fleetv1.InstallResultInstalled:    EventInstallSucceeded,
	fleetv1.InstallResultFailed:       EventInstallFailed,
	fleetv1.InstallResultNotAccepted:  EventInstallNotAccepted,
	fleetv1.InstallResultNotConfirmed: EventInstallNotConfirmed,
	fleetv1.InstallResultInterrupted:  EventInstallInterrupted,
	fleetv1.InstallResultCancelled:    EventInstallCancelled,
}

// installMessages is each install reason's fixed sentence after the label.
var installMessages = map[string]string{
	EventInstallSucceeded:    " install finished.",
	EventInstallFailed:       " install failed.",
	EventInstallNotAccepted:  " install was not accepted.",
	EventInstallNotConfirmed: " install could not be confirmed.",
	EventInstallInterrupted:  " install was interrupted.",
	EventInstallCancelled:    " install was cancelled.",
	EventInstallReplaced:     " install was replaced by a later install.",
}

// InstallResult is the Event that records how an Installation ended, from
// the status that records it. It is false for an outcome it has no reason
// for.
func InstallResult(installation *fleetv1.Installation, status *fleetv1.InstallationStatus) (ResultEvent, bool) {
	if status.Outcome == nil {
		return ResultEvent{}, false
	}
	reason, ok := installReasons[status.Outcome.Result]
	if !ok {
		return ResultEvent{}, false
	}
	at := time.Time{}
	if status.CompletedAt != nil {
		at = status.CompletedAt.Time
	}
	kind := corev1.EventTypeWarning
	if reason == EventInstallSucceeded {
		kind = corev1.EventTypeNormal
	}
	return installEvent(installation, status, reason, kind, at), true
}

// InstallReplacedResult is the Event that records that a later install
// replaced this one.
func InstallReplacedResult(installation *fleetv1.Installation, status *fleetv1.InstallationStatus) ResultEvent {
	at := time.Time{}
	if status.ReplacedAt != nil {
		at = status.ReplacedAt.Time
	}
	return installEvent(installation, status, EventInstallReplaced, corev1.EventTypeNormal, at)
}

func installEvent(installation *fleetv1.Installation, status *fleetv1.InstallationStatus, reason, kind string, at time.Time) ResultEvent {
	label := installation.Spec.ImageRef.Name
	if image := status.ResolvedImage; image != nil && image.DisplayName != "" {
		label = image.DisplayName
	}
	annotations := map[string]string{
		AnnotationImageDisplayName: label,
		AnnotationReinstall:        fmt.Sprint(installation.Spec.ExpectedPredecessor.Type != "" && installation.Spec.ExpectedPredecessor.Type != "None"),
	}
	if creator := installation.Spec.Creator; creator != nil && creator.Username != "" {
		annotations[AnnotationRequester] = creator.Username
		if creator.UID != "" {
			annotations[AnnotationRequesterUID] = creator.UID
		}
	}
	if progress := status.Progress; progress != nil && len(progress.Steps) > 0 {
		annotations[AnnotationSteps] = steps(progress.Steps)
	}
	return ResultEvent{
		Namespace: installation.Namespace, Machine: installation.Spec.MachineRef.Name, MachineUID: types.UID(status.MachineUID),
		Installation: &corev1.ObjectReference{APIVersion: fleetv1.GroupVersion.String(), Kind: "Installation", Namespace: installation.Namespace,
			Name: installation.Name, UID: installation.UID},
		Reason: reason, Type: kind, Message: label + installMessages[reason], Key: string(installation.UID), At: at, Annotations: annotations,
	}
}

// eraseSteps are the customer steps of a release wipe, all done once its
// evidence was accepted.
var eraseSteps = []string{fleetv1.EraseStepPreparing, fleetv1.EraseStepStartingEraser, fleetv1.EraseStepErasing, fleetv1.EraseStepVerifying}

// DisksErasedResult is the Event that records that the release wipe's
// evidence was accepted.
func DisksErasedResult(machine *fleetv1.Machine, at time.Time) ResultEvent {
	done := make([]fleetv1.InstallationStep, 0, len(eraseSteps))
	for _, name := range eraseSteps {
		done = append(done, fleetv1.InstallationStep{Name: name, State: fleetv1.InstallStepDone})
	}
	return machineEvent(machine, EventDisksErased, "The disks were erased.", at, map[string]string{AnnotationSteps: steps(done)})
}

// ReleasedResult is the Event that records that the release ended.
func ReleasedResult(machine *fleetv1.Machine, at time.Time) ResultEvent {
	return machineEvent(machine, EventReleased, "The Machine was released.", at, nil)
}

func machineEvent(machine *fleetv1.Machine, reason, message string, at time.Time, annotations map[string]string) ResultEvent {
	return ResultEvent{Namespace: machine.Namespace, Machine: machine.Name, MachineUID: machine.UID, Reason: reason,
		Type: corev1.EventTypeNormal, Message: message, At: at, Annotations: annotations}
}

// steps is at most maxResultSteps steps as JSON.
func steps(list []fleetv1.InstallationStep) string {
	if len(list) > maxResultSteps {
		list = list[:maxResultSteps]
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "[]"
	}
	return string(raw)
}
