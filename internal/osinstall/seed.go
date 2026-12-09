package osinstall

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"go.datum.net/fleet/internal/httpsboot"
)

// The first-boot report, installed onto the target. The installed Debian
// runs it with its own python3.
var (
	//go:embed firstboot/fleet-first-boot-report
	reportScript []byte
	//go:embed firstboot/fleet-first-boot-report.service
	reportUnit []byte
)

const (
	reportScriptPath = "usr/local/libexec/fleet-first-boot-report"
	reportUnitName   = "fleet-first-boot-report.service"
	reportUnitPath   = "etc/systemd/system/" + reportUnitName
	reportUnitLink   = "etc/systemd/system/multi-user.target.wants/" + reportUnitName
	reportConfigPath = "etc/fleet/report.json"
	talosReportPath  = "fleet/report.json"
	seedDir          = "var/lib/cloud/seed/nocloud"
	// datasourcePath sorts after Debian's 90_dpkg.cfg, which also sets
	// datasource_list, so this file's list wins.
	datasourcePath = "etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg"
)

// datasourceConfig limits cloud-init to the NoCloud seed, so nothing on the
// boot network can supply user-data through a network datasource.
const datasourceConfig = "datasource_list:\n  - NoCloud\n"

// ReportConfig is /etc/fleet/report.json on the installed OS: where and
// with what token to report, the only CA to trust for it, the image digest
// the installer wrote, and the report window's end when the config names
// one.
type ReportConfig struct {
	URL         string `json:"url"`
	Token       string `json:"token"`
	CA          string `json:"ca"`
	ImageDigest string `json:"imageDigest"`
	Expires     string `json:"expires,omitempty"`
}

type seedFile struct {
	name string
	mode os.FileMode
	data []byte
}

// seedFiles are the files the installer adds to the installed root: a
// NoCloud seed that names the host and brings up the boot NIC with DHCP,
// the datasource file that limits cloud-init to that seed, and the
// first-boot report with its config.
func seedFiles(config httpsboot.InstallConfig, bootMAC string, userData []byte) ([]seedFile, error) {
	if !httpsboot.ValidHostname(config.Hostname) {
		return nil, errors.New("the config's hostname is not a valid hostname")
	}
	report, err := reportConfig(config)
	if err != nil {
		return nil, err
	}
	metaData := fmt.Sprintf("instance-id: fleet-%s\n", config.Operation)
	if config.Hostname != "" {
		metaData += fmt.Sprintf("local-hostname: %q\n", config.Hostname)
	}
	if userData == nil {
		userData = []byte(defaultUserData)
	}
	networkConfig := fmt.Sprintf("version: 2\nethernets:\n  boot:\n    match:\n      macaddress: %q\n    dhcp4: true\n", bootMAC)
	return []seedFile{
		{path.Join(seedDir, "meta-data"), 0o644, []byte(metaData)},
		{userDataPath, 0o600, userData},
		{path.Join(seedDir, "network-config"), 0o644, []byte(networkConfig)},
		{datasourcePath, 0o644, []byte(datasourceConfig)},
		{reportConfigPath, 0o600, report},
		{reportScriptPath, 0o755, reportScript},
		{reportUnitPath, 0o644, reportUnit},
	}, nil
}

func reportConfig(config httpsboot.InstallConfig) ([]byte, error) {
	report, err := json.Marshal(ReportConfig{URL: config.Report.URL, Token: config.Report.Token, CA: config.TrustPEM, ImageDigest: config.Image.Digest,
		Expires: config.Report.Expires})
	if err != nil {
		return nil, err
	}
	return append(report, '\n'), nil
}

// mountRoot mounts the installed root partition at TargetDir, or for a
// Talos image the ESP, where its report config goes.
func (in *Installer) mountRoot(ctx context.Context, target disk, image stagedImage, options ...string) error {
	if err := in.reverify(target); err != nil {
		return err
	}
	if err := os.MkdirAll(in.TargetDir, 0o700); err != nil {
		return refuse(CodeSeed, err)
	}
	device := "/dev/" + target.PartitionName(image.Layout.Root.Number)
	fstype := "ext4"
	if image.Layout.Family == familyTalos {
		device = "/dev/" + target.PartitionName(image.Layout.ESP.Number)
		fstype = "vfat"
		options = append(options, "-o", "umask=0077")
	}
	args := append(append([]string{"-t", fstype}, options...), device, in.TargetDir)
	if _, err := in.Run.Run(ctx, "mount", args...); err != nil {
		return refuse(CodeSeed, err)
	}
	in.rootMounted = true
	return nil
}

func (in *Installer) unmountRoot(ctx context.Context) error {
	if _, err := in.Run.Run(ctx, "umount", in.TargetDir); err != nil {
		return refuse(CodeUnmount, err)
	}
	in.rootMounted = false
	return nil
}

// seed mounts the installed root partition and adds the seed files and
// the enabled report unit.
func (in *Installer) seed(ctx context.Context, config httpsboot.InstallConfig, bootMAC string, userData []byte, target disk, image stagedImage) (err error) {
	if image.Layout.Family == familyTalos {
		return in.seedTalos(ctx, config, userData, target, image)
	}
	files, err := seedFiles(config, bootMAC, userData)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	if err := in.mountRoot(ctx, target, image); err != nil {
		return err
	}
	defer func() {
		if unmountErr := in.unmountRoot(ctx); unmountErr != nil && err == nil {
			err = unmountErr
		}
	}()
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	defer root.Close()
	if _, err := root.Stat("etc/debian_version"); err != nil {
		return refuse(CodeSeed, fmt.Errorf("the installed root has no /etc/debian_version: %w", err))
	}
	if userData != nil {
		if _, err := root.Stat(cloudInitPath); err != nil {
			return refuse(CodeBootstrapNoCloudInit, fmt.Errorf("the installed root has no /%s: %w", cloudInitPath, err))
		}
	}
	in.bootstrapSeeded = userData != nil
	for _, f := range files {
		if err := root.MkdirAll(path.Dir(f.name), 0o755); err != nil {
			return refuse(CodeSeed, err)
		}
		if err := root.WriteFile(f.name, f.data, f.mode); err != nil {
			return refuse(CodeSeed, err)
		}
		if err := root.Chmod(f.name, f.mode); err != nil {
			return refuse(CodeSeed, err)
		}
	}
	for _, dir := range []string{seedDir, path.Dir(reportConfigPath)} {
		if err := root.Chmod(dir, 0o700); err != nil {
			return refuse(CodeSeed, err)
		}
	}
	if err := root.MkdirAll(path.Dir(reportUnitLink), 0o755); err != nil {
		return refuse(CodeSeed, err)
	}
	if err := root.Remove(reportUnitLink); err != nil && !os.IsNotExist(err) {
		return refuse(CodeSeed, err)
	}
	if err := root.Symlink("/"+reportUnitPath, reportUnitLink); err != nil {
		return refuse(CodeSeed, err)
	}
	return nil
}

func (in *Installer) seedTalos(ctx context.Context, config httpsboot.InstallConfig, userData []byte, target disk, image stagedImage) (err error) {
	if userData != nil {
		return refuse(CodeBootstrapNoCloudInit, errors.New("a Talos image takes no cloud-init user data"))
	}
	report, err := reportConfig(config)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	if err := in.mountRoot(ctx, target, image); err != nil {
		return err
	}
	defer func() {
		if unmountErr := in.unmountRoot(ctx); unmountErr != nil && err == nil {
			err = unmountErr
		}
	}()
	if _, err := findLoader(in.TargetDir); err != nil {
		return refuse(CodeSeed, fmt.Errorf("the installed ESP is not Talos's: %w", err))
	}
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	defer root.Close()
	if err := root.MkdirAll(path.Dir(talosReportPath), 0o700); err != nil {
		return refuse(CodeSeed, err)
	}
	if err := root.WriteFile(talosReportPath, report, 0o600); err != nil {
		return refuse(CodeSeed, err)
	}
	return nil
}

// removeReport deletes the report config, which holds the token, and the
// unit's enabling link from the mounted root, confirms both are gone, and
// replaces user-data with the empty default when it holds bootstrap data.
func (in *Installer) removeReport() error {
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if in.written.image.Layout.Family == familyTalos {
		if err := root.Remove(talosReportPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		if _, err := root.Lstat(talosReportPath); !os.IsNotExist(err) {
			return fmt.Errorf("%s is still present: %v", talosReportPath, err)
		}
		return nil
	}
	if _, err := root.Stat("etc/debian_version"); err != nil {
		return fmt.Errorf("the mounted root is not the installed Debian: %w", err)
	}
	for _, name := range []string{reportConfigPath, reportUnitLink} {
		if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		if _, err := root.Lstat(name); !os.IsNotExist(err) {
			return fmt.Errorf("%s is still present: %v", name, err)
		}
	}
	if in.bootstrapSeeded {
		return clearUserData(root)
	}
	return nil
}

// disarm makes a disk the installer has started seeding unable to report
// a first boot. It removes the boot entry the installer created and the
// BootNext pointing at it, which needs no disk, then disarms the disk.
func (in *Installer) disarm(ctx context.Context, target disk, image stagedImage) error {
	bootErr := in.removeBootEntry(ctx)
	diskErr := in.disarmDisk(ctx, target, image)
	switch {
	case diskErr != nil && bootErr != nil:
		return fmt.Errorf("the disk may still be armed and boots next: %v; removing its boot entry failed: %v", diskErr, bootErr)
	case diskErr != nil:
		return fmt.Errorf("the disk may still be armed: %v; its boot entry and BootNext were removed", diskErr)
	case bootErr != nil:
		in.logf("disarm: the report token is gone, but removing the boot entry failed: %v", bootErr)
	}
	return nil
}

// removeBootEntry deletes every boot entry labelled BootLabel that was not
// there before the install and clears a BootNext the install set, then
// reads both back.
func (in *Installer) removeBootEntry(ctx context.Context) error {
	if !in.bootTouched {
		return nil
	}
	state, err := in.readEFI(ctx)
	if err != nil {
		return err
	}
	added := in.addedBootEntries(state)
	for _, number := range added {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--bootnum", number, "--delete-bootnum"); err != nil {
			return err
		}
	}
	if state.Next != "" && (slices.Contains(added, state.Next) || state.Next != in.efiBefore.Next) {
		if _, err := in.Run.Run(ctx, "efibootmgr", "--delete-bootnext"); err != nil {
			return err
		}
	}
	after, err := in.readEFI(ctx)
	if err != nil {
		return err
	}
	if left := in.addedBootEntries(after); len(left) != 0 {
		return fmt.Errorf("boot entries %v are still present", left)
	}
	if after.Next != "" && after.Next != in.efiBefore.Next {
		return fmt.Errorf("BootNext is still %s", after.Next)
	}
	in.logf("disarm: removed boot entries %v and BootNext", added)
	return nil
}

func (in *Installer) addedBootEntries(state efiState) []string {
	var added []string
	for number, description := range state.Entries {
		if _, existed := in.efiBefore.Entries[number]; !existed && strings.HasPrefix(strings.ToLower(description), strings.ToLower(bootLabel(in.written.image.Layout.Family))) {
			added = append(added, number)
		}
	}
	slices.Sort(added)
	return added
}

// disarmDisk removes the token and the unit's link from the root
// filesystem when the root is mounted or mounts, and otherwise, or if that
// cannot be confirmed, wipes the start of the root and ESP partitions.
func (in *Installer) disarmDisk(ctx context.Context, target disk, image stagedImage) error {
	removed := errors.New("the root is not mounted")
	if !in.rootMounted {
		if err := in.mountRoot(ctx, target, image); err != nil {
			removed = err
		}
	}
	if in.rootMounted {
		removed = in.removeReport()
		in.Host.Sync()
		if err := in.unmountRoot(ctx); err != nil {
			in.logf("disarm: %v", err)
		}
	}
	if removed == nil {
		in.logf("disarm: removed the report token from the installed root")
		return nil
	}
	in.logf("disarm: could not remove the report token (%v); wiping the root and ESP partition starts", removed)
	if err := in.reverify(target); err != nil {
		return err
	}
	if err := in.wipeStarts(target, image); err != nil {
		return fmt.Errorf("remove the token: %v; wipe the partitions: %w", removed, err)
	}
	in.logf("disarm: wiped the root and ESP partition starts")
	return nil
}
