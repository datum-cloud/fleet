// Package hardwaretelemetrydelivery packages authorized desired Secret snapshots
// without network access or workload effects. Callers must establish snapshot
// provenance and authorization independently; labels are not authentication.
package hardwaretelemetrydelivery

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	MaxBytes = 1 << 20
	maxFiles = 1024 + 256 + 2
	prefix   = "fleet.datumapis.com/telemetry-"
)

var (
	ErrInvalid = errors.New("invalid hardware telemetry delivery snapshots")
	ErrBinding = errors.New("hardware telemetry delivery content binding mismatch")
)

// Expected is supplied by the authorized caller, never inferred from snapshots.
type Expected struct {
	Namespace, ControllerID, SourceName, CollectorName string
}

type Snapshot struct {
	Name            string `json:"name"`
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
}

// PayloadManifest binds exact filenames and bytes via SHA256 of Go's canonical
// JSON encoding of map[string][]byte (sorted keys, base64 values, empty bytes
// normalized to a non-nil slice).
type PayloadManifest struct {
	Snapshot Snapshot `json:"snapshot"`
	SHA256   string   `json:"sha256"`
}

// Manifest contains no configuration or credentials. ObservedRevision is not
// independently verified: the manager also hashes TLS snapshots absent here.
// BindingSHA256 hashes this struct with BindingSHA256 empty. Neither digest is
// an authenticity proof; retain the manifest through an authorized channel.
type Manifest struct {
	Format           string          `json:"format"`
	Namespace        string          `json:"namespace"`
	ControllerID     string          `json:"controllerID"`
	ObservedRevision string          `json:"observedRevision"`
	LedgerKeys       []string        `json:"ledgerKeys"`
	Source           PayloadManifest `json:"source"`
	Collector        PayloadManifest `json:"collector"`
	BindingSHA256    string          `json:"bindingSHA256"`
}

// Bundle retains private byte copies. Accessors return independent copies safe
// for a delivery owner to materialize as separate immutable artifacts.
type Bundle struct {
	source, collector map[string][]byte
	manifest          Manifest
}

func (bundle *Bundle) Source() map[string][]byte    { return clone(bundle.source) }
func (bundle *Bundle) Collector() map[string][]byte { return clone(bundle.collector) }
func (bundle *Bundle) Manifest() Manifest {
	result := bundle.manifest
	result.LedgerKeys = append([]string{}, result.LedgerKeys...)
	return result
}

// Package validates a pair exported by the existing manager. The caller must
// provide authorized, stable snapshots and must not mutate them during this call.
// Success establishes only local packaging, never atomic publication or readiness.
func Package(expected Expected, source, collector *corev1.Secret) (*Bundle, error) {
	if !validExpected(expected) || !validSecret(expected, source, expected.SourceName, "desired-source") || !validSecret(expected, collector, expected.CollectorName, "desired-collector") {
		return nil, ErrInvalid
	}
	revision := source.Annotations[prefix+"revision"]
	if !validHex(revision, 64) || collector.Annotations[prefix+"revision"] != revision {
		return nil, ErrInvalid
	}
	keys, ok := ledger(source.Annotations[prefix+"ledger-keys"])
	otherKeys, otherOK := ledger(collector.Annotations[prefix+"ledger-keys"])
	if !ok || !otherOK || !reflect.DeepEqual(keys, otherKeys) {
		return nil, ErrInvalid
	}
	if !validFiles(source.Data, collector.Data) {
		return nil, ErrInvalid
	}
	bundle := &Bundle{source: clone(source.Data), collector: clone(collector.Data)}
	bundle.manifest = Manifest{
		Format: "fleet-hardware-telemetry-delivery-v1", Namespace: expected.Namespace,
		ControllerID: expected.ControllerID, ObservedRevision: revision, LedgerKeys: keys,
		Source: payload(source, bundle.source), Collector: payload(collector, bundle.collector),
	}
	bundle.manifest.BindingSHA256 = digest(bundle.manifest)
	return bundle, nil
}

// Verify checks materialized payloads against a previously retained trusted
// manifest, not against new hashes supplied alongside untrusted content. This
// detects content changes after packaging, not tampering before snapshot capture.
// It does not verify provider versions, deployment, or TLS material.
func Verify(expected Manifest, source, collector map[string][]byte) error {
	if !validManifest(expected) || !validFiles(source, collector) {
		return ErrBinding
	}
	binding := expected.BindingSHA256
	expected.BindingSHA256 = ""
	if digest(expected) != binding || payloadDigest(source) != expected.Source.SHA256 || payloadDigest(collector) != expected.Collector.SHA256 {
		return ErrBinding
	}
	return nil
}

func validManifest(manifest Manifest) bool {
	expected := Expected{manifest.Namespace, manifest.ControllerID, manifest.Source.Snapshot.Name, manifest.Collector.Snapshot.Name}
	if manifest.Format != "fleet-hardware-telemetry-delivery-v1" || !validExpected(expected) || !validHex(manifest.ObservedRevision, 64) || !validHex(manifest.BindingSHA256, 64) || len(manifest.LedgerKeys) > MaxBytes/43 || manifest.LedgerKeys == nil {
		return false
	}
	for _, payload := range []PayloadManifest{manifest.Source, manifest.Collector} {
		if !validHex(payload.SHA256, 64) || !validCapturedID(payload.Snapshot.UID) || !validCapturedID(payload.Snapshot.ResourceVersion) {
			return false
		}
	}
	for index, key := range manifest.LedgerKeys {
		if !validHex(key, 40) || (index > 0 && manifest.LedgerKeys[index-1] >= key) {
			return false
		}
	}
	return true
}

func validExpected(expected Expected) bool {
	return len(validation.IsDNS1123Label(expected.Namespace)) == 0 && expected.ControllerID != "" && len(validation.IsValidLabelValue(expected.ControllerID)) == 0 && len(validation.IsDNS1123Subdomain(expected.SourceName)) == 0 && len(validation.IsDNS1123Subdomain(expected.CollectorName)) == 0 && expected.SourceName != expected.CollectorName
}

func validSecret(expected Expected, secret *corev1.Secret, name, role string) bool {
	if secret == nil || secret.Namespace != expected.Namespace || secret.Name != name || secret.Type != corev1.SecretTypeOpaque || len(secret.StringData) != 0 || len(secret.OwnerReferences) != 0 || secret.DeletionTimestamp != nil || secret.DeletionGracePeriodSeconds != nil || (secret.Immutable != nil && *secret.Immutable) || !validCapturedID(string(secret.UID)) || !validCapturedID(secret.ResourceVersion) {
		return false
	}
	if (secret.Kind != "" && secret.Kind != "Secret") || (secret.APIVersion != "" && secret.APIVersion != "v1") {
		return false
	}
	labels := map[string]string{prefix + "managed": "true", prefix + "controller": expected.ControllerID, prefix + "state": digest(expected.ControllerID)[:40], prefix + "role": role}
	return reflect.DeepEqual(secret.Labels, labels)
}

func validCapturedID(value string) bool {
	return len(value) > 0 && len(value) <= 253 && utf8.ValidString(value)
}

func ledger(raw string) ([]string, bool) {
	if len(raw) == 0 || len(raw) > MaxBytes {
		return nil, false
	}
	var keys []string
	if json.Unmarshal([]byte(raw), &keys) != nil || keys == nil {
		return nil, false
	}
	for index, key := range keys {
		if !validHex(key, 40) || (index > 0 && keys[index-1] >= key) {
			return nil, false
		}
	}
	return keys, true
}

func validFiles(source, collector map[string][]byte) bool {
	if len(source) == 0 || len(source)+len(collector) > maxFiles || len(collector) != 1 || len(source["config.json"]) == 0 || len(collector["collector.json"]) == 0 {
		return false
	}
	total := 0
	for _, files := range []map[string][]byte{source, collector} {
		for name, body := range files {
			if name == "." || name == ".." || len(name) > 253 || len(validation.IsConfigMapKey(name)) != 0 || len(body) > MaxBytes-total {
				return false
			}
			total += len(body)
		}
	}
	for name := range source {
		if _, exists := collector[name]; exists {
			return false
		}
	}
	for name, body := range source {
		if name == "config.json" && !strictObject(body) {
			return false
		}
		if strings.HasPrefix(name, "assignment-") && (!strings.HasSuffix(name, ".json") || !strictObject(body)) {
			return false
		}
	}
	return strictObject(collector["collector.json"])
}

func payload(secret *corev1.Secret, files map[string][]byte) PayloadManifest {
	return PayloadManifest{Snapshot: Snapshot{Name: secret.Name, UID: string(secret.UID), ResourceVersion: secret.ResourceVersion}, SHA256: payloadDigest(files)}
}

func payloadDigest(files map[string][]byte) string {
	normalized := make(map[string][]byte, len(files))
	for name, body := range files {
		if len(body) == 0 {
			body = []byte{}
		}
		normalized[name] = body
	}
	return digest(normalized)
}

func validHex(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, character := range value {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func digest(value any) string {
	body, _ := json.Marshal(value)
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func clone(files map[string][]byte) map[string][]byte {
	result := make(map[string][]byte, len(files))
	for name, body := range files {
		result[name] = bytes.Clone(body)
	}
	return result
}
