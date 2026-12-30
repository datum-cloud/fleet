// Package standalone runs the standalone smoke test's phases on Device
// custody. Each phase is the Metal provider and, for release, the release
// controller, acting on fixed fixtures in one kind cluster. The coordinator
// runs as its own process and the simulator is the site.
package standalone

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/tenancy"
)

const (
	PhaseCommission = "commission"
	PhaseAllocate   = "allocate"
	PhaseInstall    = "install"
	PhaseReinstall  = "reinstall"
	PhaseRelease    = "release"
)

type Options struct {
	ProviderNamespace  string
	FirstNamespace     string
	SecondNamespace    string
	ClassName          string
	ProfileName        string
	MachineName        string
	ClaimName          string
	InstallationName   string
	ReinstallationName string
	LocationName       string
	// ImageName is the provider image the allocate phase publishes into the
	// first consumer namespace.
	ImageName string
	// Wait bounds how long a phase waits for the coordinator and the site.
	Wait time.Duration
}

// matchesFixture reports whether a claim asks for the configured synthetic
// fixture. Its server is off, so power may be unset, leaving it unmanaged,
// or Off, but not On.
func (o Options) matchesFixture(spec fleetv1.MachineSpec) bool {
	return spec.LocationRef.Name == o.LocationName && spec.MachineClassRef.Name == o.ClassName && spec.MachineProfileRef.Name == o.ProfileName &&
		len(spec.NetworkInterfaces) == 0 && (spec.PowerState == "" || spec.PowerState == "Off")
}

func DefaultOptions() Options {
	return Options{
		ProviderNamespace: "fleet-provider",
		FirstNamespace:    "fleet-project-a", SecondNamespace: "fleet-project-b",
		ClassName: "standard-metal", ProfileName: "general-purpose-24c-128g",
		MachineName: "central1-baremetal-01", ClaimName: "allocation",
		ReinstallationName: "debian-12-reinstall", InstallationName: "debian-12",
		LocationName: "us-central-1", ImageName: "debian-12",
		Wait: 3 * time.Minute,
	}
}

// Runner runs one phase. Client is the Metal provider's identity. The
// allocator carries the coordinator's and the release controller's clients.
type Runner struct {
	Client    client.Client
	Allocator *allocation.Allocator
	// Staff are the commissioning phase's three people.
	Staff *Staff
	// Session is the session phase's controller and connector.
	Session *Session
	Options Options
	Now     func() time.Time
}

// Staff are the plan author and the commissioning operator,
// each with their own identity, so the two-person rule holds.
type Staff struct {
	Author, Operator client.Client
	// AuthorCreator and OperatorCreator are each client's
	// authenticated identity.
	AuthorCreator, OperatorCreator ops.Creator
}

func (r Runner) Run(ctx context.Context, phase string) error {
	if r.Client == nil || r.Allocator == nil {
		return errors.New("standalone: a client and an allocator are required")
	}
	if r.Now == nil {
		r.Now = time.Now
	}
	switch phase {
	case PhaseCommission:
		return r.commission(ctx)
	case PhaseAllocate:
		return r.allocate(ctx)
	case PhaseInstall:
		return r.install(ctx, r.Options.InstallationName)
	case PhaseReinstall:
		if r.Options.ReinstallationName == "" || r.Options.ReinstallationName == r.Options.InstallationName {
			return errors.New("reinstall requires a distinct installation name")
		}
		return r.install(ctx, r.Options.ReinstallationName)
	case PhaseSession:
		return r.session(ctx)
	case PhaseRelease:
		return r.release(ctx)
	default:
		return fmt.Errorf("unsupported smoke phase %q", phase)
	}
}

func (r Runner) allocate(ctx context.Context) error {
	class, offered, profile, capacity, err := r.inputs(ctx)
	if err != nil {
		return err
	}
	if err := r.await(ctx, "custody of the fixture Device exists", func() (bool, error) {
		state := &ops.DeviceCustody{}
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Options.ProviderNamespace, Name: capacity.Spec.DeviceName()}, state); apierrors.IsNotFound(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		return state.Spec.Holder.Type != "", nil
	}); err != nil {
		return err
	}
	first, err := r.prepareClaim(ctx, r.Options.FirstNamespace)
	if err != nil {
		return err
	}
	// The provider's publisher publishes its image to the first consumer.
	if err := r.catalog().Publish(ctx, r.Client, r.consumerOf(first), r.Options.FirstNamespace, r.Options.ImageName); err != nil {
		return fmt.Errorf("publish the image: %w", err)
	}
	second, err := r.prepareClaim(ctx, r.Options.SecondNamespace)
	if err != nil {
		return err
	}
	won, err := r.Allocator.Allocate(ctx, r.request(first, class, offered, profile))
	if err != nil {
		return fmt.Errorf("allocate first consumer: %w", err)
	}
	if err := r.projectBound(ctx, first, profile, won); err != nil {
		return err
	}
	// Both contenders see the same Available capacity. Custody, not a
	// status projection, decides the winner.
	if _, err := r.Allocator.Allocate(ctx, r.request(second, class, offered, profile)); !errors.Is(err, allocation.ErrInsufficientCapacity) {
		return fmt.Errorf("second consumer must wait for capacity: %w", err)
	}
	if lost, err := r.Allocator.Get(ctx, second.machine); err != nil || lost != nil {
		return fmt.Errorf("the losing consumer kept an allocation: %v", err)
	}
	return r.projectPending(ctx, second, profile, "InsufficientCapacity", "The only synthetic machine is allocated to another consumer.")
}

func (r Runner) install(ctx context.Context, installationName string) error {
	first, err := r.claim(ctx, r.Options.FirstNamespace)
	if err != nil {
		return err
	}
	current, err := r.Allocator.Get(ctx, first.machine)
	if err != nil {
		return err
	}
	if current == nil || current.Status.Phase != fleetv1.AllocationActive {
		return errors.New("the first consumer has no active allocation")
	}
	var installation fleetv1.Installation
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: first.claim.Namespace, Name: installationName}, &installation); err != nil {
		return err
	}
	if installationName == r.Options.ReinstallationName && installation.Spec.ExpectedPredecessor != (fleetv1.InstallationPredecessor{Type: "Installation", Name: r.Options.InstallationName}) {
		return errors.New("synthetic reinstall must name the configured initial installation as predecessor")
	}
	// A rerun after the site restarted finds the same operation by name and
	// waits for its result; it never creates a second one.
	operation := &ops.DeviceInstallation{}
	name := custody.InstallationName(current.Name, string(installation.UID))
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Options.ProviderNamespace, Name: name}, operation); apierrors.IsNotFound(err) {
		previous := ""
		if ref := first.claim.Status.CurrentInstallationRef; ref != nil {
			previous = ref.Name
		}
		apiMeta.SetStatusCondition(&first.claim.Status.Conditions, condition("Ready", metav1.ConditionUnknown, first.claim.Generation, "Installing", "The installation has not returned a result yet."))
		if err := r.Client.Status().Update(ctx, first.claim); err != nil {
			return err
		}
		image, err := r.catalog().Resolve(ctx, r.consumerOf(first), &installation)
		var bootstrap *sealed.Payload
		if ref := installation.Spec.BootstrapConfigRef; err == nil && installation.Spec.NamesBootstrapSecret() {
			// The fixture reads the Secret with its own identity, standing in
			// for the Installation creator's authority.
			var payload sealed.Payload
			if payload, err = sealed.Read(ctx, r.Client, installation.Namespace, ref.Name); err == nil {
				bootstrap = &payload
			}
		}
		if err == nil {
			operation, err = r.Allocator.Install(ctx, current, allocation.Installation{Installation: &installation, Current: previous, Image: image, Bootstrap: bootstrap})
		}
		if refusal := (*catalog.Refusal)(nil); errors.As(err, &refusal) {
			apiMeta.SetStatusCondition(&installation.Status.Conditions, condition("Accepted", metav1.ConditionFalse, installation.Generation, refusal.Reason, refusal.Message))
			if serr := r.Client.Status().Update(ctx, &installation); serr != nil {
				return serr
			}
		}
		if err != nil {
			return fmt.Errorf("install synthetic image: %w", err)
		}
	} else if err != nil {
		return err
	}
	if err := r.await(ctx, "the DeviceInstallation succeeds", func() (bool, error) {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			return false, err
		}
		if phase := operation.Status.Phase; phase.Ended() && phase != ops.PhaseSucceeded {
			return false, fmt.Errorf("the installation ended %s: %s", phase, operation.Status.Reason)
		}
		return operation.Status.Phase == ops.PhaseSucceeded, nil
	}); err != nil {
		return err
	}
	now := metav1.NewTime(r.Now().UTC())
	installation.Status = fleetv1.InstallationStatus{Phase: "Ready", CompletedAt: &now, ResolvedImage: allocation.ResolvedImage(operation), Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, installation.Generation, "SyntheticFixtureAccepted", "The standalone fixture admitted this request; this is not Milo authorization."),
		condition("Executing", metav1.ConditionFalse, installation.Generation, "Completed", "The simulator site returned a verified result under the operation's fence."),
		condition("Ready", metav1.ConditionTrue, installation.Generation, "Installed", "The simulator site verified the installation."),
	}}
	if err := r.Client.Status().Update(ctx, &installation); err != nil {
		return err
	}
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(first.claim), first.claim); err != nil {
		return err
	}
	first.claim.Status.CurrentInstallationRef = &fleetv1.LocalReference{Name: installation.Name}
	apiMeta.SetStatusCondition(&first.claim.Status.Conditions, condition("Ready", metav1.ConditionTrue, first.claim.Generation, "SyntheticHandoffReady", "The installation is verified."))
	if err := r.Client.Status().Update(ctx, first.claim); err != nil {
		return err
	}
	return r.projectPower(ctx, first.machine)
}

func (r Runner) release(ctx context.Context) error {
	first, err := r.claim(ctx, r.Options.FirstNamespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		if first.claim.DeletionTimestamp == nil {
			uid, version := first.claim.UID, first.claim.ResourceVersion
			if err := r.Client.Delete(ctx, first.claim, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
		current, err := r.Allocator.Get(ctx, first.machine)
		if err != nil {
			return err
		}
		if current != nil {
			// A drive that cannot be cleaned keeps the release waiting. Name
			// it if the wait times out, rather than reporting only a timeout.
			var blocked error
			if err := r.await(ctx, "the first allocation is Released", func() (bool, error) {
				if err := r.Client.Get(ctx, client.ObjectKeyFromObject(current), current); err != nil {
					return false, err
				}
				released, err := r.Allocator.Release(ctx, current, first.machine)
				if errors.Is(err, allocation.ErrWipeFailed) {
					return false, err
				}
				if errors.Is(err, allocation.ErrCleaningBlocked) {
					blocked = err
				}
				return released, nil
			}); err != nil {
				if blocked != nil {
					return fmt.Errorf("%w: %v", err, blocked)
				}
				return err
			}
		}
		if err := r.removeFinalizer(ctx, client.ObjectKeyFromObject(first.claim), first.claim.UID); err != nil {
			return err
		}
	}
	class, offered, profile, capacity, err := r.inputs(ctx)
	if err != nil {
		return err
	}
	second, err := r.claim(ctx, r.Options.SecondNamespace)
	if err != nil {
		return err
	}
	reused, err := r.Allocator.Allocate(ctx, r.request(second, class, offered, profile))
	if err != nil {
		return fmt.Errorf("allocate waiting consumer: %w", err)
	}
	if reused.Spec.DeviceRef.Name != capacity.Spec.DeviceName() {
		return errors.New("the waiting consumer did not reuse the released Device")
	}
	return r.projectBound(ctx, second, profile, reused)
}

// await polls until done, a failure, or the phase's wait bound.
func (r Runner) await(ctx context.Context, what string, done func() (bool, error)) error {
	deadline := r.Now().Add(r.Options.Wait)
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		if r.Now().After(deadline) {
			return fmt.Errorf("timed out waiting until %s", what)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// inputs reads the fixtures. The capacity projector, not the phase, writes
// the capacity's status from commissioning evidence.
func (r Runner) inputs(ctx context.Context) (*fleetv1.MachineClass, *providerv1.MachineOffering, *fleetv1.MachineProfile, *fleetv1.MachineCapacity, error) {
	var class fleetv1.MachineClass
	var offered providerv1.MachineOffering
	var profile fleetv1.MachineProfile
	var capacity fleetv1.MachineCapacity
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.Options.ClassName}, &class); err != nil {
		return nil, nil, nil, nil, err
	}
	if class.Spec.Source.PublisherRef != tenancy.Namespace(r.Options.ProviderNamespace) {
		return nil, nil, nil, nil, errors.New("the fixture class is not published by the provider namespace")
	}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: class.Spec.Source.MachineOfferingRef.Name}, &offered); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: r.Options.ProfileName}, &profile); err != nil {
		return nil, nil, nil, nil, err
	}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: r.Options.ProviderNamespace, Name: r.Options.MachineName}, &capacity); err != nil {
		return nil, nil, nil, nil, err
	}
	if offered.Spec.Capacity.MachineCapacities.Namespace != r.Options.ProviderNamespace || !offered.AllowsProfile(profile.Name) {
		return nil, nil, nil, nil, errors.New("synthetic provider scope does not match configuration")
	}
	if !capacity.Spec.HasDevice() {
		return nil, nil, nil, nil, errors.New("the fixture capacity has no Device attached")
	}
	return &class, &offered, &profile, &capacity, nil
}

// catalog resolves images in the provider namespace. Its authorizer is the
// fixture's: every creator may use a published image. This is not Milo
// authorization.
func (r Runner) catalog() *catalog.Catalog {
	return &catalog.Catalog{Provider: r.Client, Publisher: tenancy.Namespace(r.Options.ProviderNamespace), Namespace: r.Options.ProviderNamespace,
		Authorize: func(context.Context, *fleetv1.Installation, *fleetv1.MachineImage, *fleetv1.MachineImage) error {
			return nil
		}}
}

// consumerOf is the consumer tenant: in standalone mode, the namespace.
func (r Runner) consumerOf(c claim) tenancy.Consumer {
	return tenancy.Consumer{Ref: c.machine.Consumer, UID: c.machine.ConsumerUID, Client: r.Client}
}

type claim struct {
	claim   *fleetv1.Machine
	machine allocation.Machine
}

func (r Runner) claim(ctx context.Context, namespaceName string) (claim, error) {
	machine := &fleetv1.Machine{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespaceName, Name: r.Options.ClaimName}, machine); err != nil {
		return claim{}, err
	}
	// Each consumer namespace stands in for a consumer project.
	consumer, err := tenancy.Namespaces{Client: r.Client}.Resolve(ctx, tenancy.Namespace(namespaceName))
	if err != nil {
		return claim{}, err
	}
	return claim{claim: machine, machine: allocation.MachineOf(consumer, machine)}, nil
}

func (r Runner) prepareClaim(ctx context.Context, namespaceName string) (claim, error) {
	current, err := r.claim(ctx, namespaceName)
	if err != nil {
		return claim{}, err
	}
	if !r.Options.matchesFixture(current.claim.Spec) {
		return claim{}, errors.New("the claim does not match the configured synthetic fixture")
	}
	if !contains(current.claim.Finalizers, allocation.MachineFinalizer) {
		current.claim.Finalizers = append(current.claim.Finalizers, allocation.MachineFinalizer)
		if err := r.Client.Update(ctx, current.claim); err != nil {
			return claim{}, err
		}
	}
	return current, nil
}

func (r Runner) request(c claim, class *fleetv1.MachineClass, offered *providerv1.MachineOffering, profile *fleetv1.MachineProfile) allocation.Request {
	return allocation.Request{Machine: c.machine, Class: class, Offering: offered, Profile: profile, Location: c.claim.Spec.LocationRef.Name, Authority: fleetv1.AllocationAuthority{Principal: "standalone-fixture", Decision: "standalone-claim:" + c.machine.Namespace + "/" + c.machine.Name},
		MachineGeneration: c.claim.Generation, RestartRequest: c.claim.Spec.RestartRequest, PowerState: c.claim.Spec.PowerState}
}

// withRequestedHardware applies the same resolve-once contract as the
// manager's requested-hardware projector.
func withRequestedHardware(machine *fleetv1.Machine, profile *fleetv1.MachineProfile, status fleetv1.MachineStatus) (fleetv1.MachineStatus, error) {
	requested := machine.Status.RequestedHardware
	if requested == nil {
		var err error
		if requested, err = controller.ResolveRequestedHardware(machine, profile); err != nil {
			return status, fmt.Errorf("resolve requested hardware: %w", err)
		}
	}
	status.RequestedHardware = requested
	status.Conditions = append(status.Conditions, condition(controller.ConditionRequestResolved, metav1.ConditionTrue, machine.Generation, controller.ReasonRequestResolved, "Requested hardware is pinned from the fixture MachineProfile."))
	return status, nil
}

func (r Runner) projectBound(ctx context.Context, c claim, profile *fleetv1.MachineProfile, bound *fleetv1.MachineAllocation) error {
	observed := metav1.NewTime(r.Now().UTC())
	addresses, err := allocation.BoundAddresses(ctx, r.Client, r.Options.ProviderNamespace, bound)
	if err != nil {
		return err
	}
	status := fleetv1.MachineStatus{Phase: "Ready", Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: r.Options.LocationName}}, AcceptedProfileRef: &fleetv1.LocalReference{Name: r.Options.ProfileName}, AllocatedHardware: &fleetv1.AllocatedHardwareStatus{ObservedAt: &observed, Hardware: allocation.MachineHardware(bound.Spec)}, Storage: allocation.Storage(bound.Spec), Addresses: addresses, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, c.claim.Generation, "SyntheticFixtureAccepted", "This standalone fixture does not represent Milo admission."),
		condition("Bound", metav1.ConditionTrue, c.claim.Generation, "MachineAllocationActive", "Device custody names this Machine's allocation."),
		condition("NetworkReady", metav1.ConditionTrue, c.claim.Generation, "NoAttachmentsRequired", "No network interfaces were requested."),
		condition("Ready", metav1.ConditionTrue, c.claim.Generation, "PoweredOffHandoff", "Synthetic powered-off handoff is ready."),
	}}
	if err := r.writeStatus(ctx, c.claim, profile, status); err != nil {
		return err
	}
	return r.projectPower(ctx, c.machine)
}

func (r Runner) projectPending(ctx context.Context, c claim, profile *fleetv1.MachineProfile, reason, message string) error {
	status := fleetv1.MachineStatus{Phase: "Pending", Placement: &fleetv1.Placement{LocationRef: fleetv1.LocalReference{Name: r.Options.LocationName}}, Conditions: []metav1.Condition{
		condition("Accepted", metav1.ConditionTrue, c.claim.Generation, "SyntheticFixtureAccepted", "This standalone fixture does not represent Milo admission."),
		condition("Bound", metav1.ConditionFalse, c.claim.Generation, reason, message),
		condition("Ready", metav1.ConditionFalse, c.claim.Generation, reason, message),
	}}
	return r.writeStatus(ctx, c.claim, profile, status)
}

// writeStatus keeps status.power and status.operatingSystem, which only the
// manager's projectors write.
func (r Runner) writeStatus(ctx context.Context, machine *fleetv1.Machine, profile *fleetv1.MachineProfile, status fleetv1.MachineStatus) error {
	status, err := withRequestedHardware(machine, profile, status)
	if err != nil {
		return err
	}
	status.Power, status.OperatingSystem = machine.Status.Power, machine.Status.OperatingSystem
	machine.Status = status
	return r.Client.Status().Update(ctx, machine)
}

// projectPower runs the manager's power projector for a fixture Machine.
func (r Runner) projectPower(ctx context.Context, machine allocation.Machine) error {
	return manager.ProjectPower(ctx, r.Client, r.Client, r.Options.ProviderNamespace, machine)
}

func (r Runner) removeFinalizer(ctx context.Context, key client.ObjectKey, uid types.UID) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current fleetv1.Machine
		if err := r.Client.Get(ctx, key, &current); apierrors.IsNotFound(err) {
			return nil
		} else if err != nil {
			return err
		}
		if current.UID != uid {
			return errors.New("the claim name was recreated before finalizer removal")
		}
		if !contains(current.Finalizers, allocation.MachineFinalizer) {
			return nil
		}
		current.Finalizers = remove(current.Finalizers, allocation.MachineFinalizer)
		return r.Client.Update(ctx, &current)
	})
}

func condition(t string, s metav1.ConditionStatus, g int64, reason, message string) metav1.Condition {
	return metav1.Condition{Type: t, Status: s, ObservedGeneration: g, LastTransitionTime: metav1.Now(), Reason: reason, Message: message}
}

func contains(v []string, w string) bool {
	for _, x := range v {
		if x == w {
			return true
		}
	}
	return false
}

func remove(v []string, w string) []string {
	out := v[:0]
	for _, x := range v {
		if x != w {
			out = append(out, x)
		}
	}
	return out
}

// Plan is the synthetic commissioning plan: the fixture profile's hardware,
// the simulator's firmware, and a one-minute burn-in.
func (o Options) Plan(author ops.Creator) *ops.DeviceCommissioningPlan {
	return &ops.DeviceCommissioningPlan{ObjectMeta: metav1.ObjectMeta{Name: "synthetic-plan-v1", Namespace: o.ProviderNamespace}, Spec: ops.DeviceCommissioningPlanSpec{
		Creator:        author,
		DeviceSelector: metav1.LabelSelector{MatchLabels: map[string]string{"fleet.datumapis.com/hardware-model": "synthetic"}},
		Content: ops.CommissioningPlanContent{
			Inspection: ops.CommissioningInspection{CPU: ops.InspectionCPU{Architecture: "amd64", Cores: 24}, Memory: ops.InspectionValue{Capacity: "128Gi"},
				Disks: ops.InspectionDisks{Count: 1, MinCapacity: "100Gi"}, Interfaces: ops.InspectionCount{Count: 1}},
			Firmware: []ops.FirmwareBaseline{{Component: "BMC", Version: "synthetic-1.0"}},
			BurnIn:   ops.CommissioningBurnIn{Image: ops.ImageInput{Name: "synthetic-burn-in", Digest: "sha256:" + strings.Repeat("5", 64)}, Duration: metav1.Duration{Duration: time.Minute}},
		},
	}}
}

// commission writes the synthetic plan, commissions the
// fixture Device under it, and waits until the projector offers the
// capacity. It repeats safely.
func (r Runner) commission(ctx context.Context) error {
	if r.Staff == nil {
		return errors.New("commission needs the plan author and operator")
	}
	_, _, _, capacity, err := r.inputs(ctx)
	if err != nil {
		return err
	}
	plan := r.Options.Plan(r.Staff.AuthorCreator)
	if err := r.Staff.Author.Create(ctx, plan); apierrors.IsAlreadyExists(err) {
		if err := r.Staff.Author.Get(ctx, client.ObjectKeyFromObject(plan), plan); err != nil {
			return err
		}
	} else if err != nil {
		return fmt.Errorf("write the plan: %w", err)
	}
	device := &inventory.Device{}
	if err := r.Staff.Operator.Get(ctx, client.ObjectKey{Namespace: r.Options.ProviderNamespace, Name: capacity.Spec.DeviceName()}, device); err != nil {
		return err
	}
	if err := r.await(ctx, "custody of the fixture Device exists", func() (bool, error) {
		state := &ops.DeviceCustody{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(device), state); apierrors.IsNotFound(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}
		return state.Spec.Holder.Type != "", nil
	}); err != nil {
		return err
	}
	operation, err := custody.NewCommissioning(device, plan, r.Staff.OperatorCreator, "synthetic intake")
	if err != nil {
		return err
	}
	if err := r.Staff.Operator.Create(ctx, operation); err != nil {
		return fmt.Errorf("commission the Device: %w", err)
	}
	if err := r.await(ctx, "the commissioning succeeds", func() (bool, error) {
		if err := r.Staff.Operator.Get(ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			return false, err
		}
		switch phase := operation.Status.Phase; {
		case phase == ops.PhaseSucceeded:
			return true, nil
		case phase.Ended():
			return false, fmt.Errorf("the commissioning ended %s: %s", phase, operation.Status.Reason)
		}
		return false, nil
	}); err != nil {
		return err
	}
	return r.await(ctx, "the projector offers the capacity", func() (bool, error) {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(capacity), capacity); err != nil {
			return false, err
		}
		available := apiMeta.FindStatusCondition(capacity.Status.Conditions, custody.ConditionAvailable)
		return available != nil && available.Status == metav1.ConditionTrue && available.ObservedGeneration == capacity.Generation, nil
	})
}
