package serverstatus

import (
	"context"
	"errors"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestTheSummaryCarriesTheSitesBurnInImage asks each server's site once a
// minute, keeps the last answer when a site cannot be asked, and never fails
// a pass for it.
func TestTheSummaryCarriesTheSitesBurnInImage(t *testing.T) {
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-1", Namespace: namespace, UID: "uid-1"}, Spec: inventory.DeviceSpec{Function: inventory.DeviceFunctionServer}}
	clock, asked := now, 0
	digest, unreachable := "sha256:a", error(nil)
	projector := &Projector{Reader: &listReader{devices: []inventory.Device{device}}, Namespace: namespace, Now: func() time.Time { return clock },
		BurnInDigest: func(_ context.Context, device *inventory.Device) (string, error) {
			asked++
			if device.Name != "server-1" {
				t.Errorf("asked for %s", device.Name)
			}
			return digest, unreachable
		}}
	require := func(want string, reads int, when string) {
		t.Helper()
		inputs, err := projector.Inputs(context.Background())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", when, len(inputs), err)
		}
		if got := Derive(inputs[0]).BurnInImageDigest; got != want || asked != reads {
			t.Fatalf("%s: %q after %d reads, want %q after %d", when, got, asked, want, reads)
		}
	}
	require("sha256:a", 1, "the first pass")
	digest = "sha256:b"
	require("sha256:a", 1, "a pass within the minute")
	clock = clock.Add(burnInKept)
	require("sha256:b", 2, "a pass a minute later")
	digest, unreachable = "", errors.New("unreachable")
	clock = clock.Add(burnInKept)
	require("sha256:b", 3, "a site that cannot be asked")
	unreachable = nil
	clock = clock.Add(burnInKept)
	require("", 4, "a site that serves none")
	projector.BurnInDigest = nil
	require("", 4, "a manager that asks no site")
}
