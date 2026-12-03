package redfishwork

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	"golang.org/x/crypto/ssh"
)

func TestProtectedBootExcludesLegacyDeliveryAcrossRestart(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		purpose          BootPurpose
		runtimeAdmission string
		legacy           bool
	}{
		{"protected", BootPurposeRuntimeInstaller, "runtime-admissions", false},
		{"protected without runtime record", BootPurposeRuntimeInstaller, "", false},
		{"old runtime record", "", "runtime-admissions", false},
		{"historical v2 runtime record", "", "runtime-admissions-v2", false},
		{"v3 runtime record", "", "runtime-admissions-v3", false},
		{"fixed authorization runtime record", "", runtimeAdmissionsV2, false},
		{"unknown purpose", "future-transport", "", false},
		{"legacy", "", "", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			delivery, assignment, boot, _ := installerDeliveryFixture(t)
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			store, err := site.OpenStore(root, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Raise(assignment.Device, assignment.Fence); err != nil {
				t.Fatal(err)
			}
			boot.Purpose, boot.Address = scenario.purpose, "192.0.2.10"
			if err := store.PutRecord(assignment.Device, assignment.Fence, bootRecords, boot.Operation, boot); err != nil {
				t.Fatal(err)
			}
			if scenario.runtimeAdmission != "" {
				if err := store.PutRecord(assignment.Device, assignment.Fence, scenario.runtimeAdmission, boot.Operation, assignment); err != nil {
					t.Fatal(err)
				}
			}
			for _, restart := range []bool{false, true} {
				if restart {
					store, err = site.OpenStore(root, nil)
					if err != nil {
						t.Fatal(err)
					}
				}
				server := BootServer{Store: store, Origin: "http://boot.invalid", BootRoot: t.TempDir()}
				if _, open := server.open(Key(boot.Operation), boot.Token); open != scenario.legacy {
					t.Fatalf("legacy capability open=%v restart=%v", open, restart)
				}
				if _, open, err := OpenAdmission(store, boot.MAC, time.Now()); err != nil || open != scenario.legacy {
					t.Fatalf("MAC admission open=%v err=%v", open, err)
				}
				feed, err := server.Reservations()
				if err != nil || (len(feed.Reservations) == 1) != scenario.legacy {
					t.Fatalf("legacy reservations=%+v err=%v", feed, err)
				}
				paths := []string{"/pxe/" + strings.ReplaceAll(boot.MAC, ":", "-") + "/boot.ipxe"}
				if !scenario.legacy {
					for _, artifact := range []string{"kernel", "installer.gz", "seed.cpio"} {
						paths = append(paths, "/"+Key(boot.Operation)+"/"+boot.Token+"/"+artifact)
					}
				}
				for _, path := range paths {
					response := httptest.NewRecorder()
					server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
					want := http.StatusForbidden
					if scenario.legacy {
						want = http.StatusOK
					}
					if response.Code != want {
						t.Fatalf("legacy status=%d want=%d", response.Code, want)
					}
					if !scenario.legacy && strings.Contains(response.Body.String(), boot.Token) {
						t.Fatal("legacy route exposed capability")
					}
				}
				delivery.Store = store
				for _, resource := range []string{"config", "rootfs"} {
					request := httptest.NewRequest(http.MethodGet, delivery.Origin+"/runtime-install/"+Key(boot.Operation)+"/"+resource, nil)
					request.TLS = &tls.ConnectionState{}
					request.Header.Set("Authorization", "Bearer "+boot.Token)
					response := httptest.NewRecorder()
					delivery.Handler().ServeHTTP(response, request)
					want := http.StatusForbidden
					if scenario.purpose == BootPurposeRuntimeInstaller && scenario.runtimeAdmission == "runtime-admissions" {
						want = http.StatusOK
					}
					if response.Code != want {
						t.Fatalf("protected status=%d want=%d restart=%v", response.Code, want, restart)
					}
				}
			}
		})
	}
}

func TestRuntimeTransportGateCannotBeSatisfiedByNetworkOwner(t *testing.T) {
	store, receipts, assignment, _, _ := enrollmentFixture(t)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	adapter := RuntimeAdapter{Receipts: receipts, NetworkOwner: &orderedRuntime{}, Current: func(context.Context, site.Assignment) error {
		t.Fatal("authority called before transport gate")
		return nil
	}}
	adapter.Signer = signer
	for _, attempt := range []string{"initial", "restart"} {
		if err := adapter.Prepare(context.Background(), &site.Work{Assignment: assignment}); !errors.Is(err, ErrRuntimeInstallerTransportUnavailable) {
			t.Fatalf("%s: %v", attempt, err)
		}
	}
	journal, err := store.Journal(assignment.Device)
	if err != nil || len(journal) != 0 {
		t.Fatalf("gate wrote effects: %v %v", journal, err)
	}
}

func TestRuntimeTransportGateBeforeRunnerEffects(t *testing.T) {
	lab := newLab(t)
	runner := runner(t, lab)
	config := runner.Kinds["DeviceInstallation"].(Installation).Config
	config.RuntimeHandoff = &orderedRuntime{lab: lab}
	config.Synced, config.DHCPInstances = true, []string{"dhcp-a"}
	config.DHCPBaseRevision = strings.Repeat("a", 64)
	config.BootScope, config.BootSubnetID = "boot", 1
	runner.Kinds["DeviceInstallation"] = Installation{config}
	spec := installSpec()
	spec.BootNetwork = bootNetwork()
	spec.RuntimeNetwork = &ops.RuntimeNetworkInput{Scope: "runtime", SubnetID: 2, Interface: spec.BootInterface, Firmware: "bios"}
	work := assignment(lab, "DeviceInstallation", "transport-gate", 1, spec)
	for _, attempt := range []string{"initial", "restart"} {
		result, err := runner.Run(context.Background(), work)
		if err != nil || result.Phase != ops.PhaseFailed || lab.effectCount() != 0 {
			t.Fatalf("%s: %+v %v effects=%d", attempt, result, err, lab.effectCount())
		}
		if _, err := config.run(context.Background(), &site.Work{Assignment: work}, installPhases); !errors.Is(err, ErrRuntimeInstallerTransportUnavailable) {
			t.Fatalf("direct resume: %v", err)
		}
		if _, err := (Installation{config}).Run(context.Background(), &site.Work{Assignment: work}); !errors.Is(err, ErrRuntimeInstallerTransportUnavailable) {
			t.Fatalf("direct Run: %v", err)
		}
	}
	records, err := runner.Store.Records(bootRecords)
	if err != nil || len(records) != 0 {
		t.Fatalf("gate published boot: %v %v", records, err)
	}
}
