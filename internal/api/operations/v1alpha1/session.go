package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DeviceManagementSession gives a customer short-lived Redfish access to the
// server behind one allocated Machine, as proposed in the secure BMC access
// enhancement. The Fleet provider for Metal creates it with an
// allocationRef. It holds custody for its whole lifetime, and it is the one
// kind the coordinator can stop while it runs.
type DeviceManagementSession struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceManagementSessionSpec `json:"spec"`
	Status            OperationStatus             `json:"status,omitempty"`
}

// ManagementProfile is what a session lets the customer do.
type ManagementProfile string

const (
	// ProfileObserve reads the server's identity, power state and boot
	// settings.
	ProfileObserve ManagementProfile = "Observe"
	// ProfilePower adds power on, force off, restart and power cycle.
	ProfilePower ManagementProfile = "Power"
	// ProfileBoot adds a one-time boot from the network or the local disk.
	ProfileBoot ManagementProfile = "Boot"
)

// ManagementProfiles is every profile, from the narrowest.
var ManagementProfiles = []ManagementProfile{ProfileObserve, ProfilePower, ProfileBoot}

// MaxSessionTTL bounds a session's lifetime, and so its deadline.
const MaxSessionTTL = time.Hour

type DeviceManagementSessionSpec struct {
	OperationEnvelope `json:",inline"`
	// Sequence numbers the sessions of one allocation, from 1. The name is
	// derived from it and the allocation, so it carries no text the
	// customer chose.
	Sequence int64             `json:"sequence"`
	Profile  ManagementProfile `json:"profile"`
	// ClientPublicKey is the connector's Ed25519 public key, as
	// "ed25519:" and the standard base64 of its 32 bytes. Only the holder
	// of the matching private key can connect.
	ClientPublicKey string `json:"clientPublicKey"`
	// TTL is the session's lifetime, at most MaxSessionTTL. Admission sets
	// the deadline to the admission time plus TTL.
	TTL metav1.Duration `json:"ttl"`
	// StopRequested asks the coordinator to stop the session. It may change
	// only from false to true; every other field is immutable. It is not
	// an input: the input digest and the inputs the site receives leave it
	// out. A session that is still pending when it is set is cancelled.
	StopRequested bool `json:"stopRequested,omitempty"`
}

// Stoppable is an operation whose requester can ask custody to stop it.
type Stoppable interface {
	Operation
	// StopRequested reports whether the requester asked to stop it.
	StopRequested() bool
	// InputSpec is the spec without the stop request: what the input
	// digest covers and what the site receives.
	InputSpec() any
}

func (in *DeviceManagementSession) StopRequested() bool { return in.Spec.StopRequested }

func (in *DeviceManagementSession) InputSpec() any {
	spec := in.Spec
	spec.StopRequested = false
	return spec
}

// SessionCommand is a power or boot command a session sent to the server.
type SessionCommand string

const (
	SessionPowerOn          SessionCommand = "On"
	SessionPowerForceOff    SessionCommand = "ForceOff"
	SessionPowerRestart     SessionCommand = "ForceRestart"
	SessionPowerCycle       SessionCommand = "PowerCycle"
	SessionBootOnceNetwork  SessionCommand = "BootOncePxe"
	SessionBootOnceHardDisk SessionCommand = "BootOnceHdd"
)

// Allows reports whether the profile lets a session send the command.
func (p ManagementProfile) Allows(command SessionCommand) bool {
	switch command {
	case SessionPowerOn, SessionPowerForceOff, SessionPowerRestart, SessionPowerCycle:
		return p == ProfilePower || p == ProfileBoot
	case SessionBootOnceNetwork, SessionBootOnceHardDisk:
		return p == ProfileBoot
	}
	return false
}

// MaxSessionCommands bounds the commands one session's evidence lists.
const MaxSessionCommands = 64

// SessionEvidence is the result evidence of a DeviceManagementSession. It
// lists every power or boot command the session sent, in the order sent,
// and never carries a credential, an address or a Redfish body.
//
// While the session runs, the site publishes it with phase Dispatched and
// only Connection set, once the relay holds the session's route. The
// operation's status evidence then carries it until the final result.
type SessionEvidence struct {
	Commands []SessionCommandEvidence `json:"commands,omitempty"`
	// Connection is where the session is served: the relay route and the
	// gateway certificate pin. The relay's address is the site's relay
	// endpoint, which the site reports per Device. Only progress carries
	// it; the final result does not.
	Connection *SessionConnection `json:"connection,omitempty"`
}

// SessionConnection is what a connector needs, beside the site's relay
// endpoint and its own private key, to reach the session's gateway.
type SessionConnection struct {
	// Route is the relay route the gateway holds for the session.
	Route string `json:"route"`
	// GatewayPin is the lowercase hex SHA-256 of the gateway certificate's
	// DER. The connector accepts only that certificate, and signs each
	// request for it.
	GatewayPin string `json:"gatewayPin"`
}

// SessionCommandEvidence is one command the session sent.
type SessionCommandEvidence struct {
	Command SessionCommand `json:"command"`
	SentAt  metav1.Time    `json:"sentAt"`
	// Proven is true when a read of the server showed the command's effect.
	Proven bool `json:"proven"`
}

type DeviceManagementSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceManagementSession `json:"items"`
}

func (in *DeviceManagementSession) Envelope() *OperationEnvelope      { return &in.Spec.OperationEnvelope }
func (in *DeviceManagementSession) OperationStatus() *OperationStatus { return &in.Status }
func (in *DeviceManagementSession) DeepCopyObject() runtime.Object    { return deepCopy(in) }
func (in *DeviceManagementSessionList) DeepCopyObject() runtime.Object {
	return deepCopy(in)
}

func addSession(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &DeviceManagementSession{}, &DeviceManagementSessionList{})
	return nil
}
