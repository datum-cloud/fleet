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

const askAgain = " Datum does not repeat a restart. Restart the server again if you still need it."

var (
	powerFulfilled = powerAnswer{metav1.ConditionTrue, fleetv1.ReasonPowerFulfilled,
		"The latest power request is complete."}
	powerInProgress = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerInProgress,
		"Datum is carrying out the power request."}
	powerWaitingForOtherWork = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForOtherWork,
		"The power request waits for other work on the server to finish."}
	powerWaitingForReading = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerWaitingForReading,
		"Datum has no current reading of the server's power. The power request waits until Datum reads the server again."}
	powerServerNotResponding = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerServerNotResponding,
		"The server's management controller is not responding, so Datum has no current reading of the server's power. The power request waits until it responds."}
	powerWaitingForProvider = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerWaitingForProvider,
		"The power request waits for the provider to resolve a problem with the server. Datum tries again."}
	powerNotSupported = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerNotSupported,
		"Datum cannot make this power change on the server."}
	powerRefused = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRefused,
		"The power request was refused because of a problem with how the server is set up. Datum tries again."}

	// A restart ends once; these say how.
	restartRefused = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRefused,
		"The restart was refused because of a problem with how the server is set up. Contact the provider. Datum does not repeat a restart, so once the provider has fixed it, restart the server again if you still need it."}
	restartFailed = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The restart ended and the server did not restart." + askAgain}
	restartExpired = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The restart ended before Datum could start it." + askAgain}
	restartUnreachable = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The restart ended because the server's management controller did not respond." + askAgain}
	restartServerOff = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerFailed,
		"The restart was not carried out because the server is off. Datum does not repeat a restart. Power the server on, then restart it again if you still need it."}
	restartResultUnknown = powerAnswer{metav1.ConditionUnknown, fleetv1.ReasonPowerResultUnknown,
		"The restart ended and Datum could not confirm its result, so the server may have restarted." + askAgain}

	// The last attempt to apply powerState ended without the setting shown.
	retryNotSeen = map[ops.PowerAction]powerAnswer{
		ops.PowerOn:       {metav1.ConditionFalse, fleetv1.ReasonPowerRetrying, "The server did not turn on in time. Datum tries again."},
		ops.PowerForceOff: {metav1.ConditionFalse, fleetv1.ReasonPowerRetrying, "The server did not turn off in time. Datum tries again."},
	}
	retryNotHeld = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRetrying,
		"The server reached the requested power state and then left it. Datum waits, then tries again."}
	retryExpired = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRetrying,
		"The last attempt ended before Datum could start it. Datum tries again."}
	retryUnreachable = powerAnswer{metav1.ConditionFalse, fleetv1.ReasonPowerRetrying,
		"The server's management controller did not respond. Datum tries again."}
)

// endedPower is what a customer is told when a restart ends with each
// internal reason. Every reason a power operation may carry has an entry.
var endedPower = map[string]powerAnswer{
	custody.ReasonUnsupportedKind:     powerNotSupported,
	custody.ReasonResetTypeNotOffered: powerNotSupported,

	custody.ReasonInputMismatch:          restartRefused,
	custody.ReasonCredentialMissing:      restartRefused,
	custody.ReasonPinNotApproved:         restartRefused,
	custody.ReasonPublicKeyMismatch:      restartRefused,
	custody.ReasonNotEnrolled:            restartRefused,
	custody.ReasonCreatorNotPermitted:    restartRefused,
	custody.ReasonHolderMismatch:         restartRefused,
	custody.ReasonDeviceIdentityMismatch: restartRefused,
	custody.ReasonSharedPublicKey:        restartRefused,
	custody.ReasonNameMismatch:           restartRefused,
	custody.ReasonSnapshotInvalid:        restartRefused,
	custody.ReasonAdoptedDevice:          restartRefused,
	custody.ReasonExternalWorkload:       restartRefused,
	custody.ReasonSystemUUIDNotRecorded:  restartRefused,

	custody.ReasonOperationInProgress: restartExpired,
	custody.ReasonDiscoveryNotCurrent: restartExpired,
	custody.ReasonDeviceUnplaced:      restartExpired,
	custody.ReasonWorkerRunning:       restartExpired,
	custody.ReasonStale:               restartExpired,
	custody.ReasonExpired:             restartExpired,
	custody.ReasonSuperseded:          restartExpired,
	custody.ReasonWithdrawn:           restartExpired,
	custody.ReasonStopped:             restartExpired,

	custody.ReasonBMCUnavailable:      restartUnreachable,
	custody.ReasonBMCSystemUnanswered: restartUnreachable,

	custody.ReasonNotPoweredOn:         restartServerOff,
	custody.ReasonPowerStateNotSettled: restartFailed,

	// The site raises an identity mismatch after the command too.
	custody.ReasonSystemUUIDMismatch: restartResultUnknown,
	custody.ReasonStepFailed:         restartResultUnknown,
	custody.ReasonDeadlineExceeded:   restartResultUnknown,
	custody.ReasonInvalidEvidence:    restartResultUnknown,
	custody.ReasonUndeclared:         restartResultUnknown,
}

// powerCondition says where the Machine's power request stands, from the
// allocation's power operations, the power just projected and whether that
// reading is current, or returns nil when the Machine asks for nothing.
func powerCondition(machine *fleetv1.Machine, held *fleetv1.MachineAllocation, request *allocation.PowerRequest, device *inventory.Device, current bool) *metav1.Condition {
	if pending := request.Pending(); pending != nil {
		return runningPower(pending.Status, device).condition()
	}
	met := current && machine.Status.Power != nil && machine.Status.Power.State == machine.Spec.PowerState
	// A restart's result stands until the Machine asks for something else:
	// another token, or a setting a current reading does not show, once
	// Datum has tried to apply it since the restart.
	if token := machine.Spec.RestartRequest; token != "" && token != held.Spec.InitialRestartRequest {
		if restart := request.Restart(token); restart != nil && (!request.Asked || met ||
			restart.Spec.MachineGeneration == machine.Generation && (request.Last == nil || request.Last.CreationTimestamp.Before(&restart.CreationTimestamp))) {
			return restartResult(restart.Status).condition()
		}
	}
	switch {
	case !request.Asked:
		return nil
	case !current:
		return unreadPower(device).condition()
	case met:
		return powerFulfilled.condition()
	case request.Busy:
		return powerWaitingForOtherWork.condition()
	case request.Exhausted:
		return powerNotSupported.condition()
	case request.Last != nil && request.Last.Status.Phase != ops.PhaseSucceeded:
		return settingRetry(request.Last).condition()
	case !request.Retry.IsZero():
		return retryNotHeld.condition()
	}
	return powerInProgress.condition()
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

// unreadPower is the answer while the server's power has no current reading.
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
	return restartResultUnknown
}

// settingRetry is the answer after an attempt to apply powerState ended
// without the setting shown. Datum tries every one again except an action
// the server does not offer.
func settingRetry(last *ops.DevicePowerOperation) powerAnswer {
	reason := last.Status.Reason
	switch allocation.SettingRetry(reason) {
	case allocation.RetryNever:
		return powerNotSupported
	case allocation.RetryNow:
		return retryExpired
	}
	switch restartResult(last.Status) {
	case restartRefused:
		return powerWaitingForProvider
	case restartUnreachable:
		return retryUnreachable
	}
	if answer, ok := retryNotSeen[last.Spec.Action]; ok {
		return answer
	}
	return retryExpired
}
