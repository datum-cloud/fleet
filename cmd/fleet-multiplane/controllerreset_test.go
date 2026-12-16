package main

import (
	"testing"

	"go.datum.net/fleet/internal/site"
)

func TestControllerResetsFollowTheSiteSetting(t *testing.T) {
	for value, enabled := range map[string]bool{"": false, "Disabled": false, "Enabled": true} {
		resets, err := controllerResets(func(string) string { return value })
		if err != nil || (resets != nil) != enabled {
			t.Fatalf("%q: resets %v, err %v", value, resets, err)
		}
		access := withControllerResets(site.RedfishAccess{}, resets).(site.RedfishAccess)
		if (access.ControllerResets != nil) != enabled {
			t.Fatalf("%q: access %+v", value, access)
		}
	}
	if _, err := controllerResets(func(string) string { return "enabled" }); err == nil {
		t.Fatal("a misspelled setting was accepted")
	}
}
