package allocation

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// undeclared is a site that has not reported its delivery declaration.
type undeclared struct{ custody.Sites }

func (undeclared) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return nil, false, nil
}

// offering is a site that declares the given methods.
type offering struct {
	custody.Sites
	methods []custody.OfferedMethod
}

func (o offering) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return o.methods, true, nil
}

// TestNoInstallationUntilTheSiteDeclaresItsMethods creates no installation
// while the serving site has not reported its delivery declaration, and
// the same request installs once it has.
func TestNoInstallationUntilTheSiteDeclaresItsMethods(t *testing.T) {
	e := startEnv(t)
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	declared := e.allocator.Sites
	e.allocator.Sites = undeclared{declared}
	request := Installation{Image: image(), Installation: e.installation(1, "debian-12", "")}
	if _, err := e.allocator.Install(e.ctx, allocation, request); !errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("install err = %v", err)
	}
	name := custody.InstallationName(allocation.Name, uid(701))
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: name}, &ops.DeviceInstallation{}); !apierrors.IsNotFound(err) {
		t.Fatalf("an installation was created without a declaration: %v", err)
	}
	e.allocator.Sites = declared
	operation, err := e.allocator.Install(e.ctx, allocation, request)
	if err != nil || operation.Spec.Delivery.Method != ops.DeliveryNetworkBoot {
		t.Fatalf("install = %v, %v", operation, err)
	}
}

// unplaced is facility routing that has not placed the Device yet, as before
// the first pass after a restart.
type unplaced struct{ custody.Sites }

func (unplaced) Serving(*inventory.Device) []string { return nil }

func (unplaced) Unplaced(*inventory.Device) bool { return true }

// unserved is static routing that gives the Device no site.
type unserved struct{ unplaced }

func (unserved) Unplaced(*inventory.Device) bool { return false }

func TestAnUnplacedServerKeepsTheRequestWaiting(t *testing.T) {
	e := startEnv(t)
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	placed := e.allocator.Sites
	request := Installation{Image: image(), Installation: e.installation(1, "debian-12", "")}
	for _, test := range []struct {
		sites         custody.Sites
		install, wipe error
	}{{unplaced{placed}, ErrDeliveryUnknown, ErrDeliveryUnknown}, {unserved{unplaced{placed}}, ErrNoDeliveryMethod, ErrNoWipeMethod}} {
		e.allocator.Sites = test.sites
		if _, err := e.allocator.Install(e.ctx, allocation, request); !errors.Is(err, test.install) {
			t.Errorf("%T: install = %v, want %v", test.sites, err, test.install)
		}
		if err := e.allocator.offersNetworkBoot(e.ctx, allocation); !errors.Is(err, test.wipe) {
			t.Errorf("%T: wipe = %v, want %v", test.sites, err, test.wipe)
		}
	}
	e.allocator.Sites = placed
	if _, err := e.allocator.Install(e.ctx, allocation, request); err != nil {
		t.Fatalf("install once placed = %v", err)
	}
}
