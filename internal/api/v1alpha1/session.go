package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// MachineManagementSession is a customer's short-lived Redfish session to
// the server behind one allocated Machine, as the secure BMC access
// enhancement proposes. It lives in the consumer project, in the Machine's
// namespace. Its spec is immutable: a different Machine, profile, key or
// lifetime needs a new session. Its status never names the provider
// project, the Device or the BMC.
type MachineManagementSession struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MachineManagementSessionSpec   `json:"spec"`
	Status            MachineManagementSessionStatus `json:"status,omitempty"`
}

type MachineManagementSessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MachineManagementSession `json:"items"`
}

// DefaultSessionTTL is a session's lifetime when its spec names none.
const DefaultSessionTTL = 15 * time.Minute

type MachineManagementSessionSpec struct {
	// MachineRef names the Machine in the session's namespace.
	MachineRef MachineReference `json:"machineRef"`
	// Profile is what the session lets the customer do: Observe, Power or
	// Boot. The offering the Machine was allocated through must list it.
	Profile ops.ManagementProfile `json:"profile"`
	// ClientPublicKey is the connector's Ed25519 public key, as "ed25519:"
	// and the standard base64 of its 32 bytes. Only the holder of the
	// matching private key can connect.
	ClientPublicKey string `json:"clientPublicKey"`
	// TTL is the session's lifetime once admitted, at most one hour. The
	// API server defaults it to 15 minutes.
	TTL *metav1.Duration `json:"ttl,omitempty"`
}

// Lifetime is the session's TTL, or the default when it names none.
func (s MachineManagementSessionSpec) Lifetime() time.Duration {
	if s.TTL == nil {
		return DefaultSessionTTL
	}
	return s.TTL.Duration
}

// MachineManagementSession phases.
const (
	// SessionPending waits for admission and for the site's gateway.
	SessionPending = "Pending"
	// SessionReady has a connection the connector can use.
	SessionReady = "Ready"
	// SessionEnding is being stopped. It publishes no connection.
	SessionEnding = "Ending"
	// SessionEnded is final and carries the result.
	SessionEnded = "Ended"
)

// Session outcomes.
const (
	// SessionSucceeded ran, and every command it sent was proven.
	SessionSucceeded = "Succeeded"
	// SessionFailed ran, and Fleet could not prove what it did.
	SessionFailed = "Failed"
	// SessionCancelled never ran: Fleet refused it, it was not admitted in
	// time, or it was deleted first.
	SessionCancelled = "Cancelled"
)

// SessionFinalizer keeps a session until its result is recorded on it.
const SessionFinalizer = "metal.datumapis.com/management-session"

// LabelSessionUID records, on the provider's DeviceManagementSession, the
// customer session it serves. No spec holds an object UID.
const LabelSessionUID = "fleet.datumapis.com/session-uid"

type MachineManagementSessionStatus struct {
	Phase string `json:"phase,omitempty"`
	// ConnectBefore is when the gateway stops waiting for the connector.
	ConnectBefore *metav1.Time `json:"connectBefore,omitempty"`
	// ExpiresAt is the session's deadline: admission time plus its TTL.
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// Connection is where the connector meets the site's gateway. It is set
	// only while the session is Ready.
	Connection *SessionConnection `json:"connection,omitempty"`
	// Result is set once the session is Ended.
	Result     *SessionResult     `json:"result,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// SessionConnection is a meeting point, not a credential: only the holder
// of the private key that matches the spec's public key can connect.
type SessionConnection struct {
	// RelayURLs are the relays to try, in order.
	RelayURLs []string `json:"relayURLs"`
	// RouteID is the gateway's route at the relay.
	RouteID string `json:"routeID"`
	// GatewayPin is the SHA-256 of the gateway certificate, in hex. The
	// connector accepts only that certificate.
	GatewayPin string `json:"gatewayPin"`
}

// SessionResult is how a session ended.
type SessionResult struct {
	// Outcome is Succeeded, Failed or Cancelled.
	Outcome string       `json:"outcome"`
	Reason  string       `json:"reason,omitempty"`
	Message string       `json:"message,omitempty"`
	EndedAt *metav1.Time `json:"endedAt,omitempty"`
	// Steps are the power and boot commands the session sent, in order.
	Steps []SessionStep `json:"steps,omitempty"`
}

// SessionStep is one power or boot command the session sent.
type SessionStep struct {
	Action ops.SessionCommand `json:"action"`
	SentAt metav1.Time        `json:"sentAt"`
	// Proven is true when a read of the server showed the command's effect.
	Proven bool `json:"proven"`
}

// AllowsSession reports whether the access policy lets a customer open a
// session with the profile. Power and Boot also need power control.
func (a AccessPolicy) AllowsSession(profile ops.ManagementProfile) bool {
	for _, allowed := range a.ManagementSessionProfiles {
		if allowed == profile {
			return profile == ops.ProfileObserve || a.PowerControl
		}
	}
	return false
}

func (in *MachineManagementSession) DeepCopyObject() runtime.Object {
	out := new(MachineManagementSession)
	deepCopy(in, out)
	return out
}

func (in *MachineManagementSessionList) DeepCopyObject() runtime.Object {
	out := new(MachineManagementSessionList)
	deepCopy(in, out)
	return out
}
