package redfish

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestArchitecture(t *testing.T) {
	for _, c := range []struct{ processor, set, want string }{
		{"x86", "x86-64", "amd64"},
		{"x86", "", "amd64"},
		{"ARM", "ARM-A64", "arm64"},
		{"ARM", "ARM-A32", "ARM-A32"},
		{"ARM", "", "ARM"},
		{"", "", ""},
	} {
		if got := architecture(c.processor, c.set); got != c.want {
			t.Errorf("architecture(%q, %q) = %q, want %q", c.processor, c.set, got, c.want)
		}
	}
}

// memoryStub serves System A with n memory modules, perPage to a page of
// the Memory collection. The last module reports Critical health.
func memoryStub(n, perPage int) *bmcStub {
	b := newStub()
	sys := "/redfish/v1/Systems/A"
	b.docs[sys].(map[string]any)["Memory"] = map[string]string{"@odata.id": sys + "/Memory"}
	for page := 0; page*perPage < n || page == 0; page++ {
		key := sys + "/Memory"
		if page > 0 {
			key += fmt.Sprintf("?$skip=%d", page*perPage)
		}
		var list []any
		for i := page * perPage; i < min(n, (page+1)*perPage); i++ {
			list = append(list, map[string]string{"@odata.id": fmt.Sprintf("%s/Memory/DIMM%d", sys, i)})
		}
		doc := map[string]any{"Members": list}
		if (page+1)*perPage < n {
			doc["Members@odata.nextLink"] = fmt.Sprintf("%s/Memory?$skip=%d", sys, (page+1)*perPage)
		}
		b.docs[key] = doc
	}
	for i := range n {
		health := "OK"
		if i == n-1 {
			health = "Critical"
		}
		b.docs[fmt.Sprintf("%s/Memory/DIMM%d", sys, i)] = map[string]any{"Id": fmt.Sprintf("DIMM%d", i), "CapacityMiB": 1024, "Status": map[string]string{"State": "Enabled", "Health": health}}
	}
	return b
}

// Every module is read and health-checked, across pages, however many slots
// the server has up to the bound: a faulty module past the 64th is found.
func TestHardwareReadsEveryMemoryModule(t *testing.T) {
	b := memoryStub(96, 40)
	c := stubClient(t, b, time.Second)
	hw, err := c.Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
	if err != nil {
		t.Fatal(err)
	}
	if hw.MemoryMiB != 96*1024 || hw.Healthy || len(hw.Unhealthy) != 1 || hw.Unhealthy[0] != "Memory DIMM95" {
		t.Fatalf("memory %d MiB, healthy %v %v", hw.MemoryMiB, hw.Healthy, hw.Unhealthy)
	}
}

// A collection that reaches the member or page bound fails the inspection
// instead of being read in part.
func TestHardwareFailsACollectionAtTheBound(t *testing.T) {
	for name, b := range map[string]*bmcStub{
		"members": memoryStub(maxComponents, maxComponents),
		"pages":   memoryStub(maxComponentPages+1, 1),
	} {
		c := stubClient(t, b, time.Second)
		if _, err := c.Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"}); !errors.Is(err, ErrTooManyMembers) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Each GET is bounded by the client's per-request timeout, not only by the
// caller's context: one stalled member read fails the inspection.
func TestHardwareBoundsEachRequest(t *testing.T) {
	b := memoryStub(2, 2)
	b.hold["GET /redfish/v1/Systems/A/Memory/DIMM1"] = 2 * time.Second
	c := stubClient(t, b, 100*time.Millisecond)
	start := time.Now()
	if _, err := c.Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"}); err == nil {
		t.Fatal("a stalled member read passed")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("a stalled read took %s, past the client's timeout", elapsed)
	}
}

func TestHardwareCountsChassisDrivesWhenStorageListsNone(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked from the system %v", linked), func(t *testing.T) {
			b := newStub()
			withChassisDrives(b, linked)
			b.docs["/redfish/v1/Chassis/1/Drives/M.2-2"].(map[string]any)["Status"] = map[string]any{"State": "Enabled", "Health": "Critical"}
			hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
			if err != nil {
				t.Fatal(err)
			}
			want := []Disk{{Name: "M.2-1", CapacityBytes: 960000000000, MediaType: "SSD", Protocol: "NVMe"}, {Name: "M.2-2", CapacityBytes: 960000000000, MediaType: "SSD", Protocol: "NVMe"}}
			if !hw.DisksReported || !slices.Equal(hw.Disks, want) {
				t.Fatalf("disks = %+v (reported %v)", hw.Disks, hw.DisksReported)
			}
			if hw.Healthy || !slices.Equal(hw.Unhealthy, []string{"Disk M.2-2"}) {
				t.Fatalf("a Chassis drive is health-checked: healthy %v %v", hw.Healthy, hw.Unhealthy)
			}
		})
	}
}

func TestHardwarePrefersStorageDrivesOverChassisDrives(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	withStorage(b)
	hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
	if err != nil {
		t.Fatal(err)
	}
	if !hw.DisksReported || len(hw.Disks) != 2 || b.count("GET /redfish/v1/Chassis/1") != 0 {
		t.Fatalf("disks = %+v (reported %v), requests %v", hw.Disks, hw.DisksReported, b.requests)
	}
	// Each Storage drive keeps the media and protocol the BMC reported.
	var types []string
	for _, disk := range hw.Disks {
		types = append(types, disk.MediaType+"/"+disk.Protocol)
	}
	if slices.Sort(types); !slices.Equal(types, []string{"HDD/SATA", "SSD/NVMe"}) {
		t.Fatalf("disk types = %v", types)
	}
}

func TestHardwareLeavesDisksUnknownWithoutChassisDrives(t *testing.T) {
	for name, mutate := range map[string]func(b *bmcStub){
		"no chassis link or collection": func(b *bmcStub) {
			delete(b.docs["/redfish/v1/"].(map[string]any), "Chassis")
		},
		"no chassis links back to the system": func(b *bmcStub) {
			b.docs["/redfish/v1/Chassis/1"].(map[string]any)["Links"] = map[string]any{}
		},
		"a chassis with no drives collection": func(b *bmcStub) {
			delete(b.docs["/redfish/v1/Chassis/1"].(map[string]any), "Drives")
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withChassisDrives(b, false)
			mutate(b)
			hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
			if err != nil {
				t.Fatal(err)
			}
			if hw.DisksReported || len(hw.Disks) != 0 {
				t.Fatalf("disks = %+v (reported %v)", hw.Disks, hw.DisksReported)
			}
		})
	}
}

func TestHardwareReportsNoDisksWhenChassisListsNone(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	b.docs["/redfish/v1/Chassis/1/Drives"] = map[string]any{"Members": []any{}}
	hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
	if err != nil {
		t.Fatal(err)
	}
	if !hw.DisksReported || len(hw.Disks) != 0 {
		t.Fatalf("an empty Chassis Drives collection is a reported zero: %+v (reported %v)", hw.Disks, hw.DisksReported)
	}
}

func TestHardwareLeavesDisksUnknownWhenTheChassisReadFails(t *testing.T) {
	a, c := "/redfish/v1/Systems/A", "/redfish/v1/Chassis/1"
	for name, mutate := range map[string]func(b *bmcStub){
		"unreadable chassis": func(b *bmcStub) { delete(b.docs, c) },
		"unreadable drive":   func(b *bmcStub) { delete(b.docs, c+"/Drives/M.2-2") },
		"unreadable root":    func(b *bmcStub) { b.status["GET /redfish/v1/Chassis"] = 500 },
		"drives off chassis": func(b *bmcStub) {
			b.docs[c].(map[string]any)["Drives"] = map[string]string{"@odata.id": "/redfish/v1/Chassis/0/Drives"}
		},
		"foreign chassis link": func(b *bmcStub) {
			b.docs[a].(map[string]any)["Links"] = map[string]any{"Chassis": []any{map[string]string{"@odata.id": "/redfish/v1/Managers/1"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withChassisDrives(b, name != "unreadable root")
			b.docs[a].(map[string]any)["SerialNumber"] = "EXAMPLE-SERIAL"
			b.docs[a].(map[string]any)["EthernetInterfaces"] = map[string]string{"@odata.id": a + "/EthernetInterfaces"}
			b.docs[a+"/EthernetInterfaces"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/EthernetInterfaces/1"}}}
			b.docs[a+"/EthernetInterfaces/1"] = map[string]any{"Id": "1", "MACAddress": "02:00:00:00:00:01"}
			mutate(b)
			hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: a})
			if err != nil {
				t.Fatal(err)
			}
			if hw.DisksReported || len(hw.Disks) != 0 || hw.SerialNumber != "EXAMPLE-SERIAL" || hw.UUID == "" || len(hw.Interfaces) != 1 || !hw.Healthy {
				t.Fatalf("hardware = %+v", hw)
			}
		})
	}
}

func TestHardwareFailsAnUnauthorizedChassisRead(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	b.status["GET /redfish/v1/Chassis/1"] = 401
	if _, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"}); !errors.Is(err, Status{401}) {
		t.Fatalf("an unauthorized Chassis read must fail the inspection: %v", err)
	}
}

func TestHardwareReadsNoChassisForASystemWithoutStorage(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	delete(b.docs["/redfish/v1/Systems/A"].(map[string]any), "Storage")
	hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
	if err != nil {
		t.Fatal(err)
	}
	if hw.DisksReported || len(hw.Disks) != 0 || b.count("GET /redfish/v1/Chassis/1") != 0 {
		t.Fatalf("a System that links no Storage stays unknown, as in discovery: %+v, requests %v", hw, b.requests)
	}
}

func TestHardwareAgreesWithDiscoveryOnStorageOfAbsentBays(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	a := "/redfish/v1/Systems/A"
	delete(b.docs["/redfish/v1/Chassis/1"].(map[string]any), "Drives")
	b.docs[a+"/Storage/NVMe"].(map[string]any)["Drives"] = []any{map[string]string{"@odata.id": a + "/Storage/NVMe/Drives/0"}}
	b.docs[a+"/Storage/NVMe/Drives/0"] = map[string]any{"Id": "0", "Status": map[string]any{"State": "Absent"}}
	client := stubClient(t, b, 5*time.Second)
	hw, err := client.Hardware(context.Background(), System{Path: a})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !hw.DisksReported || len(hw.Disks) != 0 || !inv.Systems[0].StorageReported {
		t.Fatalf("a Storage that lists only empty bays is a reported zero in both: hardware %+v, discovery %+v", hw, inv.Systems[0])
	}
}

func TestHardwareCarriesTheChassisReadFailure(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	b.status["GET /redfish/v1/Chassis/1/Drives"] = 404
	hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"})
	if err != nil {
		t.Fatal(err)
	}
	if hw.DisksReported || !errors.Is(hw.DisksUnread, Status{404}) {
		t.Fatalf("a failed Chassis read is recorded: reported %v, unread %v", hw.DisksReported, hw.DisksUnread)
	}
	withoutDrives := newStub()
	withChassisDrives(withoutDrives, true)
	delete(withoutDrives.docs["/redfish/v1/Chassis/1"].(map[string]any), "Drives")
	if hw, err := stubClient(t, withoutDrives, 5*time.Second).Hardware(context.Background(), System{Path: "/redfish/v1/Systems/A"}); err != nil || hw.DisksUnread != nil {
		t.Fatalf("a Chassis without a Drives collection is no read failure: %v, %v", hw.DisksUnread, err)
	}
}

func TestHardwareFailsAChassisReadPastTheCallersDeadline(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	b.hold["GET /redfish/v1/Chassis/1/Drives"] = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := stubClient(t, b, 5*time.Second).Hardware(ctx, System{Path: "/redfish/v1/Systems/A"}); err == nil {
		t.Fatal("a Chassis read cut off by the caller's deadline must fail the read, not leave the disks unknown")
	}
}

func TestHardwareLeavesAbsentBaysUnknownWhenTheChassisReadFails(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	b := newStub()
	withChassisDrives(b, true)
	b.docs[a+"/Storage/NVMe"].(map[string]any)["Drives"] = []any{map[string]string{"@odata.id": a + "/Storage/NVMe/Drives/0"}}
	b.docs[a+"/Storage/NVMe/Drives/0"] = map[string]any{"Id": "0", "Status": map[string]any{"State": "Absent"}}
	b.status["GET /redfish/v1/Chassis/1/Drives"] = 404
	hw, err := stubClient(t, b, 5*time.Second).Hardware(context.Background(), System{Path: a})
	if err != nil {
		t.Fatal(err)
	}
	if hw.DisksReported || len(hw.Disks) != 0 || !errors.Is(hw.DisksUnread, Status{404}) {
		t.Fatalf("disks = %+v (reported %v, unread %v)", hw.Disks, hw.DisksReported, hw.DisksUnread)
	}
}
