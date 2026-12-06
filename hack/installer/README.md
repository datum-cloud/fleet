# HTTPS OS installer

The installer is what a server runs after it HTTPS-boots for a staff
`DeviceInstallation`. It writes one pinned Debian 12 image to the one NVMe
disk the install names, and the install succeeds only when that Debian
reports its first boot. The contract it implements is
[docs/development/https-install-contract.md](../../docs/development/https-install-contract.md).

## The pinned OS

[`build/installer/debian-image.pin`](../../build/installer/debian-image.pin)
records the image an install names in its `os` download:

| Field | Value |
|---|---|
| Image | `debian-12-generic-amd64-20261130-2678.raw`, the official `generic` image (`genericcloud` lacks physical NIC drivers) |
| URL | `https://cloud.debian.org/images/cloud/bookworm/20261130-2678/debian-12-generic-amd64-20261130-2678.raw` |
| Size | 3221225472 bytes (3 GiB) |
| sha256 | `9f2f31e0e9db934a7dc89b182ea93e949f72146d0432454c00b8f6f4cd55b738` |
| sha512 | equal to Debian's published `SHA512SUMS` entry |

The `DeviceInstallation` download reference is the pin's `reference` line:

```
https://cloud.debian.org/images/cloud/bookworm/20261130-2678/debian-12-generic-amd64-20261130-2678.raw@sha256:9f2f31e0e9db934a7dc89b182ea93e949f72146d0432454c00b8f6f4cd55b738
```

Debian publishes only sha512, so `pin-debian-image` streams the whole image
once, computes both digests without storing it, and fails unless the sha512
equals Debian's. `pin-debian-image --check` re-reads Debian's
`SHA512SUMS` and the image size without downloading the image.

```sh
hack/installer/pin-debian-image 20261130-2678   # re-pin; writes the pin file
hack/installer/pin-debian-image --check         # confirm Debian still publishes it
```

## The installer artifacts

The `fleet-boot-https` image carries the installer under `/boot/installer/`:

| File | What |
|---|---|
| `vmlinuz` | The Debian bookworm `linux-image-amd64` kernel, an EFI stub iPXE boots |
| `installer.cpio.gz` | The initramfs: a small Debian root with the kernel's modules (graphics, sound, media, wireless and Bluetooth removed), `/init`, `fleet-install`, and the boot root at `/etc/fleet-install/boot-root.pem` |
| `SHA256SUMS` | `sha256sum installer.cpio.gz vmlinuz`, two lines in that order |

The installer digest a window and the endpoint name is
`sha256:<sha256 of SHA256SUMS>`. Every file in the archive carries a fixed
time and the packages come from a fixed Debian snapshot, so a rebuild gives
the same `SHA256SUMS`.

```sh
hack/boot-https/fixture-root /tmp/root.pem
hack/installer/build-installer /tmp/root.pem /tmp/installer   # builds twice, compares, prints the digest
```

## What the installer does

`/init` loads every driver the hardware asks for, brings up only the NIC
whose permanent MAC is `fleet.mac`, takes a DHCP lease, and runs
`fleet-install run`. In order, and before anything is written:

1. Fetch `config.json` once, trusting only the baked boot root, and decode
   it strictly. Post `started`.
2. Refuse unless DMI `product_uuid`, lowercased, equals `systemUUID`.
3. Refuse unless it booted in UEFI mode and `efibootmgr` can read NVRAM.
4. Refuse unless exactly one NVMe namespace has the serial, it is writable,
   it has 512-byte logical blocks, `lsblk` shows nothing mounted, swapped or
   stacked on it, and it holds at least `minBytes`.
5. Refuse unless the server has the image's size plus 512 MiB of available
   memory and the image fits the disk. Download the image into a tmpfs
   sized for it, from the public mirror with the system CA bundle, and
   refuse unless its sha256 equals the digest.
6. Refuse if any other block device carries the image's root or ESP
   filesystem UUID, a partition GUID or the disk GUID.
7. Select the disk again and refuse if anything about it changed.

Then it opens the disk exclusively, writes the verified copy, flushes it,
reads it back and compares the digest, re-reads the partition table, runs
`sgdisk -e`, seeds NoCloud and the first-boot report on the root
partition, creates a UEFI boot entry for the ESP's shim (then GRUB, then
`\EFI\BOOT\BOOTX64.EFI`) first in BootOrder with BootNext, checks both,
posts `written`, and powers off. Any refusal posts `failed` with its code
and halts with the reason on the console.

## The first-boot report

The installed Debian runs `fleet-first-boot-report` with its own
`python3` once the network is online. It measures the system UUID, the
serial of the disk holding `/` (from sysfs, the same source the installer
matched), the boot mode and the boot ID, and posts them with the token,
trusting only the boot root. It retries every 15 seconds for at most 30
minutes, stops on 200 or 409, and then deletes `/etc/fleet/report.json`, so
it never runs again.
