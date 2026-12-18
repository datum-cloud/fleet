package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type DeviceBMCReset struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceBMCResetSpec `json:"spec"`
	Status            OperationStatus    `json:"status,omitempty"`
}

type DeviceBMCResetSpec struct {
	OperationEnvelope  `json:",inline"`
	ExpectedSystemUUID string         `json:"expectedSystemUUID"`
	OnlyIfHung         bool           `json:"onlyIfHung,omitempty"`
	Method             BMCResetMethod `json:"method,omitempty"`
}

type BMCResetMethod string

const (
	BMCResetRedfish BMCResetMethod = "Redfish"
	BMCResetIPMI    BMCResetMethod = "IPMI"
)

type ManagerResetType string

const (
	ManagerGracefulRestart ManagerResetType = "GracefulRestart"
	ManagerForceRestart    ManagerResetType = "ForceRestart"
	ManagerColdReset       ManagerResetType = "ColdReset"
)

type BMCSystemState string

const (
	BMCSystemAnswered   BMCSystemState = "Answered"
	BMCSystemUnanswered BMCSystemState = "Unanswered"
)

type BMCResetProof string

const (
	BMCResetObservedOutage  BMCResetProof = "ObservedOutage"
	BMCResetSystemRecovered BMCResetProof = "SystemRecovered"
)

type BMCResetEvidence struct {
	Method           BMCResetMethod   `json:"method,omitempty"`
	SystemBefore     BMCSystemState   `json:"systemBefore"`
	ResetType        ManagerResetType `json:"resetType"`
	RequestSentAt    *metav1.Time     `json:"requestSentAt"`
	SystemAnsweredAt *metav1.Time     `json:"systemAnsweredAt,omitempty"`
	Proof            BMCResetProof    `json:"proof,omitempty"`
}

type DeviceBMCResetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceBMCReset `json:"items"`
}

func (in *DeviceBMCReset) Envelope() *OperationEnvelope       { return &in.Spec.OperationEnvelope }
func (in *DeviceBMCReset) OperationStatus() *OperationStatus  { return &in.Status }
func (in *DeviceBMCReset) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceBMCResetList) DeepCopyObject() runtime.Object { return deepCopy(in) }

func addBMCReset(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceBMCReset{}, &DeviceBMCResetList{})
	return nil
}
