package site

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/bmcdiscovery"
)

type unreadCredentials struct{ t *testing.T }

func (c unreadCredentials) Lookup(context.Context, string) (bmcdiscovery.Credential, bool, error) {
	c.t.Error("a credential was read for a BMC outside the site's networks")
	return bmcdiscovery.Credential{}, false, nil
}

// An enrolled target outside the site's management networks is refused
// before its credential is read, as a snapshot target is.
func TestAnEnrolledTargetOutsideTheNetworksIsRefused(t *testing.T) {
	f := newFixture(t, testUUID)
	access := f.access()
	access.Credentials = unreadCredentials{t}
	access.Networks = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	_, refusal := access.Prepare(context.Background(), f.assignment(1, "op-network"))
	if refusal == nil || refusal.Reason != ReasonNotEnrolled || !strings.Contains(refusal.Message, "outside this site's management networks") {
		t.Fatalf("an enrolled target outside the networks = %+v", refusal)
	}
	if f.bmc.count(any_) != 0 {
		t.Fatalf("the BMC received %d requests", f.bmc.count(any_))
	}
	access.RequireNetworks, access.Networks = true, nil
	if _, refusal := access.Prepare(context.Background(), f.assignment(1, "op-unset")); refusal == nil || !strings.Contains(refusal.Message, "no BMC management networks configured") {
		t.Fatalf("a site that requires networks and names none = %+v", refusal)
	}
	access.Networks = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	access.Credentials = fixedCredentials{credential: bmcdiscovery.Credential{Username: "operator", Password: "synthetic-secret", Pin: f.bmc.pin()}, found: true}
	if _, refusal := access.Prepare(context.Background(), f.assignment(1, "op-inside")); refusal != nil {
		t.Fatalf("an enrolled target inside the networks = %+v", refusal)
	}
}
