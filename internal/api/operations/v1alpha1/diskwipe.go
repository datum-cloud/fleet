package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type DeviceDiskWipe struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceDiskWipeSpec `json:"spec"`
	Status            OperationStatus    `json:"status,omitempty"`
}

const MaxWipedDisks = 8

type DeviceDiskWipeSpec struct {
	OperationEnvelope  `json:",inline"`
	ExpectedSystemUUID string   `json:"expectedSystemUUID"`
	InstallTarget      string   `json:"installTarget"`
	Disks              []string `json:"disks"`
}

type DiskWipeEvidence struct {
	Steps          []StepEvidence      `json:"steps,omitempty"`
	Requester      Creator             `json:"requester"`
	StartedAt      *metav1.Time        `json:"startedAt,omitempty"`
	CompletedAt    *metav1.Time        `json:"completedAt,omitempty"`
	SourceAddress  string              `json:"sourceAddress,omitempty"`
	Disks          []WipedDiskEvidence `json:"disks,omitempty"`
	PowerAfter     string              `json:"powerAfter,omitempty"`
	BootRoot       BootRootOutcome     `json:"bootRoot,omitempty"`
	BootRootReason string              `json:"bootRootReason,omitempty"`
	// Window is the fate of a failed wipe's boot window, set only when it
	// proves that no installer ran.
	Window *BootWindowEvidence `json:"window,omitempty"`
}

type BootRootOutcome string

const (
	BootRootRemoved BootRootOutcome = "Removed"
	BootRootAbsent  BootRootOutcome = "Absent"
	BootRootKept    BootRootOutcome = "Kept"
)

type WipedDiskEvidence struct {
	Serial    string   `json:"serial"`
	SizeBytes int64    `json:"sizeBytes"`
	Device    string   `json:"device"`
	Found     []string `json:"found,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	BootEntry string   `json:"bootEntry,omitempty"`
	// FoundDropped and RemovedDropped count the kinds the status signature
	// limit left out of Found and Removed. Nil means nobody recorded it, so
	// the list may be trimmed.
	FoundDropped   *int32 `json:"foundDropped,omitempty"`
	RemovedDropped *int32 `json:"removedDropped,omitempty"`
}

type DeviceDiskWipeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceDiskWipe `json:"items"`
}

func (in *DeviceDiskWipe) Envelope() *OperationEnvelope       { return &in.Spec.OperationEnvelope }
func (in *DeviceDiskWipe) OperationStatus() *OperationStatus  { return &in.Status }
func (in *DeviceDiskWipe) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceDiskWipeList) DeepCopyObject() runtime.Object { return deepCopy(in) }

func addDiskWipe(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceDiskWipe{}, &DeviceDiskWipeList{})
	return nil
}
