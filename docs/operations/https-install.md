# HTTPS OS install

[Operations guide](README.md) · [Boot endpoint](boot-endpoint.md) · [Burn-in](https-burnin.md)

A staff member creates one `DeviceInstallation` for a free, Active physical
server. The [hardware cell site](site-execution.md#hardware-cell-deployment)
installs the pinned OS image on the named disk by booting the server once
over UEFI HTTPS. The installation reaches `Succeeded` only when the installed
OS's first boot reports back and the report matches what was admitted:
the server, the disk, the image and UEFI boot.

The admission rules, the window API, `config.json` and the first-boot report
are in the [HTTPS install contract](../development/https-install-contract.md).
Its [request](../development/https-install-contract.md#the-request) is a
minimal staff installation, with the three fields admission most often
refuses: `spec.httpsInstall` set, an `os` download with no `@sha256:` digest,
and a `bootInterface` that is not one of the Device's interface names.
The central service that serves the boot files is covered in the
[boot endpoint guide](boot-endpoint.md). Neither the site nor the endpoint is
configured with a server's or a site's address. This guide covers the site
side: what the worker does, what the site needs, and how failures end.

## Status

The worker, its refusals and its undo are built and unit tested against a
fake BMC and a fake boot endpoint. A simulated acceptance run (`https-install`)
installs a pinned image on a lab server behind a lab BMC, with negative
cases. The install has not run on real hardware; the
[implementation status](../development/README.md#subsystem-status) records what has.
Behaviour that depends on a vendor's BMC or firmware, such as how a BMC
stores boot certificates, whether it applies a BIOS setting on the first
power on, or whether it offers a graceful shutdown, varies by platform. Check
each platform in a lab before relying on it. The worker reads back each change
it makes and fails the install when it cannot show the change took effect,
with one exception: a boot root removal it cannot show leaves the install
running, and the restore step's evidence and the message name the root as
kept (see [Removing the boot root](#removing-the-boot-root)).

## The sequence

The site runs the install as journaled steps. Each step is written to the
journal before its effect. A site process that resumes a step it finds
journaled but not done reads the server to see whether the step took effect,
and does not send it again. A [power on answered with HTTP
503](#a-power-on-the-bmc-answers-with-http-503) is sent again, within its
step, by the worker that sent it. The steps that are safe to send twice are
the exception and are sent again: the power offs (`install-power-off`,
`install-firmware-power-off`, and the undo's `install-power-return` and
`install-firmware-undo-off`), `install-restore`, the undo's
`install-order-return`, `install-remove-root`, `confirm-disk-boot` and
`install-close`. A precondition that fails stops the step before it sends
anything.

Everything that can refuse the install is checked before the first write to
the server. When the firmware needs preparing, that comes first, before the
window opens, because its power-on self test does not fit in the window's
fetch time. Then the window opens at the endpoint, and only then does the
worker enroll the root or power the server off.

| # | Step | Effect |
| --- | --- | --- |
| 1 | `install-record` | Reads only. Records the boot settings to restore and the MACs the window will serve, after checking power, the boot override, Secure Boot, `Boot.Certificates` and the endpoint's loader |
| 2 | `install-window` | Builds and validates the window request, then opens the install window at the boot endpoint with a fresh report token, and keeps the digest of the boot secret the endpoint minted for it. Nothing has been sent to the server yet |
| | `install-enroll-root` | The first write to the server, and only when `Boot.Certificates` does not hold the boot root. One POST adds it, then the collection is read for up to 10 seconds until it shows the root's fingerprint. Nothing is deleted or replaced |
| | `install-power-off` | Only when the server is powered on. `GracefulShutdown` with a 2-minute wait if the BMC offers it, then `ForceOff`, read back for up to 30 seconds |
| 3 | `install-arm` | One ETag-guarded PATCH: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri` set to the window's boot URL. Its journal entry pins the window by the digest of its boot secret |
| 4 | `install-power-on` | `Reset On`, [sent again while the BMC answers HTTP 503](#a-power-on-the-bmc-answers-with-http-503), read back for up to 10 seconds, then waits for the installer to report `written` and the server to power off |
| 5 | `install-restore` | One ETag-guarded PATCH clearing the override and the URI, then reads it cleared twice over a minute |
| 6 | `install-remove-root` | Only when `Boot.Certificates` lists the boot root or a member the worker cannot identify, or cannot be read. A read of power must show the server off, or nothing is sent. Then one DELETE for each member that is the root, by body or by fingerprint, and the collection is read for up to 10 seconds until it lists neither the root nor such a member. A failure here does not stop the install |
| 7 | `disk-power-on` | `Reset On`, sent again on HTTP 503 as in step 4. The firmware boots the boot entry the installer wrote. A resumed worker counts it sent only if the server is on |
| 8 | `confirm-disk-boot` | Only for an allocation-authorized install, whose window requires it. Tells the endpoint, with the operation, fence and boot-secret digest, that the disk power on was observed, so the window accepts the first-boot report. It can be replayed without a power action |
| 9 | `install-report-verified` | Waits for the first-boot report, received after the disk power on, and verifies it against the admitted inputs |
| 10 | `install-close` | Closes the window. The site store keeps no token after this |
| | `install-power-return` | Only when the fetch window ends with nothing fetched and the worker had powered the server on: powers it off again, as it was before the install |

Firmware preparation adds `install-firmware-plan`, `install-http-boot-enable`,
`install-firmware-power-on` and `install-firmware-power-off` before the window
opens.

The server ends powered on, running the installed OS.

The journal and the evidence count steps differently. The journal holds every
step that ran. The evidence lists `install-window`, the two preparation steps
when they ran, `install-arm`, `install-power-on`, `install-restore`,
`disk-power-on`, `install-report-verified` and `install-close`, plus one
naming the `BootNext` and `BootOrder` the restore left, as `Boot####` names
or a digest: at most 10 steps, the most custody takes. It has no
`install-record`, `install-remove-root`, `confirm-disk-boot`,
`install-power-return`, `install-order-return` or firmware step. The restore step names what became of the boot root; see
[Removing the boot root](#removing-the-boot-root).

### Preparing the firmware

Firmware ignores a one-time `UefiHttp` override when it lists no UEFI HTTP
boot option for the boot NIC, and boots the installed OS instead. Some
firmware lists the option only when a BIOS setting enables IPv4 HTTP boot. The
worker reads the System's `BootOptions` during `install-record`. When they
report UEFI device paths and none is a `Uri()` boot over IPv4 on the boot
NIC's MAC, or the BMC reports a boot certificate firmware has not taken yet
(`CertificateDataIncomplete`), the worker prepares the firmware:

| Step | Effect |
| --- | --- |
| `install-firmware-plan` | Journals the setting, its old and new value, and the boot settings it read. Sends nothing |
| `install-enroll-root` | Only when the root is not enrolled, so firmware takes it in the same power on |
| `install-http-boot-enable` | Only when the setting is off and not already pending. One PATCH of that attribute to the `@Redfish.Settings` object, with `If-Match` from the read and `@Redfish.SettingsApplyTime` `OnReset` when the BMC offers it. The answer is read back as pending or current |
| `install-power-off` | Only when the server is on, as in [Preparing the server](#preparing-the-server) |
| `install-firmware-power-on` | Only while the server is off with no boot override and the settings the plan read, sends `Reset On`. No override is armed, so firmware runs a normal power-on self test |
| `install-firmware-power-off` | At the first poll, every 5 seconds for up to 10 minutes, where nothing is pending for the setting and it reads enabled, the HTTP boot option is listed and the BMC no longer reports its boot certificates out of sync: reads the boot override, and only while its enabled state and target are the plan's, or `Disabled` with target `None` or none, sends `ForceOff`, read back for up to 30 seconds |

Why a normal power on: a boot into firmware setup can consume the one-time
override and apply nothing, leaving the setting pending. A normal power
on lets the firmware run its power-on self tests and apply the setting.

The installed OS may begin to boot before the power off, because the firmware
goes on to boot once the setting applies and the worker forces the server off
at its next poll. An install overwrites that disk. A burn-in does not, and the
forced power off is what a power cut does to that OS. With no override, a
server whose boot order puts a network entry first may boot whatever the
site's network serves it during the wait. The worker forces the server off
rather than asking it to shut down, and refuses, with nothing sent, a
preparation that needs the power on when the BMC does not offer `ForceOff`.

The worker finds the setting by what the BMC's BIOS attribute registry says
about it, never by a vendor's attribute name. Exactly one attribute may
describe itself as IPv4 HTTP boot support. It must be writable, not hidden and
not greyed out, by its own flags and by the registry's dependencies on other
attributes' current values, and have exactly an enabled and a disabled value.
A registry that names the values by display name rather than value name is
read too.
A BMC that lists no boot options, lists more than 64 options over 8 pages, or
reports no UEFI device paths is not prepared: the install runs without it.

When the 10 minutes end without the firmware ready, the worker forces the
server off and fails the install, saying what the BMC showed: the BIOS
reported nothing and the setting stayed pending; the BIOS reported and the
setting stayed pending or reads another value; the setting applied and no HTTP
boot option is listed; or the BMC still reports the boot certificates out of
sync. The message adds how many rounds of reads the BMC failed.

A write the worker sent earlier that no power-on self test applied is found
as the only pending change, with exactly the setting's enabled value; the
worker sends no second write and goes on to the power on. Any other pending
BIOS change refuses the preparation. An interrupted preparation needs no
person: nothing arms a boot override, so the next install or burn-in adopts a
pending write and powers a running server off the normal way. A resumed worker
reads the boot settings again before its first power change and stops, sending
nothing, if they differ from the plan's.

**A setting that did not apply is not tried again until the BIOS settings
change.** The site records a digest of the BIOS settings it reads once the
failure's undo is done. A later install or burn-in that finds the same setting
needed and the same digest refuses with nothing sent. To clear it, turn the
setting on in the BIOS setup by hand, or discard the pending change or change
another BIOS setting the failure may depend on, then create the install again.
A preparation that succeeds removes the record. The record is in the site's
memory, so a site restart forgets it.

**A server with a person's setup override is left on.** Before every forced
power off the worker reads the boot override again and sends nothing if its
enabled state or target differs from the plan's, as a one-time `BiosSetup`
boot a person armed and the BMC still reports makes them. `Disabled` with
target `None` or none is never counted as a person's, whatever the plan
recorded, because a BMC may reset a recorded `Cd`, `Pxe` or `Hdd` during the
boot. So a plan that recorded `Disabled` with a target of `Cd`, `Pxe` or
`Hdd` cannot tell a target that now reads `None` from a person's used
one-time boot, and the worker forces that server off. The failure says the
server reads on with a boot override Fleet did not arm. The read narrows the
window before `ForceOff` to one BMC request and does not close it.

**The setting is left on.** Like the root, it is a capability the next install
uses. The `Succeeded` message names the setting, its old and new value, and
that Fleet powered the server on once with no boot override for the setting to
apply.

The firmware steps take up to 18 minutes at their bound for a server that is
off with the root enrolled, and 26 minutes for one that is on with no root.
The worker refuses, before it sends anything, an operation whose deadline does
not leave that and the 10 minutes of fetch window.

### Preparing the server

The worker prepares the server itself, inside the open window and before the
arm. Both steps are journaled only when they change something, and the
evidence then lists them after `install-window`.

The fetch window is 20 minutes from the open, the longest the endpoint
allows. The worker refuses, before it sends anything, an operation whose
deadline would leave less than 10 minutes of the fetch window once the server
is ready. Those 10 minutes are for the server's power-on self test and for
firmware, the loader and the installer to fetch what they boot. The time to
get ready is taken at its bound: every wait the prepare steps allow, plus each
BMC call at its 30-second timeout.

- **The boot root.** The worker posts the root to the System's
  `Boot.Certificates` as `{"CertificateString": <PEM>, "CertificateType":
  "PEM"}`. If the BMC answers 400 with `PropertyMissing` for
  `Oem/Ami/OwnerGuid`, in its error code or its extended information, the
  worker posts once more with that property set to Fleet's owner GUID,
  [`BootCertificateOwner`](../../internal/redfish/httpboot.go). That is the
  only OEM owner property the worker knows; no other refusal is retried, so a
  BMC that wants another owner property fails the install. A root
  already present is left alone. The evidence names which POST the BMC took:
  `install-enroll-root`, `install-enroll-root owner-guid`, or
  `install-enroll-root owner-guid-unknown` when a resumed worker found the root
  enrolled by a POST whose answer was lost.
- **Reading `Boot.Certificates`.** The worker follows the collection's
  `Members@odata.nextLink` pages, up to 8 pages and 64 members. A member that
  cannot be read, or a collection past those bounds, fails the read and
  refuses the install, so the worker never posts a root the read did not reach.
- **Telling the root from other members.** A member with a body is compared by
  the SHA-256 of its certificate. A BMC that lists a certificate without its
  `CertificateString` gives only a `Fingerprint`, which counts only when the
  body is empty and `CertificateType` is `PEM` or absent. It is compared with
  the same hash of the site's own root, SHA-1, SHA-256, SHA-384 or SHA-512 as
  `FingerprintHashAlgorithm` names it. Subject and issuer are never compared,
  and SHA-1 only recognizes a certificate the site already holds.
- **A member the worker cannot identify.** A body the worker cannot read, a
  member with neither a body nor a usable fingerprint, a chain or PKCS7 without
  a body, or a bundle that holds the root may be or contain the root. The
  enrollment goes on, because firmware needs the root, adding it changes no
  other member, and refusing would block every server whose BMC lists such a
  member. The removal never counts it as gone.
- **Power.** A powered-on server is powered off, which stops whatever it runs.
  A `GracefulShutdown` the BMC refuses with a 4xx, or no longer offers, is
  followed by `ForceOff` at once. One that fails any other way, a 5xx or a
  lost response, may have been taken, so the worker waits the same 2 minutes
  for the server to go off before it forces it.

The power off is not undone: a server the worker powered off stays off after a
failure. The root stays too, for the next install, as the next section
describes.

### Removing the boot root

Firmware trusts the boot root only to fetch the loader over HTTPS. The
installer and the installed OS carry their own copy, so once the restore has
cleared the boot override and the URI, firmware no longer needs it.

- **Who enrolled it.** A successful install removes a root that matches the
  fingerprint even when a person enrolled it by hand. A failed install and a
  burn-in leave the root for the next install, which removes it.
- **Roots of earlier builds.** Each publish line has its own root, so a server
  installed by an earlier build can list a root this site's build does not
  trust. Put those roots in `earlier-roots.pem` and name it with
  `FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE`, as [Configuring a
  site](#configuring-a-site) shows. The worker never enrolls one, and removes
  every copy of each it finds wherever it removes the boot root. A root in
  neither file is never recognised.
- **A disk wipe.** A [disk
  wipe](../development/device-custody.md#the-disk-wipe-worker) clears the way
  for the install that follows it, which needs the boot root, so the wipe
  leaves the root. It removes only the earlier roots, never marks a removal as
  waiting for a boot, and records what the list shows in its evidence:
  `bootRoot` is `Removed`, `Absent` or `Kept`, and `bootRootReason` says why a
  root is kept. See [Rolling out a wipe's boot root
  evidence](#rolling-out-a-wipes-boot-root-evidence).
- **After a success.** Between `install-restore` and `disk-power-on` the
  worker reads power, and sends nothing unless the server reads off. It then
  deletes every `Boot.Certificates` member it recognizes as the root, by body
  or by fingerprint. Before each DELETE it lists the collection, reads that
  member again and compares it again, and sends `If-Match` when the member has
  an ETag, so an entry that changed or was renumbered is not deleted. It then
  reads the collection for up to 10 seconds until it lists no copy. The whole
  removal gets 2 minutes, and at that limit the install goes on with a message
  that the root could not be shown removed. Members with other fingerprints are
  never touched. The next install or burn-in enrolls the root again; on a BMC
  that refuses Fleet's enrollment, a person enrolls it again by hand before
  each one.
- **After a failure.** The worker sends no DELETE, and the message names an
  enrollment as not undone. Some BMCs apply a DELETE only at the next boot and
  then drop every copy of the certificate, so a removal here could take the
  root away from the install that follows. That install finds the root listed,
  enrolls nothing and removes it once it succeeds. If it fails too, its
  message says the root was there before it and is still there. When no loader
  was requested, the worker reads the list again and says when the BMC dropped
  the root at that boot: create the install again.
- **When the root stays.** Nothing removes a failed install's root when the
  server is never installed again, or when the next install runs a build with
  another root that the site's earlier roots do not list. A burn-in or a disk
  wipe that comes next leaves it as well. Remove the root by hand in these
  cases.
- **When removal fails.** A server that does not read off, a BMC that refuses
  the DELETE or still lists the root after 10 seconds, or a member the worker
  cannot identify, does not fail an install whose first boot was verified. The
  `Succeeded` message says that Fleet's boot root could not be shown removed,
  with the reason when the worker knows it. Check whether it is still there and
  remove it by hand. The worker sends one DELETE for each other copy and does
  not retry a refused one.
- **A DELETE applied at the next boot.** Some BMCs answer 202 with a
  `ResetRequired` message and keep listing the member until the server boots.
  The worker counts a 202, or a `ResetRequired` message, as accepted and does
  not send it again. The disk power on is that boot. Once the first-boot report
  is verified, the worker reads the collection for up to 10 seconds. If no copy
  is listed, the removal is done. Otherwise the install still succeeds, and the
  message says that the BMC still lists the root after the boot, or that the
  removal was accepted, applied at the next boot, not confirmed. When the BMC
  accepted one copy and refused another, the message says both.
- **An install while such a removal waits.** The server may not boot after the
  DELETE, as when the BMC refuses the disk power on. The BMC then still lists
  the root, and its next boot drops every copy, a new one too, so an install
  would lose the root as it boots the loader. Nothing in the member tells this
  state apart. The site remembers the removal and refuses an install or
  burn-in of that Device, or the boot diagnostic, while the root is listed:
  boot the server once, leave it on until the BMC no longer lists the root, and
  create it again. A BMC may never apply the removal, and a person may enroll
  the root again, so the site forgets the removal once it has found the server
  on twice, 15 minutes or more apart, and never off in between. The disk boot's
  own power on counts as the first. The site looks only when an install,
  burn-in or diagnostic starts, so it can miss a server that was off between
  two looks. It keeps this in memory, so a site restart clears it and the site
  then cannot refuse. Check the list by hand when an install's message said the
  removal was not confirmed.
- **A refused DELETE.** Any other 4xx or 5xx answer, with or without a Base
  registry error body such as AMI's, is a refusal when the collection still
  lists the member. A DELETE carries no body, so there is nowhere to put the
  AMI owner GUID the enrollment needs, and whether an AMI BMC wants anything
  else to delete an entry it created with an owner GUID is unproven.
- **Evidence.** A removal adds no evidence step, because custody takes at most
  10 and an install that prepared the server already records 10. Instead the
  restore step names what became of the root, and custody checks only that a
  step name has 1 to 63 characters:

  | Restore step | Meaning |
  |---|---|
  | `install-restore boot-root-removed` | The worker removed the root and read the list without it, before the disk boot or after it |
  | `install-restore boot-root-absent` | The list showed no root and no member the worker cannot identify, so nothing was sent |
  | `install-restore boot-root-kept` | Anything else, a journal the worker could not read included. The `Succeeded` message says the root could not be shown removed |

  So the operation's own record shows whether the server still trusts the boot
  endpoint. The site journal keeps `install-remove-root`.

Whether a BMC drops the certificate at once or at its next power-on self test
cannot be told from the Redfish API. One BMC accepted a DELETE with the server
off, still listed the certificate 5 seconds later, and dropped it at its next
boot, before the OS was up. The disk power on that follows the removal is such a
boot.

Before the arm and before each power on, the worker reads the window again. It
sends nothing if the window is gone, closed, another window than the one the
arm journaled, or already holds a first-boot report. A window is told apart by
the digest of its boot secret, which is new for every open. When the endpoint
answers 503 or cannot be reached, the worker asks again for up to 45 seconds;
it never takes that for a missing window.

## Refusals and failures

### Refused before anything is sent

The installation ends `Failed` with the reason when any condition below holds.
Each is refused before the site changes anything on the server.

Before the site reads a credential or opens a connection:

- the site is not configured for HTTPS install;
- the admitted snapshot lacks the Device's BMC endpoint, system UUID, Redfish
  System ID or the BMC TLS key discovery recorded. The message names it.

After the site read the credential, and before it opens a connection: the
Device has no credential entry in `fleet-site-bmc`, or the approved key there
differs from the recorded key.

After the site connected, verified the BMC's key, authenticated, and read the
service root and the System, with no write sent:

- the BMC presents another key, cannot be read, or reports another system
  UUID;
- the spec is not network boot only, names a boot network, names a sealed
  payload in `spec.bootstrap`, lists a firmware mode other than `UEFI`, or
  names other than one target disk by serial and one pinned OS download;
- the spec names a bootstrap Secret and the site holds no payload for it, or
  one that does not match the digest custody recorded (`InputMismatch`);
- the BMC reports no power state, or the server is on and the BMC offers
  neither `GracefulShutdown` nor `ForceOff`;
- a boot override or an HTTP boot URI is already pending, including a
  `BiosSetup` target in any state: clear it by setting
  `BootSourceOverrideEnabled` to `Disabled` and `BootSourceOverrideTarget` to
  `None`, with the `If-Match` of a fresh read of the System;
- the system cannot be armed in UEFI mode or does not offer `UefiHttp`;
- Secure Boot is on. The worker does not turn it off: that takes a boot of its
  own;
- `Boot.Certificates` is absent, cannot be read, or holds more than the read's
  bounds;
- the site's boot root is not one PEM certificate with the configured
  fingerprint;
- the firmware needs preparing and the worker cannot do it. The message names
  the setting, or says why there is none, and asks for it to be turned on in
  the BIOS setup by hand;
- an earlier operation powered the server on for the setting and it did not
  apply, and the BIOS settings have not changed since;
- the operation's deadline leaves too little time to prepare the firmware and
  then boot;
- the boot endpoint is unreachable, fails TLS verification, or serves another
  loader than the site's build expects (see [Following a
  build](#following-a-build));
- the boot endpoint refuses the window (`MediaWindowRefused`). Its 409 covers
  a live window that already holds the Device or one of its boot MACs and an
  endpoint with no room, and its 501 an endpoint with installs off;
- the operation's deadline passed before any site process began it (`Stale`).
  The site records in the cluster that it began an install before the
  install's first effect, so an install with no such record was sent nothing.

A worker that resumes before the arm reads the server again and applies the
same checks before it writes. It also refuses boot settings that no longer
match the ones it recorded.

### Refused after the first write

These refusals come after the window is open, and may come after the worker
enrolled the root or powered the server off. The site closes the window. It
undoes neither the power off nor the enrollment, and the `Failed` message ends
by naming what the worker did and did not undo.
A step whose outcome the worker could not see is named as "may have".

- the BMC refuses the worker's POST of the boot root with a 4xx other than the
  missing `Oem/Ami/OwnerGuid` property, or stopped offering
  `Boot.Certificates` after the read. Nothing was enrolled; enroll the root by
  hand, with the owner GUID in
  [`BootCertificateOwner`](../../internal/redfish/httpboot.go) when the BMC
  asks for one;
- the boot settings changed or the server powered on between the read and the
  arm. The arm was not sent;
- the BMC reports no ETag, or refuses the conditional arm although nothing
  changed. The arm was not sent or applied nothing.

A failure while the worker prepares the firmware, before the window opens,
reads the power of a server the preparation powered on and forces it off if it
reads on. The setting and the root are not undone. A worker stopped from
outside, by a site shutdown or a newer operation, skips this undo: a server it
powered on may stay on until the next operation for the Device powers it off.
Only a passed deadline runs it. The undo cannot tell who powered the server on
after the worker powered it off, and says so in the message.

### Failure, undo and restart

**A boot override an earlier run left is cleared first.** A run that ended
without its cleanup can leave its HTTP boot URI and override on the server.
Before an install, a disk wipe or a burn-in reads anything else, it looks for
one of Fleet's own: an `HttpBootUri` that is a loader URL of this site's boot
endpoint, of any window, with the target `UefiHttp`, armed or consumed. It
clears it with the restore's PATCH, guarded by the ETag of that read, and
journals `install-clear-leftover` (`diskwipe-` or `netburnin-` for the other
two) with the old URI, its boot secret left out. The run's result message says
the override was cleared, whether the run then succeeds or fails. A URI
anywhere else, or another target, is still refused. When the BMC refuses the
clear, the run fails with nothing else sent: no window, no enrollment and no
power action.

On any failure after the window opens, the site closes the window. If it armed
the override and the restore is not done, it sends the restore again, which
clears the override only if the settings are still the ones it set. If the
override or the window cannot be shown cleared and closed, the `Failed`
message says so.

**The undo changes power in one case only.** When the fetch window ends with
nothing having fetched the installer's config, and the worker powered the
server on, it powers it off again (`install-power-return`): `GracefulShutdown`
with the 2-minute wait, then `ForceOff`. It leaves the power alone when the
server was on before the install, when a newer operation holds the Device, and
when the config was fetched or the installer reported after all.

**A boot order the arm changed is put back when the BMC allows it.** Some BMCs
add a boot option for the HTTP boot and leave it first. When nothing fetched
the installer's config, the worker restores the `BootOrder` it read before the
install, with the added option last, and sends nothing when that is already
the order. A BMC that shows `BootOrder` and refuses to change it, answering 400
with `PropertyUnknown` or `PropertyNotWritable` for it and no other message, is
not retried, and the message says the BMC refused to let Fleet change the boot
order. Each boot may then try the network before the disk until a later boot or
install puts the OS first, but an OS on the disk should still start. The
worker does not disable or delete the added option.

The worker fails when:

- the installer reports `failed:<code>`;
- the fetch window, 20 minutes, ends with no installer running. The message
  says whether the config was consumed by a transfer that failed, and
  otherwise how far the boot got: firmware fetched the loader and nothing
  fetched the config; the BMC still holds the one-time override, so firmware
  never took it; or firmware took the override and no request for the loader
  reached the endpoint. The endpoint records requests, not TLS handshakes, so
  it cannot tell the last two apart. When no loader was requested and the
  firmware's HTTP boot option for the arm is bound to another NIC than the
  boot interface, the message names both MACs. Some BMCs bind an `HttpBootUri`
  arm to the first NIC whatever the install asked for, so the network on that
  NIC must reach the boot endpoint, or the boot interface must be that NIC.
  The worker learns the NIC from the System's `BootOptions`, at each poll of
  the fetch window until it finds the option whose `UefiDevicePath` carries
  this window's loader URL, and journals the MAC of its `MAC(...)` node as
  `install-arm NIC`. Neither the URL nor its secret is journaled or shown. It
  is a diagnosis, never a refusal, since the other NIC may reach the boot
  network too, and a BMC that lists no such option leaves the message as it
  was;
- the endpoint takes a first-boot report before the disk boot;
- the window closes, or the endpoint no longer holds the window the operation
  opened;
- the server stays off without `written`;
- the report does not match, or is stamped after the 60-minute report window
  plus 1 minute of clock skew;
- the deadline passes, 60 minutes for a staff install.

Once the first-boot report is verified, the install succeeds. If the window
then will not close after three tries, the evidence records `install-close
failed; the window expires on its own` and the install still succeeds.

#### A power on the BMC answers with HTTP 503

Some BMCs answer a `Reset On` with HTTP 503 while they are busy, as just after
a shutdown or an arm. The worker sends the same `Reset On` again at each poll,
every 5 seconds, for up to 2 minutes. Repeating `On` is safe: a server that is
already on stays on. Before each repeat the worker checks:

- that no newer operation holds the Device;
- the power state and the boot override, when the BMC can show them. A server
  that reads on is not sent another power on. One that reads off is sent it
  only while it still holds this install's one-time override, or, for the disk
  power on, no override. Otherwise the install fails, so the power on never
  boots what someone else armed;
- the window, as before the first one. If the endpoint served this window's
  loader, the boot began, whatever the BMC answered, and nothing more is sent.

After a 503, only a server that reads on or a delivery from this window shows
that the boot began. An override that is gone does not: the BMC may have
dropped it and left the server off. When the override reads consumed and the
BMC still stores this install's URL, the server may be starting, so the worker
sends nothing more and waits for that proof until the 2 minutes end. A worker
resumed in that wait goes on waiting until 2 minutes after the recorded send.

A person who powers the server on within those 2 minutes is taken for the
worker's own power on, so if the fetch window then ends with nothing having
fetched the config, the worker may shut the server down again. The power on that
applies a firmware setting is repeated only while a read shows the server off,
with no override and the boot settings the plan read. No other reset is ever
repeated: a second `ForceOff`, restart or power cycle could stop a server that
came up in between. If the BMC answers 503 for the whole 2 minutes the install
fails without waiting out the fetch window, because the BMC never accepted a
power on that a later delivery could confirm. Any other failed answer, such as a
500 or none at all, is not repeated.

#### An arm the BMC cannot show

Some BMCs accept the arm with a 2xx and then fail every read of the System with
a 5xx until the BMC restarts, while they hold the HTTP boot override. When the
PATCH was answered 2xx and the read back fails with a 5xx or a transport
failure, the worker journals `install-arm acknowledged` and leaves
`install-arm` itself not done. It then sends `Reset On` as usual. If the BMC
still cannot show the power after 10 seconds, the power on counts as sent, and
the endpoint's evidence decides:

- the loader served from this window's URL proves that firmware took the arm,
  and `install-arm` is journaled done once the installer reports `written`;
- no request for the loader by the end of the fetch window fails the install
  (`no request for the loader reached the boot endpoint, and the BMC accepted
  the HTTP boot arm but could not show its boot settings after it`). The undo
  sends the normal clear and says so if the BMC still cannot be read.

Every clear the worker sends names `HttpBootUri`, null or an empty string,
because a BMC can leave the URI and the `UefiHttp` target armed after a clear
that omits it. Anything else keeps the arm's outcome unknown, and the server is
not powered on: a PATCH answered with a 5xx or lost, even if the BMC applied
it; a read that shows other settings; a 4xx, 412 or a missing ETag. The same
applies to the burn-in's arm, and the boot diagnostic is unchanged.

The site store lives in memory, so after a site restart the journal is gone.
What is left is the begun record: before an install's first effect on the
server or the endpoint, the site writes to the install's handoff status that it
began it, and waits for the API server to confirm the write. See [the begun
record](site-execution.md#the-begun-record). A new site process reads it:

- If the handoff already carries this assignment's result, the site adopts it
  and runs nothing.
- If there is no begun record, no site process sent anything for the install.
  Before the deadline the new process runs it from its first step, however long
  ago it was admitted. After the deadline it ends `Stale`, with nothing sent.
- If there is a begun record, an earlier process began the install. The new
  process never runs it again. It recovers it, and the install ends `Failed`
  (`StepFailed`, or `DeadlineExceeded` after the deadline) with a message that
  says the outcome is unproven:

| What the recovery finds | What it does |
| --- | --- |
| The endpoint still holds the operation's window | Closes the window and clears an override that is still the install's. It never powers the server on or off. A customer install's window closes only for its owner, so the new process closes it with the owner the endpoint reports |
| The endpoint cannot be reached | Keeps asking for 2 minutes, then sends nothing. The same when the BMC checks fail |
| No window, and an override or HTTP boot URI is pending | Sends nothing. The worker cannot prove the override is its own, so it leaves it: clear the boot override before running the install again |
| No window, no override pending, and the server is on | Sends nothing. The server may be running the installer or the OS the earlier process booted |
| No window, no override pending, and the server is off | Sends nothing. Nothing is left to undo, and the disk may still have been written |

An install interrupted while the worker prepared the firmware is recovered the
same way. The firmware setting the earlier process wrote is left as it is, and
the next install finds and adopts it.

The site Deployment uses `Recreate`, so any change to it replaces the site
process and drops its journal. The old process drains first: a running install
goes on to its end for up to 30 minutes before the process exits, and one that
needs longer is cancelled and then recovered by the new process. A crash or a
lost node gets no drain. An install created during the rollout is different:
nothing began it, so the new process runs it. See [rollouts and
restarts](site-execution.md#rollouts-and-restarts).

### Installer failure codes

The installer posts one code with `failed`, and the `Failed` message reads
`the installer failed before writing the disk: <code>`. The full error, which
may hold URLs, is printed only on the server's console. The disk, seed and
boot-entry codes are in the [installer
README](../../hack/installer/README.md#failure-codes).

`target-disk-member` names the device behind it when the installer can. For a
filesystem the target shares with another device, it posts the target's
device, the other device, the serial of the NVMe disk it is on, the shared
filesystem UUID and its type, as when an old OS was mirrored across two disks.
An install erases no disk but the target, so the other disk's old contents
stay until a [disk
wipe](../development/device-custody.md#device-disk-wipes) that a Fleet admin
orders clears its signatures. A wipe needs the BMC to report the server's
drives, which an install does not. For a member signature on the target itself,
such as one half of an md mirror or an LVM physical volume, it names the
target's device, its disk serial, the member type and its UUID.
`fs-uuid-collision` and `part-uuid-collision` name the other device and the
identifier it already carries. No other code carries detail, a field that does
not fit its form is left out, and the [rollout
order](../development/https-install-contract.md#rolling-out-refusal-detail)
applies.

A target that holds a stale LVM physical volume or md RAID member is installed
over when every member of its volume group or array is on the target and
nothing has it active, mounted or open. The installer reads the LVM and md
metadata itself and never activates anything. It refuses `target-disk-member`
when a member is on another disk, naming that device, its NVMe serial and the
volume group or array, and when a member is on no disk it can see. A `written`
install lists the members it overwrote in the `BootWindow`'s
`status.installer.overwritten` and in the installation's evidence as
`overwrittenMembers`; see [installer step
7](../../hack/installer/README.md#what-the-installer-does).

The codes for the image download:

| Code | What failed | Where to look |
| --- | --- | --- |
| `image-dns-no-resolver` | The image host is a name and the boot DHCP lease carried no DNS servers. Refused before any request | The boot network's DHCP options |
| `image-dns-failed` | A resolver was configured and said the name does not exist, or the lookup kept failing | Outbound DNS from the boot network |
| `image-connect-failed` | No TCP connection to the image host or a redirect target, on any attempt | Outbound HTTPS from the boot network |
| `image-tls-failed` | The TLS handshake failed, including a certificate the system CA bundle does not trust or that is not valid now. A [private image](boot-endpoint.md#private-os-images) is fetched from the endpoint and trusts the boot root only | The server's clock, an intercepting proxy, or the mirror's certificate |
| `image-redirect-refused` | A redirect to a non-https URL, or more than 5 | The image URL |
| `image-request-failed` | The connection was made and dropped, or sent no answer headers for 60 seconds, on the last attempt | The mirror, or a middlebox on the path |
| `image-http-status` | The mirror answered something other than 200 or 206. A 408, 429 or 5xx was retried first | The image URL |
| `image-body-cut-first-quarter`, `-second-`, `-third-`, `-fourth-quarter` | The body was cut short, or silent for 60 seconds, on the last attempt; the quarter is how far the furthest attempt got | The path to the mirror |
| `image-source-changed` | A resume came back as another object: another length, `ETag` or `Last-Modified`, or a range not asked for | The mirror replaced the image mid-download |
| `image-stage-failed` | The image could not be written to, or read back from, its RAM staging file | The installer's console |
| `image-digest-mismatch` | The whole staged image is not the pinned SHA-256 | The image reference |
| `image-size-unknown`, `image-too-large`, `insufficient-memory` | The image size is unknown, does not fit the disk, or does not fit memory with 512 MiB spare | |
| `dhcp-lease-lost` | The boot NIC's lease was lost or renewed to another address, before the write | The DHCP server or relay's renewals |

Up to 8 image requests go out in all, first tries and resumes together, 2, 4,
8, 16 and then 30 seconds apart, inside the image client's 30-minute budget. A
request whose lookup fails for a temporary reason, that cannot connect, that
gets no answer headers within 60 seconds, or is answered 408, 429 or 5xx, is
tried again. A name the resolver says does not exist, a certificate failure, a
refused redirect, another 4xx and a missing resolver fail at once. A body cut
short is resumed with a `Range` request to the URL the first request ended at,
with the strong `ETag`, or a `Last-Modified` that counts as strong, in
`If-Range`. A `206` is taken only for exactly the remaining bytes; a `200`
restarts from the first byte. Only the size and SHA-256 of the whole staged
file decide whether it is kept.

The first lease loss is final, since the DHCP server may have handed the
address to another host in the gap. At its bound the download ends 30 minutes
after it starts, which leaves about 20 minutes of the 60-minute deadline for
the write, the read-back and the first boot.

Each code passes the status contract's `[a-z-]{1,32}` check, the only check the
endpoint and the site make.

## Configuring a site

A hardware site with none of the settings below offers no install. All of them
are optional objects in the Deployment.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-site-https-boot` (`envFrom`) | `FLEET_HTTPS_BOOT_URL` | The loader URL the BMC is armed with, e.g. `https://203.0.113.10/boot/v1/ipxe.efi` |
| | `FLEET_HTTPS_BOOT_ROOT_FILE` | `/etc/fleet-https-boot/root.pem` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN` | The endpoint's evidence origin, e.g. `https://203.0.113.10:443` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE` | `/var/run/fleet/https-boot/token` |
| | `FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE`, optional | `/etc/fleet-https-boot/earlier-roots.pem` |
| ConfigMap `fleet-site-https-boot-root` | `root.pem` | The boot root, mounted at `/etc/fleet-https-boot/root.pem` |
| | `earlier-roots.pem`, optional | The boot roots of earlier builds, PEM certificates only and at most 16, mounted at `/etc/fleet-https-boot/earlier-roots.pem` |
| Secret `fleet-site-https-boot-token` | `token` | The endpoint's evidence token, 32 to 4096 non-space characters, mounted at `/var/run/fleet/https-boot/token` with mode `0400` |
| ConfigMap `fleet-site-delivery` | `methods` | `[{"method":"NetworkBoot"}]` |

The four required `FLEET_HTTPS_*` keys are all or none. With
`FLEET_HTTPS_BOOT_EARLIER_ROOTS_FILE` set, a file that cannot be read makes the
site refuse every install and burn-in, and one that holds anything but
certificates stops the site at start. A partial set of the four stops the site
at start and names the missing keys. None of them is a digest: a published site
image carries the digests of the loader and the installer its own publish run
built, and expects the endpoint to serve those. See [Following a
build](#following-a-build).

Two more keys are optional and belong in no published deployment:
`FLEET_HTTPS_BOOT_LOADER_DIGEST` (`sha256:<loader>`) and
`FLEET_HTTPS_INSTALL_INSTALLER_DIGEST` (`sha256:<installer SHA256SUMS>`). A
site image built without digests, as a local build is, takes both from these
keys; without them it runs power operations and refuses every install and
burn-in before it reads a credential. On a published image each key is an
assertion: one that names the build's digest changes nothing, and one that
names another makes the site refuse every install and burn-in with a message
naming both digests.

A hardware site refuses `FLEET_HTTPS_BOOT_DEVICE`, `FLEET_HTTPS_BOOT_SOURCE`
and `FLEET_HTTPS_BOOT_TRUST`, which belong to the [boot
diagnostic](https-boot-diagnostic.md), so a site that sets any of them does not
start. `envFrom` turns every key of `fleet-site-https-boot` into a variable, so
that ConfigMap holds the settings above and nothing else. The site reads the
root and the token once at start. Both come from optional volumes, so a file
that is not there does not stop the site: it runs power operations and refuses
every install and burn-in before it reads a credential, with a message that
names the missing file and the Secret or ConfigMap key to create. A token or
root that is there and malformed stops the site at start.

The site needs nothing that describes the server. It takes the BMC endpoint,
the Redfish System, the system UUID and the BMC key from the admitted snapshot,
which the coordinator fills from the Device and its discovery; see [the
snapshot target](site-execution.md#the-snapshot-target). The server needs one
credential entry, its three keys in the Secret `fleet-site-bmc`, and no SSH
endpoint or host key. A site with no route of its own to the BMC network sets
[one proxy](site-execution.md#reaching-bmcs) for all of its BMCs. The site
takes no enrollment file: one started with the `--config-file` flag stops and
names the flag; see [removed
configuration](site-execution.md#removed-configuration).

Before the first install on a server, turn Secure Boot off. The worker enrolls
the boot root and powers the server off [itself](#preparing-the-server).

The boot network must give the installer what a download needs. Its DHCP must
hand out DNS servers when the image URL names a host, and keep renewing the
lease for the length of an install; the installer keeps its first address and
fails with `dhcp-lease-lost` if the lease goes. The site must let the boot
network send DNS and outbound HTTPS to the image host and to every host it
redirects to. An image kept in a private bucket comes from the boot endpoint
instead, so it needs only the route to the endpoint the install already uses:
[private OS images](boot-endpoint.md#private-os-images).

## Following a build

Nothing is filled in by hand when Fleet is built. One publish run builds the
boot files alone and builds the site image with their digests, while it builds
the boot image. It then checks that the boot image serves exactly those digests,
and publishes one bundle that names both images:

| Step of the publish run | Result |
| --- | --- |
| `hack/boot-https/publish-inputs` | Picks the boot root and boot address of the publish line, `main` or release tags, and fails the run when either is missing |
| `hack/boot-https/built-digests` | Builds only the loader, installer and burn-in stages for `linux/amd64`, pushes nothing, and prints their three digests |
| Build and push the site image | Starts from those three digests, alongside the boot image. They are linked into the site binary and set as the image's `net.datum.fleet.https-boot.*-digest` labels |
| Build and push the boot image | The loader, the installer and the burn-in image, each with its `SHA256SUMS` |
| `hack/boot-https/published-digests` | Resolves the pushed tag to the image's digest once, reads every platform by that digest, checks each file against its `SHA256SUMS`, and prints the three digests. Platforms that differ fail the run |
| `hack/boot-https/expect-digests` | Fails the run unless the boot image serves exactly the digests the site image was built with. On a mismatch no build record is made and no bundle is published |
| Record the boot image | A build provenance attestation for that digest. The next publish of the line carries earlier boot files from this image only after verifying it; see [the build record of a previous image](https-boot-diagnostic.md#the-build-record-of-a-previous-image) |
| Publish the bundle | `boot-https` names the boot image by tag and the digest the three were read from; `site/hardware` names the site image by its tag |

The site's digests are fixed when its image is built. A site never asks the
endpoint what it should expect: it asks for the loader with its own digest,
checks the bytes it gets, and names its own loader and installer digests when
it opens a window. An endpoint whose image holds the site's digests serves it,
as its own files or as ones carried from an earlier build. One that does not
is refused. An installation and a published image name neither digest, so an
image keeps installing after the site rolls to a build with another installer.

To read a build's digests:

```sh
go run ./hack/commissioning-request boot-digests --site-image ghcr.io/example/fleet-site-runtime:<bundle tag>
```

The tag is resolved to a digest once and the labels are read by that digest.
The output names `siteImage`, `loader`, `installer` and `burnIn`.

### While the endpoint and the site roll

The endpoint and the sites follow the same bundle from different clusters, so
for a while one side runs the build before. A digest moves only when its file
does. When one does:

- **The endpoint is ahead of the site.** Its image carries the files of the
  site's build, and installs and burn-ins run as before while the site is at
  most two boot-file changes behind, with the packaged three generations.
- **The site is ahead of the endpoint.** The endpoint does not hold the site's
  files. A run is refused before the first write to the BMC, after the worker
  asked for 45 seconds, and the next run passes once the endpoint has rolled.

Roll in the order the [boot endpoint guide](boot-endpoint.md#a-rollout-to-another-image)
gives: the endpoint before the sites. A change that adds a field to a wipe's
result rolls the other way; see
[rolling out a wipe change](../development/device-custody.md#rolling-out-a-wipe-change).

| What the endpoint does not hold | Refused with |
| --- | --- |
| The site's loader | `TargetUnsupported`: the boot endpoint serves another loader than this site's build expects, and nothing was sent to the server |
| The site's installer | `MediaWindowRefused`: the boot endpoint serves another installer than this site's build expects, and nothing was sent to the server |
| The burn-in image a plan pins | `MediaWindowRefused`: the site's boot endpoint serves another burn-in image than the plan pins |

Create the installation again once both run the same build.

### Rolling out a wipe's boot root evidence

A disk wipe's evidence can carry `bootRoot` and `bootRootReason`. A manager
that does not know the fields refuses that evidence, and the wipe, which has
already wiped its disks, ends `Failed` with `InvalidEvidence`.

- **Roll the manager before the sites.** A site sends the fields only when
  the wipe's admitted snapshot sets `wipeEvidenceBootRoot: accepted`, which
  only a manager that takes them sets. Otherwise the site leaves them out and
  records the outcome in the `Succeeded` message when a root may stay.
- **Do not roll the manager back to one without the fields while a wipe it
  admitted is running.** That wipe's evidence carries them.

Run no wipe until the [whole wipe rollout](../development/device-custody.md#rolling-out-a-wipe-change)
is done.

### A build published during an operation

Every build of the followed branch rolls the endpoint and every site that
follows it. The endpoint keeps its windows in the cluster's API and replaces
its replicas one at a time, so its roll does not end an operation; see
[redeploying the endpoint](boot-endpoint.md#redeploying-the-endpoint). The site
Deployment uses `Recreate` and keeps its journal in memory. A stopping site
waits for a running install or burn-in for up to 30 minutes. A build published
during an operation can still end it once that wait runs out, or when the build
changes the installer or the burn-in image before the operation was served its
config; see [a rollout to another
image](boot-endpoint.md#a-rollout-to-another-image).

Each ends `Failed`, never as a pass or a failed burn-in:

| What rolled | An install ends | A burn-in ends |
| --- | --- | --- |
| The endpoint's window: deleted, or replaced by another open under its key | `StepFailed`: the boot endpoint no longer holds the install window this operation opened. The site clears its boot override and does not change power | `StepFailed`, followed by what the undo did: the override cleared, the server shown powered off |
| The endpoint, to another boot image before the server fetched the old one | `StepFailed` when the fetch window ends: no installer running. The disk is not written | The same for the burn-in image |
| The site, with the window still open | `StepFailed`: the endpoint already holds this operation's window. The new site process closes the window, clears the override and does not change power | `StepFailed`. The server is powered off, the override cleared and the window closed |
| Both, before the new site process looks | `StepFailed` with the outcome unproven, whatever the server shows. A boot override still pending is left in place. `DeadlineExceeded` after the deadline. Nothing is sent to the server | The same, never `Stale`. The image powers the server off by itself no later than the plan's duration plus 15 minutes after it started |
| Either or both, for an operation created during the roll that no site process began | It runs once the new site process is up, if its deadline leaves it the time | The same |

After an install ends this way the server is left as it was: it may be on, and
the installer may be running or may have written the disk. Create the
installation again once the endpoint and the site run the new build. A new
installation powers the server off and arms it again by itself. If the message
says a boot override is pending, clear it on the BMC first. After a burn-in
ends this way the capacity is not `Prepared`; create the commissioning again
once both sides run the new build, and check that the server is off.

## Tests

```sh
go test -race ./internal/site/redfishwork -run HTTPSInstall
go test ./internal/site/... ./cmd/fleet-multiplane
./hack/validate-hardware-site-render.sh
./hack/redfish-lab/self-test.sh
```

The worker tests drive a fake Redfish BMC and a fake boot endpoint. They cover
a full success proven by custody's evidence checks, a refusal before effect
for each precondition above, server preparation (enrollment with and without
the owner GUID retry, power off, graceful and forced), root removal and its
failures, each outcome named in the restore step with an unreadable journal
counted as kept, a failed install that leaves the root and the server as they
are, a busy power on, an arm the BMC cannot show, resume after a restart at each journaled step, the begun record and
its recovery table, lost responses, and each failure with its undo. The lab
BMC's self tests cover BIOS and UEFI mode.

The simulated acceptance runs one staff `DeviceInstallation` against a lab
server with a target disk and a decoy disk, then the negatives, which each fail
for their own cause and are checked by the worker's failure message:

```sh
gh workflow run multiplane-acceptance.yml --ref <branch> -f mode=https-install
task multiplane:https-install-acceptance
```

| Phase | Proves |
| --- | --- |
| `unprepared` | A powered-on server with no certificate enrolled and a BMC that refuses a certificate without an owner GUID |
| `install`, `verify` | `Succeeded` only from the report; the report names the target disk; the decoy is unchanged; the override is cleared; no window is left; the root is removed afterwards; the installed seed names the host after the Device and the first boot ran cloud-init from the NoCloud datasource |
| `neg-secure-boot` | A refusal before the first write: no certificate POST, no reset, no boot PATCH and no window |
| `neg-firmware-trust` | The firmware is not given the root: no loader is served and the install fails when the fetch window ends |
| `neg-wrong-uuid` | A different system UUID fails with `system-uuid-mismatch`; both disks unchanged |
| `endpoint-restart` | The endpoint restarts after the installer posted `started`; the install still ends `Succeeded` |
| `neg-site-restart` | The site restarts after the installer posted `started`: `Failed`, the disk written then disarmed, with one arm |

The lab runs the endpoint on a lab bridge inside the site runtime, with a lab
root, and the installer fetches the pinned image from its public mirror. The
site runtime drops everything a target forwards off the bridge except to the
boot Service and outbound HTTPS to public addresses. The negatives read the site
store through a loopback probe that only the `--lab-store-probe` flag turns on.
