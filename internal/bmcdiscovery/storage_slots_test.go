package bmcdiscovery

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/redfish"
)

const (
	systemDrives = "/redfish/v1/Systems/1/Storage/1/Drives/"
	osDrive      = `{"Id":"0","SerialNumber":"EXAMPLE-SN-0001","Model":"EXAMPLE-NVME-3840","Revision":"EX1.3","Protocol":"NVMe","MediaType":"SSD","CapacityBytes":3840755982336,"Status":{"State":"Enabled"}}`
)

func slotPolicy() ops.CleaningPolicySpec {
	overwrite := func(name string, protocol ops.DriveProtocol, media ops.MediaType) ops.CleaningRule {
		return ops.CleaningRule{Name: name, Match: ops.DriveMatch{Protocol: protocol, MediaType: media}, Methods: []ops.CleaningMethod{ops.MethodOverwrite},
			Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}
	}
	return ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{
		overwrite("nvme", ops.ProtocolNVMe, ops.MediaSSD), overwrite("usb-ssd", "USB", ops.MediaSSD), overwrite("usb-hdd", "USB", ops.MediaHDD)}}
}

func discoverDrives(t *testing.T, drives map[string]string) *inventory.Device {
	t.Helper()
	docs := map[string]string{
		"/redfish/v1/":             `{"RedfishVersion":"1.15.0","Systems":{"@odata.id":"/redfish/v1/Systems"},"Managers":{"@odata.id":"/redfish/v1/Managers"}}`,
		"/redfish/v1/Managers":     `{"Members":[{"@odata.id":"/redfish/v1/Managers/BMC"}]}`,
		"/redfish/v1/Managers/BMC": `{"Id":"BMC","Model":"Example BMC","FirmwareVersion":"1.2.3"}`,
		"/redfish/v1/Systems":      `{"Members":[{"@odata.id":"/redfish/v1/Systems/1"}]}`,
		"/redfish/v1/Systems/1": `{"Id":"1","UUID":"00000000-0000-4000-8000-000000000001","Model":"Example 1U","SerialNumber":"SYNTHETIC-0001","PowerState":"Off",
			"Storage":{"@odata.id":"/redfish/v1/Systems/1/Storage"}}`,
		"/redfish/v1/Systems/1/Storage": `{"Members":[{"@odata.id":"/redfish/v1/Systems/1/Storage/1"}]}`,
	}
	var links []string
	for id, doc := range drives {
		docs[systemDrives+id] = doc
		links = append(links, `{"@odata.id":"`+systemDrives+id+`"}`)
	}
	docs["/redfish/v1/Systems/1/Storage/1"] = `{"Id":"1","Drives":[` + strings.Join(links, ",") + `]}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		if r.URL.Path != "/redfish/v1/" && (user != "operator" || pass != "synthetic-secret") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		doc, ok := docs[r.URL.Path]
		if !ok || r.Method != http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(doc))
	}))
	t.Cleanup(server.Close)
	h := newHarness(t, device("example-device-01", server.URL), secret("example-device-01", redfish.PublicKeySHA256(server.Certificate())))
	h.r.BMC = RedfishBMC{Timeout: 5 * time.Second}
	h.reconcile(t, "example-device-01")
	got := h.get(t, "example-device-01")
	if got.Status.Discovery == nil || got.Status.Discovery.Inventory == nil {
		t.Fatalf("no inventory: %+v", got.Status)
	}
	return got
}

func wipePlan(t *testing.T, device *inventory.Device) []ops.PlannedDrive {
	t.Helper()
	var pinned []ops.ManifestDrive
	for _, d := range device.Status.Discovery.Inventory.Systems[0].Storage.Drives {
		if d.SerialNumber == "EXAMPLE-SN-0001" {
			var err error
			pinned, err = cleaning.Manifest(slotPolicy(), &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{d}})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	plan, err := cleaning.Plan(slotPolicy(), pinned, cleaning.StorageOf(device), nil)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestDiscoveredEmptySlotsAreLeftOutOfTheWipe(t *testing.T) {
	device := discoverDrives(t, map[string]string{
		"0":  osDrive,
		"vm": `{"Id":"vm","Name":"Virtual Media","Protocol":"USB","MediaType":"HDD","Status":{"State":"Absent"}}`,
		"1":  `{"Id":"1","Protocol":"NVMe","MediaType":"SSD","Status":{"State":"Absent"}}`,
	})
	manifest, err := cleaning.Manifest(slotPolicy(), cleaning.StorageOf(device))
	if err != nil {
		t.Fatalf("a server whose other bays are empty: %v", err)
	}
	if len(manifest) != 1 || manifest[0].SerialNumber != "EXAMPLE-SN-0001" {
		t.Fatalf("manifest = %+v", manifest)
	}
	if plan := wipePlan(t, device); len(plan) != 1 || !cleaning.Cleanable(plan) {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestDiscoveredPopulatedDriveWithoutCapacityIsNotDropped(t *testing.T) {
	device := discoverDrives(t, map[string]string{
		"0":  osDrive,
		"sd": `{"Id":"sd","Name":"SD module","SerialNumber":"EXAMPLE-SD-0001","Model":"EXAMPLE-SD-64","Protocol":"USB","MediaType":"SSD","Status":{"State":"Enabled"}}`,
	})
	if _, err := cleaning.Manifest(slotPolicy(), cleaning.StorageOf(device)); !errors.Is(err, cleaning.ErrUncovered) || !strings.Contains(err.Error(), "Storage/1/Drives/sd") {
		t.Fatalf("manifest err = %v, want the SD module named as uncovered", err)
	}
	plan := wipePlan(t, device)
	if cleaning.Cleanable(plan) || len(plan) != 2 || plan[1].SerialNumber != "EXAMPLE-SD-0001" || plan[1].State != ops.DriveUncovered {
		t.Fatalf("plan = %+v, want the SD module uncovered", plan)
	}
}

func TestDiscoveredAbsentDriveThatReportsACapacityFailsClosed(t *testing.T) {
	device := discoverDrives(t, map[string]string{
		"0":     osDrive,
		"stick": `{"Id":"stick","SerialNumber":"EXAMPLE-USB-0001","Model":"EXAMPLE-STICK","Protocol":"USB","MediaType":"SSD","CapacityBytes":64023257088,"Status":{"State":"Absent"}}`,
	})
	if _, err := cleaning.Manifest(slotPolicy(), cleaning.StorageOf(device)); !errors.Is(err, cleaning.ErrUncovered) || !strings.Contains(err.Error(), "Storage/1/Drives/stick") {
		t.Fatalf("manifest err = %v, want the ambiguous drive named as uncovered", err)
	}
	plan := wipePlan(t, device)
	if cleaning.Cleanable(plan) || len(plan) != 2 || plan[1].SerialNumber != "EXAMPLE-USB-0001" || plan[1].State != ops.DriveUncovered {
		t.Fatalf("plan = %+v, want the ambiguous drive uncovered", plan)
	}
}

func TestDiscoveredBMCVirtualMediaDoesNotBlockTheWipe(t *testing.T) {
	drives := map[string]string{
		"USB_Device6_Port1": `{"Id":"USB_Device6_Port1","Protocol":"USB","MediaType":"HDD","CapacityBytes":0,"Model":"Virtual Cdrom Device","Status":{"State":"Enabled","Health":"OK"}}`,
		"USB_Device7_Port1": `{"Id":"USB_Device7_Port1","Protocol":"USB","MediaType":"HDD","CapacityBytes":0,"Model":"Virtual Cdrom Device","Status":{"State":"Enabled","Health":"OK"}}`,
		"USB_Device8_Port1": `{"Id":"USB_Device8_Port1","Protocol":"USB","MediaType":"HDD","CapacityBytes":0,"Model":"Virtual HDisk Device","Status":{"State":"Enabled","Health":"OK"}}`,
	}
	for i := range 6 {
		id := fmt.Sprintf("NVMe_%d", i)
		drives[id] = fmt.Sprintf(`{"Id":%q,"SerialNumber":"EXAMPLE-SN-%04d","Model":"EXAMPLE-NVME-3840","Revision":"EX1.3","Protocol":"NVMe","MediaType":"SSD","CapacityBytes":3840755982336,"Status":{"State":"Enabled","Health":"OK"}}`, id, i)
	}
	device := discoverDrives(t, drives)
	if n := len(device.Status.Discovery.Inventory.Systems[0].Storage.Drives); n != 9 {
		t.Fatalf("discovery recorded %d drives, want 9", n)
	}
	manifest, err := cleaning.Manifest(slotPolicy(), cleaning.StorageOf(device))
	if err != nil {
		t.Fatalf("a server with the BMC's virtual media: %v", err)
	}
	if len(manifest) != 6 {
		t.Fatalf("manifest = %+v, want the 6 NVMe drives", manifest)
	}
	plan, err := cleaning.Plan(slotPolicy(), manifest, cleaning.StorageOf(device), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan) != 6 || !cleaning.Cleanable(plan) {
		t.Fatalf("plan = %+v, want the 6 NVMe drives covered", plan)
	}
	for _, step := range plan {
		if step.Protocol != ops.ProtocolNVMe || step.Rule != "nvme" {
			t.Fatalf("plan step %+v", step)
		}
	}
}
