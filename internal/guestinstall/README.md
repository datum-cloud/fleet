# Go v3 guest installer (unqualified)

`cmd/fleet-install` ports the versioned v3 delivery and disk installation workflow
into one Go binary. The v3 delivery/enrollment endpoints remain **unregistered**
in the production manager. This package supplies no production authority and
has not been hardware-qualified. V1 and production RuntimeAdapter guards are
unchanged.

The implemented installation path is Debian amd64 UEFI only. `Installer.Install`
rejects BIOS and all other firmware values before artifact access, commands,
backend calls, or target creation. The v3 configuration also rejects BIOS.
The fixed GPT layout is unchanged: a 1 MiB reserved
BIOS-boot-type partition, a 512 MiB FAT32 ESP at partition 2, and an ext4 root at
partition 3. The reserved partition does not enable BIOS installation. GRUB uses
`x86_64-efi` with the removable path and no NVRAM writes. This describes the
bounded backend, not OS authenticity or an approved image catalog; neither labels
nor a matching artifact digest alone grants image-use authority.

## Installation backend boundary

Fleet owns authorization, artifact/disk guards, mount cleanup, configuration,
enrollment and independent proof. `InstallationActions` owns only fixed disk
preparation, extraction and bootloader mechanics. `Run` explicitly selects the
Debian-tools backend; a missing backend fails before effects and a failed stage
never falls back to another implementation. The backend receives no bootstrap
credentials or enrollment client, but remains trusted privileged code, not a
sandbox. The current implementation uses upstream distribution utilities, **not
Tinkerbell actions**: source review found the proposed unmodified `archive2disk`
replacement incompatible with rootfs metadata and integrity requirements.
See the [division of responsibility and pinned audit](../../docs/development/installation-actions.md).
HookOS is investigated separately; no Tinkerbell control plane is required.
This refactor requires rebuilt/requalified installer artifacts before use.

Build for the intended Linux guest, for example:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fleet-install ./cmd/fleet-install
go test ./internal/guestinstall ./cmd/fleet-install
```

Guest-only invocation is `fleet-install --bootstrap /run/fleet/bootstrap.json
--erase-disk`. Bootstrap JSON has exactly `origin`, `operationKey`, `token`, and
`caFile`, using the experimental v3 contract. Bootstrap and CA paths must be absolute,
root-owned regular files beneath real root-owned directories with no group/other
write permission; bootstrap must also be private. Document and CA reads are
bounded. The client verifies TLS with the supplied CA, disables proxies and
redirects, and delivers the bearer capability only to the exact HTTPS origin.
No token or server response is emitted in command diagnostics.

The guest checks configuration identity, Go-rendered network file digests,
Ed25519 keys, the artifact digest/archive, permanent NIC identities, and whole
disk mount/mapping/size state before partitioning. It authorizes execution once by fetching the admitted
document again and requiring exact equality, then rechecks the stable disk mapping and mount/mapping/size state
immediately before partitioning. These observations do not provide an exclusive
disk lock; the installer environment must prevent other storage writers.
Archive hard links, special files, duplicate members, link ancestors, preexisting
host keys and network policy are rejected. Only the controlled gzip tar image is
supported. Runtime network configuration is never repaired by deleting vendor
policy. Management keys retain normal root login; the separate proof key has
OpenSSH `restrict` and the forced command `/usr/local/libexec/fleet-runtime-proof`
with no arguments. The installed identity is `fleet-runtime-identity/v3`.

After bootloader installation, the guest requires sync, successful unmount and
disk flush before recording `installation: flushed-unmounted`. Full-tree manifests,
cache dropping and read-only remount verification are removed; this is not a
filesystem-integrity or readback claim. Only an exact durable v3 enrollment
acknowledgment permits final sync and poweroff. Any uncertainty is an error,
never a success or readiness claim. A failed run requires operation recovery;
there is no automatic retry of disk effects.

The tests use only temporary roots, synthetic archives, httptest TLS servers,
and injected command execution. They never partition, mount, power off, or
invoke disk tools on the developer host.

## Image wiring (not yet qualified)

The installer medium must build/copy this Linux binary and invoke it directly
from its service, replacing the v2 Python runner/callback. The target rootfs must
build/copy `cmd/fleet-runtime-proof` to `/usr/local/libexec/fleet-runtime-proof`.
No Python runtime or shell business logic is required by these Go binaries.
The additive [Go installer recipe](../../hack/runtime-install-delivery/GO.md)
and [Go rootfs recipe](../../hack/runtime-os-proof/GO.md) provide this wiring.
Static wiring tests are not image or guest qualification evidence.

Installer Linux tools: `ethtool`, `lsblk`, `blockdev`, `sfdisk`, `udevadm`,
`mkfs.vfat`, `mkfs.ext4`, `blkid`, `mount`, `umount`, `tar`, `chroot`, `sync`, and
`systemctl`. Target tools: `ssh-keygen`, `update-initramfs`, `grub-install`, and
`update-grub`, plus OpenSSH, systemd-networkd/resolved and the amd64 UEFI
bootloader packages. The installer does not drop the kernel's global caches.
The target image must have no `.network` or `.netdev` files in networkd search
paths and no pre-generated SSH host keys. These constraints need validation when
new image recipes are assembled; successful Go tests do not qualify an image.

## Bounded installation disk preparation

An optional `diskPreparation` plan is retained under `RuntimeV2` and in the
canonical runtime config. The validator requires exact equality, one `Install`
target matching the single logical `TargetDisks` destination and config by-id,
then at most one `EraseOnly` target. Each target pins logical name, role, whole
by-id, serial and/or WWN, model, exact capacity and the explicit
`zero-full-addressable-range-and-full-readback/v1` method. Duplicate identities
are invalid. Absence preserves the existing single-disk path and makes no
full-range erasure claim. This is installation authority, not DeviceWipe or
release/reuse authority.

The Go preparation engine preflights every listed disk before opening any for
writing. It compares exact identity, capacity, whole-device type, inactivity,
resolved path and kernel device identity, rejecting aliases. It checks mapping, handle identity and activity at disk open, before flush,
after flush before readback, and at completion. Each bounded write/read checks
local context cancellation and uses the retained handle, without remote calls
or disk inspection subprocesses;
partial writes, errors, cancellation and failed close return no completion.
Only the Install target is partitioned, using a guard before every formatting
command. EraseOnly is left without a partition table. Four unrelated Samsung
disks in synthetic tests receive no I/O: the engine never enumerates a write set.
Concurrent writers must be excluded by the qualified installer environment.

**Native execution remains unavailable for plans:** `PreparationDevices` is a
required injected, qualified backend; the CLI does not supply one and refuses a
plan before destructive effects. Implementing and qualifying Linux device-open,
handle identity, complete activity detection (including swap and holders), cache
flush/invalidation and exclusive writer behavior remains a prerequisite. An
unwired Linux backend now opens the observed block device with `O_EXCL` and
`O_NOFOLLOW`, checks handle major/minor identity and capacity, rejects visible
mounts/holders and any active swap, and uses checked `fsync` plus `BLKFLSBUF`.
Linux/amd64 cross-compilation and vet pass. The Linux/arm64 guest-installer suite ran
in an existing local container engine with a pinned cached Alpine image, no
network, no capabilities, a non-root user, read-only root and temporary-memory
filesystems. The native-backend tests cover synthetic kernel metadata,
cancellation and regular-file refusal only; the remaining suite uses injected
commands and mock devices. These tests do not access block devices or exercise
ioctls. No new VM or
image was built. This backend must not be treated as hardware-qualified. It
currently requires root-owned device nodes without group/world write permission;
ordinary group-writable device nodes are refused rather than chmodded by Fleet.

`O_EXCL` does not exclude every privileged raw writer. Observations cover the
installer's mount namespace, not a proof that other namespaces cannot mount the
disk. Device names and major/minor identifiers can be reused; filesystem-format
commands still reopen paths after preparation closes its handles. The installer
environment must exclude competing writers, namespace users and hotplug changes
through the entire operation. Kernel I/O and flush calls can stall after context
cancellation; they do not have a proven hard-stop bound. Cache invalidation does
not establish SSD firmware honesty or physical power-loss durability. These
limitations still block default wiring and physical execution. The
mock tests exercise the engine, not Linux hardware semantics. No real disk,
image, VM or production infrastructure was used to validate this path.

`Installer.AuthorizeExecution` runs exactly once after preflight and before disk
effects. Authorization is fixed for this admitted execution: later withdrawal of
source approval blocks future admissions, not the running installation. Formatting
guards check local disk identity/activity and cancellation only. There is no
periodic authorization refresh, lease or revocation window. The caller's context
still carries cancellation/deadline semantics; this does not extend operation
deadlines or permit replay, replacement executors or takeover. Blocking kernel
I/O still has no proven cancellation bound. Stage observations depend on the
installer environment excluding hotplug and competing writers throughout execution;
retained file descriptors alone do not qualify immutable hardware identity.

Server retention uses the separate `runtime-admissions-v3-fixed-authorization`
namespace, refuses re-retention of legacy v3 operations and retains downgrade
denial. There is no automatic migration or public API change. Server Current
checks retain operation/custody enforcement without invoking source approval;
`Registry.RuntimeV2Check` remains mandatory at admission.

Authenticated deadline propagation and proven prior-guest exclusion remain
enablement gates. Guest `Expected` does not carry the admitted deadline, so local
context cancellation does not itself propagate remote cancellation or server
deadlines. A server refusal cannot establish that a disconnected guest stopped.
Native wiring remains blocked by these integration gaps and the hardware and
environment qualification gaps above. Uncertain execution cannot permit takeover.

Completion evidence repeats each exact target and records full capacity for
both overwrite and readback, plus successful flush. The expected evidence digest
is derived from canonical config and checked in enrollment, preventing missing,
partial, mixed, extra or tampered evidence. This reports addressable-byte zeroing
before installation; it does not assert SSD spare/remapped-block sanitization,
installed filesystem readback, release cleaning, readiness or boot qualification.
Uncertain execution still requires recovery of the admitted operation, never
an automatic replay. Production source-use admission, custody fencing, enrollment and readiness
refusal gates remain required; this change does not complete their integration.

Focused mock checks:

```sh
go test ./internal/diskpreparation ./internal/guestinstall ./internal/runtimeproofv2 ./internal/runtimeinstallv2 ./internal/site/redfishwork ./internal/api/operations/v1alpha1
```
