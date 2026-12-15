package site

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

const ReasonSystemUnanswered = custody.ReasonBMCSystemUnanswered

const (
	DefaultControllerResetAttempts = 2
	DefaultControllerResetWindow   = 24 * time.Hour
	DefaultControllerResetSpacing  = time.Hour
	DefaultControllerResetWithin   = 5 * time.Minute
	defaultControllerResetPoll     = 10 * time.Second
	diagnoseWithin                 = time.Minute
)

const systemUnanswered = "the BMC answers for its manager but not for the System, as a management controller that stopped answering after a host boot does; a reset of the BMC's manager recovers it and leaves the host running"

type FirstRunAccess interface {
	Access
	PrepareFirstRun(ctx context.Context, assignment Assignment) (any, *custody.Refusal)
}

type ControllerResets struct {
	Attempts int
	Window   time.Duration
	Spacing  time.Duration
	Within   time.Duration
	Poll     time.Duration
	Now      func() time.Time
	Logger   *slog.Logger

	mu   sync.Mutex
	sent map[string][]time.Time
}

func (r *ControllerResets) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *ControllerResets) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *ControllerResets) within() time.Duration {
	return positiveOr(r.Within, DefaultControllerResetWithin)
}

func positiveOr(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (r *ControllerResets) reserve(device string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	window := positiveOr(r.Window, DefaultControllerResetWindow)
	attempts := r.Attempts
	if attempts <= 0 {
		attempts = DefaultControllerResetAttempts
	}
	var kept []time.Time
	for _, at := range r.sent[device] {
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	if r.sent == nil {
		r.sent = map[string][]time.Time{}
	}
	r.sent[device] = kept
	if len(kept) >= attempts {
		return "the site already reset it " + strconv.Itoa(len(kept)) + " times in the last " + window.String() + ", so it gives up: a person must reset the BMC out of band", false
	}
	if len(kept) > 0 {
		if next := kept[len(kept)-1].Add(positiveOr(r.Spacing, DefaultControllerResetSpacing)); now.Before(next) {
			return "the site last reset it at " + kept[len(kept)-1].UTC().Format(time.RFC3339) + " and resets it again no sooner than " + next.UTC().Format(time.RFC3339), false
		}
	}
	r.sent[device] = append(kept, now)
	return "", true
}

func (a RedfishAccess) PrepareFirstRun(ctx context.Context, assignment Assignment) (any, *custody.Refusal) {
	return a.prepare(ctx, assignment, true)
}

func (a RedfishAccess) unanswered(ctx context.Context, assignment Assignment, target redfish.Target, client *redfish.Client, first bool, systemErr error) (redfish.System, string, *custody.Refusal) {
	cause := fmt.Errorf("read the System: %w", systemErr)
	refuse := func(why string) (redfish.System, string, *custody.Refusal) {
		return redfish.System{}, "", &custody.Refusal{Reason: ReasonSystemUnanswered, Message: systemUnanswered + "; " + why, Cause: cause}
	}
	controller, err := client.Controller(ctx, target)
	if err != nil {
		cause = fmt.Errorf("%w; read the Manager: %w", cause, err)
		switch {
		case errors.Is(err, redfish.ErrManagerUnproven):
			return refuse("the site cannot show that the manager serves this server alone, so reset it out of band")
		case errors.Is(err, redfish.ErrManagerMedia):
			return refuse("the site did not reset it, because the BMC links its virtual media outside its manager and the site cannot show that none is inserted, so reset it out of band")
		case errors.Is(err, redfish.ErrUnsupported):
			return refuse("the BMC does not describe a manager reset the site can send, so reset it out of band")
		}
		return redfish.System{}, "", &custody.Refusal{Reason: ReasonBMCUnavailable, Message: "the BMC could not be read", Cause: cause}
	}
	resets := a.ControllerResets
	switch {
	case resets == nil:
		return refuse("this site does not reset a BMC by itself, so reset the BMC's manager out of band")
	case !first:
		return refuse("the site does not reset a BMC while an operation it began on the server is unfinished, so reset the BMC's manager out of band")
	case controller.ResetType() == "":
		return refuse("the BMC advertises no manager restart the site can send, so reset it out of band")
	case assignment.Deadline.Sub(resets.now()) < 2*resets.within():
		return refuse("the operation's deadline leaves too little time to reset the BMC and wait for it")
	}
	if err := client.ControllerIdle(ctx, controller); err != nil {
		cause = fmt.Errorf("%w; check the Manager is idle: %w", cause, err)
		if errors.Is(err, redfish.ErrControllerBusy) {
			return refuse("the site did not reset it, because the BMC shows virtual media inserted, an update or a task running")
		}
		return refuse("the site did not reset it, because it could not show that no virtual media, update or task is in use")
	}
	if why, ok := resets.reserve(assignment.Device); !ok {
		return refuse(why)
	}
	kind := controller.ResetType()
	sentAt := resets.now()
	resets.logger().WarnContext(ctx, "site resets a BMC manager whose System stopped answering", "device", assignment.Device,
		"operation", assignment.Operation.Name, "fence", assignment.Fence, "resetType", kind)
	err = client.ResetController(ctx, controller)
	var status redfish.Status
	switch {
	case errors.As(err, &status) && status.Code < 500, errors.Is(err, redfish.ErrUnauthorized), errors.Is(err, redfish.ErrUnsupported), errors.Is(err, redfish.ErrPinMismatch):
		resets.logger().ErrorContext(ctx, "BMC refused a manager reset", "device", assignment.Device, "error", err.Error())
		return refuse("the BMC refused a " + kind + " of its manager, so reset it out of band")
	}
	poll := positiveOr(resets.Poll, defaultControllerResetPoll)
	until := sentAt.Add(resets.within())
	for {
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return refuse("the site sent a " + kind + " of the BMC's manager and stopped before the System answered again")
		case <-timer.C:
		}
		system, err := client.Identify(ctx, target)
		switch {
		case err == nil:
			note := fmt.Sprintf("the site reset the BMC's manager with %s, because the BMC answered for its manager but not for the System; the System answered again after %s",
				kind, resets.now().Sub(sentAt).Round(time.Second))
			resets.logger().InfoContext(ctx, "BMC manager reset recovered the System", "device", assignment.Device, "resetType", kind)
			return system, note, nil
		case errors.Is(err, redfish.ErrPinMismatch):
			return redfish.System{}, "", &custody.Refusal{Reason: ReasonPublicKeyMismatch, Message: "after a reset of its manager, the BMC presented a key other than the approved one"}
		case errors.Is(err, redfish.ErrIdentity):
			return redfish.System{}, "", &custody.Refusal{Reason: custody.ReasonDeviceIdentityMismatch, Message: "after a reset of its manager, the BMC reports another system"}
		}
		if !resets.now().Before(until) {
			resets.logger().ErrorContext(ctx, "BMC manager reset did not recover the System", "device", assignment.Device, "resetType", kind)
			return refuse("the site reset the BMC's manager with " + kind + " and the System still did not answer within " + resets.within().String() + ", so reset the BMC out of band")
		}
	}
}

func (c *RedfishConnection) Note() string { return c.note }

func (c *RedfishConnection) Diagnose(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, diagnoseWithin)
	defer cancel()
	if _, err := c.BMC.Identify(ctx, c.Target); !redfish.SystemFault(err) {
		return ""
	}
	if _, err := c.BMC.Controller(ctx, c.Target); err != nil {
		return ""
	}
	return systemUnanswered
}
