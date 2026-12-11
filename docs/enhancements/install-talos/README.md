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

A staff `DeviceInstallation` can put Talos Linux on a server. The installer
handles a Talos image differently from a Debian one at three points: Talos has
no single ext4 root, it takes no cloud-init seed and no systemd report unit,
and its first-boot report comes from a Talos system extension instead of the
Debian unit.

Operators need this to join their own servers to Talos clusters.

**Status.** Implemented: the installer's Talos layout handling, the seed on the
ESP, the first-boot report extension, and private image serving, which keeps
the image behind the install window (see the [HTTPS install
contract](../../development/https-install-contract.md#private-os-images)). An
install on a lab server booted Talos in UEFI mode and joined Omni. Not
implemented: a CI job that builds the extension image, and any automation of
the Omni record after a reinstall.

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

The extension service `fleet-first-boot-report`:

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
config is applied. So the report goes out while the node waits for Omni, well
inside the install's 60-minute deadline. A Talos `ExistingVolumeConfig` is
not used: it needs a machine config and mounts only after one is applied.

The service bind-mounts the host's `/dev` and `/sys` and mounts the ESP
itself. It sets `security.maskedPaths` to an empty list: Talos otherwise
keeps containerd's default masks, which hide `/sys/firmware`, and the
report would then claim BIOS and fail verification. Talos v1.14.6's own
spec parser reads the file with that list empty rather than unset, and
validates it. Talos grants extension containers every capability and all
devices.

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

- **The image holds an Omni join token.** Anyone who can fetch the image can
  join a machine to Omni. Keep it in a private bucket and name it with a
  `gs://` reference: the boot endpoint serves it only to the server holding the
  install window, and only while that install runs. A join token of its own
  that can be revoked alone is still the safer choice.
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
  reinstall writes a new token under the same system UUID, and on the lab
  server Omni showed the machine disconnected from then on. Deleting the
  machine's link in Omni brought it back within three minutes. Until that
  is automated, delete the link by hand after a reinstall.
- **The image is 4.15 GiB uncompressed** and is staged in RAM, so a server
  needs about 4.7 GiB free in the installer.

## What has run

The installer and reporter are covered by unit tests: the layout read, the
seed on the ESP, the bootstrap refusal, a missing loader, the disarm, one
report, retries, the 30-minute limit, an ESP that appears late or never
mounts, a GPT that fails its checksum, and a config that does not decode. An
install on a lab server wrote the image, booted Talos in UEFI mode, and
reached `Succeeded` from the report. The extension image is built by hand.

## Test plan

1. Publish the extension image and build a v1.14.6 imager image with it
   and Omni's kernel arguments.
2. Install it on one server through a staff `DeviceInstallation`.
   Expect `Succeeded`, the report in the evidence, and the machine waiting
   in Omni in maintenance mode.
3. Install two more servers, then join all three to a cluster through
   Omni and confirm they reach Ready.
4. Reinstall one to prove a second install replaces the first.

## Open questions

- Who clears a reinstalled machine's record in Omni, and whether Fleet
  should refuse to reinstall a server Omni still holds.
- Whether the `fleet-first-boot-report` extension image is published from
  this repository's publish workflow or built by hand until Talos installs
  are routine.
