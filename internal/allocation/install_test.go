package allocation

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
)

type installTestSite struct{ offering }

func (installTestSite) Serving(*inventory.Device) []string { return []string{"test-site"} }

// TestAnInstallationNameHeldByAnotherOperationIsAConflict: Install returns
// an operation that already holds the Installation's name only if it is
// this request's. One for another Device incarnation, or one that disagrees
// on whether bootstrap data was admitted, is a conflict, whether Install
// finds it first or loses the create race to it.
func TestAnInstallationNameHeldByAnotherOperationIsAConflict(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sites := installTestSite{offering{methods: custody.NetworkBootOnly}}
	meta := metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}
	provider := func() *fake.ClientBuilder {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&inventory.Device{ObjectMeta: meta}, &ops.DeviceCustody{ObjectMeta: meta})
	}
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	allocation := &fleetv1.MachineAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Labels: map[string]string{fleetv1.LabelDeviceUID: "device-1"}},
		Spec: fleetv1.MachineAllocationSpec{
			DeviceRef:     fleetv1.AllocatedDeviceReference{Name: "server-example-001"},
			Hardware:      fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64"}, Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}},
			BootInterface: "primary",
			TargetDisks:   []string{"disk-0"},
		},
		Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive},
	}
	request := func(bootstrap bool) Installation {
		installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Name: "example-os", Namespace: "default", UID: "installation-1"}, Spec: fleetv1.InstallationSpec{ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
		resolved := image()
		resolved.Definition.BootstrapFormats = []string{fleetv1.BootstrapNoCloud}
		r := Installation{Installation: installation, Image: resolved}
		if bootstrap {
			installation.Spec.BootstrapConfigRef = &fleetv1.LocalReference{Name: "example-bootstrap"}
			r.Bootstrap = &sealed.Payload{SSHAuthorizedKeys: "ssh-ed25519 AAAAExampleOnly"}
		}
		return r
	}
	// admitted is the operation Install writes for a request into an empty
	// provider project.
	admitted := func(bootstrap bool) *ops.DeviceInstallation {
		a := &Allocator{Provider: provider().Build(), Namespace: "default", Sites: sites}
		operation, err := a.Install(context.Background(), allocation, request(bootstrap))
		if err != nil {
			t.Fatal(err)
		}
		operation.ResourceVersion = ""
		return operation
	}
	for name, test := range map[string]struct {
		change    func(*ops.DeviceInstallation)
		held      bool
		bootstrap bool
		ok        bool
	}{
		"this request's operation":                 {change: func(*ops.DeviceInstallation) {}, ok: true},
		"this request's operation with bootstrap":  {held: true, bootstrap: true, change: func(*ops.DeviceInstallation) {}, ok: true},
		"another Device incarnation":               {change: func(o *ops.DeviceInstallation) { o.Labels[ops.LabelDeviceUID] = "device-0" }},
		"another Installation incarnation":         {change: func(o *ops.DeviceInstallation) { o.Labels[ops.LabelInstallationUID] = "installation-0" }},
		"other inputs":                             {change: func(o *ops.DeviceInstallation) { o.Spec.TargetDisks = []string{"disk-1"} }},
		"bootstrap data the request does not have": {held: true, change: func(*ops.DeviceInstallation) {}},
		"no bootstrap data where the request has":  {bootstrap: true, change: func(*ops.DeviceInstallation) {}},
	} {
		for _, race := range []bool{false, true} {
			label := name + ", found first"
			if race {
				label = name + ", after a lost create race"
			}
			t.Run(label, func(t *testing.T) {
				existing := admitted(test.held)
				test.change(existing)
				// A lost race: the first read finds nothing, and the
				// create then meets the other admission's operation.
				hidden := race
				c := provider().WithObjects(existing).WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
						if _, ok := object.(*ops.DeviceInstallation); ok && hidden {
							hidden = false
							return apierrors.NewNotFound(ops.GroupVersion.WithResource("deviceinstallations").GroupResource(), key.Name)
						}
						return c.Get(ctx, key, object, opts...)
					},
				}).Build()
				a := &Allocator{Provider: c, Namespace: "default", Sites: sites}
				operation, err := a.Install(context.Background(), allocation, request(test.bootstrap))
				if test.ok {
					if err != nil || operation == nil || operation.Name != existing.Name {
						t.Fatalf("operation = %v, %v", operation, err)
					}
					return
				}
				if !errors.Is(err, ErrConflict) || operation != nil {
					t.Fatalf("operation = %v, err = %v; want a conflict", operation, err)
				}
				if hidden {
					t.Fatal("the race was not exercised")
				}
			})
		}
	}
}

// TestInstallChecksWhatTheServerRuns gives Install a Machine's current
// installation that is behind what the operations show.
func TestInstallChecksWhatTheServerRuns(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	meta := metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}
	allocation := &fleetv1.MachineAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Labels: map[string]string{fleetv1.LabelDeviceUID: "device-1"}},
		Spec: fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: meta.Name}, BootInterface: "primary", TargetDisks: []string{"disk-0"},
			Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64"}, Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}}},
		Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive},
	}
	for name, test := range map[string]struct {
		phase            ops.Phase
		expects, current string
		want             error
	}{
		"another finished since the Machine was read": {ops.PhaseSucceeded, "", "", ErrPredecessor},
		"it names the one that finished":              {ops.PhaseSucceeded, "ran", "ran", nil},
		"another has not ended":                       {ops.PhaseVerifying, "", "", ErrInstalling},
		"another failed before admission":             {ops.PhaseFailed, "", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			ran := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-example-install-ran", Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "device-1"}, Annotations: map[string]string{ops.AnnotationInstallationName: "ran"}}, Status: ops.OperationStatus{Phase: test.phase}}
			ran.Spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation.Name}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&inventory.Device{ObjectMeta: meta}, &ops.DeviceCustody{ObjectMeta: meta}, ran).Build()
			installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Name: "next", Namespace: "default", UID: "installation-2"}, Spec: fleetv1.InstallationSpec{ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
			if test.expects != "" {
				installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: test.expects}
			}
			a := &Allocator{Provider: c, Namespace: "default", Sites: installTestSite{offering{methods: custody.NetworkBootOnly}}}
			if _, err := a.Install(context.Background(), allocation, Installation{Installation: installation, Current: test.current, Image: image()}); !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
		})
	}
}

// TestInstallOverAnExistingWorkload covers what each expectedPredecessor may
// do on an adopted server and on any other. An adopted one needs
// ExistingWorkload until an installation has succeeded on it, which then has to
// be named. An operation that exists is returned whatever the request says.
func TestInstallOverAnExistingWorkload(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	meta := metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}
	none, over := fleetv1.InstallationPredecessor{Type: "None"}, fleetv1.InstallationPredecessor{Type: fleetv1.PredecessorExistingWorkload}
	named := fleetv1.InstallationPredecessor{Type: "Installation", Name: "ran"}
	const same = "installation-2"
	for name, test := range map[string]struct {
		adopted bool
		// ran is the phase of an earlier admitted installation, if any, made
		// for the Installation with the UID, and recorded with its name unless
		// unnamed.
		ran     ops.Phase
		uid     string
		unnamed bool
		current string
		expects fleetv1.InstallationPredecessor
		want    error
	}{
		"adopted, None":                                 {adopted: true, expects: none, want: ErrWorkloadNotAcknowledged},
		"adopted, ExistingWorkload":                     {adopted: true, expects: over},
		"adopted, None after a failure":                 {adopted: true, ran: ops.PhaseFailed, expects: none, want: ErrWorkloadNotAcknowledged},
		"adopted, ExistingWorkload after a failure":     {adopted: true, ran: ops.PhaseFailed, expects: over},
		"adopted, None after a success":                 {adopted: true, ran: ops.PhaseSucceeded, current: "ran", expects: none, want: ErrPredecessor},
		"adopted, ExistingWorkload after a success":     {adopted: true, ran: ops.PhaseSucceeded, current: "ran", expects: over, want: ErrPredecessor},
		"adopted, the success is named":                 {adopted: true, ran: ops.PhaseSucceeded, current: "ran", expects: named},
		"adopted, ExistingWorkload, stale Machine":      {adopted: true, ran: ops.PhaseSucceeded, expects: over, want: ErrPredecessor},
		"adopted, ExistingWorkload, nameless success":   {adopted: true, ran: ops.PhaseSucceeded, unnamed: true, expects: over, want: ErrPredecessor},
		"adopted, None, nameless success":               {adopted: true, ran: ops.PhaseSucceeded, unnamed: true, expects: none},
		"not adopted, None, nameless success":           {ran: ops.PhaseSucceeded, unnamed: true, expects: none},
		"not adopted, None after a failure":             {ran: ops.PhaseFailed, expects: none},
		"not adopted, None, stale Machine":              {ran: ops.PhaseSucceeded, expects: none, want: ErrPredecessor},
		"adopted, None whose operation exists":          {adopted: true, ran: ops.PhasePending, uid: same, expects: none},
		"adopted, ExistingWorkload while another runs":  {adopted: true, ran: ops.PhaseVerifying, expects: over, want: ErrInstalling},
		"not adopted, None":                             {expects: none},
		"not adopted, ExistingWorkload":                 {expects: over},
		"not adopted, ExistingWorkload after a success": {ran: ops.PhaseSucceeded, current: "ran", expects: over, want: ErrPredecessor},
	} {
		t.Run(name, func(t *testing.T) {
			allocation := &fleetv1.MachineAllocation{
				ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Labels: map[string]string{fleetv1.LabelDeviceUID: "device-1"}},
				Spec: fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: meta.Name}, BootInterface: "primary", TargetDisks: []string{"disk-0"},
					Hardware: fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64"}, Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}}},
				Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive, InstallationsSeenAfterBind: &[]string{}},
			}
			if test.adopted {
				allocation.Spec.Adoption = &fleetv1.MachineAdoption{}
			}
			request := Installation{Current: test.current, Image: image(), Installation: &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Name: "next", Namespace: "default", UID: same}, Spec: fleetv1.InstallationSpec{ExpectedPredecessor: test.expects}}}
			objects := []client.Object{&inventory.Device{ObjectMeta: meta}, &ops.DeviceCustody{ObjectMeta: meta}}
			build := func() *Allocator {
				return &Allocator{Provider: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Namespace: "default", Sites: installTestSite{offering{methods: custody.NetworkBootOnly}}}
			}
			if test.ran != "" {
				earlier := request
				earlier.Current = ""
				earlier.Installation = overWorkload(request.Installation.DeepCopyObject().(*fleetv1.Installation))
				if test.uid == "" {
					earlier.Installation.Name, earlier.Installation.UID = "ran", "installation-1"
				}
				ran, err := build().Install(context.Background(), allocation, earlier)
				if err != nil {
					t.Fatal(err)
				}
				ran.ResourceVersion = ""
				admitted := metav1.Now()
				ran.Status = ops.OperationStatus{Phase: test.ran, AdmittedAt: &admitted}
				if test.unnamed {
					delete(ran.Annotations, ops.AnnotationInstallationName)
				}
				objects = append(objects, ran)
			}
			if operation, err := build().Install(context.Background(), allocation, request); !errors.Is(err, test.want) || (operation == nil) != (test.want != nil) {
				t.Fatalf("operation = %v, err = %v, want %v", operation, err, test.want)
			}
		})
	}
}

// An installation records its Machine's name as the hostname, and none when
// the installer could not write that name. One created before installations
// recorded a hostname is still the same installation.
func TestInstallRecordsTheMachineNameAsHostname(t *testing.T) {
	for name, want := range map[string]string{
		"worker-1":                        "worker-1",
		"worker-1.pool-a":                 "worker-1.pool-a",
		strings.Repeat("a", 64):           "",
		"pool." + strings.Repeat("a", 64): "",
		"":                                "",
	} {
		if got := machineHostname(name); got != want {
			t.Errorf("hostname of Machine %q = %q; want %q", name, got, want)
		}
	}

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	meta := metav1.ObjectMeta{Name: "server-example-001", Namespace: "default"}
	provider := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&inventory.Device{ObjectMeta: meta}, &ops.DeviceCustody{ObjectMeta: meta}).Build()
	a := &Allocator{Provider: provider, Namespace: "default", Sites: installTestSite{offering{methods: custody.NetworkBootOnly}}}
	allocation := &fleetv1.MachineAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Labels: map[string]string{fleetv1.LabelDeviceUID: "device-1"}},
		Spec: fleetv1.MachineAllocationSpec{
			MachineRef:    fleetv1.AllocatedMachineReference{Namespace: "default", Name: "worker-1"},
			DeviceRef:     fleetv1.AllocatedDeviceReference{Name: meta.Name},
			Hardware:      fleetv1.Hardware{CPU: fleetv1.HardwareCPU{Architecture: "amd64"}, Firmware: &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}},
			BootInterface: "primary",
			TargetDisks:   []string{"disk-0"},
		},
		Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive},
	}
	request := Installation{Image: image(), Installation: &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Name: "example-os", Namespace: "default", UID: "installation-1"}, Spec: fleetv1.InstallationSpec{ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}}
	operation, err := a.Install(context.Background(), allocation, request)
	if err != nil || operation.Spec.Hostname != "worker-1" {
		t.Fatalf("installation = %+v, %v", operation, err)
	}
	operation.Spec.Hostname = "another"
	if err := provider.Update(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Install(context.Background(), allocation, request); !errors.Is(err, ErrConflict) {
		t.Fatalf("replay over another hostname: %v", err)
	}
	operation.Spec.Hostname = ""
	if err := provider.Update(context.Background(), operation); err != nil {
		t.Fatal(err)
	}
	if again, err := a.Install(context.Background(), allocation, request); err != nil || again.Name != operation.Name {
		t.Fatalf("replay over an installation with no hostname: %v", err)
	}
}
