# Experimental guest boot identity witness v3

`guestproof` emits untrusted `fleet-runtime-proof/v3` evidence for the fixed
`debian12-amd64-uefi-boot/v1` profile. The historical `runtimeproofv2` package
name remains. V2 and mixed-version contracts are refused; there is no fallback.
Success establishes only bounded boot identity evidence, **not operation success,
production readiness, network correctness, or full-tree integrity**.

The binary remains `/usr/local/libexec/fleet-runtime-proof` (`CommandPath`). The
proof key must have `restrict,command="/usr/local/libexec/fleet-runtime-proof"`.
Management keys remain separate. The binary accepts no arguments; OpenSSH must
supply `SSH_ORIGINAL_COMMAND` exactly as `fleet-runtime-proof-v3 <nonce>`, where
the nonce is 64 lowercase hexadecimal characters, and `SSH_CONNECTION` with two
numeric addresses and two valid ports. The server-local address must be an
admitted address, and the remote verifier checks the exact target.

The installer retains canonical v3 config bytes without a newline at
`/etc/fleet-runtime-proof/config.json`, and `IdentitySchema`
(`fleet-runtime-identity/v3`) at `/etc/fleet-runtime-proof/identity.json`.
Identity retains root UUID, disk, installation incarnation, image digest, and
canonical config digest. Unknown, duplicate, case-aliased or mixed-version fields
are rejected. The config's explicit evidence profile is pinned by its digest.
Network compiler and rendered digest validation of configuration intent remain;
installed network configuration is not read back or observed.

Observations are limited to:

- `/etc/os-release`: exact ID `debian` and VERSION_ID `12`; at most 16384 bytes,
  at most 64 bytes for either value, no duplicate identity fields. Plain or simply
  quoted values are accepted; no shell evaluation or interpolation occurs.
- `/usr/bin/uname -m`: exactly `x86_64`.
- `/sys/firmware/efi`: required, with observation errors failing closed.
- `/usr/bin/findmnt`: one ext4 read/write root with enrolled UUID and device source.
- `/usr/bin/lsblk`: unambiguous parent resolving to the installed stable by-id disk,
  and parent TYPE exactly `disk` (not a partition, mapper, or array).
- `/proc/sys/kernel/random/boot_id`: a valid boot UUID.

The proof retains the nonce, boot ID, identity, root filesystem, installed disk,
and local SSH address, and adds profile, OS ID/version, architecture, firmware,
and explicit `networkQualified: false`. It contains neither `network` nor
`renderedFiles`. There are no link, route, resolver, lease, network-file or
full-tree observers. Missing or ambiguous required observations fail without a
proof. Files, commands, and proof are bounded at 262144 bytes; commands have a
three-second timeout and require the caller's bounded context.

`ImageDigest` is installer-retained metadata, not a measured OS digest. OS labels
can be altered by root. This is software observation, not hardware attestation.
The remote verifier must validate fresh nonce, canonical admitted config, durable
enrollment, and the enrolled SSH host key independently. The proof signer does
not prove management-key access: a separate management-signer test remains pending.

Tests inject observations and never run host commands or touch disks:

```sh
go test -race ./internal/guestproof ./internal/runtimeproofv2
go vet ./internal/guestproof ./internal/runtimeproofv2
```

The v1 path remains unchanged. Integration, actual disk boot, reboot, physical
qualification and all production-readiness gates remain outside this package.
