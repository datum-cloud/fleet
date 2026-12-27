package staging

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/custody"
)

// unreachableSites cannot ask its site for its delivery methods.
type unreachableSites struct{ custody.Sites }

func (unreachableSites) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return nil, false, errInternal
}

var errInternal = errors.New(`Get "https://192.0.2.77:8443": dial tcp: connection refused`)

// failingLists is a provider API whose lists of DeviceInstallations fail.
type failingLists struct {
	client.Client
	err error
}

func (c failingLists) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceInstallationList); ok {
		return c.err
	}
	return c.Client.List(ctx, list, opts...)
}

// saysWhyFleetTriesAgain fails each step before the operation exists. The
// Installation says so once, without the error's text, and installs when the
// failure clears.
func (i *installations) saysWhyFleetTriesAgain(t *testing.T, machine *fleetv1.Machine) {
	sites := i.allocator.Sites
	failing := func(err error) func() {
		return func() {
			i.allocator.Provider = failingLists{Client: i.admin, err: fmt.Errorf("%w: %w", err, errInternal)}
		}
	}
	var installation *fleetv1.Installation
	predecessor := ""
	for _, tt := range []struct {
		name, reason string
		fail         func()
	}{
		{"the Machine cannot be read", "InstallationDelayed", func() { i.handler.Public = failingPublic{i.public, machine.Name} }},
		{"the Machine cannot be read live", "InstallationDelayed", func() { i.handler.Live = failingPublic{i.public, machine.Name} }},
		{"its predecessor cannot be read", "InstallationDelayed", func() { predecessor, i.handler.Live = "unread", failingPublic{i.public, "unread"} }},
		{"the site cannot be reached", "SiteUnavailable", func() { i.allocator.Sites = unreachableSites{sites} }},
		{"the site reports no methods", "SiteUnavailable", failing(allocation.ErrDeliveryUnknown)},
		{"no source for the report address", "AddressUnavailable", failing(allocation.ErrNoReportAddress)},
		{"the address is not bound yet", "AddressUnavailable", failing(bootaddress.ErrPending)},
		{"the boot NIC is in use", "ServerBusy", failing(allocation.ErrBootNICBusy)},
		{"anything else", "InstallationDelayed", failing(errInternal)},
	} {
		tt.fail()
		installation = i.ask(machine, imageName, predecessor)
		if out := i.handler.ReconcileEvent(i.ctx, i.request(installation)); !errors.Is(out.RetryError, errInternal) {
			t.Fatalf("%s: retry = %v", tt.name, out.RetryError)
		}
		pending := i.current(installation)
		assertInstallation(t, pending, InstallationPending, tt.reason, tt.reason, metav1.ConditionUnknown)
		for _, condition := range pending.Status.Conditions {
			if condition.Message == "" || strings.Contains(condition.Message, "192.0.2") || strings.Contains(condition.Message, "allocation:") {
				t.Fatalf("%s: message = %q", tt.name, condition.Message)
			}
		}
		i.handler.ReconcileEvent(i.ctx, i.request(installation))
		if again := i.current(installation); again.ResourceVersion != pending.ResourceVersion {
			t.Fatalf("%s: a repeated failure was written again", tt.name)
		}
		i.allocator.Provider, i.allocator.Sites = i.admin, sites
		predecessor, i.handler.Public, i.handler.Live = "", i.public, i.public
	}
	// Its predecessor waits first, so only the check that follows the record
	// reads it.
	waited := i.make("waited-for", machine, imageName, "", 0)
	follower := i.ask(machine, imageName, waited.Name)
	i.waitsFor(follower, "PredecessorInstalling")
	i.handler.Public = failingPublic{i.public, waited.Name}
	if out := i.handler.ReconcileEvent(i.ctx, i.request(follower)); !errors.Is(out.RetryError, errInternal) {
		t.Fatalf("retry = %v", out.RetryError)
	}
	assertInstallation(t, i.current(follower), InstallationPending, "InstallationDelayed", "InstallationDelayed", metav1.ConditionUnknown)
	i.handler.Public = i.public
	if created := i.operationsFor(machine); len(created) != 0 {
		t.Fatalf("created %d operations", len(created))
	}
	i.finish(installation, InstallationReady)
}

// keepsItsStatusWithoutItsMachine deletes the Machine while its Installation
// runs, recreates it, and then fails a provider read.
func (i *installations) keepsItsStatusWithoutItsMachine(t *testing.T, machine *fleetv1.Machine) {
	i.keepsItsStatus(t, machine, false)
}

// keepsItsEarlierStatusWithoutItsMachine does the same for an Installation
// that Fleet admitted before it recorded machineUID.
func (i *installations) keepsItsEarlierStatusWithoutItsMachine(t *testing.T, machine *fleetv1.Machine) {
	i.keepsItsStatus(t, machine, true)
}

func (i *installations) keepsItsStatus(t *testing.T, machine *fleetv1.Machine, earlier bool) {
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	if earlier {
		status := i.current(installation)
		status.Status.MachineUID, status.Status.PredecessorUID, status.Status.LastRunUID = "", "", ""
		if err := i.public.Status().Update(i.ctx, status); err != nil {
			t.Fatal(err)
		}
	}
	before := i.current(installation)
	assertInstallation(t, before, InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
	unchanged := func(when string) {
		t.Helper()
		if after := i.current(installation); after.ResourceVersion != before.ResourceVersion || after.Status.ResolvedImage == nil {
			t.Fatalf("%s: status = %+v", when, after.Status)
		}
	}

	gone := i.getIn(i.public, machine)
	gone.Finalizers = nil
	if err := i.public.Update(i.ctx, gone); err != nil {
		t.Fatal(err)
	}
	if err := i.public.Delete(i.ctx, gone); err != nil {
		t.Fatal(err)
	}
	i.reconcile(installation)
	unchanged("the Machine is gone")

	replacement := i.claimIn(i.public, machine.Name, profileName)
	i.reconcile(installation)
	unchanged("another Machine has its name")

	provider := i.handler.Provider
	i.handler.Provider = failingReads{provider}
	if out := i.handler.ReconcileEvent(i.ctx, i.request(installation)); !errors.Is(out.RetryError, errInternal) {
		t.Fatalf("retry = %v", out.RetryError)
	}
	unchanged("the provider cannot be read")
	i.handler.Provider = provider

	i.finish(installation, InstallationReady)
	if ready := i.current(installation); ready.Status.ResolvedImage == nil || apiMeta.FindStatusCondition(ready.Status.Conditions, "Ready").Reason != "FirstBootVerified" {
		t.Fatalf("status = %+v", ready.Status)
	}
	if got := i.names(replacement); got != "" {
		t.Fatalf("the new Machine names %q", got)
	}
}

// failingPublic is a consumer project whose reads of one object fail.
type failingPublic struct {
	client.Client
	name string
}

func (c failingPublic) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if key.Name == c.name {
		return errInternal
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// failingReads is a provider API whose DeviceInstallation reads fail.
type failingReads struct{ client.Client }

func (c failingReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return failingLists{c.Client, errInternal}.List(ctx, list, opts...)
}

func (c failingReads) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok {
		return errInternal
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// refusesFirstBootDataByName asks for first-boot data on a Machine that could
// install, and on one that does not exist. The Secret is never read.
func (i *installations) refusesFirstBootDataByName(t *testing.T, bound *fleetv1.Machine) {
	public, live := i.handler.Public, i.handler.Live
	t.Cleanup(func() { i.handler.Public, i.handler.Live = public, live })
	i.handler.Public, i.handler.Live = secretless{i.public, t}, secretless{i.public, t}
	for _, machine := range []*fleetv1.Machine{bound, {ObjectMeta: metav1.ObjectMeta{Name: "absent"}}} {
		plain := i.ask(machine, imageName, "")
		installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: plain.Name + "-data"}, Spec: plain.Spec}
		installation.Spec.BootstrapConfigRef = &fleetv1.LocalReference{Name: "example-bootstrap"}
		if err := i.public.Create(i.ctx, installation); err != nil {
			t.Fatal(err)
		}
		i.reconcile(installation)
		refused := i.current(installation)
		assertInstallation(t, refused, InstallationFailed, "BootstrapUnsupported", "BootstrapUnsupported", metav1.ConditionFalse)
		if message := apiMeta.FindStatusCondition(refused.Status.Conditions, "Ready").Message; !strings.Contains(message, "first-boot data") || !strings.Contains(message, "spec.bootstrapConfigRef") {
			t.Fatalf("message = %q", message)
		}
		if created := i.operationsFor(bound); len(created) != 0 {
			t.Fatalf("created %d operations", len(created))
		}
	}
	i.finish(i.ask(bound, imageName, ""), InstallationReady)
}

// failingCreates is a provider API that creates no DeviceInstallation.
type failingCreates struct {
	client.Client
	err error
}

func (c failingCreates) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok {
		return c.err
	}
	return c.Client.Create(ctx, object, opts...)
}

// noMethods is a site that offers no way to deliver an installation.
type noMethods struct{ custody.Sites }

func (noMethods) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return nil, true, nil
}

// refusesWithoutInternalNames refuses installations that Fleet cannot
// perform. The customer reads what to do, and the log names the rest.
func (i *installations) refusesWithoutInternalNames(t *testing.T, machine *fleetv1.Machine) {
	const capacity = "capacity-of-another-customer"
	const image, server = "Create a new Installation with another image.", "Ask the provider to check the server, then create a new Installation."
	ctx, sites := i.ctx, i.allocator.Sites
	t.Cleanup(func() { i.ctx, i.allocator.Sites = ctx, sites })
	i.publishHTTPSImage("example-https-image")
	named := func(err error) func() {
		return func() {
			i.allocator.Provider = failingCreates{i.admin, fmt.Errorf("%w: capacity %s: %w", err, capacity, errInternal)}
		}
	}
	for _, tt := range []struct {
		name, image, want, logged string
		fail                      func()
	}{
		{"the server has no HTTPS target", "example-https-image", server, "pins no HTTPS install target", func() {}},
		{"the site offers no method", imageName, server, "no delivery method", func() { i.allocator.Sites = noMethods{sites} }},
		{"the server's inputs are not proven", imageName, server, capacity, named(allocation.ErrPhysicalInputs)},
		{"the request is unsupported", imageName, server, capacity, named(allocation.ErrUnsupported)},
		{"the image is unusable", imageName, image, capacity, named(fmt.Errorf("%w: %w", allocation.ErrPhysicalInputs, allocation.ErrImageUnusable))},
	} {
		logged := i.logs()
		tt.fail()
		installation := i.ask(machine, tt.image, "")
		i.refusedFor(installation, "UnsupportedInstallation")
		i.allocator.Provider, i.allocator.Sites = i.admin, sites
		for _, condition := range i.current(installation).Status.Conditions {
			if !strings.HasSuffix(condition.Message, tt.want) {
				t.Errorf("%s: message = %q, want it to end %q", tt.name, condition.Message, tt.want)
			}
			for _, internal := range []string{capacity, "192.0.2", "allocation:", "unsupported request", "not proven"} {
				if strings.Contains(condition.Message, internal) {
					t.Errorf("%s: the customer reads %q in %q", tt.name, internal, condition.Message)
				}
			}
		}
		if !strings.Contains(logged.String(), tt.logged) {
			t.Errorf("%s: the log does not say why: %s", tt.name, logged)
		}
	}
	if created := i.operationsFor(machine); len(created) != 0 {
		t.Fatalf("created %d operations", len(created))
	}
}

// waitsWithoutInternalNames gives a waiting operation a message that quotes a
// failed read, and then reports an operation that names no allocation.
func (i *installations) waitsWithoutInternalNames(t *testing.T, machine *fleetv1.Machine) {
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	const general = "The installation is waiting for the server."
	const unclean = "waiting: whether this server is clean of earlier data could not be checked"
	const others = "waiting: the Machine's other installations could not be read"
	raw := "waiting: claim-of-another-customer could not be read: " + errInternal.Error()
	for _, tt := range []struct{ reason, message, want string }{
		{custody.ReasonBootAddress, raw, general},
		{custody.ReasonDiscoveryNotCurrent, raw, general},
		{custody.ReasonOperationInProgress, raw, "The installation is waiting for other work on the server to finish."},
		{custody.ReasonTargetDisks, unclean, unclean},
		{custody.ReasonTargetDisks, unclean + ": " + raw, general},
		{custody.ReasonTargetDisks, raw, general},
		{custody.ReasonPredecessorMismatch, others, others},
	} {
		operation := i.operationFor(machine, installation)
		operation.Status = ops.OperationStatus{Phase: ops.PhasePending, Reason: tt.reason, Message: tt.message}
		if err := i.admin.Status().Update(i.ctx, operation); err != nil {
			t.Fatal(err)
		}
		i.reconcile(installation)
		pending := i.current(installation)
		assertInstallation(t, pending, InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
		if message := apiMeta.FindStatusCondition(pending.Status.Conditions, "Ready").Message; message != tt.want {
			t.Errorf("%s: message = %q, want %q", tt.reason, message, tt.want)
		}
	}

	malformed := i.operationFor(machine, installation)
	malformed.Spec.Authority.AllocationRef, malformed.Status = nil, ops.OperationStatus{Phase: ops.PhaseSucceeded}
	before := i.current(installation)
	if out := i.handler.report(i.ctx, i.current(installation), malformed); out.RetryError == nil || !strings.Contains(out.RetryError.Error(), malformed.Name) {
		t.Fatalf("retry = %v, want an error that names the operation", out.RetryError)
	}
	after := i.current(installation)
	assertInstallation(t, after, InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("the Installation was written: %+v", after.Status)
	}
	if got := i.names(machine); got != "" {
		t.Fatalf("the Machine names %q", got)
	}
}

// installsOnlyFromTheFirstStep reports an admitted operation before and after
// its site's first step. Without a step the customer reads neither that the
// server is installing nor that nothing has started.
func (i *installations) installsOnlyFromTheFirstStep(t *testing.T, machine *fleetv1.Machine) {
	installation := i.ask(machine, imageName, "")
	i.reconcile(installation)
	operation := i.operationFor(machine, installation)
	for _, phase := range []ops.Phase{ops.PhaseAdmitted, ops.PhaseDispatched, ops.PhaseVerifying} {
		for _, tt := range []struct {
			progress        *ops.OperationProgress
			reason, message string
		}{
			{nil, "InstallationAdmitted", acceptedMessage},
			{&ops.OperationProgress{Step: "AnyStep"}, "Installing", "The server is installing the image."},
		} {
			operation.Status = ops.OperationStatus{Phase: phase, Progress: tt.progress}
			if out := i.handler.report(i.ctx, i.current(installation), operation); out.RetryError != nil {
				t.Fatal(out.RetryError)
			}
			got := i.current(installation)
			assertInstallation(t, got, InstallationInstalling, "InstallationAdmitted", tt.reason, metav1.ConditionTrue)
			if message := apiMeta.FindStatusCondition(got.Status.Conditions, "Ready").Message; message != tt.message {
				t.Errorf("%s: message = %q, want %q", phase, message, tt.message)
			}
		}
	}
}

// secretless fails the test when a Secret is read.
type secretless struct {
	client.Client
	t *testing.T
}

func (c secretless) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*corev1.Secret); ok {
		c.t.Errorf("read Secret %s", key)
	}
	return c.Client.Get(ctx, key, object, opts...)
}
