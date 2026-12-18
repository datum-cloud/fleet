package osinstall

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
	"k8s.io/utils/ptr"
)

func (in *Installer) runWipe(ctx context.Context, client *http.Client, configURL string, body []byte) error {
	config, err := httpsboot.DecodeWipeConfig(strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	if _, err := sameWindow(configURL, config.Status.URL); err != nil {
		return fmt.Errorf("%w: %w", ErrNoStatus, err)
	}
	in.logf("operation %s: wipe started", config.Operation)
	if err := in.postStatus(ctx, client, config.Status.URL, httpsboot.InstallerStatus{State: httpsboot.InstallerStarted}, shortRetry); err != nil {
		return refuse(CodeStatusUnreachable, err)
	}
	wiped, err := in.wipe(ctx, config)
	if err != nil {
		code := RefusalCode(err)
		in.logf("operation %s: wipe failed %s: %v", config.Operation, code, err)
		if postErr := in.postStatus(ctx, client, config.Status.URL, httpsboot.InstallerStatus{State: httpsboot.InstallerFailed, Code: code, Wiped: wiped}, shortRetry); postErr != nil {
			in.logf("post failed status: %v", postErr)
		}
		return err
	}
	if err := in.postStatus(ctx, client, config.Status.URL, httpsboot.InstallerStatus{State: httpsboot.InstallerWritten, Wiped: wiped}, writtenRetry); err != nil {
		in.logf("operation %s: wiped, but the endpoint did not take it: %v", config.Operation, err)
		return refuse(CodeWrittenUnreachable, err)
	}
	in.logf("operation %s: wiped; powering off", config.Operation)
	return in.Host.PowerOff()
}

func (in *Installer) wipe(ctx context.Context, config httpsboot.WipeConfig) ([]httpsboot.WipedDisk, error) {
	if err := sameRoot(in.BootRoot, config.TrustPEM); err != nil {
		return nil, refuse(CodeTrustMismatch, err)
	}
	uuid, err := systemUUID(in.Sys)
	if err != nil {
		return nil, refuse(CodeSystemUUID, err)
	}
	if uuid != config.SystemUUID {
		return nil, refuse(CodeWrongServer, fmt.Errorf("this server is %s, not %s", uuid, config.SystemUUID))
	}
	if err := httpsboot.WipeDisks(config.InstallTarget, config.Disks); err != nil {
		return nil, refuse(CodeWipeInstallTarget, err)
	}
	target, err := findDisk(in.Sys, config.InstallTarget)
	if err != nil {
		return nil, refuse(CodeWipeInstallTarget, fmt.Errorf("the install target: %w", err))
	}
	checked := make([]disk, 0, len(config.Disks))
	for _, serial := range config.Disks {
		named, err := in.wipeDisk(ctx, serial, target)
		if err != nil {
			return nil, err
		}
		checked = append(checked, named)
	}
	bootDisk, bootEntry := in.bootDrive(ctx, checked)
	limit := httpsboot.WipeSignatureLimit(len(checked))
	found := make([][]string, len(checked))
	for i, named := range checked {
		if found[i], err = in.signatures(ctx, named); err != nil {
			return nil, err
		}
	}
	wiped := make([]httpsboot.WipedDisk, 0, len(checked))
	stopped := func(err error) ([]httpsboot.WipedDisk, error) {
		if len(wiped) == 0 {
			return nil, err
		}
		if !MayHaveWritten(RefusalCode(err)) {
			err = refuse(CodeWipeRefusedAfterWipe, err)
		}
		return wiped, err
	}
	for i, named := range checked {
		again, err := in.wipeDisk(ctx, named.Serial, target)
		if err != nil {
			return stopped(err)
		}
		if again != named {
			return stopped(refuse(CodeWipeDiskChanged, fmt.Errorf("disk %s changed from %+v to %+v before its wipe", named.Serial, named, again)))
		}
		removed, err := in.erase(ctx, named)
		if err != nil {
			return stopped(err)
		}
		if after, err := findDisk(in.Sys, named.Serial); err != nil {
			return stopped(refuse(CodeWipeFailed, fmt.Errorf("disk %s could not be found again after its wipe: %w", named.Serial, err)))
		} else if after != named {
			return stopped(refuse(CodeWipeFailed, fmt.Errorf("disk %s changed from %+v to %+v during its wipe", named.Serial, named, after)))
		}
		if remaining, err := in.signatures(ctx, named); err != nil {
			return stopped(refuse(CodeWipeRemaining, fmt.Errorf("disk %s could not be read back: %w", named.Serial, err)))
		} else if len(remaining) > 0 {
			return stopped(refuse(CodeWipeRemaining, fmt.Errorf("disk %s still carries %s after its wipe", named.Serial, strings.Join(remaining, ", "))))
		}
		wipedDisk := httpsboot.WipedDisk{Serial: named.Serial, SizeBytes: named.SizeBytes, Device: named.Dev}
		wipedDisk.Found, wipedDisk.FoundDropped = bounded(found[i], limit)
		wipedDisk.Removed, wipedDisk.RemovedDropped = bounded(removed, limit)
		if i == bootDisk {
			wipedDisk.BootEntry = bootEntry
		}
		wiped = append(wiped, wipedDisk)
		in.logf("wiped %s, serial %s: found %s, removed %s", named.Path(), named.Serial, strings.Join(found[i], " "), strings.Join(removed, " "))
	}
	in.Host.Sync()
	return wiped, nil
}

func (in *Installer) wipeDisk(ctx context.Context, serial string, target disk) (disk, error) {
	named, err := findDisk(in.Sys, serial)
	switch code := RefusalCode(err); {
	case err == nil:
	case code == CodeDiskAbsent:
		return disk{}, refuse(CodeWipeDiskAbsent, err)
	case code == CodeDiskAmbiguous:
		return disk{}, refuse(CodeWipeDiskAmbiguous, err)
	default:
		return disk{}, refuse(CodeWipeDiskUnreadable, err)
	}
	if named.ReadOnly {
		return disk{}, refuse(CodeWipeDiskReadOnly, fmt.Errorf("disk %s is read-only", serial))
	}
	if named.Name == target.Name || named.Dev == target.Dev {
		return disk{}, refuse(CodeWipeInstallTarget, fmt.Errorf("disk %s is the install target", serial))
	}
	if removable, err := readTrimmed(in.Sys, path.Join("sys/block", named.Name, "removable")); err == nil && removable != "0" {
		return disk{}, refuse(CodeWipeBootMedia, fmt.Errorf("disk %s is removable media", serial))
	}
	if err := validateInactiveDisk(ctx, in.Run, named); err != nil {
		return disk{}, refuse(CodeWipeDiskInUse, err)
	}
	if holders, err := fs.ReadDir(in.Sys, path.Join("sys/block", named.Name, "holders")); err == nil && len(holders) > 0 {
		return disk{}, refuse(CodeWipeDiskInUse, fmt.Errorf("disk %s is held by %s", serial, holders[0].Name()))
	}
	if opener, err := openedBy(in.Sys, named); err != nil {
		return disk{}, refuse(CodeWipeDiskInUse, err)
	} else if opener != "" {
		return disk{}, refuse(CodeWipeDiskInUse, fmt.Errorf("disk %s is open in process %s", serial, opener))
	}
	device, err := in.openTarget(named)
	if err != nil {
		code := CodeWipeDiskInUse
		if RefusalCode(err) == CodeDiskChanged {
			code = CodeWipeDiskChanged
		}
		return disk{}, refuse(code, err)
	}
	if err := device.Close(); err != nil {
		return disk{}, refuse(CodeWipeDiskInUse, err)
	}
	return named, nil
}

func (in *Installer) nodes(named disk) ([]string, error) {
	dir := path.Join("sys/dev/block", named.Dev)
	entries, err := fs.ReadDir(in.Sys, dir)
	if err != nil {
		return nil, fmt.Errorf("disk %s, device %s: %w", named.Serial, named.Dev, err)
	}
	numbers := []string{named.Dev}
	for _, entry := range entries {
		if _, err := fs.Stat(in.Sys, path.Join(dir, entry.Name(), "partition")); err != nil {
			continue
		}
		number, err := readTrimmed(in.Sys, path.Join(dir, entry.Name(), "dev"))
		if err != nil {
			return nil, fmt.Errorf("the device number of partition %s of device %s: %w", entry.Name(), named.Dev, err)
		}
		numbers = append(numbers, number)
	}
	nodes := make([]string, 0, len(numbers))
	for _, number := range numbers {
		node, err := in.Host.BlockNode(number)
		if err != nil {
			return nil, fmt.Errorf("the node of device %s: %w", number, err)
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func (in *Installer) signatures(ctx context.Context, named disk) ([]string, error) {
	nodes, err := in.nodes(named)
	if err != nil {
		return nil, refuse(CodeSignatureUnreadable, err)
	}
	var kinds []string
	for _, node := range nodes {
		out, err := in.Run.Run(ctx, "wipefs", "--no-act", "--noheadings", "--output", "TYPE", node)
		if err != nil {
			return nil, refuse(CodeSignatureUnreadable, err)
		}
		kinds = append(kinds, strings.Fields(string(out))...)
	}
	out, err := in.Run.Run(ctx, "blkid", "-p", "-o", "export", nodes[0])
	var exit *ExitError
	switch {
	case err == nil:
		records, err := parseExport(out)
		if err != nil {
			return nil, refuse(CodeSignatureUnreadable, err)
		}
		for _, record := range records {
			if kind := record.Values["TYPE"]; kind != "" {
				kinds = append(kinds, kind)
			} else if kind := record.Values["PTTYPE"]; kind != "" {
				kinds = append(kinds, kind)
			}
		}
	case errors.As(err, &exit) && exit.Code == 2 && len(strings.TrimSpace(string(out))) == 0:
	default:
		return nil, refuse(CodeSignatureUnreadable, fmt.Errorf("blkid -p %s: %w", nodes[0], err))
	}
	return distinct(kinds), nil
}

var erased = regexp.MustCompile(`bytes were erased at offset [0-9a-fx]+ \(([^)]+)\)`)

func (in *Installer) erase(ctx context.Context, named disk) ([]string, error) {
	nodes, err := in.nodes(named)
	if err != nil {
		return nil, refuse(CodeWipeFailed, err)
	}
	diskNode := nodes[0]
	slices.Reverse(nodes)
	var removed []string
	for _, node := range nodes {
		out, err := in.Run.Run(ctx, "wipefs", "--all", node)
		if err != nil {
			return nil, refuse(CodeWipeFailed, fmt.Errorf("wipefs %s: %w", node, err))
		}
		for _, match := range erased.FindAllStringSubmatch(string(out), -1) {
			removed = append(removed, match[1])
		}
	}
	device, err := in.openTargetAt(diskNode, named)
	if err != nil {
		return nil, refuse(CodeWipeFailed, err)
	}
	defer device.Close()
	if err := device.Sync(); err != nil {
		return nil, refuse(CodeWipeFailed, err)
	}
	if err := device.FlushBuffers(); err != nil {
		return nil, refuse(CodeWipeFailed, err)
	}
	if err := device.RereadPartitions(); err != nil {
		return nil, refuse(CodeWipeFailed, fmt.Errorf("reread the partitions of %s: %w", diskNode, err))
	}
	return distinct(removed), nil
}

var bootDisk = regexp.MustCompile(`HD\([0-9]+,GPT,([0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12})`)

func (in *Installer) bootDrive(ctx context.Context, checked []disk) (int, string) {
	state, err := in.readEFI(ctx)
	if err != nil {
		in.logf("the UEFI boot order could not be read, so no boot entry is recorded: %v", err)
		return -1, ""
	}
	devices, err := probeOthers(ctx, in.Run)
	if err != nil {
		in.logf("the partitions could not be listed, so no boot entry is recorded: %v", err)
		return -1, ""
	}
	partitions := map[string]string{}
	for _, device := range devices {
		if id := strings.ToLower(device.Values["PARTUUID"]); id != "" {
			partitions[id] = device.Name
		}
	}
	for _, number := range state.Order {
		match := bootDisk.FindStringSubmatch(state.Entries[number])
		if !state.Active[number] || match == nil {
			continue
		}
		name, present := partitions[strings.ToLower(match[1])]
		if !present {
			continue
		}
		for index, named := range checked {
			if ownedBy(named, name) {
				in.logf("disk %s holds %s, which Boot%s, the first disk entry in the UEFI boot order, starts from", named.Serial, name, number)
				return index, number
			}
		}
		return -1, ""
	}
	return -1, ""
}

var signatureChar = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func distinct(kinds []string) []string {
	var out []string
	for _, kind := range kinds {
		kind = signatureChar.ReplaceAllString(kind, "_")
		if len(kind) > httpsboot.MaxWipeSignatureChars {
			kind = kind[:httpsboot.MaxWipeSignatureChars]
		}
		if kind != "" && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	return out
}

func bounded(kinds []string, limit int) ([]string, *int32) {
	kept := kinds[:min(len(kinds), limit)]
	return kept, ptr.To(int32(len(kinds) - len(kept)))
}

func openedBy(sys fs.FS, named disk) (string, error) {
	devices, err := targetDevices(sys, named)
	if err != nil {
		return "", err
	}
	paths := map[string]bool{}
	for _, name := range devices {
		paths["/dev/"+name] = true
	}
	processes, err := fs.ReadDir(sys, "proc")
	if err != nil {
		return "", fmt.Errorf("list processes: %w", err)
	}
	for _, process := range processes {
		if !process.IsDir() || strings.Trim(process.Name(), "0123456789") != "" {
			continue
		}
		dir := path.Join("proc", process.Name(), "fd")
		fds, err := fs.ReadDir(sys, dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			if target, err := fs.ReadLink(sys, path.Join(dir, fd.Name())); err == nil && paths[target] {
				return process.Name(), nil
			}
		}
	}
	return "", nil
}
