package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/site"
)

// TestStoreViewHoldsNoSecret shows the lab's view of a Device carries its
// journal and records without step payloads, boot tokens or seeds, and only
// counts the collections it may not read.
func TestStoreViewHoldsNoSecret(t *testing.T) {
	store := site.NewStore(nil)
	device, other := "default/server-example-001", "default/server-example-002"
	for _, name := range []string{device, other} {
		if err := store.Raise(name, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Intend(device, 1, "op", "installer-start"); err != nil {
		t.Fatal(err)
	}
	secret := strings.Repeat("s", 64)
	for _, collection := range []string{"vmboot", "mediacfg"} {
		if err := store.PutRecord(device, 1, collection, "op", map[string]string{"mode": "install", "token": secret, "seed": secret}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PutRecord(other, 1, "vmboot", "other", map[string]string{"mode": "install"}); err != nil {
		t.Fatal(err)
	}
	view, err := storeView(store, site.NewResults(store), device)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), secret) {
		t.Fatalf("the view holds a secret: %s", data)
	}
	if len(view.Journal) != 1 || view.Journal[0].Step != "installer-start" || view.Fence != 1 {
		t.Fatalf("journal = %+v, fence %d", view.Journal, view.Fence)
	}
	if record := view.Records["vmboot"]; len(record) != 1 || string(record["op"]["mode"]) != `"install"` {
		t.Fatalf("records = %s", data)
	}
	if view.Kept["mediacfg"] != 1 || view.Records["mediacfg"] != nil {
		t.Fatalf("counted records = %s", data)
	}
}

func TestDispatchFollowsItsFile(t *testing.T) {
	if !(siteOptions{}).dispatching() {
		t.Fatal("a site with no dispatch file does not dispatch")
	}
	path := filepath.Join(t.TempDir(), "dispatch")
	options := siteOptions{dispatchFile: path}
	if options.dispatching() {
		t.Fatal("a site dispatched without its file")
	}
	for content, want := range map[string]bool{"false\n": false, "true\n": true, "": false} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if options.dispatching() != want {
			t.Fatalf("dispatch file %q: dispatching = %t", content, !want)
		}
	}
}
