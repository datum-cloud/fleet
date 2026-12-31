package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeviceCommissioningPlan says what commissioning must prove for the Devices
// its selector matches. Its spec is immutable; a new plan replaces it. No independent approval is required.
type DeviceCommissioningPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceCommissioningPlanSpec `json:"spec"`
}

type DeviceCommissioningPlanSpec struct {
	// Creator is the authenticated caller that wrote the plan.
	Creator Creator `json:"creator"`
	// DeviceSelector selects Devices by label. An empty selector matches
	// nothing.
	DeviceSelector metav1.LabelSelector `json:"deviceSelector"`
	// Supersedes names plans that stop being current once this plan is
	// qualified.
	Supersedes []string `json:"supersedes,omitempty"`
	// Content is what the site runs. A DeviceCommissioning carries an exact
	// copy of it.
	Content CommissioningPlanContent `json:"content"`
}

// CommissioningPlanContent is the part of a plan the site runs.
type CommissioningPlanContent struct {
	Inspection CommissioningInspection `json:"inspection"`
	Firmware   []FirmwareBaseline      `json:"firmware,omitempty"`
	BurnIn     CommissioningBurnIn     `json:"burnIn"`
}

// CommissioningInspection is the hardware the server must report. CPU and
// memory must match exactly; disks and interfaces are minimums. Every
// reported component must be healthy.
type CommissioningInspection struct {
	CPU        InspectionCPU   `json:"cpu"`
	Memory     InspectionValue `json:"memory"`
	Disks      InspectionDisks `json:"disks"`
	Interfaces InspectionCount `json:"interfaces"`
}

type InspectionCPU struct {
	Architecture string `json:"architecture"`
	Cores        int64  `json:"cores"`
}

type InspectionValue struct {
	// Capacity is a Kubernetes quantity, such as 256Gi.
	Capacity string `json:"capacity"`
}

type InspectionDisks struct {
	Count       int64  `json:"count"`
	MinCapacity string `json:"minCapacity"`
}

type InspectionCount struct {
	Count int64 `json:"count"`
}

// FirmwareBaseline is the exact version one firmware component must report.
type FirmwareBaseline struct {
	Component string `json:"component"`
	Version   string `json:"version"`
}

// CommissioningBurnIn is the burn-in image, pinned by digest, and how long it
// runs.
type CommissioningBurnIn struct {
	Method   string          `json:"method,omitempty"`
	Image    ImageInput      `json:"image"`
	Duration metav1.Duration `json:"duration"`
}

const (
	// RunningHostSSH is a removed burn-in method. No new plan or
	// commissioning may name it and no site runs it. The name stays so a
	// plan stored under it, and the evidence of a commissioning that
	// passed under it, keep their meaning.
	RunningHostSSH = "RunningHostSSH"
	// HTTPSBootDiagnostic boots the server once from the site's HTTPS boot
	// endpoint into a loader that installs nothing, then restores its boot
	// settings. It proves delivery, not fitness: its evidence never records
	// a Passed commissioning, and it never becomes a Device's latest
	// commissioning.
	HTTPSBootDiagnostic = "HTTPSBootDiagnostic"
	// HTTPSBootBurnIn boots the server once from the site's HTTPS boot
	// endpoint into the plan's burn-in image, which loads every CPU, writes
	// and verifies memory, reports one verdict and powers the server off.
	// Nothing is stored on the Device and the server ends powered off.
	HTTPSBootBurnIn = "HTTPSBootBurnIn"
)

// HTTPS boot burn-in runs for MinHTTPSBurnIn to MaxHTTPSBurnIn, so the boot,
// the run and the image's report retries fit the boot endpoint's one report
// window.
const (
	MinHTTPSBurnIn = time.Minute
	MaxHTTPSBurnIn = 30 * time.Minute
)

// HTTPSBurnInDuration reports whether d is a duration an HTTPSBootBurnIn
// plan may name: whole seconds from MinHTTPSBurnIn to MaxHTTPSBurnIn.
func HTTPSBurnInDuration(d time.Duration) bool {
	return d >= MinHTTPSBurnIn && d <= MaxHTTPSBurnIn && d%time.Second == 0
}

// RunningHostSSHRemoved is what a request naming the removed method is told.
const RunningHostSSHRemoved = "the RunningHostSSH burn-in method was removed and no replacement burn-in method is available yet"

// RunningHostBound reports whether a burn-in method runs on the owner-bound
// physical member: one approved Device, its pinned BMC, its journal and its
// per-handoff launch.
func RunningHostBound(method string) bool {
	return method == RunningHostSSH || method == HTTPSBootDiagnostic
}

// PinnedByPlanUID reports whether a commissioning under the method pins its
// plan by the plan's UID, with no approval. Every named method does.
func PinnedByPlanUID(method string) bool {
	return RunningHostBound(method) || method == HTTPSBootBurnIn
}

// DeviceCommissioningPlanApproval is an immutable record, not a plan
// qualification. Deleting a bound record revokes that record's owner binding.
type DeviceCommissioningPlanApproval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceCommissioningPlanApprovalSpec `json:"spec"`
}

type DeviceCommissioningPlanApprovalSpec struct {
	// Creator is the authenticated approver. It must differ from the plan's
	// creator.
	Creator Creator       `json:"creator"`
	PlanRef PlanReference `json:"planRef"`
}

// PlanReference names a plan and pins its content with its generation and
// the digest of its spec.
type PlanReference struct {
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	Digest     string `json:"digest"`
}

// ApprovedPlanReference identifies exact plan content and pins its incarnation.
// SSH uses the API-assigned UID; legacy commissioning uses the UID-derived name.
type ApprovedPlanReference struct {
	PlanReference `json:",inline"`
	PlanUID       string `json:"planUID,omitempty"`
	Approval      string `json:"approval,omitempty"`
}

// DeviceCommissioning runs a qualified plan on a Device that no customer
// holds. Staff create it with a serviceRequest.
type DeviceCommissioning struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceCommissioningSpec `json:"spec"`
	Status            OperationStatus         `json:"status,omitempty"`
}

type DeviceCommissioningSpec struct {
	OperationEnvelope `json:",inline"`
	Plan              CommissioningPlanInput `json:"plan"`
}

// CommissioningPlanInput names the plan and carries an exact copy of its
// content, so the site runs exactly what admission checked.
type CommissioningPlanInput struct {
	ApprovedPlanReference `json:",inline"`
	Content               CommissioningPlanContent `json:"content"`
}

// CommissioningEvidence is the result evidence of a DeviceCommissioning. It
// never carries a credential or BMC response content.
type CommissioningEvidence struct {
	Plan ApprovedPlanReference `json:"plan"`
	// Result is the proven verdict. A commissioning whose verdict is proven
	// ends Succeeded whether the server passed or failed.
	Result CommissioningResult `json:"result"`
	// FailedPhase is the phase that failed, for a Failed result.
	FailedPhase CommissioningPhase `json:"failedPhase,omitempty"`
	// SerialNumber and SystemUUID are what the BMC reported.
	SerialNumber       string             `json:"serialNumber,omitempty"`
	SystemUUID         string             `json:"systemUUID,omitempty"`
	BMCPublicKeySHA256 string             `json:"bmcPublicKeySHA256,omitempty"`
	Hardware           *InspectedHardware `json:"hardware,omitempty"`
	Firmware           []FirmwareBaseline `json:"firmware,omitempty"`
	BurnIn             *BurnInEvidence    `json:"burnIn,omitempty"`
	Steps              []StepEvidence     `json:"steps,omitempty"`
	// Mismatches lists what failed, for a Failed result.
	Mismatches []string `json:"mismatches,omitempty"`
}

// InspectedHardware is what inspection read, in the shape of MachineCapacity
// hardware.
type InspectedHardware struct {
	BootMode   string               `json:"bootMode,omitempty"`
	CPU        InspectedCPU         `json:"cpu"`
	Memory     string               `json:"memory"`
	Disks      []InspectedDisk      `json:"disks,omitempty"`
	Interfaces []InspectedInterface `json:"interfaces,omitempty"`
}

type InspectedCPU struct {
	Architecture string `json:"architecture,omitempty"`
	Model        string `json:"model,omitempty"`
	Sockets      int64  `json:"sockets,omitempty"`
	Cores        int64  `json:"cores,omitempty"`
}

// InspectedDisk is one drive the inspection read. Media is SSD or HDD and
// Interface is NVMe, SATA or SAS, the values a MachineProfile names. Either
// is empty when the BMC reported no value or one outside that set, and in
// evidence from a site or a manager that predates them.
type InspectedDisk struct {
	Name      string `json:"name"`
	Capacity  string `json:"capacity"`
	Media     string `json:"media,omitempty"`
	Interface string `json:"interface,omitempty"`
}

// InspectedInterface is one network port the inspection read. Type is
// Ethernet for a Redfish EthernetInterface, and empty in evidence from a
// site or a manager that predates it.
type InspectedInterface struct {
	Name       string `json:"name"`
	MACAddress string `json:"macAddress,omitempty"`
	Speed      string `json:"speed,omitempty"`
	Type       string `json:"type,omitempty"`
}

// CommissioningResult is a commissioning's proven verdict.
type CommissioningResult string

const (
	CommissioningPassed CommissioningResult = "Passed"
	CommissioningFailed CommissioningResult = "Failed"
)

// CommissioningPhase is one phase of a commissioning.
type CommissioningPhase string

const (
	PhaseInspect  CommissioningPhase = "Inspect"
	PhaseFirmware CommissioningPhase = "Firmware"
	PhaseBurnIn   CommissioningPhase = "BurnIn"
)

// BurnInResult is what the burn-in image reported.
type BurnInResult string

const (
	BurnInPassed BurnInResult = "Passed"
	BurnInFailed BurnInResult = "Failed"
)

type BurnInEvidence struct {
	Method         string             `json:"method,omitempty"`
	WorkloadDigest string             `json:"workloadDigest,omitempty"`
	RedfishOff     bool               `json:"redfishOff,omitempty"`
	Result         BurnInResult       `json:"result"`
	StartedAt      metav1.Time        `json:"startedAt"`
	CompletedAt    metav1.Time        `json:"completedAt"`
	HTTPSBoot      *HTTPSBootEvidence `json:"httpsBoot,omitempty"`
	// Report is what the burn-in image told the boot endpoint, for an
	// HTTPSBootBurnIn.
	Report *BurnInReportEvidence `json:"report,omitempty"`
}

// BurnInReportEvidence is the verdict of one HTTPSBootBurnIn as the boot
// endpoint received it. A passed or failed run records all of it. An image
// that refused to start the run records only the code and the source.
type BurnInReportEvidence struct {
	// SystemUUID is the UUID the image read from the server's firmware.
	SystemUUID string `json:"systemUUID,omitempty"`
	// SourceAddress is the address the verdict came from.
	SourceAddress string `json:"sourceAddress"`
	// CPUs is how many CPUs ran the workload, TestedBytes the memory they
	// wrote and verified between them, and Passes the fewest complete
	// passes any one of them made.
	CPUs        int64 `json:"cpus,omitempty"`
	TestedBytes int64 `json:"testedBytes,omitempty"`
	Passes      int64 `json:"passes,omitempty"`
	// Code says what failed, for a Failed burn-in.
	Code string `json:"code,omitempty"`
}

// HTTPSBootEvidence is what one HTTPSBootDiagnostic boot delivered and how
// the boot settings were restored. It carries no URL query, header or
// credential.
type HTTPSBootEvidence struct {
	// BootURI is the constant, credential-free URI the BMC was armed with.
	BootURI string `json:"bootURI"`
	// SourceAddress is the address the deliveries came from.
	SourceAddress string `json:"sourceAddress"`
	// LoaderDeliveredAt is when the loader was delivered complete, and
	// LoaderBytes how many bytes were written.
	LoaderDeliveredAt *metav1.Time `json:"loaderDeliveredAt,omitempty"`
	LoaderBytes       int64        `json:"loaderBytes,omitempty"`
	// MarkerAt and MarkerMAC record the loader's marker request: proof the
	// loader ran and fetched over verified TLS, not that the host recovered.
	MarkerAt  *metav1.Time `json:"markerAt,omitempty"`
	MarkerMAC string       `json:"markerMAC,omitempty"`
	// OriginalURI and RestoredURI are Null, Empty or Absent: the BMC's
	// HttpBootUri before arming and after the restore.
	OriginalURI string `json:"originalURI"`
	RestoredURI string `json:"restoredURI"`
	// Restored reports that override, mode, BootOrder and BootNext read back
	// as recorded before arming.
	Restored bool `json:"restored"`
	// OverrideConsumed reports that firmware cleared the one-time override
	// before the restore, so the armed boot was taken.
	OverrideConsumed bool `json:"overrideConsumed"`
	// SettledReads is how many reads after the restore showed the restored
	// settings across the settle window, and PowerAfter the power state at
	// its end. Neither shows that the operating system came back.
	SettledReads int    `json:"settledReads,omitempty"`
	PowerAfter   string `json:"powerAfter,omitempty"`
	// SecureBoot and SecureBootAfter are Disabled or Unreported, read
	// before the record and after the restore.
	SecureBoot      string `json:"secureBoot,omitempty"`
	SecureBootAfter string `json:"secureBootAfter,omitempty"`
}

type DeviceCommissioningPlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceCommissioningPlan `json:"items"`
}

type DeviceCommissioningPlanApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceCommissioningPlanApproval `json:"items"`
}

type DeviceCommissioningList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceCommissioning `json:"items"`
}

func (in *DeviceCommissioning) Envelope() *OperationEnvelope      { return &in.Spec.OperationEnvelope }
func (in *DeviceCommissioning) OperationStatus() *OperationStatus { return &in.Status }

func (in *DeviceCommissioningPlan) DeepCopyObject() runtime.Object { return deepCopy(in) }
func (in *DeviceCommissioningPlanList) DeepCopyObject() runtime.Object {
	return deepCopy(in)
}
func (in *DeviceCommissioningPlanApproval) DeepCopyObject() runtime.Object { return deepCopy(in) }
func (in *DeviceCommissioningPlanApprovalList) DeepCopyObject() runtime.Object {
	return deepCopy(in)
}
func (in *DeviceCommissioning) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceCommissioningList) DeepCopyObject() runtime.Object { return deepCopy(in) }

func addCommissioning(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceCommissioningPlan{}, &DeviceCommissioningPlanList{}, &DeviceCommissioningPlanApproval{}, &DeviceCommissioningPlanApprovalList{}, &DeviceCommissioning{}, &DeviceCommissioningList{})
	return nil
}
