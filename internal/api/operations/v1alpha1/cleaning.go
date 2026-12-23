package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// CleaningPolicy says how Fleet cleans each drive of a server before another
// customer can use it, what each step must prove, and what assurance the
// policy claims, as proposed in datum-cloud/fleet#183. Provider operators
// own it. Its spec is immutable: a changed policy is a new policy, and every
// allocation keeps the copy it pinned.
type CleaningPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              CleaningPolicySpec `json:"spec"`
}

// Assurance is how thoroughly a method removes data, in the NIST SP 800-88
// and IEEE 2883 sense. Fleet makes no certification claim.
type Assurance string

const (
	AssuranceClear Assurance = "Clear"
	AssurancePurge Assurance = "Purge"
)

// Reaches reports whether a meets the required assurance.
func (a Assurance) Reaches(required Assurance) bool {
	return a == AssurancePurge || (a == AssuranceClear && required == AssuranceClear)
}

type DriveProtocol string

const (
	ProtocolNVMe DriveProtocol = "NVMe"
	ProtocolSATA DriveProtocol = "SATA"
	ProtocolSAS  DriveProtocol = "SAS"
)

type MediaType string

const (
	MediaSSD MediaType = "SSD"
	MediaHDD MediaType = "HDD"
)

// CleaningMethod is one way to erase a drive. Its assurance is fixed.
type CleaningMethod string

const (
	MethodCryptographicErase CleaningMethod = "CryptographicErase"
	MethodBlockErase         CleaningMethod = "BlockErase"
	MethodSanitizeOverwrite  CleaningMethod = "SanitizeOverwrite"
	MethodFormat             CleaningMethod = "Format"
	MethodSecureErase        CleaningMethod = "SecureErase"
	MethodOverwrite          CleaningMethod = "Overwrite"
	// MethodBMCSecureErase asks the BMC to erase a drive that sits behind a
	// RAID controller and that the host cannot address: a Redfish
	// Drive.SecureErase sent to the drive, and the BMC's task for it
	// followed until it ends. What the controller does to the media is the
	// controller's; a policy runs it only on the models it qualifies.
	MethodBMCSecureErase CleaningMethod = "BMCSecureErase"
)

type VerifyMode string

const (
	// VerifyFull reads every block back and compares it with the pattern.
	VerifyFull VerifyMode = "Full"
	// VerifyCanary writes random markers to sampled ranges before the erase
	// and requires that none remain after it: every byte of each sampled
	// range must read back as the value the drive says an erased block
	// holds. Sites run it only for BlockErase.
	VerifyCanary VerifyMode = "Canary"
	// VerifyBMCTask reads nothing back: the host cannot see the drive. The
	// proof is the BMC's erase task, which must end Completed with no
	// Critical status. Only BMCSecureErase uses it.
	VerifyBMCTask VerifyMode = "BMCTask"
)

// DriveAttachment is how the host reaches a drive.
type DriveAttachment string

const (
	// AttachmentHost is a drive the host addresses directly, such as an NVMe
	// namespace on a backplane. A rule that names no attachment matches it.
	AttachmentHost DriveAttachment = "Host"
	// AttachmentRAIDController is a drive a RAID controller lists and that
	// backs no volume. The controller shows the host only the volumes it
	// builds, so the host cannot read or erase the drive; only the BMC can.
	AttachmentRAIDController DriveAttachment = "RAIDController"
)

// OrHost returns the attachment, or Host when it is empty.
func (a DriveAttachment) OrHost() DriveAttachment {
	if a == "" {
		return AttachmentHost
	}
	return a
}

type CleaningPolicySpec struct {
	// Assurance is what every drive must reach.
	Assurance Assurance `json:"assurance"`
	// Rules are matched in order. The first rule that matches a drive applies.
	Rules []CleaningRule `json:"rules"`
	// Qualified lists the drive models and firmware that passed hardware
	// qualification, and the methods each passed. A Purge method runs on a
	// drive only when its model, firmware and that method are listed.
	Qualified []QualifiedModel `json:"qualified,omitempty"`
}

type CleaningRule struct {
	Name  string     `json:"name"`
	Match DriveMatch `json:"match"`
	// Methods are tried in order. Fleet plans only the methods qualified for
	// the drive.
	Methods []CleaningMethod `json:"methods"`
	Verify  VerifySpec       `json:"verify"`
	// TimePerTiB bounds how long each method may take per TiB of capacity.
	// The wipe's deadline is derived from it.
	TimePerTiB metav1.Duration `json:"timePerTiB"`
}

// DriveMatch selects drives by protocol, media type and attachment. A match
// that names no attachment selects only drives the host addresses, so a
// policy covers a drive behind a RAID controller only with a rule that names
// that attachment.
type DriveMatch struct {
	Protocol   DriveProtocol   `json:"protocol"`
	MediaType  MediaType       `json:"mediaType"`
	Attachment DriveAttachment `json:"attachment,omitempty"`
}

// QualifiedModel is one drive model's hardware qualification.
type QualifiedModel struct {
	Model    string           `json:"model"`
	Firmware []string         `json:"firmware"`
	Methods  []CleaningMethod `json:"methods"`
	// AlwaysEncrypts says the model encrypts all user data and cannot turn
	// encryption off. CryptographicErase needs it.
	AlwaysEncrypts bool `json:"alwaysEncrypts,omitempty"`
}

type VerifySpec struct {
	Mode VerifyMode `json:"mode"`
	// Samples is the number of canary ranges. Canary only.
	Samples int32 `json:"samples,omitempty"`
}

// CleaningPolicyReference pins a CleaningPolicy's content: its name, the
// generation the allocator read, and the digest of that spec. A policy
// recreated under the same name changes no pin, because every pin keeps its
// own copy and digest.
type CleaningPolicyReference struct {
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	Digest     string `json:"digest"`
}

// PinnedCleaningPolicy is the copy of a CleaningPolicy an allocation keeps,
// so its release does not depend on the policy still existing.
type PinnedCleaningPolicy struct {
	CleaningPolicyReference `json:",inline"`
	Spec                    CleaningPolicySpec `json:"spec"`
}

type CleaningPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CleaningPolicy `json:"items"`
}

func (in *CleaningPolicy) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *CleaningPolicyList) DeepCopyObject() runtime.Object { return deepCopy(in) }

// ManifestDrive is one drive an allocation pinned: its name for the
// allocation, its identity, and the rule that covers it.
type ManifestDrive struct {
	Name          string        `json:"name"`
	SerialNumber  string        `json:"serialNumber"`
	Model         string        `json:"model"`
	Firmware      string        `json:"firmware"`
	Protocol      DriveProtocol `json:"protocol"`
	MediaType     MediaType     `json:"mediaType"`
	CapacityBytes int64         `json:"capacityBytes"`
	Rule          string        `json:"rule"`
}

// DriveState marks a planned drive the plan cannot clean.
type DriveState string

const (
	// DriveMissing is a pinned drive that discovery no longer reports.
	DriveMissing DriveState = "Missing"
	// DriveUncovered is a drive no qualified method of the pinned policy
	// can clean.
	DriveUncovered DriveState = "Uncovered"
)

// PlannedDrive is one step of a wipe: a drive as discovery reports it now,
// and the methods and check the pinned policy plans for it. State is set
// only for a drive the plan cannot clean. Attachment is RAIDController for a
// drive discovery reports behind a RAID controller, which the site erases
// through the BMC and never names to the installer; it is empty for a drive
// the host addresses.
type PlannedDrive struct {
	ManifestDrive `json:",inline"`
	Methods       []CleaningMethod `json:"methods,omitempty"`
	Verify        *VerifySpec      `json:"verify,omitempty"`
	TimePerTiB    *metav1.Duration `json:"timePerTiB,omitempty"`
	State         DriveState       `json:"state,omitempty"`
	Attachment    DriveAttachment  `json:"attachment,omitempty"`
}

// BMCMethod returns the first of the drive's planned methods, in the rule's
// order, that is one of runs, for a drive behind a RAID controller whose plan
// is checked by the BMC's task. It returns false for any other drive.
func (d PlannedDrive) BMCMethod(runs ...CleaningMethod) (CleaningMethod, bool) {
	if d.Attachment != AttachmentRAIDController {
		return "", false
	}
	return d.methodVerifiedBy(VerifyBMCTask, runs)
}

// OverwriteDrives returns the names of the planned drives when every one can
// be cleaned by Overwrite with Full verification, the only method today's
// sites run. It returns false when a drive is Missing or Uncovered or its
// plan does not allow that method.
func (in *DeviceWipeSpec) OverwriteDrives() ([]string, bool) {
	var names []string
	for _, d := range in.Drives {
		if d.State != "" || d.Verify == nil || d.Verify.Mode != VerifyFull || !containsMethod(d.Methods, MethodOverwrite) {
			return nil, false
		}
		names = append(names, d.Name)
	}
	return names, len(names) > 0
}

// FullMethod returns the first of the drive's planned methods, in the rule's
// order, that is one of runs and is checked with Full verification. It
// returns false for a drive that is Missing or Uncovered, or whose plan holds
// none of them.
func (d PlannedDrive) FullMethod(runs ...CleaningMethod) (CleaningMethod, bool) {
	return d.methodVerifiedBy(VerifyFull, runs)
}

// CanaryMethod returns the first of the drive's planned methods, in the
// rule's order, that is one of runs and is checked with Canary verification.
// It returns false for a drive that is Missing or Uncovered, whose plan is
// not checked by Canary verification, or whose plan holds none of them.
func (d PlannedDrive) CanaryMethod(runs ...CleaningMethod) (CleaningMethod, bool) {
	return d.methodVerifiedBy(VerifyCanary, runs)
}

func (d PlannedDrive) methodVerifiedBy(mode VerifyMode, runs []CleaningMethod) (CleaningMethod, bool) {
	if d.State != "" || d.Verify == nil || d.Verify.Mode != mode {
		return "", false
	}
	for _, m := range d.Methods {
		if containsMethod(runs, m) {
			return m, true
		}
	}
	return "", false
}

func containsMethod(methods []CleaningMethod, m CleaningMethod) bool {
	for _, have := range methods {
		if have == m {
			return true
		}
	}
	return false
}
