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
	"go.datum.net/fleet/internal/ipmi"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const Kind = "DeviceBMCReset"

const (
	DefaultWithin = 10 * time.Minute
	defaultPoll   = 10 * time.Second
	outagePolls   = 3
	redfishStep   = "reset-bmc"
	ipmiStep      = "reset-bmc-ipmi"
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
	if err := json.Unmarshal(work.Inputs, &spec); err != nil || spec.ExpectedSystemUUID == "" || !slices.Contains([]ops.BMCResetMethod{"", ops.BMCResetRedfish, ops.BMCResetIPMI}, spec.Method) {
		return refuse(site.ReasonInputMismatch, "the admitted inputs are not a BMC reset")
	}
	return nil
}

type sent struct {
	Method       ops.BMCResetMethod   `json:"method"`
	SystemBefore ops.BMCSystemState   `json:"systemBefore"`
	ResetType    ops.ManagerResetType `json:"resetType"`
	At           time.Time            `json:"at"`
}

func (s sent) evidence() ops.BMCResetEvidence {
	at := metav1.NewTime(s.At.Truncate(time.Second))
	return ops.BMCResetEvidence{Method: s.Method, SystemBefore: s.SystemBefore, ResetType: s.ResetType, RequestSentAt: &at}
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
	if resumed {
		return r.run(ctx, work, connection, reset, nil)
	}
	var spec ops.DeviceBMCResetSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, refuse(site.ReasonInputMismatch, "the admitted inputs are not a BMC reset")
	}
	if spec.OnlyIfHung && connection.SystemAnswered {
		return nil, refuse(custody.ReasonBMCAnswered, "the BMC answers for its System again, so the site sent nothing")
	}
	if spec.Method == ops.BMCResetIPMI && connection.ColdReset == nil {
		return nil, refuse(custody.ReasonIPMINotAllowed, "this site does not send IPMI resets")
	}
	controller, refusal := redfish.Controller{}, connection.Unreadable
	if refusal == nil {
		controller, refusal = ready(ctx, connection)
	} else if busy := occupied(ctx, connection, controller); busy != nil {
		refusal = busy
	}
	proven := connection.KeyProven || refusal == nil
	if refusal != nil && refusal.Reason != site.ReasonBMCUnavailable && refusal.Reason != custody.ReasonResetTypeNotOffered {
		return nil, refusal
	}
	if refusal == nil && spec.Method != ops.BMCResetIPMI {
		evidence, err := r.run(ctx, work, connection, r.planned(connection, ops.BMCResetRedfish, ops.ManagerResetType(controller.ResetType())),
			func(ctx context.Context) error { return send(ctx, connection.BMC, controller) })
		if !errors.As(err, &refusal) || refusal.Reason != custody.ReasonResetTypeNotOffered || connection.ColdReset == nil || spec.Method == ops.BMCResetRedfish {
			return evidence, err
		}
	}
	if connection.ColdReset == nil || spec.Method == ops.BMCResetRedfish {
		return nil, refusal
	}
	if !proven && (spec.Method != ops.BMCResetIPMI || spec.OnlyIfHung) {
		return nil, because(refuse(site.ReasonBMCUnavailable, "the BMC answered nothing over Redfish, so it did not show its approved key and the site sent no IPMI reset: order one with method IPMI to send it anyway"), refusal)
	}
	return r.run(ctx, work, connection, r.planned(connection, ops.BMCResetIPMI, ops.ManagerColdReset), func(ctx context.Context) error {
		err := connection.ColdReset(ctx)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case errors.Is(err, ipmi.ErrCredential):
			return because(refuse(custody.ReasonIPMIResetNotSent, "IPMI takes a username of at most 16 bytes and a password of at most 20, so the Device's BMC credential cannot be used for it"), err)
		case errors.Is(err, ipmi.ErrLogin):
			return because(refuse(custody.ReasonIPMIResetNotSent, "the BMC did not prove over IPMI that it holds the Device's BMC password, so the site sent no reset"), err)
		case errors.Is(err, ipmi.ErrRefused):
			return because(refuse(custody.ReasonIPMIResetNotSent, "the BMC refused an IPMI cold reset"), err)
		}
		return because(refuse(custody.ReasonIPMIResetNotSent, "the site opened no IPMI session with the BMC, so it sent no reset"), err)
	})
}

func (r Reset) planned(connection *site.ManagerConnection, method ops.BMCResetMethod, kind ops.ManagerResetType) sent {
	reset := sent{Method: method, SystemBefore: ops.BMCSystemUnanswered, ResetType: kind, At: r.now()}
	if connection.SystemAnswered {
		reset.SystemBefore = ops.BMCSystemAnswered
	}
	return reset
}

func (r Reset) run(ctx context.Context, work *site.Work, connection *site.ManagerConnection, reset sent, send func(context.Context) error) (any, error) {
	var result *ops.BMCResetEvidence
	observe := func(ctx context.Context) error {
		observed, err := r.observe(ctx, connection, reset)
		result = observed
		return err
	}
	name := redfishStep
	if reset.Method == ops.BMCResetIPMI {
		name = ipmiStep
	}
	if err := work.Step(ctx, site.Step{
		Name:    name,
		Payload: reset,
		Send:    send,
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
	if refusal := impostor(err); refusal != nil {
		return controller, refusal
	}
	switch {
	case errors.Is(err, redfish.ErrManagerUnproven):
		return controller, because(refuse(custody.ReasonBMCManagerUnproven, "the site cannot show that the BMC's manager serves this server alone, so it sent nothing"), err)
	case errors.Is(err, redfish.ErrManagerMedia):
		return controller, because(refuse(custody.ReasonBMCBusy, "the BMC links its virtual media outside its manager, so the site cannot show that none is inserted and sent nothing"), err)
	case errors.Is(err, redfish.ErrUnsupported), err == nil && controller.ResetType() == "":
		if busy := occupied(ctx, connection, controller); busy != nil {
			return controller, busy
		}
		return controller, because(refuse(custody.ReasonResetTypeNotOffered, "the BMC offers no restart of its manager that the site can send"), err)
	case err != nil:
		if busy := occupied(ctx, connection, controller); busy != nil {
			return controller, busy
		}
		return controller, because(refuse(site.ReasonBMCUnavailable, "the BMC's manager could not be read, so the site sent nothing"), err)
	}
	if err := connection.BMC.ControllerIdle(ctx, controller); inUse(err) != nil {
		return controller, inUse(err)
	} else if err != nil {
		return controller, because(refuse(custody.ReasonBMCBusy, "the site could not show that no virtual media, update or task is in use, so it sent nothing"), err)
	}
	return controller, nil
}

// occupied refuses a reset of a BMC that Redfish cannot reset when Redfish
// still shows something in use. What cannot be read refuses nothing here: the
// manager orders no reset by itself while an erase it started may still run,
// and a person's IPMI reset is the way out when nothing answers.
func occupied(ctx context.Context, connection *site.ManagerConnection, controller redfish.Controller) *custody.Refusal {
	return inUse(connection.BMC.ControllerIdle(ctx, controller))
}

func inUse(err error) *custody.Refusal {
	if refusal := impostor(err); refusal != nil {
		return refusal
	}
	if errors.Is(err, redfish.ErrControllerBusy) {
		return because(refuse(custody.ReasonBMCBusy, "the BMC shows virtual media inserted, an update or a task running, so the site sent nothing"), err)
	}
	return nil
}

func impostor(err error) *custody.Refusal {
	switch {
	case errors.Is(err, redfish.ErrPinMismatch):
		return because(refuse(site.ReasonPublicKeyMismatch, "the BMC presented a key other than the approved one, so the site sent nothing"), err)
	case errors.Is(err, redfish.ErrIdentity):
		return because(refuse(custody.ReasonDeviceIdentityMismatch, "the BMC reports another system, so the site sent nothing"), err)
	}
	return nil
}

func send(ctx context.Context, bmc *redfish.Client, controller redfish.Controller) error {
	err := bmc.ResetController(ctx, controller)
	if refusal := impostor(err); refusal != nil {
		return refusal
	}
	var status redfish.Status
	switch {
	case err == nil:
		return nil
	case errors.As(err, &status) && status.Code < 500, errors.Is(err, redfish.ErrUnauthorized), errors.Is(err, redfish.ErrUnsupported):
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
		return nil, because(refuse(custody.ReasonBMCSystemUnanswered, "the site reset the BMC with %s and the System did not answer within %s, so reset the BMC out of band", reset.ResetType, within), last)
	}
}

func journaled(work *site.Work) (sent, bool, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return sent{}, false, err
	}
	var latest sent
	found := false
	for _, entry := range journal {
		if entry.Operation != work.Key() || entry.Step != redfishStep && entry.Step != ipmiStep {
			continue
		}
		var recorded sent
		if err := json.Unmarshal(entry.Payload, &recorded); err != nil || recorded.At.IsZero() {
			return sent{}, false, errors.New("the journaled BMC reset is unreadable")
		}
		latest, found = recorded, true
	}
	return latest, found, nil
}
