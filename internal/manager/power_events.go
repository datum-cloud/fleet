package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// Power Events the projector records on a Machine. Machine activity decides
// which become History lines.
const (
	// EventPowerApplied follows a current reading that shows the setting
	// after Datum acted on it.
	EventPowerApplied = "PowerApplied"
	// EventPowerPending is a warning once per pendingSince, when the setting
	// has waited powerPendingAfter.
	EventPowerPending = "PowerPending"
	// EventPowerReapplied follows the start of an operation that returns the
	// server to its setting after a change Datum did not make.
	EventPowerReapplied = "PowerReapplied"
)

// AnnotationPower carries the setting a PowerReapplied Event restores.
const AnnotationPower = "metal.datumapis.com/power"

// PowerEventReporter is the component the power Events name.
const PowerEventReporter = "metal.datumapis.com/platform"

// powerPendingAfter is how long a setting waits before PowerPending.
const powerPendingAfter = 10 * time.Minute

// powerEventTimeout bounds the Events of one pass. An Event is a best-effort
// record and never holds back the status it follows.
const powerEventTimeout = 2 * time.Second

// powerEvents records the Events one pass of the projector earned. Each name
// and UID derive from the Machine, the setting's generation and the reading
// time. Live reads each name first, so a repeated pass or a restarted
// projector records none twice; a nil live leaves that to the create.
func powerEvents(ctx context.Context, live client.Reader, consumer client.Client, previous, updated *fleetv1.Machine, served *servedPower, read machinePower, now time.Time) {
	if served == nil || !served.Asked || updated.Status.Power == nil {
		return
	}
	setting, power := updated.Spec.PowerState, updated.Status.Power
	before := previous.Status.Power
	// Datum acted on a setting that waited, and a current reading shows it.
	if before != nil && before.PendingSince != nil && power.PendingSince == nil && power.State == setting && power.ObservedAt != nil && actedOn(served, updated.Generation) {
		powerEvent(ctx, live, consumer, updated, "applied", power.ObservedAt.Time, corev1.EventTypeNormal, EventPowerApplied, "Datum set the power to "+setting+".", nil, now)
	}
	if since := power.PendingSince; since != nil && !now.Before(powerWarningAt(served, since.Time)) {
		powerEvent(ctx, live, consumer, updated, "pending", since.Time, corev1.EventTypeWarning, EventPowerPending, "The power setting "+setting+" has not taken effect for 10 minutes.", nil, now)
	}
	// An operation started this pass returns the server to a setting it had
	// before, with nothing Datum ran since.
	if operation := served.Operation; operation != nil && operation.Spec.ReadingAt != nil && reapplied(previous, served, read.lastFinished) {
		powerEvent(ctx, live, consumer, updated, "reapplied", operation.Spec.ReadingAt.Time, corev1.EventTypeNormal, EventPowerReapplied,
			"Datum set the power back to "+setting+".", map[string]string{AnnotationPower: setting}, now)
	}
}

// actedOn reports an attempt to apply the setting in this generation.
func actedOn(served *servedPower, generation int64) bool {
	for _, operation := range served.Operations {
		if operation.Spec.RestartRequest == "" && operation.Spec.MachineGeneration == generation {
			return true
		}
	}
	return false
}

// powerWarningAt is when a setting pending since the time given earns
// PowerPending: after powerPendingAfter. A server that left its setting after
// an attempt that worked did take the setting, and only waits to have it
// applied again. The warning then waits until the success is older than the
// longest retry wait and powerPendingAfter, or until the next operation has
// been open for powerPendingAfter.
func powerWarningAt(served *servedPower, since time.Time) time.Time {
	at := since.Add(powerPendingAfter)
	if served == nil || served.Last == nil || served.Last.Status.Phase != ops.PhaseSucceeded || served.Last.Status.FinishedAt == nil {
		return at
	}
	held := served.Last.Status.FinishedAt.Add(allocation.LastSettingRetry + powerPendingAfter)
	if pending := served.Pending(); pending != nil && pending.Spec.ReadingAt != nil {
		if open := pending.Spec.ReadingAt.Add(powerPendingAfter); open.Before(held) {
			held = open
		}
	}
	if at.Before(held) {
		return held
	}
	return at
}

// reapplied reports a setting the server had and left by a change Datum did
// not make, such as a shutdown from inside the OS. Either the condition last
// read it as met at this generation, or the last attempt of this generation
// succeeded, which still holds after the retry wait. No other operation may
// have finished since: after Datum's own install it is not. A later pass
// looks the Event up again while the open operation's condition is not
// InProgress, such as WaitingForOtherWork, WaitingForProvider or Unknown. It
// finds the Event by name and records no second one.
func reapplied(previous *fleetv1.Machine, served *servedPower, lastFinished *metav1.Time) bool {
	stated := apimeta.FindStatusCondition(previous.Status.Conditions, fleetv1.ConditionPowerRequestFulfilled)
	if stated == nil || stated.ObservedGeneration != previous.Generation {
		return false
	}
	var met metav1.Time
	switch last := served.Last; {
	case stated.Status == metav1.ConditionTrue:
		met = stated.LastTransitionTime
	case stated.Reason != fleetv1.ReasonPowerInProgress && last != nil && last.Status.Phase == ops.PhaseSucceeded && last.Status.FinishedAt != nil:
		met = *last.Status.FinishedAt
	default:
		return false
	}
	for _, operation := range served.Operations {
		if finished := operation.Status.FinishedAt; finished != nil && met.Before(finished) {
			return false
		}
	}
	return lastFinished == nil || !met.Before(lastFinished)
}

func powerEvent(ctx context.Context, live client.Reader, consumer client.Client, machine *fleetv1.Machine, key string, at time.Time, eventType, reason, message string, annotations map[string]string, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, powerEventTimeout)
	defer cancel()
	stamp := metav1.NewTime(at)
	if at.IsZero() {
		stamp = metav1.NewTime(now)
	}
	name, uid := powerEventIdentity(machine, key, at)
	event := &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{Namespace: machine.Namespace, Name: name, UID: uid, Annotations: annotations},
		InvolvedObject:      corev1.ObjectReference{APIVersion: fleetv1.GroupVersion.String(), Kind: "Machine", Namespace: machine.Namespace, Name: machine.Name, UID: machine.UID},
		Reason:              reason,
		Message:             message,
		Type:                eventType,
		Source:              corev1.EventSource{Component: PowerEventReporter},
		ReportingController: PowerEventReporter,
		ReportingInstance:   PowerEventReporter,
		FirstTimestamp:      stamp,
		LastTimestamp:       stamp,
		Count:               1,
	}
	// A failed read skips the Event, since it may exist. The status it
	// follows is already written, so a later pass does not record it.
	if err := recordOnce(ctx, live, consumer, event); err != nil {
		log.FromContext(ctx).Info("the Machine's power Event could not be recorded", "namespace", machine.Namespace, "machine", machine.Name, "reason", reason, "error", err.Error())
	}
}

// powerEventIdentity is a power Event's object name and UID. The name is the
// Machine's name and a digest of the Machine's UID, its generation, the
// Event's kind and the reading time. The UID is a UUID made from the same
// digest, so a store that keeps a client-set UID drops a copy written again.
func powerEventIdentity(machine *fleetv1.Machine, key string, at time.Time) (string, types.UID) {
	sum := sha256.Sum256([]byte(string(machine.UID) + "/" + strconv.FormatInt(machine.Generation, 10) + "/" + key + "/" + strconv.FormatInt(at.Unix(), 10)))
	prefix := machine.Name
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	return strings.TrimRight(prefix, ".-") + ".power." + hex.EncodeToString(sum[:])[:16], digestUID(sum[:])
}
