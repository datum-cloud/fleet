package redfish

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPowerReadReadsTheRecordedSystemOnly(t *testing.T) {
	b := newStub()
	b.docs["/redfish/v1/Systems/B"].(map[string]any)["PowerState"] = "On"
	b.docs["/redfish/v1/Systems/B"].(map[string]any)["Boot"] = map[string]any{"BootSourceOverrideEnabled": "Once", "BootSourceOverrideTarget": "Pxe"}
	reading, err := stubClient(t, b, 5*time.Second).PowerRead(context.Background(), strings.ToUpper(uuidB))
	if err != nil {
		t.Fatal(err)
	}
	if reading.SystemID != "B" || reading.PowerState != "On" || reading.BootOverride == nil || *reading.BootOverride != (BootOverride{Enabled: "Once", Target: "Pxe"}) {
		t.Fatalf("reading = %+v", reading)
	}
	if _, err := stubClient(t, b, 5*time.Second).PowerRead(context.Background(), "00000000-0000-4000-8000-0000000000ff"); !errors.Is(err, ErrIdentity) {
		t.Fatalf("an unknown system = %v, want %v", err, ErrIdentity)
	}
	if slices.ContainsFunc(b.requests, func(request string) bool { return !strings.HasPrefix(request, "GET ") }) {
		t.Fatalf("the power read sent more than GETs: %v", b.requests)
	}
}

func TestInventoryReadsTheBootOverride(t *testing.T) {
	b := newStub()
	b.docs["/redfish/v1/Systems/B"].(map[string]any)["Boot"] = "off-schema"
	inv, err := stubClient(t, b, 5*time.Second).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := inv.Systems[0].BootOverride; got == nil || *got != (BootOverride{Enabled: "Disabled", Target: "None"}) {
		t.Fatalf("boot override = %+v", got)
	}
	if inv.Systems[1].BootOverride != nil {
		t.Fatalf("an off-schema Boot = %+v", inv.Systems[1].BootOverride)
	}
}
