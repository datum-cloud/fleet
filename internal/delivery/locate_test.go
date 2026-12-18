package delivery

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func placedDevice(name, claim string) inventory.Device {
	return inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("uid-" + name)}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: claim}}}
}

func claimIn(name string, placement inventory.Placement) *inventory.DeviceClaim {
	return &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: inventory.DeviceClaimSpec{Placement: placement}}
}

func facility(name string) *inventory.Facility {
	return &inventory.Facility{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
}

func inventoryReader(t *testing.T, objects ...client.Object) client.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestFacilitySitesServeTheDevicesInstalledThere(t *testing.T) {
	inventoryObjects := []client.Object{
		facility("facility-a"),
		facility("facility-b"),
		claimIn("slot-ghost", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-ghost"}}),
		claimIn("slot-ghost-rack", inventory.Placement{Scope: "RackMembership", RackRef: &inventory.LocalReference{Name: "rack-ghost"}}),
		&inventory.Rack{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rack-ghost"}, Spec: inventory.RackSpec{FacilityRef: inventory.LocalReference{Name: "facility-ghost"}}},
		claimIn("slot-a", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-a"}}),
		claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}),
		claimIn("slot-b-rack", inventory.Placement{Scope: "RackMembership", RackRef: &inventory.LocalReference{Name: "rack-b"}}),
		claimIn("slot-lost-rack", inventory.Placement{Scope: "RackMembership", RackRef: &inventory.LocalReference{Name: "rack-absent"}}),
		&inventory.Rack{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rack-b"}, Spec: inventory.RackSpec{FacilityRef: inventory.LocalReference{Name: "facility-b"}}},
	}
	for name, test := range map[string]struct {
		device     inventory.Device
		facilities map[string]string
		named      map[string]string
		locate     bool
		want       []string
		failed     bool
	}{
		"no facility site keeps the default":                                     {device: placedDevice("server-1", "slot-b"), want: []string{"site-a"}},
		"a Device in another facility stays with the default":                    {device: placedDevice("server-1", "slot-a"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-a"}},
		"a Device in the facility goes to its site":                              {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-b"}},
		"a Device racked in the facility goes to its site":                       {device: placedDevice("server-1", "slot-b-rack"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-b"}},
		"a Device not yet located is served by none":                             {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}},
		"a Device with no claim is served by none":                               {device: placedDevice("server-1", "slot-absent"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, failed: true},
		"a Device in an unknown rack is served by none":                          {device: placedDevice("server-1", "slot-lost-rack"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, failed: true},
		"a Device named by one site and placed at another is served by none":     {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, named: map[string]string{"server-1": "site-a"}, locate: true, failed: true},
		"a Device in a served facility that does not exist is served by none":    {device: placedDevice("server-1", "slot-ghost"), facilities: map[string]string{"facility-ghost": "site-b"}, locate: true, failed: true},
		"a Device in an unserved facility that does not exist is served by none": {device: placedDevice("server-1", "slot-ghost"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, failed: true},
		"a Device racked in a facility that does not exist is served by none":    {device: placedDevice("server-1", "slot-ghost-rack"), facilities: map[string]string{"facility-ghost": "site-b"}, locate: true, failed: true},
		"a Device named by the site of its facility goes to it":                  {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, named: map[string]string{"server-1": "site-b"}, locate: true, want: []string{"site-b"}},
	} {
		t.Run(name, func(t *testing.T) {
			sites := NewSites()
			if err := sites.AttachDefault("site-a", siteWith{}); err != nil {
				t.Fatal(err)
			}
			if err := sites.Attach("site-b", siteWith{}); err != nil {
				t.Fatal(err)
			}
			for facility, cell := range test.facilities {
				if err := sites.ServeFacility(facility, cell); err != nil {
					t.Fatal(err)
				}
			}
			for device, cell := range test.named {
				if err := sites.Route(device, cell); err != nil {
					t.Fatal(err)
				}
			}
			if test.locate {
				err := sites.Locate(context.Background(), inventoryReader(t, inventoryObjects...), []inventory.Device{test.device})
				if (err != nil) != test.failed {
					t.Fatalf("locate error = %v, want failure %v", err, test.failed)
				}
			}
			if got := sites.Serving(&test.device); !slices.Equal(got, test.want) {
				t.Fatalf("served by %v, want %v", got, test.want)
			}
		})
	}
}

func TestAFacilityIsServedByOneSite(t *testing.T) {
	sites := NewSites()
	for _, cell := range []string{"site-b", "site-c"} {
		if err := sites.Attach(cell, siteWith{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := sites.ServeFacility("facility-b", "site-b"); err != nil {
		t.Fatal(err)
	}
	if err := sites.ServeFacility("facility-b", "site-c"); err == nil {
		t.Fatal("a facility gained a second site")
	}
	if err := sites.ServeFacility("facility-c", "absent"); err == nil {
		t.Fatal("a facility was routed to a site that is not attached")
	}
}

func TestDevicesRegisteredLaterFollowTheirFacility(t *testing.T) {
	sites := NewSites()
	if err := sites.AttachDefault("site-a", siteWith{}); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("site-b", siteWith{}); err != nil {
		t.Fatal(err)
	}
	if err := sites.ServeFacility("facility-b", "site-b"); err != nil {
		t.Fatal(err)
	}
	reader := inventoryReader(t, facility("facility-b"), claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}))
	first, later := placedDevice("server-1", "slot-b"), placedDevice("server-2", "slot-b")
	if err := sites.Locate(context.Background(), reader, []inventory.Device{first}); err != nil {
		t.Fatal(err)
	}
	if got := sites.Serving(&later); len(got) != 0 {
		t.Fatalf("an unseen Device is served by %v", got)
	}
	if err := sites.Locate(context.Background(), reader, []inventory.Device{first, later}); err != nil {
		t.Fatal(err)
	}
	if got := sites.Serving(&later); !slices.Equal(got, []string{"site-b"}) {
		t.Fatalf("a later Device is served by %v", got)
	}
}

type idleSite struct{ Site }

func (idleSite) Results(context.Context) ([]site.Stored, error) { return nil, nil }

type deliveringSite struct{ idleSite }

func (deliveringSite) Deliver(context.Context, site.Assignment, *site.Payload) error { return nil }

func (deliveringSite) DeliveryMethods(context.Context, string) ([]custody.OfferedMethod, bool, error) {
	return nil, false, nil
}

func (deliveringSite) Fence(context.Context, string) (custody.SiteFence, bool, error) {
	return custody.SiteFence{}, false, nil
}

type holdingSite struct {
	Site
	held   []site.Stored
	forgot *[]site.Stored
}

func (h holdingSite) Results(context.Context) ([]site.Stored, error) { return h.held, nil }

func (h holdingSite) Forget(_ context.Context, stored site.Stored) error {
	*h.forgot = append(*h.forgot, stored)
	return nil
}

var runningOperation = ops.OperationReference{Kind: "DeviceInstallation", Name: "install-1"}

func heldResult(device string) site.Stored {
	return site.Stored{Device: "default/" + device, Result: custody.SiteResult{Device: device, Operation: runningOperation, Fence: 3, Phase: ops.PhaseSucceeded}}
}

func runningCustody(device string) *ops.DeviceCustody {
	state := endedCustody(device)
	state.Spec.Fence = 3
	state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: runningOperation, Fence: 3, Phase: ops.PhaseDispatched}
	return state
}

func endedCustody(device string) *ops.DeviceCustody {
	return &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: device}, Spec: ops.DeviceCustodySpec{Fence: 4}}
}

func coordinator(t *testing.T, objects ...client.Object) *custody.Coordinator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return &custody.Coordinator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Registry: registry, Config: custody.Config{Namespace: "default"}}
}

func TestResultsNoSiteServesAreForgottenOnceStale(t *testing.T) {
	inventoryObjects := []client.Object{facility("facility-b"), claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}})}
	for name, test := range map[string]struct {
		devices    []inventory.Device
		facilities map[string]string
		holder     string
		custody    []client.Object
		forgotten  bool
	}{
		"a custody with no Device keeps no stale result": {
			facilities: map[string]string{"facility-b": "site-b"}, holder: "site-b", custody: []client.Object{endedCustody("server-1")}, forgotten: true,
		},
		"a Device with neither custody nor Device keeps no result": {
			facilities: map[string]string{"facility-b": "site-b"}, holder: "site-b", forgotten: true,
		},
		"a facility moved to another site leaves no stale result behind": {
			devices: []inventory.Device{placedDevice("server-1", "slot-b")}, facilities: map[string]string{"facility-b": "site-c"}, holder: "site-b", custody: []client.Object{endedCustody("server-1")}, forgotten: true,
		},
		"the default site keeps no stale result for a facility Device": {
			devices: []inventory.Device{placedDevice("server-1", "slot-b")}, facilities: map[string]string{"facility-b": "site-b"}, holder: "site-a", custody: []client.Object{endedCustody("server-1")}, forgotten: true,
		},
		"a site cannot report a running operation for a Device of another facility": {
			devices: []inventory.Device{placedDevice("server-1", "slot-b")}, facilities: map[string]string{"facility-b": "site-b"}, holder: "site-a", custody: []client.Object{runningCustody("server-1")},
		},
		"a site cannot report a running operation for a Device it no longer serves": {
			devices: []inventory.Device{placedDevice("server-1", "slot-b")}, facilities: map[string]string{"facility-b": "site-c"}, holder: "site-b", custody: []client.Object{runningCustody("server-1")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var forgot []site.Stored
			sites := NewSites()
			for _, cell := range []string{"site-a", "site-b", "site-c"} {
				remote := Site(idleSite{})
				if cell == test.holder {
					remote = holdingSite{held: []site.Stored{heldResult("server-1")}, forgot: &forgot}
				}
				attach := sites.Attach
				if cell == "site-a" {
					attach = func(name string, remote Site, _ ...string) error { return sites.AttachDefault(name, remote) }
				}
				if err := attach(cell, remote); err != nil {
					t.Fatal(err)
				}
			}
			for facility, cell := range test.facilities {
				if err := sites.ServeFacility(facility, cell); err != nil {
					t.Fatal(err)
				}
			}
			if err := sites.Locate(context.Background(), inventoryReader(t, inventoryObjects...), test.devices); err != nil {
				t.Fatal(err)
			}
			state := coordinator(t, test.custody...)
			courier := Courier{Namespace: "default", Sites: sites, Coordinator: state}
			err := courier.Collect(context.Background())
			if test.forgotten && (err != nil || len(forgot) != 1) {
				t.Fatalf("stale result kept: %v, forgot %v", err, forgot)
			}
			if !test.forgotten && (err == nil || len(forgot) != 0) {
				t.Fatalf("foreign result acknowledged: %v, forgot %v", err, forgot)
			}
			for _, object := range test.custody {
				after := &ops.DeviceCustody{}
				if err := state.Client.Get(context.Background(), client.ObjectKeyFromObject(object), after); err != nil {
					t.Fatal(err)
				}
				if after.Spec.ActiveOperation != nil && after.Spec.ActiveOperation.Phase != ops.PhaseDispatched {
					t.Fatalf("a foreign result reached custody: %+v", after.Spec.ActiveOperation)
				}
			}
		})
	}
}

type answeringSite struct {
	holdingSite
	answered *[]site.Stored
}

func (a answeringSite) Forget(ctx context.Context, stored site.Stored) error {
	if site.Progressing(stored.Result.Phase) {
		return nil
	}
	return a.holdingSite.Forget(ctx, stored)
}

func (a answeringSite) Answer(_ context.Context, stored site.Stored) error {
	*a.answered = append(*a.answered, stored)
	return nil
}

func movedFacilitySites(t *testing.T, holder Site) *Sites {
	t.Helper()
	sites := NewSites()
	if err := sites.AttachDefault("site-a", idleSite{}); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("site-b", holder); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("site-c", idleSite{}); err != nil {
		t.Fatal(err)
	}
	if err := sites.ServeFacility("facility-b", "site-c"); err != nil {
		t.Fatal(err)
	}
	reader := inventoryReader(t, facility("facility-b"), claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}))
	if err := sites.Locate(context.Background(), reader, []inventory.Device{placedDevice("server-1", "slot-b")}); err != nil {
		t.Fatal(err)
	}
	return sites
}

func TestAStaleProgressResultIsAnswered(t *testing.T) {
	for _, phase := range []ops.Phase{ops.PhaseDispatched, ops.PhaseVerifying, ops.PhaseSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			held := heldResult("server-1")
			held.Result.Phase = phase
			var forgot, answered []site.Stored
			sites := movedFacilitySites(t, answeringSite{holdingSite: holdingSite{held: []site.Stored{held}, forgot: &forgot}, answered: &answered})
			courier := Courier{Namespace: "default", Sites: sites, Coordinator: coordinator(t, endedCustody("server-1"))}
			if err := courier.Collect(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(answered) != 1 || answered[0].Result.Phase != phase || len(forgot) != 0 {
				t.Fatalf("answered %v and forgot %v, want the stale result answered", answered, forgot)
			}
		})
	}
}

type failingForget struct{ holdingSite }

func (failingForget) Forget(context.Context, site.Stored) error {
	return errors.New("the hub refused the patch")
}

func TestStaleResultErrorsNameTheSiteAndDevice(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("the API server is unavailable")
	for name, test := range map[string]struct {
		holder Site
		state  *custody.Coordinator
	}{
		"forgetting fails": {
			holder: failingForget{holdingSite{held: []site.Stored{heldResult("server-1")}}},
			state:  coordinator(t, endedCustody("server-1")),
		},
		"custody cannot be read": {
			holder: holdingSite{held: []site.Stored{heldResult("server-1")}, forgot: &[]site.Stored{}},
			state: func() *custody.Coordinator {
				state := coordinator(t)
				state.Client = interceptor.NewClient(state.Client.(client.WithWatch), interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return unavailable
				}})
				return state
			}(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			courier := Courier{Namespace: "default", Sites: movedFacilitySites(t, test.holder), Coordinator: test.state}
			err := courier.Collect(context.Background())
			if err == nil || !strings.Contains(err.Error(), "site-b") || !strings.Contains(err.Error(), "default/server-1") {
				t.Fatalf("error = %v, want one naming site-b and default/server-1", err)
			}
		})
	}
}

func installingCustody(t *testing.T, device string) []client.Object {
	t.Helper()
	payload := sealedFor(t, operationName)
	reference := ops.OperationReference{Kind: "DeviceInstallation", Name: operationName}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: device}, Spec: ops.DeviceCustodySpec{Fence: 3,
		ActiveOperation: &ops.ActiveOperation{OperationReference: reference, Fence: 3, Phase: ops.PhaseDispatched}}}
	installation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: operationName},
		Spec:   ops.DeviceInstallationSpec{Bootstrap: &ops.SealedInput{Ref: payload.Name, Digest: payload.Spec.Digest}},
		Status: ops.OperationStatus{Fence: 3, Phase: ops.PhaseDispatched, Admission: &ops.OperationAdmission{Fence: 3}}}
	return []client.Object{state, installation, payload}
}

func TestAnUnplacedDeviceKeepsItsPayloadAndHoldsNoOtherSweep(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("the API server is unavailable")
	for name, test := range map[string]struct {
		claim      string
		failure    error
		unreadable float64
		unroutable float64
	}{
		"a deleted claim":              {claim: "slot-absent", unroutable: 1},
		"a Device routed to two sites": {claim: "slot-c", unroutable: 1},
		"an unreadable claim":          {claim: "slot-b2", failure: unavailable, unreadable: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, metal.AddToScheme, ops.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			placed, unplaced := placedDevice("server-1", "slot-b"), placedDevice("server-2", test.claim)
			objects := append(installingCustody(t, "server-2"), &placed, &unplaced, facility("facility-b"), facility("facility-c"),
				claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}),
				claimIn("slot-b2", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}),
				claimIn("slot-c", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-c"}}))
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
				if _, claim := object.(*inventory.DeviceClaim); claim && test.failure != nil && key.Name == test.claim {
					return test.failure
				}
				return api.Get(ctx, key, object, opts...)
			}}).Build()
			kept := map[string]*[][]site.Assignment{}
			sites := NewSites()
			for _, cell := range []string{"site-b", "site-c"} {
				kept[cell] = &[][]site.Assignment{}
				if err := sites.Attach(cell, sweeping{siteWith: siteWith{Site: idleSite{}}, kept: kept[cell]}); err != nil {
					t.Fatal(err)
				}
			}
			for facility, cell := range map[string]string{"facility-b": "site-b", "facility-c": "site-c"} {
				if err := sites.ServeFacility(facility, cell); err != nil {
					t.Fatal(err)
				}
			}
			if test.claim == "slot-c" {
				if err := sites.Route("server-2", "site-b"); err != nil {
					t.Fatal(err)
				}
			}
			registry, err := custody.DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			state := &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "default"}}
			loop := Loop{Client: api, Coordinator: state, Namespace: "default", Courier: &Courier{Client: api, Registry: registry, Coordinator: state, Sites: sites, Namespace: "default"}}
			passErr := loop.Pass(ctx)
			if passErr == nil {
				t.Fatal("a Device that cannot be placed was not reported")
			}
			if got := sites.Serving(&unplaced); len(got) != 0 {
				t.Fatalf("an unplaced Device is served by %v", got)
			}
			for cell, sweeps := range kept {
				if len(*sweeps) != 1 {
					t.Fatalf("%s swept %d times after a pass that returned %v", cell, len(*sweeps), passErr)
				}
				if keep := (*sweeps)[0]; len(keep) != 1 || keep[0].Device != "default/server-2" || keep[0].Operation.Name != operationName {
					t.Fatalf("%s kept %+v, want the unplaced Device's active payload", cell, keep)
				}
			}
			if got := testutil.ToFloat64(unplacedDevices.WithLabelValues(placementUnreadable)); got != test.unreadable {
				t.Fatalf("unreadable placements = %v, want %v", got, test.unreadable)
			}
			if got := testutil.ToFloat64(unplacedDevices.WithLabelValues(placementUnroutable)); got != test.unroutable {
				t.Fatalf("unroutable placements = %v, want %v", got, test.unroutable)
			}
			if got := testutil.ToFloat64(sweepHeld); got != 0 {
				t.Fatalf("sweep held = %v after a complete pass", got)
			}
		})
	}
}

type changedBeforeDelivery struct {
	client.Reader
	change func()
}

func (c *changedBeforeDelivery) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if c.change != nil {
		change := c.change
		c.change = nil
		change()
	}
	return c.Reader.Get(ctx, key, object, opts...)
}

func TestTheSweepKeepsWhatCustodyStillRuns(t *testing.T) {
	ctx := context.Background()
	custodyKey := client.ObjectKey{Namespace: "default", Name: "server-1"}
	operationKey := client.ObjectKey{Namespace: "default", Name: operationName}
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	operationStatus := func(change func(*ops.OperationStatus)) func(*testing.T, client.Client) {
		return func(t *testing.T, api client.Client) {
			operation := &ops.DeviceInstallation{}
			check(t, api.Get(ctx, operationKey, operation))
			change(&operation.Status)
			check(t, api.Status().Update(ctx, operation))
		}
	}
	deleteOperation := func(t *testing.T, api client.Client) {
		check(t, api.Delete(ctx, &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: operationName}}))
	}
	deleteCustody := func(t *testing.T, api client.Client) {
		check(t, api.Delete(ctx, &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1"}}))
	}
	for name, test := range map[string]struct {
		before, between func(*testing.T, client.Client)
		kept            bool
	}{
		"a delivered operation":                         {kept: true},
		"custody lost before the pass":                  {before: deleteCustody},
		"custody lost after it settled":                 {between: deleteCustody},
		"an operation object deleted before the pass":   {before: deleteOperation, kept: true},
		"an operation object deleted after it settled":  {between: deleteOperation, kept: true},
		"an operation marked pending after it settled":  {between: operationStatus(func(s *ops.OperationStatus) { s.Phase = ops.PhasePending }), kept: true},
		"an operation marked ended before custody does": {between: operationStatus(func(s *ops.OperationStatus) { s.Phase = ops.PhaseFailed }), kept: true},
		"an operation status at another fence":          {between: operationStatus(func(s *ops.OperationStatus) { s.Fence = 2 }), kept: true},
		"an operation recreated under the same name": {between: func(t *testing.T, api client.Client) {
			deleteOperation(t, api)
			check(t, api.Create(ctx, &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: operationName}}))
		}, kept: true},
		"an operation custody ended after it settled": {between: func(t *testing.T, api client.Client) {
			state := &ops.DeviceCustody{}
			check(t, api.Get(ctx, custodyKey, state))
			state.Spec.ActiveOperation = nil
			check(t, api.Update(ctx, state))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, inventory.AddToScheme, metal.AddToScheme, ops.AddToScheme} {
				check(t, add(scheme))
			}
			objects := installingCustody(t, "server-1")
			objects[0].(*ops.DeviceCustody).Spec.ActiveOperation.Deadline = metav1.NewTime(time.Now().Add(time.Hour))
			device := placedDevice("server-1", "slot-b")
			api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceInstallation{}).WithObjects(append(objects, &device)...).Build()
			if test.before != nil {
				test.before(t, api)
			}
			reader := &changedBeforeDelivery{Reader: api}
			if test.between != nil {
				reader.change = func() { test.between(t, api) }
			}
			var kept [][]site.Assignment
			sites := NewSites()
			check(t, sites.AttachDefault("site-a", sweeping{siteWith: siteWith{Site: deliveringSite{}}, kept: &kept}))
			registry, err := custody.DefaultRegistry()
			check(t, err)
			state := &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "default"}}
			loop := Loop{Client: api, Coordinator: state, Namespace: "default", Courier: &Courier{Client: reader, Registry: registry, Coordinator: state, Sites: sites, Namespace: "default"}}
			check(t, loop.Pass(ctx))
			if len(kept) != 1 {
				t.Fatalf("swept %d times, want once", len(kept))
			}
			want := site.Assignment{Operation: ops.OperationReference{Kind: "DeviceInstallation", Name: operationName}, Fence: 3}
			if !test.kept {
				if len(kept[0]) != 0 {
					t.Fatalf("kept %+v, want nothing", kept[0])
				}
				return
			}
			if len(kept[0]) != 1 || kept[0][0].Device != "default/server-1" || kept[0][0].Key() != want.Key() {
				t.Fatalf("kept %+v, want the payload the cell may still be running", kept[0])
			}
		})
	}
}

func TestLocateRereadsTheClaim(t *testing.T) {
	for name, test := range map[string]struct {
		before, after inventory.Placement
		want          []string
	}{
		"a recreated claim moves its Device to another facility": {
			before: inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}},
			after:  inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-c"}},
			want:   []string{"site-c"},
		},
		"a recreated claim moves its Device to an unserved facility": {
			before: inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}},
			after:  inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-a"}},
			want:   []string{"site-a"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sites := NewSites()
			if err := sites.AttachDefault("site-a", siteWith{}); err != nil {
				t.Fatal(err)
			}
			for _, cell := range []string{"site-b", "site-c"} {
				if err := sites.Attach(cell, siteWith{}); err != nil {
					t.Fatal(err)
				}
			}
			for facility, cell := range map[string]string{"facility-b": "site-b", "facility-c": "site-c"} {
				if err := sites.ServeFacility(facility, cell); err != nil {
					t.Fatal(err)
				}
			}
			claim := claimIn("slot-1", test.before)
			claim.UID = "claim-before"
			scheme := runtime.NewScheme()
			if err := inventory.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(facility("facility-a"), facility("facility-b"), facility("facility-c"), claim).Build()
			device := placedDevice("server-1", "slot-1")
			if err := sites.Locate(ctx, api, []inventory.Device{device}); err != nil {
				t.Fatal(err)
			}
			if err := api.Delete(ctx, claim); err != nil {
				t.Fatal(err)
			}
			if err := api.Create(ctx, claimIn("slot-1", test.after)); err != nil {
				t.Fatal(err)
			}
			if err := sites.Locate(ctx, api, []inventory.Device{device}); err != nil {
				t.Fatal(err)
			}
			if got := sites.Serving(&device); !slices.Equal(got, test.want) {
				t.Fatalf("served by %v, want %v", got, test.want)
			}
		})
	}
}

func TestAnUnreadablePlacementKeepsTheLastSite(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("the API server is unavailable")
	for name, test := range map[string]struct {
		failing   client.Object
		failure   error
		recreated bool
		want      []string
	}{
		"an unreadable Rack keeps the last site":               {failing: &inventory.Rack{}, failure: unavailable, want: []string{"site-b"}},
		"an unreadable claim keeps the last site":              {failing: &inventory.DeviceClaim{}, failure: unavailable, want: []string{"site-b"}},
		"an unreadable Facility keeps the last site":           {failing: &inventory.Facility{}, failure: unavailable, want: []string{"site-b"}},
		"a deleted Rack serves none":                           {failing: &inventory.Rack{}, failure: apierrors.NewNotFound(schema.GroupResource{Resource: "racks"}, "rack-b")},
		"a deleted Facility serves none":                       {failing: &inventory.Facility{}, failure: apierrors.NewNotFound(schema.GroupResource{Resource: "facilities"}, "facility-b")},
		"a Device recreated under the same name keeps no site": {failing: &inventory.Rack{}, failure: unavailable, recreated: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sites := NewSites()
			if err := sites.AttachDefault("site-a", siteWith{}); err != nil {
				t.Fatal(err)
			}
			if err := sites.Attach("site-b", siteWith{}); err != nil {
				t.Fatal(err)
			}
			if err := sites.ServeFacility("facility-b", "site-b"); err != nil {
				t.Fatal(err)
			}
			scheme := runtime.NewScheme()
			if err := inventory.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			failing := false
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				facility("facility-b"),
				claimIn("slot-b-rack", inventory.Placement{Scope: "RackMembership", RackRef: &inventory.LocalReference{Name: "rack-b"}}),
				&inventory.Rack{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rack-b"}, Spec: inventory.RackSpec{FacilityRef: inventory.LocalReference{Name: "facility-b"}}},
			).WithInterceptorFuncs(interceptor.Funcs{Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
				if failing && reflect.TypeOf(object) == reflect.TypeOf(test.failing) {
					return test.failure
				}
				return api.Get(ctx, key, object, opts...)
			}}).Build()
			device := placedDevice("server-1", "slot-b-rack")
			if err := sites.Locate(ctx, api, []inventory.Device{device}); err != nil {
				t.Fatal(err)
			}
			failing = true
			if test.recreated {
				device.UID = "uid-recreated"
			}
			if err := sites.Locate(ctx, api, []inventory.Device{device}); err == nil {
				t.Fatal("a failed read was not reported")
			}
			if got := sites.Serving(&device); !slices.Equal(got, test.want) {
				t.Fatalf("served by %v, want %v", got, test.want)
			}
		})
	}
}

func TestLocateKeepsNoStateForDeletedDevices(t *testing.T) {
	for name, remaining := range map[string][]string{
		"every Device deleted": nil,
		"one Device deleted":   {"server-2"},
	} {
		t.Run(name, func(t *testing.T) {
			sites := NewSites()
			if err := sites.Attach("site-b", siteWith{}); err != nil {
				t.Fatal(err)
			}
			if err := sites.ServeFacility("facility-b", "site-b"); err != nil {
				t.Fatal(err)
			}
			reader := inventoryReader(t, facility("facility-b"), claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}))
			devices := []inventory.Device{placedDevice("server-1", "slot-b"), placedDevice("server-2", "slot-b")}
			if err := sites.Locate(context.Background(), reader, devices); err != nil {
				t.Fatal(err)
			}
			var kept []inventory.Device
			for _, device := range devices {
				if slices.Contains(remaining, device.Name) {
					kept = append(kept, device)
				}
			}
			if err := sites.Locate(context.Background(), reader, kept); err != nil {
				t.Fatal(err)
			}
			if len(sites.located) != len(remaining) {
				t.Fatalf("placement state holds %d Devices, want %d", len(sites.located), len(remaining))
			}
		})
	}
}
