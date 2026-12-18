package main

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/spf13/cobra"
	"go.miloapis.com/service-catalog/pkg/activation"
	"sigs.k8s.io/yaml"
)

// newAccessCommand returns "datumctl metal access": the project's Bare
// Metal access, and "access request" to ask for it. Neither is gated on the
// access it reports or requests.
func newAccessCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "access",
		Short: "Show or request Bare Metal for the project",
		Long: "Show whether the project has Bare Metal, or request it with the request\n" +
			"subcommand. Bare Metal needs the provider's approval.",
		Args: exactArgs(0),
		RunE: runAccessStatus,
	}
	markGateExempt(cmd)
	cmd.AddCommand(newAccessRequestCommand())
	return cmd
}

// runAccessStatus prints the project's access. The state is data, so every
// state exits 0; only a failed lookup is an error.
func runAccessStatus(cmd *cobra.Command, _ []string) error {
	project := projectOf(cmd)
	if project == "" {
		return usagef("no project: pass --project, or choose one with datumctl")
	}
	output := outputOf(cmd)
	if output != "table" && output != "json" && output != "yaml" {
		return usagef("--output must be table, json or yaml")
	}
	service, err := resolveService(cmd.Context())
	if err != nil {
		return err
	}
	entitlements, err := newEntitlements(project)
	if err != nil {
		return err
	}
	state, entitlement, err := activation.Observe(cmd.Context(), entitlements, service)
	if err != nil {
		return errors.Join(errors.New("checking Bare Metal access"), err)
	}
	report := activation.NewStatusReport(service, project, state, entitlement)
	switch output {
	case "json":
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(report)
	case "yaml":
		data, err := yaml.Marshal(report)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	}
	activation.RenderStatus(cmd.OutOrStdout(), service, project, state, entitlement)
	return nil
}

// newAccessRequestCommand returns "datumctl metal access request". Running
// it is the request, so it never prompts, except to confirm --renew on a
// terminal.
func newAccessRequestCommand() *cobra.Command {
	var options activation.RequestOptions
	cmd := &cobra.Command{
		Use:   "request",
		Short: "Request Bare Metal for the project",
		Long: "Request Bare Metal for the project. The provider approves requests, so\n" +
			"access can stay pending; --wait waits for the answer.",
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			project := projectOf(cmd)
			if project == "" {
				return usagef("no project: pass --project, or choose one with datumctl")
			}
			service, err := resolveService(cmd.Context())
			if err != nil {
				return err
			}
			entitlements, err := newEntitlements(project)
			if err != nil {
				return err
			}
			requester := activation.Requester{Service: service, Client: entitlements, IO: ioStreams(cmd), Project: project}
			return requester.Request(cmd.Context(), options)
		},
	}
	markGateExempt(cmd)
	cmd.Flags().StringVar(&options.Message, "message", "", "why the project needs Bare Metal, for the provider")
	cmd.Flags().BoolVar(&options.Renew, "renew", false, "delete a denied or revoked request and submit a new one")
	cmd.Flags().BoolVar(&options.Wait, "wait", false, "wait until access is active or refused")
	cmd.Flags().DurationVar(&options.Timeout, "timeout", 30*time.Minute, "how long --wait waits")
	return cmd
}
