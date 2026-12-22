package sealed

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
)

// CloudInitSecretType is the type of a Secret a staff installation names
// for its cloud-init user-data. The type is the author's opt-in: the
// coordinator reads Secrets with its own identity and acts on no other type.
const CloudInitSecretType corev1.SecretType = "fleet.datumapis.com/cloud-init"

// KeyCloudInitUserData is a cloud-init Secret's one key.
const KeyCloudInitUserData = "user-data"

// ReasonBootstrapDigestMismatch: the Secret's content at admission is not
// the content the installation pinned.
const ReasonBootstrapDigestMismatch = "BootstrapDigestMismatch"

// The snapshot fields custody records for an installation admitted from a
// bootstrap Secret. The sweep reads the digest from the operation's copy. An
// installation that sets public user-data records only the digest and
// PublicUserDataDigestKey.
const (
	SnapshotSecretName            = "bootstrapSecretName"
	SnapshotSecretUID             = "bootstrapSecretUID"
	SnapshotSecretResourceVersion = "bootstrapSecretResourceVersion"
	SnapshotDigest                = "bootstrapDigest"
	SnapshotDigestKey             = "bootstrapDigestKey"
)

// DigestKeyBytes is the length of the coordinator's digest key.
const DigestKeyBytes = 32

// DigestKey is the coordinator's key for the digest of a cloud-init
// Secret's content. The salt for a Secret is HMAC-SHA256 of its UID under
// the key, so equal content in one Secret always has one digest, and only
// the key's holder can compute it. It prints and logs as [redacted].
type DigestKey struct {
	key [DigestKeyBytes]byte
	id  string
}

// NewDigestKey makes a digest key from exactly 32 bytes.
func NewDigestKey(raw []byte) (*DigestKey, error) {
	if len(raw) != DigestKeyBytes {
		return nil, fmt.Errorf("sealed: a bootstrap digest key is %d bytes", DigestKeyBytes)
	}
	k := &DigestKey{}
	copy(k.key[:], raw)
	sum := sha256.Sum256(k.key[:])
	k.id = hex.EncodeToString(sum[:])[:8]
	return k, nil
}

// ErrNoDigestKey means the key file does not exist.
var ErrNoDigestKey = errors.New("sealed: no bootstrap digest key file")

// ReadDigestKey reads a digest key file: 64 hexadecimal characters, with
// optional trailing whitespace. No error it returns quotes the file.
func ReadDigestKey(path string) (*DigestKey, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoDigestKey
	}
	if err != nil {
		return nil, fmt.Errorf("sealed: the bootstrap digest key file cannot be opened: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 1024))
	if err != nil {
		return nil, errors.New("sealed: the bootstrap digest key file cannot be read")
	}
	text := strings.TrimRight(string(data), " \t\r\n")
	raw, err := hex.DecodeString(text)
	if err != nil || len(text) != 2*DigestKeyBytes {
		return nil, fmt.Errorf("sealed: the bootstrap digest key file must hold %d hexadecimal characters", 2*DigestKeyBytes)
	}
	return NewDigestKey(raw)
}

// ID names the key without revealing it: the first 8 hex characters of its
// SHA-256. Two digests compare only when their key IDs are equal.
func (k *DigestKey) ID() string { return k.id }

func (k *DigestKey) salt(uid types.UID) []byte {
	mac := hmac.New(sha256.New, k.key[:])
	mac.Write([]byte(uid))
	return mac.Sum(nil)
}

const redacted = "[redacted]"

// Format prints the key as [redacted] for every verb.
func (k *DigestKey) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs the key as [redacted].
func (k *DigestKey) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON marshals the key as [redacted].
func (k *DigestKey) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// Resolved is a cloud-init Secret's content as admission read it, sealed for
// one operation, and the record of which object and version it came from.
type Resolved struct {
	Record  ops.ResolvedBootstrap
	Payload *ops.SealedPayload
}

// Snapshot returns the fields custody records for the resolution.
func (r *Resolved) Snapshot() map[string]string {
	return map[string]string{
		SnapshotSecretName:            r.Record.SecretName,
		SnapshotSecretUID:             r.Record.SecretUID,
		SnapshotSecretResourceVersion: r.Record.SecretResourceVersion,
		SnapshotDigest:                r.Record.Digest,
		SnapshotDigestKey:             r.Record.DigestKey,
	}
}

// RecordFromSnapshot returns the resolution custody recorded in a snapshot,
// or nil if it records none. The record of public user-data names no Secret,
// because none was resolved.
func RecordFromSnapshot(snapshot *ops.DeviceSnapshot) *ops.ResolvedBootstrap {
	if snapshot == nil || snapshot.Extra[SnapshotDigest] == "" {
		return nil
	}
	extra := snapshot.Extra
	return &ops.ResolvedBootstrap{SecretName: extra[SnapshotSecretName], SecretUID: extra[SnapshotSecretUID], SecretResourceVersion: extra[SnapshotSecretResourceVersion],
		Digest: extra[SnapshotDigest], DigestKey: extra[SnapshotDigestKey]}
}

// ResolveCloudInit validates a cloud-init Secret and seals its content for
// one operation under the key. The digest covers the salt the key derives
// from the Secret's UID and the data in this package's encoding, so it is
// the same for the same Secret and content, and differs for another
// Secret. No refusal quotes the Secret's content.
func ResolveCloudInit(secret *corev1.Secret, key *DigestKey, operation string) (*Resolved, error) {
	name := secret.Name
	invalid := func(format string, args ...any) (*Resolved, error) {
		return nil, &catalog.Refusal{Reason: ReasonBootstrapInvalid, Message: fmt.Sprintf(format, args...)}
	}
	if secret.Type != CloudInitSecretType {
		return invalid("Secret %q is not of type %s; a Secret's type cannot be changed, so create a new one", name, CloudInitSecretType)
	}
	value, ok := secret.Data[KeyCloudInitUserData]
	switch {
	case !ok:
		return invalid("Secret %q has no %s key", name, KeyCloudInitUserData)
	case len(secret.Data) != 1:
		return invalid("Secret %q holds a key other than %s", name, KeyCloudInitUserData)
	case len(value) == 0:
		return invalid("Secret %q: %s is empty", name, KeyCloudInitUserData)
	case !utf8.Valid(value):
		return invalid("Secret %q: %s is not UTF-8 text", name, KeyCloudInitUserData)
	case len(value) > MaxBytes:
		return invalid("Secret %q: %s is %d bytes; the limit is %d", name, KeyCloudInitUserData, len(value), MaxBytes)
	}
	data, err := json.Marshal(Payload{UserData: string(value)})
	if err != nil || len(data) > MaxEncodedBytes {
		return invalid("Secret %q: %s holds too many characters that need escaping", name, KeyCloudInitUserData)
	}
	salt := key.salt(secret.UID)
	digest := Digest(salt, data)
	payload := &ops.SealedPayload{Spec: ops.SealedPayloadSpec{OperationName: operation, Digest: digest, Salt: salt, Data: data}}
	payload.Name, payload.Namespace = Name(operation, digest), secret.Namespace
	return &Resolved{
		Record:  ops.ResolvedBootstrap{SecretName: name, SecretUID: string(secret.UID), SecretResourceVersion: secret.ResourceVersion, Digest: digest, DigestKey: key.ID()},
		Payload: payload,
	}, nil
}

// shownResolution is what a resolution prints, logs and marshals: its
// record and the payload's name, never the salt or the data.
type shownResolution struct {
	Record  ops.ResolvedBootstrap
	Payload string
}

func (r *Resolved) shown() shownResolution {
	shown := shownResolution{Record: r.Record}
	if r.Payload != nil {
		shown.Payload = r.Payload.Name
	}
	return shown
}

// Format prints the resolution's record and the payload's name, for every
// verb.
func (r *Resolved) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, fmt.FormatString(f, verb), r.shown())
}

// MarshalJSON marshals what Format prints.
func (r *Resolved) MarshalJSON() ([]byte, error) { return json.Marshal(r.shown()) }

// LogValue logs what Format prints.
func (r *Resolved) LogValue() slog.Value { return slog.StringValue(fmt.Sprintf("%+v", r)) }
