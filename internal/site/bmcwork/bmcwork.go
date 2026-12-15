package bmcwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const Kind = "DeviceBMCReset"

const (
	DefaultWithin = 10 * time.Minute
	defaultPoll   = 10 * time.Second
	outagePolls   = 3
	resetStep     = "reset-bmc"
)

type Reset struct {
	Within time.Duration
	Poll   time.Duration
	Now    func() time.Time
}

var (
	_ site.ManagerKind = Reset{}
	_ site.Recoverer   = Reset{}
)

func (Reset) ReachesManagerOnly() {}

func (Reset) RecoverWithin() time.Duration { return time.Minute }

func (Reset) Recover(_ context.Context, work *site.Work, _ *custody.Refusal) error {
	if journal, err := work.Store().Journal(work.Device); err == nil && slices.ContainsFunc(journal, func(entry site.Entry) bool { return entry.Operation == work.Key() }) {
		return &site.Cause{Message: "the operation's deadline passed while the BMC reset was stopped; it was not continued and its outcome is unknown"}
	}
	return &site.Cause{Message: "an earlier site process began this BMC reset and its journal was lost, so it may have sent the reset. " +
		"Nothing was sent again; check that discovery reads the BMC and submit a new operation if the reset is still wanted. The outcome is unknown"}
}

func (r Reset) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func positive(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func refuse(reason, format string, args ...any) *custody.Refusal {
	return &custody.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func because(refusal *custody.Refusal, cause error) *custody.Refusal {
	refusal.Cause = cause
	return refusal
}

func (Reset) Check(_ context.Context, work *site.Work) *custody.Refusal {
	if _, ok := work.Connection.(*site.ManagerConnection); !ok {
		return refuse(site.ReasonUnsupportedKind, "this site does not reach the server's BMC over Redfish")
	}
	var spec ops.DeviceBMCResetSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil || spec.ExpectedSystemUUID == "" {
		return refuse(site.ReasonInputMismatch, "the admitted inputs are not a BMC reset")
	}
	return nil
}

type sent struct {
	SystemBefore ops.BMCSystemState   `json:"systemBefore"`
	ResetType    ops.ManagerResetType `json:"resetType"`
	At           time.Time            `json:"at"`
}

func (s sent) evidence() ops.BMCResetEvidence {
	at := metav1.NewTime(s.At.Truncate(time.Second))
	return ops.BMCResetEvidence{SystemBefore: s.SystemBefore, ResetType: s.ResetType, RequestSentAt: &at}
}

func (r Reset) Run(ctx context.Context, work *site.Work) (any, error) {
	connection, ok := work.Connection.(*site.ManagerConnection)
	if !ok {
		return nil, refuse(site.ReasonUnsupportedKind, "this site does not reach the server's BMC over Redfish")
	}
	reset, resumed, err := journaled(work)
	if err != nil {
		return nil, err
	}
	var controller redfish.Controller
	if !resumed {
		var spec ops.DeviceBMCResetSpec
		if err := json.Unmarshal(work.Inputs, &spec); err != nil {
			return nil, refuse(site.ReasonInputMismatch, "the admitted inputs are not a BMC reset")
		}
		if spec.OnlyIfHung && connection.SystemAnswered {
			return nil, refuse(custody.ReasonBMCAnswered, "the BMC answers for its System again, so the site sent nothing")
		}
		var refusal *custody.Refusal
		if controller, refusal = ready(ctx, connection); refusal != nil {
			return nil, refusal
		}
		reset = sent{SystemBefore: ops.BMCSystemUnanswered, ResetType: ops.ManagerResetType(controller.ResetType()), At: r.now()}
		if connection.SystemAnswered {
			reset.SystemBefore = ops.BMCSystemAnswered
		}
	}
	var result *ops.BMCResetEvidence
	observe := func(ctx context.Context) error {
		observed, err := r.observe(ctx, connection, reset)
		result = observed
		return err
	}
	if err := work.Step(ctx, site.Step{
		Name:    resetStep,
		Payload: reset,
		Send:    func(ctx context.Context) error { return send(ctx, connection.BMC, controller) },
		Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) {
			err := observe(ctx)
			return err == nil, err
		},
	}); err != nil {
		return nil, &site.FailedWith{Err: err, Evidence: reset.evidence()}
	}
	if result == nil {
		if err := observe(ctx); err != nil {
			return nil, &site.FailedWith{Err: err, Evidence: reset.evidence()}
		}
	}
	return *result, nil
}

func ready(ctx context.Context, connection *site.ManagerConnection) (redfish.Controller, *custody.Refusal) {
	controller, err := connection.BMC.Controller(ctx, connection.Target)
	switch {
	case errors.Is(err, redfish.ErrManagerUnproven):
		return controller, because(refuse(custody.ReasonBMCManagerUnproven, "the site cannot show that the BMC's manager serves this server alone, so it sent nothing"), err)
	case errors.Is(err, redfish.ErrManagerMedia):
		return controller, because(refuse(custody.ReasonBMCBusy, "the BMC links its virtual media outside its manager, so the site cannot show that none is inserted and sent nothing"), err)
	case errors.Is(err, redfish.ErrUnsupported), err == nil && controller.ResetType() == "":
		return controller, because(refuse(custody.ReasonResetTypeNotOffered, "the BMC offers no restart of its manager that the site can send"), err)
	case err != nil:
		return controller, because(refuse(site.ReasonBMCUnavailable, "the BMC's manager could not be read, so the site sent nothing"), err)
	}
	if err := connection.BMC.ControllerIdle(ctx, controller); errors.Is(err, redfish.ErrControllerBusy) {
		return controller, because(refuse(custody.ReasonBMCBusy, "the BMC shows virtual media inserted, an update or a task running, so the site sent nothing"), err)
	} else if err != nil {
		return controller, because(refuse(custody.ReasonBMCBusy, "the site could not show that no virtual media, update or task is in use, so it sent nothing"), err)
	}
	return controller, nil
}

func send(ctx context.Context, bmc *redfish.Client, controller redfish.Controller) error {
	err := bmc.ResetController(ctx, controller)
	var status redfish.Status
	switch {
	case err == nil:
		return nil
	case errors.As(err, &status) && status.Code < 500, errors.Is(err, redfish.ErrUnauthorized), errors.Is(err, redfish.ErrUnsupported), errors.Is(err, redfish.ErrPinMismatch):
		return because(refuse(custody.ReasonResetTypeNotOffered, "the BMC refused a %s of its manager", controller.ResetType()), err)
	case ctx.Err() != nil:
		return context.Cause(ctx)
	}
	return nil
}

func (r Reset) observe(ctx context.Context, connection *site.ManagerConnection, reset sent) (*ops.BMCResetEvidence, error) {
	within := positive(r.Within, DefaultWithin)
	until := reset.At.Add(within)
	outage, answered, missed := false, false, 0
	var last error
	for {
		timer := time.NewTimer(positive(r.Poll, defaultPoll))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, context.Cause(ctx)
		case <-timer.C:
		}
		_, err := connection.BMC.Identify(ctx, connection.Target)
		switch {
		case errors.Is(err, redfish.ErrPinMismatch):
			return nil, refuse(site.ReasonPublicKeyMismatch, "after the reset, the BMC presented a key other than the approved one")
		case errors.Is(err, redfish.ErrIdentity):
			return nil, refuse(custody.ReasonDeviceIdentityMismatch, "after the reset, the BMC reports another system")
		case err == nil:
			answered, missed = true, 0
			evidence := reset.evidence()
			at := metav1.NewTime(r.now().Truncate(time.Second))
			evidence.SystemAnsweredAt = &at
			switch {
			case outage:
				evidence.Proof = ops.BMCResetObservedOutage
			case reset.SystemBefore == ops.BMCSystemUnanswered:
				evidence.Proof = ops.BMCResetSystemRecovered
			}
			if evidence.Proof != "" {
				return &evidence, nil
			}
		case ctx.Err() != nil:
			return nil, context.Cause(ctx)
		default:
			last = err
			if redfish.SystemFault(err) || errors.Is(err, redfish.ErrUnauthorized) {
				missed = 0
			} else {
				missed++
			}
			outage = outage || missed >= outagePolls
			answered = false
		}
		if r.now().Before(until) {
			continue
		}
		if answered {
			return nil, refuse(custody.ReasonBMCResetUnproven, "the BMC accepted the reset and kept answering for %s, so nothing shows that it restarted", within)
		}
		return nil, because(refuse(custody.ReasonBMCSystemUnanswered, "the site reset the BMC's manager with %s and the System did not answer within %s, so reset the BMC out of band", reset.ResetType, within), last)
	}
}

func journaled(work *site.Work) (sent, bool, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return sent{}, false, err
	}
	for _, entry := range journal {
		if entry.Operation != work.Key() || entry.Step != resetStep {
			continue
		}
		var recorded sent
		if err := json.Unmarshal(entry.Payload, &recorded); err != nil || recorded.At.IsZero() {
			return sent{}, false, errors.New("the journaled BMC reset is unreadable")
		}
		return recorded, true, nil
	}
	return sent{}, false, nil
}
