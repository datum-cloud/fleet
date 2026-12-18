package custody

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SessionAdmitWithin is how long a management session may wait for
// admission, such as behind an installation or a power operation. A
// customer whose session expires opens a new one.
const SessionAdmitWithin = 5 * time.Minute

// ReasonSessionInputs refuses a session whose profile, client key or
// lifetime is not one the kind accepts. The CRD refuses them first.
const ReasonSessionInputs = "SessionInputsInvalid"

const sessionEvidenceLimit = 8 << 10

// sessionRoute and sessionPin bound a session's published connection: the
// relay's route ID and the gateway certificate's SHA-256.
var (
	sessionRoute = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	sessionPin   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// sessionKeyPrefix starts a client public key.
const sessionKeyPrefix = "ed25519:"

// SessionName is the only name a management session may have: its
// allocation and its sequence number.
func SessionName(allocation string, sequence int64) string {
	return allocation + "-session-" + strconv.FormatInt(sequence, 10)
}

func sessionName(operation ops.Operation) string {
	return SessionName(allocationName(operation), operation.(*ops.DeviceManagementSession).Spec.Sequence)
}

// DeviceManagementSessionKind is the registry entry for
// DeviceManagementSession. It is the one stoppable kind.
func DeviceManagementSessionKind() Kind {
	return Kind{
		GVK:     gv.WithKind("DeviceManagementSession"),
		New:     func() ops.Operation { return &ops.DeviceManagementSession{} },
		NewList: func() client.ObjectList { return &ops.DeviceManagementSessionList{} },
		Items: func(list client.ObjectList) []ops.Operation {
			return items(list.(*ops.DeviceManagementSessionList).Items)
		},
		// The stop request is not an input, so asking to stop changes
		// neither the digest nor what the site receives.
		Digest: func(operation ops.Operation) (string, error) {
			return SpecDigest(operation.(*ops.DeviceManagementSession).InputSpec())
		},
		Naming:   DeterministicName,
		Name:     sessionName,
		Deadline: ops.MaxSessionTTL,
		DeadlineFor: func(operation ops.Operation) time.Duration {
			if ttl := operation.(*ops.DeviceManagementSession).Spec.TTL.Duration; ttl > 0 && ttl <= ops.MaxSessionTTL {
				return ttl
			}
			return 0
		},
		Stoppable:        true,
		AdmitWithin:      SessionAdmitWithin,
		Check:            checkSession,
		SnapshotExtra:    sessionSnapshot,
		Reasons:          []Reason{{Name: ReasonSessionInputs, RaisedBy: RaisedByBoth}, {Name: ReasonDiscoveryNotCurrent, RaisedBy: RaisedByCoordinator}},
		Evidence:         StrictEvidence(sessionEvidenceLimit, validateSessionEvidence),
		EvidenceRequired: true,
		ProvesSuccess:    TypedProof(proveSessionSuccess),
	}
}

// SessionRules is the session's one row: the Fleet provider for Metal, for
// an allocation that holds the Device, queued behind installations and
// power like power is.
func SessionRules() []Rule {
	return []Rule{{Kind: "DeviceManagementSession", Creator: CreatorMetalProvider, Authority: AuthorityAllocation, Holders: []ops.HolderType{ops.HolderAllocation}, Queue: true}}
}

// checkSession is the session's rule 7: its own inputs. The CRD refuses the
// same values; custody does not rely on it.
func checkSession(_ context.Context, admission *Admission) *Refusal {
	spec := admission.Operation.(*ops.DeviceManagementSession).Spec
	if !slices.Contains(ops.ManagementProfiles, spec.Profile) {
		return refuse(ReasonSessionInputs, "the profile %q is not Observe, Power or Boot", spec.Profile)
	}
	if err := ValidSessionKey(spec.ClientPublicKey); err != nil {
		return refuse(ReasonSessionInputs, "%s", err.Error())
	}
	if ttl := spec.TTL.Duration; ttl <= 0 || ttl > ops.MaxSessionTTL {
		return refuse(ReasonSessionInputs, "the lifetime must be positive and at most %s", ops.MaxSessionTTL)
	}
	// A site with no enrollment finds the System by the ID the snapshot
	// records, so the session waits until discovery has read it.
	if system := discoveredSystem(admission.Device); system == nil || system.ID == "" {
		return undecided(ReasonDiscoveryNotCurrent, "waiting for discovery to read the system with the recorded UUID")
	}
	return nil
}

// sessionSnapshot names the Redfish System discovery read with the
// Device's recorded UUID, as power records it. A site serves a session from
// the snapshot, so without it the site refuses the session as not enrolled.
func sessionSnapshot(admission *Admission) map[string]string {
	if system := discoveredSystem(admission.Device); system != nil && system.ID != "" {
		return map[string]string{SnapshotSystemID: system.ID}
	}
	return nil
}

// ValidSessionKey checks a client public key: "ed25519:" and the standard
// base64 of 32 bytes.
func ValidSessionKey(key string) error {
	encoded, ok := strings.CutPrefix(key, sessionKeyPrefix)
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if !ok || err != nil || len(raw) != 32 {
		return errors.New("the client public key must be ed25519: and the base64 of 32 bytes")
	}
	return nil
}

// validateSessionEvidence bounds session evidence: commands the profile
// allows, each with its send time, in the order sent.
func validateSessionEvidence(operation ops.Operation, evidence *ops.SessionEvidence) error {
	session := operation.(*ops.DeviceManagementSession)
	if len(evidence.Commands) > ops.MaxSessionCommands {
		return fmt.Errorf("a session lists at most %d commands", ops.MaxSessionCommands)
	}
	if connection := evidence.Connection; connection != nil {
		switch {
		case !sessionRoute.MatchString(connection.Route):
			return errors.New("connection.route is 16 to 128 of A-Z, a-z, 0-9, _ and -")
		case !sessionPin.MatchString(connection.GatewayPin):
			return errors.New("connection.gatewayPin is 64 lowercase hex digits")
		case len(evidence.Commands) != 0:
			return errors.New("a session's connection is published before it sends any command")
		}
	}
	for index, command := range evidence.Commands {
		switch {
		case !session.Spec.Profile.Allows(command.Command):
			return fmt.Errorf("the %s profile does not allow %q", session.Spec.Profile, command.Command)
		case command.SentAt.IsZero():
			return fmt.Errorf("commands[%d].sentAt is required", index)
		case index > 0 && command.SentAt.Before(&evidence.Commands[index-1].SentAt):
			return errors.New("commands are listed in the order sent")
		}
	}
	return nil
}

// proveSessionSuccess accepts a Succeeded session only when every command
// it sent was proven, or it sent none. A success never carries the
// connection, which only progress publishes.
func proveSessionSuccess(_ ops.Operation, evidence *ops.SessionEvidence) error {
	if evidence.Connection != nil {
		return errors.New("a final result does not carry the connection")
	}
	for _, command := range evidence.Commands {
		if !command.Proven {
			return fmt.Errorf("the %s command sent at %s was not proven", command.Command, command.SentAt.UTC().Format(time.RFC3339))
		}
	}
	return nil
}
