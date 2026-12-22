package delivery

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

type sshSite struct {
	idleSite
	tested bool
	err    error
	asked  *[]string
}

func (s sshSite) InternetSSH(_ context.Context, device string) (bool, error) {
	if s.asked != nil {
		*s.asked = append(*s.asked, device)
	}
	return s.tested, s.err
}

// TestWhetherSSHWasTestedComesFromTheDevicesSite asks the named site about
// the Device by namespace and name, and a site that is not configured was not
// tested.
func TestWhetherSSHWasTestedComesFromTheDevicesSite(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-1", Namespace: "default"}}
	unreachable := errors.New("unreachable")
	var asked []string
	sites := NewSites()
	for name, attach := range map[string]struct {
		site   sshSite
		device string
	}{"a": {sshSite{tested: true, asked: &asked}, device.Name}, "b": {sshSite{}, "server-2"}, "c": {sshSite{err: unreachable}, "server-3"}} {
		if err := sites.Attach(name, attach.site, attach.device); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]bool{"a": true, "b": false, "unknown": false} {
		if tested, err := sites.InternetSSH(context.Background(), name, device); err != nil || tested != want {
			t.Errorf("site %s: %v, %v", name, tested, err)
		}
	}
	if len(asked) != 1 || asked[0] != "default/server-1" {
		t.Errorf("asked about %q", asked)
	}
	if tested, err := custody.InternetSSHTested(context.Background(), sites, device); err != nil || !tested {
		t.Errorf("the serving site: %v, %v", tested, err)
	}
	other := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-3", Namespace: "default"}}
	if tested, err := custody.InternetSSHTested(context.Background(), sites, other); tested || !errors.Is(err, unreachable) {
		t.Errorf("an unreachable site: %v, %v", tested, err)
	}
}
