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
`sha256:<sha256 of SHA256SUMS>`. A published image also carries the
installers of the builds before it, each in the same three files under
`/boot/previous/installer/<hex of that digest>/`; see
[the boot files of earlier builds](../../docs/operations/https-install.md#the-boot-files-of-earlier-builds). Every file in the archive carries a fixed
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
   sized for it, from the public mirror with the system CA bundle and no
   transfer compression, and refuse unless its sha256 equals the digest.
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
   so the operation's message says which partition is in the way. A refusal
   over another device names that device and the reason.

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
     see, or no metadata names the volume group, it refuses too, unless the
     installation opted in to absent partners, below.
   - **md RAID.** It reads the member's superblock (0.90, 1.0, 1.1 or
     1.2), and every other device's. The member is overwritten when no
     other device carries the array's UUID and the target holds every
     active slot of the array in one generation: only members whose event
     count is the newest on the target fill a slot, so a leg that was
     failed and replaced cannot stand in for its replacement. A member of the array on another device is
     refused, naming that device and its NVMe serial. A degraded array whose
     missing members are on no device it can see is refused as well, unless
     the installation opted in to absent partners, below. A
     physical volume inside the array's data area is then traced as LVM
     above, so a volume group that spans the array and another disk is
     refused.
   - **Absent partners.** A staff installation can set
     `spec.overwriteMembersWithAbsentPartners`, which reaches the installer
     as `targetDisk.overwriteMembersWithAbsentPartners` in `config.json`.
     With it, a member whose other members are on no device the installer
     can see is overwritten: an md member of a degraded array whose members
     on the target are all active members of its newest generation, and a
     physical volume whose volume group names physical volumes that are on
     no visible device. A member with a partner on another visible device
     is still refused, naming that device. So is an md array with a target
     member from an older generation or with no active role, since a
     member the array is missing could be that one. So is every member
     unless `wipefs --no-act` and `blkid -p` find nothing on the other
     devices but partition tables, plain filesystems, swap, and physical
     volumes that belong to no volume group, since a missing partner could
     sit inside anything else. Another disk of any kind that reports no
     capacity, unless it is removable, USB, optical or an unused virtual
     device, refuses too. A device with no signature is accepted; the
     [operations guide](../../docs/operations/https-install.md) lists what
     that leaves unseen. A physical volume whose volume group's metadata is on no
     visible device is still refused: with no metadata, the installer
     cannot tell which visible physical volumes share its group. Without
     the opt-in, every refusal above stands, and its message names the
     opt-in where the opt-in would change it. An allocation's installation
     and a virtual media installation cannot set it: the API server,
     admission and the site worker each refuse it. The installation's evidence records
     `overwriteMembersWithAbsentPartners: true` when it was set. Use it
     only when the server's other disks have been wiped or removed, since
     the installer cannot tell a missing disk from a disk that is gone.
   - **In use.** Anything active, mounted, held or open is refused as
     before: an active LV or an assembled array stacks a device on the
     partition, which lsblk shows (`target-disk-in-use`), and the write
     opens the disk exclusively.
   - **Unreadable.** Metadata that cannot be read or parsed refuses
     `target-disk-member`, and so does any other member type, or more than
     8 stale members. When the target holds a member, any other device that
     cannot be read refuses `disk-probe-failed`, even one unrelated to the
     volume.

   The tests run these paths against partition images that real lvm2 and
   mdadm wrote, in `internal/osinstall/testdata/stale`.
   `hack/installer/capture-stale-fixtures` regenerates them in a
   privileged Debian container with loop devices; it needs Docker whose
   VM kernel has the md and loop drivers.

   Both checks run before the download and again before the write; the
   write uses the second. Once the disk is opened exclusively, the
   installer zeroes each stale member's LVM label sector or md superblock,
   then writes the image, so nothing past the image's end still reads as
   a member. The `written` status lists the overwritten members (device,
   type, UUID, volume group, and whether its partners were absent), the `BootWindow` and the installation's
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

## What the installer does for a release wipe

When the config is an
[erase config](../../docs/development/https-install-contract.md#erase-windows),
the installer installs nothing. It erases the disks a release planned:

1. Check the boot root and the system UUID.
2. Find each planned disk by its NVMe serial number. Refuse a server that
   lacks one, has any other disk with a capacity, shows a serial number twice,
   or reports another size. Refuse a disk that is mounted, held, removable or
   read-only.
3. Post `ready` and wait, for at most 30 minutes, until the site authorizes
   this start of the installer. Nothing is written before that.
4. For each disk in turn: check the whole set of disks again, open the disk
   exclusively, overwrite it with a random stream made for this disk, flush it,
   drop the kernel's copy, read every byte back and compare.
5. Check the set of disks once more, post `erased` and power off.

It posts its progress every minute. It stops writing five minutes after the
last post the endpoint accepted and goes on when one is accepted again. It ends
for good when the endpoint refuses a post, after 30 minutes without an accepted
one, or at the time limit in the config, counted from when it asked for the
config. A disk counts as finished only once
all of it was read back.

It overwrites the space each disk exposes. It does not reach blocks a disk has
retired or keeps in reserve.

## The first-boot report

The installed Debian runs `fleet-first-boot-report` with its own
`python3` once the network is online. It measures the system UUID, the
serial of the disk holding `/` (from sysfs, the same source the installer
matched), the boot mode and the boot ID, and posts them with the token,
trusting only the boot root. It retries every 15 seconds for at most 30
minutes, stops on 200 or 409, and then deletes `/etc/fleet/report.json`, so
it never runs again.
