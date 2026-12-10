---
status: provisional
stage: alpha
---

# Talos through the HTTPS OS install

- [Summary](#summary)
- [What changes](#what-changes)
- [The first-boot report on Talos](#the-first-boot-report-on-talos)
- [Building the image](#building-the-image)
- [Hazards](#hazards)
- [What has run](#what-has-run)
- [Test plan](#test-plan)
- [Open questions](#open-questions)

## Summary

A staff `DeviceInstallation` can now put Talos Linux on a server. Before
this change, the installer refused a Talos image at three points: it wants
one ext4 root, it seeds cloud-init and a systemd report unit on that root,
and only the Debian unit can send the first-boot report that makes an
install `Succeeded`.

Datum needs this to join its own servers to its Talos edge clusters: three
servers in DFW first, then the four YUL3 servers that join ca-east-1.

## What changes

| Piece | Debian image | Talos image |
| --- | --- | --- |
| Recognised by | One x86-64 root or Linux data partition, ext4 | An ESP labelled `EFI`, one Linux data partition labelled `BOOT` (XFS) and one labelled `META`, and no single root |
| Collision check | Root ext4 UUID, ESP serial, partition and disk GUIDs | BOOT's XFS UUID, ESP serial, partition and disk GUIDs |
| Seed | cloud-init NoCloud seed, `/etc/fleet/report.json`, the report unit and its enabling link, on the root | `fleet/report.json` on the ESP, and nothing else |
| Bootstrap data | Written as cloud-init user data | Refused with `bootstrap-no-cloud-init` once the image is verified, before anything is written |
| Boot entry label | `Fleet Debian 12` | `Fleet Talos` |
| Disarm | Removes the token and the unit link from the root | Removes `fleet/report.json` from the ESP |
| First-boot report | python3 unit | The `fleet-first-boot-report` Talos system extension |

The install sequence, the window, the endpoint and custody are unchanged.
The report the extension posts is the same `InstallReport` the Debian unit
posts, so the worker verifies it the same way.

## The first-boot report on Talos

`cmd/fleet-talos-report`, packaged by `build/talos-extension.Dockerfile`
as the extension service `fleet-first-boot-report`:

1. Finds every partition named `EFI` in its disk's GPT, and mounts each in
   turn, using the first that holds `fleet/report.json`. It reads the name
   from the GPT on `/dev`, because Talos re-adds the partitions it keeps
   after its first boot deletes the others, and sysfs then lists them with
   no `PARTNAME`. It reads the GPT at the disk's logical block size, 512 or
   4096 bytes. A partition the GPT leaves unnamed, or a disk whose GPT
   cannot be read, falls back to `PARTNAME`, and the log names the read
   error.
2. Looks again every 15 seconds for 30 minutes while no ESP is visible or
   one does not mount, so a disk that enumerates late still reports. No
   ESP by then is a clean exit. An ESP that never mounts fails the
   service, and Talos restarts it.
   When every ESP mounts and none holds the config, it exits cleanly:
   every later boot runs the service and does nothing.
3. Measures the system UUID, the serial of the disk that holds that ESP,
   the boot mode and the boot ID, and posts them with the token and the
   image digest, trusting only the CA in the config.
4. Measures and posts every 15 seconds for 30 minutes and stops on 200 or
   409. Then it removes the config either way, as the Debian unit does.
5. Stopped before then, by a reboot or a service stop, it keeps the
   config, so the next boot tries again.

Talos starts extension services in maintenance mode, before any machine
config is applied (`extension_service.go` and the v1alpha1 sequencer at
Talos v1.14.6). So the report goes out while the node waits for Omni, well
inside the install's 60-minute deadline. A Talos `ExistingVolumeConfig` is
not used: it needs a machine config and mounts only after one is applied.

The service bind-mounts the host's `/dev` and `/sys` and mounts the ESP
itself. It sets `security.maskedPaths` to an empty list: Talos otherwise
keeps containerd's default masks, which hide `/sys/firmware`, and the
report would then claim BIOS and fail verification. Talos v1.14.6's own
spec parser reads the file with that list empty rather than unset, and
validates it. Talos grants extension containers every capability and all
devices. That is read from `extension.go` and has not run on a node yet.

## Building the image

The public Image Factory builds only from the official extension catalog,
so this image comes from Talos's `imager`:

```sh
docker run --rm -t -v "$PWD/_out:/out" ghcr.io/siderolabs/imager:v1.14.6 metal \
  --system-extension-image "$FLEET_REPORT_EXTENSION@sha256:<digest>" \
  --extra-kernel-arg "siderolink.api=<from Omni's installation media>" \
  --extra-kernel-arg "talos.events.sink=<from Omni>" \
  --extra-kernel-arg "talos.logging.kernel=<from Omni>"
```

Use the kernel arguments Omni's "download installation media" shows for
the account. Decompress the output to a `.raw`, publish it at an HTTPS URL
that sends `Content-Length`, and name it with its digest in the
`DeviceInstallation`'s `os` download.

## Hazards

- **The image holds an Omni join token.** Anyone who can fetch the image
  can join a machine to Omni. Serve it only to the boot network, or give
  Fleet installs their own join token that can be revoked alone.
- **UEFI only.** On its first boot Talos removes the partitions of the
  boot path it did not use. Booted through GRUB, it deletes the EFI
  partition and the report config with it. Fleet's HTTPS install already
  refuses anything but UEFI.
- **Every Talos image has the same disk GUID and ESP serial.** A server
  with another disk that already holds Talos is refused with
  `fs-uuid-collision` or `part-uuid-collision`. Wipe the other disk or
  choose it as the target.
- **Omni upgrades by Image Factory schematic.** An upgrade Omni drives may
  drop the extension. That loses nothing once the report is in, but a
  reinstall needs the imager image again.
- **A reinstall leaves Omni holding the old machine.** Omni records a
  machine with the unique token Talos keeps on the installed disk. A
  reinstall writes a new token under the same system UUID, and on srv1
  Omni showed the machine disconnected from then on. Deleting the
  machine's link in Omni brought srv1 back within three minutes. Until
  datum-cloud/infra#11537 automates it, delete the link by hand after a
  reinstall.
- **The image is 4.15 GiB uncompressed** and is staged in RAM, so a server
  needs about 4.7 GiB free in the installer.

## What has run

| Check | Result |
| --- | --- |
| `readLayout` on Image Factory `metal-amd64.raw`, Talos v1.14.6, schematic `376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba` | ESP partition 1, BOOT partition 3, read as Talos |
| Installer unit tests: layout, seed on the ESP, bootstrap refusal, missing loader, disarm | Pass, with `-race` |
| Reporter unit tests: one report, retries, the 30-minute limit, no ESP, an ESP that appears late or never mounts, two ESPs, an ESP named only in the GPT on 512 and 4096 byte sectors, a GPT that fails its CRC, no config, a config that does not decode | Pass, with `-race` |
| Extension image build | Built by hand with Docker; holds `manifest.yaml`, the service spec and the static binary where Talos reads them. No CI job builds it yet |
| An install on real hardware, srv1.rk01.dfw3, 10 Dec 2026 | The installer wrote the image, and Talos v1.14.6 booted in UEFI mode and joined Omni |
| The extension on a Talos node, the same install | Talos started it, and it never found the ESP: sysfs listed the ESP with no `PARTNAME`, so no report was sent and the install missed its deadline. Fixed by reading the GPT |
| A reinstall of srv1 with the GPT fix, 10 Dec 2026 | `Succeeded` in 13 minutes. The report named UEFI, srv1's system UUID, the target disk's serial and the image digest. Omni did not reconnect the machine until its link was deleted; see the hazards |

## Test plan

1. Publish the extension image and build a v1.14.6 imager image with it
   and Omni's kernel arguments.
2. Install it on one DFW server through a staff `DeviceInstallation`.
   Expect `Succeeded`, the report in the evidence, and the machine waiting
   in Omni in maintenance mode.
3. Install the other two DFW servers, then join all three to a cluster
   through Omni and confirm they reach Ready.
4. Reinstall one to prove a second install replaces the first.

## Open questions

- Where the image is served from, given the join token.
- Who clears a reinstalled machine's record in Omni, and whether Fleet
  should refuse to reinstall a server Omni still holds
  (datum-cloud/infra#11537).
- Whether the `fleet-first-boot-report` extension image is published from
  this repository's publish workflow or built by hand until Talos installs
  are routine.
