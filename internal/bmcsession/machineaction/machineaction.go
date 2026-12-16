// Package machineaction runs one power or boot command on a Machine through
// a BMC management session, for customers who have no Redfish client.
//
// It opens the session with the connector, sends the command to the
// session's local Redfish endpoint, which is the same virtual system any
// Redfish client reaches, then ends the session and waits for the result
// the session records. A command is reported proven only when that result
// lists it as proven. Nothing here reaches the BMC any other way.
package machineaction

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/relay"
)

// Sessions is the session API, with the result a session records when it
// ends.
type Sessions interface {
	connector.Sessions
	// Follow reads the session and starts watching it. The function it
	// returns waits until the session's result is recorded. It is called
	// before the session is deleted.
	Follow(ctx context.Context, namespace, name string) (func(context.Context) (*fleetv1.SessionResult, error), error)
}

// Command results.
const (
	// Proven: the session recorded the command, and a read of the server
	// showed its effect.
	Proven = "Proven"
	// Unproven: the session recorded the command as sent, but no read of
	// the server showed its effect.
	Unproven = "Unproven"
	// Unknown: the command may have been sent, and the session's record
	// does not say what happened.
	Unknown = "Unknown"
	// Refused: the command was not sent.
	Refused = "Refused"
)

// Boot targets.
const (
	BootNetwork  = "Pxe"
	BootHardDisk = "Hdd"
)

// Plan is what one session does. With no Boot, Reset or Restart it only
// reads the server.
type Plan struct {
	// Profile is the session's profile: Observe, Power or Boot.
	Profile string
	// Boot sets a one-time boot override, Pxe or Hdd, first.
	Boot string
	// Reset sends a ComputerSystem.Reset of this type.
	Reset string
	// Restart, after Boot, restarts the server so it boots from the
	// override: ForceRestart, or On when the server is off. It is not sent
	// unless the override was set.
	Restart bool
}

// Options configure Run.
type Options struct {
	Sessions  Sessions
	Namespace string
	Machine   string
	TTL       time.Duration
	// Listen is the loopback address of the local endpoint. Empty means
	// 127.0.0.1:0.
	Listen     string
	RelayRoots *x509.CertPool
	// Dialer, when set, replaces the relay.
	Dialer relay.Dialer
	// ResultTimeout bounds the wait for the session's result once it ends.
	// Zero means DefaultResultTimeout.
	ResultTimeout time.Duration
}

// DefaultResultTimeout is how long Run waits for a session's result.
const DefaultResultTimeout = 3 * time.Minute

// commandTimeout bounds one local request. The site reads the server for
// up to 90 seconds to prove a command, within the connector's three minute
// limit on a forwarded request.
const commandTimeout = 4 * time.Minute

// Report is what happened.
type Report struct {
	Machine   string `json:"machine"`
	Namespace string `json:"namespace"`
	Profile   string `json:"profile"`
	Session   string `json:"session,omitempty"`
	// System is the server as the session read it before any command.
	System   *System   `json:"system,omitempty"`
	Commands []Command `json:"commands,omitempty"`
	// Outcome, Reason and Message are the session's recorded result:
	// Succeeded, Failed or Cancelled. Empty when it was not read.
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// System is the session's virtual system.
type System struct {
	PowerState          string   `json:"powerState"`
	LastResetTime       string   `json:"lastResetTime,omitempty"`
	BootOverrideEnabled string   `json:"bootOverrideEnabled,omitempty"`
	BootOverrideTarget  string   `json:"bootOverrideTarget,omitempty"`
	ResetTypes          []string `json:"resetTypes,omitempty"`
	BootTargets         []string `json:"bootTargets,omitempty"`
}

// Command is one command and its result.
type Command struct {
	// Command is On, ForceOff, ForceRestart, PowerCycle, BootOncePxe or
	// BootOnceHdd.
	Command string `json:"command"`
	// Result is Proven, Unproven, Unknown or Refused.
	Result string `json:"result"`
	// Reason says why, unless the command was proven.
	Reason string     `json:"reason,omitempty"`
	SentAt *time.Time `json:"sentAt,omitempty"`
}

// Run opens a session, carries out the plan, ends the session and reports
// each command from the session's recorded result. It returns an error when
// it could not open the session or read the server, or when deleting the
// session failed; the report then says as much as is known.
func Run(ctx context.Context, opts Options, plan Plan) (Report, error) {
	report := Report{Machine: opts.Machine, Namespace: opts.Namespace, Profile: plan.Profile}
	if plan.Restart && plan.Boot == "" {
		return report, errors.New("machineaction: Restart needs Boot")
	}
	// The result is read after the command's own context may have ended,
	// as when Ctrl-C ends the session.
	followCtx, stopFollowing := context.WithCancel(context.WithoutCancel(ctx))
	defer stopFollowing()
	sessions := &following{Sessions: opts.Sessions, ctx: followCtx}

	runCtx, end := context.WithCancel(ctx)
	defer end()
	ready := make(chan connector.Local, 1)
	done := make(chan error, 1)
	go func() {
		done <- connector.Run(runCtx, connector.Options{
			Sessions:   sessions,
			Request:    connector.Request{Namespace: opts.Namespace, Machine: opts.Machine, Profile: plan.Profile, TTL: opts.TTL},
			Listen:     opts.Listen,
			RelayRoots: opts.RelayRoots,
			Dialer:     opts.Dialer,
			Ready:      func(local connector.Local) { ready <- local },
		})
	}()
	var local connector.Local
	select {
	case local = <-ready:
	case err := <-done:
		// The session ended before it was ready, so nothing was sent.
		result, resultErr := sessions.result(opts.ResultTimeout)
		if result == nil {
			return report, errors.Join(err, resultErr)
		}
		report.record(result)
		why := fmt.Sprintf("the session ended before it was ready: %s, %s", result.Outcome, result.Reason)
		for _, command := range plan.commands() {
			report.Commands = append(report.Commands, Command{Command: command, Result: Refused, Reason: why})
		}
		return report, nil
	}
	report.Session = local.Session
	client, err := newLocalClient(local)
	if err != nil {
		end()
		return report, errors.Join(err, <-done)
	}
	attempts, readErr := client.carryOut(ctx, plan, &report)
	end()
	runErr := <-done
	if readErr != nil {
		return report, errors.Join(readErr, runErr)
	}
	if len(attempts) == 0 {
		return report, runErr
	}
	result, resultErr := sessions.result(opts.ResultTimeout)
	report.record(result)
	report.reconcile(attempts, result, resultErr)
	return report, runErr
}

// commands is the session commands the plan may send, in order.
func (p Plan) commands() []string {
	var out []string
	if p.Boot != "" {
		out = append(out, bootCommand(p.Boot))
	}
	if p.Reset != "" {
		out = append(out, p.Reset)
	}
	if p.Restart {
		out = append(out, string(ops.SessionPowerRestart))
	}
	return out
}

func bootCommand(target string) string {
	return string(ops.SessionCommand("BootOnce" + target))
}

func (r *Report) record(result *fleetv1.SessionResult) {
	if result == nil {
		return
	}
	r.Outcome, r.Reason, r.Message = result.Outcome, result.Reason, result.Message
}

// following starts following a session's result just before the connector
// deletes it.
type following struct {
	Sessions
	ctx context.Context

	mu   sync.Mutex
	wait func(context.Context) (*fleetv1.SessionResult, error)
	err  error
}

func (f *following) Delete(ctx context.Context, namespace, name string) error {
	wait, err := f.Sessions.Follow(f.ctx, namespace, name)
	f.mu.Lock()
	f.wait, f.err = wait, err
	f.mu.Unlock()
	return f.Sessions.Delete(ctx, namespace, name)
}

// result waits for the session's recorded result.
func (f *following) result(timeout time.Duration) (*fleetv1.SessionResult, error) {
	f.mu.Lock()
	wait, err := f.wait, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("the session's result could not be followed: %w", err)
	}
	if wait == nil {
		return nil, errors.New("the session was not deleted")
	}
	if timeout <= 0 {
		timeout = DefaultResultTimeout
	}
	ctx, cancel := context.WithTimeoutCause(f.ctx, timeout, fmt.Errorf("the session recorded no result within %s", timeout))
	defer cancel()
	return wait(ctx)
}

// attempt is one command sent to the local endpoint.
type attempt struct {
	command string
	// maybeSent: the endpoint did not say the command was not sent.
	maybeSent bool
	// reason is the endpoint's message, when it gave one.
	reason string
	// noResetTime: the server reported no LastResetTime before the command.
	noResetTime bool
}

// reconcile reports each attempt from the session's recorded steps.
func (r *Report) reconcile(attempts []attempt, result *fleetv1.SessionResult, resultErr error) {
	var steps []fleetv1.SessionStep
	if result != nil {
		steps = result.Steps
	}
	used := make([]bool, len(steps))
	for _, a := range attempts {
		command := Command{Command: a.command}
		switch {
		case !a.maybeSent:
			command.Result, command.Reason = Refused, a.reason
		case result == nil:
			command.Result = Unknown
			command.Reason = joinReasons(a.reason, fmt.Sprintf("the session's result could not be read: %v", resultErr))
		default:
			index := -1
			for i, step := range steps {
				if !used[i] && string(step.Action) == a.command {
					index = i
					break
				}
			}
			if index < 0 {
				command.Result = Unknown
				command.Reason = joinReasons(a.reason, "the session's result does not list the command")
				break
			}
			used[index] = true
			sentAt := steps[index].SentAt.UTC()
			command.SentAt = &sentAt
			if steps[index].Proven {
				command.Result = Proven
				break
			}
			command.Result = Unproven
			why := "no read of the server showed the command's effect"
			if a.noResetTime && (a.command == string(ops.SessionPowerRestart) || a.command == string(ops.SessionPowerCycle)) {
				why = "the BMC reports no LastResetTime, so no read of the server could show the restart"
			}
			// The record decides: the endpoint's message, written before
			// the session settled the command, would only confuse it.
			command.Reason = why
		}
		r.Commands = append(r.Commands, command)
	}
}

func joinReasons(reasons ...string) string {
	var out []string
	for _, reason := range reasons {
		if reason != "" {
			out = append(out, reason)
		}
	}
	return strings.Join(out, "; ")
}

// localClient talks to the session's local Redfish endpoint.
type localClient struct {
	base, username, password string
	http                     *http.Client
}

const systemPath = "/redfish/v1/Systems/1"

func newLocalClient(local connector.Local) (*localClient, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(local.CA) {
		return nil, errors.New("the local endpoint's certificate is not PEM")
	}
	return &localClient{
		base:     strings.TrimSuffix(local.Endpoint, "/redfish/v1/"),
		username: local.Username,
		password: local.Password,
		http: &http.Client{
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
			Timeout:   commandTimeout,
		},
	}, nil
}

// carryOut reads the system, then sends the plan's commands.
func (c *localClient) carryOut(ctx context.Context, plan Plan, report *Report) ([]attempt, error) {
	system, err := c.system(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the server: %w", err)
	}
	report.System = system
	noResetTime := system.LastResetTime == ""
	var attempts []attempt
	if plan.Boot != "" {
		body := map[string]any{"Boot": map[string]string{"BootSourceOverrideEnabled": "Once", "BootSourceOverrideTarget": plan.Boot}}
		boot := c.send(ctx, http.MethodPatch, systemPath, bootCommand(plan.Boot), body)
		attempts = append(attempts, boot)
		if plan.Restart {
			kind := string(ops.SessionPowerRestart)
			if system.PowerState == "Off" {
				kind = string(ops.SessionPowerOn)
			}
			if boot.ok() {
				restart := c.send(ctx, http.MethodPost, systemPath+"/Actions/ComputerSystem.Reset", kind, map[string]string{"ResetType": kind})
				restart.noResetTime = noResetTime
				attempts = append(attempts, restart)
			} else {
				attempts = append(attempts, attempt{command: kind, reason: "the boot override was not shown set, so the server was not restarted"})
			}
		}
	}
	if plan.Reset != "" {
		reset := c.send(ctx, http.MethodPost, systemPath+"/Actions/ComputerSystem.Reset", plan.Reset, map[string]string{"ResetType": plan.Reset})
		reset.noResetTime = noResetTime
		attempts = append(attempts, reset)
	}
	return attempts, nil
}

// ok reports a command the endpoint accepted, which the site answers only
// once it has shown the command's effect.
func (a attempt) ok() bool { return a.maybeSent && a.reason == "" }

func (c *localClient) system(ctx context.Context) (*System, error) {
	request, err := c.request(ctx, http.MethodGet, systemPath, nil)
	if err != nil {
		return nil, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", redfishMessage(response.StatusCode, data))
	}
	var body struct {
		PowerState    string
		LastResetTime string
		Boot          struct {
			BootSourceOverrideEnabled string
			BootSourceOverrideTarget  string
			Targets                   []string `json:"BootSourceOverrideTarget@Redfish.AllowableValues"`
		}
		Actions struct {
			Reset struct {
				Types []string `json:"ResetType@Redfish.AllowableValues"`
			} `json:"#ComputerSystem.Reset"`
		}
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, fmt.Errorf("the system is not Redfish JSON: %w", err)
	}
	return &System{
		PowerState:          body.PowerState,
		LastResetTime:       body.LastResetTime,
		BootOverrideEnabled: body.Boot.BootSourceOverrideEnabled,
		BootOverrideTarget:  body.Boot.BootSourceOverrideTarget,
		ResetTypes:          body.Actions.Reset.Types,
		BootTargets:         body.Boot.Targets,
	}, nil
}

// send sends one command and reads what the endpoint says about it.
func (c *localClient) send(ctx context.Context, method, path, command string, body any) attempt {
	a := attempt{command: command}
	if ctx.Err() != nil {
		a.reason = "cancelled before it was sent"
		return a
	}
	request, err := c.request(ctx, method, path, body)
	if err != nil {
		a.reason = err.Error()
		return a
	}
	response, err := c.http.Do(request)
	if err != nil {
		// The request may have reached the server.
		a.maybeSent, a.reason = true, fmt.Sprintf("the local endpoint did not answer: %v", err)
		return a
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	switch {
	case response.StatusCode == http.StatusNoContent || response.StatusCode == http.StatusOK:
		a.maybeSent = true
	case response.StatusCode == http.StatusBadGateway:
		// Fleet.1.0.CommandUnrecorded or Fleet.1.0.CommandOutcomeUnknown:
		// the command was sent, and its effect was not shown.
		a.maybeSent, a.reason = true, redfishMessage(response.StatusCode, data)
	default:
		// Refused by the profile or the BMC's offer, over the command
		// limit, or not sent at all.
		a.reason = redfishMessage(response.StatusCode, data)
	}
	return a
}

func (c *localClient) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	request.SetBasicAuth(c.username, c.password)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

// redfishMessage is a Redfish error's message, or the HTTP status.
func redfishMessage(status int, data []byte) string {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) == nil && body.Error.Message != "" {
		return body.Error.Message
	}
	return fmt.Sprintf("the local endpoint answered %d %s", status, http.StatusText(status))
}
