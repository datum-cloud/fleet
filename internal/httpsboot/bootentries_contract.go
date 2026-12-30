package httpsboot

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// Outcomes of an erase's cleanup of the firmware boot entries that Fleet's
// installs left.
const (
	// BootEntriesClean says the installer read the firmware's entries last
	// and found no Fleet entry, and no one-time boot setting that names one
	// it deleted.
	BootEntriesClean = "Clean"
	// BootEntriesIncomplete says that last read still found one of them.
	BootEntriesIncomplete = "Incomplete"
	// BootEntriesUnknown says the installer could not read the entries, or
	// did not finish. It names no entry, because none is shown deleted.
	BootEntriesUnknown = "Unknown"
)

// What became of a one-time boot setting (BootNext) that named a deleted
// entry.
const (
	BootNextCleared = "Cleared"
	BootNextLeft    = "Left"
)

// MaxBootEntries bounds each list of BootEntries. The entries past it are
// counted.
const MaxBootEntries = 16

var bootEntryLabel = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,64}$`)

// BootEntry is one firmware boot entry: its number, four uppercase hex
// digits, and its label.
type BootEntry struct {
	Number string `json:"number"`
	Label  string `json:"label"`
}

// BootEntries is what a finished erase did with the boot entries Fleet's
// installs left. Deleted are the entries the last read shows gone, and Left
// the ones it still shows. DeletedMore and LeftMore count the entries over
// MaxBootEntries. BootNext is empty when no one-time boot setting named a
// deleted entry.
type BootEntries struct {
	Outcome     string      `json:"outcome"`
	Deleted     []BootEntry `json:"deleted,omitempty"`
	DeletedMore int32       `json:"deletedMore,omitempty"`
	Left        []BootEntry `json:"left,omitempty"`
	LeftMore    int32       `json:"leftMore,omitempty"`
	BootNext    string      `json:"bootNext,omitempty"`
}

// Clone returns a copy that shares nothing with b.
func (b *BootEntries) Clone() *BootEntries {
	if b == nil {
		return nil
	}
	copied := *b
	copied.Deleted, copied.Left = slices.Clone(b.Deleted), slices.Clone(b.Left)
	return &copied
}

// Equal reports whether both say the same.
func (b BootEntries) Equal(other BootEntries) bool {
	return b.Outcome == other.Outcome && b.BootNext == other.BootNext && b.DeletedMore == other.DeletedMore && b.LeftMore == other.LeftMore &&
		slices.Equal(b.Deleted, other.Deleted) && slices.Equal(b.Left, other.Left)
}

// Validate checks the record's form, and that its outcome is the one its
// lists show.
func (b BootEntries) Validate() error {
	seen := map[string]bool{}
	for _, list := range [][]BootEntry{b.Deleted, b.Left} {
		if len(list) > MaxBootEntries {
			return fmt.Errorf("httpsboot: a list of boot entries holds at most %d", MaxBootEntries)
		}
		for _, entry := range list {
			switch {
			case !bootEntry.MatchString(entry.Number):
				return errors.New("httpsboot: a boot entry's number is not four uppercase hex digits")
			case !bootEntryLabel.MatchString(entry.Label):
				return errors.New("httpsboot: a boot entry's label is not [A-Za-z0-9 ._-]{1,64}")
			case seen[entry.Number]:
				return errors.New("httpsboot: an erase lists each boot entry once")
			}
			seen[entry.Number] = true
		}
	}
	remains := len(b.Left) > 0 || b.BootNext == BootNextLeft
	switch {
	case b.DeletedMore < 0 || b.LeftMore < 0 || (b.DeletedMore > 0 && len(b.Deleted) < MaxBootEntries) || (b.LeftMore > 0 && len(b.Left) < MaxBootEntries):
		return errors.New("httpsboot: boot entries are counted only once their list is full")
	case b.BootNext != "" && b.BootNext != BootNextCleared && b.BootNext != BootNextLeft:
		return errors.New("httpsboot: a one-time boot setting is Cleared, Left or empty")
	case b.BootNext != "" && len(b.Deleted) == 0:
		return errors.New("httpsboot: a one-time boot setting is recorded only when it named a deleted boot entry")
	}
	switch b.Outcome {
	case BootEntriesClean:
		if remains {
			return errors.New("httpsboot: a clean server has no Fleet boot entry left")
		}
	case BootEntriesIncomplete:
		if !remains {
			return errors.New("httpsboot: an incomplete cleanup says what is left")
		}
	case BootEntriesUnknown:
		if remains || len(b.Deleted) > 0 {
			return errors.New("httpsboot: an unknown cleanup names no boot entry")
		}
	default:
		return fmt.Errorf("httpsboot: a boot entry cleanup is %s, %s or %s", BootEntriesClean, BootEntriesIncomplete, BootEntriesUnknown)
	}
	return nil
}

// asksFor reports whether a window read names field in WindowFieldsHeader.
// A read names each field on a line of its own.
func asksFor(header http.Header, field string) bool {
	return slices.ContainsFunc(header.Values(WindowFieldsHeader), func(line string) bool {
		return slices.ContainsFunc(strings.Split(line, ","), func(name string) bool { return strings.TrimSpace(name) == field })
	})
}
