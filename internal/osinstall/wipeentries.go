package osinstall

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.datum.net/fleet/internal/httpsboot"
)

const (
	// bootEntriesWithin is how long a finished erase works on the firmware's
	// boot entries before it reports without them. A few entries take
	// seconds.
	bootEntriesWithin = time.Minute
	// bootEntriesPosts is how often a finished erase asks the endpoint
	// whether it still holds the server before it leaves the entries alone.
	bootEntriesPosts = 3
)

// diskPath matches the hard drive node of a boot entry's device path, and
// networkPath a node that only a network entry has. A URL can hold anything,
// also what looks like a hard drive node.
var (
	diskPath    = regexp.MustCompile(`(^|/)HD\(`)
	networkPath = regexp.MustCompile(`(^|/)(MAC|Uri)\(`)
)

// fleetDiskEntries returns, by number, the entries that an erase, or an
// install before it creates its own, deletes: those that start from a disk
// and whose label is exactly one that Fleet's installs give theirs. efibootmgr separates the label from the device path by a tab.
func fleetDiskEntries(state efiState) map[string]string {
	found := map[string]string{}
	for number, description := range state.Entries {
		label, device, _ := strings.Cut(description, "\t")
		if slices.Contains(fleetBootLabels, label) && diskPath.MatchString(device) && !networkPath.MatchString(device) {
			found[number] = label
		}
	}
	return found
}

// holdsServer asks the endpoint, with one more progress post, whether this
// erase still holds the server, and reports whether it said so.
func (e *eraseRun) holdsServer(ctx context.Context) bool {
	e.lease.Lock()
	defer e.lease.Unlock()
	for try := 1; ; try++ {
		if !e.in.now().Before(e.stopAt) {
			return false
		}
		switch accepted, err := e.post(ctx); {
		case err != nil:
			e.in.logf("%v", err)
			return false
		case accepted:
			return true
		}
		if try == bootEntriesPosts || e.in.sleep(ctx, erasePoll) != nil {
			return false
		}
	}
}

// removeBootEntries deletes the firmware boot entries Fleet's installs left,
// once every planned disk is erased and checked, and says what became of
// them. It works on them only while the endpoint says that this erase holds
// the server, and gives up on a firmware that does not answer in time.
func (e *eraseRun) removeBootEntries(ctx context.Context) httpsboot.BootEntries {
	in, unknown := e.in, httpsboot.BootEntries{Outcome: httpsboot.BootEntriesUnknown}
	if !e.holdsServer(ctx) {
		in.logf("the boot entries are left as they are: the endpoint did not say that this erase still holds the server")
		return unknown
	}
	within := in.BootEntriesWithin
	if within == 0 {
		within = bootEntriesWithin
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	// A process that waits for the firmware may not end when it is killed, so
	// the erase does not wait for it either.
	done := make(chan httpsboot.BootEntries, 1)
	go func() {
		entries, err := in.deleteFleetEntries(ctx)
		if err != nil {
			in.logf("what became of the boot entries is unknown: %v", err)
			entries = unknown
		}
		done <- entries
	}()
	select {
	case entries := <-done:
		return entries
	case <-ctx.Done():
		in.logf("the firmware did not finish with the boot entries within %s", within)
		return unknown
	}
}

// deleteFleetEntries deletes the entries fleetDiskEntries finds, and a
// BootNext that names one it deleted, and reads both back. An entry or a
// BootNext that stays is not an error: the record says so. An error means that
// the entries could not be read.
func (in *Installer) deleteFleetEntries(ctx context.Context) (httpsboot.BootEntries, error) {
	before, err := in.readEFI(ctx)
	if err != nil {
		return httpsboot.BootEntries{}, err
	}
	ours := fleetDiskEntries(before)
	if len(ours) == 0 {
		return httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean}, nil
	}
	numbers := slices.Sorted(maps.Keys(ours))
	for _, number := range numbers {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--bootnum", number, "--delete-bootnum"); err != nil {
			in.logf("delete the boot entry Boot%s: %v", number, err)
		}
	}
	after, err := in.readEFI(ctx)
	if err != nil {
		return httpsboot.BootEntries{}, err
	}
	gone := func(state efiState, number string) bool { _, there := state.Entries[number]; return !there }
	named := ours[before.Next] != "" && gone(after, before.Next)
	if named && after.Next == before.Next {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--delete-bootnext"); err != nil {
			in.logf("clear BootNext, which names the deleted boot entry Boot%s: %v", before.Next, err)
		}
		if after, err = in.readEFI(ctx); err != nil {
			return httpsboot.BootEntries{}, err
		}
	}
	out := httpsboot.BootEntries{Outcome: httpsboot.BootEntriesClean}
	if named && gone(after, before.Next) {
		out.BootNext = httpsboot.BootNextCleared
		if after.Next == before.Next {
			out.BootNext, out.Outcome = httpsboot.BootNextLeft, httpsboot.BootEntriesIncomplete
		}
	}
	for _, number := range numbers {
		entry := httpsboot.BootEntry{Number: number, Label: ours[number]}
		list, more, became := &out.Deleted, &out.DeletedMore, "deleted"
		if !gone(after, number) {
			list, more, became, out.Outcome = &out.Left, &out.LeftMore, "could not delete", httpsboot.BootEntriesIncomplete
		}
		in.logf("%s the boot entry Boot%s %s", became, number, entry.Label)
		if len(*list) == httpsboot.MaxBootEntries {
			*more++
			continue
		}
		*list = append(*list, entry)
	}
	return out, nil
}
