// Package envteststart starts the temporary API server and etcd that a test
// runs against, and tries again when they do not come up. It is test support
// only and is never linked into a published binary.
package envteststart

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	// attempts is how often the servers are started before Start gives up. It
	// equals envtest's own limit, so a slow machine gets no less time.
	attempts = 5
	// keptBytes and shownLines bound the output kept and shown per server. CI
	// prints the 60 lines above a failed test, and both servers must fit.
	keptBytes  = 16 << 10
	shownLines = 20
	shownWidth = 400
)

// Start does what environment.Start does, except that every attempt to bring
// up etcd and the API server gets fresh ports and fresh directories. envtest
// itself keeps the ports of a failed attempt, so all its attempts fail when
// another process has taken one. A failed attempt's servers are stopped before
// the next one.
//
// Only a server that never became ready is started again. Once both have been
// ready, any failure, such as a crash or a CRD the server refuses, is returned
// at once. An error carries the servers' own output, and leaves nothing
// running. After a success the caller stops the environment as usual.
//
// The binaries are the ones KUBEBUILDER_ASSETS or the environment's
// ControlPlane names.
func Start(environment *envtest.Environment) (*rest.Config, error) {
	if existing := environment.UseExistingCluster; existing != nil && *existing || existing == nil && strings.EqualFold(os.Getenv("USE_EXISTING_CLUSTER"), "true") {
		return environment.Start()
	}
	startTimeout, err := timeout(environment.ControlPlaneStartTimeout, "KUBEBUILDER_CONTROLPLANE_START_TIMEOUT")
	if err != nil {
		return nil, err
	}
	stopTimeout, err := timeout(environment.ControlPlaneStopTimeout, "KUBEBUILDER_CONTROLPLANE_STOP_TIMEOUT")
	if err != nil {
		return nil, err
	}
	attach := environment.AttachControlPlaneOutput || os.Getenv("KUBEBUILDER_ATTACH_CONTROL_PLANE_OUTPUT") == "true"

	configured := environment.ControlPlane
	var etcdOutput, apiOutput *output
	var failures []error
	for attempt := 1; ; attempt++ {
		// Copies of what the caller configured, so that no port, directory or
		// certificate of an earlier attempt is used again.
		etcd, api := envtest.Etcd{}, envtest.APIServer{}
		if configured.Etcd != nil {
			etcd = *configured.Etcd
		}
		if configured.APIServer != nil {
			api = *configured.APIServer
		}
		etcd.StartTimeout, etcd.StopTimeout = startTimeout, stopTimeout
		api.StartTimeout, api.StopTimeout = startTimeout, stopTimeout
		etcdOutput, apiOutput = &output{name: "etcd"}, &output{name: "kube-apiserver"}
		etcd.Out, etcd.Err = etcdOutput.tee(etcd.Out, attach, os.Stdout), etcdOutput.tee(etcd.Err, attach, os.Stderr)
		api.Out, api.Err = apiOutput.tee(api.Out, attach, os.Stdout), apiOutput.tee(api.Err, attach, os.Stderr)
		environment.ControlPlane = envtest.ControlPlane{Etcd: &etcd, APIServer: &api, KubectlPath: configured.KubectlPath}

		err := environment.ControlPlane.Start()
		if err == nil {
			break
		}
		failures = append(failures, fmt.Errorf("attempt %d: %w", attempt, err))
		if err := stop(&environment.ControlPlane); err != nil {
			return nil, fmt.Errorf("the test API server did not start, and its processes did not stop: %w%s%s", errors.Join(append(failures, err)...), etcdOutput, apiOutput)
		}
		if attempt == attempts {
			return nil, fmt.Errorf("the test API server did not start in %d attempts:\n%w%s%s", attempts, errors.Join(failures...), etcdOutput, apiOutput)
		}
		fmt.Fprintf(os.Stderr, "the test API server did not start, trying again: %v%s%s\n", failures[attempt-1], etcdOutput, apiOutput)
	}

	config, err := install(environment)
	if err != nil {
		err = fmt.Errorf("the test API server started, but preparing it failed: %w", errors.Join(err, stop(&environment.ControlPlane)))
		return nil, fmt.Errorf("%w%s%s", err, etcdOutput, apiOutput)
	}
	etcdOutput.discard()
	apiOutput.discard()
	return config, nil
}

// install runs the rest of environment.Start, such as installing the CRDs,
// against the servers that are already running. envtest starts servers of its
// own unless it is told that a cluster exists, and Stop leaves the servers
// running while it is told so.
func install(environment *envtest.Environment) (*rest.Config, error) {
	admin, err := environment.AddUser(envtest.User{Name: "admin", Groups: []string{"system:masters"}}, &rest.Config{QPS: 1000, Burst: 2000})
	if err != nil {
		return nil, err
	}
	environment.Config = admin.Config()
	existing, configured := true, environment.UseExistingCluster
	environment.UseExistingCluster = &existing
	defer func() { environment.UseExistingCluster = configured }()
	return environment.Start()
}

// stop ends both servers and removes their directories. ControlPlane.Stop
// reports an error when a server exits just as it is signalled, and when it
// had to kill one, without waiting for it to end. The second call waits, and
// succeeds once the servers are gone.
func stop(plane *envtest.ControlPlane) error {
	if plane.Stop() == nil {
		return nil
	}
	return plane.Stop()
}

// timeout is the configured time, or the one envtest's variable names. Zero
// leaves envtest's default.
func timeout(configured time.Duration, variable string) (time.Duration, error) {
	value := os.Getenv(variable)
	if configured != 0 || value == "" {
		return configured, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", variable, err)
	}
	return parsed, nil
}

// output keeps the end of what one server wrote until it is discarded.
type output struct {
	name string

	mu        sync.Mutex
	kept      []byte
	discarded bool
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.discarded {
		o.kept = append(o.kept, p...)
		if extra := len(o.kept) - keptBytes; extra > 0 {
			o.kept = append([]byte(nil), o.kept[extra:]...)
		}
	}
	return len(p), nil
}

// tee writes to o and to where the output would have gone without it.
func (o *output) tee(configured io.Writer, attach bool, attached io.Writer) io.Writer {
	if configured == nil && attach {
		configured = attached
	}
	if configured == nil {
		return o
	}
	return io.MultiWriter(o, configured)
}

func (o *output) discard() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.kept, o.discarded = nil, true
}

// String is the last lines the server wrote under a heading, or nothing when
// it wrote nothing.
func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	text := bytes.TrimSpace(o.kept)
	if len(text) == 0 {
		return ""
	}
	lines := bytes.Split(text, []byte("\n"))
	if len(lines) > shownLines {
		lines = lines[len(lines)-shownLines:]
	}
	// etcd puts a stack trace at the end of a line, after the reason.
	for i, line := range lines {
		if len(line) > shownWidth {
			lines[i] = append(line[:shownWidth:shownWidth], "..."...)
		}
	}
	return fmt.Sprintf("\n%s wrote:\n%s", o.name, bytes.Join(lines, []byte("\n")))
}
