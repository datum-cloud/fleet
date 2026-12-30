package serverstatus

import (
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestTheSummaryCopiesTheBootDiskRecord checks that a summary reports
// custody's boot disk record unchanged, reads Unknown when custody records
// nothing, and reports none for a server with no Device.
func TestTheSummaryCopiesTheBootDiskRecord(t *testing.T) {
	at := metav1.NewTime(now.Truncate(1e9))
	recorded := &ops.DiskOperatingSystem{State: ops.DiskOSInstalled, Image: &ops.DiskImage{Name: "debian-12", DisplayName: "Debian 12", BuildDate: "2026-02-01"}, InstalledAt: &at,
		Operation: &ops.FencedOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "node7-install-a"}, Fence: 4}, Since: &at}
	notRecorded := &ops.DiskOperatingSystem{State: ops.DiskOSUnknown, Reason: ops.DiskOSNotRecorded}

	with := inputs(newDevice(), ready())
	with.Custody.OperatingSystem = recorded
	if got := Derive(with).OperatingSystem; !reflect.DeepEqual(got, recorded) || got == recorded {
		t.Fatalf("recorded = %+v, want a copy of %+v", got, recorded)
	}
	if got := Derive(inputs(newDevice(), ready())).OperatingSystem; !reflect.DeepEqual(got, notRecorded) {
		t.Fatalf("nothing recorded = %+v", got)
	}
	without := inputs(newDevice(), ready())
	without.Custody = nil
	if got := Derive(without).OperatingSystem; !reflect.DeepEqual(got, notRecorded) {
		t.Fatalf("no custody = %+v", got)
	}
	noDevice := inputs(nil, ready())
	noDevice.Custody.OperatingSystem = recorded
	if got := Derive(noDevice).OperatingSystem; got != nil {
		t.Fatalf("no Device = %+v", got)
	}
}
