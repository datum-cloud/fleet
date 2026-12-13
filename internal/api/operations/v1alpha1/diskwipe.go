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
	Approval           string   `json:"approval"`
	ExpectedSystemUUID string   `json:"expectedSystemUUID"`
	InstallTarget      string   `json:"installTarget"`
	Disks              []string `json:"disks"`
}

type DeviceDiskWipeApproval struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceDiskWipeApprovalSpec `json:"spec"`
}

type DeviceDiskWipeApprovalSpec struct {
	Creator            Creator         `json:"creator"`
	Requester          Creator         `json:"requester"`
	DeviceRef          DeviceReference `json:"deviceRef"`
	ExpectedSystemUUID string          `json:"expectedSystemUUID"`
	InstallTarget      string          `json:"installTarget"`
	Disks              []string        `json:"disks"`
}

type DiskWipeEvidence struct {
	Steps         []StepEvidence      `json:"steps,omitempty"`
	Requester     Creator             `json:"requester"`
	Approver      Creator             `json:"approver"`
	Approval      string              `json:"approval"`
	ApprovedAt    metav1.Time         `json:"approvedAt"`
	StartedAt     *metav1.Time        `json:"startedAt,omitempty"`
	CompletedAt   *metav1.Time        `json:"completedAt,omitempty"`
	SourceAddress string              `json:"sourceAddress,omitempty"`
	Disks         []WipedDiskEvidence `json:"disks,omitempty"`
	PowerAfter    string              `json:"powerAfter,omitempty"`
}

type WipedDiskEvidence struct {
	Serial    string   `json:"serial"`
	SizeBytes int64    `json:"sizeBytes"`
	Device    string   `json:"device"`
	Found     []string `json:"found,omitempty"`
	Removed   []string `json:"removed,omitempty"`
}

type DeviceDiskWipeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceDiskWipe `json:"items"`
}

type DeviceDiskWipeApprovalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceDiskWipeApproval `json:"items"`
}

func (in *DeviceDiskWipe) Envelope() *OperationEnvelope               { return &in.Spec.OperationEnvelope }
func (in *DeviceDiskWipe) OperationStatus() *OperationStatus          { return &in.Status }
func (in *DeviceDiskWipe) DeepCopyObject() runtime.Object             { return deepCopy(in) }
func (in *DeviceDiskWipeList) DeepCopyObject() runtime.Object         { return deepCopy(in) }
func (in *DeviceDiskWipeApproval) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceDiskWipeApprovalList) DeepCopyObject() runtime.Object { return deepCopy(in) }

func addDiskWipe(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceDiskWipe{}, &DeviceDiskWipeList{}, &DeviceDiskWipeApproval{}, &DeviceDiskWipeApprovalList{})
	return nil
}
