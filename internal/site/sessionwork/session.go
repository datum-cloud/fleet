// Package sessionwork runs DeviceManagementSession at a site: it serves a
// customer's short-lived Redfish session through the BMC session relay until
// the session's deadline, a stop, or the customer's disconnect.
//
// The worker builds the virtual Redfish service on the connection the
// site's Access prepared, registers a route with the relay, and publishes
// the route and the gateway certificate pin as the operation's progress.
// Each command the customer sends goes through the site's journal. Before
// one is sent, the worker checks the server again through the site's Access:
// the approved key, a new TLS handshake pinned to it, and the System's
// identity. A command counts as proven only once a read of the server shows
// its effect. The session's evidence lists every command it sent and
// whether it was proven; a session with a command that was not proven ends
// Failed.
package sessionwork

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/gateway"
	"go.datum.net/fleet/internal/bmcsession/redfishview"
	"go.datum.net/fleet/internal/bmcsession/relay"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// Kind is the operation kind the worker runs.
const Kind = "DeviceManagementSession"

// Defaults.
const (
	// DefaultProveWithin bounds how long after a command the worker reads
	// the server for its effect.
	DefaultProveWithin = 90 * time.Second
	// DefaultPoll is how often it reads the server while it waits.
	DefaultPoll = 2 * time.Second
	// DefaultLastingPoll is how often it reads the server from
	// DefaultLastingAfter past the command on, while it waits for a power
	// state the server stays in, so a slower read cannot miss it. A restart
	// not yet seen off and a boot override, which the next boot consumes,
	// are read every Poll to the end.
	DefaultLastingPoll  = 10 * time.Second
	DefaultLastingAfter = 30 * time.Second
	// DefaultRetry is how long it waits before it registers the route
	// again after the relay refused or dropped it.
	DefaultRetry = 2 * time.Second
)

// Connection is the server a session reaches: the Redfish view's reads and
// commands, and what the System offers.
type Connection interface {
	redfishview.Connection
	Capabilities() redfishview.Capabilities
}

// Adapt returns the Connection for a *site.RedfishConnection, or for a
// prepared value that already is one.
func Adapt(prepared any) (Connection, bool) {
	switch connection := prepared.(type) {
	case *site.RedfishConnection:
		return redfishConnection{connection}, true
	case Connection:
		return connection, true
	}
	return nil, false
}

type redfishConnection struct{ *site.RedfishConnection }

func (c redfishConnection) Capabilities() redfishview.Capabilities {
	return redfishview.CapabilitiesOf(c.System)
}

// close drops the replaced client's idle connections to the BMC.
func (c redfishConnection) close() { c.BMC.CloseIdleConnections() }

// Session is the DeviceManagementSession worker.
type Session struct {
	// Access is the site's own Access. Before each command the worker
	// prepares the server again through it, and sends the command on the
	// connection it returns.
	Access site.Access
	// Relay registers the session's route with the relay, as this site.
	// A site without one refuses every session.
	Relay relay.Listener
	// Adapt turns what Access prepared into a Connection. Nil uses Adapt.
	Adapt func(prepared any) (Connection, bool)
	// ProveWithin, Poll and Retry default to DefaultProveWithin,
	// DefaultPoll and DefaultRetry.
	ProveWithin time.Duration
	Poll        time.Duration
	Retry       time.Duration
	// CommandTimeout bounds one command. Zero is the Redfish view's
	// default.
	CommandTimeout time.Duration
	Now            func() time.Time
}

var (
	_ site.Kind         = Session{}
	_ site.InputChecker = Session{}
	_ site.Stopper      = Session{}
)

func (s Session) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func positive(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (s Session) adapt(prepared any) (Connection, bool) {
	if s.Adapt != nil {
		return s.Adapt(prepared)
	}
	return Adapt(prepared)
}

func refuse(reason, format string, args ...any) *custody.Refusal {
	return &custody.Refusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// inputs decodes and checks the admitted spec. Custody checked the same
// values at admission.
func inputs(raw json.RawMessage) (ops.DeviceManagementSessionSpec, ed25519.PublicKey, *custody.Refusal) {
	var spec ops.DeviceManagementSessionSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return spec, nil, refuse(site.ReasonInputMismatch, "the admitted inputs are not a management session")
	}
	if !slices.Contains(ops.ManagementProfiles, spec.Profile) {
		return spec, nil, refuse(custody.ReasonSessionInputs, "the profile is not Observe, Power or Boot")
	}
	if err := custody.ValidSessionKey(spec.ClientPublicKey); err != nil {
		return spec, nil, refuse(custody.ReasonSessionInputs, "%s", err.Error())
	}
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(spec.ClientPublicKey, "ed25519:"))
	return spec, ed25519.PublicKey(key), nil
}

// CheckInputs refuses a session before any credential is read: a site with
// no relay serves none, and the inputs must be a session's.
func (s Session) CheckInputs(assignment site.Assignment) *custody.Refusal {
	if s.Relay == nil || s.Access == nil {
		return refuse(site.ReasonUnsupportedKind, "this site has no BMC session relay")
	}
	_, _, refusal := inputs(assignment.Inputs)
	return refusal
}

// Check runs after the framework checked the credential, the pin and the
// System's identity. It changes nothing.
func (s Session) Check(_ context.Context, work *site.Work) *custody.Refusal {
	if _, ok := s.adapt(work.Connection); !ok {
		return refuse(site.ReasonUnsupportedKind, "this site does not reach the server over Redfish")
	}
	return nil
}

// stepPayload is what each command journals before it is sent.
type stepPayload struct {
	Command ops.SessionCommand `json:"command"`
	SentAt  time.Time          `json:"sentAt"`
	// Before is the server read just before the command.
	Before redfish.Power `json:"before"`
}

// commandOf maps the Redfish view's action and target to a session command.
func commandOf(action, target string) (ops.SessionCommand, bool) {
	switch {
	case action == "BootOnce" && target == "Pxe":
		return ops.SessionBootOnceNetwork, true
	case action == "BootOnce" && target == "Hdd":
		return ops.SessionBootOnceHardDisk, true
	case target != "":
		return "", false
	}
	command := ops.SessionCommand(action)
	switch command {
	case ops.SessionPowerOn, ops.SessionPowerForceOff, ops.SessionPowerRestart, ops.SessionPowerCycle:
		return command, true
	}
	return "", false
}

// offered reports whether the System offers the command now.
func offered(capabilities redfishview.Capabilities, command ops.SessionCommand) bool {
	switch command {
	case ops.SessionBootOnceNetwork:
		return slices.Contains(capabilities.BootTargets, "Pxe")
	case ops.SessionBootOnceHardDisk:
		return slices.Contains(capabilities.BootTargets, "Hdd")
	}
	return slices.Contains(capabilities.ResetTypes, string(command))
}

// shown decides whether a read of the server shows the command's effect.
// seenOff is whether a read since the command showed the server off. A
// restart or power cycle is shown by the BMC's reset time moving past the
// one read before the command, or by the server being off and then on.
func shown(sent stepPayload, power redfish.Power, seenOff bool) bool {
	switch sent.Command {
	case ops.SessionPowerOn:
		return power.State == "On"
	case ops.SessionPowerForceOff:
		return power.State == "Off"
	case ops.SessionPowerRestart, ops.SessionPowerCycle:
		moved := !sent.Before.LastResetTime.IsZero() && power.LastResetTime.After(sent.Before.LastResetTime)
		return power.State == "On" && (moved || seenOff || sent.Before.State == "Off")
	case ops.SessionBootOnceNetwork:
		return power.OverrideEnabled == "Once" && power.OverrideTarget == "Pxe"
	case ops.SessionBootOnceHardDisk:
		return power.OverrideEnabled == "Once" && power.OverrideTarget == "Hdd"
	}
	return false
}

func (s Session) pollAt(sent stepPayload, began time.Time, seenOff bool) time.Duration {
	lasting := false
	switch sent.Command {
	case ops.SessionPowerOn, ops.SessionPowerForceOff:
		lasting = true
	case ops.SessionPowerRestart, ops.SessionPowerCycle:
		lasting = seenOff
	}
	if lasting && s.now().Sub(began) >= DefaultLastingAfter {
		return DefaultLastingPoll
	}
	return positive(s.Poll, DefaultPoll)
}

// prove reads the server until it shows the command's effect, the proof
// window closes or ctx ends.
func (s Session) prove(ctx context.Context, connection Connection, sent stepPayload) bool {
	began := s.now()
	closes := began.Add(positive(s.ProveWithin, DefaultProveWithin))
	seenOff := false
	for {
		if power, err := connection.Observe(ctx); err == nil {
			seenOff = seenOff || power.State == "Off"
			if shown(sent, power, seenOff) {
				return true
			}
		}
		if !s.now().Before(closes) {
			return false
		}
		timer := time.NewTimer(s.pollAt(sent, began, seenOff))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// ObserveStep decides, from one read of the server, whether a command the
// stopped session journaled and did not prove took effect.
func (s Session) ObserveStep(ctx context.Context, work *site.Work, _ string, payload json.RawMessage) (bool, error) {
	connection, ok := s.adapt(work.Connection)
	if !ok {
		return false, errors.New("the server is not reached over Redfish")
	}
	var sent stepPayload
	if err := json.Unmarshal(payload, &sent); err != nil {
		return false, err
	}
	power, err := connection.Observe(ctx)
	if err != nil {
		return false, err
	}
	return shown(sent, power, false), nil
}

// Stopped returns the stopped session's evidence from its settled steps.
func (Session) Stopped(_ *site.Work, steps []site.SettledStep) (any, error) {
	evidence := ops.SessionEvidence{}
	for _, step := range steps {
		command, err := commandEvidence(step.Payload, step.Proven)
		if err != nil {
			return nil, err
		}
		evidence.Commands = append(evidence.Commands, command)
	}
	return evidence, nil
}

func commandEvidence(payload json.RawMessage, proven bool) (ops.SessionCommandEvidence, error) {
	var sent stepPayload
	if err := json.Unmarshal(payload, &sent); err != nil || sent.Command == "" || sent.SentAt.IsZero() {
		return ops.SessionCommandEvidence{}, errors.New("a journaled session command is unreadable")
	}
	return ops.SessionCommandEvidence{Command: sent.Command, SentAt: metav1.NewTime(sent.SentAt), Proven: proven}, nil
}

// journaled returns the evidence of every command this admission journaled,
// in journal order, and whether each was proven.
func journaled(work *site.Work) (ops.SessionEvidence, bool, error) {
	journal, err := work.Store().Journal(work.Device)
	if err != nil {
		return ops.SessionEvidence{}, false, err
	}
	evidence, proven := ops.SessionEvidence{}, true
	for _, entry := range journal {
		if entry.Operation != work.Key() {
			continue
		}
		command, err := commandEvidence(entry.Payload, entry.State == site.StepDone)
		if err != nil {
			return ops.SessionEvidence{}, false, err
		}
		proven = proven && command.Proven
		evidence.Commands = append(evidence.Commands, command)
	}
	return evidence, proven, nil
}

// errUnproven means a command's effect was not shown in time.
var errUnproven = errors.New("the command's effect was not shown")

// ending refusals are the ones that end a session: the server is no longer
// the one admitted, or its key is no longer the approved one. Any other
// refusal only keeps the command from being sent.
var ending = []string{site.ReasonPublicKeyMismatch, site.ReasonPinNotApproved, site.ReasonCredentialMissing, site.ReasonNotEnrolled, custody.ReasonDeviceIdentityMismatch}

// Run serves the session until its deadline, a stop, or the customer's
// disconnect, and returns the evidence of the commands it sent.
func (s Session) Run(ctx context.Context, work *site.Work) (any, error) {
	spec, key, refusal := inputs(work.Inputs)
	if refusal != nil {
		return nil, refusal
	}
	// A session does not resume: its route was published, and the
	// customer's connector is gone with the old gateway. A run of this
	// admission that this process stopped ends here, with what it sent.
	if prior, _, err := journaled(work); err != nil {
		return nil, err
	} else if len(prior.Commands) != 0 {
		return nil, &site.FailedWith{Err: &site.Cause{Message: "the session's gateway stopped and was started again; a session does not resume"}, Evidence: prior}
	}
	connection, ok := s.adapt(work.Connection)
	if !ok {
		return nil, refuse(site.ReasonUnsupportedKind, "this site does not reach the server over Redfish")
	}
	certificate, err := gateway.NewCertificate(time.Until(work.Deadline))
	if err != nil {
		return nil, err
	}
	serving, end := context.WithCancelCause(ctx)
	defer end(nil)
	run := &run{kind: s, work: work, current: connection, serving: serving}
	defer run.close()
	view := &redfishview.Handler{
		Connection:     run,
		Profile:        redfishview.Profile(spec.Profile),
		Capabilities:   connection.Capabilities(),
		Step:           run.step,
		SessionID:      sessionID(),
		CommandTimeout: s.CommandTimeout,
		Now:            s.Now,
	}
	route := gateway.NewRouteID()
	var published bool
	ready := func() {
		if published {
			return
		}
		progress := ops.SessionEvidence{Connection: &ops.SessionConnection{Route: route, GatewayPin: certificate.Pin}}
		if err := work.Publish(ops.PhaseDispatched, progress); err != nil {
			end(&site.Cause{Message: "the session's connection could not be published", Err: err})
			return
		}
		published = true
	}
	served := run.endAfterReply(view)
	// lastServe keeps why the relay last refused or dropped the route. A later
	// error does not replace a refusal from the relay itself. The reason goes
	// to the site's log with the failure, not to the status.
	var lastServe error
	for {
		connected := false
		if err := gateway.Serve(serving, s.Relay, route, served, gateway.Config{
			Certificate: certificate, ClientKey: key, Ready: ready, Now: s.Now,
			Connected: func() { connected = true },
		}); err != nil && serving.Err() == nil {
			var refused *relay.RefusedError
			if errors.As(err, &refused) || !errors.As(lastServe, &refused) {
				lastServe = err
			}
		}
		// The customer's connector consumed the route and left: the
		// session is over. A route the relay dropped, or one a connection
		// took without completing the gateway's handshake, is registered
		// again.
		if connected || serving.Err() != nil {
			break
		}
		timer := time.NewTimer(positive(s.Retry, DefaultRetry))
		select {
		case <-serving.Done():
			timer.Stop()
		case <-timer.C:
		}
		if serving.Err() != nil {
			break
		}
	}
	// A refusal that ended the session closed the stream with its reply.
	if refusal := run.ending(); refusal != nil {
		end(refusal)
	}
	evidence, proven, err := journaled(work)
	if err != nil {
		return nil, err
	}
	cause := context.Cause(serving)
	var ended *custody.Refusal
	switch {
	case errors.As(cause, &ended):
		return nil, &site.FailedWith{Err: ended, Evidence: evidence}
	case ctx.Err() != nil && !site.DeadlinePassed(ctx):
		// Stopped, superseded or shut down: the stop settles the journal.
		return nil, context.Cause(ctx)
	case cause != nil && ctx.Err() == nil:
		return nil, &site.FailedWith{Err: cause, Evidence: evidence}
	case !published:
		return nil, &site.Cause{Message: "the relay never held the session's route, so no connector could reach it", Err: lastServe}
	case !proven:
		return nil, &site.FailedWith{Err: &site.Cause{Message: "the session sent a command whose effect was not shown"}, Evidence: evidence}
	}
	return evidence, nil
}

// sessionID names one run's Redfish view, so its step names are its own.
func sessionID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// run is one session's state: the connection commands go out on, replaced
// after each check of the server.
type run struct {
	kind    Session
	work    *site.Work
	serving context.Context

	mu      sync.Mutex
	current Connection
	// refused is the refusal that ends the session, once the reply to the
	// request that found it is written.
	refused *custody.Refusal
}

// stop ends the session with refusal after the current reply: no command
// is sent from now on, and the reply closes the stream.
func (r *run) stop(refusal *custody.Refusal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil {
		r.refused = refusal
	}
}

func (r *run) ending() *custody.Refusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.refused
}

// endAfterReply serves the Redfish view, and closes the connection after
// the reply that found a refusal ending the session, so the customer reads
// why before the stream closes.
func (r *run) endAfterReply(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if r.ending() != nil {
			w.Header().Set("Connection", "close")
			writeEnded(w)
			return
		}
		next.ServeHTTP(&closingWriter{ResponseWriter: w, run: r}, request)
	})
}

// closingWriter adds Connection: close to a reply once the session ends.
type closingWriter struct {
	http.ResponseWriter
	run     *run
	written bool
}

func (c *closingWriter) WriteHeader(status int) {
	if !c.written && c.run.ending() != nil {
		c.ResponseWriter.Header().Set("Connection", "close")
	}
	c.written = true
	c.ResponseWriter.WriteHeader(status)
}

func (c *closingWriter) Write(data []byte) (int, error) {
	if !c.written {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(data)
}

func writeEnded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": "Fleet.1.0.SessionEnded", "message": "The session ended because the server is no longer the one it was opened for.",
	}})
}

func (r *run) connection() Connection {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

func (r *run) replace(next Connection) {
	r.mu.Lock()
	previous := r.current
	r.current = next
	r.mu.Unlock()
	closeConnection(previous)
}

func (r *run) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	closeConnection(r.current)
}

func closeConnection(connection Connection) {
	if closer, ok := connection.(interface{ close() }); ok {
		closer.close()
	}
}

// Observe reads the server for the Redfish view. A read that finds another
// System on the admitted path ends the session.
func (r *run) Observe(ctx context.Context) (redfish.Power, error) {
	power, err := r.connection().Observe(ctx)
	if errors.Is(err, redfish.ErrIdentity) {
		r.stop(refuse(custody.ReasonDeviceIdentityMismatch, "the BMC began reporting another system"))
	}
	return power, err
}

func (r *run) Reset(ctx context.Context, kind string) error {
	return r.connection().Reset(ctx, kind)
}

func (r *run) SetBootOnce(ctx context.Context, target string) error {
	return r.connection().SetBootOnce(ctx, target)
}

// recheck prepares the server again through the site's Access and sends
// the next command on the new connection. A refusal that shows the server
// is no longer the admitted one, or its key no longer the approved one,
// ends the session.
func (r *run) recheck(ctx context.Context) error {
	prepared, refusal := r.kind.Access.Prepare(ctx, r.work.Assignment)
	if refusal == nil {
		next, ok := r.kind.adapt(prepared)
		if !ok {
			refusal = refuse(site.ReasonUnsupportedKind, "this site does not reach the server over Redfish")
		} else {
			r.replace(next)
			return nil
		}
	}
	if slices.Contains(ending, refusal.Reason) || refusal.Reason == site.ReasonUnsupportedKind {
		r.stop(refusal)
	}
	return refusal
}

// step runs one command: it checks the server again, journals the command,
// sends it, and reads the server until it shows the effect. A command whose
// response was lost or refused is never sent again; the read decides it.
// The Redfish view tells the customer whether it was sent.
func (r *run) step(ctx context.Context, name string, payload any, send func(context.Context) error) error {
	if err := r.serving.Err(); err != nil {
		return context.Cause(r.serving)
	}
	if refusal := r.ending(); refusal != nil {
		return refusal
	}
	view, ok := payload.(redfishview.StepPayload)
	if !ok {
		return errors.New("sessionwork: the Redfish view sent an unknown step")
	}
	command, ok := commandOf(view.Action, view.Target)
	if !ok {
		return errors.New("sessionwork: the Redfish view sent an unknown command")
	}
	if err := r.recheck(ctx); err != nil {
		return err
	}
	connection := r.connection()
	if !offered(connection.Capabilities(), command) {
		return refuse(site.ReasonStep, "the BMC no longer offers the command")
	}
	sent := stepPayload{Command: command, SentAt: r.kind.now(), Before: view.Before}
	// The proof reads stop at the session's deadline.
	bounded, cancel := context.WithDeadline(ctx, r.work.Deadline)
	defer cancel()
	return r.work.Step(bounded, site.Step{
		Name:    name,
		Payload: sent,
		Send: func(ctx context.Context) error {
			err := send(ctx)
			if errors.Is(err, redfish.ErrUnsupported) {
				return err
			}
			if r.kind.prove(ctx, connection, sent) {
				return nil
			}
			return errors.Join(errUnproven, err)
		},
		Observe: func(ctx context.Context, payload json.RawMessage) (bool, error) {
			var recorded stepPayload
			if err := json.Unmarshal(payload, &recorded); err != nil {
				return false, err
			}
			return r.kind.prove(ctx, connection, recorded), nil
		},
	})
}
