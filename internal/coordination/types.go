package coordination

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// GroupVersion is the handoff API's group and version.
var GroupVersion = Resource.GroupVersion()

// AddToScheme registers the handoff and payload kinds, as a cell's site
// reads them.
func AddToScheme(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &MachineAllocationHandoff{}, &MachineAllocationHandoffList{}, &MachineAllocationPayload{}, &MachineAllocationPayloadList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// MachineAllocationHandoff is a handoff as its cell sees it: the status is
// the one the cell's site writes. The hub's copy carries Karmada's
// aggregation instead, which the coordinator reads through Hub.
type MachineAllocationHandoff struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   Spec       `json:"spec"`
	Status CellStatus `json:"status,omitempty"`
}

// MachineAllocationHandoffList is a list of handoffs.
type MachineAllocationHandoffList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineAllocationHandoff `json:"items"`
}

// PayloadSpec is a payload object's immutable contents.
type PayloadSpec struct {
	Cell string `json:"cell"`
	// Payload is the site payload's JSON, base64 encoded.
	Payload string `json:"payload"`
}

// MachineAllocationPayload carries one assignment's bootstrap payload.
type MachineAllocationPayload struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec PayloadSpec `json:"spec"`
}

// MachineAllocationPayloadList is a list of payloads.
type MachineAllocationPayloadList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineAllocationPayload `json:"items"`
}

func (in *Observation) deepCopy() *Observation {
	if in == nil {
		return nil
	}
	out := *in
	if in.Result != nil {
		result := *in.Result
		result.Evidence = slices.Clone(in.Result.Evidence)
		if in.Result.FinalPower != nil {
			power := *in.Result.FinalPower
			result.FinalPower = &power
		}
		out.Result = &result
	}
	if in.Progress != nil {
		progress := *in.Progress
		progress.Evidence = slices.Clone(in.Progress.Evidence)
		out.Progress = &progress
	}
	if in.StepReport != nil {
		report := *in.StepReport
		if report.StepDeadline != nil {
			deadline := *report.StepDeadline
			report.StepDeadline = &deadline
		}
		if report.LastReportAt != nil {
			last := *report.LastReportAt
			report.LastReportAt = &last
		}
		report.Steps, report.Drives = slices.Clone(report.Steps), slices.Clone(report.Drives)
		out.StepReport = &report
	}
	if in.FinalSteps != nil {
		final := *in.FinalSteps
		final.Steps = slices.Clone(final.Steps)
		out.FinalSteps = &final
	}
	if in.Began != nil {
		began := *in.Began
		out.Began = &began
	}
	if in.Delivery != nil {
		delivery := *in.Delivery
		out.Delivery = &delivery
	}
	out.Holds = slices.Clone(in.Holds)
	if in.Relay != nil {
		relay := *in.Relay
		out.Relay = &relay
	}
	if in.ReleaseWipe != nil {
		capability := in.ReleaseWipe.Clone()
		out.ReleaseWipe = &capability
	}
	return &out
}

func (in *MachineAllocationHandoff) DeepCopyInto(out *MachineAllocationHandoff) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Status.Observation = in.Status.Observation.deepCopy()
}

func (in *MachineAllocationHandoff) DeepCopy() *MachineAllocationHandoff {
	if in == nil {
		return nil
	}
	out := new(MachineAllocationHandoff)
	in.DeepCopyInto(out)
	return out
}

func (in *MachineAllocationHandoff) DeepCopyObject() runtime.Object { return in.DeepCopy() }

func (in *MachineAllocationHandoffList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(MachineAllocationHandoffList)
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]MachineAllocationHandoff, len(in.Items))
	for index := range in.Items {
		in.Items[index].DeepCopyInto(&out.Items[index])
	}
	return out
}

func (in *MachineAllocationPayload) DeepCopyInto(out *MachineAllocationPayload) {
	*out = *in
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
}

func (in *MachineAllocationPayload) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(MachineAllocationPayload)
	in.DeepCopyInto(out)
	return out
}

func (in *MachineAllocationPayloadList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(MachineAllocationPayloadList)
	*out = *in
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]MachineAllocationPayload, len(in.Items))
	for index := range in.Items {
		in.Items[index].DeepCopyInto(&out.Items[index])
	}
	return out
}
