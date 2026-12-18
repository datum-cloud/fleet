package delivery

import (
	"context"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

func placedDevice(name, claim string) inventory.Device {
	return inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID("uid-" + name)}, Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: claim}}}
}

func claimIn(name string, placement inventory.Placement) *inventory.DeviceClaim {
	return &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}, Spec: inventory.DeviceClaimSpec{Placement: placement}}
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
		"no facility site keeps the default":                                 {device: placedDevice("server-1", "slot-b"), want: []string{"site-a"}},
		"a Device in another facility stays with the default":                {device: placedDevice("server-1", "slot-a"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-a"}},
		"a Device in the facility goes to its site":                          {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-b"}},
		"a Device racked in the facility goes to its site":                   {device: placedDevice("server-1", "slot-b-rack"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, want: []string{"site-b"}},
		"a Device not yet located is served by none":                         {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}},
		"a Device with no claim is served by none":                           {device: placedDevice("server-1", "slot-absent"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, failed: true},
		"a Device in an unknown rack is served by none":                      {device: placedDevice("server-1", "slot-lost-rack"), facilities: map[string]string{"facility-b": "site-b"}, locate: true, failed: true},
		"a Device named by one site and placed at another is served by none": {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, named: map[string]string{"server-1": "site-a"}, locate: true, failed: true},
		"a Device named by the site of its facility goes to it":              {device: placedDevice("server-1", "slot-b"), facilities: map[string]string{"facility-b": "site-b"}, named: map[string]string{"server-1": "site-b"}, locate: true, want: []string{"site-b"}},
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
	reader := inventoryReader(t, claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}))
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

func TestResultsComeOnlyFromTheFacilitySite(t *testing.T) {
	sites := NewSites()
	held := site.Stored{Device: "default/server-1", Result: custody.SiteResult{Device: "server-1"}}
	if err := sites.AttachDefault("site-a", foreignResultSite{held: held}); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("site-b", idleSite{}); err != nil {
		t.Fatal(err)
	}
	if err := sites.ServeFacility("facility-b", "site-b"); err != nil {
		t.Fatal(err)
	}
	reader := inventoryReader(t, claimIn("slot-b", inventory.Placement{Scope: "Facility", FacilityRef: &inventory.LocalReference{Name: "facility-b"}}))
	if err := sites.Locate(context.Background(), reader, []inventory.Device{placedDevice("server-1", "slot-b")}); err != nil {
		t.Fatal(err)
	}
	courier := Courier{Namespace: "default", Sites: sites}
	if err := courier.Collect(context.Background()); err == nil {
		t.Fatal("the default site reported a result for a Device of another facility")
	}
}
