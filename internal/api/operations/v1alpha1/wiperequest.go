package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeviceWipeRequest is a staff request to give a free server a verified
// wipe. It is a request, like a DeviceReleaseRecovery: custody never admits
// it as an operation. The release controller decides it from live reads,
// records what it accepted before any effect, and creates ordinary
// DeviceWipes for it, which name it in spec.wipeRequest. The coordinator
// admits those wipes only from holder None, and their success is custody's
// last result, so the capacity and the allocator take it as they take a
// release's wipe.
//
// The spec names no object UID. The device-uid label pins the Device
// incarnation, and ExpectedSystemUUID the server the staff member read.
type DeviceWipeRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceWipeRequestSpec   `json:"spec"`
	Status            DeviceWipeRequestStatus `json:"status,omitempty"`
}

type DeviceWipeRequestSpec struct {
	// The envelope's authority is always a serviceRequest, with its reason.
	OperationEnvelope  `json:",inline"`
	ExpectedSystemUUID string `json:"expectedSystemUUID"`
}

// WipeRequestPhase is where a wipe request is.
type WipeRequestPhase string

const (
	// WipeRequestPending: the release controller has not decided yet.
	WipeRequestPending WipeRequestPhase = "Pending"
	// WipeRequestWiping: the acceptance is recorded, and the request's
	// wipes are made.
	WipeRequestWiping    WipeRequestPhase = "Wiping"
	WipeRequestSucceeded WipeRequestPhase = "Succeeded"
	WipeRequestFailed    WipeRequestPhase = "Failed"
	WipeRequestCancelled WipeRequestPhase = "Cancelled"
)

// Ended reports whether a request in this phase has finished.
func (p WipeRequestPhase) Ended() bool {
	return p == WipeRequestSucceeded || p == WipeRequestFailed || p == WipeRequestCancelled
}

// MaxRequestWipes bounds the wipes one request makes.
const MaxRequestWipes = 3

type DeviceWipeRequestStatus struct {
	Phase   WipeRequestPhase `json:"phase,omitempty"`
	Reason  string           `json:"reason,omitempty"`
	Message string           `json:"message,omitempty"`
	// Acceptance is what the release controller accepted, written before
	// any effect.
	Acceptance *WipeRequestAcceptance `json:"acceptance,omitempty"`
	// Wipes are the request's DeviceWipes, recorded before each is created.
	Wipes      []RequestWipe `json:"wipes,omitempty"`
	FinishedAt *metav1.Time  `json:"finishedAt,omitempty"`
}

// RequestWipe is one wipe of a request, by name and step, with the custody
// fence it may be admitted at and how it ended.
type RequestWipe struct {
	Name string `json:"name"`
	Step int32  `json:"step"`
	// Fence is custody's fence when the release controller made the wipe,
	// after it checked that nothing but the request's own earlier wipes ran
	// since the acceptance. The coordinator admits the wipe only at this
	// fence, so the wipe never runs over an operation admitted after it.
	Fence  int64  `json:"fence"`
	Phase  Phase  `json:"phase,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// LabelWipeRequestUID labels a free server's wipe with the UID of the
// DeviceWipeRequest it is for, so a request made again under the same name
// never takes an earlier request's wipe for its own.
const LabelWipeRequestUID = "fleet.datumapis.com/wipe-request-uid"

// WipeRequestAcceptance is the record of what a request accepted: the spec it
// read, custody's fence as it found it, and the cleaning inputs its wipes are
// planned from, which the server's capacity gives.
type WipeRequestAcceptance struct {
	At          metav1.Time `json:"at"`
	InputDigest string      `json:"inputDigest"`
	Fence       int64       `json:"fence"`
	Pin         RecoveryPin `json:"pin"`
}

type DeviceWipeRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceWipeRequest `json:"items"`
}

func (in *DeviceWipeRequest) DeepCopyObject() runtime.Object     { return deepCopy(in) }
func (in *DeviceWipeRequestList) DeepCopyObject() runtime.Object { return deepCopy(in) }

// DeepCopy returns a copy of the request.
func (in *DeviceWipeRequest) DeepCopy() *DeviceWipeRequest { return deepCopy(in) }

func addWipeRequest(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceWipeRequest{}, &DeviceWipeRequestList{})
	return nil
}
