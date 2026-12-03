# Go v3 installer integration (unqualified)

The new integration path uses [Containerfile.go-v2](Containerfile.go-v2) and
[build-iso-go.sh](build-iso-go.sh), paired with the
[Go target rootfs](../runtime-os-proof/GO.md). The old `Containerfile`,
Python runners, and their build/proof scripts are reference
prototypes only; they are not dependencies or qualification evidence for this
Go path. No manager endpoint or production authority is enabled by these recipes.

The guest uses an explicit [installation action boundary](../../docs/development/installation-actions.md).
Fleet retains authorization and proof; the current backend uses Debian utilities
for partitioning, extraction and bootloader installation. No Tinkerbell control
plane or action executable is packaged. Unmodified `archive2disk` failed source
review for this rootfs contract; HookOS is a separate feasibility investigation.

From the repository root, after image-build review:

```sh
sh hack/runtime-install-delivery/build-iso-go.sh /absolute/installer-output
```

The build script compiles Linux/amd64 static `cmd/fleet-install` and
`cmd/fleet-bootstrap` with the repository Go toolchain, then sends only those
binaries and four public image configuration files plus the recipe to Buildx.
The isolated `colima-fleet-acceptance-tcg` Docker context is used by default;
`FLEET_DOCKER_CONTEXT` can select an explicitly authorized builder. Docker Buildx,
amd64 execution/emulation, signed Debian
package repositories, network access and several GiB of build capacity are
required. The Go module dependency graph and Go toolchain must be available.
No Python runner, generated Python callback, Python image-build helper, or shell
installation logic participates. Shell and Debian maintainer scripts remain
normal build/OS plumbing. The base OCI digest is pinned; Go toolchain/package
repositories and resulting image bytes are not claimed reproducible.

Outputs: `fleet-installer-go-amd64.iso`, `vmlinuz`, `initrd`,
`filesystem.squashfs`, `packages.tsv`, and `SHA256SUMS`. The three public live
boot files are exported directly from the same image tree as the ISO, without
the legacy Python extraction helper. They contain no private bootstrap medium.
Use the [offline public PXE bundle preparer](prepare-pxe/README.md) to verify all
five exported files against a separately pinned full manifest and derive the
three-file public bundle with its own digest. Preparation does not approve or
publish the bundle, configure a server, or authorize installation.
Checksums bind the exported bytes but do not authenticate PXE transport. The ISO is
credential-free and reusable, with locked root and no login console enabled by
the recipe. It is an experimental Debian Bookworm live UEFI installer using
systemd, udev, live-boot, initramfs-tools, a Debian kernel, networkd/resolved,
iproute2, ethtool, util-linux/fdisk, e2fsprogs, dosfstools, GNU tar and GRUB.
Squashfs-tools, xorriso and mtools assemble the ISO. The target rootfs supplies
OpenSSH/ssh-keygen, update-initramfs, grub-install and update-grub for chroot use.
The installer requires enough RAM-backed `/run` for the admitted archive (up to
8 GiB), extraction and working state. The v3 installer does not drop caches or
claim full-tree readback; its completion assertion requires successful flush and
unmount.

The service invokes `/usr/local/libexec/fleet-bootstrap load` once, then directly
executes `/usr/local/libexec/fleet-install --bootstrap
/run/fleet-bootstrap/bootstrap.json --erase-disk`. It never retries failed disk
effects. It retains the original disposable-UEFI gate and installer-only DHCP
network configuration. That DHCP profile is not an admitted runtime topology.
No permanent guest agent or callback shell is installed in the target rootfs.

The installer never recursively deletes its work directory. Nonempty work
directories and possible mounts are preserved on exit, including unmount failure
or ambiguous mount-command completion. Every attempted mount is included in
best-effort unmount cleanup. A failed installation is not safe to retry merely
because the process exited; cleanup uncertainty requires inspection/recovery.

## Private bootstrap is a separate delivery channel

The public ISO contains no origin, operation identity, bearer or site CA. A
separately authenticated confidential boot/bootstrap integration must supply a
read-only private optical medium from the actual admitted boot record. Hardware
Redfish delivery is not implemented or qualified here. Do not put this medium,
its input JSON or bearer in public artifact storage, logs or a kernel command
line. A private CD is not itself cryptographic admission; the TLS delivery and
current-operation checks remain required. No HTTP/PXE fallback is provided.

The wire format remains exactly the original format: 65,536 bytes, the 17-byte
magic (`FLEET-CONFIG-v1` plus two NUL bytes), a big-endian uint32 JSON length, JSON, and
zero padding. JSON has exactly four string fields: `origin`, `operationKey`,
`token`, `caPEM`. The loader rejects duplicate/unknown keys, invalid HTTPS origin,
operation/token syntax, malformed CA, oversized/truncated frames and nonzero
padding. Existing privately generated frames remain readable; JSON key order
and whitespace are not identity constraints.

To pack an already authorized private document without Python (host-side file
operation only):

```sh
go build -o /absolute/private-tools/fleet-bootstrap ./cmd/fleet-bootstrap
/absolute/private-tools/fleet-bootstrap pack /absolute/private/input.json /absolute/private/bootstrap.img
```

Input must be a private regular non-symlink file owned by the invoking user;
output must not exist and is created mode 0600. Keep both in a trusted private
directory. The loader scans only `/sys/class/block/sr[0-9]+` with SCSI device type
5, bounded to 4,096 entries. It supports the two-CD layout (public boot ISO plus
one private medium) without assuming which is `sr0`. Exactly one matching
candidate is required. A size or magic match selects a candidate; acceptance
requires both the exact size and validated frame, root-owned non-writable block
device metadata, and kernel read-only status. The Go ISO's udev rule makes optical
device nodes mode 0600 instead of Debian's usual group-writable CD nodes.
It reads bounded bytes from the same no-follow descriptor and rechecks device
size/read-only status before use; no arbitrary disk or mounted filesystem is
accepted. This cannot authenticate a malicious hypervisor or media substitution
by an actor controlling the trusted boot environment.

It stages fresh root-owned `/run/fleet-bootstrap` (0700), with `ca.pem` and
`bootstrap.json` (0600), below real root-owned non-writable parents. Existing
staging state is refused. Errors print only a fixed secret-free failure message.
Failure does not signal completion, power off, or readiness. Recovery/retry needs
operation reconciliation and a fresh trusted environment; private state is
volatile and is not automatically reused.

## Validation and remaining work

```sh
go test ./internal/guestbootstrap ./cmd/fleet-bootstrap ./hack/runtime-install-delivery ./hack/runtime-os-proof/check-go-rootfs
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/fleet-bootstrap ./cmd/fleet-install ./cmd/fleet-runtime-proof ./hack/runtime-os-proof/check-go-rootfs
sh -n hack/runtime-install-delivery/build-iso-go.sh hack/runtime-os-proof/build-go.sh
```

Unit tests use synthetic certificates/frames and injected optical readers. They
exercise the original frame, malformed/duplicate input, two-CD discovery,
missing/ambiguous media, read-only/size changes, truncated reads, private-file
permissions and refusal to overwrite. Static tests check recipe/startup wiring.
These tests do not mount media, partition disks, contact a live service or boot a
VM. Linux ioctl compilation is not evidence of actual virtual-media behavior.

Both Go images now build, and a diskless UEFI PXE smoke reaches Debian and
rejects missing private bootstrap. See the [validation record](GO-VALIDATION.md)
for hashes, exact scope, and the separately failed user-mode emulation checks.
Outstanding: actual private optical size/read-only behavior and udev permissions,
secure confidential medium delivery,
Go preflight against the assembled rootfs, checked flush/unmount, authenticated
enrollment, UEFI/Secure Boot qualification, and runtime network/proof acceptance.
The recipe and guest installer accept UEFI only; BIOS installation is unsupported.
Earlier Python proof results do not qualify this Go integration.
