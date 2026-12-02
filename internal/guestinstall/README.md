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
disk mount/mapping/size state before partitioning. It fetches the current admitted
document again and rechecks the stable disk mapping and mount/mapping/size state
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
