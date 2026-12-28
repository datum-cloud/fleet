package redfishwork

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
)

func TestAReleaseWipeRecordsTheBootEntriesItDeleted(t *testing.T) {
	debian, talos := httpsboot.BootEntry{Number: "0004", Label: "Fleet Debian 12"}, httpsboot.BootEntry{Number: "000A", Label: "Fleet Talos"}
	deleted := &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean, Deleted: []httpsboot.BootEntry{debian, talos}, BootNext: httpsboot.BootNextCleared}
	for name, test := range map[string]struct {
		entries *httpsboot.BootEntries
		older   bool
		away    bool
		want    *ops.BootEntriesEvidence
		says    []string
	}{
		"a manager that reads them": {entries: deleted,
			want: &ops.BootEntriesEvidence{Outcome: "Clean", Deleted: []ops.BootEntryEvidence{{Number: "0004", Label: "Fleet Debian 12"}, {Number: "000A", Label: "Fleet Talos"}}, BootNext: "Cleared"}},
		"an older manager": {entries: deleted, older: true,
			says: []string{"the wipe deleted the boot entries that earlier Fleet installs left: Boot0004 Fleet Debian 12, Boot000A Fleet Talos"}},
		"an older manager, and an endpoint that does not close the window": {entries: deleted, older: true, away: true,
			says: []string{"Boot0004 Fleet Debian 12, Boot000A Fleet Talos", "could not be shown to have closed the erase window"}},
		"an older manager and one left": {entries: &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesIncomplete, Deleted: []httpsboot.BootEntry{debian}, Left: []httpsboot.BootEntry{talos}, BootNext: httpsboot.BootNextLeft}, older: true,
			says: []string{"left: Boot0004 Fleet Debian 12", "could not delete these boot entries of earlier Fleet installs: Boot000A Fleet Talos", "one-time boot setting still names"}},
		"an older manager and no answer":  {entries: &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesUnknown}, older: true, says: []string{"is unknown"}},
		"an older manager and none found": {entries: &httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean}, older: true},
		"an older installer or endpoint":  {},
		"a record this build cannot read": {entries: &httpsboot.BootEntries{Outcome: "Postponed"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newReleaseTest(t)
			if !test.older {
				r.work.Snapshot.Extra[custody.SnapshotWipeBootEntries] = custody.WipeBootEntriesAccepted
			}
			r.eraser.entries = test.entries
			if test.away {
				r.endpoint.closeFailures = 1 << 20
			}
			result := r.finish(t)
			if result.Phase != ops.PhaseSucceeded || r.proven(result) != nil {
				t.Fatalf("the verified wipe ended %+v", result)
			}
			var evidence ops.WipeEvidence
			if err := json.Unmarshal(result.Evidence, &evidence); err != nil || !reflect.DeepEqual(evidence.BootEntries, test.want) {
				t.Fatalf("evidence %+v, want %+v, %v", evidence.BootEntries, test.want, err)
			}
			if test.want == nil && strings.Contains(string(result.Evidence), "bootEntries") {
				t.Fatalf("an older manager refuses %s", result.Evidence)
			}
			if len(test.says) == 0 && strings.Contains(result.Message, "boot entries") {
				t.Fatalf("message %q", result.Message)
			}
			for _, says := range test.says {
				if !strings.Contains(result.Message, says) {
					t.Errorf("message %q does not say %q", result.Message, says)
				}
			}
		})
	}
}
