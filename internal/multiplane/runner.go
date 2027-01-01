// Package multiplane is an explicit local acceptance composition of the shared
// allocator on Device custody, real Milo project APIs, and the Karmada
// federation transport. Admission, quota, catalog publication and discovery
// are synthetic.
package multiplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	rm "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	offerings "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/serverstatus"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/tenancy"
)

const Namespace = "default"

// DeviceNamespace holds the provider project's Devices, capacities,
// allocations, custody and operations.
const DeviceNamespace = "fleet-provider"

// Device is the one Device the acceptance allocates.
const Device = "synthetic-device-central-01"

// Location is the only location this acceptance composition serves. It is bound
// to exactly one Karmada member, Config.Cell, and to the one local capacity
// fixture. There is no location catalog: any other Machine locationRef is
// rejected before any allocation or finalizer, so a request for elsewhere
// can never reserve or effect local hardware.
const Location = "local"

var ErrLocationNotServed = errors.New("machine location is not served by the configured cell")

// errPending means a phase's effect has not finished; the phase is retried.
var errPending = errors.New("not finished yet")

type Config struct {
	State, HubKubeconfig, Cell, Image string
	// Enrollment is the cell's fixture enrollment of each Device it serves.
	Enrollment fixture.Enrollment
	// BootAddressClass is the provisioning IPAM class for a site whose DHCP
	// Fleet synchronizes. Empty means the site's DHCP is configured
	// independently, as in the lab.
	BootAddressClass string `json:",omitempty"`
	// MediaService is the central media service's endpoint, as BMCs and
	// installed servers reach it, when the acceptance runs one.
	MediaService string `json:",omitempty"`
}

type Project struct {
	API      client.Client
	Identity controller.ProjectIdentity
}

type Runner struct {
	Config Config
	// PlanFirmware is the firmware baseline of the run's commissioning plan.
	PlanFirmware []ops.FirmwareBaseline
	Provider     Project
	Consumers    [2]Project
	Allocator    *allocation.Allocator
	Hub          *coordination.Hub
}

func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = core.AddToScheme(s)
	_ = fleet.AddToScheme(s)
	_ = offerings.AddToScheme(s)
	_ = inventory.AddToScheme(s)
	_ = ops.AddToScheme(s)
	_ = rm.AddToScheme(s)
	return s
}

func restConfig(path string) (*rest.Config, error) {
	c, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	c.Timeout = 30 * time.Second
	return c, nil
}

func API(path string) (client.Client, error) {
	c, err := restConfig(path)
	if err != nil {
		return nil, err
	}
	return client.New(c, client.Options{Scheme: Scheme()})
}

// Principals are the provider project's Fleet identities, one per component.
// The local Milo authenticates each with its own static token.
func principals(ctx context.Context, state string) (custody.Principals, ops.Creator, ops.Creator, error) {
	provider, err := identity(ctx, filepath.Join(state, "provider", "management-project.json"))
	if err != nil {
		return nil, ops.Creator{}, ops.Creator{}, err
	}
	release, err := identity(ctx, filepath.Join(state, "provider", "release-project.json"))
	if err != nil {
		return nil, ops.Creator{}, ops.Creator{}, err
	}
	p := custody.Principals{custody.CreatorMetalProvider: {{Username: provider.Username, UID: provider.UID}}, custody.CreatorReleaseController: {{Username: release.Username, UID: release.UID}}}
	return p, provider, release, p.Validate()
}

func identity(ctx context.Context, path string) (ops.Creator, error) {
	c, err := restConfig(path)
	if err != nil {
		return ops.Creator{}, err
	}
	return allocation.Creator(ctx, c)
}

// coordinator builds the custody coordinator with the Karmada hub as the
// one site serving the Device.
func coordinator(ctx context.Context, c Config, registry *custody.Registry) (*custody.Coordinator, *coordination.Hub, *delivery.Sites, client.Client, error) {
	api, err := API(filepath.Join(c.State, "provider", "coordinator-project.json"))
	if err != nil {
		return nil, nil, nil, nil, err
	}
	hubConfig, err := restConfig(c.HubKubeconfig)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	dynamicHub, err := dynamic.NewForConfig(hubConfig)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	hub := &coordination.Hub{API: dynamicHub, Namespace: "fleet-coordination", Cell: c.Cell}
	sites := &delivery.Sites{Sites: map[string]delivery.Site{c.Cell: hub}, Devices: map[string]string{}}
	for key := range c.Enrollment {
		namespace, name, _ := strings.Cut(key, "/")
		if namespace == DeviceNamespace {
			sites.Devices[name] = c.Cell
		}
	}
	p, _, _, err := principals(ctx, c.State)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: DeviceNamespace, Principals: p}}, hub, sites, api, nil
}

// CoordinatorOptions are the lab coordinator's overrides; zero keeps the
// default. The deadline scenario uses both.
type CoordinatorOptions struct {
	// InstallationDeadline replaces the installation kind's deadline for
	// operations this process admits.
	InstallationDeadline time.Duration
	// SkewMargin replaces the margin added to a deadline before it is
	// declared exceeded. Only the coordinator daemon declares deadlines
	// exceeded; the one-shot phases built by New keep the default margin.
	SkewMargin time.Duration
}

// Coordinate is the coordinator process: the custody loop, delivering
// through Karmada, fixture discovery for the cell's Devices under the
// discovery identity, and the release controller's recoverer of staff
// DeviceReleaseRecoveries. The loop and the recoverer run on one
// controller-runtime manager, as they do in fleet-manager.
func Coordinate(ctx context.Context, c Config, o CoordinatorOptions, onError func(error)) error {
	registry, err := custody.DefaultRegistry()
	if err != nil {
		return err
	}
	if o.InstallationDeadline > 0 {
		registry.Kind("DeviceInstallation").Deadline = o.InstallationDeadline
	}
	coord, hub, sites, api, err := coordinator(ctx, c, registry)
	if err != nil {
		return err
	}
	if o.SkewMargin > 0 {
		coord.Config.SkewMargin = o.SkewMargin
	}
	discovery, err := API(filepath.Join(c.State, "provider", "discovery-project.json"))
	if err != nil {
		return err
	}
	projectorAPI, err := API(filepath.Join(c.State, "provider", "projector-project.json"))
	if err != nil {
		return err
	}
	projector := &capacity.Projector{Reader: projectorAPI, Writer: projectorAPI, Namespace: DeviceNamespace, Cleaning: capacity.Policies(projectorAPI, DeviceNamespace), EarlierRuns: coord.CachedEarlierRuns}
	// The capacity projector's identity also writes the server summaries, as
	// in fleet-manager. The lab serves a fixed set of projects, so it names
	// no customer set.
	summaries := &serverstatus.Projector{Reader: projectorAPI, Writer: projectorAPI, Namespace: DeviceNamespace}
	loop := &delivery.Loop{Client: api, Coordinator: coord, Namespace: DeviceNamespace, OnError: onError, Capacity: projector, ServerStatus: summaries,
		Courier: &delivery.Courier{Client: api, Registry: registry, Coordinator: coord, Sites: sites, Namespace: DeviceNamespace}}
	r, err := runner(ctx, c, coord, hub, sites)
	if err != nil {
		return err
	}
	mgr, err := recoverer(ctx, c, r)
	if err != nil {
		return err
	}
	if err := mgr.Add(ctrlmanager.RunnableFunc(loop.Run)); err != nil {
		return err
	}
	go fixture.Run(ctx, discovery, c.Enrollment, 30*time.Second, func(err error) { onError(fmt.Errorf("fixture discovery: %w", err)) })
	return mgr.Start(ctx)
}

func New(ctx context.Context, c Config) (*Runner, error) {
	registry, err := custody.DefaultRegistry()
	if err != nil {
		return nil, err
	}
	coord, hub, sites, _, err := coordinator(ctx, c, registry)
	if err != nil {
		return nil, err
	}
	return runner(ctx, c, coord, hub, sites)
}

// runner builds the management phases' allocator on the given custody
// coordinator: the Metal provider's and the release controller's own tokens,
// as the manager's allocator uses them.
func runner(ctx context.Context, c Config, coord *custody.Coordinator, hub *coordination.Hub, sites *delivery.Sites) (*Runner, error) {
	r := &Runner{Config: c, Hub: hub}
	_, providerCreator, releaseCreator, err := principals(ctx, c.State)
	if err != nil {
		return nil, err
	}
	for index, name := range []string{"provider", "consumer-a", "consumer-b"} {
		root, err := API(filepath.Join(c.State, name, "management-root.json"))
		if err != nil {
			return nil, err
		}
		identity, err := manager.ResolveProjectIdentity(ctx, root, "local-milo", name)
		if err != nil {
			return nil, err
		}
		project, err := API(filepath.Join(c.State, name, "management-project.json"))
		if err != nil {
			return nil, err
		}
		p := Project{API: project, Identity: identity}
		if index == 0 {
			r.Provider = p
		} else {
			r.Consumers[index-1] = p
		}
	}
	releaser, err := API(filepath.Join(c.State, "provider", "release-project.json"))
	if err != nil {
		return nil, err
	}
	r.Allocator = &allocation.Allocator{
		Provider: r.Provider.API, ProviderCreator: providerCreator,
		Releaser: releaser, ReleaseCreator: releaseCreator,
		Custody: coord, Namespace: DeviceNamespace,
		Capacity:      &capacity.Projector{Reader: r.Provider.API, Namespace: DeviceNamespace, Cleaning: capacity.Policies(r.Provider.API, DeviceNamespace), EarlierRuns: coord.CachedEarlierRuns},
		BootInterface: "primary", TargetDisks: []string{"disk-0"},
		Sites: sites,
	}
	if c.BootAddressClass != "" {
		// IPAM, aggregated by the provider project's Milo API, binds each claim
		// from the lab pool, which allocates only 192.168.77.100-199: the
		// static leases sit below .100, so a boot address is never one.
		r.Allocator.BootAddresses = &bootaddress.Claimer{Class: c.BootAddressClass, Scope: map[string]bootaddress.ScopeRef{"location": {APIGroup: "networking.datumapis.com", Kind: "Location", Name: Location}}}
	}
	return r, nil
}

func condition(kind string, status metav1.ConditionStatus, generation int64, reason string) metav1.Condition {
	return metav1.Condition{Type: kind, Status: status, ObservedGeneration: generation, Reason: reason, Message: "Local multi-plane acceptance; synthetic IAM, quota, catalog and networkless fixtures", LastTransitionTime: metav1.Now()}
}

func ensure(ctx context.Context, c client.Client, obj client.Object) error {
	before, _ := json.Marshal(obj)
	var want map[string]interface{}
	_ = json.Unmarshal(before, &want)
	err := c.Create(ctx, obj)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return err
	}
	after, _ := json.Marshal(obj)
	var got map[string]interface{}
	_ = json.Unmarshal(after, &got)
	w, _ := json.Marshal(want["spec"])
	g, _ := json.Marshal(got["spec"])
	if string(w) != string(g) || obj.GetDeletionTimestamp() != nil {
		return errors.New("existing fixture differs; refusing replacement")
	}
	return nil
}

// request is one consumer's Machine, resolved against the provider's
// published class and profile. Location is checked before anything else.
type request struct {
	project Project
	machine *fleet.Machine
	alloc   allocation.Request
}

func (r *Runner) request(ctx context.Context, index int) (*request, error) {
	p := r.Consumers[index]
	var m fleet.Machine
	var offered offerings.MachineOffering
	var localClass fleet.MachineClass
	var profile, localProfile fleet.MachineProfile
	objects := []struct {
		api client.Client
		key client.ObjectKey
		obj client.Object
	}{{p.API, client.ObjectKey{Namespace: Namespace, Name: "allocation"}, &m}, {r.Provider.API, client.ObjectKey{Name: "local-class"}, &offered}, {r.Provider.API, client.ObjectKey{Name: "local-profile"}, &profile}, {p.API, client.ObjectKey{Name: "local-class"}, &localClass}, {p.API, client.ObjectKey{Name: "local-profile"}, &localProfile}}
	for _, o := range objects {
		if err := o.api.Get(ctx, o.key, o.obj); err != nil {
			return nil, err
		}
	}
	if m.Spec.LocationRef.Name != Location || r.Config.Cell == "" || r.Hub != nil && r.Hub.Cell != r.Config.Cell {
		return nil, fmt.Errorf("%w: %q", ErrLocationNotServed, m.Spec.LocationRef.Name)
	}
	if localClass.Spec.Source.MachineOfferingRef.Name != offered.Name {
		return nil, errors.New("publication source mismatch")
	}
	if _, err := tenancy.Incarnation(ctx, r.publishers(), localClass.Spec.Source.PublisherRef, r.Provider.Identity.UID); err != nil {
		return nil, fmt.Errorf("publication source mismatch: %w", err)
	}
	consumer, err := r.Resolve(ctx, tenancy.Project(p.Identity.RouteName))
	if err != nil {
		return nil, err
	}
	return &request{project: p, machine: &m, alloc: allocation.Request{
		Machine: allocation.MachineOf(consumer, &m),
		Class:   &localClass, Offering: &offered, Profile: &profile, Location: m.Spec.LocationRef.Name,
		Authority:         fleet.AllocationAuthority{Principal: "local-fixture:" + p.Identity.RouteName, Decision: "local-fixture:" + m.Namespace + "/" + m.Name},
		MachineGeneration: m.Generation, RestartRequest: m.Spec.RestartRequest, PowerState: m.Spec.PowerState,
	}}, nil
}

// protect adds the finalizer that keeps the Machine until it is released.
func (q *request) protect(ctx context.Context) error {
	for _, f := range q.machine.Finalizers {
		if f == allocation.MachineFinalizer {
			return nil
		}
	}
	if q.machine.DeletionTimestamp != nil {
		return nil
	}
	q.machine.Finalizers = append(q.machine.Finalizers, allocation.MachineFinalizer)
	return q.project.API.Update(ctx, q.machine)
}

func (r *Runner) Allocate(ctx context.Context) error {
	a, err := r.request(ctx, 0)
	if err != nil {
		return err
	}
	b, err := r.request(ctx, 1)
	if err != nil {
		return err
	}
	if a.project.Identity.SameLifetime(b.project.Identity) {
		return errors.New("consumer control planes do not have distinct identities")
	}
	if err := r.verified(ctx); err != nil {
		return err
	}
	for _, q := range []*request{a, b} {
		if err := q.protect(ctx); err != nil {
			return err
		}
	}
	if _, err := r.Allocator.Allocate(ctx, a.alloc); err != nil {
		return err
	}
	if _, err := r.Allocator.Allocate(ctx, b.alloc); !errors.Is(err, allocation.ErrInsufficientCapacity) {
		return fmt.Errorf("contention must retain one winner: %v", err)
	}
	for index, q := range []*request{a, b} {
		phase, reason := "Bound", "AwaitingVerifiedInstallation"
		status := metav1.ConditionTrue
		if index == 1 {
			phase, reason, status = "Pending", "InsufficientCapacity", metav1.ConditionFalse
		}
		q.machine.Status.Phase = phase
		q.machine.Status.Conditions = []metav1.Condition{condition("Bound", status, q.machine.Generation, reason), condition("Ready", metav1.ConditionFalse, q.machine.Generation, reason)}
		if err := q.project.API.Status().Update(ctx, q.machine); err != nil {
			return err
		}
		if err := r.projectPower(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// verified waits for custody of the Device to exist, which needs the
// coordinator process.
func (r *Runner) verified(ctx context.Context) error {
	state := &ops.DeviceCustody{}
	if err := r.Provider.API.Get(ctx, client.ObjectKey{Namespace: DeviceNamespace, Name: Device}, state); err != nil {
		return fmt.Errorf("%w: custody: %v", errPending, err)
	}
	return nil
}

func (r *Runner) projectPower(ctx context.Context, q *request) error {
	return manager.ProjectPower(ctx, q.project.API, r.Provider.API, DeviceNamespace, q.alloc.Machine)
}

// ImageCatalog is the provider's image catalog in the provider project. Its
// authorizer is the fixture's: every creator may use a published image.
// This composition has no Milo IAM image-use check.
func ImageCatalog(provider client.Reader) *catalog.Catalog {
	return &catalog.Catalog{Provider: provider, Publisher: tenancy.Project("provider"), Namespace: DeviceNamespace,
		Authorize: func(context.Context, *fleet.Installation, *fleet.MachineImage, *fleet.MachineImage) error { return nil }}
}

// installation creates the consumer's DeviceInstallation once and returns
// it with the allocation.
func (r *Runner) installation(ctx context.Context, index int) (*request, *fleet.MachineAllocation, *fleet.Installation, *ops.DeviceInstallation, error) {
	return r.installationNamed(ctx, index, "debian-pxe")
}

// installationNamed creates the DeviceInstallation for one of the
// consumer's Installations once and returns it with the allocation.
func (r *Runner) installationNamed(ctx context.Context, index int, name string) (*request, *fleet.MachineAllocation, *fleet.Installation, *ops.DeviceInstallation, error) {
	q, err := r.request(ctx, index)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	current, err := r.Allocator.Get(ctx, q.alloc.Machine)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if current == nil || current.Status.Phase != fleet.AllocationActive {
		return nil, nil, nil, nil, errNoActiveAllocation
	}
	var install fleet.Installation
	if err := q.project.API.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &install); err != nil {
		return nil, nil, nil, nil, err
	}
	operation := &ops.DeviceInstallation{}
	key := client.ObjectKey{Namespace: DeviceNamespace, Name: custody.InstallationName(current.Name, string(install.UID))}
	if err := r.Provider.API.Get(ctx, key, operation); apierrors.IsNotFound(err) {
		previous := ""
		if ref := q.machine.Status.CurrentInstallationRef; ref != nil {
			previous = ref.Name
		}
		consumer, err := r.Resolve(ctx, tenancy.Project(q.project.Identity.RouteName))
		var image catalog.Image
		if err == nil {
			image, err = ImageCatalog(r.Provider.API).Resolve(ctx, consumer, &install)
		}
		if err == nil {
			operation, err = r.Allocator.Install(ctx, current, allocation.Installation{Installation: &install, Current: previous, Image: image})
		}
		if refusal := (*catalog.Refusal)(nil); errors.As(err, &refusal) {
			accepted := condition("Accepted", metav1.ConditionFalse, install.Generation, refusal.Reason)
			accepted.Message = refusal.Message
			meta.SetStatusCondition(&install.Status.Conditions, accepted)
			if serr := q.project.API.Status().Update(ctx, &install); serr != nil {
				return nil, nil, nil, nil, serr
			}
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
	} else if err != nil {
		return nil, nil, nil, nil, err
	}
	return q, current, &install, operation, nil
}

// ErrAdmittedUnknown reports that an installation is admitted and delivered
// but its result is still unknown. The admit-install phase expects it.
var ErrAdmittedUnknown = errors.New("installation admitted; its result remains unknown")

// AdmitInstall creates consumer A's installation and returns
// ErrAdmittedUnknown once custody admitted it and its handoff exists.
func (r *Runner) AdmitInstall(ctx context.Context) error { return r.admitIndex(ctx, 0) }

func (r *Runner) admitIndex(ctx context.Context, index int) error {
	_, _, _, operation, err := r.installation(ctx, index)
	if err != nil {
		return err
	}
	switch phase := operation.Status.Phase; {
	case phase == ops.PhaseSucceeded:
		return errors.New("the installation already completed; run before the cell dispatches")
	case phase.Ended():
		return fmt.Errorf("the installation ended %s: %s", phase, operation.Status.Reason)
	case phase == ops.PhasePending || phase == "":
		return fmt.Errorf("%w: the installation is %s", errPending, phase)
	}
	return ErrAdmittedUnknown
}

func (r *Runner) Install(ctx context.Context) error { return r.InstallIndex(ctx, 0) }

func (r *Runner) InstallIndex(ctx context.Context, index int) error {
	q, _, install, operation, err := r.installation(ctx, index)
	if err != nil {
		return err
	}
	switch phase := operation.Status.Phase; {
	case phase.Ended() && phase != ops.PhaseSucceeded:
		return fmt.Errorf("%w: the installation ended %s: %s", errTerminal, phase, operation.Status.Reason)
	case phase != ops.PhaseSucceeded:
		return fmt.Errorf("%w: the installation is %s", errPending, phase)
	}
	install.Status.Phase = "Ready"
	install.Status.ResolvedImage = allocation.ResolvedImage(operation)
	install.Status.Conditions = []metav1.Condition{condition("Ready", metav1.ConditionTrue, install.Generation, "LocalPXEVerifiedViaKarmada")}
	if err := q.project.API.Status().Update(ctx, install); err != nil {
		return err
	}
	m := q.machine
	m.Status.CurrentInstallationRef = &fleet.LocalReference{Name: install.Name}
	m.Status.Phase = "Ready"
	meta.SetStatusCondition(&m.Status.Conditions, condition("Ready", metav1.ConditionTrue, m.Generation, "LocalPXEVerifiedViaKarmada"))
	if err := q.project.API.Status().Update(ctx, m); err != nil {
		return err
	}
	return r.projectPower(ctx, q)
}

// errNoActiveAllocation means the consumer holds no active allocation, so
// the Metal provider installs nothing for it.
var errNoActiveAllocation = errors.New("the consumer has no active allocation")

// errTerminal marks an error that retrying cannot fix.
var errTerminal = errors.New("terminal")

// Terminal reports whether a phase must stop retrying.
func Terminal(err error) bool { return errors.Is(err, errTerminal) }

// Pending reports whether a phase is waiting for an effect.
func Pending(err error) bool { return errors.Is(err, errPending) }

func (r *Runner) Release(ctx context.Context) error       { return r.ReleaseIndex(ctx, 0) }
func (r *Runner) ReleaseSecond(ctx context.Context) error { return r.ReleaseIndex(ctx, 1) }

// ReleaseIndex advances the consumer's release one step; the phase repeats
// it until the allocation is Released, then publishes the Machine Released.
// The acceptance releases a Machine that still exists, as the consumer's
// release request; the management identity cannot delete Machines.
func (r *Runner) ReleaseIndex(ctx context.Context, index int) error {
	q, err := r.request(ctx, index)
	if err != nil {
		return err
	}
	released, err := r.Allocator.ReleaseMachine(ctx, q.alloc.Machine)
	if errors.Is(err, allocation.ErrWipeFailed) {
		return fmt.Errorf("%w: %v", errTerminal, err)
	}
	if err != nil || !released {
		return fmt.Errorf("%w: the release is not finished (%v)", errPending, err)
	}
	return publishRelease(ctx, q.project.API, q.machine)
}

// publishRelease runs only after the allocation is Released. Status is
// written first because a status response overwrites the in-memory object,
// including metadata, from the server; the finalizer is removed afterwards
// from that fresh copy so the removal is not silently reverted.
func publishRelease(ctx context.Context, api client.Client, m *fleet.Machine) error {
	// Retire the current installation before clearing the reference, so retries
	// can finish projection if either API write fails after cleanup.
	if ref := m.Status.CurrentInstallationRef; ref != nil {
		var install fleet.Installation
		err := api.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: ref.Name}, &install)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			install.Status.Phase = "Released"
			meta.SetStatusCondition(&install.Status.Conditions, condition("Ready", metav1.ConditionFalse, install.Generation, "Released"))
			if err := api.Status().Update(ctx, &install); err != nil {
				return err
			}
		}
	}
	m.Status.CurrentInstallationRef = nil
	m.Status.Phase = "Released"
	meta.SetStatusCondition(&m.Status.Conditions, condition("Bound", metav1.ConditionFalse, m.Generation, "Released"))
	meta.SetStatusCondition(&m.Status.Conditions, condition("Ready", metav1.ConditionFalse, m.Generation, "Released"))
	if err := api.Status().Update(ctx, m); err != nil {
		return err
	}
	retainedFinalizers := make([]string, 0, len(m.Finalizers))
	for _, f := range m.Finalizers {
		if f != allocation.MachineFinalizer {
			retainedFinalizers = append(retainedFinalizers, f)
		}
	}
	m.Finalizers = retainedFinalizers
	return api.Update(ctx, m)
}

func (r *Runner) Reuse(ctx context.Context) error {
	b, err := r.request(ctx, 1)
	if err != nil {
		return err
	}
	if _, err = r.Allocator.Allocate(ctx, b.alloc); err != nil {
		return err
	}
	// Public status follows the active allocation; readiness still requires
	// a verified installation for it.
	m := b.machine
	m.Status.Phase = "Bound"
	meta.SetStatusCondition(&m.Status.Conditions, condition("Bound", metav1.ConditionTrue, m.Generation, "AwaitingVerifiedInstallation"))
	meta.SetStatusCondition(&m.Status.Conditions, condition("Ready", metav1.ConditionFalse, m.Generation, "AwaitingVerifiedInstallation"))
	if err := r.Consumers[1].API.Status().Update(ctx, m); err != nil {
		return err
	}
	return r.projectPower(ctx, b)
}

func ReadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	return c, err
}

// Resolve resolves a consumer project of the lab to its recorded identity
// and API.
func (r *Runner) Resolve(_ context.Context, ref fleet.TypedReference) (tenancy.Consumer, error) {
	if err := tenancy.Supported(ref); err != nil {
		return tenancy.Consumer{}, err
	}
	for _, p := range r.Consumers {
		if ref.Kind == tenancy.ProjectKind && p.Identity.RouteName == ref.Name {
			return tenancy.Consumer{Ref: ref, UID: p.Identity.UID, Client: p.API}, nil
		}
	}
	return tenancy.Consumer{}, fmt.Errorf("%w: project %s is not a lab consumer", tenancy.ErrConsumerGone, ref.Name)
}

// publishers resolves the lab's one provider project.
func (r *Runner) publishers() tenancy.Resolver {
	return tenancy.Fixed(tenancy.Consumer{Ref: tenancy.Project(r.Provider.Identity.RouteName), UID: r.Provider.Identity.UID, Client: r.Provider.API})
}
