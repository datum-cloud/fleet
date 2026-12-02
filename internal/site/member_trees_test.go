package site

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/redfish"
)

func TestMemberOverlapBeforeOwnerLock(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "data")
	alias := filepath.Join(t.TempDir(), "alternate")
	if err := os.Chmod(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	entry := MemberEnrollment{Binding: MemberBinding{Cell: "example", Project: "example", Device: "assets/example", UID: "example"}, Target: redfish.Target{Device: "assets/example", Endpoint: "https://192.0.2.1:443", SystemID: "System.1", SystemUUID: "00000000-0000-4000-8000-000000000001"}, CredentialNamespace: "example", CredentialUID: "example", Pin: strings.Repeat("a", 64), JournalSHA256: strings.Repeat("b", 64)}
	if err := entry.validate(); err != nil {
		t.Fatal(err)
	}
	for _, paths := range [][2]string{{parent, parent}, {parent, child}, {child, parent}, {parent, alias}, {parent, filepath.Join(alias, "data")}, {filepath.Join(alias, "data"), parent}, {child, alias}} {
		if err := separateMemberTrees(paths[0], paths[1]); err == nil {
			t.Fatalf("overlap accepted: %v", paths)
		}
		if err := ConfirmMember(paths[0], paths[1], entry); err == nil {
			t.Fatal("confirmed overlapping trees")
		}
		if _, err := os.Stat(filepath.Join(paths[0], "owner.lock")); !os.IsNotExist(err) {
			t.Fatal("owner lock touched before overlap check", err)
		}
	}
}
