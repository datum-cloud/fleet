package redfish

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// ast2600Off is a synthetic System as an AST2600 BMC serves it with the host
// off: no HttpBootUri at all, UefiHttp allowed, and a restart offered.
//
//go:embed testdata/ast2600-system-off.json
var ast2600Off []byte

func ast2600Stub(t *testing.T, power string) *bmcStub {
	t.Helper()
	var system map[string]any
	if err := json.Unmarshal(ast2600Off, &system); err != nil {
		t.Fatal(err)
	}
	if power == "On" {
		system["PowerState"] = "On"
		system["Boot"].(map[string]any)["HttpBootUri"] = nil
	}
	return &bmcStub{docs: map[string]any{
		"/redfish/v1/":          map[string]any{"@odata.id": "/redfish/v1", "Systems": map[string]string{"@odata.id": "/redfish/v1/Systems"}},
		"/redfish/v1/Systems":   map[string]any{"Members": []any{map[string]string{"@odata.id": "/redfish/v1/Systems/1"}}},
		"/redfish/v1/Systems/1": system,
	}, headers: map[string]http.Header{}, status: map[string]int{}, hold: map[string]time.Duration{}}
}

// A BMC that leaves HttpBootUri out while the host is off reads as hiding
// it, with the override disabled; with the host on it reads cleared.
func TestASystemThatHidesItsHTTPBootURIWhileOff(t *testing.T) {
	for power, want := range map[string]struct {
		state            URIState
		hides, cleared   bool
		clearedHidingURI bool
	}{
		"Off": {URIAbsent, true, false, true},
		"On":  {URINull, false, true, false},
	} {
		t.Run(power, func(t *testing.T) {
			c := stubClient(t, ast2600Stub(t, power), time.Second)
			s, err := c.Discover(context.Background(), Target{SystemID: "1", SystemUUID: "00000000-0000-4000-8000-000000000003"})
			if err != nil || !contains(s.BootTargets, "UefiHttp") || !contains(s.ResetTypes, "ForceRestart") || !contains(s.ResetTypes, "On") {
				t.Fatalf("%+v %v", s, err)
			}
			settings, err := c.BootSettings(context.Background(), s)
			if err != nil || settings.URIState != want.state || settings.HidesURI() != want.hides || Cleared(settings) != want.cleared || ClearedHidingURI(settings) != want.clearedHidingURI {
				t.Fatalf("%+v %v", settings, err)
			}
		})
	}
}

// An arm the BMC takes only in part is not applied, and the error carries
// the read that shows what it took.
func TestSetHTTPBootOnceTakenInPartCarriesTheReadBack(t *testing.T) {
	bmc := newQuirkyBMC()
	bmc.onlyEnabled, bmc.power, bmc.noURI = true, "Off", true
	client, system := bootClient(t, bmc)
	err := client.SetHTTPBootOnce(context.Background(), system, bootURI, anyBoot)
	var partly *NotApplied
	if !errors.Is(err, ErrNotApplied) || !errors.As(err, &partly) || partly.After.OverrideEnabled != "Once" || partly.After.OverrideTarget != "None" || !partly.After.HidesURI() {
		t.Fatalf("%v %+v", err, partly)
	}
	if bmc.patchCount() != 1 {
		t.Fatalf("%d patches", bmc.patchCount())
	}
}

// A clear read back with the host off from a BMC that hides HttpBootUri
// then is taken as applied: the override reads disabled.
func TestClearHTTPBootReadBackHidingTheURI(t *testing.T) {
	bmc := newQuirkyBMC()
	bmc.enabled, bmc.target = "Once", "None"
	bmc.onlyEnabled, bmc.power, bmc.noURI = true, "Off", true
	client, system := bootClient(t, bmc)
	if err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot); err != nil {
		t.Fatal(err)
	}
	// With the host on, the same read back would have to show the URI clear.
	bmc.mu.Lock()
	bmc.enabled, bmc.power, bmc.noURI, bmc.uri = "Once", "On", false, json.RawMessage(`"`+bootURI+`"`)
	bmc.mu.Unlock()
	if err := client.ClearHTTPBoot(context.Background(), system, ClearWithNull, anyBoot); !errors.Is(err, ErrNotApplied) {
		t.Fatalf("%v", err)
	}
}
