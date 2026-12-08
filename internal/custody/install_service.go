package custody

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
)

// ServiceInstallationDeadline is how long a staff installation may run: the
// HTTPS boot, the install, the disk boot and the first-boot report.
const ServiceInstallationDeadline = 60 * time.Minute

// ReasonServiceInstallInputs means a staff installation's inputs are not
// the one shape a staff installation may take: no sealed payload, network
// boot with no boot network, a UEFI image, one pinned https os download and
// one target disk named by serial.
const ReasonServiceInstallInputs = "ServiceInstallInputs"

// FirstBootClockSkew is how far the boot endpoint's clock may run ahead of
// the coordinator's when it stamps the first-boot report.
const FirstBootClockSkew = time.Minute

// maxFirstBootField bounds each string a first-boot report records.
const maxFirstBootField = 128

func serviceInstallation(installation *ops.DeviceInstallation) bool {
	return installation.Spec.Authority.ServiceRequest != nil
}

// installationDeadline is a staff installation's fixed deadline, or the
// delivery method's.
func installationDeadline(operation ops.Operation) time.Duration {
	installation := operation.(*ops.DeviceInstallation)
	if serviceInstallation(installation) {
		return ServiceInstallationDeadline
	}
	return DeliveryDeadline(installation.Spec.Delivery)
}

// installationReasons are the reasons a DeviceInstallation declares. Staff
// installations add their own, and the coordinator also raises
// TargetDisksUnknown for them, so it is declared from both.
func installationReasons() []Reason {
	reasons := []Reason{{Name: ReasonBootstrapUnavailable, RaisedBy: RaisedByCoordinator}, {Name: ReasonImageIncompatible, RaisedBy: RaisedByWorker}, {Name: ReasonBootstrapUnsupported, RaisedBy: RaisedByBoth},
		{Name: ReasonServiceInstallInputs, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator}}
	reasons = append(reasons, bootstrapReasons...)
	reasons = append(reasons, networkBootReasons...)
	for _, reason := range workerReasons {
		if reason.Name == ReasonTargetDisks {
			reason.RaisedBy = RaisedByBoth
		}
		reasons = append(reasons, reason)
	}
	return append(reasons, deliveryReasons...)
}

// ServiceInstallSerial returns the serial of a staff installation's one
// target disk.
func ServiceInstallSerial(spec ops.DeviceInstallationSpec) (string, error) {
	if len(spec.TargetDisks) != 1 {
		return "", errors.New("a staff installation names exactly one target disk")
	}
	return httpsboot.ParseTargetDisk(spec.TargetDisks[0])
}

// ServiceInstallImage returns the URL and digest of a staff installation's
// one os download.
func ServiceInstallImage(spec ops.DeviceInstallationSpec) (imageURL, digest string, err error) {
	if len(spec.Image.Downloads) != 1 || spec.Image.Downloads[0].Name != httpsboot.OSDownloadName {
		return "", "", errors.New("a staff installation lists exactly one download, named " + httpsboot.OSDownloadName)
	}
	return httpsboot.ParseOSImage(spec.Image.Downloads[0].Reference)
}

// checkServiceInstallation admits a staff installation only in its one
// shape, under the name the API server generated, on an Active Device no
// allocation still names, with a target disk discovery can tell apart from
// every other drive. It runs before the checks every installation has.
func checkServiceInstallation(ctx context.Context, admission *Admission) *Refusal {
	installation := admission.Operation.(*ops.DeviceInstallation)
	spec := installation.Spec
	if !apiServerGeneratedName(installation.Name, installation.GenerateName) {
		return refuse(ReasonNameMismatch, "a staff installation's name must be generated from its generateName %q", installation.GenerateName)
	}
	if lifecycle := inventory.LifecycleOf(admission.Device); lifecycle != inventory.DeviceActive {
		return refuse(ReasonDeviceNotActive, "the Device is %s", lifecycle)
	}
	if refusal := checkNoOccupant(ctx, admission); refusal != nil {
		return refusal
	}
	switch {
	case spec.Bootstrap != nil:
		return refuse(ReasonServiceInstallInputs, "a staff installation names a bootstrap Secret, never a sealed payload")
	case spec.Delivery != (ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}):
		return refuse(ReasonServiceInstallInputs, "a staff installation is delivered by network boot only")
	case spec.BootNetwork != nil:
		return refuse(ReasonServiceInstallInputs, "a staff installation carries no boot network: the site's DHCP is not synchronized")
	case !slices.Equal(spec.Image.FirmwareModes, []string{httpsboot.BootModeUEFI}):
		return refuse(ReasonServiceInstallInputs, "a staff installation's image lists exactly the UEFI firmware mode")
	}
	if _, _, err := ServiceInstallImage(spec); err != nil {
		return refuse(ReasonServiceInstallInputs, "%v", err)
	}
	serial, err := ServiceInstallSerial(spec)
	if err != nil {
		return refuse(ReasonServiceInstallInputs, "%v", err)
	}
	return checkTargetSerial(admission.Device, serial)
}

// checkNoOccupant refuses while an Active or Releasing allocation still
// names the Device, as a claim does: custody with no holder does not show the
// server is free when custody was lost and recreated under a running
// allocation. A read that fails decides nothing, and the staff installation
// waits until it expires.
func checkNoOccupant(ctx context.Context, admission *Admission) *Refusal {
	if admission.Reader == nil {
		return refuse(ReasonHolderMismatch, "the allocations naming the Device cannot be read")
	}
	occupant, err := Occupant(ctx, admission.Reader, admission.Device)
	if err != nil {
		refusal := refuse(ReasonHolderMismatch, "waiting: the allocations naming the Device could not be read: %v", err)
		refusal.Retry = true
		return refusal
	}
	if occupant != "" {
		return refuse(ReasonHolderMismatch, "allocation %s still names the Device", occupant)
	}
	return nil
}

// checkTargetSerial requires discovery's System to report exactly one drive
// with the serial, not in a RAID volume. A System whose Storage the BMC did
// not report is unknown, so the operator's serial stands and the installer's
// on-host match is the guard.
func checkTargetSerial(device *inventory.Device, serial string) *Refusal {
	system := discoveredSystem(device)
	if system == nil {
		return refuse(ReasonTargetDisks, "discovery has not read the system with the recorded UUID, so the target disk cannot be checked")
	}
	if system.Storage == nil {
		return nil
	}
	var matched []inventory.ObservedDrive
	for _, drive := range system.Storage.Drives {
		if strings.TrimSpace(drive.SerialNumber) == serial {
			matched = append(matched, drive)
		}
	}
	switch {
	case len(matched) == 0:
		return refuse(ReasonTargetDisks, "discovery reports no drive with serial %s", serial)
	case len(matched) > 1:
		return refuse(ReasonTargetDisks, "discovery reports %d drives with serial %s", len(matched), serial)
	case matched[0].InVolume:
		return refuse(ReasonTargetDisks, "drive %s backs a RAID volume, so the host does not address it", serial)
	}
	return nil
}

// validateFirstBoot bounds a first-boot report's fields. It holds for every
// phase's evidence; proveInstallation checks the content.
func validateFirstBoot(first *ops.FirstBootEvidence) error {
	if first == nil {
		return nil
	}
	for _, field := range []string{first.SystemUUID, first.RootDiskSerial, first.ImageDigest, first.BootMode, first.From} {
		if field == "" || len(field) > maxFirstBootField {
			return errors.New("a first-boot report records each field in at most 128 bytes")
		}
	}
	if first.ReportedAt.IsZero() {
		return errors.New("a first-boot report records when it was received")
	}
	if address, err := netip.ParseAddr(first.From); err != nil || address.String() != first.From {
		return errors.New("a first-boot report records the address it came from")
	}
	return nil
}

// proveInstallation is the proof a staff installation succeeded: the
// installed OS reported from its first boot, from the admitted server, off
// the target disk, running the admitted image in UEFI mode. One that names a
// bootstrap Secret also needs the installer to have verified, on disk, the
// digest custody recorded at admission. A provider installation's proof
// is unchanged.
func proveInstallation(operation ops.Operation, evidence *ops.InstallationEvidence) error {
	installation := operation.(*ops.DeviceInstallation)
	if !serviceInstallation(installation) {
		return nil
	}
	first := evidence.FirstBoot
	if first == nil {
		return errors.New("a staff installation succeeds only with the installed OS's first-boot report")
	}
	// AcceptResult hands the proof custody's snapshot and admission time,
	// and the time it accepts the result as the finish time.
	status := installation.Status
	snapshot := status.Snapshot
	if snapshot == nil || status.AdmittedAt == nil || status.FinishedAt == nil {
		return errors.New("the admission snapshot and times are not recorded, so the report cannot be checked")
	}
	if installation.Spec.BootstrapSecretRef != nil {
		record := sealed.RecordFromSnapshot(snapshot)
		if record == nil || evidence.InstallerVerifiedBootstrap != record.Digest {
			return errors.New("the installer did not verify the admitted bootstrap data on disk")
		}
	}
	switch reported := first.ReportedAt.Time; {
	case reported.Before(status.AdmittedAt.Time):
		return errors.New("the first-boot report is older than the installation's admission")
	case reported.After(status.FinishedAt.Add(FirstBootClockSkew)):
		return errors.New("the first-boot report is stamped later than the result that carries it")
	}
	serial, err := ServiceInstallSerial(installation.Spec)
	if err != nil {
		return err
	}
	_, digest, err := ServiceInstallImage(installation.Spec)
	if err != nil {
		return err
	}
	switch {
	case !strings.EqualFold(first.SystemUUID, snapshot.SystemUUID):
		return errors.New("the first-boot report names another system UUID than the admission snapshot")
	case first.RootDiskSerial != serial:
		return errors.New("the installed OS booted from another disk than the target disk")
	case first.ImageDigest != digest:
		return errors.New("the installed OS reports another image than the admitted one")
	case first.BootMode != httpsboot.BootModeUEFI:
		return errors.New("the installed OS did not boot in UEFI mode")
	}
	return nil
}

// The API server names a generateName create by truncating the prefix to
// maxGeneratedPrefix bytes and appending generatedSuffixLength characters
// from generatedNameAlphabet: k8s.io/apiserver@v0.37.3
// pkg/storage/names/generate.go:44-53 and k8s.io/apimachinery@v0.37.3
// pkg/util/rand/rand.go:83. A create that sets both a name and generateName
// keeps the fixed name, which this refuses unless it happens to have the
// same shape.
const (
	maxGeneratedPrefix    = 58
	generatedSuffixLength = 5
	generatedNameAlphabet = "bcdfghjklmnpqrstvwxz2456789"
)

func apiServerGeneratedName(name, generateName string) bool {
	prefix := generateName
	if len(prefix) > maxGeneratedPrefix {
		prefix = prefix[:maxGeneratedPrefix]
	}
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok || len(suffix) != generatedSuffixLength {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if strings.IndexByte(generatedNameAlphabet, suffix[i]) < 0 {
			return false
		}
	}
	return true
}

var verifiedDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// validateVerifiedBootstrap bounds the digest the installer verified on
// disk, for every phase. An installation that names a sealed payload, or
// none, must carry exactly that payload's digest, or none. One that names a
// bootstrap Secret may carry none, as a failure before the installer's
// check does; proveInstallation compares it with custody's record.
func validateVerifiedBootstrap(installation *ops.DeviceInstallation, verified string) error {
	if installation.Spec.BootstrapSecretRef != nil {
		if verified != "" && !verifiedDigest.MatchString(verified) {
			return errors.New("the evidence's verified bootstrap digest is not sha256:<hex>")
		}
		return nil
	}
	want := ""
	if reference := installation.Spec.Bootstrap; reference != nil {
		want = reference.Digest
	}
	if verified != want {
		return errors.New("the evidence does not prove the installer verified the admitted bootstrap data on disk")
	}
	return nil
}
