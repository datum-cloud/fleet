# Static runtime contract v2

This sibling package implements configuration identity, guarded enrollment storage,
and SSH verification for a bounded static-only installation profile. It does not
register production delivery endpoints, populate site custody, authorize network
use, or enable `RuntimeAdapter.Prepare`. V1 types, bytes, digests and consumers
remain unchanged. Old consumers reject v2 documents and receipts.

The configuration schema is `fleet-runtime-config/v2`. It contains:

- `installationIncarnation`, `imageDigest`, whole-disk `disk`, and `firmware`;
- `bootPermanentMAC`, which must identify a compiled physical port;
- `network`, the compiler's `hostnetwork.Resolved`, and `networkDigest`, the
  retained compiler document digest (including source/claim/grant identities);
- `rendererVersion` (`fleet-networkd/debian12-static-v1`) and `renderedFiles`, an
  exact filename-to-SHA256 map for native networkd files;
- sorted, unique `managementPublicKeys`, plus a distinct `proofPublicKey`.

Only bare Ed25519 public keys are accepted. No private key belongs in this
contract. `CompileConfig` calls the host-network compiler and retains its digest.
It derives native file hashes through the Go `networkd` renderer rather than
trusting caller-supplied hashes. Canonical validation independently renders and
checks every hash. The Go installer regenerates those files before installation.
A builder result is not an authorization decision.

Canonical configuration encoding is RFC 8785 for this bounded domain: ASCII
object field names, integer numeric values, UTF-8 strings, and arrays. Object keys
are sorted, compiler ordering of unordered network entries is retained, ordered
DNS preferences are preserved, and management keys are sorted. There is **no
trailing newline**. Go tests compare these bytes to the retained historical
cross-language fixture without invoking Python.
The config digest binds the entire configuration and native file hashes without
including itself. V1's JSON-plus-newline digest is never reinterpreted.

`Expected` remains a comparable immutable scalar value containing operation UID,
positive decimal fence, incarnation, image/config digests, disk, boot permanent
MAC and firmware. It does not embed slices/maps. `fleet-runtime-install/v2`
documents contain `expected`, `config`, and the separate
`/runtime-enroll-v2/<operation-key>` enrollment URL. The Go installer requests
`/runtime-install-v2/<operation-key>/{config,rootfs}`, with protected TLS, a bearer
capability, exact origin checks, no redirects, and a second config fetch before
installer invocation. **Those delivery endpoints are not registered yet.**
The redfishwork v2 functions are pure document builders, not HTTP authorities.

Receipts and acknowledgements use `fleet-installer-receipt/v2` and
`fleet-enrollment-ack/v2`. The receipt binds disk readback and the generated SSH
host key to the immutable expected identity. `FileStore` exposes guarded
acceptance only. Its exclusive lock spans retry/conflict decisions and the
caller-supplied commit guard; durable rename and directory sync occur inside
that guard. `Handler` refuses requests without TLS or a mandatory commit guard.
`BearerAuthorizer` requires the operation-specific v2 path, bearer token, and a
live `Current` callback; authorization repeats at commit. Future production
wiring must supply retained assignment lookup, a **purpose-bound** capability,
and a custody lock/fence guard spanning the durable commit. A constant fixture
callback is not production authority, and no fixture server or production
registration is provided here.

`fleet-runtime-proof/v2` is one bounded JSON line with nonce, incarnation,
image/config digests, boot ID, root filesystem/disk identity, local connection
address, normalized observed `network`, and read-back `renderedFiles` hashes.
There are no DHCP fields. The Go `guestproof` collector checks permanent NIC identity,
exact bond members and policy, VLAN parent/tag/MAC, MTUs, exact global addresses,
static routes, ordered per-link DNS, disabled RA/autoconfiguration, and absent
DHCP leases. Kernel-generated connected/local/link-local routes are handled
separately; learned or unexpected routes fail. Declarative inventory/binding
labels in the normalized witness come from the config; their concrete link
properties are checked against kernel and resolver observations first.

The Go verifier compares the complete normalized witness and file map to the
admitted config, verifies the receipt, pins the enrolled host key, and requires
the configured proof key. It never accepts a DHCP lease as static proof. Root
management keys have ordinary key-based shell access. Only the distinct proof
key has `restrict,command="/usr/local/libexec/fleet-runtime-proof"`; password and
keyboard-interactive authentication are disabled. Management access is therefore
explicitly privileged and can alter the host; this is authenticated software
observation, not hardware attestation against a malicious root administrator.

## Verification and limits

```sh
go test -race ./internal/runtimeproofv2 ./internal/runtimeproof ./internal/hostnetwork ./internal/site/redfishwork
go test -race ./internal/closedjson ./internal/networkd ./internal/guestbootstrap ./internal/guestinstall ./internal/guestproof ./hack/runtime-install-delivery
```

These cover canonical bytes, digest mutations, old-consumer rejection, key
separation, exact network drift, temporary target-root writes and symlink/conflict
rejection, durable concurrent retries, commit rejection, protected requests,
pre-effect revalidation, exact durable acknowledgements, and pinned SSH exchange
with a synthetic localhost server. They are not disk-boot or reboot acceptance.
The additive Go image recipes have been built and exercised in a negative
diskless PXE smoke; see the [validation record](../../hack/runtime-install-delivery/GO-VALIDATION.md).
That is not authenticated static installation or disk-boot qualification.

Remaining integration: retained v2 assignment/custody types and capabilities,
production delivery registration and current grant/source checks, transport
routing to this contract, boot reservation withdrawal and runtime IPAM hold
verification, controlled VM disk-boot/reboot tests, and physical qualification.
Static plus SLAAC and DHCPv6 remain rejected by the bounded compiler/renderer.
No production guard has been relaxed.
