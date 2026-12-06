package osinstall

import (
	"context"
	_ "embed"
	"encoding/json"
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

// seed mounts the installed root partition and adds the seed files and
// the enabled report unit.
func (in *Installer) seed(ctx context.Context, config httpsboot.InstallConfig, bootMAC string, target disk, image stagedImage) (err error) {
	files, err := seedFiles(config, bootMAC)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	device := "/dev/" + target.PartitionName(image.Layout.Root.Number)
	if err := os.MkdirAll(in.TargetDir, 0o700); err != nil {
		return refuse(CodeSeed, err)
	}
	if _, err := in.Run.Run(ctx, "mount", "-t", "ext4", device, in.TargetDir); err != nil {
		return refuse(CodeSeed, err)
	}
	defer func() {
		if _, unmountErr := in.Run.Run(ctx, "umount", in.TargetDir); unmountErr != nil && err == nil {
			err = refuse(CodeUnmount, unmountErr)
		}
	}()
	root, err := os.OpenRoot(in.TargetDir)
	if err != nil {
		return refuse(CodeSeed, err)
	}
	defer root.Close()
	if _, err := root.Stat("etc/debian_version"); err != nil {
		return refuse(CodeImageLayout, fmt.Errorf("the installed root has no /etc/debian_version: %w", err))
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
