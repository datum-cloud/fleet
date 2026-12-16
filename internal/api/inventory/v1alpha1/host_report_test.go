package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func syntheticHostReport() DeviceHostReport {
	up := true
	return DeviceHostReport{
		TypeMeta:   metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "DeviceHostReport"},
		ObjectMeta: metav1.ObjectMeta{Name: "node7", Namespace: "default"},
		Spec: DeviceHostReportSpec{
			DeviceRef:  HostReportDeviceRef{Name: "node7", UID: "00000000-0000-4000-8000-00000000000a"},
			SystemUUID: "00000000-0000-4000-8000-000000000001",
			Source:     HostReportSourceRunningOS,
			ObservedAt: metav1.NewTime(baseTime),
			NetworkPorts: []HostNetworkPort{
				{Name: "enp1s0f0np0", MACAddress: "00:00:5e:00:53:01", PCIAddress: "0000:01:00.0", VendorID: "8086", DeviceID: "159b",
					Model: "Example 25G card", Driver: "ice", Firmware: "4.80", SpeedMbps: 25000, LinkUp: &up},
				{Name: "enp1s0f1np1", MACAddress: "00:00:5e:00:53:02"},
			},
		},
	}
}

func TestDeviceHostReportSchema(t *testing.T) {
	if errs := admit(t, "DeviceHostReport", object(t, syntheticHostReport()), nil); len(errs) > 0 {
		t.Fatalf("report rejected: %v", errs)
	}
	behindController := syntheticHostReport()
	behindController.Spec.NetworkPorts[0].PCIAddress = "10000:01:00.0"
	if errs := admit(t, "DeviceHostReport", object(t, behindController), nil); len(errs) > 0 {
		t.Fatalf("five-digit PCI domain rejected: %v", errs)
	}
	unread := syntheticHostReport()
	unread.Spec.NetworkPorts = nil
	if errs := admit(t, "DeviceHostReport", object(t, unread), nil); len(errs) > 0 {
		t.Fatalf("report without ports rejected: %v", errs)
	}
	for name, mutate := range map[string]func(*DeviceHostReport){
		"named after another Device": func(r *DeviceHostReport) { r.Name = "node8" },
		"no Device UID":              func(r *DeviceHostReport) { r.Spec.DeviceRef.UID = "" },
		"no system UUID":             func(r *DeviceHostReport) { r.Spec.SystemUUID = "" },
		"unknown source":             func(r *DeviceHostReport) { r.Spec.Source = "BMC" },
		"uppercase MAC":              func(r *DeviceHostReport) { r.Spec.NetworkPorts[0].MACAddress = "00:00:5E:00:53:01" },
		"two ports with one MAC":     func(r *DeviceHostReport) { r.Spec.NetworkPorts[1].MACAddress = "00:00:5e:00:53:01" },
		"two ports with one name":    func(r *DeviceHostReport) { r.Spec.NetworkPorts[1].Name = "enp1s0f0np0" },
		"short PCI address":          func(r *DeviceHostReport) { r.Spec.NetworkPorts[0].PCIAddress = "01:00.0" },
		"prefixed vendor ID":         func(r *DeviceHostReport) { r.Spec.NetworkPorts[0].VendorID = "0x8086" },
		"negative speed":             func(r *DeviceHostReport) { r.Spec.NetworkPorts[0].SpeedMbps = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			report := syntheticHostReport()
			mutate(&report)
			if errs := admit(t, "DeviceHostReport", object(t, report), nil); len(errs) == 0 {
				t.Fatal("accepted")
			}
		})
	}
}

func TestDeviceHostReportUpdates(t *testing.T) {
	old := object(t, syntheticHostReport())
	for name, test := range map[string]struct {
		mutate func(*DeviceHostReport)
		ok     bool
	}{
		"newer reading": {func(r *DeviceHostReport) {
			r.Spec.ObservedAt = metav1.NewTime(baseTime.Add(time.Hour))
			r.Spec.Source = HostReportSourceBootImage
			r.Spec.NetworkPorts = r.Spec.NetworkPorts[:1]
		}, true},
		"older reading":  {func(r *DeviceHostReport) { r.Spec.ObservedAt = metav1.NewTime(baseTime.Add(-time.Second)) }, false},
		"another Device": {func(r *DeviceHostReport) { r.Spec.DeviceRef.UID = "00000000-0000-4000-8000-00000000000b" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			report := syntheticHostReport()
			test.mutate(&report)
			if errs := admit(t, "DeviceHostReport", object(t, report), old); (len(errs) == 0) != test.ok {
				t.Fatalf("errors = %v, want accepted = %v", errs, test.ok)
			}
		})
	}
}
