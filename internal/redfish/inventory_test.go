package redfish

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func withStorage(b *bmcStub) {
	a := "/redfish/v1/Systems/A"
	b.docs[a].(map[string]any)["Storage"] = map[string]string{"@odata.id": a + "/Storage"}
	b.docs[a+"/Storage"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/Storage/1"}, map[string]string{"@odata.id": a + "/Storage/2"}}}
	b.docs[a+"/Storage/1"] = map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/1/Drives/0"}, map[string]string{"@odata.id": a + "/Storage/1/Drives/1"}},
		"Volumes": map[string]string{"@odata.id": a + "/Storage/1/Volumes"}}
	// A second Storage links drive 0 again; it is read once.
	b.docs[a+"/Storage/2"] = map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/1/Drives/0"}}}
	b.docs[a+"/Storage/1/Drives/0"] = map[string]any{"Id": "0", "SerialNumber": " EXAMPLE-SN-0001 ", "Model": "EXAMPLE-NVME-3840", "Revision": "EX1.3",
		"Protocol": "NVMe", "MediaType": "SSD", "CapacityBytes": 3840755982336, "EncryptionStatus": "Unencrypted"}
	b.docs[a+"/Storage/1/Drives/1"] = map[string]any{"Id": "1", "SerialNumber": "EXAMPLE-SN-0002", "Protocol": "SATA", "MediaType": "HDD", "CapacityBytes": 8001563222016}
	b.docs[a+"/Storage/1/Volumes"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/Storage/1/Volumes/1"}, map[string]string{"@odata.id": a + "/Storage/1/Volumes/2"}}}
	b.docs[a+"/Storage/1/Volumes/1"] = map[string]any{"RAIDType": "RAID1", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/1/Drives/1"}}}}
	b.docs[a+"/Storage/1/Volumes/2"] = map[string]any{"RAIDType": "None", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/1/Drives/0"}}}}
}

func TestInventoryReadsDrivesAndRAIDMembership(t *testing.T) {
	b := newStub()
	withStorage(b)
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, other := inv.Systems[0], inv.Systems[1]
	if !a.StorageReported || len(a.Drives) != 2 {
		t.Fatalf("system A drives = %+v (reported %v)", a.Drives, a.StorageReported)
	}
	want := Drive{ID: "Storage/1/Drives/0", SerialNumber: "EXAMPLE-SN-0001", Model: "EXAMPLE-NVME-3840", Revision: "EX1.3", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 3840755982336, EncryptionStatus: "Unencrypted"}
	if a.Drives[0] != want {
		t.Fatalf("drive 0 = %+v", a.Drives[0])
	}
	if a.Drives[0].InVolume || !a.Drives[1].InVolume {
		t.Fatalf("only the RAID1 member is in a volume: %+v", a.Drives)
	}
	// A System that links no Storage is unknown, not empty.
	if other.StorageReported || other.Drives != nil {
		t.Fatalf("system B = %+v", other)
	}
}

func TestInventoryRefusesForeignOrPartialStorage(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	for name, mutate := range map[string]func(b *bmcStub){
		"storage outside the system": func(b *bmcStub) {
			b.docs[a].(map[string]any)["Storage"] = map[string]string{"@odata.id": "/redfish/v1/Systems/B/Storage"}
		},
		"drive outside the system": func(b *bmcStub) {
			b.docs[a+"/Storage/1"].(map[string]any)["Drives"] = []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B/Storage/1/Drives/0"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withStorage(b)
			mutate(b)
			if _, err := stubClient(t, b, 5*time.Second).Inventory(context.Background()); err == nil {
				t.Fatal("a foreign or partial Storage read must fail the whole inventory")
			}
		})
	}
}

// withEnclosureStorage places Storage/1's drives under a Chassis it names as
// its enclosure, as Supermicro BMCs do.
func withEnclosureStorage(b *bmcStub) {
	a := "/redfish/v1/Systems/A"
	e := "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane"
	b.docs[a+"/Storage/1"] = map[string]any{
		"Drives":  []any{map[string]string{"@odata.id": e + "/Drives/Disk.Bay.0"}, map[string]string{"@odata.id": a + "/Storage/1/Drives/1"}},
		"Volumes": map[string]string{"@odata.id": a + "/Storage/1/Volumes"},
		"Links":   map[string]any{"Enclosures": []any{map[string]string{"@odata.id": e}}},
	}
	b.docs[a+"/Storage/2"] = map[string]any{"Drives": []any{map[string]string{"@odata.id": e + "/Drives/Disk.Bay.0"}},
		"Links": map[string]any{"Enclosures": []any{map[string]string{"@odata.id": e}}}}
	b.docs[e] = map[string]any{"ChassisType": "StorageEnclosure", "Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": a}}}}
	b.docs["/redfish/v1/Chassis/Other"] = map[string]any{"ChassisType": "StorageEnclosure", "Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}}
	b.docs[e+"/Drives/Disk.Bay.0"] = map[string]any{"Id": "Disk.Bay.0", "SerialNumber": "EXAMPLE-SN-0004", "Protocol": "NVMe", "MediaType": "SSD", "CapacityBytes": 7681501126656}
	b.docs[a+"/Storage/1/Volumes/1"] = map[string]any{"RAIDType": "RAID1", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": e + "/Drives/Disk.Bay.0"}}}}
}

func TestInventoryReadsStorageDrivesUnderTheirEnclosure(t *testing.T) {
	b := newStub()
	withStorage(b)
	withEnclosureStorage(b)
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drives := inv.Systems[0].Drives
	if len(drives) != 2 {
		t.Fatalf("a drive two Storage resources link is read once: %+v", drives)
	}
	if drives[0].ID != "Chassis/NVMeSSD.0.Group.0.StorageBackplane/Drives/Disk.Bay.0" || drives[0].SerialNumber != "EXAMPLE-SN-0004" {
		t.Fatalf("an enclosure drive is keyed by its path under the service root: %+v", drives[0])
	}
	if drives[1].ID != "Storage/1/Drives/1" {
		t.Fatalf("a drive under the System keeps its path under the System: %+v", drives[1])
	}
	if !drives[0].InVolume || drives[1].InVolume {
		t.Fatalf("a volume that links an enclosure drive must mark it: %+v", drives)
	}
}

func TestInventoryIgnoresEnclosuresNoDriveSitsUnder(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	for name, enclosure := range map[string]any{
		"one that names no system": map[string]any{"ChassisType": "Enclosure"},
		"one the BMC does not serve": nil,
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withStorage(b)
			b.docs[a+"/Storage/1"].(map[string]any)["Links"] = map[string]any{"Enclosures": []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/Unused"}}}
			if enclosure != nil {
				b.docs["/redfish/v1/Chassis/Unused"] = enclosure
			}
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if a := inv.Systems[0]; !a.StorageReported || len(a.Drives) != 2 {
				t.Fatalf("drives under the System must not depend on an enclosure none of them sits under: %+v", a)
			}
		})
	}
}

func TestInventoryRefusesAStorageDriveOutsideItsEnclosures(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	for name, mutate := range map[string]func(b *bmcStub){
		"no enclosure named": func(b *bmcStub) {
			delete(b.docs[a+"/Storage/1"].(map[string]any), "Links")
		},
		"another chassis": func(b *bmcStub) {
			b.docs[a+"/Storage/1"].(map[string]any)["Links"] = map[string]any{"Enclosures": []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/Other"}}}
		},
		"a prefix of the enclosure name": func(b *bmcStub) {
			b.docs["/redfish/v1/Chassis/NVMeSSD.0"] = map[string]any{"Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": a}}}}
			b.docs[a+"/Storage/1"].(map[string]any)["Links"] = map[string]any{"Enclosures": []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/NVMeSSD.0"}}}
		},
		"an enclosure that holds another system": func(b *bmcStub) {
			e := "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane"
			b.docs[e] = map[string]any{"Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}}
		},
		"an enclosure that names no system": func(b *bmcStub) {
			e := "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane"
			b.docs[e] = map[string]any{"ChassisType": "StorageEnclosure"}
		},
		"the chassis collection as enclosure": func(b *bmcStub) {
			b.docs[a+"/Storage/1"].(map[string]any)["Links"] = map[string]any{"Enclosures": []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/"}}}
		},
		"an enclosure outside the chassis": func(b *bmcStub) {
			b.docs[a+"/Storage/1"].(map[string]any)["Links"] = map[string]any{"Enclosures": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withStorage(b)
			withEnclosureStorage(b)
			// Storage/2 names its enclosure, so only Storage/1 decides.
			mutate(b)
			if _, err := stubClient(t, b, 5*time.Second).Inventory(context.Background()); err == nil {
				t.Fatal("a drive outside the System and its Storage's enclosures must fail the inventory")
			}
		})
	}
}

func TestInventoryMarksVolumesAcrossStorageAndKeysDrivesByPath(t *testing.T) {
	b := newStub()
	withStorage(b)
	a := "/redfish/v1/Systems/A"
	// Storage/2 has its own drive "0". A RAID volume under Storage/1 links it.
	b.docs[a+"/Storage/2"] = map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/2/Drives/0"}}}
	b.docs[a+"/Storage/2/Drives/0"] = map[string]any{"Id": "0", "SerialNumber": "EXAMPLE-SN-0003", "CapacityBytes": 1}
	b.docs[a+"/Storage/1/Volumes/2"] = map[string]any{"RAIDType": "RAID0", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": a + "/Storage/2/Drives/0"}}}}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drives := inv.Systems[0].Drives
	if len(drives) != 3 || drives[2].ID != "Storage/2/Drives/0" || drives[0].ID == drives[2].ID {
		t.Fatalf("drive IDs must be unique paths: %+v", drives)
	}
	if !drives[2].InVolume {
		t.Fatal("a volume under one Storage that links a drive under a later Storage must mark it")
	}
}

func TestInventoryFailsRatherThanTruncatingStorage(t *testing.T) {
	a := "/redfish/v1/Systems/A"
	for name, mutate := range map[string]func(b *bmcStub){
		"more drives than the bound": func(b *bmcStub) {
			var drives []any
			for i := 0; i <= MaxInventoryDrives; i++ {
				p := fmt.Sprintf("%s/Storage/1/Drives/%d", a, i)
				drives = append(drives, map[string]string{"@odata.id": p})
				b.docs[p] = map[string]any{"SerialNumber": fmt.Sprintf("SN-%d", i)}
			}
			b.docs[a+"/Storage/1"].(map[string]any)["Drives"] = drives
		},
		"more volumes than the bound": func(b *bmcStub) {
			var volumes []any
			for i := 0; i <= MaxInventoryDrives; i++ {
				p := fmt.Sprintf("%s/Storage/1/Volumes/v%d", a, i)
				volumes = append(volumes, map[string]string{"@odata.id": p})
				b.docs[p] = map[string]any{"RAIDType": "None"}
			}
			b.docs[a+"/Storage/1/Volumes"] = map[string]any{"Members": volumes}
		},
		"more storage than the bound": func(b *bmcStub) {
			var storages []any
			for i := 0; i <= maxInventoryStorage; i++ {
				p := fmt.Sprintf("%s/Storage/s%d", a, i)
				storages = append(storages, map[string]string{"@odata.id": p})
				b.docs[p] = map[string]any{}
			}
			b.docs[a+"/Storage"] = map[string]any{"Members": storages}
		},
		"a page past the page bound": func(b *bmcStub) {
			b.docs[a+"/Storage"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/Storage/1"}}, "Members@odata.nextLink": a + "/Storage?page=1"}
			for i := 1; i <= maxCollectionPages; i++ {
				b.docs[fmt.Sprintf("%s/Storage?page=%d", a, i)] = map[string]any{"Members": []any{}, "Members@odata.nextLink": fmt.Sprintf("%s/Storage?page=%d", a, i+1)}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withStorage(b)
			mutate(b)
			if _, err := stubClient(t, b, 5*time.Second).Inventory(context.Background()); err == nil {
				t.Fatal("storage beyond a bound must fail the inventory, not truncate it")
			}
		})
	}
}

func withChassisDrives(b *bmcStub, linkFromSystem bool) {
	a, c := "/redfish/v1/Systems/A", "/redfish/v1/Chassis/1"
	b.docs[a].(map[string]any)["Storage"] = map[string]string{"@odata.id": a + "/Storage"}
	b.docs[a+"/Storage"] = map[string]any{"Members": []any{map[string]string{"@odata.id": a + "/Storage/NVMe"}}}
	b.docs[a+"/Storage/NVMe"] = map[string]any{"Id": "NVMe", "Drives": []any{}, "Links": map[string]any{"Enclosures": []any{}}}
	b.docs["/redfish/v1/"].(map[string]any)["Chassis"] = map[string]string{"@odata.id": "/redfish/v1/Chassis"}
	b.docs["/redfish/v1/Chassis"] = map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Chassis/0"}, map[string]string{"@odata.id": c}}}
	b.docs["/redfish/v1/Chassis/0"] = map[string]any{"Id": "0", "Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/B"}}}}
	b.docs[c] = map[string]any{"Id": "1", "Drives": map[string]string{"@odata.id": c + "/Drives"},
		"Links": map[string]any{"ComputerSystems": []any{map[string]string{"@odata.id": a}}}}
	if linkFromSystem {
		b.docs[a].(map[string]any)["Links"] = map[string]any{"Chassis": []any{map[string]string{"@odata.id": c}}}
	}
	b.docs[c+"/Drives"] = map[string]any{"Members": []any{map[string]string{"@odata.id": c + "/Drives/M.2-1"}, map[string]string{"@odata.id": c + "/Drives/M.2-2"},
		map[string]string{"@odata.id": c + "/Drives/Bay-3"}}}
	drive := func(id, serial string) map[string]any {
		return map[string]any{"Id": id, "Name": id, "SerialNumber": serial, "Model": "EXAMPLE-M2-960", "Revision": "EX2.0", "Protocol": "NVMe", "MediaType": "SSD",
			"CapacityBytes": 960000000000, "EncryptionStatus": "Unencrypted", "Status": map[string]any{"State": "Enabled", "Health": "OK"},
			"Links": map[string]any{"Volumes": []any{}}}
	}
	b.docs[c+"/Drives/M.2-1"] = drive("M.2-1", "EXAMPLE-SN-M2A")
	b.docs[c+"/Drives/M.2-2"] = drive("M.2-2", "EXAMPLE-SN-M2B")
	b.docs[c+"/Drives/Bay-3"] = map[string]any{"Id": "Bay-3", "Status": map[string]any{"State": "Absent"}}
}

func TestInventoryReadsChassisDrivesWhenStorageListsNone(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked from the system %v", linked), func(t *testing.T) {
			b := newStub()
			withChassisDrives(b, linked)
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			a := inv.Systems[0]
			if !a.StorageReported || len(a.Drives) != 2 {
				t.Fatalf("system A drives = %+v (reported %v)", a.Drives, a.StorageReported)
			}
			want := Drive{ID: "Chassis/1/Drives/M.2-1", SerialNumber: "EXAMPLE-SN-M2A", Model: "EXAMPLE-M2-960", Revision: "EX2.0", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 960000000000, EncryptionStatus: "Unencrypted"}
			if a.Drives[0] != want || a.Drives[1].SerialNumber != "EXAMPLE-SN-M2B" {
				t.Fatalf("chassis drives = %+v", a.Drives)
			}
			if other := inv.Systems[1]; other.StorageReported || other.Drives != nil {
				t.Fatalf("a System that links no Storage stays unknown: %+v", other)
			}
			if linked && b.count("GET /redfish/v1/Chassis/0") != 0 {
				t.Fatal("a System that links its Chassis needs no search of the Chassis collection")
			}
			if b.count("GET ") != len(b.requests) {
				t.Fatalf("discovery must only GET: %v", b.requests)
			}
		})
	}
}

func TestInventoryPrefersStorageDrivesOverChassisDrives(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	withStorage(b)
	c := "/redfish/v1/Chassis/1"
	b.docs[c+"/Drives"] = map[string]any{"Members": []any{map[string]string{"@odata.id": c + "/Drives/0"}}}
	b.docs[c+"/Drives/0"] = b.docs["/redfish/v1/Systems/A/Storage/1/Drives/0"]
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drives := inv.Systems[0].Drives
	if len(drives) != 2 || drives[0].ID != "Storage/1/Drives/0" || drives[1].ID != "Storage/1/Drives/1" {
		t.Fatalf("a drive Storage lists must be recorded once, from Storage: %+v", drives)
	}
	if b.count("GET "+c) != 0 {
		t.Fatal("a System whose Storage lists drives must not read its Chassis")
	}
}

func TestInventoryLeavesStorageUnknownWithoutChassisDrives(t *testing.T) {
	a := "/redfish/v1/Systems/A"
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
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if s := inv.Systems[0]; s.StorageReported || len(s.Drives) != 0 {
				t.Fatalf("system %s = %+v", a, s)
			}
		})
	}
}

func TestInventoryRefusesForeignOrPartialChassisDrives(t *testing.T) {
	a, c := "/redfish/v1/Systems/A", "/redfish/v1/Chassis/1"
	for name, mutate := range map[string]func(b *bmcStub){
		"chassis link outside the chassis collection": func(b *bmcStub) {
			b.docs[a].(map[string]any)["Links"] = map[string]any{"Chassis": []any{map[string]string{"@odata.id": "/redfish/v1/Managers/1"}}}
		},
		"drives outside the chassis": func(b *bmcStub) {
			b.docs[c].(map[string]any)["Drives"] = map[string]string{"@odata.id": "/redfish/v1/Chassis/0/Drives"}
		},
		"more drives than the bound": func(b *bmcStub) {
			var drives []any
			for i := 0; i <= MaxInventoryDrives; i++ {
				p := fmt.Sprintf("%s/Drives/%d", c, i)
				drives = append(drives, map[string]string{"@odata.id": p})
				b.docs[p] = map[string]any{"SerialNumber": fmt.Sprintf("SN-%d", i)}
			}
			b.docs[c+"/Drives"] = map[string]any{"Members": drives}
		},
		"more linked chassis than the bound": func(b *bmcStub) {
			var chassis []any
			for i := 0; i <= maxInventoryStorage; i++ {
				chassis = append(chassis, map[string]string{"@odata.id": fmt.Sprintf("/redfish/v1/Chassis/c%d", i)})
			}
			b.docs[a].(map[string]any)["Links"] = map[string]any{"Chassis": chassis}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newStub()
			withChassisDrives(b, true)
			mutate(b)
			if _, err := stubClient(t, b, 5*time.Second).Inventory(context.Background()); err == nil {
				t.Fatal("a foreign or partial Chassis drive read must fail the whole inventory")
			}
		})
	}
}

func TestInventoryReadsAChassisLinkedTwiceOnce(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	a, c := "/redfish/v1/Systems/A", "/redfish/v1/Chassis/1"
	b.docs[a].(map[string]any)["Links"] = map[string]any{"Chassis": []any{map[string]string{"@odata.id": c}, map[string]string{"@odata.id": c}}}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if drives := inv.Systems[0].Drives; len(drives) != 2 {
		t.Fatalf("a Chassis linked twice must be read once: %+v", drives)
	}
}

func TestInventoryKeepsStorageEmptyWhenChassisListsNoDrives(t *testing.T) {
	b := newStub()
	withChassisDrives(b, true)
	b.docs["/redfish/v1/Chassis/1/Drives"] = map[string]any{"Members": []any{}}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s := inv.Systems[0]; !s.StorageReported || s.Drives == nil || len(s.Drives) != 0 {
		t.Fatalf("a Chassis Drives collection with no members is a reported empty list: %+v", s)
	}
}

func TestInventoryReadsProcessorAndMemorySummaries(t *testing.T) {
	b := newStub()
	a := b.docs["/redfish/v1/Systems/A"].(map[string]any)
	a["ProcessorSummary"] = map[string]any{"Model": "Example CPU", "Count": 2, "CoreCount": 64, "LogicalProcessorCount": 128, "Status": map[string]any{"Health": "OK"}}
	a["MemorySummary"] = map[string]any{"TotalSystemMemoryGiB": 512}
	sysB := b.docs["/redfish/v1/Systems/B"].(map[string]any)
	sysB["ProcessorSummary"] = map[string]any{"Count": "two"}
	sysB["MemorySummary"] = map[string]any{"TotalSystemMemoryGiB": "lots"}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := inv.Systems[0]
	if got.Processors == nil || got.Processors.Model != "Example CPU" || *got.Processors.Count != 2 || *got.Processors.CoreCount != 64 || *got.Processors.LogicalProcessorCount != 128 {
		t.Fatalf("processors = %+v", got.Processors)
	}
	if got.MemoryGiB == nil || *got.MemoryGiB != 512 {
		t.Fatalf("memory = %v", got.MemoryGiB)
	}
	other := inv.Systems[1]
	if other.Processors != nil || other.MemoryGiB != nil || other.ID != "B" {
		t.Fatalf("off-schema summaries = %+v, %v", other.Processors, other.MemoryGiB)
	}
}

func TestInventoryRecordsAStorageBayReportedAbsent(t *testing.T) {
	b := newStub()
	withStorage(b)
	a := "/redfish/v1/Systems/A"
	b.docs[a+"/Storage/1/Drives/1"] = map[string]any{"Id": "1", "Protocol": "USB", "MediaType": "HDD", "Status": map[string]any{"State": "Absent"}}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drives := inv.Systems[0].Drives
	if len(drives) != 2 || drives[0].Absent || !drives[1].Absent || drives[1].CapacityBytes != 0 {
		t.Fatalf("drives = %+v", drives)
	}
}
