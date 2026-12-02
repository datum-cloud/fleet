# Go v3 target rootfs (unqualified)

Use [build-go.sh](build-go.sh) and [Containerfile.go-v2](Containerfile.go-v2) for the
new Go integration. Existing Python profiles remain
reference prototypes only. Pair this archive with the
[Go installer ISO](../runtime-install-delivery/GO.md), never the Python runner.

From the repository root, after image-build review:

```sh
sh hack/runtime-os-proof/build-go.sh /absolute/rootfs-output
```

The script builds static Linux/amd64 `cmd/fleet-runtime-proof` and a Linux archive
preflight checker for the Docker daemon's native amd64 or arm64 architecture,
using the repository Go toolchain. Only those binaries and the
recipe enter the isolated build context. The proof binary is installed at
`/usr/local/libexec/fleet-runtime-proof`, the exact no-argument forced command
used by the Go installer. It reads `SSH_ORIGINAL_COMMAND` and `SSH_CONNECTION`;
management login remains distinct from the restricted proof key. The image
contains no installer, private bootstrap, enrollment bearer, host key or
permanent Fleet service. No Python launcher or shell proof logic is included.

The Debian Bookworm target contains systemd/networkd/resolved, OpenSSH,
iproute2, ethtool, Debian kernel and generated initramfs, GRUB BIOS/amd64 UEFI
binaries, util-linux, e2fsprogs, dosfstools and CA certificates. It enables networkd,
resolved and SSH, but has no preinstalled `.network` or `.netdev` policy. Image
construction removes package defaults from the pristine image; guest installation
must continue to reject policy rather than remove it. SSH host keys and machine
identity are cleared during the build. Package versions are recorded at
`/etc/fleet-runtime-proof/packages.tsv`.

Output `rootfs-go.tar.gz` is a controlled gzip tar, not a raw disk image. Tar
uses `--hard-dereference` to expand Debian hard links into regular files, while
preserving usr-merge symlinks without traversing them. Volatile trees, container
mount files, and the checker are excluded. The recipe runs the actual
`guestinstall.PreflightArchive` through [check-go-rootfs](check-go-rootfs/main.go)
in a separate native `$BUILDPLATFORM` validation stage before exporting the
archive and `SHA256SUMS`. The artifacts stage copies only the validated output;
the checker is not included in the target rootfs. This avoids running a Go
validator under cross-architecture user-mode emulation without changing its
validation rules or claiming that the amd64 runtime binary has booted.
Hard links, special files,
duplicate members, symlink ancestors, preexisting host keys/network policy and
oversized expanded content therefore fail the build rather than weakening the
installer. The installer independently checks the admitted digest and archive.
Only already authorized immutable artifacts may be admitted; checksums are not
provenance or signing.

Build requires the Go module/toolchain, Docker Buildx, amd64 execution/emulation,
Debian repository access and sufficient builder and host backing-storage space.
The isolated `colima-fleet-acceptance-tcg` Docker context is the default;
`FLEET_DOCKER_CONTEXT` can select an explicitly authorized builder.
The base digest is pinned; package resolution is mutable, and build
reproducibility/attestation is not claimed. The December 1 recovery build and its
native archive preflight passed; see the [validation record](../runtime-install-delivery/GO-VALIDATION.md)
for the artifact identity and the separate failed emulated checks. Future
package-created symlinks, tar extensions, rootfs layout and package changes may
still trigger preflight failures. Do not remove a preflight constraint
to make the recipe pass without review. Checked flush/unmount, generated initramfs,
GRUB boot, actual systemd network behavior and nonce-bound SSH proof remain to be
validated through the controlled guest acceptance flow. Go compile/unit/static
checks and previous Python acceptance results do not qualify this image.
