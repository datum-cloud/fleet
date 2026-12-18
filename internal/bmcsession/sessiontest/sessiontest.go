// Package sessiontest simulates BMC management sessions for tests: the
// session API, an in-memory relay, and a site that serves each session's
// Redfish view through a real gateway to a fake BMC. It records each
// command and whether a read of the BMC showed its effect, as a site does.
package sessiontest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/gateway"
	"go.datum.net/fleet/internal/bmcsession/proof"
	"go.datum.net/fleet/internal/bmcsession/redfishview"
	"go.datum.net/fleet/internal/bmcsession/relay"
	"go.datum.net/fleet/internal/redfish"
)

// ErrEnded is what WaitReady returns for a refused session.
var ErrEnded = errors.New("the session ended before it was ready")

// BMC is a fake server's BMC.
type BMC struct {
	mu    sync.Mutex
	power redfish.Power
	// NoResetTime: the BMC reports no LastResetTime, so a restart of a
	// server that stays on cannot be shown.
	noResetTime bool
	resets      []string
	boots       []string
}

// NewBMC returns a BMC whose server is on with no boot override.
func NewBMC() *BMC {
	return &BMC{power: redfish.Power{State: "On", OverrideEnabled: "Disabled", OverrideTarget: "None", LastResetTime: time.Unix(1_800_000_000, 0)}}
}

// WithoutResetTime makes the BMC report no LastResetTime.
func (b *BMC) WithoutResetTime() *BMC {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.noResetTime = true
	b.power.LastResetTime = time.Time{}
	return b
}

// SetPower sets the server's power state.
func (b *BMC) SetPower(state string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.power.State = state
}

func (b *BMC) Observe(context.Context) (redfish.Power, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.power, nil
}

func (b *BMC) Reset(_ context.Context, kind string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resets = append(b.resets, kind)
	switch kind {
	case "On":
		b.power.State = "On"
	case "ForceOff":
		b.power.State = "Off"
	case "ForceRestart", "PowerCycle":
		b.power.State = "On"
		if !b.noResetTime {
			b.power.LastResetTime = b.power.LastResetTime.Add(time.Minute)
		}
	}
	return nil
}

func (b *BMC) SetBootOnce(_ context.Context, target string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.boots = append(b.boots, target)
	b.power.OverrideEnabled, b.power.OverrideTarget = "Once", target
	return nil
}

// Resets returns the reset types sent, in order.
func (b *BMC) Resets() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.resets)
}

// Boots returns the boot targets set, in order.
func (b *BMC) Boots() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.boots)
}

// World is the session API, the relay and the site.
type World struct {
	BMC *BMC
	// Profiles are the profiles the Machine's offering allows.
	Profiles []string

	relay *pipeRelay

	mu       sync.Mutex
	sessions map[string]*session
	count    int
}

type session struct {
	ready   chan connector.Session
	failed  chan error
	stop    context.CancelFunc
	served  chan struct{}
	result  *fleetv1.SessionResult
	ended   chan struct{}
	steps   []fleetv1.SessionStep
	stepsMu sync.Mutex
}

// NewWorld returns a world whose offering allows every profile.
func NewWorld(bmc *BMC) *World {
	return &World{BMC: bmc, Profiles: []string{"Observe", "Power", "Boot"}, relay: &pipeRelay{routes: map[string]chan net.Conn{}}, sessions: map[string]*session{}}
}

// Dialer is the relay a connector dials.
func (w *World) Dialer() relay.Dialer { return w.relay }

// Create plays the session API and the site.
func (w *World) Create(_ context.Context, req connector.Request) (string, error) {
	w.mu.Lock()
	w.count++
	name := fmt.Sprintf("%s-bmc-%d", req.Machine, w.count)
	s := &session{ready: make(chan connector.Session, 1), failed: make(chan error, 1), served: make(chan struct{}), ended: make(chan struct{})}
	w.sessions[name] = s
	w.mu.Unlock()
	if !slices.Contains(w.Profiles, req.Profile) {
		now := metav1.Now()
		s.end(&fleetv1.SessionResult{Outcome: fleetv1.SessionCancelled, Reason: "ProfileNotOffered", Message: "The Machine's offering does not allow the session's profile.", EndedAt: &now})
		s.failed <- fmt.Errorf("%w: Cancelled, ProfileNotOffered", ErrEnded)
		close(s.served)
		return name, nil
	}
	key, err := proof.ParsePublicKey(req.PublicKey)
	if err != nil {
		return "", err
	}
	cert, err := gateway.NewCertificate(req.TTL)
	if err != nil {
		return "", err
	}
	route := gateway.NewRouteID()
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	handler := &redfishview.Handler{
		Connection:   w.BMC,
		Profile:      redfishview.Profile(req.Profile),
		Capabilities: redfishview.Capabilities{ResetTypes: slices.Clone(redfishview.ResetTypes), BootTargets: slices.Clone(redfishview.BootTargets)},
		SessionID:    name,
		Step:         s.step(w.BMC),
	}
	go func() {
		defer close(s.served)
		err := gateway.Serve(ctx, w.relay, route, handler, gateway.Config{
			Certificate: cert,
			ClientKey:   key,
			Ready: func() {
				s.ready <- connector.Session{Name: name, RelayURLs: []string{"tls://relay.test"}, RouteID: route, GatewayPin: cert.Pin, ExpiresAt: time.Now().Add(req.TTL)}
			},
		})
		s.failed <- err
	}()
	return name, nil
}

// step records each command, then reads the BMC for its effect, as the
// site's session worker does.
func (s *session) step(bmc *BMC) redfishview.Step {
	return func(ctx context.Context, _ string, payload any, send func(context.Context) error) error {
		view := payload.(redfishview.StepPayload)
		command := ops.SessionCommand(view.Action)
		if view.Action == "BootOnce" {
			command = ops.SessionCommand("BootOnce" + view.Target)
		}
		sentAt := metav1.Now()
		if err := send(ctx); err != nil {
			s.record(fleetv1.SessionStep{Action: command, SentAt: sentAt})
			return err
		}
		after, err := bmc.Observe(ctx)
		proven := err == nil && shown(command, view.Before, after)
		s.record(fleetv1.SessionStep{Action: command, SentAt: sentAt, Proven: proven})
		if !proven {
			return errors.New("the command's effect was not shown")
		}
		return nil
	}
}

func shown(command ops.SessionCommand, before, after redfish.Power) bool {
	switch command {
	case ops.SessionPowerOn:
		return after.State == "On"
	case ops.SessionPowerForceOff:
		return after.State == "Off"
	case ops.SessionPowerRestart, ops.SessionPowerCycle:
		moved := !before.LastResetTime.IsZero() && after.LastResetTime.After(before.LastResetTime)
		return after.State == "On" && (moved || before.State == "Off")
	case ops.SessionBootOnceNetwork:
		return after.OverrideEnabled == "Once" && after.OverrideTarget == "Pxe"
	case ops.SessionBootOnceHardDisk:
		return after.OverrideEnabled == "Once" && after.OverrideTarget == "Hdd"
	}
	return false
}

func (s *session) record(step fleetv1.SessionStep) {
	s.stepsMu.Lock()
	defer s.stepsMu.Unlock()
	s.steps = append(s.steps, step)
}

func (s *session) end(result *fleetv1.SessionResult) {
	s.result = result
	close(s.ended)
}

func (w *World) session(name string) *session {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sessions[name]
}

// WaitReady waits for the gateway to hold the session's route.
func (w *World) WaitReady(ctx context.Context, _, name string) (connector.Session, error) {
	s := w.session(name)
	select {
	case ready := <-s.ready:
		return ready, nil
	case err := <-s.failed:
		return connector.Session{}, err
	case <-ctx.Done():
		return connector.Session{}, ctx.Err()
	}
}

// Delete ends the session and records its result.
func (w *World) Delete(_ context.Context, _, name string) error {
	s := w.session(name)
	if s == nil {
		return nil
	}
	select {
	case <-s.ended:
		return nil
	default:
	}
	s.stop()
	go func() {
		<-s.served
		s.stepsMu.Lock()
		steps := slices.Clone(s.steps)
		s.stepsMu.Unlock()
		now := metav1.Now()
		result := &fleetv1.SessionResult{Outcome: fleetv1.SessionSucceeded, Reason: "Completed", Message: "The session ended.", EndedAt: &now, Steps: steps}
		for _, step := range steps {
			if !step.Proven {
				result.Outcome, result.Reason = fleetv1.SessionFailed, "Unproven"
			}
		}
		s.end(result)
	}()
	return nil
}

// Follow waits for the session's result.
func (w *World) Follow(_ context.Context, _, name string) (func(context.Context) (*fleetv1.SessionResult, error), error) {
	s := w.session(name)
	if s == nil {
		return nil, errors.New("no such session")
	}
	return func(ctx context.Context) (*fleetv1.SessionResult, error) {
		select {
		case <-s.ended:
			return s.result, nil
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}, nil
}

// pipeRelay is an in-memory relay: a gateway listens on a route, and a
// connector's dial hands it one end of a pipe.
type pipeRelay struct {
	mu     sync.Mutex
	routes map[string]chan net.Conn
}

func (p *pipeRelay) Listen(_ context.Context, routeID string) (relay.Route, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	accepted := make(chan net.Conn, 1)
	p.routes[routeID] = accepted
	return pipeRoute(accepted), nil
}

func (p *pipeRelay) Dial(ctx context.Context, routeID string) (net.Conn, error) {
	p.mu.Lock()
	accepted, ok := p.routes[routeID]
	delete(p.routes, routeID)
	p.mu.Unlock()
	if !ok {
		return nil, &relay.RefusedError{Code: relay.CodeRouteUnavailable}
	}
	connector, gatewaySide := net.Pipe()
	select {
	case accepted <- gatewaySide:
		return connector, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeRoute chan net.Conn

func (r pipeRoute) Accept(ctx context.Context) (net.Conn, error) {
	select {
	case conn := <-r:
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r pipeRoute) Close() error { return nil }
