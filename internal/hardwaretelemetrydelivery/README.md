# Offline desired telemetry delivery prerequisite

This library packages authorized snapshots of the two desired Secrets produced
by the [existing manager](../hardwaretelemetrycontroller/output.go). It implements
only a bounded, offline prerequisite for the [telemetry architecture](../../docs/enhancements/hardware-telemetry/architecture.md).
It has no Kubernetes client, network access, filesystem writes, CLI, provider
integration, or automatic rollout. Packaging success is not deployment,
readiness, applied status, or evidence of coordinated adoption.

## API and authority

```go
type Expected struct {
    Namespace, ControllerID, SourceName, CollectorName string
}

func Package(expected Expected, source, collector *corev1.Secret) (*Bundle, error)
func (bundle *Bundle) Source() map[string][]byte
func (bundle *Bundle) Collector() map[string][]byte
func (bundle *Bundle) Manifest() Manifest
func Verify(expected Manifest, source, collector map[string][]byte) error
```

The caller must authenticate and authorize the snapshot acquisition and supply
the expected namespace, controller identity, and distinct desired Secret names
independently of the snapshots. Labels are structural ownership checks, **not
authentication**. Do not mutate input snapshots concurrently with `Package`.
During `Verify`, do not concurrently mutate the supplied manifest (including its
ledger-key slice), payload maps, or their byte slices. Callers must synchronize
access or provide private snapshots for the duration of either call.
The returned bundle retains private byte copies; every accessor returns another
independent copy, including ledger keys. Payloads are whole-generation filename
maps ready for a delivery owner to retain as **separate immutable artifacts**,
not Kubernetes objects to apply and not instructions to overwrite live mounts.
Never merge removed files from an older generation back into these payloads.

## Implemented validation

- Require exact expected names and namespace, valid Kubernetes name/label syntax,
  and the manager's exact four ownership labels: `telemetry-managed=true`,
  `telemetry-controller`, `telemetry-state`, and the appropriate
  `telemetry-role=desired-source` or `desired-collector`. The state label is the
  first 40 hex characters of SHA256 over the JSON-encoded controller ID, matching
  the manager. The label prefix is `fleet.datumapis.com/`. Extra labels, including
  any credential label, are rejected deliberately rather than silently accepted.
- Require Opaque Secrets with populated UID/resourceVersion (each bounded to 253
  bytes), no owner references, deletion metadata, `stringData`, or immutable=true.
  These are mutable desired outputs, not previously delivered immutable objects.
  Optional type metadata must identify a v1 Secret.
- Require matching lowercase 64-hex `telemetry-revision` annotations and matching
  parsed `telemetry-ledger-keys` arrays. Each ledger annotation is bounded to 1 MiB.
  Ledger keys must be strictly sorted, unique lowercase 40-hex strings, matching
  the manager's state-key contract. Empty arrays are valid; missing/null arrays
  are not. Harmless JSON whitespace/escaping differences are accepted. This does
  not fetch or prove existence of the referenced durable ledger objects.
- Require source `config.json`, forbid source `collector.json`, and require the
  Collector payload to contain **only** `collector.json`. Reject overlapping
  output filenames and unsafe keys, including traversal and dot/dot-dot names.
  Names are checked as single-component Kubernetes keys of at most 253 bytes.
- Require source/Collector configs and reserved `assignment-*` files to be JSON
  objects. Reject malformed JSON, multiple documents, duplicate decoded keys at
  any depth, invalid UTF-8, unpaired Unicode surrogates, and nesting over 64
  containers. Reserved assignment files must end in `.json`. Other baseline
  dependencies remain opaque bytes, even if their filenames end in `.json`.
  This is structural validation, not revalidation of assignment semantics or
  arbitrary exporter/Collector schemas; it cannot prove references or mount paths
  work at runtime.
- Bound combined raw payload bytes to exactly 1 MiB, as in the
  [renderer](../hardwaretelemetryrender/README.md), including opaque files. Bound
  total file count to 1,282 (1,024 baseline files, up to 256 assignments, two
  configs). The limit excludes metadata and base64 serialization overhead;
  transport must account for its own envelope limits. No partial result is
  returned on validation failure.

Errors are fixed sentinels (`ErrInvalid`, `ErrBinding`) and never include input
values, configuration, filenames, or credentials. Do not log payload accessors.

## Content binding, not producer authentication

`Manifest` includes the format version, namespace/controller ID, observed manager
revision, sorted ledger keys, and separate source/Collector `PayloadManifest`
values. Each payload entry records Secret name, UID, resourceVersion, and a
SHA256 digest of the exact filename/byte map. It includes **no payload data or
filenames**, provider version, application result, or readiness field.

Payload digests use Go `encoding/json` encoding of `map[string][]byte`: sorted
keys and base64 values, then SHA256, encoded as lowercase hex. Present zero-byte
files encode as an empty base64 string whether their Go slice is nil or non-nil;
an absent filename remains distinct. No configuration
normalization occurs, so even JSON whitespace changes alter a payload digest.
`BindingSHA256` hashes the JSON encoding of the `Manifest` struct, in its declared
field order, with `BindingSHA256` set to the empty string. This binds the observed
revision and captured Secret identities to both independently computed content
digests. It is deterministic for identical snapshots; a new UID/resourceVersion
changes the metadata binding even if payload bytes do not change.

The manager computes its revision over **combined files, TLS version inputs,
and ledger keys**. Those TLS inputs are not exported in these two Secrets, so this
library intentionally does not claim to recompute that revision. A matching
revision is only an observed producer assertion. There is no paired atomicity:
matching annotations alone cannot prove the producer or capture was trustworthy.

Retain `Manifest()` through an authorized channel **before** delivery effects.
Pass that retained manifest and the materialized payload maps to `Verify` later.
It bounds and checks the manifest, structural payload validity, both expected
content hashes, and the manifest binding. Altered bytes, added/removed filenames,
or changed bound metadata fail verification. Recomputing a manifest from changed
input is not verification against the old manifest. Hashes cannot detect an
attacker replacing both content and the trusted expected manifest, or establish
authenticity of data already altered before initial snapshot capture. There is
no signing or new authority protocol here.

## Deployment owner remains responsible

Protected transport and storage, eventual provider version capture, workload TLS
mount mapping, authorization, stopping old collection, coordinated source and
Collector application, rollback/recovery, and persistent authentication-failure
containment remain with the existing deployment owner. Delivery must preserve
the separation of source credentials from Collector configuration. File and
artifact collision rules specific to a destination also belong to transport.
This library adds no per-device constants, static activation path, new writer,
ownership transition, or automatic rollout. Unknown delivery/application remains
unknown, not readiness. Inventory registration does not authorize provisioning.

## Validation

```sh
go test -race ./internal/hardwaretelemetrydelivery
git diff --check
```

Synthetic tests exercise actual renderer output, wrong ownership, missing or
mismatched revisions/ledgers, leakage keys, malformed/ambiguous JSON, exact size
bounds, excessive file counts, deterministic concurrent packaging, metadata-only
manifests, input/output mutation isolation, and verification against retained
hashes after content or metadata tampering. They perform no live access and do
not qualify a transport, rollout, or end-to-end collection path.
