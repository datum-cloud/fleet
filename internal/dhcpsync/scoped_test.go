package dhcpsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"go.datum.net/fleet/internal/bootnet"
)

func TestBaseOnlyChangeReappliesAndReports(t *testing.T) {
	syncer, kea, source := newSyncer(t)
	if err := syncer.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(syncer.Base, []byte(`{"Dhcp4":{"valid-lifetime":300,"subnet4":[{"id":1,"subnet":"192.0.2.0/24"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syncer.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if kea.applied() != 2 || len(source.reported()) != 2 {
		t.Fatal("base-only revision change was not applied and reported")
	}
}

func TestScopedCompositionUsesSubnetIDAndPinsBase(t *testing.T) {
	syncer, _, _ := newSyncer(t)
	base := map[string]any{"Dhcp4": map[string]any{"subnet4": []any{map[string]any{"id": 1, "subnet": "192.0.2.0/24"}, map[string]any{"id": 2, "subnet": "192.0.2.0/24"}}}}
	encoded, _ := json.Marshal(base)
	digest := sha256.Sum256(encoded)
	if err := os.WriteFile(syncer.Base, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	runtime := bootnet.Reservation{Scope: "runtime", SubnetID: 2, Purpose: "runtime", OwnerUID: "claim", MAC: reservation.MAC, Address: reservation.Address}
	feed, err := bootnet.NewScopedFeed([]bootnet.Reservation{runtime}, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	config, err := syncer.config(feed)
	if err != nil {
		t.Fatal(err)
	}
	subnets := config["Dhcp4"].(map[string]any)["subnet4"].([]any)
	if subnets[0].(map[string]any)["reservations"] != nil || subnets[1].(map[string]any)["reservations"] == nil {
		t.Fatal("reservation composed into wrong overlapping subnet")
	}
	if err := os.WriteFile(syncer.Base, []byte(`{"Dhcp4":{"subnet4":[]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.config(feed); err == nil {
		t.Fatal("unadmitted base accepted")
	}
}

func TestScopedComposerRejectsOtherWritersAndRuntimePXE(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any, map[string]any){
		"global reservations": func(dhcp, subnet map[string]any) { dhcp["reservations"] = []any{} },
		"subnet reservations": func(dhcp, subnet map[string]any) { subnet["reservations"] = []any{} },
		"host database":       func(dhcp, subnet map[string]any) { dhcp["hosts-database"] = map[string]any{"type": "mysql"} },
		"host hooks":          func(dhcp, subnet map[string]any) { dhcp["hooks-libraries"] = []any{} },
		"global PXE":          func(dhcp, subnet map[string]any) { dhcp["boot-file-name"] = "boot.ipxe" },
		"runtime PXE": func(dhcp, subnet map[string]any) {
			subnet["option-data"] = []any{map[string]any{"code": 67, "data": "boot.ipxe"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			syncer, _, _ := newSyncer(t)
			subnet := map[string]any{"id": 2, "subnet": "192.0.2.0/24"}
			dhcp := map[string]any{"subnet4": []any{subnet}}
			mutate(dhcp, subnet)
			encoded, _ := json.Marshal(map[string]any{"Dhcp4": dhcp})
			digest := sha256.Sum256(encoded)
			if err := os.WriteFile(syncer.Base, encoded, 0600); err != nil {
				t.Fatal(err)
			}
			feed, err := bootnet.NewScopedFeed([]bootnet.Reservation{{Scope: "runtime", SubnetID: 2, Purpose: "runtime", OwnerUID: "claim", MAC: reservation.MAC, Address: reservation.Address}}, hex.EncodeToString(digest[:]))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := syncer.config(feed); err == nil {
				t.Fatal("unsafe scoped base accepted")
			}
		})
	}
}
