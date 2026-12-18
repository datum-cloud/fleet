// datumctl-metal is the datumctl plugin for Bare Metal: "datumctl metal".
// Install it with "datumctl plugin install metal".
//
// "datumctl metal bmc MACHINE" opens a short-lived BMC management session
// to an allocated Machine and serves its Redfish service on a loopback
// address. "datumctl metal access" shows or requests Bare Metal for the
// project.
//
// It is built on datumctl's plugin SDK: datumctl selects the project and
// supplies credentials. With --kubeconfig or --context, "bmc" uses a
// kubeconfig for the project's API instead, and skips the Bare Metal access
// check, which only a Datum Cloud project has.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/go-logr/logr"
	"go.datum.net/datumctl/plugin"
	"go.miloapis.com/service-catalog/pkg/activation"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const (
	pluginName        = "metal"
	pluginDescription = "Manage Datum Cloud Bare Metal machines"
)

// Exit codes. power and boot exit 3 when a command was sent but not
// proven. The activation SDK's codes (10 to 13, and 9 for a declined
// prompt) pass through unchanged.
const (
	exitError = 1
	exitUsage = 2
)

func main() {
	// The session client is a controller-runtime client, which otherwise
	// warns on stderr that no logger was set.
	ctrllog.SetLogger(logr.Discard())
	plugin.ServeManifest(manifest())
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func manifest() plugin.Manifest {
	return plugin.Manifest{
		Name:          pluginName,
		Version:       version,
		Description:   pluginDescription,
		APIVersion:    1,
		MinAPIVersion: 1,
	}
}

// run executes the command line and returns the process exit status.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	root := newRootCommand()
	root.SetArgs(args)
	root.SetIn(stdin)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var exit *exitCodeError
	if errors.As(err, &exit) {
		return exit.code
	}
	var usage *usageError
	if errors.As(err, &usage) {
		fmt.Fprintln(stderr, "Error:", usage.err)
		return exitUsage
	}
	// The activation SDK has already written its own message to stderr.
	var activationErr *activation.Error
	if errors.As(err, &activationErr) {
		return activationErr.Code
	}
	fmt.Fprintln(stderr, "Error:", err)
	return exitError
}

// usageError is invalid input: nothing was sent to the API.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...)}
}
