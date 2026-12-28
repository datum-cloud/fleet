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

// eraseWindow opens an erase window and records its running erase.
func eraseWindow(t *testing.T, store *Store, name string) httpsboot.Window {
	t.Helper()
	window := storetest.Window(name, "default/"+name, "aa:aa:aa:aa:ac:01")
	window.Kind, window.Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
	created, err := store.Create(context.Background(), window, storetest.Secrets(name), httpsboot.Admission{Now: storetest.Now})
	if err != nil {
		t.Fatal(err)
	}
	at := storetest.Now.Add(time.Minute)
	*created.Erase = httpsboot.EraseStatus{Run: "0011223344556677", State: httpsboot.EraseRunning, AuthorizedAt: &at, LastStatusAt: &at,
		Disks: []httpsboot.ErasedDisk{{Serial: "SERIAL-EXAMPLE-2", SizeBytes: 4096, WrittenBytes: 4096, VerifiedBytes: 4096}}}
	running, err := store.Update(context.Background(), created)
	if err != nil {
		t.Fatal(err)
	}
	return running
}

func deletedEntry() *httpsboot.BootEntries {
	return &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean, Deleted: []httpsboot.BootEntry{{Number: "0004", Label: "Fleet Debian 12"}}, BootNext: httpsboot.BootNextCleared}
}

// olderProcessClosesTheWindow closes a finished erase's window as an
// endpoint process from before the boot entries does: it reads the window
// without them and writes what it read.
func olderProcessClosesTheWindow(t *testing.T, c *cluster) {
	ctx := context.Background()
	store := c.process(t, c.namespace(t))
	window := eraseWindow(t, store, "older-process")

	early := window.Clone()
	early.BootEntries = deletedEntry()
	if _, err := store.Update(ctx, early); err == nil {
		t.Fatal("a running erase recorded boot entries")
	}
	window.Erase.State, window.BootEntries = httpsboot.EraseDone, deletedEntry()
	done, err := store.Update(ctx, window)
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Fresh(ctx, done.Key, time.Now())
	if err != nil || read.BootEntries == nil || !read.BootEntries.Equal(*deletedEntry()) {
		t.Fatalf("read back %+v, %v", read.BootEntries, err)
	}

	changed := read.Clone()
	changed.BootEntries.Deleted[0].Number = "0005"
	if _, err := store.Update(ctx, changed); err == nil {
		t.Fatal("the recorded boot entries were changed")
	}
	older := read.Clone()
	older.BootEntries, older.Closed, older.ClosedAt = nil, true, storetest.Now.Add(2*time.Minute)
	if _, err := store.Update(ctx, older); err != nil {
		t.Fatalf("a process that does not know the boot entries could not close the window: %v", err)
	}
	if read, err = store.Fresh(ctx, done.Key, time.Now()); err != nil || !read.Closed || read.Erase.State != httpsboot.EraseDone {
		t.Fatalf("after the close: %+v, %v", read, err)
	}
}

// TestAnOlderDefinitionStillRecordsTheErase runs this store against the
// BootWindow CRD from before the boot entries, made by taking them out of the
// packaged one.
func TestAnOlderDefinitionStillRecordsTheErase(t *testing.T) {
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
	delete(status.Properties, "bootEntries")
	status.XValidations = slices.DeleteFunc(status.XValidations, func(rule apiextensionsv1.ValidationRule) bool { return strings.Contains(rule.Rule, "bootEntries") })
	crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"] = status
	if data, err = yaml.Marshal(crd); err != nil || strings.Contains(string(data), "bootEntries") || len(status.XValidations) != rules-2 {
		t.Fatalf("the older definition has %d of %d rules: %v", len(status.XValidations), rules, err)
	}
	older := filepath.Join(t.TempDir(), "crd.yaml")
	if err := os.WriteFile(older, data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := startClusterOf(t, older)
	store := c.process(t, c.namespace(t))
	window := eraseWindow(t, store, "older-definition")
	window.Erase.State, window.BootEntries = httpsboot.EraseDone, deletedEntry()
	done, err := store.Update(context.Background(), window)
	if err != nil || done.Erase.State != httpsboot.EraseDone {
		t.Fatalf("the finished erase was not recorded: %+v, %v", done.Erase, err)
	}
	read, err := store.Fresh(context.Background(), done.Key, time.Now())
	if err != nil || read.Erase.State != httpsboot.EraseDone || read.BootEntries != nil {
		t.Fatalf("read back %+v with boot entries %+v, %v", read.Erase, read.BootEntries, err)
	}
	read.Closed, read.ClosedAt = true, storetest.Now.Add(2*time.Minute)
	if _, err := store.Update(context.Background(), read); err != nil {
		t.Fatal(err)
	}
}
