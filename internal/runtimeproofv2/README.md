# Experimental boot identity contract v3

The historical `runtimeproofv2` package name remains, but accepted config,
receipt, acknowledgement, proof, and SSH challenge contracts are exclusively v3.
Old v2 documents and mixed v2/v3 evidence are rejected without fallback.
This is bounded experimental boot identity evidence, **not operation success,
production readiness, network qualification, or hardware attestation**.

## Configuration and installation authority

`ConfigSchema` is `fleet-runtime-config/v3`. `Config.EvidenceProfile` is required
and must equal `debian12-amd64-uefi-boot/v1` (`EvidenceProfile`). The fixed profile
requires OS ID `debian`, version ID `12`, architecture `x86_64`, and UEFI boot.
The profile identifier is included in the canonical config SHA256; changing it
changes the admitted configuration identity. Only `firmware: uefi` is accepted.
`CompileConfig` requires the explicit profile; it does not silently select one.

The configuration still retains the exact approved compiled `network`, provenance
`networkDigest`, pinned `rendererVersion`, and exact `renderedFiles` digests.
The compiler and native renderer validation are unchanged. These inputs remain
installation intent and authority, **not observations of installed network state**.
It also retains incarnation, image digest, whole-disk by-id path, boot permanent
MAC, sorted distinct bare Ed25519 management keys and a separate proof key.
Canonical JSON retains array ordering; its SHA256 binds all configuration fields.
The JSON fixture may have a trailing newline; canonicalize before retaining it.

`Expected` remains a comparable value: operation UID, positive fence, incarnation,
image/config digests, whole disk, boot permanent MAC, and firmware. The canonical
config digest transitively pins its evidence profile and network intent.

`ReceiptSchema` is `fleet-installer-receipt/v3`. `Receipt.Installation` replaces
`Readback` and must be `flushed-unmounted` (`InstallationFlushedUnmounted`). This
is an installer assertion that flushing and unmounting completed, **not a disk
boot, full-tree integrity measurement, or independent verification**. Host key,
root UUID, immutable installation identity, and `nextPowerAction: Off` remain.
`AckSchema` is `fleet-enrollment-ack/v3`; acknowledgements still bind operation,
incarnation, raw receipt SHA256, and durable acceptance.

`FileStore` retains guarded acceptance, exclusive locking, conflict rejection,
durable rename, and directory synchronization. `Handler` requires TLS and a commit
guard. `BearerAuthorizer` accepts only `/runtime-enroll-v3/<operation-key>`
(`EnrollmentPathPrefix`), the exact bearer token, and current authority checks,
including revalidation at commit. Integration owners must provide real retained
authority and custody/fence guards; synthetic callbacks are not production authority.

## Boot identity evidence

`ProofSchema` is `fleet-runtime-proof/v3`. `ChallengeCommand` is
`fleet-runtime-proof-v3`, followed by exactly one space and a fresh 64-character
lowercase hexadecimal nonce. The proof is one bounded newline-terminated JSON
object containing:

- nonce, boot ID, installation incarnation, image/config digests;
- root source, UUID, ext4 filesystem type and read/write mount options;
- installed whole-disk identity and exact server-local SSH target address;
- evidence profile, `osID`, `osVersionID`, `architecture`, and `firmware`;
- explicit `networkQualified: false` (missing, null, or true is rejected).

`Network` and `RenderedFiles` no longer exist in `Proof`. Supplying either is an
unknown-field error. No routing, DNS, DHCP lease, link, rendered-file, or full-tree
integrity observation is performed. Matching the SSH target to an admitted
address does not qualify the network. `guestproof` observes root ancestry and
whole-disk type, OS labels, architecture, and UEFI presence. These are authenticated
software observations, not trusted measurements against a malicious root user.
`ImageDigest` remains installer-retained metadata; it does **not** measure the
running OS or prove the image's authenticity.

The verifier validates enrollment and exact canonical config, pins the enrolled
host key, and uses only the configured proof signer. Proof-key authentication
is **not proof of management access**. A separate management-signer test remains
pending and must not be inferred from boot evidence. No production gate is relaxed;
physical qualification, durable operation completion, and independent management
access remain outside this success result.

## Focused checks

```sh
go test ./internal/runtimeproofv2 ./internal/guestproof
go test -race ./internal/runtimeproofv2 ./internal/guestproof
go vet ./internal/runtimeproofv2 ./internal/guestproof
```

Tests cover strict decoding, old/mixed evidence rejection, profile pinning,
nonce/identity/root checks, mandatory false qualification, bounded observations,
concurrent durable enrollment, authority rejection, and pinned synthetic SSH.
They do not run images, VMs, infrastructure, or physical disks.

Optional installation disk preparation is bound into the config by
`diskPreparation`. `Expected.preparationEvidenceDigest` is derived from the exact
ordered completion set implied by that validated plan; `Config.Validate` rejects
an inconsistent expectation. Receipts with a plan must contain precisely those
per-target full-range overwrite/readback/flush assertions. A no-plan expectation
rejects preparation evidence. See the [installer boundary and limitations](../guestinstall/README.md#bounded-installation-disk-preparation).
