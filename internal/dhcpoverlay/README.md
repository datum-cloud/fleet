# Experimental DHCP overlay v3

This directory implements only a pure, offline Kea DHCPv4 reservation overlay
composer and synthetic unit tests. `Version = 3` identifies **DHCP overlay v3**,
independently of every installer, image, runtime proof, admission and existing
DHCP feed schema. It is not v1/v2 synchronizer behavior, an installer schema,
a wire protocol, deployment, admission wiring or permission to boot hardware.
No existing `dhcpsync` code is imported or changed by this implementation.

## Inputs and authority seam

`CanonicalDigest(base []byte)` computes the expected base identity.
`Compose(base, Request, []Authorization, now)` returns fresh JSON or a nil result
and error. All inputs are read-only, and there is no I/O, system-clock access,
global mutable state, persistence or background work. Concurrent calls can share
inputs if the caller does not mutate those inputs concurrently.

The request contains the version, exact network-owner scope, expected canonical
base digest and overlays. Each overlay binds scope, positive subnet ID, Device
UID, operation UID, positive fence, admission digest, canonical unicast Ethernet
MAC, existing canonical IPv4 address, expiry and approved boot fields. Identifiers
are nonempty, case-sensitive opaque values without whitespace or control
characters; they are never trimmed or guessed from hostnames. Digests are
lowercase `sha256:` plus 64 hex digits. `now` must be explicitly supplied and
nonzero; expiry must be strictly later than it. Equality at expiry rejects.

Every overlay must exactly match **one** caller-supplied `Authorization`, including
its base digest and a nonempty retained-record reference. Expiries match by
instant, not Go time-zone/monotonic representation. An authorization is an input
assertion, **not verified evidence**: a caller can fabricate the whole structure.
The trusted caller must fetch, authenticate and validate retained network-owner
authorization binding the exact scope, base and tuple; check current custody,
operation, admission, fence and revocation; and enforce the authorization's own
lifetime before calling. Neither a reservation's existence, a matching digest,
a positive fence nor an authorization reference proves authority. There is no
lookup, signature verification, policy check or current-fence store here.
Scope is caller-bound; it cannot be inferred from Kea JSON or a subnet number.

## Composition and conservative subset

- Only `next-server`, `server-hostname` and `boot-file-name` may be added to the
  uniquely matched existing reservation. Empty optional strings mean absent;
  at least one field is required. Next-server is canonical unicast IPv4. String
  fields exclude controls and surrounding whitespace and use conservative
  maximum byte lengths of 63/127 for server hostname/boot filename. Artifact
  approval, endpoint policy and firmware interpretation remain caller concerns.
- MAC matching is scoped by the request's base and exact subnet ID, but a target
  MAC repeated anywhere in that base's supported subnets is rejected. Equivalent
  MAC spellings are normalized for ambiguity detection, never rewritten. Each
  request has at most one tuple per MAC, Device UID and operation UID.
- The IP must exactly equal the existing reservation and belong to its subnet.
  No reservation, IP, hostname, sibling MAC, subnet option or arbitrary unrelated
  base setting is removed or rewritten. Duplicate-IP alias reservations survive.
  These aliases are not evidence of one physical asset or authorization for it.
- Nonempty global reservations, shared networks, external host/config databases
  and hook libraries reject active composition. All subnet IDs must be unique
  positive integers. All reservations must have Ethernet MAC identifiers and no
  alternate client-id/duid/circuit-id/flex-id. This avoids hidden target selection.
- Existing direct boot fields at global, selected subnet or selected reservation
  level reject even when empty, null or equal to the requested value. Nonempty
  class definitions, class selection and custom option definitions in those
  scopes reject. No class expressions or inheritance precedence are evaluated.
- Nonempty pools in a selected subnet reject active composition, including pools
  with no explicit boot options. Pool-level option selection is not modeled;
  accepting it could introduce an unapproved boot path. Empty pool arrays are
  allowed. Empty-overlay restoration still preserves all original pools.
- Only ordinary DHCPv4 options 1, 3, 6, 12, 15, 28, 42 and 51 are supported in
  relevant scopes, with their standard names where a name is supplied. Unknown
  names/codes, code/name conflicts and non-DHCPv4 option spaces reject. In
  particular boot options 66/67 and vendor/PXE/iPXE options cannot bypass direct
  boot-field conflict checks. Arbitrary option payloads are retained, not Kea
  schema-validated. Other reservations' unrelated boot settings remain untouched.

This is deliberately a restricted offline transformation, not a complete Kea
validator or reconciler. Unsupported ambiguity is an error, not a reason to infer
ownership or silently drop an overlay. Any failure returns no partial output.

## Base identity and withdrawal

The base is strict UTF-8 JSON with a `Dhcp4` object. Unpaired Unicode surrogate
escapes in keys or values are rejected before decoding can replace them with
U+FFFD. Valid pairs, literal U+FFFD and escaped backslashes are preserved.
Comments, duplicate object
keys (including escaped aliases), trailing documents and malformed shapes are
rejected. Canonicalization is this package's Go `encoding/json` representation:
object keys sorted, whitespace removed, array order preserved, and `json.Number`
lexemes retained without float conversion. It is **not RFC 8785**. Thus key order
and whitespace do not affect the digest, but `1`, `1.0` and `1e0` intentionally
have different digests. Large integers and arbitrary unrelated JSON survive.

Always compose against the retained immutable original base, not a previously
composed result. Empty overlays return its canonical, semantically identical
JSON, even when it contains unsupported untouched configuration. Version, scope,
time and digest checks still apply. An expired tuple rejects the entire call;
it is not silently filtered. To calculate withdrawal, the authorized caller
supplies a new desired set excluding withdrawn tuples against the original base.
Returning JSON does not apply it or prove any server stopped serving old data.

## Implemented versus missing production gates

Implemented and offline-tested: exact input/authorization matching, fail-closed
time and digest validation, unique target selection, restricted boot-field
composition, semantic preservation, duplicate-IP aliases, ambiguity rejection,
deterministic output, atomic errors and concurrent read-only composition.

Not implemented: durable replay protection or fence high-water marks; expiration
watchdog or autonomous withdrawal; feed/authentication/admission integrations;
network-owner authorizer; sole-writer handoff; compare-and-swap against the live
base; Kea validation/apply/reload/rollback; restart recovery; retained per-instance
served/withdrawn evidence; partition behavior; hardware qualification; artifact
authentication; image building; PXE, network or VM execution. A successful return
does not imply deployment, boot authority, installation completion, network
readiness, physical qualification or safe capacity reuse. Positive fences only
validate shape here; the same authorized request can be composed repeatedly.

This experiment preserves existing aliases rather than adopting the provisioning
address lifecycle in the [boot-network proposal](../../docs/enhancements/boot-network/README.md).
It does not qualify shared runtime/provisioning addresses for production. Ownership
follows the [design](../../docs/architecture/design.md), the
[pinned-proposal migration record](../../docs/proposals/fleet-management/MIGRATION.md),
[provisioning boundary](../../docs/proposals/fleet-management/bare-metal-provisioning.md)
and [PXE proposal](../../docs/enhancements/pxe-installation/README.md).

## Offline validation

From the repository root, use the already cached Go 1.26.4 binary directly (not
the Homebrew Go 1.26.1 launcher, which otherwise selects a downloaded toolchain):

```sh
GO1264="$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.4.darwin-arm64/bin/go"
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off "$GO1264" test ./internal/dhcpoverlay
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off "$GO1264" test -race ./internal/dhcpoverlay
GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off "$GO1264" vet ./internal/dhcpoverlay
```

Tests use only SRV1/SRV2/SRV3-like synthetic aliases, documentation IP ranges and
`.invalid` names. They open no sockets and invoke no infrastructure tooling.

A separate [isolated Kea experiment](KEA-QUALIFICATION.md) applied and withdrew
generated configuration against the pinned 3.0.3 image, and exercised rejection
of valid Kea pool-level boot options. It is not part of these unit tests or CI,
and does not establish packet behavior, expiry enforcement or live readiness.
