package delivery

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// userDataSite records what it is delivered and answers about public
// user-data as it is set to.
type userDataSite struct {
	idleSite
	carries   bool
	err       error
	delivered []site.Assignment
}

func (s *userDataSite) PublicUserData(context.Context, string) (bool, error) {
	return s.carries, s.err
}

func (s *userDataSite) Deliver(_ context.Context, assignment site.Assignment, _ *site.Payload) error {
	s.delivered = append(s.delivered, assignment)
	return nil
}

// TestTheCourierDeliversPublicUserDataOnlyWhereItIsStillCarried: a site that
// stopped reporting since admission is not handed the run, and a stop, which
// installs nothing, always reaches it.
func TestTheCourierDeliversPublicUserDataOnlyWhereItIsStillCarried(t *testing.T) {
	for name, test := range map[string]struct {
		text      string
		stop      bool
		carries   bool
		err       error
		delivered bool
	}{
		"a site that carries it":                {text: "#cloud-config\n", carries: true, delivered: true},
		"a site that stopped reporting":         {text: "#cloud-config\n"},
		"a site that cannot be asked":           {text: "#cloud-config\n", carries: true, err: errors.New("unreachable")},
		"a stop":                                {text: "#cloud-config\n", stop: true, delivered: true},
		"a stop at a site that cannot be asked": {text: "#cloud-config\n", stop: true, err: errors.New("unreachable"), delivered: true},
		"an installation without the field":     {delivered: true},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, inventory.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			reference := ops.OperationReference{Kind: "DeviceInstallation", Name: operationName}
			active := &ops.ActiveOperation{OperationReference: reference, Fence: 3, Phase: ops.PhaseDispatched}
			if test.stop {
				active.Stop = &ops.OperationStop{Fence: 4, Reason: ops.StopRequested}
			}
			objects := []client.Object{
				&ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1"}, Spec: ops.DeviceCustodySpec{Fence: 4, ActiveOperation: active}},
				&ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: operationName}, Spec: ops.DeviceInstallationSpec{PublicUserData: test.text},
					Status: ops.OperationStatus{Fence: 3, Phase: ops.PhaseDispatched, Admission: &ops.OperationAdmission{Fence: 3}}},
				&inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1"}},
			}
			remote := &userDataSite{carries: test.carries, err: test.err}
			sites := NewSites()
			if err := sites.Attach("a", remote, "server-1"); err != nil {
				t.Fatal(err)
			}
			registry, err := custody.DefaultRegistry()
			if err != nil {
				t.Fatal(err)
			}
			courier := &Courier{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Registry: registry, Sites: sites, Namespace: "default"}
			err = courier.Deliver(context.Background(), "server-1")
			if test.delivered != (err == nil) || test.delivered != (len(remote.delivered) == 1) {
				t.Fatalf("delivered %d, %v", len(remote.delivered), err)
			}
			if test.err != nil && !test.delivered && !errors.Is(err, test.err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// TestWhetherASiteCarriesPublicUserDataComesFromThatSite asks the named site,
// and a site that is not configured carries none.
func TestWhetherASiteCarriesPublicUserDataComesFromThatSite(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-1", Namespace: "default"}}
	sites := NewSites()
	if err := sites.Attach("a", &userDataSite{carries: true}, device.Name); err != nil {
		t.Fatal(err)
	}
	if err := sites.Attach("b", &userDataSite{}, "server-2"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"a": true, "b": false, "unknown": false} {
		if carries, err := sites.PublicUserData(context.Background(), name, device); err != nil || carries != want {
			t.Errorf("site %s: %v, %v", name, carries, err)
		}
	}
	if carries, err := custody.PublicUserDataCarried(context.Background(), sites, device); err != nil || !carries {
		t.Errorf("the serving site: %v, %v", carries, err)
	}
}
