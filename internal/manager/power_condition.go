package manager

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// powerAnswer is one thing a customer is told about a power request. The
// messages are fixed, so they carry nothing internal, stay short, and never
// change with the clock.
type powerAnswer struct {
	status          metav1.ConditionStatus
	reason, message string
}

func (a powerAnswer) condition() *metav1.Condition {
	return &metav1.Condition{Type: fleetv1.ConditionPowerRequestFulfilled, Status: a.status, Reason: a.reason, Message: a.message}
}

const askAgain = " Fleet does not repeat the request. To ask again, change powerState, or set a new restartRequest."

var (
	powerFulfilled = powerAnswer{metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled,
		"The latest power request is complete."}
	powerInProgress = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerInProgress,
		"Fleet is carrying out the power request."}
	powerWaitingForOtherWork = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork,
		"The power request waits for other work on the server to finish."}
	powerWaitingForReading = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading,
		"Fleet does not know the server's current power state. The power request waits until Fleet reads the server again."}
	powerServerNotResponding = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerServerNotResponding,
		"The server's management controller is not responding, so Fleet does not know the server's current power state. The power request waits until it responds."}
	powerWaitingForProvider = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForProvider,
		"The power request waits for the provider to resolve a problem with the server."}
	powerNotSupported = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported,
		"Fleet cannot make this power change on the server."}
	powerRefused = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRefused,
		"The power request was refused because of a problem with how the server is set up. Contact the provider."}
	powerFailed = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The power request ended and the server is not in the requested state." + askAgain}
	powerExpired = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The power request ended before Fleet could start it." + askAgain}
	powerUnreachable = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The power request ended because the server's management controller did not respond." + askAgain}
	powerServerOff = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The restart was not carried out because the server is off." + askAgain}
	powerResultUnknown = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown,
		"The power request ended and Fleet could not confirm its result, so the server's power may have changed." + askAgain}
	powerChangedSince = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerChangedSince,
		"The power request was carried out, and the server's power changed afterwards." + askAgain}
)

// endedPower is what a customer is told when a power operation ends with each
// internal reason. Every reason a power operation may carry has an entry.
var endedPower = map[string]powerAnswer{
	custody.ReasonUnsupportedKind:     powerNotSupported,
	custody.ReasonResetTypeNotOffered: powerNotSupported,

	custody.ReasonInputMismatch:          powerRefused,
	custody.ReasonCredentialMissing:      powerRefused,
	custody.ReasonPinNotApproved:         powerRefused,
	custody.ReasonPublicKeyMismatch:      powerRefused,
	custody.ReasonNotEnrolled:            powerRefused,
	custody.ReasonCreatorNotPermitted:    powerRefused,
	custody.ReasonHolderMismatch:         powerRefused,
	custody.ReasonDeviceIdentityMismatch: powerRefused,
	custody.ReasonSharedPublicKey:        powerRefused,
	custody.ReasonNameMismatch:           powerRefused,
	custody.ReasonSnapshotInvalid:        powerRefused,
	custody.ReasonAdoptedDevice:          powerRefused,
	custody.ReasonExternalWorkload:       powerRefused,
	custody.ReasonSystemUUIDNotRecorded:  powerRefused,

	custody.ReasonOperationInProgress: powerExpired,
	custody.ReasonDiscoveryNotCurrent: powerExpired,
	custody.ReasonDeviceUnplaced:      powerExpired,
	custody.ReasonWorkerRunning:       powerExpired,
	custody.ReasonStale:               powerExpired,
	custody.ReasonExpired:             powerExpired,
	custody.ReasonSuperseded:          powerExpired,
	custody.ReasonWithdrawn:           powerExpired,
	custody.ReasonStopped:             powerExpired,

	custody.ReasonBMCUnavailable:      powerUnreachable,
	custody.ReasonBMCSystemUnanswered: powerUnreachable,

	custody.ReasonNotPoweredOn:         powerServerOff,
	custody.ReasonPowerStateNotSettled: powerFailed,

	// The site raises an identity mismatch after the command too.
	custody.ReasonSystemUUIDMismatch: powerResultUnknown,
	custody.ReasonStepFailed:         powerResultUnknown,
	custody.ReasonDeadlineExceeded:   powerResultUnknown,
	custody.ReasonInvalidEvidence:    powerResultUnknown,
	custody.ReasonUndeclared:         powerResultUnknown,
}

// powerCondition says where the Machine's power request stands, from the
// allocation's power operations and the power just projected, or returns nil
// when the Machine asks for nothing.
func powerCondition(machine *fleetv1.Machine, held *fleetv1.MachineAllocation, request *allocation.PowerRequest, device *inventory.Device) *metav1.Condition {
	if pending := request.Pending(); pending != nil {
		return runningPower(pending.Status, device).condition()
	}
	observed := ops.ObservedPowerState("")
	if machine.Status.Power != nil {
		observed = ops.ObservedPowerState(machine.Status.Power.State)
	}
	met := string(observed) == machine.Spec.PowerState
	newest := request.Newest()
	latest := newest != nil && newest.Spec.MachineGeneration == machine.Generation
	// A restart's result stands until the Machine asks for something else:
	// another token, or a powerState the server does not show.
	if token := machine.Spec.RestartRequest; newest != nil && token != "" && token != held.Spec.InitialRestartRequest && newest.Spec.RestartRequest == token &&
		(latest || !request.Asked || met) {
		return restartResult(newest.Status).condition()
	}
	switch {
	case !request.Asked:
		return nil
	case met:
		return powerFulfilled.condition()
	case !latest:
		return unreadPower(device).condition()
	}
	return powerResult(newest.Status, observed.Settled()).condition()
}

// runningPower is the answer for an operation custody has not ended.
func runningPower(status ops.OperationStatus, device *inventory.Device) powerAnswer {
	switch {
	case status.Phase != ops.PhasePending || status.Reason == "":
		return powerInProgress
	case status.Reason == custody.ReasonOperationInProgress:
		return powerWaitingForOtherWork
	case status.Reason == custody.ReasonDiscoveryNotCurrent:
		return unreadPower(device)
	}
	return powerWaitingForProvider
}

// unreadPower is the answer while the server's power is not known.
func unreadPower(device *inventory.Device) powerAnswer {
	if device != nil {
		switch custody.BMCFault(device) {
		case custody.ReasonBMCSystemUnanswered, custody.ReasonBMCRedfishStuck:
			return powerServerNotResponding
		}
	}
	return powerWaitingForReading
}

func restartResult(status ops.OperationStatus) powerAnswer {
	if status.Phase == ops.PhaseSucceeded {
		return powerFulfilled
	}
	if answer, ok := endedPower[status.Reason]; ok {
		return answer
	}
	return powerResultUnknown
}

// powerResult is the answer for an ended powerState request the server does
// not show. Once its power is read again, an unconfirmed result is known: the
// server is not in the requested state.
func powerResult(status ops.OperationStatus, known bool) powerAnswer {
	answer := restartResult(status)
	switch {
	case !known:
		return answer
	case answer == powerFulfilled:
		return powerChangedSince
	case answer == powerResultUnknown:
		return powerFailed
	}
	return answer
}
