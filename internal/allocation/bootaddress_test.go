package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
)

// ipam binds each IPAM claim as it is created, as IPAM's API does, and
// records the names created, in order.
type ipam struct {
	client.Client
	mu      sync.Mutex
	next    int
	creates []string
}

func (c *ipam) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if err := c.Client.Create(ctx, object, options...); err != nil {
		return err
	}
	c.mu.Lock()
	c.creates = append(c.creates, object.GetName())
	c.next++
	n := c.next
	c.mu.Unlock()
	claim, ok := object.(*unstructured.Unstructured)
	if !ok || claim.GroupVersionKind() != bootaddress.GVK {
		return nil
	}
	claim.Object["status"] = map[string]any{"phase": "Bound", "address": fmt.Sprintf("198.51.100.%d", 10+n)}
	return c.Client.Status().Update(ctx, claim)
}

// writer is one requester's client: it may delete only the claims of its
// own operation kind.
type writer struct {
	client.Client
	kind string
}

func (w writer) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	if claim, ok := object.(*unstructured.Unstructured); ok && claim.GroupVersionKind() == bootaddress.GVK && claim.GetLabels()[bootaddress.KindLabel] != w.kind {
		return fmt.Errorf("the %s requester deleted a %s claim", w.kind, claim.GetLabels()[bootaddress.KindLabel])
	}
	return w.Client.Delete(ctx, object, options...)
}

func (c *ipam) created() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.creates...)
}

// syncedSite is a simulated site whose DHCP Fleet synchronizes: it requires
// a boot address, then runs the simulator's worker on the rest.
type syncedSite struct{ inner site.Kind }

// WipeCapability is what the wrapped worker erases, so the site still
// reports its release wipe.
func (k syncedSite) WipeCapability() custody.WipeCapability {
	if capable, ok := k.inner.(site.WipeCapable); ok {
		return capable.WipeCapability()
	}
	return custody.WipeCapability{}
}

func (k syncedSite) strip(work *site.Work) (*site.Work, bool) {
	var inputs map[string]json.RawMessage
	if json.Unmarshal(work.Inputs, &inputs) != nil || inputs["bootNetwork"] == nil {
		return nil, false
	}
	delete(inputs, "bootNetwork")
	copied := *work
	copied.Inputs, _ = json.Marshal(inputs)
	return &copied, true
}

func (k syncedSite) Check(ctx context.Context, work *site.Work) *custody.Refusal {
	stripped, ok := k.strip(work)
	if !ok {
		return &custody.Refusal{Reason: custody.ReasonBootNetworkRequired, Message: "a synchronized site needs a boot address"}
	}
	return k.inner.Check(ctx, stripped)
}

func (k syncedSite) Run(ctx context.Context, work *site.Work) (any, error) {
	stripped, _ := k.strip(work)
	return k.inner.Run(ctx, stripped)
}

// TestTheDefaultAllocatorClaimsNoBootAddress keeps boot addresses off by
// default: an allocator with no boot address source installs and releases
// with no boot network input, and never creates an IPAM claim or an NSO boot
// attachment claim.
func TestTheDefaultAllocatorClaimsNoBootAddress(t *testing.T) {
	e := startEnvWith(t, nsoBootCRDs(t)...)
	if e.allocator.BootAddresses != nil {
		t.Fatal("the test allocator has a boot address claimer")
	}
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	operation, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	if operation.Spec.BootNetwork != nil {
		t.Fatalf("installation boot network = %+v, want none", operation.Spec.BootNetwork)
	}
	e.until("the installation succeeds", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		if operation.Status.Phase.Ended() && operation.Status.Phase != ops.PhaseSucceeded {
			t.Fatalf("installation ended %s: %s", operation.Status.Phase, operation.Status.Message)
		}
		return operation.Status.Phase == ops.PhaseSucceeded
	})
	e.release(allocation, machine(1))
	if allocation.Status.Wipe == nil {
		t.Fatal("release did not wipe")
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: allocation.Status.Wipe.Name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Spec.BootNetwork != nil {
		t.Fatalf("wipe boot network = %+v, want none", wipe.Spec.BootNetwork)
	}
	claims := &unstructured.UnstructuredList{}
	claims.SetGroupVersionKind(bootaddress.GVK.GroupVersion().WithKind(bootaddress.GVK.Kind + "List"))
	if err := e.admin.List(e.ctx, claims); err != nil || len(claims.Items) != 0 {
		t.Fatalf("IPAM claims = %d, %v, want none", len(claims.Items), err)
	}
	// Nor does it attach a boot NIC through NSO.
	var attachments networkingv1.NetworkInterfaceClaimList
	if err := e.admin.List(e.ctx, &attachments); err != nil || len(attachments.Items) != 0 {
		t.Fatalf("NSO interface claims = %d, %v, want none", len(attachments.Items), err)
	}
}

// TestAReleaseWipesOnlyWhereTheSiteOffersNetworkBoot releases a server at a
// site that offers only virtual media. A wipe network-boots, its only
// method, so release makes no wipe and claims no boot address there, even
// with a boot address source configured, and says why.
func TestAReleaseWipesOnlyWhereTheSiteOffersNetworkBoot(t *testing.T) {
	e := startEnv(t)
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	e.allocator.Sites = offering{Sites: e.allocator.Sites, methods: []custody.OfferedMethod{{Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}}}
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	// Release begins, closes the gates before cleaning, then stops at the
	// wipe.
	var last error
	for range 20 {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
			t.Fatal(err)
		}
		released, err := e.allocator.Release(e.ctx, allocation, machine(1))
		if released {
			t.Fatal("the allocation was released without a wipe")
		}
		if last = err; last != nil {
			break
		}
	}
	if !errors.Is(last, ErrNoWipeMethod) {
		t.Fatalf("release = %v, want %v", last, ErrNoWipeMethod)
	}
	e.requireStopped(allocation, custody.ReasonNoWipeMethod, "network boot")
	// Nor while the site has not reported what it offers.
	reported := e.allocator.Sites.(offering).Sites
	e.allocator.Sites = undeclared{e.allocator.Sites}
	if released, err := e.allocator.Release(e.ctx, allocation, machine(1)); released || !errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("release with no declaration = %v, %v, want %v", released, err, ErrDeliveryUnknown)
	}
	if allocation.Status.Wipe != nil {
		t.Fatalf("release recorded wipe %+v", allocation.Status.Wipe)
	}
	var wipes ops.DeviceWipeList
	if err := e.admin.List(e.ctx, &wipes); err != nil || len(wipes.Items) != 0 {
		t.Fatalf("wipes = %d, %v, want none", len(wipes.Items), err)
	}
	for _, name := range recorder.created() {
		if name != allocation.Name {
			t.Fatalf("release created %s; it may create nothing", name)
		}
	}
	// The release goes on once the site offers network boot.
	e.requireStopped(allocation, custody.ReasonNoWipeMethod, "network boot")
	e.allocator.Sites, e.allocator.BootAddresses = reported, nil
	e.release(allocation, machine(1))
	e.requireStopped(allocation, "", "")
}

// TestBootAddressesFollowTheirOperations claims each installation's and
// wipe's boot address before the operation exists, carries it into the
// admitted inputs, and releases a claim only once its operation ended and
// is not held.
func TestBootAddressesFollowTheirOperations(t *testing.T) {
	e := startEnv(t)
	e.runner.Kinds["DeviceInstallation"] = syncedSite{simwork.Installation{}}
	e.runner.Kinds["DeviceWipe"] = syncedSite{simwork.Wipe{}}
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	device := e.server(1)

	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	operation, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	network := operation.Spec.BootNetwork
	if network == nil || network.AddressClaim.Name != bootaddress.ClaimName(operation.Name) || network.Address == "" {
		t.Fatalf("boot network = %+v", network)
	}
	creates := recorder.created()
	if len(creates) != 3 || creates[0] != allocation.Name || creates[1] != network.AddressClaim.Name || creates[2] != operation.Name {
		t.Fatalf("creates = %v, want the claim before the operation", creates)
	}
	e.until("the installation succeeds", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		if operation.Status.Phase.Ended() && operation.Status.Phase != ops.PhaseSucceeded {
			t.Fatalf("installation ended %s: %s", operation.Status.Phase, operation.Status.Message)
		}
		return operation.Status.Phase == ops.PhaseSucceeded
	})
	if state := e.custody(device.Name); state.Spec.LastResult == nil || state.Spec.LastResult.Name != operation.Name {
		t.Fatalf("custody = %+v", state.Spec)
	}
	// Asking again returns the existing operation and claims nothing new.
	if _, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")}); err != nil || len(recorder.created()) != 3 {
		t.Fatalf("repeat install: %v, creates %v", err, recorder.created())
	}

	claims := e.allocator.installClaims()
	// A claim for an operation not yet created stays: its requester may
	// still create the operation.
	if _, err := claims.Claim(e.ctx, allocation.Name, allocation.Name+"-install-pending"); err != nil {
		t.Fatal(err)
	}
	remaining := func() []string {
		t.Helper()
		names, err := claims.Operations(e.ctx, allocation.Name)
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	if none, err := e.allocator.releaseBootAddresses(e.ctx, allocation, false); err != nil || none {
		t.Fatalf("release of ended operations: none=%v %v", none, err)
	}
	if names := remaining(); len(names) != 1 || names[0] != allocation.Name+"-install-pending" {
		t.Fatalf("remaining = %v, want only the uncreated operation's claim", names)
	}

	e.release(allocation, machine(1))
	if allocation.Status.Wipe == nil {
		t.Fatal("release did not wipe")
	}
	wipe := &ops.DeviceWipe{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: allocation.Status.Wipe.Name}, wipe); err != nil {
		t.Fatal(err)
	}
	if wipe.Spec.BootNetwork == nil || wipe.Spec.BootInterface != "primary" || wipe.Spec.BootNetwork.Address == network.Address {
		t.Fatalf("wipe boot network = %+v on %q, want its own address", wipe.Spec.BootNetwork, wipe.Spec.BootInterface)
	}
	for _, claimer := range []bootaddress.Source{claims, e.allocator.wipeClaims()} {
		if remaining, err := claimer.Operations(e.ctx, allocation.Name); err != nil || len(remaining) != 0 {
			t.Fatalf("claims left after release: %v, %v", remaining, err)
		}
	}
	if allocation.Status.Phase != fleetv1.AllocationReleased {
		t.Fatalf("phase = %s", allocation.Status.Phase)
	}
}

// exhausted refuses every IPAM claim as IPAM does when its pool is full.
type exhausted struct{ client.Client }

func (c exhausted) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	if claim, ok := object.(*unstructured.Unstructured); ok && claim.GroupVersionKind() == bootaddress.GVK {
		return &apierrors.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: http.StatusInsufficientStorage, Reason: "InsufficientStorage",
			Details: &metav1.StatusDetails{Name: "lab-provisioning", Causes: []metav1.StatusCause{{Type: "Exhausted"}}},
		}}
	}
	return c.Client.Create(ctx, object, options...)
}

// TestAnExhaustedPoolSendsNothing refuses the installation with IPAM's
// reason and creates no operation, so nothing reaches the site.
func TestAnExhaustedPoolSendsNothing(t *testing.T) {
	e := startEnv(t)
	e.allocator.Provider = exhausted{e.admin}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	installation := e.installation(1, "debian-12", "")
	if _, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: installation}); !errors.Is(err, bootaddress.ErrExhausted) || !strings.Contains(err.Error(), "lab-provisioning") {
		t.Fatalf("install with a full pool: %v", err)
	}
	operations := &ops.DeviceInstallationList{}
	if err := e.admin.List(e.ctx, operations, client.InNamespace(e.allocator.Namespace)); err != nil || len(operations.Items) != 0 {
		t.Fatalf("operations = %d, %v", len(operations.Items), err)
	}
}

// TestAVirtualMediaInstallRecordsTheMachinesAddress claims the Machine's
// address for a virtual media install from the same source as a boot
// address, before the operation exists, and records it as the address its
// report must come from; with no such source, no installation is created.
func TestAVirtualMediaInstallRecordsTheMachinesAddress(t *testing.T) {
	e := startEnv(t)
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.Sites = offering{Sites: e.allocator.Sites, methods: []custody.OfferedMethod{{Method: ops.DeliveryVirtualMedia, Addresses: ops.AddressesDataNetwork, MediaService: "https://192.0.2.10:8443"}}}
	device := e.server(1)
	e.until("staff record the server as qualified for virtual media", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		device.Annotations = map[string]string{custody.QualifiedMethodsAnnotation: "VirtualMedia"}
		return e.admin.Update(e.ctx, device) == nil
	})
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")}); !errors.Is(err, ErrNoReportAddress) {
		t.Fatalf("an install with no address source = %v", err)
	}
	name := custody.InstallationName(allocation.Name, uid(701))
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ops.DeviceInstallation{}); !apierrors.IsNotFound(err) {
		t.Fatalf("an installation was created without a report address: %v", err)
	}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "data"}
	operation, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	report := operation.Spec.Delivery.ReportAddress
	if operation.Spec.BootNetwork != nil || report == nil || report.AddressClaim.Name != bootaddress.ClaimName(operation.Name) || report.Address == "" {
		t.Fatalf("boot network %+v, report address %+v", operation.Spec.BootNetwork, report)
	}
	if creates := recorder.created(); len(creates) < 2 || creates[len(creates)-2] != report.AddressClaim.Name || creates[len(creates)-1] != operation.Name {
		t.Fatalf("creates = %v, want the claim before the operation", creates)
	}
}

// unwithdrawnSite is a site whose installation published its boot
// reservation and then could not confirm DHCP withdrew it.
type unwithdrawnSite struct{ site.Kind }

func (unwithdrawnSite) Run(context.Context, *site.Work) (any, error) {
	return nil, errors.New("DHCP has not reported the boot reservation withdrawn")
}

// TestAnUnconfirmedWithdrawalKeepsItsBootClaims fails an installation after
// its reservation was published. A DHCP instance may still serve the
// address, so the release keeps the installation's claim. The wipe's
// success proves every earlier reservation withdrawn, and only then is the
// claim released.
func TestAnUnconfirmedWithdrawalKeepsItsBootClaims(t *testing.T) {
	e := startEnv(t)
	e.runner.Kinds["DeviceInstallation"] = unwithdrawnSite{syncedSite{simwork.Installation{}}}
	e.runner.Kinds["DeviceWipe"] = syncedSite{simwork.Wipe{}}
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	operation, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	e.until("the installation fails", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		return operation.Status.Phase.Ended()
	})
	if operation.Status.Phase != ops.PhaseFailed || !custody.Unproven(operation.Status) {
		t.Fatalf("installation ended %s (%s), want an unproven failure", operation.Status.Phase, operation.Status.Reason)
	}
	claims := e.allocator.installClaims()
	for range 2 {
		if none, err := e.allocator.releaseBootAddresses(e.ctx, allocation, false); err != nil || none {
			t.Fatalf("release with the withdrawal unconfirmed: none=%v %v", none, err)
		}
		if names, err := claims.Operations(e.ctx, allocation.Name); err != nil || len(names) != 1 || names[0] != operation.Name {
			t.Fatalf("claims = %v, %v, want the failed installation's claim kept", names, err)
		}
	}
	e.release(allocation, machine(1))
	for _, claimer := range []bootaddress.Source{claims, e.allocator.wipeClaims()} {
		if remaining, err := claimer.Operations(e.ctx, allocation.Name); err != nil || len(remaining) != 0 {
			t.Fatalf("claims left after the wipe confirmed the withdrawal: %v, %v", remaining, err)
		}
	}
	if allocation.Status.Phase != fleetv1.AllocationReleased {
		t.Fatalf("phase = %s", allocation.Status.Phase)
	}
}
