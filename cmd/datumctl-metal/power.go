package main

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
	"sigs.k8s.io/yaml"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/machineaction"
	"go.datum.net/fleet/internal/bmcsession/relay"
)

// exitNotProven: a command was sent, or may have been, and the session did
// not show its effect. Read the server before sending another command.
const exitNotProven = 3

// relayDialer replaces the relay in tests.
var relayDialer relay.Dialer

// actionOptions are the flags the power and boot commands share.
type actionOptions struct {
	namespace, profile, relayCA, kubeconfig, context string
	ttl, timeout                                     time.Duration
	// profiles are the profiles the command may use.
	profiles []string
}

func (o *actionOptions) register(cmd *cobra.Command, profiles ...string) {
	o.profiles = profiles
	flags := cmd.Flags()
	flags.StringVar(&o.namespace, "namespace", "default", "namespace of the Machine")
	if len(profiles) > 1 {
		flags.StringVar(&o.profile, "profile", profiles[0], fmt.Sprintf("session profile: %s or %s", profiles[0], profiles[1]))
		_ = cmd.RegisterFlagCompletionFunc("profile", cobra.FixedCompletions(profiles, cobra.ShellCompDirectiveNoFileComp))
	} else {
		o.profile = profiles[0]
	}
	flags.DurationVar(&o.ttl, "ttl", 10*time.Minute, "session lifetime, from 1m to 1h")
	flags.DurationVar(&o.timeout, "timeout", machineaction.DefaultResultTimeout, "how long to wait for the session's result once it ends")
	flags.StringVar(&o.relayCA, "relay-ca-file", "", "PEM roots for the relay's TLS (default: the system roots)")
	flags.StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig of the project's API, instead of the project datumctl selected; skips the Bare Metal access check")
	flags.StringVar(&o.context, "context", "", "context in --kubeconfig to use; needs --kubeconfig")
	cmd.ValidArgsFunction = plugin.WithFlagCompletion(nil)
}

// newPowerCommand returns "datumctl metal power".
func newPowerCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "power",
		Short: "Read or change a Machine's power through a BMC session",
		Long: "Each command opens a short-lived BMC session to the Machine, sends one\n" +
			"Redfish command, ends the session and reports what the session recorded.\n" +
			"A command is reported Proven only when a read of the server showed its\n" +
			"effect. It exits 3 when a command was sent but not proven.",
	}
	markCheckOnly(cmd)
	cmd.AddCommand(newPowerStatusCommand())
	for _, c := range []struct{ use, reset, short string }{
		{"on", string(ops.SessionPowerOn), "Power the Machine on"},
		{"off", string(ops.SessionPowerForceOff), "Power the Machine off at once (ForceOff); the OS gets no shutdown"},
		{"restart", string(ops.SessionPowerRestart), "Restart the Machine at once (ForceRestart)"},
		{"cycle", string(ops.SessionPowerCycle), "Power cycle the Machine (PowerCycle)"},
	} {
		cmd.AddCommand(newResetCommand(c.use, c.reset, c.short))
	}
	return cmd
}

func newPowerStatusCommand() *cobra.Command {
	var opts actionOptions
	cmd := &cobra.Command{
		Use:     "status MACHINE",
		Short:   "Read the Machine's power state and boot override",
		Example: "  datumctl metal power status worker-01",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAction(cmd, opts, args[0], machineaction.Plan{Profile: opts.profile})
		},
	}
	opts.register(cmd, string(ops.ProfileObserve))
	return cmd
}

func newResetCommand(use, reset, short string) *cobra.Command {
	var opts actionOptions
	cmd := &cobra.Command{
		Use:     use + " MACHINE",
		Short:   short,
		Example: "  datumctl metal power " + use + " worker-01",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAction(cmd, opts, args[0], machineaction.Plan{Profile: opts.profile, Reset: reset})
		},
	}
	opts.register(cmd, string(ops.ProfilePower), string(ops.ProfileBoot))
	return cmd
}

// newBootCommand returns "datumctl metal boot".
func newBootCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "boot",
		Short: "Set a Machine's one-time boot override through a BMC session",
		Long: "Each command opens a short-lived Boot session to the Machine, sets a\n" +
			"one-time boot override and, with --restart, restarts the server so it\n" +
			"boots from it. It reports what the session recorded, and exits 3 when a\n" +
			"command was sent but not proven.",
	}
	markCheckOnly(cmd)
	for _, c := range []struct{ use, target, short string }{
		{"pxe", machineaction.BootNetwork, "Boot the Machine from the network once (Pxe)"},
		{"disk", machineaction.BootHardDisk, "Boot the Machine from its disk once (Hdd)"},
	} {
		cmd.AddCommand(newBootTargetCommand(c.use, c.target, c.short))
	}
	return cmd
}

func newBootTargetCommand(use, target, short string) *cobra.Command {
	var opts actionOptions
	var restart bool
	cmd := &cobra.Command{
		Use:     use + " MACHINE",
		Short:   short,
		Example: "  datumctl metal boot " + use + " --restart worker-01",
		Args:    exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAction(cmd, opts, args[0], machineaction.Plan{Profile: opts.profile, Boot: target, Restart: restart})
		},
	}
	opts.register(cmd, string(ops.ProfileBoot))
	cmd.Flags().BoolVar(&restart, "restart", false, "then restart the server (ForceRestart, or On if it is off) so it boots from the override")
	return cmd
}

func runAction(cmd *cobra.Command, opts actionOptions, machine string, plan machineaction.Plan) error {
	if !slices.Contains(opts.profiles, opts.profile) {
		return usagef("--profile must be %s", strings.Join(opts.profiles, " or "))
	}
	if opts.ttl < time.Minute || opts.ttl > time.Hour {
		return usagef("--ttl must be from 1m to 1h")
	}
	if opts.timeout <= 0 {
		return usagef("--timeout must be positive")
	}
	output := outputOf(cmd)
	if output != "table" && output != "json" && output != "yaml" {
		return usagef("--output must be table, json or yaml")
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
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, err := machineaction.Run(ctx, machineaction.Options{
		Sessions:      sessions,
		Namespace:     opts.namespace,
		Machine:       machine,
		TTL:           opts.ttl,
		RelayRoots:    roots,
		Dialer:        relayDialer,
		ResultTimeout: opts.timeout,
	}, plan)
	if report.System != nil || len(report.Commands) > 0 || report.Outcome != "" {
		if printErr := printReport(cmd.OutOrStdout(), output, report); printErr != nil {
			return errors.Join(printErr, err)
		}
	}
	code := reportExitCode(report)
	if code == exitNotProven {
		// A command may have had an effect the session did not show. That
		// outranks a later error, such as a failed delete or a closed
		// stream, which would otherwise exit as a refusal.
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
		}
		return &exitCodeError{code: code}
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &exitCodeError{code: code}
	}
	return nil
}

// reportExitCode is 3 when a command may have had an effect the session
// did not show, 1 when a command was refused, and 0 when every command was
// proven.
func reportExitCode(report machineaction.Report) int {
	code := 0
	for _, command := range report.Commands {
		switch command.Result {
		case machineaction.Unproven, machineaction.Unknown:
			return exitNotProven
		case machineaction.Refused:
			code = exitError
		}
	}
	return code
}

// exitCodeError exits with code. The report already said why.
type exitCodeError struct{ code int }

func (e *exitCodeError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func printReport(w io.Writer, output string, report machineaction.Report) error {
	switch output {
	case "json":
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	case "yaml":
		data, err := yaml.Marshal(report)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "Machine:\t%s/%s\n", report.Namespace, report.Machine)
	if report.Session != "" {
		fmt.Fprintf(tw, "Session:\t%s (%s)\n", report.Session, report.Profile)
	}
	if s := report.System; s != nil {
		// With commands, the read is from before them.
		before := ""
		if len(report.Commands) > 0 {
			before = " before"
		}
		fmt.Fprintf(tw, "Power%s:\t%s\n", before, orNone(s.PowerState))
		if s.LastResetTime != "" {
			fmt.Fprintf(tw, "Last reset%s:\t%s\n", before, s.LastResetTime)
		}
		fmt.Fprintf(tw, "Boot override%s:\t%s, target %s\n", before, orNone(s.BootOverrideEnabled), orNone(s.BootOverrideTarget))
	}
	if report.Outcome != "" {
		fmt.Fprintf(tw, "Session result:\t%s (%s)\n", report.Outcome, report.Reason)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(report.Commands) == 0 {
		return nil
	}
	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "COMMAND\tRESULT\tREASON")
	for _, command := range report.Commands {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", command.Command, command.Result, command.Reason)
	}
	return tw.Flush()
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}
