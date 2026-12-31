package redfish

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ast2600RAIDStorage is a synthetic, redacted storage tree as an AST2600 BMC
// serves it: a HA-RAID controller with no volume, which lists two boot drives
// under its storage enclosure that the host cannot see, and an NVMe Storage
// that lists eight backplane drives the host addresses.
//
//go:embed testdata/ast2600-raid-storage.json
var ast2600RAIDStorage []byte

const (
	haRAID     = "/redfish/v1/Systems/1/Storage/HA-RAID"
	raidBay0   = "/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0"
	raidBay1   = "/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.1"
	backplane0 = "/redfish/v1/Chassis/NVMeSSD.0.Group.0.StorageBackplane/Drives/Disk.Bay.0"
	ast2600ID  = "00000000-0000-4000-8000-000000000003"
)

func raidStub(t *testing.T) *bmcStub {
	t.Helper()
	var fixture struct{ Docs map[string]any }
	if err := json.Unmarshal(ast2600RAIDStorage, &fixture); err != nil {
		t.Fatal(err)
	}
	return &bmcStub{docs: fixture.Docs, headers: map[string]http.Header{}, status: map[string]int{}, hold: map[string]time.Duration{}}
}

func raidSystem() System { return System{Path: "/redfish/v1/Systems/1", ID: "1", UUID: ast2600ID} }

// The drives the HA-RAID controller lists are marked behind it, from its
// RAID types; the backplane drives are not, though both sit in enclosures.
func TestInventoryMarksTheAST2600HARAIDDrivesBehindTheirController(t *testing.T) {
	inv, err := stubClient(t, raidStub(t), 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Systems) != 1 || len(inv.Systems[0].Drives) != 10 {
		t.Fatalf("systems %+v", inv.Systems)
	}
	behind := map[string]bool{}
	for _, drive := range inv.Systems[0].Drives {
		if drive.InVolume || drive.Absent || drive.SerialNumber == "" || drive.CapacityBytes <= 0 {
			t.Fatalf("drive %+v", drive)
		}
		behind[drive.ID] = drive.BehindRAIDController
	}
	for id, want := range map[string]bool{
		strings.TrimPrefix(raidBay0, "/redfish/v1/"):                   true,
		strings.TrimPrefix(raidBay1, "/redfish/v1/"):                   true,
		strings.TrimPrefix(backplane0, "/redfish/v1/"):                 false,
		"Chassis/NVMeSSD.1.Group.0.StorageBackplane/Drives/Disk.Bay.7": false,
	} {
		if got, ok := behind[id]; !ok || got != want {
			t.Errorf("drive %s: behind a RAID controller %v (listed %v), want %v", id, got, ok, want)
		}
	}
}

func TestRAIDControllerSignals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(b *bmcStub)
		want bool
	}{
		"inline RAID types": {func(*bmcStub) {}, true},
		"controllers collection": {func(b *bmcStub) {
			doc := b.docs[haRAID].(map[string]any)
			delete(doc, "StorageControllers")
			doc["Controllers"] = map[string]string{"@odata.id": haRAID + "/Controllers"}
			b.docs[haRAID+"/Controllers"] = map[string]any{"Members": []any{map[string]string{"@odata.id": haRAID + "/Controllers/0"}}}
			b.docs[haRAID+"/Controllers/0"] = map[string]any{"SupportedRAIDTypes": []string{"RAID1"}}
		}, true},
		// A Supermicro HA-RAID controller, as its BMC serves it: no RAID
		// types anywhere, and an OEM action that creates a volume.
		"a CreateVolume action and no RAID types": {func(b *bmcStub) { supermicroHARAID(b, haRAID) }, true},
		"a CreateVolume action outside the Storage": {func(b *bmcStub) {
			supermicroHARAID(b, "/redfish/v1/Systems/1/Storage/NVMeSSD")
		}, false},
		"a CreateVolume action and no Volumes": {func(b *bmcStub) {
			supermicroHARAID(b, haRAID)
			delete(b.docs[haRAID].(map[string]any), "Volumes")
		}, false},
		"a CreateVolume action and a volume": {func(b *bmcStub) {
			supermicroHARAID(b, haRAID)
			b.docs[haRAID+"/Volumes"] = map[string]any{"Members": []any{map[string]string{"@odata.id": haRAID + "/Volumes/1"}}}
			b.docs[haRAID+"/Volumes/1"] = map[string]any{"RAIDType": "RAID1", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": raidBay1}}}}
		}, false},
		"only None": {func(b *bmcStub) {
			b.docs[haRAID].(map[string]any)["StorageControllers"] = []any{map[string]any{"SupportedRAIDTypes": []string{"None"}}}
		}, false},
		"off-schema controllers": {func(b *bmcStub) {
			b.docs[haRAID].(map[string]any)["StorageControllers"] = "broken"
		}, false},
		// A volume shows the host a disk, so Fleet no longer knows what the
		// host sees; the drives are planned as before this signal existed.
		"the controller holds a volume": {func(b *bmcStub) {
			b.docs[haRAID+"/Volumes"] = map[string]any{"Members": []any{map[string]string{"@odata.id": haRAID + "/Volumes/1"}}}
			b.docs[haRAID+"/Volumes/1"] = map[string]any{"RAIDType": "RAID1", "Links": map[string]any{"Drives": []any{map[string]string{"@odata.id": raidBay1}}}}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := raidStub(t)
			tc.edit(b)
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, drive := range inv.Systems[0].Drives {
				if drive.ID == strings.TrimPrefix(raidBay0, "/redfish/v1/") && drive.BehindRAIDController != tc.want {
					t.Fatalf("behind a RAID controller %v, want %v", drive.BehindRAIDController, tc.want)
				}
			}
		})
	}
}

// failControllers makes the BMC answer the read of storage's controllers with
// an error.
func failControllers(b *bmcStub, storage string) {
	doc := b.docs[storage].(map[string]any)
	delete(doc, "StorageControllers")
	doc["Controllers"] = map[string]string{"@odata.id": storage + "/Controllers"}
	b.status["GET "+storage+"/Controllers"] = http.StatusInternalServerError
}

// supermicroHARAID gives the HA-RAID Storage the shape a Supermicro BMC
// serves: a Controllers collection whose controller lists no RAID types, and
// an OEM CreateVolume action targeted under target.
func supermicroHARAID(b *bmcStub, target string) {
	doc := b.docs[haRAID].(map[string]any)
	delete(doc, "StorageControllers")
	doc["Controllers"] = map[string]string{"@odata.id": haRAID + "/Controllers"}
	doc["Actions"] = map[string]any{"Oem": map[string]any{"#SmcStorage.CreateVolume": map[string]string{"target": target + "/Actions/Oem/SmcStorage.CreateVolume"}}}
	b.docs[haRAID+"/Controllers"] = map[string]any{"Members": []any{map[string]string{"@odata.id": haRAID + "/Controllers/1"}}}
	b.docs[haRAID+"/Controllers/1"] = map[string]any{"Model": "EXAMPLE-RAID", "SupportedRAIDTypes": nil, "SupportedDeviceProtocols": []string{"SATA", "SAS"}}
}

// A RAID-capable controller in passthrough lists drives the host addresses.
// Only the HA-RAID storage enclosure layout is read as hidden, so these stay
// drives the host addresses, as every drive was before discovery read RAID
// controllers.
func TestInventoryLeavesPassthroughDrivesOnTheHost(t *testing.T) {
	const integrated = "/redfish/v1/Systems/1/Storage/RAID.Integrated"
	b := raidStub(t)
	b.docs["/redfish/v1/Systems/1/Storage/NVMeSSD"].(map[string]any)["StorageControllers"] = []any{map[string]any{"SupportedRAIDTypes": []string{"RAID0", "RAID1", "RAID10"}}}
	storage := b.docs["/redfish/v1/Systems/1/Storage"].(map[string]any)
	storage["Members"] = append(storage["Members"].([]any), map[string]string{"@odata.id": integrated})
	storage["Members@odata.count"] = 3
	b.docs[integrated] = map[string]any{
		"StorageControllers": []any{map[string]any{"SupportedRAIDTypes": []string{"RAID1", "RAID5"}}},
		"Drives":             []any{map[string]string{"@odata.id": integrated + "/Drives/Disk.0"}},
	}
	b.docs[integrated+"/Drives/Disk.0"] = map[string]any{"SerialNumber": "EXAMPLE-JBOD-0001", "Model": "EXAMPLE-JBOD-960", "Protocol": "SATA", "MediaType": "SSD", "CapacityBytes": 960197124096}
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Systems[0].Drives) != 11 {
		t.Fatalf("drives %+v", inv.Systems[0].Drives)
	}
	for _, drive := range inv.Systems[0].Drives {
		want := drive.ID == strings.TrimPrefix(raidBay0, "/redfish/v1/") || drive.ID == strings.TrimPrefix(raidBay1, "/redfish/v1/")
		if drive.BehindRAIDController != want {
			t.Errorf("drive %s: behind a RAID controller %v, want %v", drive.ID, drive.BehindRAIDController, want)
		}
	}
}

// A Storage's controllers matter only to the drives Fleet erases through the
// BMC. A Storage that lists none gives its drives though that read fails; one
// that lists any leaves storage unreported, as an unmarked drive would be planned as
// one the host addresses.
func TestInventoryNeedsControllersOnlyForDrivesErasedThroughTheBMC(t *testing.T) {
	for name, tc := range map[string]struct {
		storage string
		fails   bool
	}{
		"no such drive": {"/redfish/v1/Systems/1/Storage/NVMeSSD", false},
		"such a drive":  {haRAID, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := raidStub(t)
			failControllers(b, tc.storage)
			inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
			if err != nil || len(inv.Systems) != 1 {
				t.Fatalf("systems %+v, err %v", inv.Systems, err)
			}
			if tc.fails {
				if inv.Systems[0].StorageReported || len(inv.Systems[0].Drives) != 0 {
					t.Fatalf("storage reported from unreadable controllers: %+v", inv.Systems[0])
				}
				return
			}
			if !inv.Systems[0].StorageReported || len(inv.Systems[0].Drives) != 10 {
				t.Fatalf("system %+v", inv.Systems[0])
			}
			for _, drive := range inv.Systems[0].Drives {
				want := drive.ID == strings.TrimPrefix(raidBay0, "/redfish/v1/") || drive.ID == strings.TrimPrefix(raidBay1, "/redfish/v1/")
				if drive.BehindRAIDController != want {
					t.Errorf("drive %s: behind a RAID controller %v, want %v", drive.ID, drive.BehindRAIDController, want)
				}
			}
		})
	}
}

func TestRAIDStorageReadsTheControllerDrivesAndVolumes(t *testing.T) {
	b := raidStub(t)
	client := stubClient(t, b, 5*time.Second)
	storages, err := client.RAIDStorage(context.Background(), raidSystem())
	if err != nil {
		t.Fatal(err)
	}
	if len(storages) != 1 || storages[0].Path != haRAID || len(storages[0].Volumes) != 0 || len(storages[0].Drives) != 2 ||
		storages[0].Drives[0] != (RAIDDrive{Path: raidBay0, SerialNumber: "EXAMPLE-RAID-0001", CapacityBytes: 1920383410176}) {
		t.Fatalf("storages %+v", storages)
	}
	b.docs[haRAID+"/Volumes"] = map[string]any{"Members": []any{map[string]string{"@odata.id": haRAID + "/Volumes/1"}}}
	if storages, err = client.RAIDStorage(context.Background(), raidSystem()); err != nil || len(storages[0].Volumes) != 1 {
		t.Fatalf("a volume must be reported: %+v %v", storages, err)
	}
	if b.count("POST") != 0 || b.count("PATCH") != 0 {
		t.Fatal("reading the controllers sent something")
	}
}

// Finding a drive to erase needs the controllers of the Storage that lists it
// to be readable, and no other Storage's. Another whose controllers cannot be
// read is kept, with its drives and volumes, so the caller can check them.
func TestRAIDStorageNeedsControllersOnlyOfAStorageItErasesFrom(t *testing.T) {
	const unrelated = "/redfish/v1/Systems/1/Storage/NVMeSSD"
	b := raidStub(t)
	failControllers(b, unrelated)
	b.docs[unrelated].(map[string]any)["Volumes"] = map[string]string{"@odata.id": unrelated + "/Volumes"}
	b.docs[unrelated+"/Volumes"] = map[string]any{"Members": []any{map[string]string{"@odata.id": unrelated + "/Volumes/1"}}}
	storages, err := stubClient(t, b, 5*time.Second).RAIDStorage(context.Background(), raidSystem())
	if err != nil || len(storages) != 2 {
		t.Fatalf("an unrelated Storage's controllers: storages %+v, err %v", storages, err)
	}
	for _, storage := range storages {
		drives, volumes := 2, 0
		if storage.Path == unrelated {
			drives, volumes = 8, 1
		}
		if len(storage.Drives) != drives || len(storage.Volumes) != volumes {
			t.Fatalf("storage %+v, want %d drives and %d volumes", storage, drives, volumes)
		}
	}
	b = raidStub(t)
	failControllers(b, haRAID)
	want := Status{Code: http.StatusInternalServerError}
	if storages, err = stubClient(t, b, 5*time.Second).RAIDStorage(context.Background(), raidSystem()); !errors.Is(err, want) || storages != nil {
		t.Fatalf("the drives' own controllers: storages %+v, err %v; want %v", storages, err, want)
	}
}

// The site finds a Supermicro HA-RAID controller from its CreateVolume
// action, as discovery does, and no controller without one.
func TestRAIDStorageReadsASupermicroHARAIDController(t *testing.T) {
	b := raidStub(t)
	supermicroHARAID(b, haRAID)
	client := stubClient(t, b, 5*time.Second)
	storages, err := client.RAIDStorage(context.Background(), raidSystem())
	if err != nil || len(storages) != 1 || storages[0].Path != haRAID || len(storages[0].Drives) != 2 {
		t.Fatalf("storages %+v %v", storages, err)
	}
	delete(b.docs[haRAID].(map[string]any), "Actions")
	if storages, err = client.RAIDStorage(context.Background(), raidSystem()); err != nil || len(storages) != 0 {
		t.Fatalf("a controller with no RAID types and no CreateVolume is not RAID: %+v %v", storages, err)
	}
}

func TestSecureErasableNamesOnlyHARAIDDrives(t *testing.T) {
	for path, want := range map[string]bool{
		raidBay0:   true,
		raidBay1:   true,
		backplane0: false,
		"/redfish/v1/Chassis/NVMe.HA-RAID.0/Drives/Disk.Bay.0":                        false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives":                     false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0/Actions":  false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0/":         false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0?x=1":      false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/../NVMeSSD.0/Drives/Disk.0": false,
		"/redfish/v1/Systems/1/Storage/HA-RAID/Drives/Disk.Bay.0":                     false,
		"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/NVMeSSD.Bay.0":       false,
		"/redfish/v1/Chassis/HA-RAID.NVMeSSD.0/Drives/Disk.Bay.0":                     false,
	} {
		if got := SecureErasable(path); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
}

// eraseBMC answers the SecureErase POST and the task reads as a test sets.
type eraseBMC struct {
	*bmcStub
	mu     sync.Mutex
	answer func(w http.ResponseWriter)
	tasks  map[string]func(w http.ResponseWriter)
	posts  []string
}

func (e *eraseBMC) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	answer, task := e.answer, e.tasks[r.URL.Path]
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Actions/Drive.SecureErase") {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body) != 0 {
			e.posts = append(e.posts, "non-empty body")
		}
		e.posts = append(e.posts, r.URL.Path)
		e.mu.Unlock()
		answer(originWriter{w, "http://" + r.Host})
		return
	}
	e.mu.Unlock()
	if r.Method == http.MethodGet && task != nil {
		task(w)
		return
	}
	e.bmcStub.ServeHTTP(w, r)
}

// originWriter replaces {origin} in a Location the test sets with the stub's
// own scheme, host and port.
type originWriter struct {
	http.ResponseWriter
	origin string
}

func (o originWriter) WriteHeader(code int) {
	if l := o.Header().Get("Location"); l != "" {
		o.Header().Set("Location", strings.ReplaceAll(l, "{origin}", o.origin))
	}
	o.ResponseWriter.WriteHeader(code)
}

func eraseClient(t *testing.T, e *eraseBMC) *Client {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, "operator", "synthetic-secret", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func reply(code int, header http.Header, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for k, v := range header {
			w.Header()[k] = v
		}
		if body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func TestSecureEraseDriveFindsTheTask(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(w http.ResponseWriter)
		want   EraseTask
		err    error
	}{
		"task in the body": {reply(http.StatusOK, nil, `{"@odata.id":"/redfish/v1/TaskService/Tasks/7","TaskState":"Running"}`), EraseTask{URI: "/redfish/v1/TaskService/Tasks/7"}, nil},
		"task in the body of a 202": {reply(http.StatusAccepted, http.Header{"Location": {"/redfish/v1/Other"}}, `{"@odata.id":"/redfish/v1/TaskService/Tasks/9"}`),
			EraseTask{URI: "/redfish/v1/TaskService/Tasks/9"}, nil},
		"202 and a task Location": {reply(http.StatusAccepted, http.Header{"Location": {"{origin}/redfish/v1/TaskService/Tasks/8"}}, ""),
			EraseTask{URI: "/redfish/v1/TaskService/Tasks/8"}, nil},
		"202 and a relative task Location": {reply(http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskService/Tasks/8"}}, ""),
			EraseTask{URI: "/redfish/v1/TaskService/Tasks/8"}, nil},
		"a Location on another host": {reply(http.StatusAccepted, http.Header{"Location": {"https://bmc.example.invalid/redfish/v1/TaskService/Tasks/8"}}, ""),
			EraseTask{}, ErrEraseUnknown},
		"a Location on another port": {reply(http.StatusAccepted, http.Header{"Location": {"http://127.0.0.1:1/redfish/v1/TaskService/Tasks/8"}}, ""),
			EraseTask{}, ErrEraseUnknown},
		"202 and a monitor Location": {reply(http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskService/Tasks/8/Monitor"}}, ""),
			EraseTask{URI: "/redfish/v1/TaskService/Tasks/8/Monitor", Monitor: true}, nil},
		"202 and another monitor": {reply(http.StatusAccepted, http.Header{"Location": {"/redfish/v1/TaskMonitors/abc"}}, ""),
			EraseTask{URI: "/redfish/v1/TaskMonitors/abc", Monitor: true}, nil},
		"202 naming no task":  {reply(http.StatusAccepted, nil, `{}`), EraseTask{}, ErrEraseUnknown},
		"204 naming no task":  {reply(http.StatusNoContent, nil, ""), EraseTask{}, ErrEraseUnknown},
		"200 naming no task":  {reply(http.StatusOK, nil, `{"@odata.id":"/redfish/v1/Chassis/HA-RAID.0.StorageEnclosure.0/Drives/Disk.Bay.0"}`), EraseTask{}, ErrEraseUnknown},
		"a Location off-root": {reply(http.StatusAccepted, http.Header{"Location": {"/elsewhere/1"}}, ""), EraseTask{}, ErrEraseUnknown},
		"BMC error":           {reply(http.StatusInternalServerError, nil, `{"error":{}}`), EraseTask{}, ErrEraseUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			e := &eraseBMC{bmcStub: raidStub(t), answer: tc.answer}
			task, err := eraseClient(t, e).SecureEraseDrive(context.Background(), raidBay0)
			if !errors.Is(err, tc.err) || task != tc.want {
				t.Fatalf("task %+v, err %v; want %+v, %v", task, err, tc.want, tc.err)
			}
			noSecret(t, err)
			if len(e.posts) != 1 || e.posts[0] != raidBay0+"/Actions/Drive.SecureErase" {
				t.Fatalf("posts %v, want one empty POST to the drive's action", e.posts)
			}
		})
	}
}

// A drive on an NVMe backplane is never sent SecureErase: on one firmware
// its task stays Starting until the BMC restarts.
func TestSecureEraseDriveRefusesABackplaneDriveSendingNothing(t *testing.T) {
	for _, path := range []string{backplane0, "/redfish/v1/Chassis/NVMe.0/Drives/0", "/redfish/v1/Systems/1/Storage/HA-RAID/Drives/0"} {
		e := &eraseBMC{bmcStub: raidStub(t), answer: reply(http.StatusOK, nil, `{"@odata.id":"/redfish/v1/TaskService/Tasks/7"}`)}
		if _, err := eraseClient(t, e).SecureEraseDrive(context.Background(), path); !errors.Is(err, ErrEraseRefused) {
			t.Fatalf("%s: %v", path, err)
		}
		if len(e.posts) != 0 || e.count("POST") != 0 {
			t.Fatalf("%s: something was sent: %v", path, e.posts)
		}
	}
}

func TestEraseTaskStateRules(t *testing.T) {
	const task = "/redfish/v1/TaskService/Tasks/7"
	const monitor = "/redfish/v1/TaskService/Tasks/7/Monitor"
	const other = "/redfish/v1/TaskMonitors/abc"
	for name, tc := range map[string]struct {
		task   EraseTask
		answer func(w http.ResponseWriter)
		done   bool
		err    error
		// state is what the task itself answers, when it differs from answer.
		state func(w http.ResponseWriter)
	}{
		"completed":                       {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"OK"}`), true, nil, nil},
		"completed with no status":        {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Completed"}`), true, nil, nil},
		"completed Critical":              {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"Critical"}`), false, ErrTaskFailed, nil},
		"running":                         {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Running","TaskStatus":"OK"}`), false, nil, nil},
		"starting":                        {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Starting"}`), false, nil, nil},
		"exception":                       {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Exception","TaskStatus":"Critical"}`), false, ErrTaskFailed, nil},
		"killed":                          {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Killed"}`), false, ErrTaskFailed, nil},
		"no TaskState":                    {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskStatus":"OK"}`), false, ErrTaskUnreadable, nil},
		"unknown TaskState":               {EraseTask{URI: task}, reply(http.StatusOK, nil, `{"TaskState":"Finished"}`), false, ErrTaskUnreadable, nil},
		"task gone":                       {EraseTask{URI: task}, reply(http.StatusNotFound, nil, `{"error":{}}`), false, Status{Code: http.StatusNotFound}, nil},
		"monitor running":                 {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusAccepted, nil, ""), false, nil, nil},
		"monitor done, task completed":    {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNoContent, nil, ""), true, nil, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"OK"}`)},
		"monitor done, task body garbled": {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, `{"Messages":[]}`), false, ErrTaskUnreadable, reply(http.StatusOK, nil, `<html>error</html>`)},
		"monitor done, task has no state": {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNoContent, nil, ""), false, ErrTaskUnreadable, reply(http.StatusOK, nil, `{"TaskStatus":"OK"}`)},
		"monitor done, task still runs":   {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNoContent, nil, ""), false, nil, reply(http.StatusOK, nil, `{"TaskState":"Running"}`)},
		"monitor done, task failed":       {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, ""), false, ErrTaskFailed, reply(http.StatusOK, nil, `{"TaskState":"Exception","TaskStatus":"Critical"}`)},
		"monitor done, task gone":         {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNoContent, nil, ""), false, Status{Code: http.StatusNotFound}, reply(http.StatusNotFound, nil, `{"error":{}}`)},
		"monitor done, garbled body":      {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, `<html>error</html>`), false, ErrTaskUnreadable, reply(http.StatusOK, nil, `{}`)},
		"other monitor done, no task":     {EraseTask{URI: other, Monitor: true}, reply(http.StatusNoContent, nil, ""), false, ErrTaskUnreadable, nil},
		"monitor answering a task":        {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"OK"}`), true, nil, nil},
		"monitor answering a failed task": {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"Critical"}`), false, ErrTaskFailed, nil},
		"monitor answering no state":      {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusOK, nil, `{"TaskState":""}`), false, ErrTaskUnreadable, nil},
		"monitor gone":                    {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNotFound, nil, `{"error":{}}`), false, ErrTaskUnreadable, nil},
		"monitor gone for good":           {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusGone, nil, `{"error":{}}`), false, ErrTaskUnreadable, nil},
		"monitor error":                   {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, Status{Code: http.StatusInternalServerError}, nil},
		"monitor unavailable":             {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusServiceUnavailable, nil, `{"error":{}}`), false, Status{Code: http.StatusServiceUnavailable}, nil},
		"monitor refusing the login":      {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusUnauthorized, nil, `{"error":{}}`), false, ErrUnauthorized, nil},
		"monitor error, task refuses it":  {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, ErrUnauthorized, reply(http.StatusUnauthorized, nil, `{"error":{}}`)},
		"monitor not implemented":         {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusNotImplemented, nil, `{"error":{}}`), false, ErrTaskUnreadable, reply(http.StatusOK, nil, `{"TaskState":"Running"}`)},
		"monitor error, task completed":   {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, Status{Code: http.StatusInternalServerError}, reply(http.StatusOK, nil, `{"TaskState":"Completed","TaskStatus":"OK"}`)},
		"monitor error, task still runs":  {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, nil, reply(http.StatusOK, nil, `{"TaskState":"Running"}`)},
		"monitor error, task failed":      {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, ErrTaskFailed, reply(http.StatusOK, nil, `{"TaskState":"Killed"}`)},
		"monitor error, task no state":    {EraseTask{URI: monitor, Monitor: true}, reply(http.StatusInternalServerError, nil, `{"error":{}}`), false, Status{Code: http.StatusInternalServerError}, reply(http.StatusOK, nil, `{}`)},
		"a task off-root":                 {EraseTask{URI: "/elsewhere/7"}, reply(http.StatusOK, nil, `{"TaskState":"Completed"}`), false, ErrTaskUnreadable, nil},
	} {
		t.Run(name, func(t *testing.T) {
			state := tc.answer
			if tc.state != nil {
				state = tc.state
			}
			e := &eraseBMC{bmcStub: raidStub(t), tasks: map[string]func(http.ResponseWriter){task: state, monitor: tc.answer, other: tc.answer}}
			outcome, err := eraseClient(t, e).EraseTaskState(context.Background(), tc.task)
			if outcome.Done != tc.done || !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
				t.Fatalf("outcome %+v, err %v; want done %v, err %v", outcome, err, tc.done, tc.err)
			}
		})
	}
}

func TestRunningTask(t *testing.T) {
	b := raidStub(t)
	client := stubClient(t, b, 5*time.Second)
	if running, err := client.RunningTask(context.Background()); err != nil || running != "" {
		t.Fatalf("the fixture's task ended: %q %v", running, err)
	}
	b.docs["/redfish/v1/TaskService/Tasks"] = map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/TaskService/Tasks/1"}, map[string]string{"@odata.id": "/redfish/v1/TaskService/Tasks/2"}}}
	b.docs["/redfish/v1/TaskService/Tasks/2"] = map[string]any{"Name": "Storage-Disk Erase", "TaskState": "Starting"}
	if running, err := client.RunningTask(context.Background()); err != nil || running != "/redfish/v1/TaskService/Tasks/2" {
		t.Fatalf("a task stuck Starting runs: %q %v", running, err)
	}
}
