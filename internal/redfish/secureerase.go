package redfish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
)

// Erasing a drive through the BMC. A RAID controller with no volume shows
// the host nothing, so the host cannot erase the drives it lists; the BMC
// can, with the Redfish Drive.SecureErase action. Fleet sends it only to a
// drive whose path the allowlist below names, and follows the BMC's task to
// its end.

var (
	// ErrEraseRefused means Fleet sent nothing: the drive is not one it may
	// erase through the BMC, or the controller holds a volume.
	ErrEraseRefused = errors.New("redfish: the drive is not one Fleet erases through the BMC")
	// ErrEraseUnknown means the erase may have been sent and Fleet cannot
	// tell what the BMC did with it: the POST failed or timed out, or the
	// BMC answered without naming a task.
	ErrEraseUnknown = errors.New("redfish: the BMC's erase task is not known")
	// ErrTaskFailed means the BMC's task ended without completing, or
	// completed with a Critical status.
	ErrTaskFailed = errors.New("redfish: the BMC's erase task did not complete")
	// ErrTaskUnreadable means the BMC answered for the task with no TaskState
	// Fleet can read, or its monitor is gone or not offered, so its outcome
	// is not known.
	ErrTaskUnreadable = errors.New("redfish: the BMC's erase task reports no readable state")
)

// secureErasable is the allowlist of drives Fleet sends Drive.SecureErase:
// drives under a Supermicro HA-RAID storage enclosure. Discovery's structural
// signal says which drives a RAID controller hides; this says which of them
// the BMC is known to erase. A drive on an NVMe backplane is never sent one:
// on at least one AST2600 firmware that task stays Starting until the BMC
// restarts, and the host erases those drives itself. Nor is any path that
// names NVMeSSD, wherever it sits.
var secureErasable = regexp.MustCompile(`^/redfish/v1/Chassis/HA-RAID\.[A-Za-z0-9._-]+/Drives/[A-Za-z0-9._-]+$`)

// SecureErasable reports whether Fleet may send Drive.SecureErase to the
// drive at path, a path under the service root.
func SecureErasable(path string) bool {
	p, err := cleanPath(path)
	return err == nil && p == path && secureErasable.MatchString(p) && !strings.Contains(p, "/Chassis/NVMe") && !strings.Contains(p, "NVMeSSD")
}

// listsSecureErasable reports whether any of a Storage's drives is one Fleet
// may send Drive.SecureErase. Only such a Storage's controllers must be
// readable.
func listsSecureErasable(drives []link) bool {
	return slices.ContainsFunc(drives, func(d link) bool {
		p, err := cleanPath(d.ID)
		return err == nil && SecureErasable(p)
	})
}

const tasksPrefix = "/redfish/v1/TaskService/Tasks/"

// RAIDDrive is one drive a RAID controller lists, as the BMC reports it now.
type RAIDDrive struct {
	Path          string
	SerialNumber  string
	CapacityBytes int64
}

// RAIDStorage is one Storage of a System whose controller builds RAID
// volumes: its path, the members of its Volumes collection, and the drives it
// lists.
type RAIDStorage struct {
	Path    string
	Volumes []string
	Drives  []RAIDDrive
}

// RAIDStorage reads every Storage of the System whose controller builds RAID
// volumes, with its volumes and drives. It issues GETs only. A read that
// fails, or a collection past the bounds discovery reads, fails the whole
// read rather than dropping a Storage or a drive. A Storage whose
// controllers cannot be read, and that lists no drive SecureErasable accepts,
// is kept as if they built volumes: it cannot stop an unrelated drive's erase,
// and the caller still sees a drive it lists twice, or a volume that holds it.
func (c *Client) RAIDStorage(ctx context.Context, sys System) ([]RAIDStorage, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	var system struct{ Storage link }
	if err := readDoc(api, sys.Path, &system, KindSystem); err != nil {
		return nil, err
	}
	if system.Storage.ID == "" {
		return nil, nil
	}
	if p, err := cleanPath(system.Storage.ID); err != nil || !strings.HasPrefix(p, sys.Path+"/") {
		return nil, errors.New("redfish: Storage outside its System")
	}
	storages, err := exactMembers(api, system.Storage.ID, maxInventoryStorage)
	if err != nil {
		return nil, err
	}
	var out []RAIDStorage
	for _, storage := range storages {
		var doc struct {
			Drives             []link
			Volumes            link
			StorageControllers json.RawMessage
			Controllers        json.RawMessage
			Actions            json.RawMessage
		}
		if err := readDoc(api, storage, &doc, "Storage"); err != nil {
			return nil, err
		}
		raid, err := raidController(api, storage, doc.StorageControllers, doc.Controllers)
		if err != nil {
			if listsSecureErasable(doc.Drives) {
				return nil, err
			}
			raid = true
		}
		if !raid && !createsVolumes(storage, doc.Volumes, doc.Actions) {
			continue
		}
		found := RAIDStorage{Path: storage}
		if doc.Volumes.ID != "" {
			if p, err := cleanPath(doc.Volumes.ID); err != nil || !strings.HasPrefix(p, storage+"/") {
				return nil, errors.New("redfish: Volumes outside its Storage")
			}
			if found.Volumes, err = exactMembers(api, doc.Volumes.ID, MaxInventoryDrives); err != nil {
				return nil, err
			}
		}
		if len(doc.Drives) > MaxInventoryDrives {
			return nil, errors.New("redfish: a Storage lists more drives than Fleet reads")
		}
		for _, d := range doc.Drives {
			p, err := cleanPath(d.ID)
			if err != nil {
				return nil, errors.New("redfish: a Storage lists an invalid Drive")
			}
			drive, err := readDrive(api, p, p)
			if err != nil {
				return nil, err
			}
			found.Drives = append(found.Drives, RAIDDrive{Path: p, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes})
		}
		out = append(out, found)
	}
	return out, nil
}

// EraseTask is what the BMC answered a Drive.SecureErase with: a task under
// the TaskService, or a task monitor, which answers 202 while the task runs.
type EraseTask struct {
	URI     string `json:"uri"`
	Monitor bool   `json:"monitor,omitempty"`
}

// SecureEraseDrive posts one Drive.SecureErase, with an empty body, to the
// drive at path, and returns the task the BMC named: the task in the response
// body or, on a 202, the one in its Location header. It refuses, sending
// nothing, a drive the allowlist does not name. Any failure once the POST may
// have reached the BMC, and an answer that names no task, wrap
// ErrEraseUnknown: the erase may run, and nothing shows how it ends.
func (c *Client) SecureEraseDrive(ctx context.Context, path string) (EraseTask, error) {
	if !SecureErasable(path) {
		return EraseTask{}, fmt.Errorf("%w: %s is not under a HA-RAID storage enclosure", ErrEraseRefused, path)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return EraseTask{}, err
	}
	resp, err := api.PostWithHeaders(path+"/Actions/Drive.SecureErase", map[string]any{}, nil)
	if err != nil {
		schemas.DeferredCleanupHTTPResponse(resp)
		return EraseTask{}, fmt.Errorf("%w: the POST failed: %w", ErrEraseUnknown, classify(err))
	}
	defer schemas.DeferredCleanupHTTPResponse(resp)
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if task, ok := bodyTask(body); ok {
		return task, nil
	}
	if resp.StatusCode == http.StatusAccepted {
		if location := resp.Header.Get("Location"); location != "" {
			if task, ok := taskAt(location, c.config.Endpoint); ok {
				return task, nil
			}
		}
	}
	return EraseTask{}, fmt.Errorf("%w: the BMC answered HTTP %d and named no task", ErrEraseUnknown, resp.StatusCode)
}

// bodyTask is the task a response body names: a Task resource, or a body
// whose @odata.id is under the TaskService.
func bodyTask(body []byte) (EraseTask, bool) {
	var doc struct {
		ID string `json:"@odata.id"`
	}
	if json.Unmarshal(body, &doc) != nil || doc.ID == "" {
		return EraseTask{}, false
	}
	p, err := cleanPath(doc.ID)
	if err != nil || !strings.HasPrefix(p, tasksPrefix) {
		return EraseTask{}, false
	}
	return EraseTask{URI: p}, true
}

// taskAt is the task a Location header names, as a path under the service
// root. A Location under the TaskService's tasks is a task; any other is a
// task monitor. An absolute Location must name the BMC's own scheme, host and
// port; one that names another names no task Fleet follows.
func taskAt(location, endpoint string) (EraseTask, bool) {
	u, err := url.Parse(location)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return EraseTask{}, false
	}
	if u.Scheme != "" || u.Host != "" {
		if !sameOrigin(u, endpoint) {
			return EraseTask{}, false
		}
	}
	p, err := cleanPath(u.Path)
	if err != nil || p != u.Path || !strings.HasPrefix(p, "/redfish/v1/") {
		return EraseTask{}, false
	}
	return EraseTask{URI: p, Monitor: !strings.HasPrefix(p, tasksPrefix) || strings.HasSuffix(p, "/Monitor")}, true
}

// sameOrigin reports whether u names the scheme, host and port of endpoint,
// counting a missing port as the scheme's default.
func sameOrigin(u *url.URL, endpoint string) bool {
	e, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	port := func(v *url.URL) string {
		if p := v.Port(); p != "" {
			return p
		}
		if v.Scheme == "http" {
			return "80"
		}
		return "443"
	}
	return u.Scheme == e.Scheme && u.Hostname() == e.Hostname() && port(u) == port(e)
}

// TaskOutcome is one read of an erase task. Done is set only once the BMC
// reports TaskState Completed with no Critical TaskStatus, read from the task
// or from the monitor's answer.
type TaskOutcome struct {
	State  string
	Status string
	Done   bool
}

// Task states that end a task without completing it.
var failedTaskStates = []string{"Exception", "Killed", "Cancelled"}

// Task states of a task that has not ended.
var runningTaskStates = []string{"New", "Starting", "Running", "Pending", "Stopping", "Suspended", "Interrupted", "Service"}

// EraseTaskState reads the task once. A task that has not ended returns its
// state with Done false. A task that ended without completing, or completed
// with a Critical status, wraps ErrTaskFailed; an answer with no readable
// TaskState wraps ErrTaskUnreadable. A task monitor that answers 5xx, except
// 501, is read through its task when its path names one, which tells only
// that the task runs or failed: completion is taken from the monitor alone.
// Otherwise it returns the monitor's Status, which Unrenderable reports: the
// error may be the BMC's own and pass, so the caller reads again until its
// wait ends. A refused login returns an error that wraps ErrUnauthorized,
// from the monitor or from its task. Any other answer but 200, 202 or 204
// wraps ErrTaskUnreadable: a 404 or 410 says that the monitor is gone and not
// how the task ended. One that answers 200 or 204 with a TaskState is read as
// a task. A monitor that answers 200 or 204 with no TaskState is read through
// its task, when its path names one under the TaskService; otherwise it wraps
// ErrTaskUnreadable, so a reply that does not report the task completed never
// counts as an erase. A failed read of that task returns its error, which the
// caller reads again until its wait ends.
func (c *Client) EraseTaskState(ctx context.Context, task EraseTask) (TaskOutcome, error) {
	p, err := cleanPath(task.URI)
	if err != nil || p != task.URI || !strings.HasPrefix(p, "/redfish/v1/") {
		return TaskOutcome{}, fmt.Errorf("%w: %q is not a path under the service root", ErrTaskUnreadable, task.URI)
	}
	api, err := c.connect(ctx)
	if err != nil {
		return TaskOutcome{}, err
	}
	if !task.Monitor {
		var doc struct {
			TaskState  string
			TaskStatus string
		}
		if err := getJSON(api, p, &doc); err != nil {
			return TaskOutcome{}, err
		}
		return taskOutcome(doc.TaskState, doc.TaskStatus)
	}
	return monitorOutcome(api, p)
}

func monitorOutcome(api *gofish.APIClient, path string) (TaskOutcome, error) {
	resp, err := api.Get(path)
	defer schemas.DeferredCleanupHTTPResponse(resp)
	if err != nil {
		err = classify(err)
		var status Status
		if !errors.As(err, &status) {
			return TaskOutcome{}, err
		}
		if errors.Is(err, ErrUnauthorized) {
			return TaskOutcome{}, err
		}
		if status.Code < 500 || status.Code == http.StatusNotImplemented {
			return TaskOutcome{}, fmt.Errorf("%w: the task monitor answered HTTP %d", ErrTaskUnreadable, status.Code)
		}
		if task, ok := monitoredTask(path); ok {
			state, status, taskErr := readTask(api, task)
			if errors.Is(taskErr, ErrUnauthorized) {
				return TaskOutcome{}, taskErr
			}
			if taskErr == nil {
				if outcome, ended := taskOutcome(state, status); errors.Is(ended, ErrTaskFailed) || ended == nil && !outcome.Done {
					return outcome, ended
				}
			}
		}
		return TaskOutcome{}, err
	}
	switch resp.StatusCode {
	case http.StatusAccepted:
		return TaskOutcome{State: "Running"}, nil
	case http.StatusOK, http.StatusNoContent:
	default:
		return TaskOutcome{}, fmt.Errorf("%w: the task monitor answered HTTP %d", ErrTaskUnreadable, resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var doc struct {
		TaskState  *string
		TaskStatus string
	}
	if len(strings.TrimSpace(string(body))) > 0 && json.Unmarshal(body, &doc) == nil && doc.TaskState != nil {
		return taskOutcome(*doc.TaskState, doc.TaskStatus)
	}
	task, ok := monitoredTask(path)
	if !ok {
		return TaskOutcome{}, fmt.Errorf("%w: the task monitor answered HTTP %d with no TaskState and names no task to read", ErrTaskUnreadable, resp.StatusCode)
	}
	// A body that is not a task fails the erase. Any other failed read,
	// such as a 404 or a dropped connection, is read again until the wait
	// ends, as a direct task read is.
	state, status, err := readTask(api, task)
	if err != nil {
		if errors.Is(err, ErrMalformed) {
			return TaskOutcome{}, fmt.Errorf("%w: the task monitor answered HTTP %d with no TaskState, and its task %s is not a task: %w", ErrTaskUnreadable, resp.StatusCode, task, err)
		}
		return TaskOutcome{}, err
	}
	return taskOutcome(state, status)
}

// monitoredTask is the task under the TaskService that a monitor's path names.
func monitoredTask(monitor string) (string, bool) {
	task, ok := strings.CutSuffix(monitor, "/Monitor")
	return task, ok && strings.HasPrefix(task, tasksPrefix) && len(task) > len(tasksPrefix) && !strings.Contains(task[len(tasksPrefix):], "/")
}

func readTask(api *gofish.APIClient, path string) (state, status string, err error) {
	var doc struct {
		TaskState  string
		TaskStatus string
	}
	err = getDocument(api, path, &doc, "member", "", true)
	return doc.TaskState, doc.TaskStatus, err
}

func taskOutcome(state, status string) (TaskOutcome, error) {
	outcome := TaskOutcome{State: state, Status: status}
	switch {
	case state == "Completed" && status == "Critical":
		return outcome, fmt.Errorf("%w: it completed with a Critical status", ErrTaskFailed)
	case state == "Completed":
		outcome.Done = true
		return outcome, nil
	case contains(failedTaskStates, state):
		return outcome, fmt.Errorf("%w: it ended %s", ErrTaskFailed, state)
	case contains(runningTaskStates, state):
		return outcome, nil
	case state == "":
		return outcome, ErrTaskUnreadable
	}
	return outcome, fmt.Errorf("%w: TaskState %q", ErrTaskUnreadable, state)
}

// RunningTask returns the path of a task the BMC's TaskService lists that has
// not ended, or "" when every task ended or the BMC has no TaskService. A
// task whose state cannot be read counts as running. It issues GETs only.
func (c *Client) RunningTask(ctx context.Context) (string, error) {
	api, err := c.connect(ctx)
	if err != nil {
		return "", err
	}
	var root struct{ Tasks link }
	if err := getJSON(api, schemas.DefaultServiceRoot, &root); err != nil {
		return "", err
	}
	if root.Tasks.ID == "" {
		return "", nil
	}
	var service struct{ Tasks link }
	if err := getJSON(api, root.Tasks.ID, &service); err != nil {
		return "", err
	}
	if service.Tasks.ID == "" {
		return "", nil
	}
	paths, err := allMembers(api, service.Tasks.ID)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		var task struct{ TaskState string }
		if err := getJSON(api, path, &task); err != nil {
			return "", err
		}
		if !contains([]string{"Completed", "Killed", "Exception", "Cancelled"}, task.TaskState) {
			return path, nil
		}
	}
	return "", nil
}
