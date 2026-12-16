package main

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"

	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/machineaction"
	"go.datum.net/fleet/internal/bmcsession/sessionclient"
)

// newSessions returns the client for the project's MachineManagementSession
// API. Tests replace it.
var newSessions = func(c credentials) (machineaction.Sessions, error) {
	config, err := c.restConfig()
	if err != nil {
		return nil, err
	}
	return sessionclient.New(config)
}

// bmcOptions are the flags of "datumctl metal bmc".
type bmcOptions struct {
	namespace, profile, listen, relayCA, kubeconfig, context string
	ttl                                                      time.Duration
}

// newBMCCommand returns "datumctl metal bmc".
//
// It makes the session key in memory, creates a MachineManagementSession,
// waits for it, reaches the site gateway through the relay with the
// gateway's certificate pinned, and serves Redfish locally with throwaway
// credentials it writes to a private directory. It deletes the session when
// it exits.
func newBMCCommand() *cobra.Command {
	var opts bmcOptions
	cmd := &cobra.Command{
		Use:   "bmc [flags] MACHINE",
		Short: "Open a BMC session to a Machine and serve its Redfish API locally",
		Long: "Open a short-lived BMC management session to an allocated Machine and serve\n" +
			"its Redfish API on a loopback address until Ctrl-C. The session is deleted\n" +
			"when the command exits.",
		Example: "  datumctl metal bmc --profile Power worker-01",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBMC(cmd, opts, args[0])
		},
	}
	markCheckOnly(cmd)
	flags := cmd.Flags()
	flags.StringVar(&opts.namespace, "namespace", "default", "namespace of the Machine")
	flags.StringVar(&opts.profile, "profile", "Observe", "session profile: Observe, Power or Boot")
	flags.DurationVar(&opts.ttl, "ttl", 15*time.Minute, "session lifetime, from 1m to 1h")
	flags.StringVar(&opts.listen, "listen", "127.0.0.1:0", "loopback address of the local Redfish endpoint")
	flags.StringVar(&opts.relayCA, "relay-ca-file", "", "PEM roots for the relay's TLS (default: the system roots)")
	flags.StringVar(&opts.kubeconfig, "kubeconfig", "", "kubeconfig of the project's API, instead of the project datumctl selected; skips the Bare Metal access check")
	flags.StringVar(&opts.context, "context", "", "kubeconfig context to use, instead of the project datumctl selected; skips the Bare Metal access check")
	_ = cmd.RegisterFlagCompletionFunc("profile", cobra.FixedCompletions([]string{"Observe", "Power", "Boot"}, cobra.ShellCompDirectiveNoFileComp))
	cmd.ValidArgsFunction = plugin.WithFlagCompletion(nil)
	return cmd
}

func runBMC(cmd *cobra.Command, opts bmcOptions, machine string) error {
	if opts.profile != "Observe" && opts.profile != "Power" && opts.profile != "Boot" {
		return usagef("--profile must be Observe, Power or Boot")
	}
	if opts.ttl < time.Minute || opts.ttl > time.Hour {
		return usagef("--ttl must be from 1m to 1h")
	}
	if output := outputOf(cmd); output != "table" {
		return usagef("bmc has no --output %s; it prints the session for a person to read", output)
	}
	var roots *x509.CertPool
	if opts.relayCA != "" {
		data, err := os.ReadFile(opts.relayCA)
		if err != nil {
			return &usageError{err: err}
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return usagef("--relay-ca-file holds no PEM certificate")
		}
	}
	sessions, err := newSessions(credentials{Kubeconfig: opts.kubeconfig, Context: opts.context, Project: projectOf(cmd), Plugin: plugin.Context()})
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "datumctl-metal-bmc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var announceErr error
	err = connector.Run(ctx, connector.Options{
		Sessions:   sessions,
		Request:    connector.Request{Namespace: opts.namespace, Machine: machine, Profile: opts.profile, TTL: opts.ttl},
		Listen:     opts.listen,
		RelayRoots: roots,
		Ready: func(local connector.Local) {
			if err := announce(cmd.OutOrStdout(), dir, local); err != nil {
				announceErr = err
				stop()
			}
		},
	})
	return errors.Join(announceErr, err)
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
