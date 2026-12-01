# Go image recovery validation — December 1, 2026

This records local evidence only. It does not authorize a production transport,
rollout, merge, srv3 operation, or hardware installation. The implementation
checkout remains based on `5b31e14adcf560b16fb53a8177429ec3a38cc0ba`, with the
preexisting dirty work preserved.

The historical VM cleanup receipts are not proof that all descendants exited:
adversarial review found a leader-only cleanup check. The acceptance executor now
checks process-group absence and accounts for duplicate boot-file disk usage.
These later host-side fixes have not been VM-qualified; retained attempt-d
receipts are unchanged. See [acceptance limitations](acceptance-vm/VALIDATION.md).

A later P1 guest review also removed recursive work-directory deletion, which
could traverse surviving target/bind mounts after unmount failure. Regression
coverage injects failed unmounts and ambiguous mount completion without real
mounts. The recorded installer images predate this fix and must be rebuilt and
requalified before further installation use; historical success is not signoff
for their failure paths.

## Verified

- Host race tests pass for `guestbootstrap`, `guestinstall`, `guestproof`,
  `networkd`, `closedjson`, `runtimeproofv2`, and the Go image wiring tests.
- All three guest-package test binaries pass on native Linux/arm64 as root in
  a disposable, network-disabled container. They use temporary fixtures and
  injected disk/observation commands, not a real installation.
- The amd64 rootfs builds successfully in `colima-fleet-acceptance-tcg`. Its
  unchanged Go archive preflight passes in a native build-platform stage before
  artifact export. The checker is not shipped inside the target image.
- The rootfs SHA-256 is
  `fc5b42ae06cb2127e135f670590d6e9d809e9f4cb551a666deac7ae2b0d319cc`.
  The artifact is `/private/tmp/fleet-go-rootfs-20261201-recovered/rootfs-go.tar.gz`;
  its build log is `/private/tmp/fleet-go-rootfs-20261201-native-check.log`.
- The Go installer ISO and its three public PXE files build and pass exported
  checksum verification. ISO SHA-256:
  `e145923fe1a43c6e79984190333f4d0bc97aa4016ce14b484f91fdb826d8731e`.
  Outputs are in `/private/tmp/fleet-go-installer-20261201-recovered` and the log
  is `/private/tmp/fleet-go-installer-20261201-recovered.log`.
- A disposable full-system x86-64 UEFI VM boots these Go image files via PXE,
  reaches Debian, and executes the Go bootstrap loader. With neither a private
  medium nor a target disk attached, the loader reports
  `private installer bootstrap failed; no success acknowledged` and systemd
  reports failure of the installer service. The harness then terminates its own
  VM. This is negative bootstrap evidence, not an installation or guest-poweroff
  success. No bootstrap secret or disk-erasure target was supplied.

PXE smoke evidence, console, packet capture and exact QEMU arguments are in
`/private/tmp/fleet-go-pxe-smoke-20261201-recovered`. The Go-only local harness is
`/private/tmp/fleet-pxe-go-smoke-20261201.go`. Unlike the reproduced user-mode
failures, this full-system boot successfully executes the amd64 bootstrap binary;
it does not exercise installer TLS or the runtime-proof binary.

## Failed checks retained

The same Linux/amd64 test binaries under the builder's `qemu-x86_64` user-mode
interpreter fail in installer TLS delivery: one run faults inside certificate
parsing, and another with asynchronous preemption disabled panics compiling a
short regular expression. The initial amd64 archive checker also crashes in
that execution environment. These observations suggest an emulation/runtime
interaction, but do not establish its root cause or validate full-system x86
execution. No runtime environment override is shipped as a workaround.

Local failure evidence:

- `/private/tmp/fleet-go-linux-recovered-tests.log`
- `/private/tmp/fleet-go-linux-recovered-noasync-tests.log`
- `/private/tmp/fleet-go-rootfs-20261201-recovered.log`

Native Linux test evidence:
`/private/tmp/fleet-go-linux-arm64-recovered-tests.log`.

## Qualification still required

Successful image construction and unit tests do not prove authenticated v2
installation, durable disk readback/enrollment, disk boot, dual-stack runtime
connectivity, bond/LACP and VLAN behavior, routes, DNS, or nonce-bound SSH proof.
The retained Python/v1 PXE fixture is not a v2 acceptance harness and must not be
used to claim those properties. Production v2 delivery/custody remains unwired.

The host had approximately 3.4 GiB free after both exports; builder-internal free
space does not remove host backing-storage constraints. Preserve earlier evidence
and shared caches rather than deleting them to force a test through.

## Disk-guard installer rebuild, December 1, 2026

The guest installer now repeats whole-disk mount/mapping and size checks after
authority and by-id revalidation, immediately before partitioning. Tests cover
a disk becoming mounted, acquiring an active mapping, or shrinking after the
initial preflight. The effect-boundary test passed ten race-enabled repetitions;
`go vet ./internal/guestinstall` also passed with the isolated cache
`/private/tmp/fleet-acceptance-go-cache`. These checks do not lock the disk against
concurrent storage writers.

The updated installer was built successfully in `colima-fleet-acceptance-tcg`:

- Outputs: `/private/tmp/fleet-go-installer-20261201-disk-guard/`
- Build log: `/private/tmp/fleet-go-installer-20261201-disk-guard.log`
- ISO SHA-256: `351364947db9e2b44a5a20d2e3fdc3d92bfb4671ad5d685d41e34ec938ce6e16`
- Squashfs SHA-256: `5e30435d4bd36ea994ee9b7c39073dbea9b3299b123328c23ecf74fb9286cb94`

All five exported checksums passed independent verification. Kernel and initrd
digests are unchanged from the earlier recovered image; the runtime rootfs was
not changed or rebuilt. This records image construction only, not a boot or
installation with the updated payload. Earlier runs using the recovered
installer cannot qualify the new disk guard. Host free space was approximately
140 GiB before this build; the earlier low-space observation is historical.

## Explicit IPv6-policy rebuild, December 1, 2026

The static renderer now refuses `Mode=Disabled`: disabling RA and link-local
addressing alone does not disable kernel IPv6. The compiler supports explicit
Enabled policy without static IPv6 addresses, with RA/DHCP/SLAAC disabled and
either link-local policy. It does not infer IPv6 routes for that addressless
family. Omitted IPv6 still means Disabled and is refused by this renderer.
Supported rendered bytes and the renderer version are unchanged; the compiled
guest binaries have changed and require fresh image qualification.

Race-enabled tests passed for `hostnetwork`, `networkd`, `runtimeproofv2`,
`guestinstall` and `guestproof`; vet passed for the first three packages.
Both images rebuilt successfully using the isolated Docker context. All six
exported checksum entries passed independent `shasum -a 256 -c` verification:

- Rootfs: `/private/tmp/fleet-go-rootfs-20261201-ipv6-policy/rootfs-go.tar.gz`
- Rootfs SHA-256: `2b56b5976342dd50a4c5099e2071adec3b42ed0eacfce371051400f7f35b0484`
- Installer output: `/private/tmp/fleet-go-installer-20261201-ipv6-policy/`
- ISO SHA-256: `c68ca48b525af831b2bddd85e69c1df240f1dc5d4a2912a6117803d1c57fd58b`
- Squashfs SHA-256: `e839920ab1ae911efef48549eea18c6e9bde3c429a9257d494e693aed4ff0a82`
- Kernel SHA-256: `85667e6c72245133bd7e3e80bac7d16b26fda15c0a3c68faa4b713850ea526cd`
- Initrd SHA-256: `dfc81d1897b0ec7e156938f381cb9c77843b2f74026642caadb560a88f997dad`
- Package manifest SHA-256: `98a49323ea33dd857aeb177a9785bc3994c6ab15ef87c7d6d70a3cb00c794ee4`

Build logs are `/private/tmp/fleet-go-rootfs-20261201-ipv6-policy.log` and
`/private/tmp/fleet-go-installer-20261201-ipv6-policy.log`. Both builds reported
the existing constant-platform Dockerfile lint warning, not a build failure.
This section records construction and host-side tests, not a successful boot
with these new artifacts. Earlier VM receipts must retain their original image
digests; they cannot qualify the rebuilt binaries or physical DFW3 hardware.

## Disposable attempt c: installed-disk proof

The parent independently inspected `/private/tmp/fav-20261201c/result.json`,
the install/disk-boot observations, `vm/runtime-proof.json`, the recorded
disk-boot command and cleanup receipts. This attempt used the disk-guard
installer and recovered rootfs (`fc5b42ae…19cc`), not the IPv6-policy rebuild.

The retained evidence records authenticated enrollment, installer-reported
readback, guest shutdown, separate disk-only boot and accepted fresh-nonce
runtime proof. The proof names ext4 root `/dev/vda3`, UUID
`8a8508f4-5ff0-493d-b0ee-bbec2f64dacd`, installed virtio disk identity and exact
image/config digests. The disk-boot command attaches no optical media, kernel,
initrd or TFTP service and disables the NIC boot ROM. Cleanup receipts report
both owned QEMU processes reaped, QMP connections closed, the authority process
reaped and the public listener closed.

This is an isolated synthetic-authority preflight, not installation through the
production Fleet API. The configuration has only `10.0.2.15/24`, no configured
routes or DNS, and explicitly Enabled IPv6 with link-local disabled. QEMU uses
restricted user networking and a loopback SSH forward. The result explicitly
retains `networkQualified=false`: it does not qualify dual-stack reachability,
LACP/bonds/VLANs, routed connectivity, DNS or physical DFW3 boot delivery.
Readback remains an installer assertion, not independent physical disk access.

Earlier attempts remain intact: attempt a reports unknown runtime proof and
`cleanupComplete=false`; attempt b reports failed runtime proof from the IPv6
Disabled-policy mismatch and `cleanupComplete=true`. Neither is rewritten by
the successful c attempt. A broad acceptance-package test subsequently found
an intermittent owned-process cancellation failure; that harness regression
must be fixed and retested independently of the recorded c cleanup success.

After the owned-process stop/cancellation fix, the parent reran
`go test ./hack/runtime-install-delivery/... ./config/site/physical -count=1`
with the shared acceptance cache; all tested packages passed. This resolves the
observed package-suite failure, without rewriting any earlier cleanup receipt.

## Disposable attempt d: rebuilt images verified

The parent independently inspected `/private/tmp/fav-20261201d/result.json`,
`vm/runtime-proof.json`, the recorded disk-only QEMU command and all four cleanup
receipts. Attempt d used both IPv6-policy rebuilds and a compiler-backed fixture.
The result records bootstrap, installer-reported readback, durable enrollment,
guest shutdown, installed-disk boot and authenticated runtime proof as verified,
with `cleanupComplete=true` and `networkQualified=false`.

- Result SHA-256: `3291642b08cde47a31cdc2df76a707d1518ebff5f4f74b3a9720d1e0066fd943`
- Proof SHA-256: `f69c305c34d75bac9d51db1fa9a5f860ef348c9e6f703c03a2d37d78648e7907`
- Image digest: `sha256:2b56b5976342dd50a4c5099e2071adec3b42ed0eacfce371051400f7f35b0484`
- Config digest: `sha256:a9f9ac6f867c871aa7fca5afa655e9c7bc0e2124e334d27ddd40941e116241df`
- Boot ID: `d243b0e8-1eb4-4815-b510-2b325879da2a`
- Root UUID: `19ff6439-4e17-4cfc-952a-a45aaf031097`

The authenticated proof identifies `/dev/vda3` as writable ext4 on the retained
virtio disk. The separate disk-boot process has no optical media, direct kernel
or initrd, TFTP service or NIC boot ROM. It retains a loopback host-to-guest SSH
forward for proof collection. The install/disk processes and QMP connections,
authority process and public listener each have successful cleanup receipts.

This closes the rebuilt-image disposable boot check, not the thread's SRV3 goal.
The synthetic authority, single IPv4 address and restricted QEMU network do not
qualify production Fleet source approval, physical boot delivery, authenticated
firmware execution, dual-stack networking, bonds/VLANs/LACP, routing or DNS.
No SRV3 disk or BMC setting was changed by this attempt.
