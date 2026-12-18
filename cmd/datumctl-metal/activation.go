package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
	servicesv1alpha1 "go.miloapis.com/service-catalog/api/v1alpha1"
	"go.miloapis.com/service-catalog/pkg/activation"
)

// serviceName is Bare Metal's name in the service catalog: the Service's
// spec.serviceName in config/components/service-catalog.
const serviceName = "metal.datumapis.com"

const (
	gateExemptAnnotation    = "metal.datumapis.com/skip-activation-gate"
	gateCheckOnlyAnnotation = "metal.datumapis.com/activation-check-only"
	annotationTrue          = "true"
)

// resolveService reads Bare Metal from the platform's service catalog, so
// the gate follows its published enablement policy. Tests replace it.
var resolveService = func(ctx context.Context) (activation.ServiceInfo, error) {
	config, err := platformConfig(plugin.Context())
	if err != nil {
		return activation.ServiceInfo{}, err
	}
	catalog, err := activation.NewCatalogRESTClient(config)
	if err != nil {
		return activation.ServiceInfo{}, err
	}
	services, err := catalog.ListServices(ctx)
	if err != nil {
		return activation.ServiceInfo{}, fmt.Errorf("looking up the Bare Metal service: %w", err)
	}
	return activation.FindService(services, serviceName)
}

// newEntitlements returns a client for the project's ServiceEntitlements.
// Tests replace it.
var newEntitlements = func(project string) (activation.EntitlementClient, error) {
	config, err := projectConfig(plugin.Context(), project)
	if err != nil {
		return nil, err
	}
	return activation.NewRESTClient(config)
}

// markGateExempt skips the access check for a command and its children.
func markGateExempt(cmd *cobra.Command) { annotate(cmd, gateExemptAnnotation) }

// markCheckOnly makes the access check only check: the command acts on a
// Machine that already exists, so a project without Bare Metal is a
// mistake to report, not a reason to request it.
func markCheckOnly(cmd *cobra.Command) { annotate(cmd, gateCheckOnlyAnnotation) }

func annotate(cmd *cobra.Command, key string) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[key] = annotationTrue
}

func annotated(cmd *cobra.Command, key string) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Annotations[key] == annotationTrue {
			return true
		}
	}
	return false
}

// gateExempt reports whether the access check skips the command: help,
// shell completion, the root itself, and the access commands.
func gateExempt(cmd *cobra.Command) bool {
	switch cmd.Name() {
	case "help", cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return true
	}
	if !cmd.HasParent() {
		return true
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Name() == "completion" {
			return true
		}
	}
	return annotated(cmd, gateExemptAnnotation)
}

// usesKubeconfig reports whether the command was pointed at a kubeconfig.
// That API is not a Datum Cloud project, so it has no Bare Metal access to
// check.
func usesKubeconfig(cmd *cobra.Command) bool {
	for _, name := range []string{"kubeconfig", "context"} {
		if f := cmd.Flags().Lookup(name); f != nil && f.Value.String() != "" {
			return true
		}
	}
	return false
}

// runActivationGate checks that the project has Bare Metal before the
// command runs. It returns nil to proceed, or the SDK's *activation.Error,
// which carries the exit code and whose message the SDK already printed.
func runActivationGate(cmd *cobra.Command) error {
	if usesKubeconfig(cmd) {
		return nil
	}
	project := projectOf(cmd)
	if project == "" {
		// The command reports the missing project itself.
		return nil
	}
	service, err := resolveService(cmd.Context())
	if err != nil {
		return err
	}
	entitlements, err := newEntitlements(project)
	if err != nil {
		return err
	}
	streams := ioStreams(cmd)
	if annotated(cmd, gateCheckOnlyAnnotation) {
		return checkActivation(cmd.Context(), service, entitlements, streams, project)
	}
	return activation.Gate{Service: service, Client: entitlements, IO: streams, Project: project}.Run(cmd.Context())
}

// checkActivation lets a command run only when the project already has Bare
// Metal. It never requests it: a project without it fails with the project
// and environment named, so a typo or the wrong sign-in is easy to spot.
// Every other state gets the SDK's own message, through a client that
// cannot create or delete.
func checkActivation(ctx context.Context, service activation.ServiceInfo, entitlements activation.EntitlementClient, streams activation.IOStreams, project string) error {
	state, _, err := activation.Observe(ctx, entitlements, service)
	if err != nil {
		return fmt.Errorf("checking Bare Metal access: %w", err)
	}
	switch state {
	case activation.StateActive:
		return nil
	case activation.StateNotRequested:
		where := ""
		if host := plugin.Context().APIHost; host != "" {
			where = " on " + host
		}
		_, _ = fmt.Fprintf(streams.Err, "Error: %s isn't turned on for project %q%s.\n\n", service.DisplayName, project, where)
		_, _ = fmt.Fprintln(streams.Err, "Check the project name and which environment you're signed in to.")
		_, _ = fmt.Fprintf(streams.Err, "To request %s for this project, run: datumctl metal access request\n", service.DisplayName)
		return &activation.Error{Code: activation.ExitNotEnabled, State: state, Message: "service not enabled"}
	}
	return activation.Gate{Service: service, Client: readOnlyEntitlements{entitlements}, IO: streams, Project: project}.Run(ctx)
}

type readOnlyEntitlements struct {
	activation.EntitlementClient
}

func (readOnlyEntitlements) Create(context.Context, *servicesv1alpha1.ServiceEntitlement) error {
	return errors.New("this command does not request Bare Metal")
}

func (readOnlyEntitlements) Delete(context.Context, *servicesv1alpha1.ServiceEntitlement) error {
	return errors.New("this command does not change Bare Metal access")
}

func ioStreams(cmd *cobra.Command) activation.IOStreams {
	return activation.IOStreams{In: cmd.InOrStdin(), Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr()}
}
