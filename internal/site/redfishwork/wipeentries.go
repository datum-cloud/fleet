package redfishwork

import (
	"fmt"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/site"
)

// takesBootEntries reports whether the manager that admitted the wipe reads
// what it did with the boot entries. One from before that refuses the whole
// evidence for a field it does not know.
func takesBootEntries(work *site.Work) bool {
	return work.Snapshot.Extra[custody.SnapshotWipeBootEntries] == custody.WipeBootEntriesAccepted
}

// bootEntriesOf is what the endpoint shows of the boot entries, or nil when
// it shows nothing this build knows. An older installer reports nothing, and
// an older endpoint, or its older definition, does not keep it.
func bootEntriesOf(status httpsboot.WindowStatus) *httpsboot.BootEntries {
	if status.BootEntries == nil || status.BootEntries.Validate() != nil {
		return nil
	}
	return status.BootEntries
}

func bootEntriesEvidence(status httpsboot.WindowStatus) *ops.BootEntriesEvidence {
	entries := bootEntriesOf(status)
	if entries == nil {
		return nil
	}
	list := func(entries []httpsboot.BootEntry) []ops.BootEntryEvidence {
		var out []ops.BootEntryEvidence
		for _, entry := range entries {
			out = append(out, ops.BootEntryEvidence(entry))
		}
		return out
	}
	return &ops.BootEntriesEvidence{Outcome: entries.Outcome, Deleted: list(entries.Deleted), DeletedMore: entries.DeletedMore,
		Left: list(entries.Left), LeftMore: entries.LeftMore, BootNext: entries.BootNext}
}

// bootEntriesNote says in the operation's message what a wipe did with the
// boot entries, when the manager that admitted it takes no evidence of it.
func bootEntriesNote(work *site.Work, status httpsboot.WindowStatus) string {
	entries := bootEntriesOf(status)
	if entries == nil || takesBootEntries(work) {
		return ""
	}
	var notes []string
	if len(entries.Deleted) > 0 {
		notes = append(notes, "the wipe deleted the boot entries that earlier Fleet installs left: "+bootEntryNames(entries.Deleted, entries.DeletedMore))
	}
	if len(entries.Left) > 0 {
		notes = append(notes, "the wipe could not delete these boot entries of earlier Fleet installs: "+bootEntryNames(entries.Left, entries.LeftMore))
	}
	if entries.BootNext == httpsboot.BootNextLeft {
		notes = append(notes, "the server's one-time boot setting still names a deleted boot entry")
	}
	if entries.Outcome == httpsboot.BootEntriesUnknown {
		notes = append(notes, "whether boot entries of earlier Fleet installs are left is unknown")
	}
	return joinNotes(notes...)
}

func bootEntryNames(entries []httpsboot.BootEntry, more int32) string {
	var names []string
	for _, entry := range entries {
		names = append(names, "Boot"+entry.Number+" "+entry.Label)
	}
	out := strings.Join(names, ", ")
	if more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}

// withNote is the evidence with a note for staff added to any it has.
func withNote(evidence any, note string) any {
	if note == "" {
		return evidence
	}
	if noted, ok := evidence.(site.Noted); ok {
		return site.Noted{Evidence: noted.Evidence, Message: joinNotes(noted.Message, note)}
	}
	return site.Noted{Evidence: evidence, Message: note}
}
