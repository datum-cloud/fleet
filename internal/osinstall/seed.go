package osinstall

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"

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
	seedDir          = "var/lib/cloud/seed/nocloud"
)

// ReportConfig is /etc/fleet/report.json on the installed OS: where and
// with what token to report, the only CA to trust for it, and the image
// digest the installer wrote.
type ReportConfig struct {
	URL         string `json:"url"`
	Token       string `json:"token"`
	CA          string `json:"ca"`
	ImageDigest string `json:"imageDigest"`
}

type seedFile struct {
	name string
	mode os.FileMode
	data []byte
}

// seedFiles are the files the installer adds to the installed root: a
// NoCloud seed that brings up the boot NIC with DHCP, and the first-boot
// report with its config.
func seedFiles(config httpsboot.InstallConfig, bootMAC string) ([]seedFile, error) {
	report, err := json.Marshal(ReportConfig{URL: config.Report.URL, Token: config.Report.Token, CA: config.TrustPEM, ImageDigest: config.Image.Digest})
	if err != nil {
		return nil, err
	}
	metaData := fmt.Sprintf("instance-id: fleet-%s\n", config.Operation)
	userData := "#cloud-config\n{}\n"
	networkConfig := fmt.Sprintf("version: 2\nethernets:\n  boot:\n    match:\n      macaddress: %q\n    dhcp4: true\n", bootMAC)
	return []seedFile{
		{path.Join(seedDir, "meta-data"), 0o644, []byte(metaData)},
		{path.Join(seedDir, "user-data"), 0o644, []byte(userData)},
		{path.Join(seedDir, "network-config"), 0o644, []byte(networkConfig)},
		{reportConfigPath, 0o600, append(report, '\n')},
		{reportScriptPath, 0o755, reportScript},
		{reportUnitPath, 0o644, reportUnit},
	}, nil
}

// mountRoot mounts the installed root partition at TargetDir.
func (in *Installer) mountRoot(ctx context.Context, target disk, image stagedImage) error {
	if err := in.reverify(target); err != nil {
		return err
	}
	if err := os.MkdirAll(in.TargetDir, 0o700); err != nil {
		return refuse(CodeSeed, err)
	}
	device := "/dev/" + target.PartitionName(image.Layout.Root.Number)
	if _, err := in.Run.Run(ctx, "mount", "-t", "ext4", device, in.TargetDir); err != nil {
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
func (in *Installer) seed(ctx context.Context, config httpsboot.InstallConfig, bootMAC string, target disk, image stagedImage) (err error) {
	files, err := seedFiles(config, bootMAC)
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
	if err := root.Chmod(path.Dir(reportConfigPath), 0o700); err != nil {
		return refuse(CodeSeed, err)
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

// removeReport deletes the report config, which holds the token, and the
// unit's enabling link from the mounted root, and confirms both are gone.
func (in *Installer) removeReport() error {
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return err
	}
	defer root.Close()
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
	return nil
}

// disarm makes a disk the installer has started seeding unable to report
// a first boot. It removes the token and the unit's link from the root
// filesystem when the root is mounted or mounts, and otherwise, or if that
// cannot be confirmed, wipes the start of the root and ESP partitions.
func (in *Installer) disarm(ctx context.Context, target disk, image stagedImage) error {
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
