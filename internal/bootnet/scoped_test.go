package bootnet

import (
	"strings"
	"testing"
	"time"
)

func TestScopedFeedKeepsSameNICInDistinctScopes(t *testing.T) {
	boot := Reservation{Scope: "boot", SubnetID: 1, Purpose: "boot", OwnerUID: "operation", MAC: "52:54:00:77:01:0a", Address: "192.0.2.10", Expires: time.Now().Add(time.Hour)}
	runtime := Reservation{Scope: "runtime", SubnetID: 2, Purpose: "runtime", OwnerUID: "claim", MAC: boot.MAC, Address: boot.Address}
	feed, err := NewScopedFeed([]Reservation{runtime, boot}, strings.Repeat("a", 64))
	if err != nil || feed.Verify() != nil {
		t.Fatalf("scoped feed: %+v %v", feed, err)
	}
	if !feed.HasScoped("runtime", "runtime", "claim", runtime.MAC, runtime.Address) {
		t.Fatal("runtime reservation missing")
	}
	withdrawn, err := NewScopedFeed([]Reservation{runtime}, feed.BaseRevision)
	if err != nil || withdrawn.ServesScope("boot", boot.MAC, boot.Address) || !withdrawn.ServesScope("runtime", runtime.MAC, runtime.Address) {
		t.Fatal("boot withdrawal removed or confused runtime")
	}
	changed, _ := NewScopedFeed(feed.Reservations, strings.Repeat("b", 64))
	if changed.Revision == feed.Revision {
		t.Fatal("base revision absent from effective feed identity")
	}
	if _, err := NewFeed(feed.Reservations); err == nil {
		t.Fatal("v1 accepted scoped reservations")
	}
	for name, mutate := range map[string]func(*Reservation){
		"same scope":     func(value *Reservation) { value.Scope, value.SubnetID = "boot", 1 },
		"scope alias":    func(value *Reservation) { value.SubnetID = 1 },
		"runtime expiry": func(value *Reservation) { value.Expires = time.Now() },
		"no owner":       func(value *Reservation) { value.OwnerUID = "" },
		"IPv6":           func(value *Reservation) { value.Address = "2001:db8::10" },
	} {
		bad := runtime
		mutate(&bad)
		if _, err := NewScopedFeed([]Reservation{boot, bad}, feed.BaseRevision); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
