package apistore

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

func unplannedSATA() *httpsboot.UnplannedDisk {
	return &httpsboot.UnplannedDisk{Device: "sda", SizeBytes: 240057409536, Serial: "SYNTH0001", Model: "Example SSD", Vendor: "ATA", Transport: httpsboot.TransportSATA}
}

// refusedEraseWindow opens an erase window whose installer is ready.
func refusedEraseWindow(t *testing.T, store *Store, name string) httpsboot.Window {
	t.Helper()
	window := storetest.Window(name, "default/"+name, "aa:aa:aa:aa:ac:02")
	window.Kind, window.Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
	created, err := store.Create(context.Background(), window, storetest.Secrets(name), httpsboot.Admission{Now: storetest.Now})
	if err != nil {
		t.Fatal(err)
	}
	at := storetest.Now.Add(time.Minute)
	*created.Erase = httpsboot.EraseStatus{Run: "0011223344556677", State: httpsboot.EraseReady, LastStatusAt: &at,
		Disks: []httpsboot.ErasedDisk{{Serial: "SERIAL-EXAMPLE-2", SizeBytes: 4096}}}
	ready, err := store.Update(context.Background(), created)
	if err != nil {
		t.Fatal(err)
	}
	return ready
}

// olderProcessClosesTheRefusedWindow closes a window whose erase was refused
// for an unplanned disk as an endpoint process from before the record does:
// it reads the window without it and writes what it read.
func olderProcessClosesTheRefusedWindow(t *testing.T, c *cluster) {
	ctx := context.Background()
	store := c.process(t, c.namespace(t))
	window := refusedEraseWindow(t, store, "older-unplanned")

	early := window.Clone()
	early.UnplannedDisk = unplannedSATA()
	if _, err := store.Update(ctx, early); err == nil {
		t.Fatal("a ready erase recorded an unplanned disk")
	}
	other := window.Clone()
	other.Erase.State, other.Erase.Code, other.UnplannedDisk = httpsboot.InstallerFailed, "erase-disk-size", unplannedSATA()
	if _, err := store.Update(ctx, other); err == nil {
		t.Fatal("an erase refused for another reason recorded an unplanned disk")
	}
	window.Erase.State, window.Erase.Code, window.UnplannedDisk = httpsboot.InstallerFailed, httpsboot.EraseCodeUnplanned, unplannedSATA()
	refused, err := store.Update(ctx, window)
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Fresh(ctx, refused.Key, time.Now())
	if err != nil || read.UnplannedDisk == nil || *read.UnplannedDisk != *unplannedSATA() {
		t.Fatalf("read back %+v, %v", read.UnplannedDisk, err)
	}

	changed := read.Clone()
	changed.UnplannedDisk.Serial = "SYNTH0002"
	if _, err := store.Update(ctx, changed); err == nil {
		t.Fatal("the recorded unplanned disk was changed")
	}
	older := read.Clone()
	older.UnplannedDisk, older.Closed, older.ClosedAt = nil, true, storetest.Now.Add(2*time.Minute)
	if _, err := store.Update(ctx, older); err != nil {
		t.Fatalf("a process that does not know the unplanned disk could not close the window: %v", err)
	}
	if read, err = store.Fresh(ctx, refused.Key, time.Now()); err != nil || !read.Closed || read.Erase.State != httpsboot.InstallerFailed {
		t.Fatalf("after the close: %+v, %v", read, err)
	}
}

// TestAnOlderDefinitionStillRecordsTheRefusal runs this store against the
// BootWindow CRD from before the unplanned disk, made by taking it out of the
// packaged one.
func TestAnOlderDefinitionStillRecordsTheRefusal(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(componentRoot, "crd.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(data, &crd); err != nil {
		t.Fatal(err)
	}
	status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	rules := len(status.XValidations)
	delete(status.Properties, "unplannedDisk")
	status.XValidations = slices.DeleteFunc(status.XValidations, func(rule apiextensionsv1.ValidationRule) bool { return strings.Contains(rule.Rule, "unplannedDisk") })
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"] = status
	if data, err = yaml.Marshal(crd); err != nil || strings.Contains(string(data), "unplannedDisk") || len(status.XValidations) != rules-2 {
		t.Fatalf("the older definition has %d of %d rules: %v", len(status.XValidations), rules, err)
	}
	older := filepath.Join(t.TempDir(), "crd.yaml")
	if err := os.WriteFile(older, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := startClusterOf(t, older)
	store := c.process(t, c.namespace(t))
	window := refusedEraseWindow(t, store, "older-definition")
	window.Erase.State, window.Erase.Code, window.UnplannedDisk = httpsboot.InstallerFailed, httpsboot.EraseCodeUnplanned, unplannedSATA()
	refused, err := store.Update(context.Background(), window)
	if err != nil || refused.Erase.State != httpsboot.InstallerFailed {
		t.Fatalf("the refused erase was not recorded: %+v, %v", refused.Erase, err)
	}
	read, err := store.Fresh(context.Background(), refused.Key, time.Now())
	if err != nil || read.Erase.Code != httpsboot.EraseCodeUnplanned || read.UnplannedDisk != nil {
		t.Fatalf("read back %+v with unplanned disk %+v, %v", read.Erase, read.UnplannedDisk, err)
	}
	read.Closed, read.ClosedAt = true, storetest.Now.Add(2*time.Minute)
	if _, err := store.Update(context.Background(), read); err != nil {
		t.Fatal(err)
	}
}
