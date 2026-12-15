// datumctl-metal-bmc opens a short-lived BMC management session to an
// allocated Machine and serves its Redfish service on a loopback address.
// It runs as the datumctl plugin "datumctl metal bmc".
//
// Run by datumctl, it uses the project datumctl selected and datumctl's
// credentials helper. With --kubeconfig or --context it uses a kubeconfig
// for the project's API instead.
//
// It makes the session key in memory, creates a MachineManagementSession,
// waits for it, reaches the site gateway through the relay with the
// gateway's certificate pinned, and serves Redfish locally with throwaway
// credentials it writes to a private directory. It deletes the session when
// it exits.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/sessionclient"
)

// newSessions returns the client for the project's MachineManagementSession
// API. Tests replace it.
var newSessions = func(c credentials) (connector.Sessions, error) {
	config, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	return sessionclient.New(config)
}

const (
	exitUsage = 2
	exitError = 1
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(parent context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("datumctl metal bmc", flag.ContinueOnError)
	flags.SetOutput(stderr)
	namespace := flags.String("namespace", "default", "namespace of the Machine")
	profile := flags.String("profile", "Observe", "session profile: Observe, Power or Boot")
	ttl := flags.Duration("ttl", 15*time.Minute, "session lifetime, from 1m to 1h")
	listen := flags.String("listen", "127.0.0.1:0", "loopback address of the local Redfish endpoint")
	relayCA := flags.String("relay-ca-file", "", "PEM roots for the relay's TLS (default: the system roots)")
	kubeconfig := flags.String("kubeconfig", "", "kubeconfig of the project's API, instead of the project datumctl selected")
	kubeContext := flags.String("context", "", "kubeconfig context to use, instead of the project datumctl selected")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: datumctl metal bmc [flags] MACHINE")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() != 1 {
		flags.Usage()
		return exitUsage
	}
	if *profile != "Observe" && *profile != "Power" && *profile != "Boot" {
		fmt.Fprintln(stderr, "--profile must be Observe, Power or Boot")
		return exitUsage
	}
	if *ttl < time.Minute || *ttl > time.Hour {
		fmt.Fprintln(stderr, "--ttl must be from 1m to 1h")
		return exitUsage
	}
	var roots *x509.CertPool
	if *relayCA != "" {
		data, err := os.ReadFile(*relayCA)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitUsage
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			fmt.Fprintln(stderr, "--relay-ca-file holds no PEM certificate")
			return exitUsage
		}
	}
	sessions, err := newSessions(credentials{Kubeconfig: *kubeconfig, Context: *kubeContext, Getenv: os.Getenv})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	dir, err := os.MkdirTemp("", "datumctl-metal-bmc-")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	defer os.RemoveAll(dir)

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	var announceErr error
	err = connector.Run(ctx, connector.Options{
		Sessions:   sessions,
		Request:    connector.Request{Namespace: *namespace, Machine: flags.Arg(0), Profile: *profile, TTL: *ttl},
		Listen:     *listen,
		RelayRoots: roots,
		Ready: func(local connector.Local) {
			if err := announce(stdout, dir, local); err != nil {
				announceErr = err
				stop()
			}
		},
	})
	if announceErr != nil {
		fmt.Fprintln(stderr, announceErr)
		return exitError
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitError
	}
	return 0
}

// announce writes the local CA and credentials to the private directory and
// prints where they are. The password is never printed.
func announce(w io.Writer, dir string, local connector.Local) error {
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, local.CA, 0o600); err != nil {
		return err
	}
	credentials, err := json.MarshalIndent(map[string]string{
		"endpoint": local.Endpoint,
		"username": local.Username,
		"password": local.Password,
		"caBundle": caPath,
	}, "", "  ")
	if err != nil {
		return err
	}
	credentialsPath := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(credentialsPath, credentials, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(w, "Session %s is ready until %s.\n", local.Session, local.ExpiresAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(w, "Redfish endpoint: %s\n", local.Endpoint)
	fmt.Fprintf(w, "Username: %s\n", local.Username)
	fmt.Fprintf(w, "Credentials: %s\n", credentialsPath)
	fmt.Fprintf(w, "CA bundle: %s\n", caPath)
	fmt.Fprintln(w, "Press Ctrl-C to end the session.")
	return nil
}
