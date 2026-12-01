# Minimal runtime composition

This remains the opt-in acceptance executable, not a production manager. Existing
emulator guards and default behavior are unchanged. Set `FLEET_SITE_PROVIDER=redfish`
and `FLEET_RUNTIME_POLICY` to an absolute owner-only JSON policy file to configure
the new composition. Unknown fields and incomplete bindings are rejected.

The policy contains `providerKubeconfig`, `networkKubeconfig`, `receiptDirectory`,
`verifierKeyFile`, `bootScope`, `bootSubnetID`, `baseRevision`, and `bindings`.
Paths are absolute; kubeconfigs and the SSH private key must be private regular
files. The receipt directory is private; its parent must already exist. Kubeconfigs
must authorize the precise provider and network reads; no read failures become an
empty reservation set. `baseRevision` is the canonical SHA-256 hex digest of the
DHCP base configuration. Only one isolated synchronized DHCP instance is supported.

Each binding contains:

- `namespace`, `allocation`, `allocationUID`, `device`, `deviceUID`, `machineUID`.
- `network: {namespace, name}`, `networkUID`, `interface`, `claimUID`.
- `attachment: {macAddress, switch, port}`, `scope`, `subnetID`.
- `installation: {namespace, name}`, `installationUID`.
- `targetDisk`, `disk` (a direct `/dev/disk/by-id/` whole disk), `firmware`
  (`bios` or `uefi`), `imageDigest`, `configDigest`.

These are trusted, explicitly approved identity/mapping pins, not customer input.
The scope/subnet mapping and the inventory-target-to-physical-disk mapping must
come from verified site policy; this executable does not discover them or infer
them from a receipt. The configured roster is authoritative until an explicit
future lifecycle implements withdrawal. Missing, releasing, replaced, or unreadable
members cause feed failure, preserving the synchronizer's last applied state.
Addresses are read from allocated NSO claim status, never supplied in policy.

`coordinator` and management phases install the typed runtime admission checker.
`dhcp-feed` composes the v2 boot/runtime feed from current API ownership and claims;
the consuming synchronizer must explicitly use protocol version 2 and the matching
base revision. The worker uses the same scoped boot configuration.

`runtime-enrollment -listen HOST:PORT -tls-cert CERT -tls-key KEY` exposes
`POST /runtime-enroll/<redfishwork.Key(boot.Operation)>` over TLS. Its bearer
credential is the live install boot token. Expected identity comes from the exact
assignment retained before installer effects, cross-checked against current API
custody, operation, device/installation incarnations and policy. A closed/expired
boot, stale fence or unavailable authority denies enrollment. The receipt is
durably stored before acknowledgement. Here `runtimeproof.Expected.OperationUID`
is the opaque fenced **site operation key**, not a Kubernetes metadata UID.

## Explicit blockers

The executable does **not** supply a physical `RuntimeNetworkOwner`. The adapter's
`Prepare` refuses before installer effects without one; no readback or transition
receipt is fabricated. A real network-owner backend must implement transition and
observation with exact operation/fence/claim/scope/subnet/MAC/address and backend
revision evidence. The configured adapter then uses the enrolled SSH host key,
explicit verifier signer and nonce-bound OS proof at the admitted runtime address.

The installer still needs authenticated delivery of its fixed enrollment config,
correct installed OS image and verifier authorized key. This code does not enable
fixture seed delivery or place credentials into public artifacts. Retained boot
claims also intentionally prevent the existing allocator readiness path from
publishing NetworkReady; verified runtime transition consumption by that path is
not implemented here. No staging run, claim release, HA, automatic reuse, or hard
lease-expiry mechanism is claimed by this composition.
