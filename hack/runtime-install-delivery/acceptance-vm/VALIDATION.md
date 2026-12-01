# Disposable Go execution evidence — December 1, 2026

These are synthetic local VM observations, not Fleet API admission or SRV3/DFW3
hardware qualification. No hardware, switch, DHCP service, provider or live
infrastructure was changed. Only this harness's disposable process groups and
artifacts were created/stopped; no unrelated resources were cleaned up.

Post-run adversarial review found that the historical cleanup receipts checked
the direct child, not absence of surviving process-group members. Their stored
values are preserved below, but are not independent descendant-cleanup proof.
The corrected executor verifies group absence after reaping the leader and leaves
cleanup unknown if members survive; it never signals a potentially reused group
ID. Capacity accounting now also includes four duplicate boot-file copies.
These host-side corrections have regression tests but have not been exercised in
a new VM run; attempt d does not qualify them.

## Execution implementation

The opt-in executor now connects real restricted QEMU/PXE, public HTTP, private
TLS authority, exact durable receipt checks, QMP guest shutdown, a separate
disk-only process and enrolled-host-key SSH runtime proof. It preserves the
production boundary: no Fleet APIs or production delivery authority are wired.

Validation commands:

```sh
GOCACHE=/private/tmp/fleet-acceptance-go-cache go test -race ./hack/runtime-install-delivery/acceptance-vm/... -count=1 -timeout=60s
GOCACHE=/private/tmp/fleet-acceptance-go-cache go vet ./hack/runtime-install-delivery/acceptance-vm/...
```

Tests pass for planning/lifecycle boundaries, staged-byte digest mismatches,
QMP negotiation before resume, exact guest-shutdown event capture, disk-only
argument isolation, actual loopback SSH host-key/nonce rejection, and repeated
owned-process cancellation/reaping. Tests do not launch QEMU.

## Attempt a: recovered installer, IPv6 Disabled fixture

Evidence: `/private/tmp/fav-20261201a`.

- Used the original recovered image, before the subsequent late-disk-guard fix.
- PXE boot reached the Go installer through public TFTP/HTTP and the private
  optical/TLS channel. Console showed disposable `vda` partitioning and ext4.
- A durable, identity-matched v2 receipt reported readback verified; this is an
  **installer assertion**, not independent physical-disk readback.
- QMP recorded `SHUTDOWN` with `guest:true`, `reason:"guest-shutdown"`; no guest
  reset was accepted. Guest console reached poweroff at approximately 214.8 s.
- A separate disk-only process loaded installed GRUB/kernel/initrd; its SSH
  service answered. No authenticated runtime proof was accepted.
- After more than four minutes without an accepted proof, only this attempt was
  cancelled. Its persisted result records `cleanupComplete:false`, so cleanup
  remains **unknown**. A later absence of its processes is a separate observation,
  not a rewritten success receipt.

This attempt exposed that the initial adapter retried post-authentication proof
failures. The adapter now makes such failures terminal, never reuses that nonce
after a failed proof command, and collects bounded read-only diagnostics using
the distinct synthetic management key and the enrolled SSH host-key pin.

## Attempt b: late-disk-guard installer, IPv6 Disabled fixture

Evidence: `/private/tmp/fav-20261201b`.

The full updated-image installation again completed authenticated enrollment,
installer-reported readback and QMP guest shutdown (approximately 199.8 s guest
uptime), then started a separate disk-only process. The authenticated runtime
proof was rejected. The final result retains `outcome:"unknown"`,
`runtimeProofVerified:false`, `diskBootVerified:false`, `networkQualified:false`
and `cleanupComplete:true`.

Pinned management diagnostics independently observed, within this disposable VM:

- Root `/dev/vda3`, ext4, `rw,relatime`, UUID
  `5e709a73-4319-4dc4-897e-36ccbcb67894`.
- NIC `enp0s2`, MAC `52:54:00:12:34:56`, static `10.0.2.15/24`, no IPv6 address
  on that NIC and no default routes.
- Kernel IPv6 local multicast route `ff00::/8`, metric 256, on `enp0s2` despite
  this fixture's requested IPv6 `Mode:"Disabled"`/`LinkLocal:"Disabled"`.

The observed multicast tuple conflicts with the Disabled policy: the guest
verifier only admits it when IPv6 Mode is Enabled. The renderer's link-local/RA
suppression is not kernel IPv6 disablement. This mismatch was reported to the
parent for shared-package coordination; this directory does not weaken the
verifier or modify that renderer. The failure is retained as policy evidence.

## Attempt c: accurately declared IPv6 kernel policy

Evidence destination: `/private/tmp/fav-20261201c`.

Uses the same updated payload with IPv6 Mode Enabled, link-local Disabled, no
assigned IPv6 addresses, no SLAAC/RA and no routes/DNS. This explicitly permits
the kernel-local multicast route without claiming IPv6 connectivity. The run is
bounded to 900 seconds. At launch the capacity record retained 204,276,121,600
available bytes, an 8 GiB disk, 518,557,300 staged bytes and a 4 GiB reserve.

The final result verifies bootstrap acceptance, installer-reported readback,
enrollment, QMP guest shutdown, a separate disk-only boot and fresh authenticated
runtime proof. Cleanup is complete; network qualification remains false. The
guest shut down at approximately 208.94 seconds. Runtime proof identifies root
`/dev/vda3`, ext4 `rw,relatime`, UUID
`8a8508f4-5ff0-493d-b0ee-bbec2f64dacd`, and boot ID
`18208c2f-5c77-4d4f-bbb3-8f2499538bb9`. The retained challenge matches the proof;
the enrolled host-key pin and dedicated proof key were checked. This qualifies
only the pinned old binaries below, not the subsequent IPv6-policy rebuild.

## Cleanup regression and compiled fixture

An intermittent cancellation test exposed concurrent group SIGKILL calls from
`exec.CommandContext` cancellation and explicit cleanup, producing EPERM on
Darwin. Both paths now share a single `sync.Once` signal operation and check
the owned process status first; cleanup still requires reaping and never ignores
an unexpected signal error. The existing cancellation regression passed 100
race-enabled repetitions (2,000 process starts/cancellations) after the change.
Attempt a's persisted cleanup-unknown receipt is unchanged.

The next fixture uses `hostnetwork.Compile` with synthetic network, inventory
and assignment identities instead of directly constructing resolved output.
Its resolved network and rendered-file digest records compare byte-for-byte
equal to attempt c after canonical JSON sorting. This establishes supported
output equivalence, not equivalence of rebuilt binaries.

## Attempt d: both rebuilt IPv6-policy images

Evidence destination: `/private/tmp/fav-20261201d`. This fresh 900-second run
uses the compiler-backed synthetic fixture and both completed IPv6-policy
image exports. The capacity record retains 213,144,158,208 available bytes,
an 8 GiB disk, 518,556,120 staged bytes and a 4 GiB reserve.

The firmware, PXE loader, kernel and initrd hashes remain those in the table
below. Changed payloads and the rebuilt host executables are:

| Role | SHA-256 |
| --- | --- |
| liveFilesystem | `e839920ab1ae911efef48549eea18c6e9bde3c429a9257d494e693aed4ff0a82` |
| rootfs | `2b56b5976342dd50a4c5099e2071adec3b42ed0eacfce371051400f7f35b0484` |
| disposable-preflight-policy | `cc32bbe08210aa66f85a8e9915b66bcd805a575965b63c132a077830daa7fc56` |
| acceptance-server-policy | `8b27690b8f7bb23119ea6018450456c0f0d4817f8e7a10b343082d60748c46cc` |

The source directories are `/private/tmp/fleet-go-installer-20261201-ipv6-policy`
and `/private/tmp/fleet-go-rootfs-20261201-ipv6-policy`; executables and invocation
config are retained in `/private/tmp/fav-tools-20261201a`. The unused ISO is not
installation evidence.

The CLI exited successfully. Persisted evidence verifies bootstrap acceptance,
installer-reported readback, authenticated enrollment, guest-originated shutdown,
separate disk-only boot and fresh authenticated runtime proof. Network
qualification remains false. QMP recorded `guest:true, reason:"guest-shutdown"`;
the console reached poweroff at 200.956 seconds. The disk-only command has no
optical medium, TFTP, guest forwarding or NIC boot ROM.

The verified runtime proof identifies:

- Root `/dev/vda3`, ext4 `rw,relatime`, UUID
  `19ff6439-4e17-4cfc-952a-a45aaf031097` matching the enrolled receipt.
- Boot ID `d243b0e8-1eb4-4815-b510-2b325879da2a` and installed disk
  `/dev/disk/by-id/virtio-fleet-205d7d86ab78`.
- Fresh challenge
  `205d7d86ab78152cafd9a258daeeed19aefde4b5e78b71b540abbb3f654441cc`.
- Config digest
  `sha256:a9f9ac6f867c871aa7fca5afa655e9c7bc0e2124e334d27ddd40941e116241df`
  and the updated rootfs digest in the table above.
- Local connection address `10.0.2.15`, reached only through loopback forwarding.

All four cleanup records report success: install process/QMP, disk-boot
process/QMP, authority process and public HTTP listener. A subsequent process
listing contained no owned QEMU, authority or executor process. These are d's
cleanup observations; they do not amend a's unknown cleanup result.

Persisted `result.json` SHA-256 is
`3291642b08cde47a31cdc2df76a707d1518ebff5f4f74b3a9720d1e0066fd943`;
`vm/runtime-proof.json` SHA-256 is
`f69c305c34d75bac9d51db1fa9a5f860ef348c9e6f703c03a2d37d78648e7907`.
This is disposable installation and runtime evidence, never independent physical
disk readback or Fleet API hardware qualification.

## Updated artifact identities

Attempts b/c use the public installer exports in
`/private/tmp/fleet-go-installer-20261201-disk-guard`, the unchanged recovered
rootfs and the existing OVMF/PXE outputs. SHA-256 values:

| Role | SHA-256 |
| --- | --- |
| firmwareCode | `d9b568def24088c92f34b5479e0ed7e44d0a4d4cea8a0f5716719180bba48106` |
| firmwareVariables (initial) | `6ed987af3a3c155be71665f510eae3e007eda9b8b94afd59d45e91c4a11565cc` |
| pxeLoader | `e4b92872d8f3a80408cabf15465242fe7adda13fc5066fa903a4bc9f4b302142` |
| kernel | `85667e6c72245133bd7e3e80bac7d16b26fda15c0a3c68faa4b713850ea526cd` |
| initrd | `dfc81d1897b0ec7e156938f381cb9c77843b2f74026642caadb560a88f997dad` |
| liveFilesystem | `5e30435d4bd36ea994ee9b7c39073dbea9b3299b123328c23ecf74fb9286cb94` |
| rootfs | `fc5b42ae06cb2127e135f670590d6e9d809e9f4cb551a666deac7ae2b0d319cc` |

Each attempt generates its own private authority, medium, operation, disk serial
and challenge; these are not reused. Do not publish the authority directories or
private optical data. No ISO is attached: installation uses the pinned public
PXE exports, not the separately built ISO.

## Limits

Even a successful synthetic runtime proof cannot qualify actual Fleet API
custody, hardware media delivery, physical disk durability, reboot reliability,
dual-stack site reachability, VLANs, negotiated LACP, gateways, DNS or management
policy. A subsequently changed admission/renderer/guest binary is not tested by
an earlier run; compare exact output bytes or rebuild/rerun as appropriate.
