# HTTPS OS installer

The installer is what a server runs after it HTTPS-boots for a staff
`DeviceInstallation`. It writes one pinned raw OS image to the one NVMe
disk the install names, and the install succeeds only when the installed OS
reports its first boot. The image is a Debian 12 cloud image, a Talos image,
or another raw image the installation pins by digest. It is fetched from a
public `https://` mirror or, for a private `gs://` image, from the boot
endpoint. The contract it implements is
[docs/development/https-install-contract.md](../../docs/development/https-install-contract.md).

## The pinned Debian image

[`build/installer/debian-image.pin`](../../build/installer/debian-image.pin)
records the Debian image an install names in its `os` download:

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
`sha256:<sha256 of SHA256SUMS>`. A published image also carries the
installers of the builds before it, each in the same three files under
`/boot/previous/installer/<hex of that digest>/`; see
[the boot files of earlier builds](../../docs/operations/boot-endpoint.md#the-boot-files-of-earlier-builds). Every file in the archive carries a fixed
time and the packages come from a fixed Debian snapshot, so a rebuild gives
the same `SHA256SUMS`.

```sh
hack/boot-https/fixture-root /tmp/root.pem
hack/installer/build-installer /tmp/root.pem /tmp/installer   # builds twice, compares, prints the digest
```

## What the installer does

`/init` loads every driver the hardware asks for, brings up only the NIC
whose permanent MAC is `fleet.mac`, takes a DHCP lease, and runs
`fleet-install run`. `udhcpc` stays in the background and renews the lease
for the whole install. Its hook keeps the first address and route, since
the endpoint pins the window to that source; a renewal only refreshes the
resolvers, and never to an empty list. A lease that is lost, or renewed to
another address, is marked in `/run/fleet-dhcp/lost` with the address left
in place, and `fleet-install` refuses with `dhcp-lease-lost` before the
download, before each resume, and before the write.
`hack/installer/test-udhcpc-hook` tests the hook.

In order, and before anything is written:

1. Fetch `config.json`, trusting only the baked boot root, and decode it
   strictly. A fetch that got no answer, a cut one or a 503 is sent again:
   the endpoint serves the config to the same capability from the same
   address until the first status. Post `started`. Every status goes out
   under the baked root.
2. Refuse unless the config's `trustPEM` is the baked root. A config cannot
   widen what the installer or the installed OS trusts.
3. Refuse unless DMI `product_uuid`, lowercased, equals `systemUUID`.
4. Refuse unless it booted in UEFI mode and `efibootmgr` can read NVRAM.
5. Refuse unless exactly one NVMe namespace has the serial, it is writable,
   it has 512-byte logical blocks (a namespace formatted with 4K blocks is
   refused by design), `lsblk` shows nothing mounted, swapped or stacked on
   it, no member signature step 7 refuses is on it, and it holds at least
   `minBytes`.
6. Refuse unless the server has the image's size plus 512 MiB of available
   memory and the image fits the disk. Download the image into a tmpfs
   sized for it, and refuse unless its sha256 equals the digest. A public
   image comes from its mirror with the system CA bundle and no transfer
   compression. A private image comes from the boot endpoint's window image
   route, with a client that trusts only the boot root, and the config is
   refused unless its image URL is on the config's endpoint and capability.
   An image host that is a name is refused with `image-dns-no-resolver`
   before any request when `/etc/resolv.conf` lists no nameserver. A
   transient failure of the first request, including a mirror that sends
   no headers for 60 seconds, is tried again, and a body cut
   short or silent for 60 seconds is resumed with `Range` from the URL the
   first request ended at, up to 8 requests in all, 2 to 30 seconds apart,
   inside the 30-minute download budget; see
   [installer failure codes](../../docs/operations/https-install.md#installer-failure-codes).
7. Refuse if the target or one of its partitions is a member of something
   larger (any `*_member` type such as `LVM2_member`, `linux_raid_member`,
   `zfs_member`, `isw_raid_member`, `ddf_raid_member`, and
   `ceph_bluestore`, `crypto_LUKS`, `bcache`, `drbd`, `vdo`, `stratis`,
   `BitLocker`), unless it is a stale LVM physical volume or md RAID
   member whose whole volume is on the target. Nothing in the installer
   activates LVM, RAID or ZFS, so lsblk alone would show such a disk idle.
   A plain filesystem or swap, such as a previous OS install, is
   overwritten. A refusal's failed status names the member device, the
   target's serial, the member's type and its UUID when blkid reports one,
   so the operation's message says which partition is in the way.

   An old OS with `/` on LVM, or mirrored with mdadm, leaves
   `LVM2_member` or `linux_raid_member` on the target. The installer reads
   that metadata itself, read only, and never activates or assembles
   anything: the image carries neither lvm2 nor mdadm.

   - **LVM.** It reads each physical volume's label and the text metadata
     in its metadata areas, which name the volume group and the UUID of
     every physical volume in it. It reads the same from every other block
     device and partition sysfs lists. The physical volume is overwritten
     when every physical volume of its volume group is on the target or
     its partitions, or when it belongs to no volume group. If one is on
     another device, it refuses `target-disk-member` naming that device,
     its NVMe serial and the volume group. If one is on no device it can
     see, or no metadata names the volume group, it refuses too.
   - **md RAID.** It reads the member's superblock (0.90, 1.0, 1.1 or
     1.2), and every other device's. The member is overwritten when no
     other device carries the array's UUID and the target holds every
     active slot of the array. A member of the array on another device is
     refused, naming that device and its NVMe serial. A degraded array whose
     missing members are on no device it can see is refused as well. A
     physical volume inside the array's data area is then traced as LVM
     above, so a volume group that spans the array and another disk is
     refused.
   - **In use.** Anything active, mounted, held or open is refused as
     before: an active LV or an assembled array stacks a device on the
     partition, which lsblk shows (`target-disk-in-use`), and the write
     opens the disk exclusively.
   - **Unreadable.** Metadata that cannot be read or parsed refuses
     `target-disk-member`, and so does any other member type, or more than
     8 stale members.

   Both checks run before the download and again before the write; the
   write uses the second. Once the disk is opened exclusively, the
   installer zeroes each stale member's LVM label sector or md superblock,
   then writes the image, so nothing past the image's end still reads as
   a member. The `written` status lists the overwritten members (device,
   type, UUID and volume group), the `BootWindow` and the installation's
   evidence keep them, and the console log names each one.

   The whole disk and each partition sysfs lists are probed one by one
   with `wipefs --no-act`, which lists every signature, and `blkid -p`. A
   scan of all devices is not enough: blkid's scan skips a whole disk that
   has partitions, so it never sees metadata kept at the end of such a
   disk (md 0.90 and 1.0, Intel and DDF firmware RAID). `blkid -p` exits 2
   both for no signature and for a device it cannot open, so 2 counts as
   clean only when the device node exists, wipefs read it, and blkid
   printed nothing. Exit 8 (signatures that contradict each other) refuses
   with `target-signature-ambiguous`; any other failure, or exit 0 with no
   values, refuses with `target-signature-unreadable`.

   A btrfs or bcachefs filesystem spanning several devices is a plain
   filesystem type to blkid, with the same `UUID` on every device (each
   has its own `UUID_SUB`). So the target is also refused with
   `target-disk-member` when a filesystem `UUID` on the whole disk or any
   partition also appears on a device that is not the target or one of
   its partitions. This runs before the download and again before the
   write. A single-device btrfs on the target is overwritten. The failed
   status names the other device, the serial of the NVMe disk it is on,
   the UUID and its type, so the operation's message says which disk
   holds the rest of the filesystem.
8. Refuse if a partition on another disk carries the image's root or ESP
   filesystem UUID or one of its partition GUIDs. The image's fstab and
   GRUB find root and ESP by partition GUID. The image's disk GUID is
   caught only on another disk with no partitions: blkid's scan prints no
   whole-disk record for a partitioned disk, so a partitioned disk with
   the same disk GUID is not seen. The failed status names the other
   device, the identifier it already carries and its type.

   The two checks split by where the shared identifier is. A filesystem
   UUID on both the target and another device is `target-disk-member`,
   even when it is the image's own UUID, as when both disks hold a copy of
   this image. An image identifier on another device that the target does
   not carry is `fs-uuid-collision` or `part-uuid-collision`.
9. Select the disk again and refuse if anything about it changed.

Then it opens the disk exclusively and refuses unless the opened device
number and size are the ones checked. It writes the verified copy,
flushes it, reads it back and compares the digest, and re-reads the
partition table. Before each later step that names the disk or a
partition (`sgdisk -e`, mounting the root, mounting the ESP), it checks
sysfs still shows the same disk. It seeds NoCloud and the first-boot report
on the root partition, creates a UEFI boot entry for the ESP's shim (then
GRUB, then `\EFI\BOOT\BOOTX64.EFI`) first in BootOrder with BootNext, and
checks both. It posts `written`, each try bounded to 15 seconds and
retried with backoff from 2 to 30 seconds, for at most 5 minutes in all,
and powers off. `started` and `failed` get five 15-second tries 3 seconds
apart, at most 90 seconds.

The endpoint keeps `written` and `failed` final: an identical repeat is
answered 204, any other post 409, and every post 409 once the installed
OS has reported. So a `written` whose answer was lost is retried and
taken; it never meets a 409 for the `written` the endpoint already holds.
A 409 to `written` means the window already holds `failed`, which this
run never posts before `written`, or the installed OS's report was
accepted. The installer then leaves the disk as written, does not power
off, and halts with `written-conflict`, which it never posts: a disk
whose report was accepted holds a working install and is never disarmed.

Any refusal posts `failed` with its code and halts with the reason on the
console. Each code is either before the write or after it may have begun,
never both. A failure once the report token may be on the disk first
disarms the disk. It deletes the boot entry it created and clears the
BootNext it set, which needs no disk device. It then removes the token
and the unit's link from the mounted root, and if that cannot be
confirmed it zeroes the first MiB of the root and ESP partitions, so
nothing on the disk can boot and report. If the disk steps cannot run, for
example because the namespace re-enumerated after seeding, the halt
message says the disk may still be armed, and whether its boot entry and
BootNext were removed. It does the same when the endpoint never takes
`written` for any reason but a 409 (no answer within 5 minutes, or the
window closed), and halts
with `written-unreachable`, which it never posts. A finished, correct
install is disarmed then too. The endpoint never learned the disk was
written, so the operation ends as a failure; a disk left armed could
later boot and report into a window already judged failed, a success no
one confirmed. Disarming fails closed: the server is reinstalled, and the
endpoint never records a success it was not told about. No report can be
accepted for that disk while the installer runs, since the token is only
on that disk and the server is running the installer.

## Failure codes

Every refusal posts one code, `[a-z-]{1,32}`, with `failed`. The image
download codes are in [installer failure
codes](../../docs/operations/https-install.md#installer-failure-codes). The
disk, seed and boot-entry codes:

| Code | When | Before the write |
|---|---|---|
| `status-unreachable` | The endpoint did not take `started` | yes |
| `trust-root-mismatch` | The config's `trustPEM` is not the baked boot root | yes |
| `system-uuid-unreadable`, `system-uuid-mismatch` | DMI `product_uuid` cannot be read, or is not the admitted system UUID | yes |
| `not-uefi`, `efi-vars-unavailable` | The server did not boot in UEFI mode, or `efibootmgr` cannot read NVRAM | yes |
| `disk-probe-failed` | The disks could not be listed | yes |
| `target-disk-absent`, `target-disk-ambiguous` | No NVMe namespace, or more than one, carries the serial | yes |
| `target-disk-read-only`, `target-disk-sector-size` | The namespace is read-only, or does not have 512-byte logical blocks | yes |
| `target-disk-in-use` | Something is mounted, swapped or stacked on the disk | yes |
| `target-disk-member` | The disk or a partition is a member of something larger, or shares a filesystem UUID with another device | yes |
| `target-signature-ambiguous`, `target-signature-unreadable` | The disk's signatures contradict each other, or could not be read | yes |
| `target-disk-too-small`, `target-disk-changed` | The disk is under `minBytes`, or changed between selection and open | yes |
| `image-layout` | The staged image has no layout the installer can seed and boot | yes |
| `fs-uuid-collision`, `part-uuid-collision` | Another disk carries the image's filesystem or partition identifier | yes |
| `bootstrap-digest-mismatch`, `bootstrap-undecodable` | The config's bootstrap data does not match its digest, or does not decode | yes |
| `write-failed`, `readback-mismatch`, `partition-table-failed` | The image write, its read-back digest, or the partition table re-read failed | no |
| `target-changed-after-write` | Sysfs shows another disk before a later step | no |
| `seed-failed`, `unmount-failed` | The NoCloud seed or report could not be written, or the root could not be unmounted | no |
| `boot-entry-failed` | The UEFI boot entry could not be created, or does not read back as first in `BootOrder` and in `BootNext` | no |
| `bootstrap-no-cloud-init`, `bootstrap-readback-mismatch` | The image takes no cloud-init user data, or the bootstrap data read back from disk differs | no |
| `internal` | An error that is not a refusal | no |

`written-unreachable` and `written-conflict` are never posted; they appear
only on the console.

## The first-boot report

The installed Debian runs `fleet-first-boot-report` with its own
`python3` once the network is online. It measures the system UUID, the
serial of the disk holding `/` (from sysfs, the same source the installer
matched), the boot mode and the boot ID, and posts them with the token,
trusting only the boot root. It retries every 15 seconds for at most 30
minutes, stops on 200 or 409, and then deletes `/etc/fleet/report.json`, so
it never runs again.
