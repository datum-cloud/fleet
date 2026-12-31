package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ServiceInstallationDeadline is how long a staff installation may run: the
// HTTPS boot, the install, the disk boot and the first-boot report.
const ServiceInstallationDeadline = 60 * time.Minute

const InstallWindowClosedStep = "install-close"

// ReasonServiceInstallInputs means a staff installation's inputs are not
// the one shape a staff installation may take: no sealed payload, network
// boot with no boot network, a UEFI image, one pinned https or gs os download and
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

// installationDeadline is a physical HTTPS installation's fixed deadline, or the
// delivery method's.
func installationDeadline(operation ops.Operation) time.Duration {
	installation := operation.(*ops.DeviceInstallation)
	if serviceInstallation(installation) || installation.Spec.HTTPSInstall != nil {
		return ServiceInstallationDeadline
	}
	return DeliveryDeadline(installation.Spec.Delivery)
}

// installationReasons are the reasons a DeviceInstallation declares. Staff
// installations add their own, and the coordinator also raises
// TargetDisksUnknown for them, so it is declared from both.
func installationReasons() []Reason {
	reasons := []Reason{{Name: ReasonBootstrapUnavailable, RaisedBy: RaisedByCoordinator}, {Name: ReasonImageIncompatible, RaisedBy: RaisedByWorker}, {Name: ReasonBootstrapUnsupported, RaisedBy: RaisedByBoth},
		{Name: ReasonServiceInstallInputs, RaisedBy: RaisedByCoordinator}, {Name: ReasonDeviceNotActive, RaisedBy: RaisedByCoordinator}, {Name: ReasonPredecessorMismatch, RaisedBy: RaisedByCoordinator}, {Name: ReasonPredecessorUnknown, RaisedBy: RaisedByCoordinator}}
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

// ServiceInstallSerial returns the serial of a physical installation's one
// target disk.
func ServiceInstallSerial(spec ops.DeviceInstallationSpec) (string, error) {
	if len(spec.TargetDisks) != 1 {
		return "", fmt.Errorf("an HTTPS installation names exactly one target disk, as %s<drive serial>", httpsboot.TargetDiskPrefix)
	}
	return httpsboot.ParseTargetDisk(spec.TargetDisks[0])
}

// ServiceInstallImage returns the URL and digest of a physical installation's
// one os download.
func ServiceInstallImage(spec ops.DeviceInstallationSpec) (imageURL, digest string, err error) {
	if len(spec.Image.Downloads) != 1 || spec.Image.Downloads[0].Name != httpsboot.OSDownloadName {
		return "", "", errors.New("an HTTPS installation lists exactly one download, named " + httpsboot.OSDownloadName)
	}
	reference := spec.Image.Downloads[0].Reference
	if at := strings.LastIndex(reference, "@sha256:"); at < 0 || !verifiedDigest.MatchString(reference[at+1:]) {
		message := fmt.Sprintf("the %s download reference must end in @sha256:<the image digest>", httpsboot.OSDownloadName)
		if verifiedDigest.MatchString(spec.Image.Digest) {
			message += fmt.Sprintf(", such as @%s from spec.image.digest", spec.Image.Digest)
		}
		return "", "", errors.New(message)
	}
	return httpsboot.ParseOSImage(reference)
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
	if spec.HTTPSInstall != nil {
		return refuse(ReasonServiceInstallInputs, "a staff installation takes its boot MAC from the Device interface spec.bootInterface names: omit spec.httpsInstall, which only an allocation's installation sets")
	}
	return checkHTTPSInstallShape(admission)
}

// SnapshotInstallationUID binds the physical worker's assignment to the
// provider Installation incarnation whose deterministic name custody checked.
const SnapshotInstallationUID = "installationUID"

const (
	SnapshotInstallOverwritten = "installEvidenceOverwritten"
	InstallOverwrittenAccepted = "accepted"
	// SnapshotInstallPartnerAbsent tells a site that this coordinator's
	// evidence decoder knows partnerAbsent.
	SnapshotInstallPartnerAbsent = "installEvidencePartnerAbsent"
	InstallPartnerAbsentAccepted = "accepted"
)

func validateOverwrittenMembers(members []ops.OverwrittenMemberEvidence) error {
	if len(members) == 0 {
		return nil
	}
	status := httpsboot.InstallerStatus{State: httpsboot.InstallerWritten}
	for _, member := range members {
		status.Overwritten = append(status.Overwritten, httpsboot.OverwrittenMember{Device: member.Device, Type: member.Type, UUID: member.UUID, Volume: member.Volume, PartnerAbsent: member.PartnerAbsent})
	}
	if err := status.Validate(); err != nil {
		return fmt.Errorf("an installation's overwritten members: %s", strings.TrimPrefix(err.Error(), "httpsboot: "))
	}
	return nil
}

// CheckHTTPSInstallDispatch repeats the allocation checks against current discovery
// before the courier releases an admitted physical installation to a site.
func (c *Coordinator) CheckHTTPSInstallDispatch(ctx context.Context, device *inventory.Device, installation *ops.DeviceInstallation) *Refusal {
	if c == nil || installation.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return refuse(ReasonDeviceIdentityMismatch, "the installation's Device incarnation cannot be verified")
	}
	// A deletion changes the Device's generation, so discovery is not current
	// for it either. The deletion is the reason to give.
	if state := NotActive(device); state != "" {
		return refuse(ReasonDeviceNotActive, "the Device is %s", state)
	}
	now := c.now()
	if refusal := identityRefusal(device, now, c.config().DiscoveryMaxAge); refusal != nil {
		return refusal
	}
	return checkAllocationHTTPSInstall(ctx, &Admission{Reader: c.Client, Device: device, Operation: installation, Now: now, UnverifiedHandoff: c.Config.UnverifiedHandoff})
}

func checkAllocationHTTPSInstall(ctx context.Context, admission *Admission) *Refusal {
	installation := admission.Operation.(*ops.DeviceInstallation)
	spec := installation.Spec
	ref := spec.Authority.AllocationRef
	requestUID := installation.Labels[ops.LabelInstallationUID]
	if ref == nil || ref.Name == "" || requestUID == "" || installation.Name != InstallationName(ref.Name, requestUID) {
		return refuse(ReasonNameMismatch, "the HTTPS install must name the allocation and the Installation incarnation it fulfills")
	}
	device := admission.Device
	if state := NotActive(device); state != "" {
		return refuse(ReasonDeviceNotActive, "the Device is %s", state)
	}
	allocation := &metal.MachineAllocation{}
	if admission.Reader == nil {
		return refuse(ReasonHolderMismatch, "the allocation's pinned HTTPS install inputs cannot be read")
	}
	if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: installation.Namespace, Name: ref.Name}, allocation); apierrors.IsNotFound(err) {
		refusal := refuse(ReasonHolderMismatch, "no allocation holds the pinned HTTPS install inputs")
		refusal.Detail = "allocation " + ref.Name + " does not exist"
		return refusal
	} else if err != nil {
		return undecided(ReasonHolderMismatch, "waiting: the allocation's pinned HTTPS install inputs could not be read: %v", err)
	}
	if allocation.Status.Phase != metal.AllocationActive || !allocation.DeletionTimestamp.IsZero() || allocation.Spec.AllocationOnly || allocation.Spec.DeviceRef.Name != device.Name || string(device.UID) == "" || allocation.Labels[ops.LabelDeviceUID] != string(device.UID) || allocation.Spec.HTTPSInstall == nil {
		return refuse(ReasonHolderMismatch, "no active HTTPS install allocation names this Device incarnation")
	}
	if spec.BootInterface == "" || spec.BootInterface != allocation.Spec.BootInterface || !slices.Equal(spec.TargetDisks, allocation.Spec.TargetDisks) {
		return refuse(ReasonTargetDisks, "the boot interface or target disk differs from the allocation")
	}
	mac, err := httpsboot.CanonicalMAC(allocation.Spec.HTTPSInstall.BootMACAddress)
	if err != nil || spec.HTTPSInstall.BootMACAddress != mac {
		return refuse(ReasonDeviceIdentityMismatch, "the boot MAC differs from the allocation pin")
	}
	var matches int
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == spec.BootInterface {
			observed, err := httpsboot.CanonicalMAC(iface.MACAddress)
			if err != nil || observed != mac {
				return refuse(ReasonDeviceIdentityMismatch, "the Device boot MAC differs from the allocation pin")
			}
			matches++
		}
	}
	if matches != 1 {
		return refuse(ReasonDeviceIdentityMismatch, "the Device does not name exactly one pinned boot interface")
	}
	if refusal := storageUnread(device, ReasonTargetDisks); refusal != nil {
		return refusal
	}
	current, err := cleaning.Manifest(allocation.Spec.CleaningPolicy.Spec, cleaning.StorageOf(device))
	if err != nil || !slices.Equal(current, allocation.Spec.Drives) {
		return refuse(ReasonTargetDisks, "complete storage inventory does not match the allocation's cleaned drive manifest")
	}
	if refusal := checkCleanHandoff(ctx, admission, allocation); refusal != nil {
		return refusal
	}
	return checkHTTPSInstallShape(admission)
}

// MaxAssignmentInputs is the largest admitted inputs, in bytes, that a site
// takes in an assignment.
const MaxAssignmentInputs = 16 << 10

// checkInputsSize refuses a spec too large for any site to take. Admitted, it
// would hold the server until its deadline with nothing delivered. The bytes
// measured are the ones SpecDigest digests, which the courier delivers as the
// assignment's inputs. JSON escapes some characters to six bytes.
func checkInputsSize(spec ops.DeviceInstallationSpec) *Refusal {
	inputs, err := json.Marshal(spec)
	if err != nil {
		return refuse(ReasonServiceInstallInputs, "the installation's spec cannot be encoded")
	}
	if len(inputs) > MaxAssignmentInputs {
		return refuse(ReasonServiceInstallInputs, "the installation's spec is %d bytes as JSON, and a site takes at most %d", len(inputs), MaxAssignmentInputs)
	}
	return nil
}

// checkPublicUserData admits public user-data only on an allocation's HTTPS
// installation, as its only bootstrap data.
func checkPublicUserData(installation *ops.DeviceInstallation) *Refusal {
	spec := installation.Spec
	switch {
	case spec.PublicUserData == "":
		return nil
	case spec.Bootstrap != nil || spec.BootstrapSecretRef != nil:
		return refuse(ReasonServiceInstallInputs, "an installation sets public user-data or names other bootstrap data, not both")
	case serviceInstallation(installation):
		return refuse(ReasonBootstrapUnsupported, "a staff installation takes no public user-data: name a cloud-init Secret in spec.bootstrapSecretRef")
	case spec.HTTPSInstall == nil:
		return refuse(ReasonBootstrapUnsupported, "only an HTTPS installation carries public user-data")
	}
	return nil
}

// checkSitesCarryPublicUserData refuses public user-data where a site serving
// the Device does not report that it carries it: that site would install
// without the data. A site that cannot be asked decides nothing.
func checkSitesCarryPublicUserData(ctx context.Context, admission *Admission, installation *ops.DeviceInstallation) *Refusal {
	if installation.Spec.PublicUserData == "" {
		return nil
	}
	carried, err := PublicUserDataCarried(ctx, admission.Sites, admission.Device)
	if err != nil {
		return undecided(ReasonBootstrapUnsupported, "waiting: a site serving the Device could not be asked whether it carries public user-data: %v", err)
	}
	if !carried {
		return refuse(ReasonBootstrapUnsupported, "a site serving the Device does not report that it carries public user-data")
	}
	return nil
}

func checkHTTPSInstallShape(admission *Admission) *Refusal {
	spec := admission.Operation.(*ops.DeviceInstallation).Spec
	switch {
	case spec.Bootstrap != nil:
		return refuse(ReasonServiceInstallInputs, "an HTTPS installation cannot name a sealed payload")
	case spec.Authority.AllocationRef != nil && spec.BootstrapSecretRef != nil:
		return refuse(ReasonBootstrapUnsupported, "allocation HTTPS installation does not support bootstrap data")
	case spec.Delivery != (ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}):
		return refuse(ReasonServiceInstallInputs, "an HTTPS installation is delivered by network boot only")
	case spec.BootNetwork != nil:
		return refuse(ReasonServiceInstallInputs, "an HTTPS installation carries no boot network: the site's DHCP is not synchronized")
	case !slices.Equal(spec.Image.FirmwareModes, []string{httpsboot.BootModeUEFI}):
		return refuse(ReasonServiceInstallInputs, "an HTTPS installation's image lists exactly the UEFI firmware mode")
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

func storageUnread(device *inventory.Device, reason string) *Refusal {
	if read := cleaning.StorageUnread(device); read != nil {
		return undecided(reason, "waiting for discovery to read the server's storage, so its disks can be checked: %s", read.Message)
	}
	return nil
}

// checkTargetSerial requires discovery's System to report exactly one drive
// with the serial, not in a RAID volume. A System whose Storage the BMC did
// not report is unknown, so the operator's serial stands and the installer's
// on-host match is the guard. Storage the BMC reports but discovery could not
// read is undecided, so the installation waits for the next read.
func checkTargetSerial(device *inventory.Device, serial string) *Refusal {
	system := discoveredSystem(device)
	if system == nil {
		return refuse(ReasonTargetDisks, "discovery has not read the system with the recorded UUID, so the target disk cannot be checked")
	}
	if system.Storage == nil {
		return storageUnread(device, ReasonTargetDisks)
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
	case matched[0].BehindRAIDController:
		return refuse(ReasonTargetDisks, "drive %s sits behind a RAID controller, so the host does not address it", serial)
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

// proveInstallation is the proof a physical HTTPS installation succeeded: the
// installed OS reported from its first boot, from the admitted server, off
// the target disk, running the admitted image in UEFI mode. One that names a
// bootstrap Secret also needs the installer to have verified, on disk, the
// digest custody recorded at admission, and one that sets public user-data the
// digest of that data. A generic provider installation's proof
// is unchanged.
func proveInstallation(operation ops.Operation, evidence *ops.InstallationEvidence) error {
	installation := operation.(*ops.DeviceInstallation)
	if !serviceInstallation(installation) && installation.Spec.HTTPSInstall == nil {
		return nil
	}
	if installation.Spec.HTTPSInstall != nil && !slices.ContainsFunc(evidence.Steps, func(step ops.StepEvidence) bool {
		return step.Name == InstallWindowClosedStep && !step.CompletedAt.IsZero()
	}) {
		return errors.New("customer installation has no confirmed install window closure")
	}
	first := evidence.FirstBoot
	if first == nil {
		return errors.New("an HTTPS installation succeeds only with the installed OS's first-boot report")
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
	if text := installation.Spec.PublicUserData; text != "" {
		if _, _, digest := sealed.PublicUserData(installation.Name, text); evidence.InstallerVerifiedBootstrap != digest {
			return errors.New("the installer did not verify the admitted public user-data on disk")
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
// check does; proveInstallation compares it with custody's record. One that sets
// public user-data may carry that data's digest or none, and
// proveInstallation requires it for success.
func validateVerifiedBootstrap(installation *ops.DeviceInstallation, verified string) error {
	if installation.Spec.BootstrapSecretRef != nil {
		if verified != "" && !verifiedDigest.MatchString(verified) {
			return errors.New("the evidence's verified bootstrap digest is not sha256:<hex>")
		}
		return nil
	}
	if text := installation.Spec.PublicUserData; text != "" {
		if _, _, digest := sealed.PublicUserData(installation.Name, text); verified != "" && verified != digest {
			return errors.New("the evidence's verified bootstrap digest is not the admitted public user-data's")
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
