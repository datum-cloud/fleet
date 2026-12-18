// Package redfishview serves the virtual Redfish service a customer reaches
// through a BMC management session. It holds one virtual system with a
// session-local ID, and passes only an allowlisted set of reads and commands
// to the Device's BMC. Everything else is refused.
//
// The handler holds no BMC client and no journal. It reads and acts through a
// Connection, which the site's *site.RedfishConnection satisfies, and runs
// every command through a Step hook that the site worker wires to its
// journal.
package redfishview

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.datum.net/fleet/internal/redfish"
)

// Connection reads and acts on the session's one BMC system. The site's
// *site.RedfishConnection satisfies it.
type Connection interface {
	Observe(ctx context.Context) (redfish.Power, error)
	Reset(ctx context.Context, kind string) error
	SetBootOnce(ctx context.Context, target string) error
}

// Step runs one command. It records name and payload before it calls send,
// and returns send's error, or its own if it refuses to send. The site worker
// wires it to Work.Step, so the command is journaled under the operation's
// fence. A nil Step calls send directly.
type Step func(ctx context.Context, name string, payload any, send func(context.Context) error) error

// Profile is a session's access profile.
type Profile string

const (
	// ProfileObserve reads the system only.
	ProfileObserve Profile = "Observe"
	// ProfilePower adds ComputerSystem.Reset.
	ProfilePower Profile = "Power"
	// ProfileBoot adds the one-time boot override.
	ProfileBoot Profile = "Boot"
)

// Valid reports whether p is a known profile.
func (p Profile) Valid() bool {
	return p == ProfileObserve || p == ProfilePower || p == ProfileBoot
}

func (p Profile) allowsReset() bool { return p == ProfilePower || p == ProfileBoot }
func (p Profile) allowsBoot() bool  { return p == ProfileBoot }

// ResetTypes are the reset types a session may send, when the BMC offers
// them. Other types are refused, never substituted.
var ResetTypes = []string{"On", "ForceOff", "ForceRestart", "PowerCycle"}

// BootTargets are the one-time boot override targets a session may set,
// when the BMC offers them.
var BootTargets = []string{"Pxe", "Hdd"}

// Capabilities is what the BMC advertises for the system.
type Capabilities struct {
	ResetTypes  []string
	BootTargets []string
}

// CapabilitiesOf reads the capabilities of a verified Redfish System. A
// System that offers no one-time override offers no boot targets here.
func CapabilitiesOf(sys redfish.System) Capabilities {
	c := Capabilities{ResetTypes: slices.Clone(sys.ResetTypes)}
	if sys.OffersOnce() {
		c.BootTargets = slices.Clone(sys.BootTargets)
	}
	return c
}

const (
	// DefaultSystemID is the virtual system's ID when none is set.
	DefaultSystemID = "1"
	// DefaultCommandTimeout bounds one command when none is set.
	DefaultCommandTimeout = 2 * time.Minute
	// DefaultMaxCommands bounds the commands of one session when none is set.
	DefaultMaxCommands = 64
	maxBody            = 16 << 10
)

// Handler serves the virtual Redfish service.
type Handler struct {
	Connection   Connection
	Profile      Profile
	Capabilities Capabilities
	// Step runs each command. Nil sends directly.
	Step Step
	// SessionID derives the service UUID. It must not name the Device.
	SessionID string
	// SystemID is the virtual system's ID. Empty means DefaultSystemID.
	SystemID string
	// CommandTimeout bounds one command, which runs to it even when the
	// client goes away. Zero means DefaultCommandTimeout.
	CommandTimeout time.Duration
	// MaxCommands bounds the commands of the session. Zero means
	// DefaultMaxCommands.
	MaxCommands int
	Now         func() time.Time

	// commands serializes commands: one runs at a time.
	commands sync.Mutex
	mu       sync.Mutex
	tasks    []*task
}

type task struct {
	ID       string
	Action   string
	State    string
	Status   string
	Message  string
	Started  time.Time
	Finished time.Time
}

// StepPayload is the payload a command's step records before it is sent.
type StepPayload struct {
	Action string        `json:"action"`
	Target string        `json:"target,omitempty"`
	Before redfish.Power `json:"before"`
}

// Commands returns a copy of the commands the handler ran, in order.
func (h *Handler) Commands() []Command {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Command, 0, len(h.tasks))
	for _, t := range h.tasks {
		out = append(out, Command{Action: t.Action, State: t.State, Message: t.Message, Started: t.Started, Finished: t.Finished})
	}
	return out
}

// Command is the record of one command.
type Command struct {
	Action   string
	State    string
	Message  string
	Started  time.Time
	Finished time.Time
}

const (
	root        = "/redfish/v1"
	sessionSvc  = root + "/SessionService"
	sessionsCol = sessionSvc + "/Sessions"
	systemsCol  = root + "/Systems"
	taskSvc     = root + "/TaskService"
	tasksCol    = taskSvc + "/Tasks"
)

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("OData-Version", "4.0")
	path, ok := cleanTarget(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "Base.1.18.ResourceMissingAtURI", "The request target is encoded, ambiguous, or outside the session's Redfish service.")
		return
	}
	system := systemsCol + "/" + h.systemID()
	reset := system + "/Actions/ComputerSystem.Reset"
	switch path {
	case root:
		h.only(w, r, http.MethodGet, h.serviceRoot)
	case sessionSvc:
		h.only(w, r, http.MethodGet, h.sessionService)
	case sessionsCol:
		h.only(w, r, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, collection("#SessionCollection.SessionCollection", sessionsCol, "Sessions", nil))
		})
	case systemsCol:
		h.only(w, r, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, collection("#ComputerSystemCollection.ComputerSystemCollection", systemsCol, "Computer System Collection", []string{system}))
		})
	case system:
		switch r.Method {
		case http.MethodGet:
			h.system(w, r)
		case http.MethodPatch:
			h.patchSystem(w, r)
		default:
			methodNotAllowed(w, "GET, PATCH")
		}
	case reset:
		h.only(w, r, http.MethodPost, h.reset)
	case taskSvc:
		h.only(w, r, http.MethodGet, h.taskService)
	case tasksCol:
		h.only(w, r, http.MethodGet, h.taskCollection)
	default:
		if id, ok := strings.CutPrefix(path, tasksCol+"/"); ok && !strings.Contains(id, "/") {
			h.only(w, r, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) { h.task(w, id) })
			return
		}
		writeError(w, http.StatusNotFound, "Base.1.18.ResourceMissingAtURI", "The resource is outside the session's Redfish profile.")
	}
}

// cleanTarget returns the canonical path of an allowed request target. It
// refuses absolute and asterisk targets, any query, fragment or percent
// encoding, dot segments, empty segments, and characters outside a plain
// path. A read may end in one slash, which is dropped.
func cleanTarget(r *http.Request) (string, bool) {
	raw := r.RequestURI
	if raw == "" {
		raw = r.URL.RequestURI()
	}
	if !strings.HasPrefix(raw, "/") || r.URL.IsAbs() || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Fragment != "" {
		return "", false
	}
	if r.URL.RawPath != "" || raw != r.URL.Path {
		return "", false
	}
	for _, c := range raw {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '/' || c == '.' || c == '_' || c == '-') {
			return "", false
		}
	}
	path := raw
	if r.Method == http.MethodGet && path != "/" {
		path = strings.TrimSuffix(path, "/")
	}
	if path != root && !strings.HasPrefix(path, root+"/") {
		return "", false
	}
	for _, segment := range strings.Split(path[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	return path, true
}

func (h *Handler) only(w http.ResponseWriter, r *http.Request, method string, serve func(http.ResponseWriter, *http.Request)) {
	if r.Method != method {
		methodNotAllowed(w, method)
		return
	}
	serve(w, r)
}

func (h *Handler) serviceRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"@odata.type":    "#ServiceRoot.v1_15_0.ServiceRoot",
		"@odata.id":      root + "/",
		"Id":             "RootService",
		"Name":           "Fleet BMC session",
		"RedfishVersion": "1.18.0",
		"UUID":           serviceUUID(h.SessionID),
		"Systems":        odata(systemsCol),
		"SessionService": odata(sessionSvc),
		"Tasks":          odata(taskSvc),
		"Links":          map[string]any{"Sessions": odata(sessionsCol)},
	})
}

// serviceUUID derives a stable, session-local UUID that reveals nothing
// about the Device.
func serviceUUID(session string) string {
	sum := sha256.Sum256([]byte("go.datum.net/fleet/bmcsession/service-root/v1\n" + session))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (h *Handler) sessionService(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"@odata.type":    "#SessionService.v1_1_8.SessionService",
		"@odata.id":      sessionSvc,
		"Id":             "SessionService",
		"Name":           "Session Service",
		"ServiceEnabled": true,
		"Sessions":       odata(sessionsCol),
	})
}

func (h *Handler) system(w http.ResponseWriter, r *http.Request) {
	power, err := h.Connection.Observe(r.Context())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Fleet.1.0.BMCUnavailable", "The system's BMC could not be read.")
		return
	}
	path := systemsCol + "/" + h.systemID()
	boot := map[string]any{
		"BootSourceOverrideEnabled": power.OverrideEnabled,
		"BootSourceOverrideTarget":  power.OverrideTarget,
	}
	if targets := h.bootTargets(); len(targets) > 0 {
		boot["BootSourceOverrideTarget@Redfish.AllowableValues"] = targets
		boot["BootSourceOverrideEnabled@Redfish.AllowableValues"] = []string{"Once"}
	}
	body := map[string]any{
		"@odata.type": "#ComputerSystem.v1_20_0.ComputerSystem",
		"@odata.id":   path,
		"Id":          h.systemID(),
		"Name":        "Machine",
		"SystemType":  "Physical",
		"PowerState":  power.State,
		"Boot":        boot,
	}
	if !power.LastResetTime.IsZero() {
		body["LastResetTime"] = power.LastResetTime.UTC().Format(time.RFC3339)
	}
	if types := h.resetTypes(); len(types) > 0 {
		body["Actions"] = map[string]any{"#ComputerSystem.Reset": map[string]any{
			"target":                            path + "/Actions/ComputerSystem.Reset",
			"ResetType@Redfish.AllowableValues": types,
		}}
	}
	writeJSON(w, http.StatusOK, body)
}

// resetTypes are the reset types the profile allows and the BMC offers.
func (h *Handler) resetTypes() []string {
	if !h.Profile.allowsReset() {
		return nil
	}
	return intersect(ResetTypes, h.Capabilities.ResetTypes)
}

// bootTargets are the boot targets the profile allows and the BMC offers.
func (h *Handler) bootTargets() []string {
	if !h.Profile.allowsBoot() {
		return nil
	}
	return intersect(BootTargets, h.Capabilities.BootTargets)
}

func (h *Handler) patchSystem(w http.ResponseWriter, r *http.Request) {
	if !h.Profile.allowsBoot() {
		writeError(w, http.StatusForbidden, "Base.1.18.InsufficientPrivilege", "The session's profile does not allow boot changes.")
		return
	}
	fields, err := readObject(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Base.1.18.MalformedJSON", err.Error())
		return
	}
	target, ok := bootOverride(fields)
	if !ok {
		writeError(w, http.StatusBadRequest, "Base.1.18.PropertyNotWritable", "Only a one-time boot override, BootSourceOverrideEnabled Once with BootSourceOverrideTarget, is writable.")
		return
	}
	if !slices.Contains(h.bootTargets(), target) {
		writeError(w, http.StatusBadRequest, "Base.1.18.PropertyValueNotInList", "The boot target is not offered for this session.")
		return
	}
	h.command(w, r, "BootOnce", target, func(ctx context.Context) error { return h.Connection.SetBootOnce(ctx, target) })
}

func bootOverride(fields map[string]json.RawMessage) (string, bool) {
	if len(fields) != 1 || fields["Boot"] == nil {
		return "", false
	}
	boot, err := strictObject(fields["Boot"])
	if err != nil || len(boot) != 2 {
		return "", false
	}
	var enabled, target string
	if json.Unmarshal(boot["BootSourceOverrideEnabled"], &enabled) != nil || enabled != "Once" {
		return "", false
	}
	if json.Unmarshal(boot["BootSourceOverrideTarget"], &target) != nil || target == "" {
		return "", false
	}
	return target, true
}

func (h *Handler) reset(w http.ResponseWriter, r *http.Request) {
	if !h.Profile.allowsReset() {
		writeError(w, http.StatusForbidden, "Base.1.18.InsufficientPrivilege", "The session's profile does not allow power commands.")
		return
	}
	fields, err := readObject(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Base.1.18.MalformedJSON", err.Error())
		return
	}
	var kind string
	if len(fields) != 1 || fields["ResetType"] == nil || json.Unmarshal(fields["ResetType"], &kind) != nil {
		writeError(w, http.StatusBadRequest, "Base.1.18.ActionParameterMissing", "The request must set ResetType and nothing else.")
		return
	}
	if !slices.Contains(h.resetTypes(), kind) {
		writeError(w, http.StatusBadRequest, "Base.1.18.ActionParameterNotSupported", "The ResetType is not offered for this session.")
		return
	}
	h.command(w, r, kind, "", func(ctx context.Context) error { return h.Connection.Reset(ctx, kind) })
}

// command runs one command through the step hook. It reads the system
// first, so the step records the state before it. A command that fails
// after it was sent is never sent again: the handler reads the system and
// returns the uncertainty as a Redfish error.
func (h *Handler) command(w http.ResponseWriter, r *http.Request, action, target string, send func(context.Context) error) {
	h.commands.Lock()
	defer h.commands.Unlock()
	if h.commandCount() >= h.maxCommands() {
		writeError(w, http.StatusTooManyRequests, "Fleet.1.0.CommandLimit", "The session has sent its limit of commands.")
		return
	}
	// The command runs to its own time limit even if the client goes away,
	// so its outcome can be read back and recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), h.commandTimeout())
	defer cancel()
	before, err := h.Connection.Observe(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "Fleet.1.0.BMCUnavailable", "The system's BMC could not be read, so the command was not sent.")
		return
	}
	t := h.newTask(action)
	// The name carries the session, so a restarted Handler's task numbers
	// never reuse a name the site worker's journal already holds.
	name := fmt.Sprintf("bmc-session-%s-%s-%s", h.SessionID, t.ID, strings.ToLower(action))
	payload := StepPayload{Action: action, Target: target, Before: before}
	sent := false
	var sendErr error
	wrapped := func(ctx context.Context) error {
		sent = true
		sendErr = send(ctx)
		return sendErr
	}
	step := h.Step
	if step == nil {
		step = func(ctx context.Context, _ string, _ any, send func(context.Context) error) error { return send(ctx) }
	}
	err = step(ctx, name, payload, wrapped)
	switch {
	case err == nil && sent:
		h.finish(t, "Completed", "OK", "The BMC accepted the command.")
		w.Header().Set("Location", tasksCol+"/"+t.ID)
		w.WriteHeader(http.StatusNoContent)
	case !sent:
		// A step that skips send, even with a nil error, has not sent the
		// command, so the customer must not see success.
		h.finish(t, "Cancelled", "Warning", "The command was not sent.")
		writeError(w, http.StatusServiceUnavailable, "Fleet.1.0.CommandNotSent", "The session can no longer send commands to the system. The command was not sent.")
	case sendErr == nil:
		h.finish(t, "Exception", "Warning", "The BMC accepted the command, but the session could not record it.")
		w.Header().Set("Location", tasksCol+"/"+t.ID)
		writeError(w, http.StatusBadGateway, "Fleet.1.0.CommandUnrecorded", "The BMC accepted the command, but the session could not record it. Read the system before sending another command.")
	case errors.Is(sendErr, redfish.ErrUnsupported):
		h.finish(t, "Exception", "Warning", "The BMC does not offer the command. It was not sent.")
		writeError(w, http.StatusBadRequest, "Base.1.18.ActionParameterNotSupported", "The BMC does not offer the command. It was not sent.")
	default:
		// The response was lost or refused after the command may have
		// reached the BMC. Read the state; never resend.
		after, readErr := h.Connection.Observe(ctx)
		message := "The BMC did not confirm the command, and the system could not be read afterwards. Its outcome is unknown. Read the system before sending another command."
		if readErr == nil {
			message = fmt.Sprintf("The BMC did not confirm the command. Its outcome is unknown. Read back afterwards: PowerState %s, boot override %s %s. Read the system before sending another command.", orNone(after.State), orNone(after.OverrideEnabled), orNone(after.OverrideTarget))
		}
		h.finish(t, "Exception", "Critical", message)
		w.Header().Set("Location", tasksCol+"/"+t.ID)
		writeError(w, http.StatusBadGateway, "Fleet.1.0.CommandOutcomeUnknown", message)
	}
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func (h *Handler) commandCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.tasks)
}

func (h *Handler) newTask(action string) *task {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := &task{ID: strconv.Itoa(len(h.tasks) + 1), Action: action, State: "Running", Status: "OK", Started: h.now()}
	h.tasks = append(h.tasks, t)
	return t
}

func (h *Handler) finish(t *task, state, status, message string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t.State, t.Status, t.Message, t.Finished = state, status, message, h.now()
}

func (h *Handler) taskService(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"@odata.type":    "#TaskService.v1_2_0.TaskService",
		"@odata.id":      taskSvc,
		"Id":             "TaskService",
		"Name":           "Task Service",
		"ServiceEnabled": true,
		"Tasks":          odata(tasksCol),
	})
}

func (h *Handler) taskCollection(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	members := make([]string, 0, len(h.tasks))
	for _, t := range h.tasks {
		members = append(members, tasksCol+"/"+t.ID)
	}
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, collection("#TaskCollection.TaskCollection", tasksCol, "Tasks", members))
}

func (h *Handler) task(w http.ResponseWriter, id string) {
	h.mu.Lock()
	var found *task
	for _, t := range h.tasks {
		if t.ID == id {
			found = t
		}
	}
	h.mu.Unlock()
	if found == nil {
		writeError(w, http.StatusNotFound, "Base.1.18.ResourceMissingAtURI", "Task not found.")
		return
	}
	writeJSON(w, http.StatusOK, h.taskBody(found))
}

func (h *Handler) taskBody(t *task) map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	body := map[string]any{
		"@odata.type": "#Task.v1_7_4.Task",
		"@odata.id":   tasksCol + "/" + t.ID,
		"Id":          t.ID,
		"Name":        t.Action,
		"TaskState":   t.State,
		"TaskStatus":  t.Status,
		"StartTime":   t.Started.UTC().Format(time.RFC3339),
		"Messages":    []any{map[string]any{"MessageId": "Fleet.1.0.Command", "Message": t.Message, "MessageSeverity": t.Status}},
	}
	if !t.Finished.IsZero() {
		body["EndTime"] = t.Finished.UTC().Format(time.RFC3339)
	}
	return body
}

func (h *Handler) systemID() string {
	if h.SystemID != "" {
		return h.SystemID
	}
	return DefaultSystemID
}

func (h *Handler) commandTimeout() time.Duration {
	if h.CommandTimeout > 0 {
		return h.CommandTimeout
	}
	return DefaultCommandTimeout
}

func (h *Handler) maxCommands() int {
	if h.MaxCommands > 0 {
		return h.MaxCommands
	}
	return DefaultMaxCommands
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func intersect(allowed, offered []string) []string {
	var out []string
	for _, v := range allowed {
		if slices.Contains(offered, v) {
			out = append(out, v)
		}
	}
	return out
}

// readObject reads a bounded JSON object body and refuses duplicate keys.
func readObject(r *http.Request) (map[string]json.RawMessage, error) {
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, errors.New("the request body could not be read")
	}
	if len(raw) > maxBody {
		return nil, errors.New("the request body is too large")
	}
	return strictObject(raw)
}

// strictObject decodes one JSON object, refusing duplicate keys and
// trailing data, so a body cannot be read two ways.
func strictObject(raw []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	tok, err := d.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("the request body must be a JSON object")
	}
	out := map[string]json.RawMessage{}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return nil, errors.New("the request body must be a JSON object")
		}
		key, _ := tok.(string)
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("the request body repeats %q", key)
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, errors.New("the request body must be a JSON object")
		}
		out[key] = v
	}
	if _, err := d.Token(); err != nil {
		return nil, errors.New("the request body must be a JSON object")
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("the request body has data after the object")
	}
	return out, nil
}

func odata(path string) map[string]string { return map[string]string{"@odata.id": path} }

func collection(kind, path, name string, members []string) map[string]any {
	list := make([]any, 0, len(members))
	for _, m := range members {
		list = append(list, odata(m))
	}
	return map[string]any{"@odata.type": kind, "@odata.id": path, "Name": name, "Members": list, "Members@odata.count": len(list)}
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, http.StatusMethodNotAllowed, "Base.1.18.OperationNotAllowed", "The method is not allowed on this resource in the session's profile.")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, id, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"code":    id,
		"message": message,
		"@Message.ExtendedInfo": []any{map[string]any{
			"MessageId": id,
			"Message":   message,
			"Severity":  "Critical",
		}},
	}})
}
