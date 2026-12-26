package osinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// BootLabel is the label of the UEFI boot entry the installer creates.
const BootLabel = "Fleet Debian 12"

// TalosBootLabel is the label of the entry a Talos install creates.
const TalosBootLabel = "Fleet Talos"

// fleetBootLabels are the labels of every entry a Fleet install creates,
// of either family.
var fleetBootLabels = []string{BootLabel, TalosBootLabel}

// fleetBootEntries returns, sorted, the entries whose description starts
// with a Fleet label, matched without regard to case.
func fleetBootEntries(state efiState) []string {
	var found []string
	for number, description := range state.Entries {
		for _, label := range fleetBootLabels {
			if strings.HasPrefix(strings.ToLower(description), strings.ToLower(label)) {
				found = append(found, number)
				break
			}
		}
	}
	slices.Sort(found)
	return found
}

func bootLabel(family osFamily) string {
	if family == familyTalos {
		return TalosBootLabel
	}
	return BootLabel
}

// loaderCandidates are the ESP loaders, in order of preference: shim, then
// GRUB, then the removable-media path.
var loaderCandidates = [][]string{
	{"EFI", "debian", "shimx64.efi"},
	{"EFI", "debian", "grubx64.efi"},
	{"EFI", "BOOT", "BOOTX64.EFI"},
}

var (
	bootEntryLine = regexp.MustCompile(`^Boot([0-9A-Fa-f]{4})(\*?) (.*)$`)
	bootOrderLine = regexp.MustCompile(`^BootOrder: ?([0-9A-Fa-f,]*)$`)
	bootNextLine  = regexp.MustCompile(`^BootNext: ?([0-9A-Fa-f]{4})$`)
)

// efiState is efibootmgr's view of the boot variables.
type efiState struct {
	Entries map[string]string
	Active  map[string]bool
	Order   []string
	Next    string
}

func parseEFI(out []byte) efiState {
	state := efiState{Entries: map[string]string{}, Active: map[string]bool{}}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimRight(line, "\r")
		if m := bootEntryLine.FindStringSubmatch(line); m != nil {
			number := strings.ToUpper(m[1])
			state.Entries[number] = m[3]
			state.Active[number] = m[2] == "*"
		} else if m := bootOrderLine.FindStringSubmatch(line); m != nil {
			for _, n := range strings.Split(m[1], ",") {
				if n != "" {
					state.Order = append(state.Order, strings.ToUpper(n))
				}
			}
		} else if m := bootNextLine.FindStringSubmatch(line); m != nil {
			state.Next = strings.ToUpper(m[1])
		}
	}
	return state
}

func (in *Installer) readEFI(ctx context.Context) (efiState, error) {
	out, err := in.Run.Run(ctx, "efibootmgr", "-v")
	if err != nil {
		return efiState{}, err
	}
	return parseEFI(out), nil
}

// findLoader returns the ESP-relative path of the first loader present,
// matching names without regard to case as FAT does, in UEFI's
// backslash form.
func findLoader(espDir string) (string, error) {
	for _, candidate := range loaderCandidates {
		dir := espDir
		var parts []string
		found := true
		for _, want := range candidate {
			entries, err := os.ReadDir(dir)
			if err != nil {
				found = false
				break
			}
			match := ""
			for _, e := range entries {
				if strings.EqualFold(e.Name(), want) {
					match = e.Name()
					break
				}
			}
			if match == "" {
				found = false
				break
			}
			parts = append(parts, match)
			dir = dir + "/" + match
		}
		if found {
			if info, err := os.Stat(dir); err == nil && info.Mode().IsRegular() {
				return `\` + strings.Join(parts, `\`), nil
			}
		}
	}
	return "", errors.New("the ESP has no shimx64.efi, grubx64.efi or BOOTX64.EFI")
}

// createBootEntry deletes the entries earlier installs left, adds an entry
// for the installed loader, first in BootOrder, sets BootNext to it, and
// reads both back. It finds the new entry as the one that was not there
// once the earlier entries were deleted.
func (in *Installer) createBootEntry(ctx context.Context, target disk, image stagedImage, before efiState) error {
	esp := image.Layout.ESP
	device := "/dev/" + target.PartitionName(esp.Number)
	if err := in.reverify(target); err != nil {
		return err
	}
	if err := os.MkdirAll(in.ESPDir, 0o700); err != nil {
		return refuse(CodeBootEntry, err)
	}
	if _, err := in.Run.Run(ctx, "mount", "-t", "vfat", "-o", "ro", device, in.ESPDir); err != nil {
		return refuse(CodeBootEntry, err)
	}
	loader, findErr := findLoader(in.ESPDir)
	if _, err := in.Run.Run(ctx, "umount", in.ESPDir); err != nil {
		return refuse(CodeUnmount, err)
	}
	if findErr != nil {
		return refuse(CodeBootEntry, findErr)
	}
	if err := in.reverify(target); err != nil {
		return err
	}
	in.bootTouched = true
	before, err := in.removeEarlierBootEntries(ctx, before)
	if err != nil {
		return err
	}
	// A failed install's disarm removes only the entries added after this
	// point: the earlier ones are gone already, and the new entry may take
	// the number one of them had.
	in.efiBefore = before
	if _, err := in.Run.Run(ctx, "efibootmgr", "--create", "--disk", target.Path(), "--part", strconv.Itoa(esp.Number), "--label", bootLabel(image.Layout.Family), "--loader", loader); err != nil {
		return refuse(CodeBootEntry, err)
	}
	after, err := in.readEFI(ctx)
	if err != nil {
		return refuse(CodeBootEntry, err)
	}
	var added []string
	for number := range after.Entries {
		if _, existed := before.Entries[number]; !existed {
			added = append(added, number)
		}
	}
	if len(added) != 1 {
		return refuse(CodeBootEntry, fmt.Errorf("efibootmgr --create added %d entries, want 1", len(added)))
	}
	entry := added[0]
	if _, err := in.Run.Run(ctx, "efibootmgr", "--bootnext", entry); err != nil {
		return refuse(CodeBootEntry, err)
	}
	final, err := in.readEFI(ctx)
	if err != nil {
		return refuse(CodeBootEntry, err)
	}
	return verifyBootEntry(final, entry, esp.Unique, loader, bootLabel(image.Layout.Family))
}

// removeEarlierBootEntries deletes every entry labelled BootLabel or
// TalosBootLabel, which only an earlier install creates, and a BootNext
// naming one, then reads both back. Entries with any other label are left
// alone. It returns the boot variables as it left them.
func (in *Installer) removeEarlierBootEntries(ctx context.Context, before efiState) (efiState, error) {
	earlier := fleetBootEntries(before)
	if len(earlier) == 0 {
		return before, nil
	}
	for _, number := range earlier {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--bootnum", number, "--delete-bootnum"); err != nil {
			return efiState{}, refuse(CodeBootEntry, fmt.Errorf("delete the earlier boot entry Boot%s: %w", number, err))
		}
	}
	if slices.Contains(earlier, before.Next) {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--delete-bootnext"); err != nil {
			return efiState{}, refuse(CodeBootEntry, fmt.Errorf("clear BootNext, which names the earlier boot entry Boot%s: %w", before.Next, err))
		}
	}
	after, err := in.readEFI(ctx)
	if err != nil {
		return efiState{}, refuse(CodeBootEntry, err)
	}
	if left := fleetBootEntries(after); len(left) != 0 {
		return efiState{}, refuse(CodeBootEntry, fmt.Errorf("earlier Fleet boot entries %v are still present", left))
	}
	if slices.Contains(earlier, after.Next) {
		return efiState{}, refuse(CodeBootEntry, fmt.Errorf("BootNext still names the deleted boot entry Boot%s", after.Next))
	}
	for _, number := range earlier {
		label, _, _ := strings.Cut(before.Entries[number], "\t")
		in.logf("removed the earlier boot entry Boot%s %s", number, label)
	}
	return after, nil
}

// verifyBootEntry checks that entry is active, first in BootOrder, is
// BootNext, and points at the ESP's partition GUID and the loader.
func verifyBootEntry(state efiState, entry, espGUID, loader, label string) error {
	line := strings.ToLower(state.Entries[entry])
	switch {
	case !state.Active[entry]:
		return refuse(CodeBootEntry, fmt.Errorf("Boot%s is not active", entry))
	case len(state.Order) == 0 || state.Order[0] != entry:
		return refuse(CodeBootEntry, fmt.Errorf("Boot%s is not first in BootOrder %v", entry, state.Order))
	case state.Next != entry:
		return refuse(CodeBootEntry, fmt.Errorf("BootNext is %q, not %s", state.Next, entry))
	case !strings.Contains(line, strings.ToLower(espGUID)):
		return refuse(CodeBootEntry, fmt.Errorf("Boot%s does not name the ESP %s: %s", entry, espGUID, state.Entries[entry]))
	case !strings.Contains(line, strings.ToLower("file("+loader+")")):
		return refuse(CodeBootEntry, fmt.Errorf("Boot%s does not load %s: %s", entry, loader, state.Entries[entry]))
	case !strings.HasPrefix(line, strings.ToLower(label)):
		return refuse(CodeBootEntry, fmt.Errorf("Boot%s is not labelled %s", entry, label))
	}
	return nil
}
