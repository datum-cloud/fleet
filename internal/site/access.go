package site

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.datum.net/fleet/internal/bmcdiscovery"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
)

// BMCRequestTimeout bounds one request of the pinned BMC client a site's
// workers use.
const BMCRequestTimeout = 30 * time.Second

// Access is the framework's check that it is safe to reach a Device's
// server, and the connection a kind then uses. It reads the credential, the
// enrollment and the server's identity, and changes nothing. Adding an access
// type, such as the local VM's, does not change the Kind contract.
type Access interface {
	Prepare(ctx context.Context, assignment Assignment) (any, *custody.Refusal)
}

// Credentials looks up a Device's BMC credential at the site.
type Credentials interface {
	Lookup(ctx context.Context, device string) (bmcdiscovery.Credential, bool, error)
}

// Targets is the site's enrollment: the Redfish System and boot NIC of each
// Device it serves. It is a site-local fact, checked against the snapshot.
type Targets interface {
	Target(device string) (redfish.Target, bool)
}

// RedfishConnection is what RedfishAccess prepares: the enrolled target, the
// System whose identity it verified, and a client pinned to the approved
// key. The framework checks identity only; each kind checks the capabilities
// it uses, such as boot targets or reset types, on System.
type RedfishConnection struct {
	Target redfish.Target
	System redfish.System
	BMC    *redfish.Client
	// identity reads the site worker's media service client certificate.
	// Only a method that uses the media service reads it, so a missing or
	// broken identity never stops network boot or a wipe.
	identity MediaClients
	device   string
	note     string
}

// MediaClient reads the site worker's client certificate for the central
// media service, or nil when the site has none.
func (c *RedfishConnection) MediaClient(ctx context.Context) (*tls.Certificate, error) {
	if c.identity == nil {
		return nil, nil
	}
	return c.identity.MediaClient(ctx, c.device)
}

// MediaClients reads the site worker's client certificate for the central
// media service. It is the worker's own identity, kept apart from every
// Device's BMC credential.
type MediaClients interface {
	MediaClient(ctx context.Context, device string) (*tls.Certificate, error)
}

// Observe reads the verified System's power and boot override.
func (c *RedfishConnection) Observe(ctx context.Context) (redfish.Power, error) {
	return c.BMC.Observe(ctx, c.System)
}

// Reset posts one ComputerSystem.Reset to the verified System.
func (c *RedfishConnection) Reset(ctx context.Context, kind string) error {
	return c.BMC.Reset(ctx, c.System, kind)
}

// SetBootOnce arms one boot override on the verified System.
func (c *RedfishConnection) SetBootOnce(ctx context.Context, target string) error {
	return c.BMC.SetBootOnce(ctx, c.System, target)
}

// VirtualMedia reads the verified System's virtual media devices.
func (c *RedfishConnection) VirtualMedia(ctx context.Context) ([]redfish.Media, error) {
	return c.BMC.VirtualMedia(ctx, c.System)
}

// InsertMedia posts one InsertMedia to a device of the verified System.
func (c *RedfishConnection) InsertMedia(ctx context.Context, media redfish.Media, image string) error {
	return c.BMC.InsertMedia(ctx, media, image)
}

// EjectMedia posts one EjectMedia to a device of the verified System.
func (c *RedfishConnection) EjectMedia(ctx context.Context, media redfish.Media) error {
	return c.BMC.EjectMedia(ctx, media)
}

// RedfishAccess reaches a server through its BMC. It takes the target from
// the site's enrollment, checked against the admitted snapshot, or from the
// snapshot alone at a site with none, refuses one outside the site's
// management networks, reads the per-Device credential,
// requires the operator-approved pin to equal the key discovery recorded at
// admission, and reads the BMC only over a connection pinned to that key.
type RedfishAccess struct {
	Credentials Credentials
	// Targets is the site's enrollment. A site with none leaves it nil.
	Targets Targets
	// MediaIdentity, when set, reads the site worker's media service client
	// certificate.
	MediaIdentity    MediaClients
	ControllerResets *ControllerResets
	ColdReset        func(ctx context.Context, endpoint, username, password string) error
	// Snapshot reports whether an assignment for a Device absent from the
	// enrollment runs on the target its admitted snapshot names: the BMC
	// endpoint, System and BMC key inventory and discovery recorded. Nil,
	// every assignment needs the enrollment.
	Snapshot func(Assignment) bool
	// Networks are the management networks the site's BMCs live in. A
	// target whose endpoint is outside them is refused before any credential
	// is read or connection opened, whatever route Dial takes.
	Networks []netip.Prefix
	// RequireNetworks refuses every assignment while Networks is empty. A
	// site of real servers sets it, so an unconfigured site reaches no BMC.
	// Without it, empty Networks admits any endpoint.
	RequireNetworks bool
	// Dial opens a client pinned to the approved key. Tests replace it.
	Dial func(endpoint, username, password, pin string) (*redfish.Client, error)
}

func (a RedfishAccess) Prepare(ctx context.Context, assignment Assignment) (any, *custody.Refusal) {
	return a.prepare(ctx, assignment, false)
}

func (a RedfishAccess) open(ctx context.Context, assignment Assignment) (redfish.Target, *redfish.Client, bmcdiscovery.Credential, *custody.Refusal) {
	none, noCredential := redfish.Target{}, bmcdiscovery.Credential{}
	snapshot := assignment.Snapshot
	var target redfish.Target
	ok := false
	if a.Targets != nil {
		target, ok = a.Targets.Target(assignment.Device)
	}
	switch {
	case ok:
	case a.Snapshot == nil || !a.Snapshot(assignment):
		return none, nil, noCredential, &custody.Refusal{Reason: ReasonNotEnrolled, Message: "this site does not serve the Device"}
	default:
		target = redfish.Target{Device: assignment.Device, Endpoint: snapshot.BMCEndpoint, SystemUUID: snapshot.SystemUUID, SystemID: snapshot.Extra[custody.SnapshotSystemID]}
		if refusal := snapshotTarget(target, snapshot.BMCPublicKeySHA256); refusal != nil {
			return none, nil, noCredential, refusal
		}
	}
	if !strings.EqualFold(target.SystemUUID, snapshot.SystemUUID) || target.Endpoint != snapshot.BMCEndpoint {
		return none, nil, noCredential, &custody.Refusal{Reason: custody.ReasonDeviceIdentityMismatch, Message: "the site's enrollment does not match the admitted snapshot"}
	}
	if refusal := a.inNetworks(target.Endpoint); refusal != nil {
		return none, nil, noCredential, refusal
	}
	credential, found, err := a.Credentials.Lookup(ctx, assignment.Device)
	switch {
	case err != nil || !found:
		return none, nil, noCredential, &custody.Refusal{Reason: ReasonCredentialMissing, Message: "no usable BMC credential is on record for the Device"}
	case credential.Pin == "":
		return none, nil, noCredential, &custody.Refusal{Reason: ReasonPinNotApproved, Message: "no operator has approved the BMC's key"}
	case credential.Pin != snapshot.BMCPublicKeySHA256:
		return none, nil, noCredential, &custody.Refusal{Reason: ReasonPublicKeyMismatch, Message: "the approved key differs from the key discovery recorded at admission"}
	}
	dial := a.Dial
	if dial == nil {
		dial = func(endpoint, username, password, pin string) (*redfish.Client, error) {
			return redfish.NewPinnedClient(endpoint, username, password, pin, BMCRequestTimeout)
		}
	}
	client, err := dial(target.Endpoint, credential.Username, credential.Password, credential.Pin)
	if err != nil {
		return none, nil, noCredential, &custody.Refusal{Reason: ReasonBMCUnavailable, Message: "a pinned BMC client could not be built"}
	}
	return target, client, credential, nil
}

func (a RedfishAccess) prepare(ctx context.Context, assignment Assignment, first bool) (any, *custody.Refusal) {
	target, client, _, refusal := a.open(ctx, assignment)
	if refusal != nil {
		return nil, refusal
	}
	system, err := client.Identify(ctx, target)
	note := ""
	if redfish.SystemFault(err) {
		var refusal *custody.Refusal
		if system, note, refusal = a.unanswered(ctx, assignment, target, client, first, err); refusal != nil {
			return nil, refusal
		}
		err = nil
	}
	if err != nil {
		return nil, unidentified(err)
	}
	return &RedfishConnection{Target: target, System: system, BMC: client, identity: a.MediaIdentity, device: assignment.Device, note: note}, nil
}

func (a RedfishAccess) PrepareManager(ctx context.Context, assignment Assignment, first bool) (any, *custody.Refusal) {
	target, client, credential, refusal := a.open(ctx, assignment)
	if refusal != nil {
		return nil, refusal
	}
	connection := &ManagerConnection{Target: target, BMC: client}
	if a.ColdReset != nil {
		connection.ColdReset = func(ctx context.Context) error {
			return a.ColdReset(ctx, target.Endpoint, credential.Username, credential.Password)
		}
	}
	if !first {
		return connection, nil
	}
	_, err := client.Identify(ctx, target)
	var status redfish.Status
	connection.KeyProven = err == nil || errors.As(err, &status)
	switch {
	case err == nil:
		connection.SystemAnswered = true
	case redfish.SystemFault(err):
	case a.ColdReset == nil, errors.Is(err, redfish.ErrPinMismatch), errors.Is(err, redfish.ErrIdentity):
		return nil, unidentified(err)
	default:
		connection.Unreadable = unidentified(err)
	}
	return connection, nil
}

type ManagerConnection struct {
	Target         redfish.Target
	BMC            *redfish.Client
	SystemAnswered bool
	KeyProven      bool
	Unreadable     *custody.Refusal
	ColdReset      func(context.Context) error
}

type ManagerAccess interface {
	PrepareManager(ctx context.Context, assignment Assignment, first bool) (any, *custody.Refusal)
}

type ManagerKind interface {
	Kind
	ReachesManagerOnly()
}

func unidentified(err error) *custody.Refusal {
	switch {
	case errors.Is(err, redfish.ErrPinMismatch):
		return &custody.Refusal{Reason: ReasonPublicKeyMismatch, Message: "the BMC presented a key other than the approved one"}
	case errors.Is(err, redfish.ErrIdentity):
		return &custody.Refusal{Reason: custody.ReasonDeviceIdentityMismatch, Message: "the BMC reports another system"}
	}
	return &custody.Refusal{Reason: ReasonBMCUnavailable, Message: "the BMC could not be read", Cause: fmt.Errorf("read the System: %w", err)}
}

// SnapshotKinds runs every assignment of the named kinds on its snapshot
// target.
func SnapshotKinds(kinds ...string) func(Assignment) bool {
	return func(assignment Assignment) bool { return slices.Contains(kinds, assignment.Operation.Kind) }
}

// inNetworks refuses an endpoint outside the site's management networks.
func (a RedfishAccess) inNetworks(endpoint string) *custody.Refusal {
	if len(a.Networks) == 0 {
		if a.RequireNetworks {
			return &custody.Refusal{Reason: ReasonNotEnrolled, Message: "this site has no BMC management networks configured, so it connects to no BMC"}
		}
		return nil
	}
	address, ok := endpointAddress(endpoint)
	if ok && slices.ContainsFunc(a.Networks, func(network netip.Prefix) bool { return network.Contains(address) }) {
		return nil
	}
	return &custody.Refusal{Reason: ReasonNotEnrolled, Message: "the BMC endpoint is outside this site's management networks"}
}

func endpointAddress(endpoint string) (netip.Addr, bool) {
	canonical, err := redfish.ParseEndpoint(endpoint)
	if err != nil {
		return netip.Addr{}, false
	}
	u, err := url.Parse(canonical)
	if err != nil {
		return netip.Addr{}, false
	}
	address, err := netip.ParseAddr(u.Hostname())
	return address, err == nil
}

// ParseNetworks reads a comma-separated list of management networks in CIDR
// form, such as "192.0.2.0/24,198.51.100.0/25". Each must be an IPv4 network
// written with its host bits zero, and none may span every address.
func ParseNetworks(value string) ([]netip.Prefix, error) {
	var networks []netip.Prefix
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		network, err := netip.ParsePrefix(field)
		if err != nil || !network.Addr().Is4() || network != network.Masked() || network.Bits() == 0 {
			return nil, fmt.Errorf("%q is not an IPv4 network in CIDR form, such as 192.0.2.0/24", field)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

// snapshotTarget refuses a target the admitted snapshot does not fully name,
// before any credential is read or connection opened. A BMC whose key
// discovery never recorded is not connected to.
func snapshotTarget(target redfish.Target, key string) *custody.Refusal {
	missing := ""
	switch {
	case target.Endpoint == "":
		missing = "no BMC endpoint: record spec.bmc on the Device"
	case target.SystemUUID == "":
		missing = "no system UUID: record spec.identity.systemUUID on the Device"
	case target.SystemID == "":
		missing = "no Redfish System ID: discovery has not read the system with the recorded UUID"
	case key == "":
		return &custody.Refusal{Reason: ReasonPublicKeyMismatch, Message: "the admission snapshot records no BMC TLS key: discovery has not read the BMC's certificate, so the site does not connect to it"}
	default:
		return nil
	}
	return &custody.Refusal{Reason: ReasonNotEnrolled, Message: "the admission snapshot records " + missing}
}
