# HTTPS OS install

A staff member creates one `DeviceInstallation` for a free, Active physical
server. The [hardware cell site](site-execution.md#hardware-cell-deployment)
installs the pinned OS image on the named disk by booting the server once
over UEFI HTTPS. The installation reaches `Succeeded` only when the installed
OS's first boot reports back and the report matches what was admitted:
the server, the disk, the image and UEFI boot.

The admission rules, the window API, `config.json` and the first-boot report
are frozen in the [HTTPS install contract](../development/https-install-contract.md).
Its [request](../development/https-install-contract.md#the-request) is a
minimal staff installation, with the three fields admission most often
refuses: `spec.httpsInstall` set, an `os` download with no `@sha256:` digest,
and a `bootInterface` that is not one of the Device's interface names.
Neither the site nor the boot endpoint is configured with a server's or a
site's address: see [The boot endpoint](#the-boot-endpoint).
This guide covers the site side: what the worker does, what the site needs,
and what has been tested.

## Status

| Piece | State |
| --- | --- |
| Site worker, its refusals and undo | Built; unit tested with a fake BMC and a fake boot endpoint, including `-race` |
| Site configuration | Built; unit tested; the hardware site render validates |
| Install targets from inventory, with no per-Device site configuration | Built; unit tested with a synthetic BMC; the simulated acceptance runs a site with none |
| Site-wide BMC proxy | Built; unit tested with a synthetic HTTP `CONNECT` and SOCKS5 proxy. Not run against a real BMC network |
| Boot endpoint window client (slice B) | Merged. The site uses the endpoint's evidence client |
| Installer (slice C) | Merged; in the lab it boots over HTTPS, fetches the pinned image from the public mirror and writes the target disk |
| Lab BMC UEFI mode | Built; its self-tests pass in the UEFI image, and `virt-fw-vars --set-boot-uri` was run on Debian's `OVMF_VARS_4M.fd` |
| Worker enrolls the boot root and powers the server off | Built; unit tested with a fake BMC that answers as the one observed AMI BMC did; the lab BMC self-tests cover its AMI owner GUID mode. The simulated acceptance with these steps has not passed in CI yet (see [What has run](#what-has-run)) |
| Worker removes the boot root after the install | Built; unit tested with a fake BMC and the Redfish client's own fake. The lab BMC supports the `DELETE` and the simulated acceptance now requires the root gone, but that run has not passed in CI. No real BMC has been sent the `DELETE`; see [Removing the boot root](#removing-the-boot-root) |
| Simulated acceptance (`https-install`) | Passed in CI before the worker prepared the server: the positive install and six negatives. Two of those negatives are now part of the positive install, and `neg-secure-boot` is new and has not run |
| A build followed from the bundle | The publish run stamps the endpoint image by digest and builds a site image that carries its digests, and both were read back from the registry. Not proven: no published site image has run against a published endpoint, because the simulated acceptance builds the site locally and gives it the lab's digests through its settings; the endpoint's Deployment was rendered and validated and never applied to a cluster; and the bundle's Deployment carries no amd64 node selector, which an environment adds. See [Following a build](#following-a-build) |
| Worker turns on the firmware's HTTP boot setting and powers the server on once to apply it | Built; unit tested with a fake BMC modelled on what one MSI CX171-S4056 did, and the setting finder against that board's BIOS attribute registry. On real hardware the BIOS write was accepted, and a boot into firmware setup applied nothing; the normal power on has not run there. The finder is also tested against a Supermicro registry whose Bios resource reports display names rather than value names; by hand on that model, the BIOS write applied on a forced restart and Fleet's one-time `UefiHttp` override and its clear worked unchanged, but the worker has not run there (#558). See [Preparing the firmware](#preparing-the-firmware) |
| Disk wipe, release wipe and burn-in arm with the server on and restart it into the HTTP boot | Built; unit tested with a fake BMC that hides `HttpBootUri` while the server is off and takes only part of an arm sent then, as one AST2600-based BMC did. The install refuses such a BMC. Not run on real hardware. See [Arming with the server on](#arming-with-the-server-on) |
| Release wipes erase drives behind a RAID controller through the BMC | Built; unit tested with a fake BMC modelled on an AST2600 BMC with a hardware RAID controller. Not run on real hardware. See [Drives behind a RAID controller](#drives-behind-a-raid-controller) |
| Real hardware | The install has not run. One certificate enrollment exchange was observed on one BMC; see [Preparing the server](#preparing-the-server) |

## The sequence

The site runs the install as nine journaled steps, up to two more that
prepare the server, and, before the window opens, up to five that prepare its
firmware. Each step is written to the journal before its effect. A
site process that resumes a step it finds journaled but not done reads the
server to see whether the step took effect, and does not send it again. A
[power on answered with HTTP 503](#a-power-on-the-bmc-answers-with-http-503)
is sent again, within its step, by the worker that sent it. Four
steps are the exception and are sent again, because sending them twice is
safe: `install-power-off`, `install-restore`, `install-remove-root` and
`install-close`. A
precondition that fails stops the step before it sends anything.

Everything that can refuse the install is checked before the first write to
the server. When the firmware needs preparing, that comes first, before the
window opens, because its power-on self test does not fit in the window's
fetch time. Then the window opens, at the endpoint, and only then does the
worker enroll the root or power the server off.

| # | Step | Effect |
| --- | --- | --- |
| 1 | `install-record` | Reads only. Records the boot settings to restore and the MACs the window will serve, after checking power, the boot override, Secure Boot, `Boot.Certificates` and the endpoint's loader |
| 2 | `install-window` | Builds and validates the window request, then opens the install window at the boot endpoint with a fresh report token, and keeps the digest of the boot secret the endpoint minted for it in the window record. Nothing has been sent to the server yet |
| | `install-enroll-root` | The first write to the server, and only when `Boot.Certificates` does not hold the boot root. One POST adds it, then the collection is read for up to 10 seconds until it shows the root's fingerprint. Nothing is deleted or replaced |
| | `install-power-off` | Only when the server is powered on. `GracefulShutdown` with a 2-minute wait if the BMC offers it, then `ForceOff`, read back for up to 30 seconds |
| 3 | `install-arm` | One ETag-guarded PATCH: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri` set to the boot URL. Its journal entry pins the window by the digest of its boot secret |
| 4 | `install-power-on` | `Reset On`, [sent again while the BMC answers HTTP 503](#a-power-on-the-bmc-answers-with-http-503), read back for up to 10 seconds, then waits for the installer to report `written` and the server to power off |
| 5 | `install-restore` | One ETag-guarded PATCH clearing the override and the URI, then reads it cleared twice over a minute |
| 6 | `install-remove-root` | Only when `Boot.Certificates` lists the boot root, or cannot be read. A read of power must show the server off, or nothing is sent. Then one DELETE for each member that is the root, by body or by fingerprint, and the collection is read for up to 10 seconds until it lists neither the root nor a member the worker cannot identify. A failure here does not stop the install |
| 7 | `disk-power-on` | `Reset On`, sent again on HTTP 503 as in step 4. The firmware boots the boot entry the installer wrote. A resumed worker counts it sent only if the server is on |
| 8 | `install-report-verified` | Waits for the first-boot report, received after the disk power on, and verifies it against the admitted inputs |
| 9 | `install-close` | Closes the window. The site store keeps no token after this |

The server ends powered on, running the installed OS.

The journal and the evidence count steps differently. The journal holds every
step above that ran: up to 11 here, plus the firmware steps. The evidence
lists every step above except `install-record` and `install-remove-root`,
plus one more naming the `BootNext` and `BootOrder` the restore left, as
`Boot####` names or a digest. That is at most 10, the most custody takes.
The evidence names `install-restore` with the boot root's outcome, as the
[evidence of the removal](#removing-the-boot-root) describes.

### Preparing the firmware

Firmware ignores a one-time `UefiHttp` override when it lists no UEFI HTTP
boot option for the boot NIC, and boots the installed OS instead. On the MSI
CX171-S4056 that is what the BIOS setting "IPv4 HTTP Support" set to
`Disabled` does. The worker reads the System's `BootOptions` during
`install-record`. When they report UEFI device paths and none is a `Uri()`
boot over IPv4 on the boot NIC's MAC, the worker prepares the firmware:

| Step | Effect |
| --- | --- |
| `install-firmware-plan` | Journals the setting, its old and new value, and the boot settings it read. Sends nothing |
| `install-enroll-root` | Only when the root is not enrolled, so firmware takes it in the same power on |
| `install-http-boot-enable` | Only when the setting is off and not already pending. One PATCH of that one attribute to the `@Redfish.Settings` object, with `If-Match` from the read and `@Redfish.SettingsApplyTime` `OnReset` when the BMC offers it. The answer is read back as pending or current |
| `install-power-off` | Only when the server is on, as in [Preparing the server](#preparing-the-server): `GracefulShutdown` with its 2-minute wait, then `ForceOff` |
| `install-firmware-power-on` | Reads the boot settings, and only while the server is off with no boot override and the settings the plan read, sends `Reset On`. No override is armed, so firmware runs a normal power-on self test |
| `install-firmware-power-off` | At the first poll, every 5 seconds for up to 10 minutes, where nothing is pending for the setting and it reads enabled, the HTTP boot option is listed and the BMC no longer reports its boot certificates out of sync (`CertificateDataIncomplete`): reads the boot override, and only while its enabled state and target are the plan's, or `Disabled` with target `None` or none, sends `ForceOff`, read back for up to 30 seconds |

**Why a normal power on.** On one CX171-S4056, a boot into firmware setup
consumed the one-time override and applied nothing: for 10 minutes the
setting stayed pending, the BIOS reported nothing to the BMC, and the boot
options did not change. A sibling board given the same write and powered on
normally ran two power-on self tests in that one power on and reported the
applied setting and the HTTP boot option 5 minutes 51 seconds after the
power on.

**The installed OS may begin to boot before the power off.** The firmware
goes on to boot once the setting applies, and the worker forces the server
off at its next poll, so the OS on the disk may run for a few seconds. When
the setting never applies, the OS runs for up to the full 10-minute wait
before the forced power off. An install overwrites that disk. A burn-in
does not, and the forced power off is what a power cut does to that OS.

**The power on follows the server's own boot order.** With no override, a
server whose boot order puts a network entry first may boot whatever the
site's network serves it during the wait, not the disk.

The worker forces the server off rather than asking it to shut down: an OS
a few seconds into its boot rarely answers, and a graceful request would add
its 2-minute wait to the budget. The worker refuses, with nothing sent, a
preparation that needs the power on when the BMC does not offer `ForceOff`.

The same steps run when the option is listed but the BMC reports a boot
certificate firmware has not taken yet (`CertificateDataIncomplete`, matched
on the Redfish message ID), with no setting written. **Unproven:** that
message ID comes from the BMC's registry, and it is absent from the captures
taken on the CX171-S4056, so its real form there is unknown.

When the 10 minutes end without the firmware ready, the worker forces the
server off and fails the install, saying what the BMC showed:

- the BIOS reported nothing to the BMC, the setting still pending: the
  current attributes and their ETag never changed. When the BMC serves no
  ETag, or the first read came only after a failed one or a restart, the
  message says Fleet could not tell whether the BIOS reported;
- the BIOS reported, and the setting stayed pending or reads another value;
- the setting reads applied, and no HTTP boot option is listed for the boot
  NIC;
- the BMC still reports the boot certificates out of sync, or they could
  not be read.

The message adds how many rounds of reads the BMC failed, as when it
restarts itself during the wait; the wait reads it again at the next poll.

A BIOS write the worker sent earlier and no power-on self test applied, as
a failure or a restart after the write leaves it, is found as the only
pending change, with exactly the setting's enabled value. The worker sends
no second write and goes on to the power on. Any other pending BIOS change
refuses the preparation.

**A setting that did not apply is not tried again until the BIOS settings
change.** When the 10 minutes end without the setting applied, or applied
with no HTTP boot option listed, the site records a digest of the BIOS
settings it reads once the failure's undo is done, with the server off as
the next operation finds it: every current attribute and every pending
change. A later install or burn-in that finds the same setting still needed
and the same digest refuses with nothing sent, and its message says Fleet
powers the server on for the setting again only once the BIOS settings
change or a person removes the site's hold. To clear it, a person does one
of these, then creates the install again:

- turns the setting on in the BIOS setup by hand, which also lists the HTTP
  boot option, so no preparation is needed;
- discards the pending BIOS change on the BMC, or changes another BIOS
  setting the failure may depend on, such as the network stack, or updates
  the firmware in a way that changes the BIOS settings, so the next
  preparation writes and powers on once more;
- removes the hold from the Device's report handoff, below, so the next
  preparation powers the server on once more with the same settings.

**The hold outlives the site process.** The site writes it to the status of
the Device's report handoff, the `MachineAllocationHandoff` named
`fence-` and the first 40 hex digits of the SHA-256 of `<namespace>/<name>`
in the cell's `fleet-coordination` namespace, as `status.observation.holds`,
and Karmada reflects it to the hub's copy. Each hold names
`httpboot-firmware`, the BIOS attribute, the digest, when it was recorded
and a message saying why. A site restart or rollout keeps it. To list every
held server on a cell:

```sh
kubectl get machineallocationhandoffs -n fleet-coordination -o json \
  | jq '.items[] | select(.status.observation.holds) | {device: .spec.device, holds: .status.observation.holds}'
```

To remove a hold, on the cell, not the hub:

```sh
kubectl patch machineallocationhandoff <report> -n fleet-coordination \
  --subresource=status --type=json -p '[{"op":"remove","path":"/status/observation/holds"}]'
```

A preparation that succeeds removes the hold, and so does an install or
burn-in that finds no preparation needed, as after a person turned the
setting on by hand, or that finds BIOS settings other than the held digest.
A site without a report handoff for the Device records no hold, and the
next operation tries again; the coordinator creates the report before it
admits any operation for the Device. When the read after the undo fails, or the server does not read off
then, the failure is not held: the undo left it on, as for a person's setup override or a power
off that was not shown, and a read taken while it is on may not match the
next operation's read with it off.
A wait for boot certificates alone, with the option listed, is not held.

The worker finds the setting by what the BMC's BIOS attribute registry says
about it, never by a vendor's attribute name. Exactly one attribute may
describe itself as IPv4 HTTP boot support. It must be writable, not hidden
and not greyed out, by its own flags and by the registry's dependencies on
other attributes' current values, and have exactly an enabled and a disabled
value. On the CX171-S4056 that is `NWSK006`, which `NWSK000` (the network
stack) hides when it is `Disabled`.

**The setting is left on.** Like the root, it is a capability the next
install uses. The `Succeeded` message names it, with its old and new value,
for example `Fleet turned on the firmware's IPv4 HTTP boot setting "IPv4
HTTP Support" (NWSK006), from NWSK006Disabled to NWSK006Enabled, and left it
on; it powered the server on once with no boot override for its firmware to
apply the setting, and off again, before the install`. A failure message
names the same changes. The step names stay in the journal; the evidence
lists only the install's steps.

The firmware steps take up to 18 minutes 5 seconds at their bound for a
server that is off with the root enrolled, and 26 minutes for one
that is on with no root, counting preparing the server. The worker refuses,
before it sends anything, an operation whose deadline does not leave that
and the 10 minutes of fetch window when it starts: at most about 36 of the
60 minutes, so a staff install that starts soon after its admission
fits, and one that waited out a long site rollout may not. The power on is expected to take about 6 minutes, which leaves the
image write about 40 minutes.

A BMC that lists no boot options, as the lab BMC does, lists more than the
read's bounds of 64 options over 8 pages, or reports no UEFI device paths,
is not prepared: the install runs as before.

**An interrupted preparation needs no person.** Nothing arms a boot
override, so a site restart or a newer operation leaves at most a server
that is on, with the write pending or applied. The next install or burn-in
adopts a pending write, powers a running server off the normal way, and
powers it on again only if the boot options and the BIOS still show it
needs to. A resumed worker reads the boot settings again before its first
power change, and stops, sending nothing, if they are not the ones the plan
read, as when a person has booted the server into firmware setup.

**A server with a person's setup override is left on.** The plan journals
the boot override's enabled state and target, and Fleet arms none during the
preparation. Before every forced power off, the one after the setting
applies and the failure's undo, the worker reads them again and sends
nothing if either differs from the plan's, as a one-time `BiosSetup` boot a
person armed and the BMC still reports makes them. `Disabled` with target
`None` or none is never counted as a person's, whatever the plan recorded: a
BMC may reset a recorded `Cd`, `Pxe` or `Hdd` during the boot. That holds for a resumed
worker that finds the power on already journaled, and for one that never
stopped. The failure says the server reads on with a boot override Fleet did
not arm and was left on. A change to the override mode or the HTTP boot URI
state alone is not counted as a person's.

Only an override that still reads as set is detected. A BMC that resets a
one-time override to `Disabled` and `None` once the boot used it, and a
person who enters setup with a key press, leave nothing to read, so the
worker forces that server off as before. That is so too when the plan
recorded `Disabled` with target `Cd`, `Pxe` or `Hdd`: a target that now
reads `None` may be the BMC's reset or a person's used one-time boot, and
the worker cannot tell which. The read narrows the window before
`ForceOff` to one BMC request, and does not close it: a person who arms
setup after the read is still forced off.

A plan journaled by an earlier build records no override. A worker resuming
it counts the override as its own only while it reads `Disabled` with target
`None` or none, the cleared override its power on required.

### Preparing the server

The worker prepares the server itself, inside the open window and before the
arm. Both steps are journaled only when they change something, and the
evidence then lists them after `install-window`, so it shows that the worker
enrolled the root or powered the server off.

The fetch window is 20 minutes from the open, the longest the endpoint
allows, so it also spans the prepare steps. A server that takes the full
2-minute graceful wait and a forced power off leaves about 17 minutes of it.

The worker refuses, before it sends anything, an operation whose deadline
would leave less than 10 minutes of the fetch window once the server is
ready. Those 10 minutes are for the server's power-on self test and for
firmware, the loader and the installer to fetch what they boot. The time to
get ready is taken at its bound: every wait the prepare steps allow, plus
each BMC call at its 30-second timeout. That is nothing for a server that is
off with the root enrolled, and just under 8 minutes for a running server
with no root on a BMC that offers both a graceful shutdown and a forced
power off. So an install needs between 10 and 18 minutes left before its
deadline when it starts, and one that has less is refused before the server
is enrolled or powered off.

- **The boot root.** The worker posts the root to the System's
  `Boot.Certificates` as `{"CertificateString": <PEM>, "CertificateType":
  "PEM"}`. If the BMC answers 400 with `PropertyMissing` for
  `#/Oem/Ami/OwnerGuid`, in its error code or its extended information and
  from any version of the Base registry, the worker posts once more with
  `Oem.Ami.OwnerGuid` set to Fleet's owner GUID,
  `BD3E4FBD-506A-4E41-9DB1-1E20ED75F321` (`redfish.BootCertificateOwner`). No
  other refusal is retried. A root already present is left alone. The
  evidence names which POST the BMC took: `install-enroll-root`,
  `install-enroll-root owner-guid`, or `install-enroll-root
  owner-guid-unknown` when a resumed worker found the root enrolled by a POST
  whose answer was lost.
- **Reading `Boot.Certificates`.** The worker follows the collection's
  `Members@odata.nextLink` pages, up to 8 pages and 64 members. A member that
  cannot be read, or a collection past those bounds, fails the read and
  refuses the install, so the worker never posts a root the read did not
  reach.
- **Telling the root from other members.** A member with a body is compared by
  the SHA-256 of its certificate. Some BMCs, such as the Supermicro
  AS-1126HS-TN's, list a certificate without its `CertificateString` and give
  only a `Fingerprint`. Such a member is compared by that fingerprint against
  the same hash of the site's own root: SHA-1, SHA-256, SHA-384 or SHA-512, as
  `FingerprintHashAlgorithm` names it. The fingerprint counts only when the
  body is empty and `CertificateType` is `PEM` or absent. The subject and issuer are never
  compared. SHA-1 only recognizes a certificate the site already holds, and
  nothing is trusted because of it.
- **A member the worker cannot identify.** A member with a body the worker
  cannot read, one with neither a body nor a usable fingerprint, a chain or
  PKCS7 without a body, or a bundle that holds the root may be or contain the
  root. The
  enrollment goes on, because firmware needs the root, adding it changes no
  other member, and refusing would block every server whose BMC lists such a
  member. The removal never counts it as gone.
- **Power.** A powered-on server is powered off, which stops whatever it
  runs. The install overwrites its disk anyway. A `GracefulShutdown` the BMC
  refuses with a 4xx, or no longer offers, is followed by `ForceOff` at
  once. One that fails any other way, a 5xx or a lost response, may have
  been taken, so the worker waits the same 2 minutes for the server to go off
  before it forces it.

**The power off is not undone**: a server the worker powered off stays off
after a failure. The root stays too, for the next install, as
[Removing the boot root](#removing-the-boot-root) describes.

### Arming with the server on

The disk wipe, the release wipe and the burn-in arm the one-time HTTP boot
in one of two modes. The install arms off only. The mode is picked from what
the BMC reports with the server off and the reset types it offers, never
from a vendor or model name.

- **Armed off.** The worker arms the server while it is off and boots it
  with `Reset On`. This is the mode whenever the BMC reports `HttpBootUri`,
  null or a value, with the server off, and the only one the install uses.
- **Armed on.** The worker powers the server on with no override, arms it
  while it is on, then restarts it into the HTTP boot with `ForceRestart`,
  or `GracefulRestart` when the BMC offers only that. The restart takes the
  place of the power on, under the flow's power-on step. This is the mode
  when the BMC leaves `HttpBootUri` out of the System with the server off
  and offers `On` and a restart.

Some BMCs, such as one AST2600-based board's, leave `HttpBootUri` out of the
System while the server is off and report it null while it is on. Sent while
the server is off, the arm is taken in part: the read back shows `Once`
without `UefiHttp` or the URI.

The power on with no override boots whatever the boot order holds, usually
the OS already on the disk, and the restart after the arm resets it. A wipe
erases that disk next, and a burn-in runs no OS of the customer's. An
install on such a BMC is refused: the customer's other disks hold data, and
Fleet does not hard-reset the OS that uses them.

A server found on is powered off first, in both modes: the graceful shutdown
and then `ForceOff`, inside the window. The worker then reads the System
again. A BMC that reports the URI is armed off, exactly as before. One that
leaves it out is armed on, powered on under the flow's arm step with
`-power-on` added, inside the window. A server found off is read once,
before the window opens, and powered on then under the same step.

A run that fails after that power on, and before it restarts the server into
the armed boot, powers the server off again, but only when it can show that
nothing else changed it. The worker records the BMC's `LastResetTime` when it
first reads the server on, and compares it before the power off, with or
without an open window. It leaves the server on, and the operation's message
says so, when that time changed, when the BMC reports none, when the server
reads another boot override than before the power on, or when the BMC offers no
`ForceOff`. If the power off can't be shown, or the server's power can't be
read, the operation ends `StepFailed` with its outcome unknown: check the
server's power on its BMC.

A worker that starts again after the operation's deadline sends the server no
power off when the earlier run got no window and journaled no run record. A
worker that finds a window or a run record undoes that run, and the undo of a
wipe or a burn-in can power the server off without that comparison.

After that power on the worker waits for the BMC to show the server on,
`HttpBootUri`, the firmware's HTTP boot option when the BMC lists device
paths, and a `Boot.Certificates` collection it can read whole. Before the
window opens it waits up to 10 minutes, and the operation's deadline must
leave room for that wait, the prepare steps and the 10 minutes of fetch
window. Inside the window it waits only for what the fetch window leaves
after those 10 minutes, and refuses when that is too little to wait at all.
It then clears an override an earlier Fleet run left that the BMC hid while
the server was off, and reads the server again with every check above. The
power on is sent only while a read shows the server off with no active
override and the boot settings the worker recorded. A resumed worker
observes it and never sends it again. A failure after it and before the arm
forces the server off again; the message says whether the server read off
afterwards.

The arm is the same ETag-guarded PATCH in both modes. Armed on, the worker
sends it only while the server reads on with the settings it recorded,
`HttpBootUri` aside. The restart is sent once, only while the server reads on,
the override reads `Once` with this run's URI, no newer operation holds the
Device, and the window is still the one the arm journaled. It counts as taken
when the override reads `Disabled` with the target `UefiHttp`, as a consumed
one-time boot leaves it, or the endpoint recorded a fetch from this window.
A BMC that refuses the restart with a 4xx fails the run with the restart
named as refused. Any other failed answer, or a restart the worker cannot
show taken, fails it as unproven, and the restart is never sent again.

The disk wipe restores with the server off, after the eraser powers it off.
On a BMC that hides `HttpBootUri` then, the clear reads back with the
override disabled and no URI, so the worker counts the override cleared and
its message says the URI could not be shown cleared. The next HTTPS boot of
the server clears it as a leftover after its power on. The release wipe and
the burn-in restore with the server on.

Two known limits, both failing safe:

- **A server found on can still show the URI just after its power off.**
  The worker then arms off, the BMC takes the arm in part, and the run fails
  with the arm's outcome unknown and clears it. The next wipe finds the
  server off, sees the URI hidden and arms on.
- **Found on, the wait inside the window is short.** The shutdown spends
  part of the fetch window, so a board that takes long to show the URI after
  its power on fails the run with the server forced off. The next wipe finds
  it off and waits the full 10 minutes before the window opens.

### Removing the boot root

Firmware trusts the boot root only to fetch the loader over HTTPS. The
installer and the installed OS carry their own copy, so once the restore has
cleared the boot override and the URI, firmware no longer needs it.

- **Who enrolled it.** A successful install removes a root that matches the
  fingerprint even when a person enrolled it by hand. A failed install
  and a burn-in leave the root for the next install, which removes it.
- **Roots of earlier builds.** Each publish line has its own root, so a
  server installed by an earlier build can list a root this site's build
  does not trust. Put those roots in `earlier-roots.pem` and name it with
  `FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE`, as
  [Configuring a site](#configuring-a-site) shows. The worker never enrolls
  one, and removes every copy of each it finds wherever it removes the boot
  root. A root in neither file is never recognised. An entry must be a
  self-signed CA with the common name `fleet-boot-https-<name>-ca`, so a
  vendor's certificate listed by mistake is never deleted. An expired root is
  accepted. A removal the BMC applies at the next boot is checked after the
  disk boot, as it is for the boot root.
- **A disk wipe.** A
  [disk wipe](../development/device-custody.md#the-disk-wipe-worker) clears
  the way for the install that follows it, which needs the boot root, so the
  wipe leaves the root. It removes only the earlier roots, never marks a
  removal as waiting for a boot, and records what the list shows in its
  evidence: `bootRoot` is `Removed`, `Absent` or `Kept`, and `bootRootReason`
  says why a root is kept. A root kept only for the install reads
  `left for the install that follows`; any other reason is also in the
  `Succeeded` message. The site sends `bootRoot` and `bootRootReason` only
  when the manager asks for them; see
  [Rolling onto the build that records a wipe's boot root](#rolling-onto-the-build-that-records-a-wipes-boot-root).
- **After a success.** Between `install-restore` and `disk-power-on` the
  worker reads power, and sends nothing unless the server reads off. It then
  deletes every `Boot.Certificates` member it recognizes as the root, by body
  or by fingerprint. Before each DELETE it lists the collection, reads that
  member again and compares it again, and sends `If-Match` when the member has
  an ETag, so an entry that changed or was renumbered is not deleted. It then
  reads the collection for up to 10 seconds until it lists no copy. The whole
  removal gets 2 minutes. At that limit the install goes on, and the result
  says that the root could not be shown removed. Members with other
  fingerprints, such as the vendor's, are never touched. The next install or
  burn-in enrolls the root again; on a BMC that refuses Fleet's enrollment, a
  person enrolls it again by hand before each one.
- **After a failure.** The worker sends no DELETE, and the message names an
  enrollment as not undone. Some BMCs apply a DELETE only at the next boot and
  then drop every copy of the certificate, so a removal here could take the
  root away from the install that follows. That install finds the root listed,
  enrolls nothing and removes it once it succeeds. If it fails too, its
  message says that the root was there before it and is still there. When no
  loader was requested, the worker reads the list again, and says when the BMC
  dropped the root at that boot: create the install again.
- **When the root stays.** Nothing removes a failed install's root when the
  server is never installed again, or when the next install runs a build
  with another root that the site's earlier roots do not list. A burn-in or
  a disk wipe that comes next leaves it as well. Remove the root by hand in
  these cases.
- **When removal fails.** A server that does not read off, a BMC that
  refuses the DELETE or still lists the root after 10 seconds, or a member the
  worker cannot identify, does not fail an install whose first boot was
  verified. The `Succeeded` message says that Fleet's boot root could not be
  shown removed, with the reason when the worker knows it; check whether it is
  still there and remove it by hand.
- **A DELETE applied at the next boot.** Some BMCs, such as the Supermicro
  AS-1126HS-TN's, answer 202 with a `ResetRequired` message and keep listing
  the member until the server boots. The worker counts a 202, or a
  `ResetRequired` message, as accepted, and does not send it again. The disk
  power on is that boot. Once the first-boot report is verified, the worker
  reads the collection for up to 10 seconds. If no copy is listed, the removal
  is done. Otherwise the install still succeeds, and the message says that the
  BMC still lists the root after the boot, or that the removal was accepted,
  applied at the next boot, not confirmed. When the BMC accepted one copy and
  refused another, the message says both.
- **An install while such a removal waits.** The server may not boot after the
  DELETE, as when the BMC refuses the disk power on. The BMC then still lists
  the root, and its next boot drops every copy, a new one too, so an install
  would lose the root as it boots the loader. Nothing in the member tells this
  state apart. The site remembers the removal and refuses an install or
  burn-in of that Device, or the boot diagnostic, while the root is listed.
  Boot the server once, leave it on until the BMC no longer lists the root,
  and create it again. A BMC may never apply the removal, and a person may
  enroll the root again, so the site forgets the removal once it has found the
  server on twice, 15 minutes or more apart, and never off in between. The
  power on of an install's own disk boot counts as the first. The site looks
  only when an install, burn-in or diagnostic starts, so it can miss a server
  that was off between two looks. The site keeps this in memory: a site
  process restart clears it, and the site then cannot refuse. Check the list
  by hand when an install's message said the removal was not confirmed.
- **A refused DELETE.** Any other 4xx or 5xx answer to the DELETE, with or
  without a Base registry error body such as AMI's, is a refusal when the
  collection still lists the member. The
  worker still sends one DELETE for each other copy. It does not retry a
  refused one and adds nothing to it: a DELETE carries no
  body, so there is nowhere to put the AMI owner GUID the enrollment needs.
  Whether an AMI BMC wants anything else to delete an entry it created with
  an owner GUID is unproven.
- **Evidence.** A removal adds no evidence step, because custody takes at
  most 10 and an install that prepared the server already records 10.
  Instead, the restore step names what became of the root:

  | Restore step | Meaning |
  |---|---|
  | `install-restore boot-root-removed` | The worker removed the root and read the list without it, before the disk boot or after it |
  | `install-restore boot-root-absent` | The list showed no root and no member the worker cannot identify, so nothing was sent |
  | `install-restore boot-root-kept` | Anything else, a journal the worker could not read included. The `Succeeded` message says the root could not be shown removed |

  So the operation's own record shows whether the server still trusts the
  boot endpoint. The site journal keeps `install-remove-root`.

**Partly observed on real hardware.** A Supermicro AS-1126HS-TN listed two
copies of one certificate. It accepted one DELETE with the server off, as
above, and still listed both 5 seconds later. Its next boot dropped both,
before the OS was up, and the list stayed empty.
Whether an AMI BMC accepts a DELETE of a member it created with an owner
GUID, and whether firmware drops the certificate at once or at its next
power-on self test, is unknown. The disk power on that follows the removal is
such a self test. A BMC that refuses the DELETE leaves the root in place and
says so in the message; a BMC that lists the root gone while firmware still
holds it until the next boot cannot be told apart from the Redfish API.

**Observed on real hardware, once.** On one MSI CX171-S4056, whose BMC
answers as `AMI MegaRAC Redfish Service`:

- A certificate POST with the standard body was answered 400 with code
  `Base.1.12.PropertyMissing` for `#/Oem/Ami/OwnerGuid`. The exact body is
  the fixture `internal/redfish/testdata/ami-owner-guid-missing.json`, which
  the unit fakes return. The lab BMC image carries a copy,
  `hack/redfish-lab/ami-owner-guid-missing.json`, which its
  `require-owner-guid` fault returns; a Go unit test fails when the two files
  differ.
- The same POST with an owner GUID was answered 201, with `Location`
  `/redfish/v1/Systems/Self/Boot/Certificates/2` and a body that carries the
  PEM, `CertificateType` `PEM` and `Oem.Ami.OwnerGuid` echoing the GUID in
  upper case.
- The collection held one vendor certificate, one PEM certificate with its
  own `Oem.Ami.OwnerGuid`. The collection has `Members` and
  `Members@odata.count`, and no `Actions`.

Apart from the override write-back below, nothing else here has been observed
on real hardware: not the power off, the arm, the delayed listing the read back
allows for, or an install.

Before the arm and before each power on, the worker reads the window again.
It sends nothing if the window is gone, closed, another window than the one
the arm journaled, or already holds a first-boot report. A window is told
apart by the digest of its boot secret, which is new for every open. When
the endpoint answers 503 or cannot be reached, the worker asks again for up
to 45 seconds; it never takes that for a missing window.

### Override write-back on AMI MegaRAC

On the MSI CX171-S4056, whose BMC answers as `AMI MegaRAC Redfish Service`,
the BIOS writes a taken one-time override back from `Once` to `Disabled` only
sometimes. A network boot that fetched the loader can still read `Once`. So on
this board, `Once` after the fetch window is inconclusive: it does not tell
firmware that skipped the override from firmware that tried a network boot and
never reached the endpoint.

The firmware's DHCP vendor class tells them apart by hand. When firmware
takes the override, it sends one DHCPDISCOVER from the boot NIC with vendor
class `HTTPClient:Arch:00016` and takes the first offer. When it falls back to
its boot order, its PXE client sends DHCPDISCOVERs with `PXEClient:Arch:00007`,
ignores offers that name no PXE boot file, and moves on to the next NIC. An
`HTTPClient` DISCOVER that got an offer means firmware took the override and
something after DHCP failed. The DHCP server must log the vendor class for
this; Kea does not by default. The worker does not read it.

### Refused before anything is sent

The site refuses the install, and the installation ends `Failed` with the
reason, when any of the conditions below holds. Every one of them is refused
before the site changes anything on the server. They differ in how far the
site got toward the BMC. [Refused after the first
write](#refused-after-the-first-write) lists the refusals that are not.

Before the site reads a credential or opens a connection:

- the site is not configured for HTTPS install;
- the admitted snapshot lacks the Device's BMC
  endpoint, system UUID, Redfish System ID or the BMC TLS key discovery
  recorded. The message names the missing one.

After the site read the Device's credential, and before it opens a
connection:

- the Device has no credential entry in `fleet-site-bmc`, or the approved
  key there differs from the recorded key.

After the site connected to the BMC. The site has by then verified the
BMC's key, authenticated with the Device's credential and read the service
root and the System. It has sent no write:

- the BMC presents another key, in which case no credential was sent, cannot
  be read, or reports another system UUID;
- the installation is not a staff (`serviceRequest`) install;
- the spec is not network boot only, names a boot network, names a sealed
  payload in `spec.bootstrap`, lists a firmware mode other than `UEFI`, or
  names other than one target disk by serial and one pinned `https` OS
  download;
- the spec names a bootstrap Secret, and the site holds no payload for it or
  one that does not match the digest custody recorded (`InputMismatch`);
- the BMC reports no power state, or the server is powered on and the BMC
  offers neither `GracefulShutdown` nor `ForceOff`;
- the System leaves out `HttpBootUri` while the server is on, or while it is
  off: `this BMC hides HttpBootUri while the server is off; Fleet arms it
  with the server on only for wipes and burn-ins`, as
  [Arming with the server on](#arming-with-the-server-on) says. A server
  found on is refused for this only after its power off, which is not
  undone;
- a boot override or an HTTP boot URI is already pending. That includes a
  `BiosSetup` target in any state, armed or already consumed by a boot into
  firmware setup: clear it by hand by setting `BootSourceOverrideEnabled` to
  `Disabled` and `BootSourceOverrideTarget` to `None`, with the `If-Match` of
  a fresh read of the System;
- the system cannot be armed in UEFI mode or does not offer `UefiHttp`. The
  BMC's `BootSourceOverrideMode` is the override's mode: `Legacy` refuses,
  `UEFI` passes, and no mode passes only when the BMC lists `UEFI` in
  `BootSourceOverrideMode@Redfish.AllowableValues`. The arm must still read
  back `UEFI`, and the restore reads back cleared with `UEFI` or no mode;
- Secure Boot is on. The worker does not turn it off: that takes a boot of
  its own;
- `Boot.Certificates` is absent, cannot be read, or holds more than the
  read's bounds;
- the site's boot root is not one PEM certificate with the configured
  fingerprint;
- the firmware needs preparing and the worker cannot do it. The message
  names the setting, or says why there is none, and asks for it to be turned
  on in the BIOS setup by hand. That is when the BMC serves no BIOS settings
  object or attribute registry; the registry describes no HTTP boot setting,
  or more than one; the setting is read-only, hidden or greyed out, also
  through another setting such as the network stack; its values do not
  plainly mean enabled and disabled; another BIOS change is pending; or the
  BMC offers no `ForceOff`;
- an earlier operation powered the server on for the setting and it did not
  apply, and the BIOS settings have not changed since, as
  [Preparing the firmware](#preparing-the-firmware) says;
- the operation's deadline leaves too little time to prepare the firmware and
  then boot;
- the boot endpoint is unreachable, fails TLS verification, or serves another
  loader than the site's build expects. The last is what a run meets while
  the endpoint and the site are on [different builds](#following-a-build);
- the window request does not validate, or the operation's deadline would
  leave less than 10 minutes of the fetch window once the server is ready;
- the boot endpoint refuses the window (`MediaWindowRefused`). Its 409
  covers a live window that already holds the Device or one of its boot
  MACs and an endpoint with no room, and its 501 an endpoint with installs
  off. An installer that no endpoint process served for the 45 seconds the
  worker asked is named on its own: `the boot endpoint serves another
  installer than this site's build expects`. A running server with no root
  enrolled has by then been sent no enrollment and no reset;
- the operation's deadline passed before any site process began it
  (`Stale`). The site records in the cluster that it began an install
  before the install's first effect, so an install with no such record was
  sent nothing. An install that has the record and no journal is not a
  refusal: see
  [Failure, undo and restart](#failure-undo-and-restart).

A worker that resumes before the arm reads the server again and applies the
same checks before it writes: power, the boot override, Secure Boot,
`Boot.Certificates` and the endpoint's loader. It also refuses boot settings
that no longer match the ones it recorded.

### Refused after the first write

These refusals come after the window is open, and may come after the worker
enrolled the root or powered the server off. The site closes the window and
then removes a root it enrolled and read back. It does not undo the power
off, and the `Failed` message ends by naming what the worker did and did not
undo, for example "the worker powered the server off before failing, and that
is not undone", or "the worker powered the server off and enrolled the boot
root before failing, and that is not undone" when the root could not be
removed. A step whose outcome the worker could not see is named as "may
have".

- the BMC answers the worker's own POST of the boot root with a 4xx other
  than the missing AMI owner GUID, or stopped offering `Boot.Certificates`
  after the read. Nothing was enrolled, and the message says so; enroll the
  root by hand;
- the boot settings changed or the server powered on between the read and
  the arm. The arm was not sent;
- the BMC reports no ETag, or refuses the conditional arm although nothing
  changed, as a BMC with a weak ETag does. The arm was not sent or applied
  nothing.

A failure while the worker prepares the firmware, before the window opens,
reads the power of a server the preparation powered on and forces it off if
it reads on. The message says whether it read off, was powered off again,
or could not be read and may still be on. A server the worker did not power
on is left as it is. The setting and the root are not undone. The message
names the setting, what the worker did and what it may have done, for
example that it may have turned the setting on when the BMC's answer to the
write was lost. A BMC that refuses the write with a 4xx changed nothing, and
the message says so. A worker superseded by a newer operation for the Device
sends nothing more, and the next install or burn-in powers the server off
the normal way if it is still on. **A worker stopped from outside, by a site
shutdown or a newer operation, skips this undo**: a server it powered on may
stay on, with its OS running, until the next operation for the Device powers
it off. Only a passed deadline runs it.

**The undo cannot tell who powered the server on.** Once the worker has
powered the server off after the setting applied, a person may power it on
again. If a later read or step then fails, the undo reads the server on and
forces it off, unless the boot override reads set where the plan journaled
none, as a person's unused setup boot leaves it. The message says the
server read on after the worker had powered it off and may have been powered
on by a person.

A resumed worker that finds the power on journaled but not shown sent counts
it sent only while the server reads on with the boot settings the plan read.
Otherwise it fails, sends nothing, and says it may have powered the server
on.

A firmware preparation that succeeded and an install that then fails for
another reason, such as a window the endpoint refuses, leaves the setting on
and the server off.

### Failure, undo and restart

**A boot override an earlier run left is cleared first.** A run that ended
without its cleanup can leave its HTTP boot URI and override on the server.
Before an install, a disk wipe or a burn-in reads anything else, it looks for
one of Fleet's own: an `HttpBootUri` that is a loader URL of this site's boot
endpoint, of any window, with a one-time override that is armed with the
target `UefiHttp`, or consumed. A consumed override reads `Disabled`, with the
target `UefiHttp`, or with `None`, no target, `Cd`, `Pxe` or `Hdd` on a BMC
that resets it after the boot. The boot secret in the URI shows that Fleet set
it. The run clears the override with the same PATCH the restore sends, guarded
by the ETag of that read, and journals `install-record-clear-leftover`
(`diskwipe-record-` or `netburnin-record-` for the other two) with the old URI, its boot secret left out.
The run's result message says that the override was cleared, and when, whether
the run then succeeds or fails. A URI anywhere else, another target such as
`BiosSetup`, or an override armed for anything but `UefiHttp` is still
refused, and the refusal names the three settings to clear by hand. When the
BMC refuses the clear, the run fails with nothing else sent: no window, no
enrollment and no power action.

**A one-time boot you set by hand on a Fleet loader URL is cleared too.** Fleet
cannot tell a deliberate `Once` with the target `UefiHttp` on a loader URL of
this site's boot endpoint from one an earlier run left. The next install, wipe
or burn-in on that server clears it before it boots. To boot from such an
override, use it before you start one of those. If the server is off and its
BMC hides `HttpBootUri` while off, Fleet cannot see the URL: the run refuses
the pending override and leaves it in place. An override you set on any other
URL is never cleared either: the run refuses it and leaves it in place.

On any failure after the window opens, the site closes the window. If it
armed the override and the restore is not done, it sends the restore again,
which clears the override only if the settings are still the ones it set. A URI the BMC stored with a different
case or an explicit default port still counts as its own. An arm the BMC
took in part, read back with this install's settings in some fields and not
others, also counts as its own: the worker journals that read back as
`install-arm read-back`, fails the install with the arm's outcome unknown
and the fields the read showed, and clears it. While the server is off, a
BMC that hides `HttpBootUri` and still reads the override armed is not sent
a clear, since the worker cannot show whose URI it holds; the message says
the override is still armed. If the override or
the window cannot be shown cleared and closed, the `Failed` message says so.

**The undo changes power in one case only.** When the fetch window ends, the
endpoint never handed out the installer's config, and the worker powered the
server on, it powers it off again, as it was before the install:
`GracefulShutdown` with the 2-minute wait, then `ForceOff`. It leaves the
power alone when the server was on before the install, since the install
powered it off and firmware may have booted the old OS, and when a newer
operation holds the Device. Just before the power off it reads the closed
window again, and leaves the power alone if the config was handed out or the
installer reported after all, or if it cannot read the window as closed. The
endpoint records that it hands the config out before it sends the first byte,
so an installer that has its config always shows, even when the record of the
complete transfer is late or lost. An endpoint from before `configTaken` was
reported does not say, so the power is left alone then too. The message says
which.
Every other failure leaves power as it is.

**A boot order the arm changed is put back when the BMC allows it.** Some BMCs
add a boot option for the HTTP boot and leave it first. When that read shows the
installer's config was never handed out, the worker restores the `BootOrder` it read before the
install, with the added option last, and sends nothing when that is already
the order. Some BMCs, such as the Supermicro AS-1126HS-TN's, show `BootOrder`
and refuse to change it: they answer 400 with `PropertyUnknown` for
`BootOrder`, and `PropertyNotWritable` counts the same. An answer that also
carries any other message does not count, since the refusal may pass. The
worker does not send a refused change again, and the message says that this
BMC refused to let Fleet change the boot order. A later boot or a successful
install may put the OS first again. Until then, each boot may try the network
before the disk. That is slower, but an OS on the disk should still start. The
worker does not disable or delete the added option.

A failure while the worker prepares the server closes the window, which is
already open, and clears no override, since nothing is armed. It does not
change power and does not remove the root. The install fails as unproven
when the enrollment's answer is lost, when the BMC accepts the root but no
read within 10 seconds shows it, or when the server cannot be shown powered
off. The message says which, and what the worker did or may have done to the
server. An enrollment that was never sent is reported as not sent, never as
an unknown outcome. Only the answer to the POST itself counts as a refusal:
when a resumed worker's read of `Boot.Certificates` is refused, with a 401,
403, 404 or 429, the earlier POST's outcome is still unknown, and the message
says the worker may have enrolled the root.

The worker fails when:

- the installer reports `failed:<code>`;
- the fetch window, 20 minutes, ends before an installer reported. The message
  says whether the config was consumed or handed out, and
  otherwise how far the boot got: firmware fetched the loader and the endpoint
  had recorded no fetch of the config; no request for the loader reached the
  endpoint and the BMC still shows the one-time override; or firmware took
  the override and no request for the loader reached the endpoint, as when
  it refuses the endpoint's certificate or cannot reach it. The endpoint
  records requests, not TLS handshakes, so it cannot tell those two apart.
  An override that still reads `Once` does not show that firmware skipped it,
  because some BMCs keep showing it after firmware takes it (see
  [the AMI MegaRAC notes](#override-write-back-on-ami-megarac)). Firmware
  either skipped the override and booted from its boot order, as when HTTP
  boot is off in its BIOS settings, or tried a network boot that never
  reached the endpoint: no DHCP address on the boot NIC, no route, or a
  refused TLS handshake. The message asks for all three to be checked.
  When the BMC cannot show its boot settings, the message says whether
  firmware took the override is unknown.
  When no loader was requested and the firmware's HTTP boot option for the
  arm is bound to another NIC than the boot interface, the message names
  both MACs. Some BMCs, such as the Supermicro AS-1126HS-TN's, bind an
  `HttpBootUri` arm to the first NIC whatever the install asked for, so the
  network on that NIC must reach the boot endpoint, or the boot interface
  must be that NIC. The worker learns the NIC from the System's
  `BootOptions`: at each poll of the fetch window until
  it finds it, the loader is served or the window ends, it looks for the option whose `UefiDevicePath` carries this
  window's loader URL and journals the MAC of its `MAC(...)` node as
  `install-arm NIC`. Neither the URL nor its secret is journaled or shown.
  This is a diagnosis, never a refusal: the other NIC may reach the boot
  network too. A BMC that lists no such option, or fails the read, leaves
  the message as it was. Redfish offers no way to steer the arm to a NIC;
  `UefiBootNext` to the boot interface's own HTTP boot option would take its
  URL from DHCP, not the window's loader URL;
- the endpoint takes a first-boot report before the disk boot;
- the window closes;
- the endpoint no longer holds the window the operation opened: the window
  was deleted, or another one was opened under its key;
- the server stays off without `written`;
- the report does not match;
- the deadline passes, 60 minutes for a staff install.

Once the first-boot report is verified, the install succeeds. If the window
then will not close after three tries, the evidence records
`install-close failed; the window expires on its own` and the install still
succeeds.

#### A power on the BMC answers with HTTP 503

Some BMCs answer a `Reset On` with HTTP 503 while they are busy, as just
after a shutdown or an arm. The worker sends the same `Reset On` again at
each poll, every 5 seconds, for up to 2 minutes. Repeating `On` is safe: a
server that is already on stays on. Before each repeat the worker checks:

- that no newer operation holds the Device;
- the power state and the boot override, when the BMC can show them. A server
  that reads on is not sent another power on. One that reads off is sent it
  only while it still holds this install's one-time override, or, for the
  disk power on, no override. Otherwise the install fails, so the power on
  never boots what someone else armed;
- the window, as before the first one. If the endpoint served this window's
  loader, the boot began, whatever the BMC answered, and nothing more is
  sent.

After a 503, only a server that reads on or a delivery from this window shows
that the boot began. An override that is gone does not: the BMC may have
dropped it and left the server off. When the override reads consumed and the
BMC still stores this install's URL, the server may be starting, so the worker
sends nothing more and waits for that proof until the 2 minutes end. A worker
stopped in that wait and resumed goes on waiting until 2 minutes after the
recorded send, and sends nothing.

A person who powers the server on within those 2 minutes is taken for the
worker's own power on. If the fetch window then ends with nothing having
fetched the installer's config, the worker may shut the server down again; see
[failure, undo and restart](#failure-undo-and-restart).

The power on that applies a firmware setting is repeated only while a read
shows the server off, with no override and the boot settings the plan read.
No other reset is ever repeated: a second `ForceOff`, restart or power cycle
could stop a server that came up in between.

If the BMC answers 503 for the whole 2 minutes the install fails. It does not
wait out the fetch window, because the BMC never accepted a power on that a
later delivery could confirm. Any other failed answer, such as a 500 or none
at all, is not repeated.

#### An arm the BMC cannot show

Some BMCs accept the arm with a 2xx and then fail every read of the System
with a 5xx until the BMC restarts, while they hold the HTTP boot override.
The worker reads the settings back after the arm, so it cannot see them.
When the PATCH was answered 2xx and that read fails with a 5xx or a
transport failure, the worker journals `install-arm acknowledged` and
leaves `install-arm` itself not done. It then sends `Reset On` as usual. If
the BMC still cannot show the power after 10 seconds, the power on counts
as sent, and the endpoint's evidence decides:

- the loader served from this window's URL proves that firmware took the
  arm, and `install-arm` is journaled done once the installer reports
  `written`. The install goes on as above;
- no request for the loader by the end of the fetch window fails the
  install: `no request for the loader reached the boot endpoint, and the BMC
  accepted the HTTP boot arm but could not show its boot settings after it`.
  The undo sends the normal clear, with `HttpBootUri` null, and says so if
  the BMC still cannot be read.

Every clear the worker sends names `HttpBootUri`, null or an empty string,
because a BMC can leave the URI and the `UefiHttp` target armed after a
clear that omits it. Anything else keeps the arm's outcome unknown, and the
server is not powered on: a PATCH answered with a 5xx or lost, even if the
BMC applied it; a read that shows other settings; a 4xx, 412 or a missing
ETag, as before. The same applies to the burn-in's arm. The boot diagnostic
is unchanged.

The worker does not compare the endpoint's clock with the site's to order the
report after the disk boot. A report taken before the disk power on fails the
window check the site makes just before sending it. The endpoint's report
time must fall within the 60-minute report deadline, with 1 minute of clock
skew allowed, the same skew custody allows. A report stamped later fails with
"the first-boot report was received after the report window's deadline".

A worker that resumes in the same site process, after it was stopped and
before the arm, does not repeat the enrollment: it reads `Boot.Certificates`
and goes on only if the root is there. It does send the power off again. If
the server reads off it sends no reset; if the server still reads on it
sends `GracefulShutdown`, and `ForceOff` after the wait, a second time.

The site store lives in memory, so after a site restart the journal is
gone. What is left is the begun record: before an install's first effect on
the server or the endpoint, the site writes to the install's handoff status
that it began it, and waits for the API server to confirm the write. See
[the begun record](site-execution.md#the-begun-record). A new site process
reads it:

- If the handoff already carries this assignment's result, the site adopts
  it and runs nothing.
- If there is no begun record, no site process sent anything for the
  install. Before the deadline the new process runs it from its first step,
  however long ago it was admitted. This is what happens to an install
  created while the site was rolling out: it runs once the new process is
  up, also for a server that is powered on. After the deadline it ends
  `Stale`, with nothing sent.
- If there is a begun record, an earlier process began the install. The new
  process never runs it again, however soon it starts. It recovers it, and
  the install ends `StepFailed`, or `DeadlineExceeded` after the deadline,
  with the outcome unknown:

| What the recovery finds | What it does |
| --- | --- |
| The endpoint still holds the operation's window | Closes the window and clears an override that is still the install's. It never powers the server on or off. A customer install's window closes only for its owner, so the new process closes it with the owner the endpoint reports for it |
| The endpoint cannot be reached | Keeps asking for 2 minutes, then sends the server nothing. It still asks the endpoint to close the window, so a retry does not wait for the window to expire. The endpoint refuses that close for a customer install's window it could not show, and that window stays open until it expires. The message says whether the window was shown closed, and `The server's power and boot override were not read`. The same, without the 2 minutes, when the BMC checks fail |
| No window, and an override or HTTP boot URI is pending | Sends nothing. The endpoint lost the window of an install that armed the server, and the worker cannot prove the override is its own, so it leaves it: `clear the boot override before running the install again` |
| No window, no override pending, and the server is on | Sends nothing. The server may be running the installer or the OS the earlier process booted. The same when the power state cannot be read |
| No window, no override pending, and the server is off | Sends nothing. Nothing is left to undo, and the disk may still have been written: `That does not show that nothing ran` |

The last row used to end `Stale`. It is the case where the site and the
endpoint both restarted after the installer finished and the restore ran:
the server looks untouched and its disk holds a new OS. With the begun
record it ends unknown, so a release does not free the server's boot
address and network claims as if nothing had happened.

An install interrupted while the worker prepared the firmware, before its
window opened, is recovered the same way and ends unknown. Its message says
whether the server is on. The firmware setting the earlier process wrote is
left as it is, and the next install finds and adopts it as
[Preparing the firmware](#preparing-the-firmware) describes.

The site Deployment uses `Recreate`, so any change to it replaces the site
process and drops its journal. The old process drains first: a running
install goes on to its end for up to 30 minutes before the process exits,
and an install that needs longer is cancelled and then recovered by the new
process as a restart is. A crash or a lost node gets no drain. In both
cases the install ends `Failed` with the outcome unknown and stays failed.
An install created during the rollout is different: nothing began it, so
the new process runs it.
See [rollouts and restarts](site-execution.md#rollouts-and-restarts) and
[a build published during an operation](#a-build-published-during-an-operation).

The first rollout of a site build that writes the begun record has a
one-time requirement: see
[rolling out the begun record](site-execution.md#rolling-out-the-begun-record).

### From a customer's Installation to its operation

A customer's failed Installation says what happened in a fixed sentence. The full
message is in the status of its `DeviceInstallation`, in the provider project.
The operation carries the Installation's UID as a label:

```sh
uid=$(kubectl --kubeconfig <consumer> -n <namespace> get installation <name> -o jsonpath='{.metadata.uid}')
kubectl --kubeconfig <provider> -n <provider namespace> get deviceinstallations \
  -l fleet.datumapis.com/installation-uid="$uid" \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.status.reason}{"\t"}{.status.message}{"\n"}{end}'
```

The device-operations viewer role may read it. When custody refused the operation,
the manager's log can say more: look for `the operation is not admitted` with the
operation's name. An Installation that Fleet refused before it made an operation
has none. For the reason `UnsupportedInstallation`, look for `installation
refused` with the Installation's name in the manager's log.

### Installer failure codes

The installer posts one code with `failed`, and the `Failed` message reads
`the installer failed before writing the disk: <code>`. The full error,
which may hold URLs, is printed only on the server's console.

Every refusal about one disk names it. A `target-` code that carries no more
detail names the serial of the disk the installation targets. A refusal over an
LVM or md member, or over another disk, names the device the kernel gave it,
its NVMe serial when it has one, and the reason: another member of the volume
is on it, the rest of the volume is on no visible disk, it may hide a missing
member, it reports no capacity, its partitions are not shown, or it could not
be read. `disk-probe-failed` names the device that could not be read, when one
device was at fault.

`target-disk-member` for a filesystem the target shares with another device
also names that device. The installer posts the target's device, the other
device, the serial of the NVMe disk it is on when it is on one, the shared
filesystem UUID and its type. The message names each, for example `the disk
with serial <serial>, as nvme1n1p2, carries btrfs filesystem UUID <uuid>, as
the target's nvme0n1p2 does`. An old OS mirrored across two disks looks like
this. An install erases no disk but the target, so the other disk's old
contents stay until a [disk wipe](../development/device-custody.md#device-disk-wipes)
that a Fleet admin orders clears its signatures. A wipe needs the BMC to
report the server's drives, which an install does not. A field that does
not fit its form is left out, and an installer from before this change posts
the code alone.

`target-disk-member` for a member signature on the target itself, such as
one half of an old OS's md mirror or an LVM physical volume, names the
target's device, its disk serial, the member type and its UUID, for example
`the target's nvme0n1p1, on the disk with serial "<serial>", is a
linux_raid_member with UUID <uuid>`. `fs-uuid-collision` and
`part-uuid-collision` name the other device and the identifier it already
carries. The full error is on the server's
console. An installer from before this change posts the code alone, and
the [rollout order](../development/https-install-contract.md#rolling-out-refusal-detail)
applies.

A target that holds a stale LVM physical volume or md RAID member is
installed over when every member of its volume group or array is on the
target, and nothing has it active, mounted or open. The installer reads
the LVM and md metadata itself and never activates anything. It refuses
`target-disk-member` when a member is on another disk, naming that device,
its NVMe serial and the volume group or array, and when a member is on no
disk it can see.

An old OS mirrored across two disks still leaves a degraded array on the
target after a [disk wipe](../development/device-custody.md#device-disk-wipes)
clears the other disk: its partner is now on no disk the installer can see,
which it refuses. When staff know the other members are gone, a staff
installation sets `spec.overwriteMembersWithAbsentPartners: true`, and the
installer overwrites a member whose partners are on no visible disk. It
still refuses a member with a partner on another visible disk, and an LVM
physical volume whose volume group's metadata it cannot read anywhere. It
also refuses an md array whose target members are not all active members
of the array's newest generation, since a member the array is missing
could then be on the target.

A missing partner could also sit inside something on another disk that the
installer does not open, such as a logical volume or a LUKS container. So
the opt-in applies only when every signature `wipefs` and `blkid` find on
the other disks and their partitions is a partition table, a plain
filesystem (ext2, ext3, ext4, XFS, FAT, exFAT, NTFS, ISO 9660, UDF or
SquashFS) or swap. Anything else is refused `target-disk-member`, naming
the device: an md member, LUKS, ZFS, btrfs, firmware RAID, a multipath
component, or any type the installer does not know. An LVM physical volume
on another disk is refused too, unless its own metadata shows that it
belongs to no volume group. So are a partition table whose partitions the
kernel does not show, and a disk of any kind that reports no capacity or
whose size cannot be read. An empty removable or USB disk, such as BMC
virtual media, an optical drive and an unused loop, network or RAM disk are
not refused.

The installer cannot recognise everything. A disk or partition with no
signature, such as plain dm-crypt, a LUKS volume with a detached header
or a partly wiped disk, looks the same as a wiped one and is accepted,
so staff must know that the other disks hold no partner. It also does
not look for image files inside a filesystem, for partitions deleted
from a table or that the kernel left out while showing others, or for
disks behind a controller that shows none.

Before you set the opt-in, compare the drives the BMC lists with the disks the
installer sees:

1. Count the server's drives in the BMC, and note each one's serial and size.
   The Device's discovery status lists the same drives, unless the BMC
   reports no storage or more than 32 drives.
2. Run the install without the opt-in. It refuses before it writes, and the
   server's console lists the disks the installer sees, one line each, such
   as `disk nvme0n1, serial <serial>, <n> bytes`. Compare the two lists.
3. Stop if the BMC lists a drive the installer does not show, such as one
   behind a RAID controller, or if you can't account for an empty bay. The
   missing partner may be on it, and the installer cannot refuse a disk it
   cannot see. Wipe or remove that drive first.
   A [release wipe](#drives-behind-a-raid-controller) can erase such a
   drive through the BMC; an installation cannot.

Only a staff installation that uses network boot can set the opt-in; an
allocation's installation and a virtual media installation are refused.
The installation's evidence records
`overwriteMembersWithAbsentPartners`.

Roll out custody, in the manager, before the sites, and set the opt-in
only once a release that carries it has reached the manager, the boot
endpoint and every site. Custody decodes evidence strictly: a site worker
that ships first sends the opt-in, the installer overwrites the disk, and
an older custody then rejects the evidence and marks the installation
failed after the disk is already written. The installer also decodes
strictly, so an older installer refuses an opted-in config and the install
fails closed before it writes anything.

A `written` install lists the members it overwrote in the
`BootWindow`'s `status.installer.overwritten` and in the installation's
evidence as `overwrittenMembers`; see
[installer step 7](../../hack/installer/README.md#what-the-installer-does).
Each member overwritten because other members of its volume were on no
visible disk carries `partnerAbsent: true`.

To prove that every member is on the target, the installer reads the LVM
and md metadata of every other block device and partition the server
shows, and it fails closed. If any one of them cannot be opened or read,
or holds LVM or md metadata the installer cannot parse, the install is
refused `disk-probe-failed` before anything is written, even when that
device has nothing to do with the target's volume. A flaky BMC virtual USB drive or
virtual CD with media inserted is enough. A device that reports a size of
zero, such as an empty virtual CD drive, is skipped. This happens only
when the target holds an LVM or md member; a target with none never reads
another device. The server's console names the device and the read error,
for example `trace the LVM and md members of sdb: read /dev/sdb at 0:
input/output error`. Eject the virtual media or fix the device, then run
the install again.

An md member counts toward its array only if it is from the array's newest
generation: its event count must be the highest of the members on the
target. An old superblock left on another partition of the target, such as
a mirror leg that was failed and replaced, does not fill a role that only
a disk the installer cannot see holds. The install is refused
`target-disk-member` and the message says `only 1 of its 2 members on the
target are from its newest generation`.

The codes for the image download:

| Code | What failed | Where to look |
| --- | --- | --- |
| `image-dns-no-resolver` | The image host is a name and the boot DHCP lease carried no DNS servers, so `/etc/resolv.conf` is empty. Refused before any request | The boot network's DHCP options |
| `image-dns-failed` | A resolver was configured and it said the name does not exist, or the lookup kept failing | Outbound DNS from the boot network |
| `image-connect-failed` | No TCP connection to the image host or a redirect target, on any attempt | Outbound HTTPS from the boot network |
| `image-tls-failed` | The TLS handshake failed, including a certificate the system CA bundle does not trust or that is not yet or no longer valid. A [private image](#private-os-images) is fetched from the endpoint and trusts the boot root only | The server's clock, an intercepting proxy, or the mirror's certificate |
| `image-redirect-refused` | A redirect to a non-https URL, or more than 5 | The image URL |
| `image-request-failed` | The connection was made and dropped, or sent no answer headers for 60 seconds, on the last attempt | The mirror, or a middlebox on the path |
| `image-http-status` | The mirror answered something other than 200 or 206. A 408, 429 or 5xx was retried first | The image URL |
| `image-body-cut-first-quarter`, `-second-`, `-third-`, `-fourth-quarter` | The body was cut short, or sent nothing for 60 seconds, and the last attempt was cut too; the quarter is how far the furthest attempt got | The path to the mirror, or a middlebox that cuts long transfers |
| `image-source-changed` | A resume came back as another object: another length, another `ETag` or `Last-Modified`, or a range not asked for | The mirror replaced the image mid-download |
| `image-stage-failed` | The image could not be written to, or read back from, its RAM staging file | The installer's console |
| `image-digest-mismatch` | The whole staged image is not the pinned SHA-256 | The image reference |
| `image-size-unknown`, `image-too-large`, `insufficient-memory` | Unchanged | |
| `dhcp-lease-lost` | The boot NIC's lease was lost or renewed to another address, before the write | The DHCP server or relay's renewals |

Up to 8 image requests go out in all, first tries and resumes together, 2,
4, 8, 16 and then 30 seconds apart, inside the image client's 30-minute
budget, which an uninterrupted download had before. A request whose lookup
fails for a temporary reason, that cannot connect, that gets no answer
headers within 60 seconds or is dropped before them, or that is answered
408, 429 or 5xx, is tried again. A name the resolver says does not exist,
a certificate failure, a refused redirect, another 4xx and a missing
resolver fail at once. When attempts or time run out, a body
that was cut last reports its quarter, and any other last failure reports
its own code.

A body cut short, or silent for 60 seconds, is resumed with a `Range`
request, sent to the URL the first request ended at after its redirects, so
it reaches the server whose validators were kept. A resume names the strong
`ETag`, or a `Last-Modified` that counts as strong, of the last whole-image
answer in `If-Range`. A `206` is taken only for exactly the remaining bytes
of the same length; a `200`, from a server that ignores the range or whose
object changed, restarts from the first byte at the same length. Only the
size and SHA-256 of the whole staged file decide whether it is kept.

The first lease loss is final. A lease that lapses and is bound again to
the same address still fails the install with `dhcp-lease-lost`, since the
DHCP server may have handed the address to another host in the gap, and
the installer keeps using it until it has posted the failure.

**Known limit.** At its bound the download ends 30 minutes after it
starts, which leaves about 20 minutes of the 60-minute deadline for the
write, the read-back and the first boot.

Each code passes the status contract's `[a-z-]{1,32}` check, which is the
only check the endpoint and the site make, so an older endpoint or site
passes a new code through unchanged. The site already refuses an endpoint
that serves an installer other than the one its build was published with.

### Erase codes

A [release wipe](site-execution.md#release-wipes) ends with one of these codes
when the installer refuses or stops it. The `wipe-disk-` codes of a disk wipe
apply too: `wipe-disk-absent` is a planned disk the server does not have, and
`wipe-disk-changed` a disk that changed during the erase.

| Code | What happened | Was a drive written |
|---|---|---|
| `erase-disk-unplanned` | The server has a disk the wipe does not plan. The message names it; see [a disk the wipe does not plan](#a-disk-the-wipe-does-not-plan) | Not at the start. A disk that appears later also stops the erase, and the message then counts the finished drives |
| `erase-disk-size` | A planned disk has another size than the plan | As above |
| `erase-capacity-unallocated` | A planned drive has capacity outside every namespace, which a deleted namespace can leave holding data | As above |
| `erase-namespaces-hidden` | A planned drive has a namespace the erase does not cover: allocated and not attached, or attached with no disk the server shows | As above |
| `erase-drive-unreadable` | The installer could not read a planned drive's namespaces and capacity from its controller | As above |
| `erase-sanitize-unsupported` | A drive planned for a block erase does not support one | As above |
| `erase-sanitize-unverifiable` | A drive planned for a block erase does not say what its erased blocks read as, so a read back could not prove the erase, or a drive planned for a Canary check has fewer 1 MiB ranges than samples | As above |
| `erase-sanitize-failed` | The drive refused or failed its block erase, or its sanitize status could not be read. A failed sanitize leaves the drive refusing reads and writes until another sanitize succeeds | Perhaps |
| `erase-not-authorized` | The site did not let the installer write | No |
| `erase-failed` | A disk could not be written, flushed or read | Yes |
| `erase-readback-mismatch` | A disk did not read back what was written, a block erased disk read back a byte that is not the erased value, a Canary marker survived the block erase, or a Canary marker did not read back before it. Replace the drive | Yes |
| `erase-revoked` | The window closed or the endpoint refused a report. The installer does not post this one, so only the console shows it | Perhaps |
| `erase-endpoint-silent` | The endpoint took no report for 30 minutes | Yes |
| `erase-time-limit` | The time the cleaning policy allows ran out | Yes |

### A disk the wipe does not plan

The wipe plans the drives the BMC reports. When the installer finds another
disk, it erases nothing and names the disk in the `DeviceWipe` message, for
example:

```text
the installer refused the erase: erase-disk-unplanned (sda, sata, 240057409536 bytes, serial "SYNTH0001", model "ATA Example SSD"); no drive was erased
```

The name is the kernel's (`sda`, `nvme2n1`), then whatever the kernel shows:
how the disk is attached, its size, serial and model. The boot endpoint logs
the same detail with the `erase-status` event, under `disk`, `diskSizeBytes`,
`diskSerial`, `diskModel`, `diskVendor` and `diskTransport`. A message with
the code alone comes from an installer or an endpoint that does not record the
disk.

Then do one of these, and wipe again:

- **The disk holds customer data**, such as a data drive the BMC does not
  report: get it into what the wipe plans. The plan holds the drives in the
  server's inventory, so make the BMC report the drive and let discovery read
  it again, and check that the cleaning policy covers it.
- **The disk is not part of the server**, such as a USB stick (`usb`) or an
  M.2 boot drive left from a build: remove it, or turn it off in the firmware
  setup.

An NVMe name with no size, such as `nvme3`, is a controller that shows no
namespace. Treat it as a drive the wipe cannot see into.

### Drives behind a RAID controller

Some servers have drives behind a hardware RAID controller that the host
does not address while the controller holds them, so the installer cannot
erase them. A release wipe, and a recovery's wipe, erases such a drive
through the BMC instead, with the drive's Redfish `SecureErase` action.

Discovery records a drive as `behindRAIDController` when the Redfish storage
that lists it has a controller that builds RAID volumes (it lists a RAID type
other than `None`, or the storage offers an OEM `CreateVolume` action under
itself, as a Supermicro HA-RAID controller does), that storage holds no
volume, and the drive sits
under `/redfish/v1/Chassis/HA-RAID.*/Drives/`, the layout the site erases.
Discovery does not read the controller's passthrough mode, so a HA-RAID
controller in passthrough with no volume still marks its drives. Those drives
are then erased through the BMC, with the same evidence, and the installer
refuses to install to them. A drive under a controller that holds a volume, or
at any other path, is still a drive the host addresses, and the installer
erases or refuses it as before. A cleaning
policy covers such a drive only with a rule whose match names
`attachment: RAIDController`. That rule must list only `BMCSecureErase` and
verify by `BMCTask`; a rule that names no attachment covers only drives the
host addresses. For example, with a synthetic model name:

```yaml
spec:
  assurance: Purge
  rules:
    - name: raid-boot
      match: {protocol: NVMe, mediaType: SSD, attachment: RAIDController}
      methods: [BMCSecureErase]
      verify: {mode: BMCTask}
      timePerTiB: 30m
    - name: nvme-ssd
      match: {protocol: NVMe, mediaType: SSD}
      methods: [BlockErase, Overwrite]
      verify: {mode: Full}
      timePerTiB: 1h
  qualified:
    - model: EXAMPLE-BOOT-1920
      firmware: [EX10]
      methods: [BMCSecureErase]
```

`BMCSecureErase` counts as a Purge, and like every Purge method it runs only
on a model and firmware the policy qualifies for it. The qualification is
the operator's claim that the BMC's secure erase on that model purges the
drive. Fleet cannot read the drive back, so the BMC task's completion is the
only proof the custody evidence carries. Qualify a model only after you have
confirmed what its BMC's erase does.

A wipe plans each hidden drive from the current discovery status, and
refuses the plan, so the server is held, when a hidden drive is a member of
a volume, is missing or absent, or no rule covers it. A wipe whose every
planned drive is hidden is refused too, because the site erases hidden drives
only in a wipe that also boots the installer. Disk wipes and installations
refuse a hidden drive.

The site erases the hidden drives only while the server is held in Fleet's
installer:

1. The site checks that the BMC runs no task, because the boot powers the
   server off. A running task fails the wipe before anything is sent.
2. It boots the server once into the installer, as for any release wipe,
   whether the server was on or off. The installer is given only the drives
   the host addresses. It reports ready, writes nothing, and waits for the
   site's authorization.
3. The site waits up to 5 minutes for the BMC to list every hidden drive and
   to run no task. Some BMCs list these drives only once the host's firmware
   has started the RAID controller, and a BMC may first give no size or no
   readable answer. A drive that still can't be read then fails the wipe with
   nothing erased.
4. It has the BMC erase the hidden drives, one after the other.
5. It authorizes the installer to erase the other drives.

The installer waits at most 30 minutes for its authorization, so steps 3 and 4
must end within 25 minutes of its ready report, for all hidden drives together.
The site sends no erase after that and stops following one that still runs, and
the wipe fails. The cleaning policy's `timePerTiB` does not extend this time.
Once the installer is authorized, the site sends no BMC erase, because the
installer powers the server off when its own drives are erased.

Before the first erase, the site runs the checks in steps 1 and 2 below on
every hidden drive it has yet to erase, so on a wipe's first run a drive
refused there leaves every drive untouched. Just before each drive's own erase
it checks that drive again. It also checks that the server is on, that the
BMC's `LastResetTime`, where it reports one, has not changed, and that the
installer still waits in the open window and is not authorized. It checks the
hold again after the last erase. A later check, the erase request or its task
can still fail after earlier drives were erased, and the result then names
those drives.

**Known limit.** These checks do not prove that the installer still runs. The
boot endpoint records its first ready report and not the repeats, so a server
that was reset since looks the same there. A changed `LastResetTime` shows the
reset, but only on a BMC that reports one, and only from the first reading of
the site process that runs the wipe. A process that takes over has none from
before.

For each drive the site:

1. Finds the drive by serial in the BMC's storage under its RAID
   controller, and checks its size against the plan.
2. Refuses to send the erase if that storage holds any volume, if the
   drive's path is not under `/redfish/v1/Chassis/HA-RAID.*/Drives/`, if
   the path is an NVMe backplane drive or names `NVMeSSD`, or if the BMC's
   task service has a task that has not finished. Fleet never deletes a
   volume.
3. Records the drive, the serial number and size the BMC lists for it, and
   the time before it posts `{}` to the drive's `Drive.SecureErase` action,
   then records the task the BMC returns, from the body or the `202`
   answer's `Location`. A `Location` on another host or port names no task.
4. Waits for the task, until the 25 minutes end. A task under
   `/redfish/v1/TaskService/Tasks/` must reach `Completed` with no
   `Critical` status. Any other path is a task monitor, followed while it
   answers `202`. When it answers `200` or `204`, its task state must read
   `Completed` with no `Critical` status. An answer with no task state is
   read through the task a `/redfish/v1/TaskService/Tasks/<id>/Monitor`
   path names, and any other monitor's answer without one fails the wipe.

The wipe fails, with the drives the BMC already erased named in its
evidence, if the BMC returns no task, the task ends in `Exception`,
`Killed`, `Cancelled` or `Critical`, has no state the site can read, does
not end in time, or a monitor answers another code below 500, or 501. While a
read gets no answer or another 5xx, the site reads again until the 25 minutes
end, and sends no second erase. So a monitor that never answers anything but
500 costs those 25 minutes. When its path names a task, the site reads that
task meanwhile and stops early if it failed. It takes a completed erase only
from the monitor. A wrong TLS key fails the wipe at once. After a refused login the site
reads the task again a minute later, within the 25 minutes, and a second refusal
before a read succeeds fails the wipe. A task does
not name its server, so another system's identity fails the wipe at the next
check of the server, once the task ended. Around each erase, the site repeats
the checks of the drive and of the hold for up to 5 minutes when the BMC fails
to answer them. The evidence records
each hidden drive's path, the serial number and size the BMC listed there,
its task, the task's state and status, and when the site sent the erase and
saw it finish. Custody closes the cleaning gate only with the installer's
evidence for every visible drive and, for every hidden one, a completed BMC
task for a drive listed with that drive's planned serial number and size.

A wipe that fails while the BMC may still be erasing a drive closes its window
and leaves the server on, because a power off could cut the erase off. The
installer then stops. The result says that the undo sent no power off, and how
the power read, because the server may be off for another reason.
An erase counts as running until the BMC shows that it ended, also when its
request failed, the BMC named no task for it, or the wipe's deadline passed.

**Known limit.** A site process that takes over from one whose record is lost
knows of a running erase only from the BMC's tasks. On a BMC without a
Redfish task service it cannot tell, so it may erase the drive again, and it
powers the server off when the wipe fails. After a failed wipe, the release's
next automatic wipe can still cut off an erase on a controller that lists no
tasks, because its boot powers the server off.

A site process that stops and runs the wipe again keeps its record: it
follows the task it recorded, reads it again if it recorded the task as
followed but not its outcome, and sends no second erase. A site that
restarts loses its record:

- **While the installer waits,** the next process no longer holds the evidence
  of the hidden drives, so it erases them again while the installer holds the
  server. It first waits up to 5 minutes for a task the earlier process left
  running. A task that does not end in that time fails the wipe. Recover the
  server once the BMC shows no running task.
- **Once the installer is authorized,** whether it still erases or has
  finished, the next process has the BMC erase nothing. The proof of the
  hidden drives is lost, so the wipe stops and fails, and its evidence names
  none of them. A later wipe has to erase every drive again. To avoid this,
  let such a wipe finish before you restart or update the site.

### Who can order a disk wipe

One Fleet admin with the wipe operator role orders a
[disk wipe](../development/device-custody.md#device-disk-wipes) alone, and no
second person reviews it, so the wipe names a person only as well as the role
bindings do. A wipe from a shared account names the account, a person with two
accounts can order wipes under either, and anyone allowed to impersonate a
holder of the role can order one under that holder's name. Bind the role to
personal accounts, one per person, and grant impersonation only to those who
may order wipes. The audit log keeps the real caller beside an impersonated
one; see the wipe's
[identity limits](../development/device-custody.md#identity-limits).

### The boot entry the installer writes

The installer creates one UEFI boot entry, labelled `Fleet Debian 12` or
`Fleet Talos`, puts it first in `BootOrder` and sets `BootNext` to it. Before
it creates the entry it deletes every entry whose label is exactly one of
these and that starts from a disk, as a
[release wipe](#the-boot-entries-a-release-wipe-deletes) does. So a server
keeps at most one Fleet entry however often it is installed, unless its
firmware rewrites labels: an entry with a rewritten label stays. It also
clears a `BootNext` that names a deleted entry. It reads the entries back and
fails with `boot-entry-failed` if one is still there.
Every other entry is left alone, such as one the server's earlier OS created,
a network entry, and one whose label only begins like Fleet's. A Fleet entry
that starts an earlier install on another disk is deleted too. The console log
names each entry it deleted.

When the install then fails, the disarm deletes only the entry this install
created, even when that entry took the number of a deleted one. It does not
restore the deleted entries.

### The boot entries a release wipe deletes

Once every drive is erased and checked, a release wipe deletes the boot
entries that Fleet's installs left. They point at erased disks and would stay
first in the boot order. It deletes an entry only when its label is exactly
`Fleet Debian 12` or `Fleet Talos` and it starts from a disk. It clears a
`BootNext` that names a deleted entry. Every other entry stays: another OS's,
a network entry, and one whose label only begins like Fleet's. A staff disk wipe
deletes none, because it leaves the installed disk alone.

The wipe records what it did in `bootEntries` of its `DeviceWipe` evidence:

```yaml
bootEntries:
  outcome: Clean
  deleted:
  - {number: "0004", label: Fleet Debian 12}
  bootNext: Cleared
```

| `outcome` | Meaning |
| --- | --- |
| `Clean` | The last read of the firmware found no Fleet entry. Without `deleted`, there was none to delete |
| `Incomplete` | An entry in `left` could not be deleted, or `bootNext: Left` says that the one-time setting still names a deleted entry. The next install tries again |
| `Unknown` | The firmware could not be read, did not finish within a minute, or the boot endpoint did not confirm that the wipe still held the server. The installer's console log says which |

None of these fails the wipe: the drives are proven erased either way. A
missing `bootEntries` means that nothing recorded it, not that no entry is left.
See [which builds record it](#rolling-onto-the-build-that-deletes-boot-entries-in-a-release-wipe).

If the server loses power after the entries are deleted and before the wipe is
reported, the wipe fails, as it does for any loss before the report. The next
wipe then finds no entry and records `Clean` without `deleted`. The entries
the first one deleted are only in its console log.

### Which boot entry a disk wipe records

A disk wipe records, as a disk's `bootEntry`, the UEFI boot entry the server
would have started from, if that entry starts from a disk being wiped. The
installer reads the boot order from the top and stops at the first active
entry whose GPT partition is on a disk in the server.

It skips an active entry whose partition it cannot find, such as one left by
a disk that was removed, and goes on to the next. So `bootEntry` is not
always the first active disk entry in the firmware's list. The installer logs
nothing about a skipped entry.

When the entry it stops at is on a disk the wipe does not name, or no entry
matches, no disk has a `bootEntry`. An unreadable boot order or partition
list does the same. None of these fails the wipe.

## Configuring a site

A hardware site with none of the settings below runs exactly as before and
offers no install. All of them are optional objects in the Deployment.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-site-https-boot` (`envFrom`) | `FLEET_HTTPS_BOOT_URL` | The loader URL the BMC is armed with, e.g. `https://203.0.113.10/boot/v1/ipxe.efi` |
| | `FLEET_HTTPS_BOOT_ROOT_FILE` | `/etc/fleet-https-boot/root.pem` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN` | The endpoint's evidence origin, e.g. `https://203.0.113.10:443` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE` | `/var/run/fleet/https-boot/token` |
| | `FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE`, optional | `/etc/fleet-https-boot/earlier-roots.pem` |
| ConfigMap `fleet-site-https-boot-root` | `root.pem` | The boot root, mounted at `/etc/fleet-https-boot/root.pem` |
| | `earlier-roots.pem`, optional | The boot roots of earlier builds, PEM certificates only and at most 16, mounted at `/etc/fleet-https-boot/earlier-roots.pem` |
| Secret `fleet-site-https-boot-token` | `token` | The site's own evidence token, or the shared one, 32 to 4096 non-space characters, mounted at `/var/run/fleet/https-boot/token` with mode `0400` |
| ConfigMap `fleet-site-delivery` | `methods` | `[{"method":"NetworkBoot"}]` |

The four required `FLEET_HTTPS_*` keys are all or none. With
`FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE` set, a file that cannot be read or used
makes the site refuse every install, disk wipe and release wipe. Any text
outside the certificates, a comment included, makes it unusable, and so does
an entry that is not a Fleet boot root. Power operations and burn-ins still
run. The refusal and the site's log name the entry and what to correct. The
site logs the SHA-256 fingerprint of each root it loads at start. A partial set
of the four stops the site at start and names the missing keys. None of them is
a digest: a published site image carries the digests of the loader and the
installer its own publish run built, and expects the endpoint to serve those.
See [Following a build](#following-a-build).

Two more keys are optional and belong in no published deployment:

| Key | Content |
| --- | --- |
| `FLEET_HTTPS_BOOT_LOADER_DIGEST` | `sha256:<loader>` |
| `FLEET_HTTPS_INSTALL_INSTALLER_DIGEST` | `sha256:<installer SHA256SUMS>` |

A site image built without digests, as a local build and the simulated
acceptance's are, takes both from these keys. Without them it
still starts and runs power operations, and refuses every install and
burn-in before it reads a credential, with `this site's image carries no
boot digests and FLEET_HTTPS_BOOT_LOADER_DIGEST and
FLEET_HTTPS_INSTALL_INSTALLER_DIGEST are not set, so the site runs no HTTPS
install and no burn-in; …`. An empty digest is never compared with what the
endpoint serves. On a published image each key is an assertion. One that names the build's digest
changes nothing. One that names another, as a value left from an earlier
build does, does not stop the site: it keeps running power operations and
refuses every install and burn-in before it reads a credential, with
`this site's FLEET_HTTPS_INSTALL_INSTALLER_DIGEST asserts sha256:…, and its
build was published with sha256:…; remove the setting, which a published
site no longer needs`.

A hardware site also refuses
`FLEET_HTTPS_BOOT_DEVICE`, `FLEET_HTTPS_BOOT_SOURCE` and
`FLEET_HTTPS_BOOT_TRUST`, which belong to the
[diagnostic](https-boot-diagnostic.md), so a site that still sets any of them
no longer starts. `envFrom` turns every key of `fleet-site-https-boot` into
a variable, so that ConfigMap holds the four settings and nothing else. The
site reads the root once at start and the token on every request. Both come
from optional volumes, so a file that is not there does not stop the site: it runs power
operations and refuses every install and burn-in before it reads a
credential, with `this site's evidence token is unreadable, so the site
runs no HTTPS install and no burn-in: FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE
names a file that cannot be read; create key token in Secret
fleet-site-https-boot-token and restart the site`, or the same for
`FLEET_HTTPS_BOOT_ROOT_FILE`, key `root.pem` and ConfigMap
`fleet-site-https-boot-root`. The site reads the file again only at its next
start. A token or root that is there and malformed stops the site at start,
as a malformed URL does.

The site needs nothing that describes the server. It takes the BMC
endpoint, the Redfish System, the system UUID and the BMC key from the
admitted snapshot, which the coordinator fills from the Device and its
discovery; see
[the snapshot target](site-execution.md#the-snapshot-target).
The server needs one credential entry, its three keys in the Secret
`fleet-site-bmc`, and no SSH endpoint or host key. A site with no route of
its own to the BMC network sets [one proxy](site-execution.md#reaching-bmcs)
for all of its BMCs.

A site with the settings above installs any Device whose snapshot names its
BMC, once staff create the installation, and never names the address the
server connects from. The site takes no enrollment file: one started with
the removed `--config-file` flag stops and names the flag; see
[removed configuration](site-execution.md#removed-configuration).

Before the first install on a server, turn Secure Boot off. The worker
enrolls the boot root and powers the server off
[itself](#preparing-the-server).

The boot network must give the installer what a download needs. Its DHCP
must hand out DNS servers when the image URL names a host, and keep
renewing the lease for the length of an install; the installer keeps its
first address and fails with `dhcp-lease-lost` if the lease goes. The site
must let the boot network send DNS and outbound HTTPS to the image host and
to every host it redirects to. See
[installer failure codes](#installer-failure-codes). An image kept in a
private bucket comes from the boot endpoint instead, so it needs only the
route to the endpoint the install already uses:
[private OS images](#private-os-images).

## The boot endpoint

`fleet-boot-https` takes no source address. `-allow` and `-evidence-allow`
are removed, and it refuses to start with either.

| Flag | Variable | Content |
| --- | --- | --- |
| `-boot-address` | `FLEET_BOOT_ADDRESS` | The IPv4 address firmware is armed with |
| `-max-windows` | `FLEET_BOOT_MAX_WINDOWS` | The most windows, install and burn-in together, live at once: 1 to 64, 4 by default |
| `-installer-dir` | `FLEET_BOOT_INSTALLER_DIR` | The installer files, `/boot/installer` by default. Installs are off when the default directory is absent and was not named, or when the flag is empty |
| `-burnin-dir` | `FLEET_BOOT_BURNIN_DIR` | The burn-in image, `/boot/burnin` by default. Burn-in windows are refused when the default directory is absent and was not named, or when the flag is empty. See the [burn-in contract](../development/https-burnin-contract.md) |
| `-previous-dir` | `FLEET_BOOT_PREVIOUS_DIR` | The boot files of earlier builds that the image carries, `/boot/previous` by default. The endpoint checks every file in it against the digest it is filed under and refuses to start on a mismatch. None are held when the default directory is absent and was not named, or when the flag is empty. See [the boot files of earlier builds](#the-boot-files-of-earlier-builds) |
| `-loader-digest` | `FLEET_BOOT_LOADER_DIGEST` | Optional assertion, `sha256:<hex>`. The endpoint refuses to start when it names another digest than the loader has |
| `-installer-digest` | `FLEET_BOOT_INSTALLER_DIGEST` | The same for the installer's `SHA256SUMS` |
| `-burnin-digest` | `FLEET_BOOT_BURNIN_DIGEST` | The same for the burn-in image's `SHA256SUMS` |
| `-loader` | | The loader file |
| `-root` | | The PEM root built into the loader |
| `-tls-cert`, `-tls-key` | | The serving pair, which must chain to the root and name the boot address |
| `-listen`, `-evidence-listen` | | The public boot listener and the evidence listener |
| `-evidence-token-file` | | The evidence bearer token shared by the sites that have none of their own, `/run/boot-evidence/token` by default. An absent file accepts no shared token. See [evidence tokens](#evidence-tokens) |
| `-site-tokens-file` | | The sites' own evidence bearer tokens, `/run/boot-evidence/sites` by default. An absent file gives no site its own |
| `-windows-namespace` | `FLEET_BOOT_WINDOWS_NAMESPACE` | The namespace, in the cluster the endpoint runs in, that holds the windows and their Secrets: `fleet-boot-windows` by default |
| `-image-buckets` | `FLEET_BOOT_IMAGE_BUCKETS` | Comma-separated Cloud Storage buckets the endpoint reads private OS images from. Empty by default, which refuses every window whose image is `gs://`. It needs an installer. See [private OS images](#private-os-images) |
| `-fresh-reads-per-second`, `-fresh-reads-burst` | `FLEET_BOOT_FRESH_READS_PER_SECOND`, `FLEET_BOOT_FRESH_READS_BURST` | The budget of API reads for requests on the boot port that prove they belong to a window: 10 a second and 20 at once by default. See [what a 503 means](#what-a-503-means) |
| `-probe-reads-per-second`, `-probe-reads-burst` | `FLEET_BOOT_PROBE_READS_PER_SECOND`, `FLEET_BOOT_PROBE_READS_BURST` | The smaller budget of API reads for every other request on the boot port: 2 a second and 4 at once by default |
| `-worker-reads-per-second`, `-worker-reads-burst` | `FLEET_BOOT_WORKER_READS_PER_SECOND`, `FLEET_BOOT_WORKER_READS_BURST` | The budget of API reads for requests that carry an evidence bearer token: 10 a second and 20 at once by default. Nothing on the boot port can spend it |
| `-api-timeout` | `FLEET_BOOT_API_TIMEOUT` | How long one request to the cluster's API may take before the endpoint gives it up and answers 503: 3 seconds by default, at most 30 |
| `-load-timeout` | `FLEET_BOOT_LOAD_TIMEOUT` | The longest one try at loading every window may take: 2 minutes by default, 10 seconds to 30 minutes. See [redeploying the endpoint](#redeploying-the-endpoint) |
| `-health-file`, `-health-interval` | | The endpoint's health, for the readiness and liveness probes, and how often the certificate and the evidence tokens are read again: every 10 seconds by default |
| `-shutdown-delay` | `FLEET_BOOT_SHUTDOWN_DELAY` | How long a stopping endpoint, already unready, keeps accepting and serving requests: 75 seconds by default, at most 10 minutes |
| `-shutdown-timeout` | `FLEET_BOOT_SHUTDOWN_TIMEOUT` | How long the requests in flight then get to finish: 2 minutes by default, at most 20. The Pod's termination grace period must cover both; see [redeploying the endpoint](#redeploying-the-endpoint) |

Each variable is the default of its flag. An unset or empty variable leaves
the flag's own default, and a flag on the command line wins over its
variable. A malformed value refuses the start and names what set it, such as
`FLEET_BOOT_MAX_WINDOWS must be 1 to 64`. A duration is written as Go
writes one, such as `90s` or `1m15s`. A directory named by a variable
counts as named: it must be absolute and hold its image, and a start it
stops says which setting named it, such as `FLEET_BOOT_INSTALLER_DIR names
/boot/installer: httpsboot: the installer SHA256SUMS is unreadable`.

The endpoint is told no digest. It hashes the loader, and the `SHA256SUMS`
of the installer and of the burn-in image, checks every file against the
`SHA256SUMS` that lists it, and names the three digests in its `serving`
event:

```json
{"bootAddress":"203.0.113.10","burnInSHA256SUMS":"sha256:<hex>","event":"serving","installerSHA256SUMS":"sha256:<hex>","instance":"<id>","loaderSHA256":"sha256:<hex>","maxWindows":"4","notAfter":"2027-03-01T00:00:00Z","rootSHA256":"<hex>","windowsNamespace":"fleet-boot-windows"}
```

A directory that is named, or whose digest is asserted, must hold its
image: the endpoint refuses to start otherwise.

The public port answers any address. The loader is public, and a source with
no window gets 404 on every install route. The site worker may use either
listener: the evidence and window routes are served on both, behind the
bearer token.

What protects an install, now that no address is configured:

- **The window.** Install routes answer only while a staff installation's
  window is open: one per Device, at most `-max-windows` live, a 20 minute
  fetch window, and no two live windows share a MAC.
- **The boot secret.** The endpoint mints 128 random bits for each window
  and returns them to the worker, which arms the BMC with the window's own
  loader URL:

  ```text
  https://<boot address>/b/<boot secret>.efi
  ```

  Fetching that URL is the only request that pins a window to a source
  address. The secret is never logged; the journal, the result evidence and
  the BMC audit show the URL with `[redacted]` in its place, plus the
  secret's SHA-256.
- **The pin.** Every later request for the window, and the first-boot
  report, must come from the pinned address. Anything else is answered 404,
  as an unknown path is. The pinned address is in the window status, the
  endpoint's `window-pinned` event and the result's `firstBoot.from`.
- **The MAC list and the capability.** The next script is served only to
  the pinned source, for a MAC the window names. It carries a 256-bit
  capability, and the kernel, the initrd, the config and the installer
  status need it.
- **The config's holder.** The config carries the report token. It is
  served only to a request that presents the capability from the pinned
  address. That holder is served it again until the installer posts its
  first status, so an answer lost on the way costs one more fetch and not
  the install. From the first status on the config answers 410 and its
  plaintext is dropped.
- **The report token.** The first-boot report must carry the token the
  config delivered, compared in constant time.
- **The installer's system-UUID check.** The installer writes nothing unless
  the machine's DMI UUID is the admitted one.
- **The evidence bearer token.** Opening, reading and closing windows needs
  one. A request without one gets 401 whether or not the window exists, and
  a site with its own token reaches only the windows it opened. See
  [evidence tokens](#evidence-tokens).
- **The pinned installer and loader digests**, and TLS to a certificate
  that chains to the root built into the loader.

A caller on the internet who knows a boot MAC, and does not hold the boot
secret, gets 404 on every install route, pins nothing, receives no
capability, config or report token, and cannot stop the real server's
install. The [contract](../development/https-install-contract.md#what-a-caller-without-the-secret-can-do)
has the full account.

**Nothing in front of the boot port may rewrite the client address.** The
pin is the source address the endpoint sees. Behind a load balancer or NAT
that substitutes its own address (SNAT), every caller looks like one
source: once a server pins its window, anything else arriving through that
translator is treated as the pinned server, and `firstBoot.from` on every
result names the translator instead of the server. Expose the boot port
with the client address preserved, for example a pass-through load balancer
or a Service with `externalTrafficPolicy: Local`, and check that
`firstBoot.from` on a first result is the server's own egress address.

Upgrade the endpoint and the site workers together. A worker and an
endpoint on different sides of this change refuse each other at the window
step with "the install window was requested and its outcome is unknown",
before anything is sent to a BMC.

### Evidence tokens

A site worker presents a bearer token to open, read, confirm and close its
windows. The endpoint takes two kinds:

| File | Key in Secret `fleet-boot-https-evidence-token` | Content |
| --- | --- | --- |
| `/run/boot-evidence/sites` | `sites` | Each site's own token, one `<site> <token>` on each line |
| `/run/boot-evidence/token` | `token` | One token shared by every site that has none of its own |

Either may be absent, but not both. A token is at least 32 characters
without a space. A site's name is lowercase letters, digits and `-`, at most
63 characters. Use the site's cell name, the one its operations record as
`status.site`, and don't change it later: a renamed site no longer reaches the
windows it opened before. The name is not a secret, and it appears in events
and on windows. Blank lines and lines that start with `#` are
skipped:

```text
# site   token
site-a   <token of site-a>
site-b   <token of site-b>
```

A window records the site whose token opened it, in `spec.site`. A window
opened with the shared token, or by an endpoint from before this, records
none. Each window answers only the callers it belongs to:

| Token presented | Reaches |
| --- | --- |
| A site's own | The windows that site opened |
| The shared one | The windows that record no site |

Any other window is answered as one that does not exist. The records of what
a window served go to the same callers as the window. The endpoint keeps up
to 64 ended windows for each site.

A live window holds its MACs against every site: two sites that both record
one server cannot both have a window open for it, and the second open is
refused with 409. It holds its Device's name only against windows of the
same site and windows that record no site.

**Keep a site's name when its token changes.** The name is what its windows
record, so a site that is renamed no longer reaches them.

The endpoint reads both files again every 10 seconds and needs no restart. A
change it accepts is logged by each replica, with the names and never a
token:

```json
{"event":"evidence-tokens-loaded","evidenceSites":"site-a,site-b","sharedEvidenceToken":"true"}
```

The `serving` event carries the same two fields. A file that does not
validate, such as one with a short token, a malformed line or one token on
two lines, is refused whole. The replica logs `evidence-tokens-rejected` with the
line number, keeps accepting the tokens it had, and refuses to start if it
is restarted. So a token you remove is still accepted until a file without
it is accepted: check for `evidence-tokens-loaded`.

Two changes that look like a removal are refused in the same way, and the
old token stays accepted:

| Change | Why it is refused | Do this instead |
| --- | --- | --- |
| Taking away the last token there is | The endpoint must have at least one | Add the new token first, then remove the old one |
| Leaving key `token` in the Secret with an empty value | An empty token is a short one | Delete the key `token` while key `sites` holds a valid token |

After any removal, check that every replica logged
`evidence-tokens-loaded`, with `sharedEvidenceToken` and `evidenceSites` as
you expect. Until it does, the removed token still works.

#### Replacing one site's token

No other site is affected, and the site's windows stay reachable.

1. Add a second line with the same site name and the new token. Keep the
   old line.
2. Wait until every replica has logged `evidence-tokens-loaded`. A Secret
   takes up to a minute or two to reach a Pod.
3. Put the new token in the site's `fleet-site-https-boot-token`. The worker
   reads the file for each request and needs no restart.
4. Once the site's Pod has the new token, remove the old line, and wait for
   the event again.

When a token has leaked, replace its line with one for the new token at
once instead. The site's requests are answered 401 until it has the new
token.

#### Moving from the shared token to one for each site

Existing sites need no change when the endpoint is upgraded: the shared
token keeps working while key `token` is in the Secret.

**Sites are kept apart fully only once key `token` is removed.** Until then,
a window that records no site holds its Device's name, and not only its MACs,
against every site. MACs stay shared after that, as above.

Move in this order:

1. **Upgrade the endpoint**, with the `BootWindow` CRD from the same bundle,
   and wait until every replica runs the new version. A replica from before
   it knows only the shared token and answers a site's own with 401. An
   environment that patches the `evidence-token` volume with `items` must
   list the key `sites` too, or drop the patch.
2. **Add key `sites`** to the Secret with a new token for each site. Keep
   key `token`. Wait for `evidence-tokens-loaded` from every replica.
3. **Move the sites one at a time.** Wait until the site has no install,
   burn-in, wipe or erase in progress: its windows from before the move
   record no site, so its own token does not reach them, and an operation in
   flight would find its window missing. Then put the site's own token in
   its `fleet-site-https-boot-token`, and check that its next window names
   the site. The token takes a minute or two to reach the site's Pod. Start no
   new operation at the site from the first check until it has.
4. **Remove key `token`** once every site has moved and no live window is
   left without a site. This lists those that are:

   ```sh
   kubectl get bootwindows -n fleet-boot-windows -o json | jq -r '
     .items[]
     | select(.spec.site == null and .status.closed != true
         and (.spec.reportExpires | fromdateiso8601) > now)
     | .metadata.name'
   ```

   Windows without a site that have ended may stay. Nothing needs them.

With an older CRD the API server drops `spec.site`. The endpoint then
removes the window again and refuses the open with 500 and `the window store
dropped the window's site`, so nothing is installed through a window that
does not record its site. Apply the CRD and send the operation again.

To go back to an endpoint from before site tokens, first put the shared
token back in the Secret and in every site, with no operation in progress.
**Do not go back to the older CRD while a window opened with a site's own
token is live.** The older CRD drops `spec.site`, so the window then records
no site: its own site no longer reaches it, and the shared token does. This
lists the live windows that name a site:

```sh
kubectl get bootwindows -n fleet-boot-windows -o json | jq -r '
  .items[]
  | select(.spec.site != null and .status.closed != true
      and (.spec.reportExpires | fromdateiso8601) > now)
  | [.metadata.name, .spec.site] | @tsv'
```

### Boot windows in the API

The endpoint keeps each window as an object in the API of the cluster it
runs in ([#506](https://github.com/datum-cloud/fleet/issues/506)). A window
outlives the process that opened it, and every endpoint process serves every
open window.

- The `BootWindow` kind in `boot.fleet.datumapis.com/v1alpha1`. A window is
  namespaced and is named by the window key.
- The window store (`internal/httpsboot/apistore`) keeps each window as one
  `BootWindow` and the window's plaintext values in one Secret beside it.
  Each process follows both kinds with a watch and decides from what it has
  loaded. It writes a change only if the window has not changed since it
  read it, so two processes never both take a config or both accept a
  first report.
- The component `config/components/boot-windows`, which `config/boot-https`
  includes: the CRD, the window namespace, the `fleet-boot-https`
  ServiceAccount, a Role and RoleBinding in the window namespace, an
  admission policy that refuses a create or an update of a window, or of
  its status, from any other username, and refuses every update of a window
  that is not an update of its status, and an admission policy that refuses
  every Secret in the window namespace that is not a window's, written by
  the endpoint.

The endpoint has no other store. Its unit tests and the worker's use a store
in memory with the same rules; the binary does not.

Tested: the store against an API server, with the suite the in-memory store
passes, and installs driven through two running endpoint processes with
their real listeners. The process that opened the window stops before or
after the loader fetch and the other serves the rest. A replica that is
told to stop serves a window while it is unready. A kernel download cut by
a stopping replica is fetched again by the rendered script from the other
one. An open is repeated and made across two replicas with different
installers. Writes whose answers are lost, an API server that does not
answer, and a process whose cache is behind are each tested against the
handlers. Not run: the lab acceptance suites since this change, a rollout
on real hardware, and a rollout behind a real load balancer, so the 75
second delay is a default and not a measurement.

#### Namespaces and access

Windows and their Secrets live in one namespace kept for them,
`fleet-boot-windows` in the component, which also creates it. It is not the
namespace that holds the endpoint's serving certificate and tokens. The
endpoint's Role grants every verb it lists on every Secret in that
namespace, because RBAC cannot limit a create or a list by name, so an
admission policy keeps every other Secret out of it; see
[Secrets in the window namespace](#secrets-in-the-window-namespace). The
endpoint is told the namespace by `-windows-namespace`. An environment that
moves it patches the variable, the Namespace, the Role and the RoleBinding
together, and keeps the Namespace's label.

The ServiceAccount stays in the endpoint's namespace. Its Role and
RoleBinding are in the window namespace and nowhere else, so the endpoint's
API credential reaches the Secrets of its windows and no Secret beside the
endpoint. The Role allows:

| Resource | Verbs | Why |
| --- | --- | --- |
| `bootwindows` | get, list, watch, create, delete | The spec never changes, so there is no update. Get and list are also the direct reads that confirm what the cache does not show |
| `bootwindows/status` | update | Every change after the open |
| `secrets` | get, list, watch, create, update, delete | One Secret per window: written at the open, updated to drop a value, deleted with its window |

The environment creates both namespaces. An overlay must not set one
namespace for the whole component, which would put the windows' Secrets
beside the endpoint's own.

The window policy leaves deletion to RBAC, so garbage collection and
namespace cleanup are not blocked. For the same reason it lets through an
update of a window that is already being deleted when the update changes
none of its spec, status, labels or annotations: that is how the garbage
collector removes the finalizer of a foreground or orphan delete. Both
policies name the ServiceAccount's namespace literally, so an overlay that
moves the ServiceAccount must change both. Neither names the window
namespace.

The policy also refuses every update of a window that is not an update of
its status, from every caller, the endpoint included. So a label, an
annotation or a finalizer cannot be added to a window after its create.
The store depends on this: it reads the order two windows were created in
from their resourceVersions, and a window that has no status must still
have the resourceVersion its create returned. To hold a window's delete
open with a finalizer, set it in the create.

#### Secrets in the window namespace

The endpoint's API credential can read, change and delete every Secret in
the window namespace, so a second admission policy admits no Secret there
but a window's. It applies to every namespace that carries the label
`boot.fleet.datumapis.com/window-store: "true"`, which the component's
Namespace does. In such a namespace a Secret is created or updated only:

- by the endpoint's username: every other caller is refused, a cluster
  administrator included; and
- as the Secret the store writes for a window: of type `Opaque`, named
  `boot-window-` and a window key, annotated with the SHA-256 of the
  window's boot secret, and owned by the `BootWindow` of that key and by
  nothing else.

So the credential reaches the plaintext of windows and no other Secret. A
Secret put in the namespace before the policy was applied stays readable
with the credential until it is removed; the policy refuses its next
update. An environment that removes the label from the Namespace removes
the guard.

The policy leaves deletion to RBAC: the endpoint deletes a Secret with its
window, and garbage collection and namespace cleanup delete under their own
identities. It lets through an update of a Secret that is already being
deleted when the update changes none of its type, data, labels,
annotations or owner, which is how the garbage collector ends a foreground
delete. It does not let the garbage collector take a Secret from its
window, so a window deleted with the orphan propagation policy stays in
deletion until its Secret is deleted.

#### The window object

`spec` is what the open records. The API server refuses any change to it.

| Field | Content |
| --- | --- |
| `purpose` | `Install` or `BurnIn` |
| `deviceRef` | The Device as `{apiGroup, kind, namespace, name}`. It holds no object UID |
| `operation`, `fence` | The site's key for the admitted operation, and its fence |
| `site` | The site whose own token opened the window. Absent for one opened with the shared token. See [evidence tokens](#evidence-tokens) |
| `macs` | One to eight boot NIC MACs, lowercase colon form |
| `loaderDigest` | `sha256:<hex>` of the loader the worker asked for. The window's loader address serves it from a replica that holds it; see [the loader a window is served](#the-loader-a-window-is-served) |
| `bootRootSHA256`, `bootAddress` | The boot root, as the lowercase hex SHA-256 of its PEM, and the boot address the opening replica was built for. Only a replica built for both answers the window's loader address |
| `imageDigest` | `sha256:<hex>` of the boot image the window serves: the installer for an install window, the burn-in image for a burn-in window |
| `openedAt`, `fetchExpires`, `reportExpires` | When the window opened, and when its fetches and its report end |
| `requireDiskBoot` | Whether the report waits for a confirmed disk boot. Never set on a burn-in window |
| `requestDigest` | `sha256:<hex>` of the open request, so a repeated open is answered only for the same request |
| `bootSecretSHA256`, `capabilitySHA256`, `reportTokenSHA256` | Lowercase hex SHA-256 of the three values. The values themselves are never in the object |

`status` is a subresource and holds what changes after the open. Once a
status is written, the API server refuses an update that removes it, and
refuses a change that takes back what the table calls settled.

| Field | Content |
| --- | --- |
| `secretWritten` | Set by the write that ends the open, after the window was admitted and its Secret written. Once set it stays set. A window without it serves nothing |
| `source` | The address the window is pinned to. Once set it cannot change |
| `served` | Which of the loader, script, kernel, initrd and config were delivered completely. A flag that is set stays set. `served.loaderDigest` is the loader that was last delivered completely, which is not `spec.loaderDigest` when a replica without that loader served its own |
| `configTaken` | The config was handed out to the window's pinned source. Once set it stays set. The same source is served it again until `installer` or `burnIn` shows a first status |
| `installer` | The last state the installer posted (`Started`, `Written` or `Failed`), its code and the bootstrap digest it wrote. Absent until the installer posts, and never removed. `Written` and `Failed` are final: a status that holds one cannot change |
| `burnIn` | The burn-in state and code, when the run started, the last heartbeat, and the accepted verdict with its arrival time and source. The state goes from `Started` to `Running` to `Failed` and never back, `Failed` keeps its code, and the run start, the verdict, its arrival time and its source cannot change once set |
| `reportPhase` | Set only on a window that requires a disk boot: `AwaitingDiskBoot`, then `DiskBootObserved` once the worker confirmed the disk boot. It never goes backwards |
| `report` | The first install report accepted, without its token. Once set it cannot change |
| `duplicates`, `rejected` | Counters that never decrease. `rejected` stops at 16; `duplicates` has no limit, as in the endpoint today |
| `closed`, `closedAt` | Set together. A closed window stays closed and its closing time cannot change |

The installer's status records no time. The endpoint keeps none for it
today, so the field the kind first proposed was removed rather than left
without a writer. A burn-in's times are kept, because the worker reads its
heartbeat.

A create stores no status. The open ends with one status write that sets
`secretWritten`, and until then the window has none. A reader must treat a
window whose `spec.requireDiskBoot` is set and whose `reportPhase` is empty
as `AwaitingDiskBoot`, never as free to report. The store does. In the same
way an installer that has posted nothing and a burn-in nothing has reached
are left out of the status, never written as empty values.

The store maps the lowercase values the endpoint's window API uses, such as
`written` and `awaiting-disk-boot`, to the kind's names and back. The
window API is unchanged. A counter past what its field holds is stored at
the limit, so it never fails the write that carries it.

The object's times hold whole seconds. The two expiries are rounded up and
every other time is cut down, so a window read back from the API ends up to
a second later than the worker asked for and never earlier, and never ends
in the second it opened in.

These rules guard against a bug in the endpoint, not against the endpoint.
The endpoint may delete a window and create it again under the same name,
which starts from an empty status.

#### The window's Secret

The boot secret, the capability and the rendered config, which carries the
report token, are in a Secret named `boot-window-<window key>` in the
window namespace. The window owns it, so the garbage collector removes a
Secret whose window is gone. An annotation holds the SHA-256 of the
window's boot secret. That ties the Secret to one open: a Secret an earlier
window left under the same key is never read as the new window's, and a
late drop or delete meant for the earlier window does not touch the new
one.

A value is removed from the Secret when the endpoint drops it: the config
once the installer or the burn-in image has posted its first status, the
boot secret and the config when the fetch ends, and everything when the
window closes or expires. The Secret itself stays,
empty after its last value, until its window is deleted. A drop of what is
already gone makes no request.

That is how a dropped value is told from one that is not there yet. A key
the Secret no longer has was dropped. A window that has no `secretWritten`,
or whose Secret is missing, is not a window whose values were dropped: the
store answers that it cannot answer, and the routes answer 503. The repeat
of an open is never answered 200 without the boot secret: it is answered
503 while the first open has not finished, and 409 once the fetch has ended
and the boot secret is dropped. Do not delete a window's Secret by hand:
its window then answers 503 on every route that needs a value, until the
window is closed or deleted.

A close is recorded on the window before its values are dropped. If the
drop fails, the close is answered 503 and the window stays closed; the
repeat of the close, or any later request to the endpoint, finishes the
drop.

#### Several processes

Each process reads from its own cache, which a watch keeps current, and
writes straight to the API server. A read the cache answers costs no
request and may be a moment behind another process's write.

- Every change is a write that names the version of the window it was
  decided from. The API server refuses it when the window has changed, and
  the process then reads the window again and decides again. After eight
  lost writes it decides from a read of the API server made after the
  request arrived, and gives up after eight more, or when the request
  ends. It then answers 503 having changed nothing.
- Every request the endpoint makes of the API server is given up after
  `-api-timeout`, 3 seconds by default, and the route then answers 503. The
  watches are not bounded by it. So an API server that accepts a connection
  and does not answer costs a request 3 seconds, well inside the 60 second
  write timeout of the worker's routes and the time the script and the
  installer allow one try.
- A write whose answer is lost may have landed. The endpoint does not
  guess. The config's take is decided again from a read made after the
  failure, so a take that landed is served to its holder. The write that
  ends an open is checked the same way: when the read shows this open's
  window finished and its Secret in place, the open is answered with the
  window. When the read fails too, the open is answered 503 and nothing is
  removed: the repeat of the open is answered with the window if it
  finished, and the 30 second rule below removes it if it did not.
- A process never reads behind its own writes, and waits for nothing to be
  so. It keeps the API server's answer to each of its writes and direct
  reads beside its cache, and answers from that until the cache shows the
  same state or a later one. That a window it deleted is gone stays its
  answer until its cache has both added and dropped that window: a cache
  that adds the window after the delete does not bring it back, so a
  window that gave way at its open never holds a Device or a slot again.
- A process serves a request from what it holds, and never refuses one
  from it. The one answer it does not give from what it holds is a config
  served a second time, which waits for the same read. Before a route
  answers 404 or 410, or refuses in any way other than 503, it decides
  again from a read of every window that the process started after the
  request arrived. That covers a process that holds no
  window for a key, a boot secret, a capability, a Device or a MAC, and one
  that holds the window in an older state: not yet pinned, its config not
  yet taken, its installer's last status or the disk boot not yet recorded.
  So a booting server is never told 404 or 410 because the process that
  answered had not yet heard what another process wrote, and a config
  whose installer already posted a status to another process is answered
  410, not 404.
- A read made before the request arrived never backs a refusal, however
  recent it is. Requests that arrive together share a read: one read runs
  at a time, and a request that arrives while it runs waits for the next
  one, which every request waiting then shares.
- The reads are bounded, so requests for keys that do not exist cannot
  load the API server, and they are bounded apart, so nobody can use up
  the reads someone else needs. There are three budgets:

  | Budget | Who draws on it | Default |
  | --- | --- | --- |
  | Worker | A request that carries an evidence bearer token | 10 a second, 20 at once |
  | Window | A request on the boot port that presents the boot secret or the capability of a window, or that names a MAC from the address the window is pinned to | 10 a second, 20 at once |
  | Guess | Every other request on the boot port | 2 a second, 4 at once |

  What puts a request in the window budget is something a stranger cannot
  produce: a 256-bit secret, or the address a window is already pinned to.
  A MAC is not such a thing. A request that names a held window's MAC from
  any other address is a guess, and so is one for a window key. The
  process decides this from the windows it holds, so a script request from
  the pinned address that reaches a process which has not yet heard of the
  pin is a guess too: it is answered 503 when the guesses are spent, and
  the loader asks again.
- A request that would need a read past its budget is answered 503, never
  404. So is one whose read fails or times out.
- Only refusals pay for a read. A request the process can serve from what
  it holds costs none, and what it serves may be a moment old: the status
  the worker reads, or a file served to the pinned source just after
  another process closed the window. The worker allows for this where it
  matters: the read that checks a close it just made is repeated before
  the install is failed for a window that still reads as open.
- The record of a file that was delivered is written after the answer, over
  the window the request was answered from, and over a fresh read when
  that write loses.
- Before the store answers for a window whose Secret the cache does not
  show, it reads that Secret, and answers 503 when the read fails. One
  such read answers for a second. A Secret only ever loses values, and a
  Secret that is not there is answered 503, so the reuse can hand out a
  value that was just dropped and never an empty one.
- What a process learned directly answers for two seconds. If the cache is
  still behind it after that, the process reads the API server again
  rather than trust either.
- Until a process has loaded its cache it knows nothing, so the store
  answers that it has not loaded and the routes answer 503. A window is
  never answered as missing because the process has not looked yet. The
  store reports whether it has loaded, for a readiness check.
- The API server keeps one window per key. It cannot keep one live window
  per Device and per MAC, or bound the number of live windows, because
  those rules span objects. So an open writes its window, reads every
  window from the API server, and gives way to each live one that came
  first: it deletes its own window and answers that the Device or a MAC is
  held, or that there is no room.
- Which window came first is the order the API server committed the
  creates in. A window with a status was admitted earlier. A window
  without one has the resourceVersion its create returned, because the
  admission policy lets nothing but a status write change a window, so the
  lower resourceVersion was created first. An open reads the windows after
  its own write, so the later of two opens always finds the earlier one
  and gives way, and the earlier never gives way to the later. Of two
  opens racing for one Device, exactly one is admitted.
- The Secret is written only for an admitted window, and the open ends
  with the status write that sets `secretWritten`. A window that gave way,
  or one a process left behind by stopping in the middle of an open, has
  no `secretWritten` and serves nothing: the repeat of its open, and a
  close of it, are answered 503. The store removes such a window once it
  is 30 seconds old, with its Secret if one was written, so it holds its
  key, its Device and a slot for that long and no longer. Each process
  does this when its watch shows the window and again when the 30 seconds
  are over; there is no periodic scan. The removal and the write that ends
  an open both name the version the window was created at, so exactly one
  of them lands: an open slower than 30 seconds fails with a 503 rather
  than answering for a window that is gone.
- A window that is being deleted is gone to every reader. An open under
  its key is refused by the API server while the object is still there, and
  is answered 503 after that one write rather than tried again.
- A window the store cannot read, for example one whose status holds a
  value this version does not know, is left out of every lookup and logged
  once. It is answered 503 when asked for by its key, and it still holds
  its Device, its MACs and a slot. The other windows are not affected.
- Whether a config is spent (410) is decided by the write that takes it,
  or by a read made after the request arrived, never by a read made before
  either. It is spent once the installer or the burn-in image has posted a
  status. Until then the holder of the capability at the pinned address is
  served it again, and only on a read made after the request arrived: a
  process that has not yet seen the first status must not hand the config
  out again from what it holds.

A window records the digests of the loader and of the boot image it was
opened for. A process serves the window those files and no others: its
loader, next script, kernel, initrd and config all come from the files with
the recorded digests, whether they are the process's own or ones its image
carries from an earlier build. A process that does not hold a recorded
digest answers 503 for the request that needs it, so a server never boots a
loader or an installer its window does not name. It still answers the
repeat of the open, and takes the window's statuses, its confirmation, its
report and its close, which need no file. See
[a rollout to another image](#a-rollout-to-another-image).

The kind records no endpoint instance, and the endpoint reports none in a
window's status. The worker tells the window it opened from another by the
digest of the window's boot secret, which it names when it confirms a disk
boot or closes the window.

### Private OS images

An installation whose `os` download is `gs://<bucket>/<object>@sha256:<hex>`
gets its image from the boot endpoint, never from the bucket directly. The
endpoint reads the object with its own workload identity and streams it to
the server that holds the window. The
[contract](../development/https-install-contract.md#private-os-images)
records the rules and why this design was chosen over signed URLs.

What the endpoint serves, and to whom:

- the window's image URL answers only the source the window is pinned to,
  with the window's capability, after its config was taken, and until the
  installer posts `written` or `failed`, the window closes or its report
  expiry passes;
- every other request for it answers 404 and reads nothing from the
  bucket;
- the installer verifies the image's SHA-256 against the pinned digest
  before it writes any disk, as it does for a public image.

What an environment must provide before a worker sends a `gs://` image:

| What | Detail |
| --- | --- |
| A private bucket | Uniform bucket-level access, public access prevention enforced, no `allUsers` or `allAuthenticatedUsers` binding |
| A Google service account for the endpoint | `roles/storage.objectViewer` on that bucket only |
| Workload identity | The endpoint's Kubernetes service account in `fleet-boot-https` bound to that Google service account with `roles/iam.workloadIdentityUser`, and the `iam.gke.io/gcp-service-account` annotation on it. The endpoint asks the GKE metadata server for its token |
| Egress | The endpoint Pods reach `storage.googleapis.com:443` and the metadata server |
| `FLEET_BOOT_IMAGE_BUCKETS` | The bucket's name, patched onto the Deployment |
| The CRDs | The `BootWindow` CRD that carries `spec.osImage` and the Metal CRD that admits a `gs://` `osReference`, applied before the endpoint rolls |
| The images | Each object uploaded under a name of `[A-Za-z0-9._-]` segments, and the installation's digest taken from the uploaded bytes |

What goes wrong, and where it shows:

| Symptom | Cause |
| --- | --- |
| The open is refused with 400 `the endpoint reads no private image store that holds the window's image` | `FLEET_BOOT_IMAGE_BUCKETS` is empty or does not name the bucket |
| The installer fails `image-http-status` after its retries, and the endpoint logs `image-store-failed` with a `status` | The bucket refused the read: 403 is IAM or workload identity, 404 a missing object |
| The installer fails `image-http-status` and `image-store-failed` has no `status` | No token from the metadata server, or no route to Cloud Storage |
| The installer fails `image-digest-mismatch` | The object is not the bytes the digest was taken from |
| The open is refused with 500 `the window store dropped the window's OS image location` | The `BootWindow` CRD predates `spec.osImage`. The endpoint deleted the window; apply the CRD and the worker's next open succeeds |
| The endpoint logs `image-stream-busy` | A second request for the window's image reached a replica already streaming it. The installer's resume after a cut can meet the old stream before it ends, and is answered on its next attempt |

The image passes through the endpoint once per install, plus any resumes:
up to `FLEET_BOOT_MAX_WINDOWS` images at once, one per window on each
replica.

#### A restart in the middle of an image

The endpoint does not wait for image streams beyond its existing shutdown
budget. A replica told to stop keeps serving for `FLEET_BOOT_SHUTDOWN_DELAY`
(75 seconds), then gives requests in flight `FLEET_BOOT_SHUTDOWN_TIMEOUT`
(2 minutes), and then cuts what is left. A stream in flight when the stop
arrives has 3 minutes 15 seconds to finish. A whole 4.45 GB image takes
about 45 seconds at 100 MB/s and about 4 minutes at 20 MB/s.

What a cut costs the installer:

1. It sees the body end early, or nothing for 60 seconds, and waits 2
   seconds.
2. It asks again from the byte it reached, with `Range` and `If-Range`.
   The bundle's rolling update has another replica ready before the old
   one stops, so the request reaches it and resumes.
3. The cut uses one of the 8 image requests the download may make, and
   the time spent counts against the download's 30-minute budget, which
   does not grow.

If no replica answers, as with an environment that runs one replica or
replaces replicas all at once, each request fails at once and the pauses
between the 8 requests are 2, 4, 8, 16, 30, 30 and 30 seconds: 2 minutes
in all. A replacement that is not ready within about 2 minutes, and a
replica reading its boot files from a cold disk can take up to 5, fails
the install with `image-body-cut-*-quarter` or `image-connect-failed`. The
worker then fails the operation and the install can be run again.

### Deploying the endpoint

The bundle path `boot-https` (`config/boot-https`) is the endpoint's
workload: one Deployment in the namespace `fleet-boot-https`. The publish
run stamps its image by tag and digest. The Deployment passes no argument.
It sets every `FLEET_BOOT_` variable in the table above on the container,
each at the endpoint's default, so an environment changes a setting with a
patch that names the variable:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: fleet-boot-https
  namespace: fleet-boot-https
spec:
  template:
    spec:
      containers:
        - name: fleet-boot-https
          env:
            - name: FLEET_BOOT_MAX_WINDOWS
              value: "1"
```

The Deployment names both image directories, so an image that lacks the
installer or the burn-in image refuses to start, where the endpoint would
otherwise start, report Ready and serve only the loader. It asserts no
digest.

The bundle carries the workload and nothing that names an environment. The
environment supplies the rest:

| The environment supplies | Content |
| --- | --- |
| Namespace `fleet-boot-https` | Created before the bundle path is applied. The bundle creates the window namespace, `fleet-boot-windows`, itself |
| ConfigMap `fleet-boot-https`, key `boot-address` | The IPv4 address firmware is armed with |
| Secret `fleet-boot-https-serving`, keys `tls.crt` and `tls.key` | A leaf for the boot address that chains to the boot root the image was built with |
| Secret `fleet-boot-https-evidence-token`, keys `sites` and `token` | The bearer tokens site workers present: each site's own, and the one that sites without their own share. Either key may be absent. See [evidence tokens](#evidence-tokens) |
| A load balancer in front of port `boot` | It must keep the client address, see above, and spread new connections over the ready replicas |
| A Service that sends only to ready Pods | The default. See [redeploying the endpoint](#redeploying-the-endpoint) |
| At least two nodes the endpoint can be scheduled on | With one, both replicas share it and a node drain or loss stops the endpoint |
| NetworkPolicy, the certificate's issuer, node placement | The environment's choices. A NetworkPolicy must let the endpoint reach the cluster's API server |
| Patches to a `FLEET_BOOT_` variable such as `FLEET_BOOT_MAX_WINDOWS` | Only if the environment needs them |

[What the environment changes with this version](#what-the-environment-changes-with-this-version)
lists what an environment that already runs the endpoint must do.

The Pod does not start until the ConfigMap and both Secrets exist. The
bundle also carries what the endpoint needs to keep its windows in the
cluster's API: the `BootWindow` CRD, the window namespace, the
`fleet-boot-https` ServiceAccount with its token mounted, its Role and
RoleBinding in the window namespace, the writer policy, and a
PodDisruptionBudget. The Deployment runs two replicas. Applying the bundle
needs the right to create a CRD, a Namespace and an admission policy.
`hack/validate-boot-https-render.sh` checks the render.

### Redeploying the endpoint

A rollout of the endpoint does not interrupt an install or a burn-in. An
install whose [private image](#private-os-images) is being streamed may
have that stream cut, and resumes it from another replica: see
[a restart in the middle of an image](#a-restart-in-the-middle-of-an-image). The
windows are objects in the cluster's API, every replica serves every open
window, and the Deployment replaces its replicas one at a time:

| In the bundle | Why |
| --- | --- |
| Two replicas, spread over nodes when the cluster has more than one | One serves while the other is replaced or its node is lost |
| `RollingUpdate` with `maxUnavailable: 0` and `maxSurge: 1` | A new replica is ready before an old one is told to stop |
| A readiness probe that passes only once the replica has loaded every window | A replica takes no traffic before it can answer for the open windows |
| `minReadySeconds: 10` | The Service has started sending to the new replica before the next old one goes |
| A PodDisruptionBudget with `minAvailable: 1` | A node drain evicts one replica at a time |
| `terminationGracePeriodSeconds: 210` | A stopping replica's 75 second delay and 2 minutes for requests in flight, with 15 seconds to spare |

A replica that is told to stop waits for no window. It does three things in
order:

1. It turns unready at once, so the Service and the load balancer start
   taking it out.
2. It keeps accepting connections and serving every request for
   `-shutdown-delay`, 75 seconds by default. A load balancer that sends to
   Pods directly goes on opening connections to a Pod for some time after
   the Pod turned unready, and a connection refused in that time is a
   server's request that failed. Serving them is safe, because the windows
   are in the API and a stopping replica answers for them as any other
   does. Set the delay to at least the time the load balancer in front of
   the boot port takes to stop sending to a Pod that turned unready.
3. It stops accepting, lets the requests in flight finish for up to
   `-shutdown-timeout`, 2 minutes by default, and exits. Most requests end
   in well under a second. The time is for a kernel or an initrd that is
   being downloaded.

It logs:

```json
{"event":"stopping","delay":"1m15s","timeout":"2m0s"}
```

and `requests-cut` if a request was still in flight after the timeout. A
kernel or initrd download that is cut is fetched again by the script, on a
new connection that reaches the other replica.

`terminationGracePeriodSeconds` must be more than the two together, or the
kubelet kills the replica in the middle of step 3. The bundle sets 210 for
75 and 120. An environment that changes either variable patches the grace
period to their sum plus at least 15 seconds;
`hack/validate-boot-https-render.sh` refuses a render where it is not. A
rollout takes at least the delay for each replica, so about three minutes
for the two.

A replica logs `windows-loaded` when it has loaded the windows and turns
ready. It turns ready only with every window and every Secret loaded, never
with part of them.

Each try at that load has a limit, so an API server that accepts the request
and never finishes the answer does not hold the replica unready for minutes.
The first try gets 10 seconds. Each try that runs into its limit doubles the
next one's, up to `-load-timeout`, 2 minutes by default, so a slow answer
that does arrive is not cut every time. Raise it when the log shows tries
that reach the last limit and the API server is only slow. A try that fails logs `the windows could not be loaded from the
API server and are asked for again`, with the kind, the attempt, its limit,
how long the load has taken so far and the reason. The load that then
succeeds logs `loaded from the API server after failed attempts`. A replica
that stays unready and repeats the first line cannot load its windows: the
reason in the line says whether the API server is slow, away or refuses.

A replica tries for as long as it runs and never exits because of it. A
restart would make the same requests, and when the API server is away it
would put every replica in a crash loop, whose back-off then delays the
recovery by up to five minutes after the API server is back.

The liveness probe checks only that the process still writes its health
file. It does not depend on the API server: when the API server is away the
replica answers 503, and a restart would not help. It gives a replica 30
seconds.

A starting replica writes the file only after it read every boot file in
its image and checked each against its digest, about 590 MB for three
generations. That took under half a second where it was measured, with
the image already read once. From a cold disk it is as slow as the disk:
two minutes at 5 MB a second. So a startup probe holds the liveness probe
back until the first write, for at most five minutes, and a replica on a
slow node is not restarted while it is still reading.

#### What a 503 means

A replica answers 503 when it cannot be sure of the answer. It never answers
404 or 410, and never serves a window, from state it knows may be behind.
The cases:

- it has not loaded the windows yet, or the API server does not answer
  within `-api-timeout`;
- it would refuse the request, and the read of the API that a refusal must
  rest on failed or was over its budget. The budgets are in
  [several processes](#several-processes): the worker's requests, the
  requests that prove they belong to a window, and everything else each
  have their own, so a source that guesses cannot use up the reads an
  install or the worker needs;
- a write's answer was lost and the read that would show whether it landed
  failed too;
- the window names a loader or a boot image this replica does not hold, or
  the worker asks this replica to open a window for one it does not hold.
  The second carries the header `Fleet-Refusal` and closes the connection,
  so the worker's next try is balanced again.

Everything that talks to the endpoint asks again after a 503 or a
connection that was refused, reset or timed out:

| Caller | Retries |
| --- | --- |
| Firmware, for the loader | None: firmware asks once. So the loader address of a window always answers with a loader; see [the loader a window is served](#the-loader-a-window-is-served) |
| Firmware's loader, for the next script | 40 tries, 10 seconds each at most, with pauses of 1, 2, 3 and 4 seconds and then 5 seconds: 3 minutes 5 seconds of pauses, and at most 9 minutes 45 seconds with every try at its limit |
| The next script, for the kernel and the initrd | 40 tries for each file in one run of the script, with the same pauses: 3 minutes 5 seconds of pauses for a file, plus the time each try takes, at most 2 minutes for the kernel and 15 for the initrd. A script that gives up exits, and the loader fetches and runs the script again, up to its 40 tries. The fetch window bounds all of it: 20 minutes after the open every file is answered 404 |
| The installer and the burn-in image, for their config | 40 tries with the same pauses, 3 minutes 5 seconds of pauses, also when the answer was cut part way. One try takes at most 2 minutes. Then the documented failure code |
| The installer and the burn-in image, for their statuses | Several tries with a pause, then the documented failure code. A status needs no boot file, so every replica of any build takes it, and a rollout refuses none |
| The installed system's first-boot report | Until the report window ends. A report that arrives before the worker confirmed the disk boot is answered 425, or 503 when the replica is unsure, and both are retried |
| The site worker | Every call it makes of the endpoint: the check that it holds the site's loader, the open, each read, the disk boot confirmation and each close. A call is sent again every 3 seconds for 45 seconds. It never takes a 503 for a missing window, and never for a call that was applied: after the wait the step ends as it does for an endpoint that cannot be reached, failed or unknown and never done. The endpoint answers the repeat of an open with the same window, and the repeat of a confirmation or a close with 204 without applying it again |

The loader, the script and the config share one schedule because they
wait for the same thing: a rollout that still has a replica in service
which does not hold a window's files. The bundle replaces one replica at a
time, so for most of a rollout one replica of each build is in service.
A 503 closes the connection and the next try is balanced again, so a try
soon reaches the replica that holds the files. Each of the three keeps
asking for 3 minutes 5 seconds of pauses alone, in case every try is sent
to the same replica.

A 503 that lasts longer means the API server is away, the endpoint's
access to the window namespace is missing, or no replica holds the
window's image.

#### A rollout to another image

A rollout is built to fail no install and no burn-in in flight. It can
still fail one in the cases listed under
[what can still fail an install](#what-can-still-fail-an-install), and in
no other case this document knows of.

Each boot image holds the boot files of its own build and of the builds
published before it on the same line: three generations with the packaged
build setting, so its own and the two before. A generation is the loader,
the installer and the burn-in image of one build. The limit counts
publishes that change a boot file: a publish that changes only the
endpoint, a site worker or anything else adds no generation, and a
publish that changes one of the three files adds one. A window names its
loader and its image by digest, and every replica serves a window the
files it names:

- a new replica serves a window opened under the build before, with that
  build's loader, kernel, initrd and installer, byte for byte. The config
  is rendered by the installer contract, which does not depend on the
  image;
- a window is never served the kernel, initrd or config of another
  generation. Each of those requests is answered from the digest the
  window records, and a replica that does not hold the image answers 503
  and closes the connection, rather than send another file. The loader,
  the script and the installer each ask again for longer than a rollout
  keeps such a replica in service;
- the replicas of the old build serve their windows as before while they
  run.

So, apart from the upgrade to short loader URLs, the order in which the
endpoint and the site workers roll does not decide whether an install in
flight survives:

| During a rollout | What happens |
| --- | --- |
| A window opened before the rollout, its server not yet booted | Any replica serves it, old or new |
| A worker on the old build opens a window and reaches a new replica | The replica holds the old build's files and opens the window |
| A worker on the new build opens a window and reaches an old replica | The old replica does not hold the new files and answers 503 with `Fleet-Refusal`. The worker sends the open again until a new replica takes it, for 45 seconds |
| A worker on the new build opened its window at a new replica, and firmware's fetch of the loader reaches an old replica | An old replica from before [short loader URLs](../development/https-install-contract.md#the-boot-secret) answers 404, and the install fails at the end of its fetch window. For that one upgrade, roll every endpoint replica first and the sites after. A later old replica serves its own loader, built for the same boot root and boot address, and the window records its digest. The boot goes on. See [the loader a window is served](#the-loader-a-window-is-served) |
| The same window, and its loader, script or installer reaches the old replica for the script, the kernel, the initrd or the config | The old replica answers 503 and closes the connection. Each asks again on a new connection for 3 minutes 5 seconds of pauses, which a new replica answers |
| A worker on the new build while no new replica is ready for 45 seconds | The operation is refused before anything is sent to the server, with `the boot endpoint serves another installer than this site's build expects` or the loader's or burn-in image's form of it. Create it again once the endpoint has rolled |
| A worker on the new build while every replica runs a build from before boot images carried generations | The endpoint has no route to ask which loaders it holds and answers 404. The worker asks again for 45 seconds and then refuses the operation before anything is sent to the server, with `the boot endpoint runs an older build than this site's and cannot say which loaders it holds`. Create it again once the endpoint has rolled |

**Rolling back past short loader URLs: let running installs finish, then roll
back the sites first and the endpoint after.** An older site does not
recognise the short URL as its own, so it does not clear the one-time boot
override of an install it takes over, and later installs on that server are
refused until a person clears it. An older endpoint answers 404 for a short
URL, so an install in flight with one fails.

The last two rows are not installs in flight: nothing was sent to the
server. They are avoided by rolling the endpoint before the sites, which
the bundle order does not enforce.

#### The loader a window is served

Firmware fetches the loader once and does not ask again, so a 503 there
fails the boot. A window's loader address therefore always answers with a
loader that can run the window:

- the loader the window names, when the replica holds it;
- otherwise the replica's own loader, when the replica was built for the
  boot root and the boot address the window was opened for. Every loader
  of that root and address calls the same endpoint and trusts the same
  root, and runs the same script;
- a refusal, 503, only when the replica was built for another boot root
  or boot address. Its loader would call or trust another endpoint.

The window keeps both facts. `spec.loaderDigest` is the loader the worker
asked for, with `spec.bootRootSHA256` and `spec.bootAddress`, the scope
the opening replica was built for. `status.served.loaderDigest` is the
loader that was last sent in full. The site worker reads them: a served
loader that differs from the one it named is accepted only when the
window's root and address are the worker's own, and is then written into
the operation's message, as `firmware was served the loader sha256:<hex>
in place of the sha256:<hex> this site's build named`. A window that
reports another scope ends the operation as unknown.

Firmware that asks for the loader's size first, and is answered by one
replica for the size and by another for the bytes, can be handed a loader
of another length than it was told. Whether it then boots depends on the
firmware. It needs a worker ahead of a replica, a loader that changed in
that publish, and the two requests landing on different builds.

#### What can still fail an install

After the above, a rollout or a publish fails an install or a burn-in in
flight only when one of these happens:

- **More generations than the image carries.** More publishes that change
  a boot file than the image carries, three with the packaged setting so
  more than two, landed between the open of a window and the fetch of its
  config, and each was rolled out. That is at most about 20 minutes, the
  length of the fetch window. No replica then holds the window's image.
- **A scope change.** The publish line's boot root or boot address
  changed. Such a build carries nothing, and its loader is not served to
  a window of the earlier scope; see
  [the boot files of earlier builds](#the-boot-files-of-earlier-builds).
- **A new generation history.** The publish started a new history, which
  the first publish with build records did. Such a build carries nothing.
  Its endpoint still answers a window's loader fetch, and fails only a
  window whose installer or burn-in image is not the new build's own,
  once the earlier replicas are gone; see
  [the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image).
- **A rollback past the window's build.** An older image does not hold a
  newer build's files.
- **A replica that is lost, not stopped.** A node that dies, or a replica
  that is killed without its 75 second delay and its 2 minutes for
  requests in flight, cuts the transfers it was sending. The script asks
  for a cut kernel or initrd again. Firmware does not ask for a cut
  loader again, and an image download from the mirror is the mirror's.
- **A skew longer than the retries.** All 40 tries of one step, over 3
  minutes 5 seconds of pauses, reach a replica without the window's image
  while another replica holds it. Each try is balanced on its own, so
  this needs a balancer that keeps sending one server to the same
  replica, and that replica staying in service that long. An old replica
  stays in service until the replica that replaces the one before it is
  ready, which is seconds for a normal start and at most the five minutes
  the startup probe allows. This bound holds for the next script and the
  config. A kernel or initrd gets longer: the loader runs a script that
  gave up again.
- **An endpoint with no replica ready** for longer than the same retries,
  whatever the cause.

In the first three its server gets 503 until the loader gives up, and the
operation fails when the 20 minute fetch window ends, with `the fetch
window ended with no installer running`. Nothing was written to the disk.
Create the installation or commission again.

#### A replica without a window's boot files

A replica writes one `generation-not-held` event to its log each time it
answers a `GET` for a window's loader with its own loader in place of the
one the window names, and each time it refuses the script, the kernel, the
initrd or the config of a window whose installer or burn-in image it does
not hold. A `HEAD` for the loader writes none, and neither does a loader
request for another boot root or address:

```json
{"event":"generation-not-held","window":"<key>","device":"<namespace>/<name>","source":"203.0.113.20","kind":"loader","named":"sha256:<hex>","outcome":"own-loader-served","served":"sha256:<hex>"}
{"event":"generation-not-held","window":"<key>","device":"<namespace>/<name>","source":"203.0.113.20","kind":"installer","named":"sha256:<hex>","outcome":"refused"}
```

- `kind` is `loader`, `installer` or `burn-in-image`, and `named` is the
  digest the window names.
- `outcome` is `own-loader-served` when the replica answered the window's
  loader address with its own loader, and `served` is then that loader's
  digest. It is `refused` when the replica answered 503 for the script,
  the kernel, the initrd or the config.

`own-loader-served` reports no failure. Every loader of one boot root and
address can run any window, so the server boots from the loader it was
given.

A few `refused` events during a rollout are expected: the server asks
again and reaches a replica that holds the files. Compare `named` with the
`installersHeld` and `burnInsHeld` of each replica's `serving` event. When
no replica lists the digest, the window's server cannot boot, and the
operation ends as the first three cases of
[what can still fail an install](#what-can-still-fail-an-install)
describe. The event is only in the log. The endpoint exposes no metrics
and writes no Kubernetes Events.

#### The boot files of earlier builds

The image keeps its own build's files where they always were: `ipxe.efi`,
`root.pem`, `installer/` and `burnin/` under `/boot`. The files of earlier
builds are under `/boot/previous`, each filed under the digest a window
names it by:

```text
/boot/GENERATIONS
/boot/previous/loader/<hex>/ipxe.efi
/boot/previous/installer/<hex>/{SHA256SUMS,vmlinuz,installer.cpio.gz}
/boot/previous/burnin/<hex>/{SHA256SUMS,vmlinuz,burnin.cpio.gz}
```

`GENERATIONS` is the index. Its first line names the boot root and the
boot address the generations were built for. Each further line is one
generation, the image's own first and then the earlier ones newest first:

```text
scope <sha256 of root.pem> <boot address>
sha256:<loader> sha256:<installer> sha256:<burn-in image>
sha256:<loader> sha256:<installer> sha256:<burn-in image>
```

A build carries earlier generations only from an image whose build record
it verified; see
[the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image).

A file that did not change between two builds is in the image once. Most
builds change no boot file and add no generation: only a build whose
loader, installer or burn-in image differs from the one before does.

The endpoint reads `/boot/previous` when it starts. It checks every loader
against the digest it is filed under and every image against its
`SHA256SUMS` and the digest of that file, and refuses to start when one
does not match. It then logs what it holds with the `serving` event:

```json
{"event":"serving","loadersHeld":"sha256:<hex>","installersHeld":"sha256:<hex>,sha256:<hex>","burnInsHeld":"sha256:<hex>,sha256:<hex>"}
```

Each list starts with the build's own digest. The files are served from
disk, so earlier generations add to the image and not to the endpoint's
memory, apart from about a megabyte for each earlier loader. Checking
three generations at start took under half a second where it was measured.

Each generation that changes both images adds about 195 MB to the image:
about 109 MB for an installer and 86 MB for a burn-in image. An image with
three full generations is about 590 MB against about 205 MB for one. The
number is the build argument `BOOT_GENERATIONS`; see
[the image](https-boot-diagnostic.md#image).

The constant loader address and the
[boot diagnostic](https-boot-diagnostic.md) always get the build's own
loader. Only a window's own loader address serves an earlier one.

#### Windows left behind

Nothing has to be cleaned up by hand:

- A window that has ended, closed or expired, stays as an object so the
  worker can still read how it ended. It holds no slot. Its Secret is
  emptied of every plaintext value at the next window request any replica
  handles.
- The endpoint keeps the 64 most recent ended windows and deletes
  older ones when a new window is opened.
- An open that died between writing its window and writing the window's
  Secret leaves a window nothing can serve. Every replica deletes such a
  window once it is 30 seconds old.
- A window's Secret is owned by its window, so the cluster's garbage
  collector removes it with the window.

Deleting the objects in the window namespace by hand is safe when no
operation is in flight.

#### The boot diagnostic needs one replica

The [HTTPS boot diagnostic](https-boot-diagnostic.md#boot-service) reads
delivery records that each replica keeps in its own memory. They are not in
the API. A diagnostic passes only when one replica answered the worker's
first read, served the loader, served the marker and answered the worker's
later reads. With two replicas:

- it never passes when it should not. A pass needs the loader and the
  marker in the records of the replica the worker first read;
- it passes about one time in four when connections are spread evenly,
  because the server's two fetches must both reach the replica the worker
  reads;
- otherwise it ends with the delivery unknown, when one of the worker's
  reads reached the other replica, or failed with `no complete loader
  delivery and marker from the server within the bound` or `the loader was
  delivered but its marker never arrived within the bound`, when a fetch
  did. Neither says anything about the server.

To run a diagnostic that means something, scale the Deployment to one
replica for its length and back afterwards. Installs and burn-ins in flight
are not affected: their windows are in the API and the replica that is left
serves them.

#### What the environment changes with this version

The first rollout of this version replaces a process that kept its windows
in memory. Those windows are not in the API, so the new replicas do not
know them, and an install or a burn-in in flight at that moment fails with
the endpoint no longer holding its window. The first boot image of this
version also carries no earlier build's files, because the image before it
has none filed by digest, and a window from before names no loader. **Do
that one rollout while no install and no burn-in is in flight.** Later
rollouts need no such care.

In the same rollout, an environment that already runs the endpoint must:

1. Apply the `BootWindow` CRD, the window namespace, the ServiceAccount,
   the Role and RoleBinding and the admission policy with the Deployment or
   before it. They are in the bundle. Whoever applies it needs the right to
   create a CRD, a Namespace and an admission policy. A replica that starts
   without them never turns ready.
2. Let the endpoint reach the cluster's API server in any NetworkPolicy
   that selects it.
3. Remove every flag this version no longer has: `-drain-timeout`,
   `-drain-settle`, `-allow` and `-evidence-allow`. The endpoint refuses to
   start with a flag it does not know.
4. Remove every patch of the Deployment's strategy, replica count,
   termination grace period and `automountServiceAccountToken`. The bundle
   sets them, and the endpoint needs its token mounted. An environment that
   changes `FLEET_BOOT_SHUTDOWN_DELAY` or `FLEET_BOOT_SHUTDOWN_TIMEOUT`
   sets the grace period to their sum plus at least 15 seconds.
5. Remove `publishNotReadyAddresses` from the Service if it was set. A
   stopping replica must leave the Service.
6. Check the load balancer in front of the boot port. It must keep the
   client address, send to ready replicas only, and spread new connections
   over them: the retry of a request has to be able to reach the other
   replica. If it takes longer than 75 seconds to stop sending to a Pod
   that turned unready, raise `FLEET_BOOT_SHUTDOWN_DELAY` to cover it.
7. Have at least two nodes the endpoint can be scheduled on.
8. Roll the site workers with the endpoint. A worker from before this
   version takes the endpoint's 503 for a failure and does not send a call
   again, and names no loader when it opens a window, which this endpoint
   refuses. While the two differ every new install and burn-in is refused
   before anything is sent to a server.

The boot files of earlier builds need no setting. The Deployment sets
`FLEET_BOOT_PREVIOUS_DIR` to the image's own directory. The image is
larger, up to about 590 MB with three generations, so a node pulls more
the first time.

Every published bundle names a boot image its own publish run built. That
image trusts the boot root and calls the boot address of one publish line,
`main` or release tags, so apply this path only in the environment that
line was built for. A publish line without its own root and address
publishes no boot image, no site image and no bundle; see
[the image](https-boot-diagnostic.md#image).

## Following a build

Nothing is filled in by hand when Fleet is built. One publish run builds
the boot files alone and builds the site image with their digests, while
it builds the boot image. It then checks that the boot image serves exactly
those digests, and publishes one bundle that names both images:

| Step of the publish run | Result |
| --- | --- |
| `hack/boot-https/publish-inputs` | Picks the boot root and boot address of the publish line, `main` or release tags, and fails the run when either is missing |
| `hack/boot-https/built-digests` | Builds only the loader, installer and burn-in stages for `linux/amd64`, pushes nothing, and prints their three digests |
| Build and push the site image | Starts from those three digests, alongside the boot image. They are linked into the site binary and set as the image's `net.datum.fleet.https-boot.*-digest` labels |
| Build and push the boot image | The loader, the installer and the burn-in image, each with its `SHA256SUMS` |
| `hack/boot-https/published-digests` | Resolves the pushed tag to the image's digest once, reads every platform by that digest, checks each file against its `SHA256SUMS`, and prints the three digests. Platforms that differ fail the run |
| `hack/boot-https/expect-digests` | Fails the run unless the boot image serves exactly the digests the site image was built with. On a mismatch no build record is made and no bundle is published |
| Record the boot image | A build provenance attestation for that digest, signed for the publish workflow. The next publish of the line carries earlier boot files from this image only after verifying it; see [the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image) |
| Publish the bundle | `boot-https` names the boot image by tag and the digest the three were read from; `site/hardware` names the site image by its tag |

The site's digests are fixed when its image is built. A site never asks the
endpoint what it should expect: it asks the endpoint for the loader with
its own digest and checks the bytes it gets, and it names its own loader
and installer digests when it opens a window. An endpoint whose image
holds the site's digests serves it, as its own files or as ones carried
from an earlier build. One that does not is refused.

The reusable bundle workflow stamps image tags and nothing else, and checks
the repository out itself, so a value computed by another job cannot reach
the bundle's files. The site image is the one thing the bundle already pins
per build, which is why the digests travel in it.

An installation and a published image name neither digest. An image keeps
installing after the site rolls to a build with another installer, and
nothing has to be republished. A commissioning plan still pins the build's
burn-in image or loader.

To read a build's digests:

```sh
go run ./hack/commissioning-request boot-digests --site-image ghcr.io/datum-cloud/fleet-site-runtime:<bundle tag>
```

The tag is resolved to a digest once and the labels are read by that
digest. The tool prints which image it read on standard error, and
`siteImage` in its output:

```json
{
  "siteImage": "ghcr.io/datum-cloud/fleet-site-runtime@sha256:<hex>",
  "loader": "sha256:<hex>",
  "installer": "sha256:<hex>",
  "burnIn": "sha256:<hex>"
}
```

### While the endpoint and the site roll

The endpoint and the sites follow the same bundle from different clusters,
so for a while one side runs the build before. A digest moves only when its
file does, so most builds change nothing here. When one does:

- **the endpoint is ahead of the site.** Its image carries the files of the
  site's build, and the site's installs and burn-ins run as before. This
  holds while the site is at most two boot-file changes behind, with the
  packaged three generations;
- **the site is ahead of the endpoint.** The endpoint does not hold the
  site's files. A run is refused before the first write to the BMC, after
  the worker asked for 45 seconds, and the next run passes once the
  endpoint has rolled. Nothing is reset in between.

| What the endpoint does not hold | Refused with |
| --- | --- |
| The site's loader | `TargetUnsupported`: `the boot endpoint serves another loader than this site's build expects: the endpoint and the site run different builds, and nothing was sent to the server. Create a staff installation again once both run the same build` |
| The site's installer | `MediaWindowRefused`: `the boot endpoint serves another installer than this site's build expects: the endpoint and the site run different builds, and nothing was sent to the server. Create the installation again once both run the same build` |
| The burn-in image a plan pins | `MediaWindowRefused`: `the site's boot endpoint serves another burn-in image than the plan pins; …` |

### Rolling onto the build that block erases drives

This build lets a release wipe have an NVMe drive erase itself with a block
erase, when the drive's cleaning plan lists `BlockErase` before `Overwrite`.

- **Apply the `BootWindow` CRD first,** then roll the manager, the boot
  endpoint and the sites. This order is required. With an old CRD the API
  server drops each disk's `method`. A site that reads the installer's ready
  post without it refuses the wipe before any drive is written. But a site
  that reads it while the endpoint still holds the method lets the erase
  start, and the next post for that disk then conflicts. The drive is erased,
  the evidence shows it unfinished, and the server stays held.
- **Roll the manager before the sites.** A manager from an earlier build
  refuses a block erase's evidence after the drive was erased, which holds
  the server. A manager from this build sets `wipeEvidenceBlockErase:
  accepted` in a release wipe's admitted snapshot. A site from this build plans
  a block erase only under it, and otherwise overwrites a drive whose plan
  also lists `Overwrite` and refuses any other before anything is sent.
- **Roll the endpoint before the sites.** An endpoint from an earlier build
  refuses the installer's first post for a block erased disk, so that wipe
  fails with no drive erased. Create it again once the endpoint has rolled.
- **Do not roll the manager back while a wipe it admitted is running.** That
  wipe may block erase a drive, and the earlier manager refuses its evidence.

### Rolling onto the build that erases drives behind a RAID controller

- **Apply the CRDs first:** the `CleaningPolicy`, `DeviceWipe` and
  `Device` CRDs carry the new method, verify mode, attachment and
  `behindRAIDController` fields. With an old CRD the API server drops them.
- **Roll the manager before the sites.** A manager from this build sets
  `wipeEvidenceBMCErase: accepted` in a release wipe's admitted snapshot. A
  site from this build sends a BMC erase only under it. A site from an
  earlier build reports no BMC method, so a wipe that plans a hidden drive is
  refused before anything is sent.
- **Add the rule before the next release.** An allocation pins its cleaning
  policy. Once discovery records hidden drives, a release under a policy with
  no `RAIDController` rule finds them uncovered and holds the server. Add the
  rule to the policy new allocations pin before you allocate such a server.
  This build gives an allocation that pinned a policy without the rule no way
  to erase its hidden drives.

### Rolling onto the build that erases those drives while the installer waits

Only the site changes. The manager, the boot endpoint, the installer and the
CRDs need no update for it, and the wipe's evidence has the same form.

Let running release wipes finish before you roll a site, forward or back.

### Rolling onto the build that checks block erases by Canary samples

This build erases a release wipe's drives at once, and checks a block erase
by Canary samples when the drive's cleaning rule names `Canary`
verification. A rule that names `Full` is erased and read back as before.

- **Apply the `BootWindow` CRD first,** then roll the manager, the boot
  endpoint and the sites. An old CRD drops a disk's `verify` and `samples`.
  A site then refuses the ready post that lacks them before any drive is
  written, and a finished Canary erase is refused by the old CRD's rule that
  every byte was read back, so the wipe fails and the server stays held.
- **Roll the manager before the sites.** A manager from this build sets
  `wipeEvidenceCanary: accepted` in a release wipe's admitted snapshot, and a
  site from this build plans a Canary check only under it. A wipe an earlier
  manager admitted for a Canary drive is refused before anything is sent.
  An earlier manager also refuses Canary evidence, and its bind refuses a
  Canary drive at any site.
- **A site from an earlier build reports no Canary method,** so a manager
  from this build refuses at the bind, with `DrivesNotErasable`, a server
  with a drive whose rule names `Canary`, and sends that site no Canary plan.
  A manager from an earlier build ignores the `canaryMethods` a site from
  this build reports on its report handoff. The interim HTTP site API's
  `/v1/release-wipe` read is strict, so an earlier manager on that path
  fails the read, and every wipe at that site stops until the manager rolls.
- **An endpoint or installer from an earlier build refuses a Canary disk.**
  Both decode the erase config strictly. An earlier endpoint refuses the
  site's open of the window, and an earlier installer stops before it posts
  anything, so the site hears nothing and fails the wipe. No drive is
  written. Create the wipe again once they have rolled.
- **Do not roll the manager back while a wipe it admitted is running.** That
  wipe may check a drive by Canary samples, and the earlier manager refuses
  its evidence.

### Rolling onto the build that deletes boot entries in a release wipe

Roll out the `BootWindow` CRD, then the manager, the boot endpoint and the
sites. In another order a verified wipe still succeeds, and only the record of
the [deleted boot entries](#the-boot-entries-a-release-wipe-deletes) can be missing:

| Still on an earlier build | What a release wipe does |
| --- | --- |
| The `BootWindow` CRD | Deletes the entries. The API server drops the record |
| The manager | Deletes the entries. The site names them in the operation's message, not in the evidence |
| One of the endpoint's replicas | Deletes the entries. If that replica takes the installer's last post, it refuses the record, and the installer posts the erase without it. If it answers the site's read of the finished erase, the site gets no record |
| The site | Boots the installer of its own build, which deletes no entry. The next install does |

**Do not roll the manager back while a wipe it admitted is running.** The
site records the entries in that wipe's evidence, and an earlier manager refuses
evidence with a field it does not know. A wipe that already succeeded still
proves the handoff after a rollback.

### Rolling onto the build that records a wipe's boot root

This build adds `bootRoot` and `bootRootReason` to a disk wipe's evidence.
A manager from an earlier build refuses evidence with a field it does not
know, so a wipe that sent them to it would wipe its disks and then end
`Failed` with `InvalidEvidence`.

- **Roll the manager before the sites.** Then every wipe is admitted by a
  manager that takes the fields.
- **A site sends the fields only when the admission asks for them.** A
  manager from this build sets `wipeEvidenceBootRoot: accepted` in a disk
  wipe's admitted snapshot, and a site from this build leaves both fields
  out of the evidence when the snapshot lacks it. A site that rolls first,
  or runs a wipe an earlier manager admitted, still records the outcome in
  the `Succeeded` message when a root may stay.
- **Do not roll the manager back while a wipe it admitted is running.** That
  wipe's evidence carries the fields, and the earlier manager refuses it.

### Rolling onto the build that counts dropped signatures

This build adds `foundDropped` and `removedDropped` to each disk of a wipe's
record: how many signature kinds the size limit left out of `found` and
`removed`. 0 means the list is full. A record without the count, such as one
from an earlier build, may be trimmed.

- **Apply the `BootWindow` and `DeviceDiskWipe` CRDs first,** then roll the
  manager, the sites and the boot endpoint. With an old CRD the API server
  drops the counts.
- **Run no disk wipe until the endpoint has rolled.** An endpoint replica from
  an earlier build refuses the new installer's report, so the disks are wiped
  with no record of them.
- **A site sends the counts and `bootEntry` only when the admission asks for
  them,** with `wipeEvidenceDropped: accepted` and
  `wipeEvidenceBootEntry: accepted`. A wipe an earlier manager admitted
  records neither, even when the manager could read `bootEntry`.
- **Do not roll the manager back while a wipe it admitted is running.** The
  earlier manager refuses evidence with the counts.

### Rolling onto the build that removed the installer pin

Earlier builds pinned each image to one installer build. The manager sent
the site's installer digest as the operation's `spec.image.digest`, and the
site refused an operation that named another installer. This build removed
both halves, so the order of one rollout matters:

- **Roll the sites before the manager.** A site from before this change
  still compares. Under a manager from this build it refuses every install
  with `TargetUnsupported` until the site is upgraded. Nothing is sent to a
  server, and the installation stays failed: create it again afterwards. A
  site from this build accepts operations from either manager.
- **Installations created before the rollout report another digest.** Their
  operations hold the installer digest in `spec.image.digest`, so
  `status.resolvedImage.digest` shows that digest from now on. Installs in
  flight still finish. Installations created afterwards report the image's
  release digest.
- **Remove `installerDigest` from image manifests kept outside this
  repository.** A stored image keeps working, and the field is dropped when
  it is read. A manifest that still carries it is refused when it is applied
  with strict field validation.

### A build published during an operation

Every build of the followed branch rolls the endpoint and every site that
follows it, whether or not a digest moved: the bundle names a new image for
each. The endpoint keeps its windows in the cluster's API and replaces its
replicas one at a time, so its roll does not end an operation; see
[redeploying the endpoint](#redeploying-the-endpoint). The site Deployment
uses `Recreate` and keeps its journal in memory.

The site's roll waits for the operation. A stopping site waits for a running
install or burn-in, for up to 30 minutes: see
[rollouts and restarts](site-execution.md#rollouts-and-restarts). A build
published during an operation can still end it once that wait runs out, or
when the build changes the installer or the burn-in image before the
operation was served its config; see
[a rollout to another image](#a-rollout-to-another-image). A build that
changes neither image ends no operation through the endpoint.

How it ends depends on what was lost when the site next looks. Each ends
`Failed`, and never as a pass or a failed burn-in:

| What rolled | An install ends | A burn-in ends |
| --- | --- | --- |
| The endpoint's window: deleted, or replaced by another open under its key | `StepFailed`: `the boot endpoint no longer holds the install window this operation opened; the install's outcome is unknown`. The site clears its boot override and does not change power | `StepFailed`: `the boot endpoint no longer holds the burn-in window this operation opened; the burn-in's outcome is unknown`, followed by what the undo did: the boot override cleared, the server shown powered off |
| The endpoint, to another boot image before the server fetched the old one | `StepFailed` when the fetch window ends: `the fetch window ended before an installer reported`. The disk is not written | The same for the burn-in image |
| The site, with the window still open | `StepFailed`: `the boot endpoint already holds this operation's install window; the outcome is unknown`. The new site process closes the window, clears the override and does not change power | `StepFailed`: `the boot endpoint already holds this operation's burn-in window, so an earlier site process may have begun the burn-in`. The server is powered off, the override cleared and the window closed |
| Both, before the new site process looks | `StepFailed` with the outcome unknown, whatever the server shows: the site's begun record says an earlier process began the install. A boot override that is still pending is left in place. `DeadlineExceeded` after the deadline. Nothing is sent to the server | The same, never `Stale`. Nothing is sent, and the image powers the server off by itself no later than the plan's duration plus 15 minutes after it started |
| Either or both, for an operation created during the roll that no site process began | It runs once the new site process is up, if its deadline leaves it the time | The same |

After an install ends this way the server is left as it was: it may be on,
and the installer may be running or may have written the disk. Create the
installation again once the endpoint and the site run the new build. A new
installation powers the server off and arms it again by itself. If the
message says a boot override is pending, clear it on the BMC first.

After a burn-in ends this way the capacity is not `Prepared`. Create the
commissioning again once both sides run the new build, with a new plan if
the build changed the burn-in image. For an end that left the server on, first check that
the server is off, and power it off if it is still on after that time.

A new site process never starts an operation again that an earlier one
began, however soon it comes back, as
[Failure, undo and restart](#failure-undo-and-restart) describes.

### The endpoint client

`newInstallEndpoint` in `cmd/fleet-multiplane/httpsinstall.go` builds the
endpoint's evidence client from the `FLEET_HTTPS_BOOT_*` settings, pinned to
the boot root and the boot address. An endpoint with installs off answers
501, which the client maps to `ErrInstallsOff`; the worker refuses the
install before any effect.

## Tested offline

```sh
go test -race ./internal/site/redfishwork -run HTTPSInstall
go test ./internal/site/... ./cmd/fleet-multiplane
./hack/validate-hardware-site-render.sh
```

The worker tests drive a fake Redfish BMC and a fake boot endpoint. They
cover:

- a full success, proven by custody's evidence checks, including an
  installer that reorders the boot entries and a BMC that serves its ETag
  only as a header;
- a refusal before effect for each precondition above, including a stale
  ETag, a 412, a weak ETag, the server powered on before the arm and an
  endpoint with installs off;
- a server that is powered on and holds no boot root: the worker opens the
  window, enrolls the root, with and without the AMI owner GUID retry, powers
  the server off and installs, and the evidence names both steps and which
  POST the BMC took;
- a window the endpoint refuses for such a server, which sends the BMC no
  enrollment, no reset and no PATCH;
- a failed install after both writes, which closes the window, leaves the
  root and the server as they are and names both in its message;
- a success that removes the root after the restore and before the disk
  power on, with the override cleared and the server off, whoever enrolled
  it; a failure that keeps a root it found enrolled; a server that reads on
  at the removal, which is sent no DELETE; and a BMC that refuses the
  DELETE, bare or with an AMI-style Base registry body at 400, 405 or 500,
  which succeeds with a message and `install-restore boot-root-kept` in the
  evidence; and each outcome of the removal, named in the restore step, with
  an unreadable journal counted as kept;
- a BMC that refuses the root or offers no way to power off, a power-off
  that never shows, an enrollment the read-back never shows or shows late,
  an enrollment that was not sent, a restart after the enrollment was
  journaled, and such a restart whose read of the collection is then
  refused;
- a `Boot.Certificates` collection of 64 members or 8 pages, which is read
  whole, and one of 65 members or 9 pages, which is refused with nothing
  enrolled;
- an operation whose deadline leaves the fetch window one nanosecond short
  of the minimum, which is refused with nothing sent, and one that leaves
  exactly the minimum;
- a resume before the first write onto a server that changed meanwhile,
  which reads it again and refuses with nothing sent;
- a resume after the power off was journaled: no reset to a server that reads
  off, and the shutdown again to one that reads on;
- a graceful shutdown the BMC fails with a 5xx, which still gets the graceful
  wait, and one it refuses with a 4xx, which is forced off at once;
- an install no site process began, which runs however long ago it was
  admitted and ends `Stale` with nothing sent once its deadline passed;
- a rerun after a site restart, which ends unproven and undoes;
- a restart that finds the begun record, seconds after admission or after
  the deadline, which clears the armed override, closes the window, also a customer install's,
  and ends unknown; one that cannot reach the endpoint, or finds the window
  lost and the override armed, which sends nothing and ends unknown; and a
  late fresh start that finds no window and no override, which is refused
  as stale only for a server that is off and before the deadline, and ends
  unknown for one that is on or whose power state cannot be read;
- a resume after an endpoint restart, which never re-arms or powers on;
- a lost power-on response that is observed, and a power state reported
  late;
- a lost window-open response;
- a first-boot report taken before the disk boot;
- a BMC that normalises the stored URI;
- failures with undo and no power change: an installer failure, the fetch
  window passing with the config not received or consumed, the endpoint
  restarting, each report mismatch and the deadline.

The lab BMC's self-tests, BIOS and UEFI mode, run without the BMC image, and
CI runs them:

```sh
./hack/redfish-lab/self-test.sh
```

## Simulated acceptance: `https-install`

One staff `DeviceInstallation` installs the pinned Debian image on lab
target A, a q35 OVMF machine with a target disk and a decoy disk, then the
negatives run. Run it in CI or locally:

```sh
gh workflow run multiplane-acceptance.yml --ref <branch> -f mode=https-install
task multiplane:https-install-acceptance
```

`run.sh --redfish --https-install` brings up the Redfish-mode topology with:

- the cell site in hardware mode, from `config/site/redfish/https-install`;
- the UEFI lab BMC and a site runtime with OVMF;
- a provider identity, `install-staff`, that may create a
  `DeviceInstallation`.

Before the site is published, `hack/multiplane/https-install-prepare.sh`
builds this run's lab root, endpoint, loader and installer. It also creates
the site's BMC credentials, install settings and
evidence token in the cell. The site holds nothing that describes target A: it
takes the lab BMC's endpoint, System and key from the admitted snapshot, and
the endpoint learns the address target A connects from. `FLEET_HTTPS_INSTALL_NEGATIVES` narrows the
negatives; it defaults to all four. A failed phase writes the lab's logs to
`evidence/https-install`, with long tokens masked in the printed tails.

| Phase | Proves |
| --- | --- |
| `unprepared` | Sets up the server nobody prepared: target A powered on, no certificate in `Boot.Certificates`, and a BMC that refuses a certificate without an AMI owner GUID |
| `install`, `verify` | `Succeeded` only from the report; `firstBoot.rootDiskSerial` is the target; the decoy's digest is unchanged; the override is cleared; no window record left. The BMC audit shows one refused enrollment then one with the owner GUID, and one `ForceOff` then two power-ons; the evidence begins with `install-window`, `install-enroll-root owner-guid`, `install-power-off` and `install-arm`; the root is gone from `Boot.Certificates` afterwards, and the audit shows its one DELETE. `verify` then enrolls the root again for the negatives. The installed root's seed, read with `debugfs`: `meta-data` names the host after the Device, the datasource file lists `NoCloud` only, and `user-data` is `0600` in a `0700` seed directory. The datasource file sorts last in the image's `cloud.cfg.d`, whose listing the run prints. After the first boot, read from a copy of the root with its journal replayed: cloud-init ran from `DataSourceNoCloud` with the window's instance ID, every stage ended with no error, and `/etc/hostname` is the Device's name |
| `neg-secure-boot` | A refusal before the first write, end to end. Target A is powered on, holds no boot root and reports Secure Boot on: `Failed` for Secure Boot with no certificate POST, no reset, no boot PATCH and no window opened at the endpoint; the server is still on and the root still absent. The phase then enrolls the root again for the negatives that follow |
| `neg-firmware-trust` | BMC lists the root but the firmware is not given it: the endpoint serves no loader, and the install fails when the 20-minute fetch window expires with its config not received; both disks unchanged |
| `neg-wrong-uuid` | Guest SMBIOS UUID differs: `Failed` with the installer's `system-uuid-mismatch`; both disks unchanged |
| `endpoint-restart` | Not a negative. The endpoint is stopped and started once the installer has posted `started`. The new process loads the window from the cell's API, takes the `written` status and the first-boot report, and the install ends `Succeeded` with one arm, one window opened and none left open. Written with the stored windows and not run yet |
| `neg-site-restart` | Site container restarted once the installer has posted `started`, its store empty: `Failed` with the outcome unknown, one arm. The lab stops the container alone, since its Pod also holds the target VM and the endpoint |

The lab's one Device, `synthetic-device-central-01`, is a valid hostname, so the lab runs only the case where the seed names the host. A Device whose name has a label over 63 characters gets no `local-hostname`; the worker's and the installer's unit tests cover that case, and the offline checks in `hack/multiplane/test-https-install.py` prove the seed check would refuse a hostname written for such a Device.

Before installation, preflight checks the runtime tools and runs the disk probe against two small synthetic ext4 filesystems: one with both report files present and one with both absent. This catches missing runtime dependencies and incompatible filesystem-tool output before booting a target. The HTTPS lab image includes Python for this probe.

Each negative must fail for its own cause: the phase checks the worker's failure message, not only `Failed`, since about fifteen refusals share the `TargetUnsupported` reason. In the restart negative the installer keeps running after the site fails the install, so it writes the target, has `written` refused, disarms the disk and halts. The lab does not power the target off until it has settled on its own, then requires the target disk's digest to have changed and a Debian root to be readable on it. It reads that root with `debugfs` and requires both `/etc/fleet/report.json` and the first-boot report unit link to be absent. Only an explicit missing-path response proves absence; copy failures, read errors and ambiguous output fail the check. The decoy must be unchanged and the override cleared. The endpoint must log exactly one target request after the fault: the refused `written` status, logged as `other`. Any further request, including a refused report logged as `other`, fails the check. The restart negatives do not assert window closure from the site's store, because restarting the site empties that store.

Before each negative, target A is powered off and its disk is emptied again, so every negative starts from the same blank target as the positive install. `neg-secure-boot` then removes the root, powers the target on and turns the lab's Secure Boot fault on, and undoes all three afterwards. For the others the root `verify` enrolled again is still there, so a negative in which the worker enrolls a certificate or powers the server off fails. Otherwise firmware would boot the installed OS, which writes its own disk. A negative counts only the BMC requests made between its fault and the install's end.

The lab pieces:

- **BMC.** The [lab BMC](redfish-lab.md) with `FLEET_LAB_FIRMWARE=uefi`
  serves:
  - a UEFI boot override with an ETag;
  - `HttpBootUri`;
  - `Boot.Certificates`, passed to OVMF on `etc/edk2/https/cacerts`;
  - `SecureBoot`;
  - two NVMe drives with fixed serials;
  - libvirt DHCP with no boot options.
- **PKI and endpoint.** `hack/https-install-lab/` generates an RSA lab root
  and runs the endpoint on the lab bridge, `192.168.77.1`, inside the site
  runtime. The endpoint serves the leaf certificate alone.
- **OS image.** The installer trusts only the system CA bundle for the
  image, as on a real server, so it fetches the pinned image from
  `cloud.debian.org` itself. A mirror signed by the lab root is refused,
  by design.
- **Image egress.** The site runtime drops everything a target forwards off
  the bridge except to the boot Service. With the `fleet-lab-image-egress`
  ConfigMap, which the prepare script creates from the pin, it also admits
  TCP 443 to any public address. It drops every private, shared, loopback,
  link-local and multicast range first. The mirror's redirector picks a
  backend per request, so an address list resolved once does not hold for
  every download. `FLEET_LAB_IMAGE_EGRESS=pinned` admits only the
  addresses the mirror and its redirects resolve to when the runtime
  starts, and logs them in the run's evidence.
- **Target DNS.** Targets resolve names through the bridge's dnsmasq,
  which forwards every query to the Pod's DNS server
  (`FLEET_LAB_TARGET_DNS=pod`). DNS is not filtered: a target can resolve
  cluster Service names. It cannot connect to the private addresses they
  resolve to.
- **Egress check.** Before the install, the `egress` phase fetches the
  image from a bridge address. It also proves the bridge still drops plain
  HTTP to the mirror and HTTPS to the cluster API and cluster DNS Service
  addresses. In pinned mode it also proves HTTPS to any other public
  address is dropped.
- **Store probe.** The negatives read the site store through a loopback
  probe that only the `--lab-store-probe` flag turns on. It is a flag, not
  an environment variable, so no ConfigMap loaded with `envFrom` can turn
  it on at a real site.

A report from another source carrying the right token is not run here. The
lab's view of the site store never includes the report token, so no lab
step can forge one. The endpoint's unit tests own that case, and the race
between two sources for one window's pin.

The lab endpoint and the lab site name no target address. `verify`
fails unless the endpoint's log shows it pinned the window to target A's
address and then served that address the window's loader URL, the one that
carries the boot secret. No next script may be served before the pin.

While the window is open and unpinned, `install` asks the endpoint for
target A's next script from the site runtime, a source that knows the boot
MAC and not the boot secret. `verify` fails unless every such request got
404, the endpoint recorded each as an unknown path, and at least one
arrived before the pin. The install must still succeed.

The failure diagnostics strip boot secrets and capabilities from every
console and BMC log before writing it to the evidence directory.

### What has run

The mode passed in CI (`multiplane-acceptance.yml`, `mode=https-install`)
when a person enrolled the root and powered the server off first. It has not
passed since the worker took over those two steps: that run starts from a
powered-on target with no root enrolled and a BMC that wants the AMI owner
GUID. `neg-secure-boot` was added with the change that opens the window
before those steps and has not run in CI. The lab BMC offers `ForceOff` and no `GracefulShutdown`, so the lab
never runs the graceful path. In the earlier runs the positive install
reached `Succeeded` from the first-boot report, and each negative below
failed with its own message:

| Negative | Message | Target disk |
| --- | --- | --- |
| `neg-wrong-uuid` | the installer failed before writing the disk: `system-uuid-mismatch` | unchanged |
| `neg-firmware-trust` | the fetch window ended before an installer reported: firmware took the one-time HTTP boot override, and no request for the loader reached the boot endpoint | unchanged; no loader served; failed 20 to 25 minutes after admission |
| `neg-site-restart` | the boot endpoint already holds this operation's install window; the outcome is unknown | **written**, then disarmed |

Those runs also had a `neg-endpoint-restart`, from when a restarted endpoint lost its windows. It failed with `the boot endpoint restarted or lost the install window`, and is now the positive `endpoint-restart` phase. In the restart negative the installer keeps going after the site has failed the install:

1. It downloads the image and writes the target disk.
2. It posts `written`, which the endpoint refuses because the window is gone.
3. It removes the first-boot report's config and unit link from the installed root, then halts.

The server stays powered on, halted, and nothing powers it off. The decoy is unchanged, the boot override is cleared, no further target request arrives after the refused `written` status. Window closure is not independently verified in this negative. On real hardware, plan for a server left on with a written but disarmed disk after a site restart. The lab does not check the firmware boot entries the installer removes.

The restart negative faults about 60 seconds after admission. These runs predate the begun record. Then a site process that came back within 2 minutes of admission ran the install again and found the window, and one that came back later recovered it. Now the new process recovers the install whenever it comes back: it closes the window and clears the boot override without running anything. Both paths report the same message. Offline tests cover the recovery; the lab has not been run again since.

The positive install's phases, from the window opening, in three runs:

| Phase | Elapsed |
| --- | --- |
| Installer started | 54 to 59 seconds |
| Image written | 3.4 to 4.5 minutes |
| Installed OS boots from disk | 4.4 to 5.5 minutes |
| Report verified | 4.7 to 5.7 minutes |

The bounds the worker enforces:

- An install has no start window: one that no site process began runs at any time before its deadline. In these runs the worker opened the window within seconds of admission.
- The 20-minute fetch window fails an install only if its installer never started.
- The report window, and the whole install, end 60 minutes after admission.

The `evidence` phase records this timeline and each negative's message in
`evidence/https-install.json`, from the site journal and the endpoint's
request log.
