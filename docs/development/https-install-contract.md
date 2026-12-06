# HTTPS OS install: contract and custody

[Development guide](README.md) · [Device custody](device-custody.md)

Status: implemented and unwired. Custody admits a staff install and decides
what proves it succeeded. The interfaces between the boot endpoint, the site
worker, the installer and the installed OS are frozen in
`internal/httpsboot/install_contract.go`. No endpoint, worker, installer or
site serves an install yet; those land in later slices built on this one.

The frozen contract has changed once, on purpose: the window no longer
carries a source address. [No source address lists](#no-source-address-lists)
says what changed and why.

## What changes for staff

A staff member creates one `DeviceInstallation` for a free physical server.
It reaches `Succeeded` only when the freshly installed OS reports in from its
first boot, from that server, off the chosen disk, running the admitted image.
Before this change, custody refused every staff installation with
`CreatorNotPermitted`.

Provider installations behave as before, with one tightening: a provider
installation's success must now carry evidence. Every site's install worker
already returns evidence with every success, so no real result changes.

## The request

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  generateName: server-example-install-
  namespace: default
  labels:
    fleet.datumapis.com/device-uid: <Device UID>
spec:
  creator:
    username: <caller>
  deviceRef:
    name: server-example
  authority:
    serviceRequest:
      reason: <why>
  image:
    name: fleet-installer
    digest: sha256:<installer SHA256SUMS digest>
    firmwareModes:
      - UEFI
    downloads:
      - name: os
        reference: https://cloud.debian.org/images/cloud/bookworm/<build>/debian-12-generic-amd64-<build>.raw@sha256:<hex>
  bootInterface: <Device interface name with a MAC>
  targetDisks:
    - serial:<NVMe serial>
  delivery:
    method: NetworkBoot
```

## Admission

Custody's operations table gains one row:

| Kind | Creator | Authority | From holder | Naming | Queues |
|---|---|---|---|---|---|
| `DeviceInstallation` | Staff | `serviceRequest` | `None` | generated | no |

While it runs, the holder is `Service`; when it ends, `None`. The deadline is
60 minutes (`ServiceInstallationDeadline`); a provider installation keeps its
40 minutes or its virtual media phases.

A staff installation is refused, ending `Failed` with nothing sent, when:

| Condition | Reason |
|---|---|
| No row: staff with `allocationRef`, or a service principal with `serviceRequest` | `CreatorNotPermitted` |
| The server is allocated, releasing, already in service, or retired (custody holder `Retired`) | `HolderMismatch` |
| Custody's holder is `None` but an `Active` or `Releasing` allocation still names the Device, as after custody was lost and recreated | `HolderMismatch` |
| Created with a fixed `metadata.name`, or with a fixed name beside `generateName` (the name is not `generateName` plus the API server's 5-character suffix) | `NameMismatch` |
| Another operation is running | `OperationInProgress` |
| The Device is `Decommissioning` | `DeviceNotActive` |
| Bootstrap data; a method other than plain `NetworkBoot`; a `bootNetwork`; `firmwareModes` other than exactly `[UEFI]`; downloads other than exactly one `os` at `https://…@sha256:<hex>`; `targetDisks` other than exactly one `serial:<serial>` | `ServiceInstallInputs` |
| Discovery has not read the system with the Device's UUID; or discovery reports storage and no drive, more than one drive, or a RAID member with the serial | `TargetDisksUnknown` |
| Every check an installation already has: delivery offered and qualified, boot interface with a MAC, current identity, unique BMC key | as before |

A read of the allocations that fails decides nothing: the installation stays
`Pending` and is checked again until the staff expiry cancels it.

### When the operator's serial is not checked

Discovery records a System's storage as unknown (nil), rather than as a
list, when:

- the BMC links no Storage collection for the System;
- the System reports more than 32 drives (`redfish.MaxInventoryDrives`);
- a drive's ID cannot be recorded, so the list would be incomplete.

Admission then accepts the operator's `serial:<serial>` without comparing it
to any drive. Safety then rests on the installer alone: it writes only when
exactly one block device on the host carries that serial, and it refuses a
disk that is mounted or has holders.

## What proves success

The site's result evidence gains `firstBoot`, the installed OS's report as
the boot endpoint received it:

```json
{
  "steps": [
    {"name": "install-window", "completedAt": "2026-12-05T12:00:00Z"}
  ],
  "firstBoot": {
    "systemUUID": "f4ae43d8-9887-01df-d311-debf4ad6466b",
    "rootDiskSerial": "S5XXNA0R123456",
    "imageDigest": "sha256:<hex>",
    "bootMode": "UEFI",
    "reportedAt": "2026-12-05T12:41:07Z",
    "from": "192.0.2.22"
  }
}
```

A staff installation's `Succeeded` result ends `Failed` with
`InvalidEvidence` unless `firstBoot` is present and:

- `systemUUID` equals the admission snapshot's, ignoring case;
- `rootDiskSerial` equals the target serial exactly;
- `imageDigest` equals the `os` download's digest;
- `bootMode` is `UEFI`;
- `reportedAt` is no earlier than the admission and no later than one
  minute (`FirstBootClockSkew`) after the coordinator accepts the result.

`reportedAt` is the endpoint's clock: the time it received the report. The
coordinator checks it against its own clock, so the endpoint host needs
synchronized time. An endpoint clock more than a minute ahead of the
coordinator's fails a good install with `InvalidEvidence`. A clock behind
fails only if it lags by more than the time between admission and the
report, which is the whole install. The central endpoint and the
coordinator both run on GKE nodes, which keep time from Google's metadata
server, so one minute is kept: it is far above their drift, and a wider
window only admits reports stamped further in the future.

The snapshot and admission time are custody's `activeOperation` copy, not
the operation's `status`, which a status writer could change. Evidence of
`{}` fails for lack of `firstBoot`, and evidence of `null` is refused for
every kind that records evidence.

The evidence also keeps its existing bounds: at most 10 steps, no
`installerVerifiedBootstrap`, 4 KiB in all, no unknown field. No CRD changes:
the status `evidence` field already preserves unknown fields.

## No source address lists

This is a breaking change to the frozen window API. It removes every device
and site address from configuration, so adding a server or a site needs no
endpoint or enrollment edit.

Before, the worker sent the server's address and the endpoint served the
window to that address only:

```json
{
  "device": "default/server-example",
  "operation": "<operation key>",
  "fence": 7,
  "source": "203.0.113.22",
  "macs": [
    "02:00:00:00:00:01"
  ],
  "installerDigest": "sha256:<hex>",
  "fetchExpires": "2026-12-05T12:15:00Z",
  "reportExpires": "2026-12-05T13:00:00Z",
  "config": {}
}
```

Now `OpenRequest` has no `source`, and the endpoint learns it:

```json
{
  "device": "default/server-example",
  "operation": "<operation key>",
  "fence": 7,
  "macs": [
    "02:00:00:00:00:01"
  ],
  "installerDigest": "sha256:<hex>",
  "fetchExpires": "2026-12-05T12:15:00Z",
  "reportExpires": "2026-12-05T13:00:00Z",
  "config": {}
}
```

- **A request that still names `source` is refused with 400.** The decoder
  rejects unknown fields, and a worker that believes it chose the source must
  not be answered as if it had. The site worker and the endpoint therefore
  move together: an older worker cannot open a window on a newer endpoint.
- **A window opens with no source and pins itself on first use.** The first
  boot-port request that names one of the window's MACs
  (`/boot/v1/next/<mac>`) while its fetch is open, or that carries its
  capability, pins the window to that request's source address. The pin
  never changes. Every later route for the window answers the pinned source
  only: another source gets 404 on the next script, the window files and the
  installer status, and `rejected-source` on the report, as before.
- **Two sources that name the same MAC at once: exactly one is pinned.** The
  match and the pin happen under one lock. The other source is answered as
  if there were no window.
- **A report never pins a window.** A report that reaches a window no boot
  has pinned is `rejected-source`, whatever token it carries.
- **Two live windows never share a MAC.** The open is refused with 409 if
  another live window holds the Device or any of the MACs. This replaces the
  one-window-per-source rule, and it is what makes a MAC name one window.
  Two servers behind one address may now install at once.
- **`WindowStatus` gains `source`,** the pinned address, empty until the pin.
  `VerifyReport` takes no source argument: it requires the window to be
  pinned and the report's `from` to equal the pin. The result evidence's
  `firstBoot.from` is unchanged, so it still records where the server
  booted from. `WindowStatus` is decoded strictly, so an older worker also
  cannot read a newer endpoint's status.
- **The endpoint's `-allow` and `-evidence-allow` flags are removed.** It
  refuses to start with either. The loader was always public. The evidence
  and window routes on the public port are admitted from any source and
  guarded by the bearer token alone; a request without it gets 401 before
  its path, method or body is read, so it cannot tell an open window from an
  unknown one and cannot open, read or close one.
- **The enrollment's `httpsInstall` field and the per-Device opt-in are
  removed.** A site configured for HTTPS install installs any Device it
  enrolls once staff create the installation. An enrollment that still
  carries `httpsInstall` stops the site at start.

### What this costs

The pin is trust on first use, and the thing first use is matched on is a
MAC in a URL path. A MAC is not a secret and proves nothing about the
caller. Anyone who knows a boot MAC of a server with an open, unpinned
window, and reaches the endpoint before that server's loader does, is pinned
in its place. They then receive the capability and the single-use config,
which carries the report token, and the real server gets 404 and installs
nothing. With the token they can post a report the window accepts, so the
installation can end `Succeeded` for a server that was never written. The
configured source list used to prevent this for any caller outside the list.

What still bounds it:

- The window exists only for an admitted staff installation, for at most the
  20 minute fetch window, and only one per Device.
- The caller must know one of that server's boot NIC MACs.
- The report must carry the admitted system UUID, target disk serial and
  image digest, which the stolen config names, so this is not a defense
  against a caller who holds the config.
- The pinned source is in the window status, the endpoint's `window-pinned`
  event and the result's `firstBoot.from`, so a pin to an address that is
  not the server's is recorded.
- The installer on the real server still refuses unless DMI's system UUID
  matches, so a window pinned by the wrong real server writes nothing.

Binding the window to something the server alone holds is not in this
change.

## The frozen interfaces

`internal/httpsboot/install_contract.go` holds types, routes, limits and
validators only. The endpoint, worker and installer slices code against it
without reading each other.

| Interface | Producer → consumer | Contract names |
|---|---|---|
| Window open, status, close | worker → endpoint evidence port | `WindowAPI`, `OpenRequest`, `WindowStatus`, `EvidenceWindowsPrefix`, `EvidenceWindowCloseSuffix`, `ErrWindowConflict`, `ErrWindowDenied`, `ErrWindowInvalid` |
| Next script | endpoint → iPXE | `NextPrefix`, `NextPath`, `ParseNextPath`, `NextScript` |
| Window files | endpoint → iPXE, installer | `WindowPrefix`, `WindowPath`, `ParseWindowPath`, `WindowKernel`, `WindowInitrd`, `WindowConfig`, `WindowStatusFile` |
| Kernel command line | iPXE → installer | `CmdlineConfig`, `CmdlineMAC`, `ParseCmdline` |
| `config.json` | worker → endpoint → installer | `InstallConfig`, `InstallConfigVersion`, `ValidateRendered`, `WithStatus`, `Validate`, `DecodeInstallConfig` |
| Installer status | installer → endpoint | `InstallerStatus`, `InstallerStarted`, `InstallerWritten`, `InstallerFailed`, `DecodeInstallerStatus` |
| First-boot report | installed OS → endpoint → worker | `InstallReport`, `ReceivedReport`, `ReportPrefix`, `ReportURL`, `DecodeInstallReport`, `Received`, `Repeats`, `Report*` outcomes |
| Worker's check | worker | `ReportExpectation`, `WindowStatus.VerifyReport` |
| Spec fields | staff → custody, worker | `ParseTargetDisk`, `TargetDisk`, `ParseOSImage`, `OSDownloadName` |
| Keys and secrets | all | `WindowKey`, `ValidWindowKey`, `NewSecret`, `ValidSecret`, `SecretSHA256`, `SecretMatches`, `CanonicalMAC`, `HexHypMAC` |

`ReportConfig`, `InstallConfig`, `OpenRequest` and `InstallReport` print
and log the report token as `[redacted]` under every `fmt` verb and through
`slog`, as values or pointers; JSON still carries it. The redaction covers
these types only. A wrapper struct, slice or map holding one of them, logged
through `slog`'s JSON handler, is marshaled as JSON and carries the token,
so never JSON-log such a value.

Custody exports `ServiceInstallSerial` and `ServiceInstallImage`, which read
the target serial and the image from an admitted spec, for the worker.

## Decisions

Each pins down a point the design contract left open, or departs from it.
The smallest safe option was taken each time.

1. **The endpoint mints the capability; the worker's config carries no
   status URL.** The design has the endpoint mint the capability at window
   open, yet `config.json` names `/boot/v1/w/<cap>/status`, which the worker
   cannot know. The worker sends `OpenRequest.Config` with `status` absent
   (`ValidateRendered` refuses one), and the endpoint sets it with
   `WithStatus` when it serves the config. The served form is checked with
   `Validate`.
2. **No separate token digest in the open request.** The endpoint derives
   `sha256(token)` from `Config.Report.Token`, so the two cannot disagree.
3. **The window key is `WindowKey(custody.OperationKey(...))`**, the first 16
   hex of its SHA-256, as the media service's key is. The route key must
   equal it.
4. **Close is `POST /evidence/v1/windows/<key>/close`**, as the media
   service's is, and succeeds for a closed or unknown window.
5. **Window refusals map to three errors.** 409 is `ErrWindowConflict`
   (another window for the key, the Device or one of the MACs; installer
   digest mismatch; no room), 401 and 403 are `ErrWindowDenied`, and 400 is
   `ErrWindowInvalid`. Each means no window state changed.
6. **`WindowStatus` also names its `operation` and `fence`,** so a worker that
   finds a window can tell whether it is its own, and the `source` the window
   is pinned to.
7. **An installer status code is required only for `failed`.**
8. **Serials are 1 to 56 characters of `[A-Za-z0-9._-]`, starting with a
   letter or digit, compared exactly.** So `.`, `..` and `-x` never reach a
   path or a command line. 56 is what fits the 63-character `targetDisks`
   limit after `serial:`.
   Discovery serials are trimmed of padding before comparing; case is not
   folded.
9. **A RAID member with the serial refuses, and so do two drives with it.**
   The design counted only drives outside a volume; counting all of them
   refuses an ambiguity the narrower rule would admit.
10. **A system discovery did not read refuses `TargetDisksUnknown`.** Only a
    read system whose BMC reports no storage uses the operator's serial.
11. **Custody's proof also checks the image digest and UEFI boot mode,** not
    only the UUID and serial the design named. The worker checks the same
    in `VerifyReport`, plus that the report came from the source the
    window is pinned to and no duplicate arrived.
12. **`TargetDisksUnknown` is declared from both the coordinator and the
    worker for installations.** Wipes still declare it from the worker only.
13. **`EvidenceRequired` is set for every installation**, as the design
    asked. It also closes a gap: an evidence-less success used to skip the
    bootstrap check.
14. **The system UUID in `config.json` and reports is lowercase.** The worker
    lowercases the snapshot's UUID; custody compares ignoring case.
15. **The image URL must be https with a path and no user, query or
    fragment.** A mirror for the simulated mode is a different URL with the
    same digest and needs its own installation.
16. **Every URL the contract checks is lowercase `https://`, printable
    ASCII, with no space, control character, `?` or `#` anywhere in the raw
    text.** An image URL may name a port, written in decimal in 1-65535
    with no leading zero, such as a lab mirror on `:8443`. Endpoint URLs
    (report, status, the command line's config URL) name no port, carry no
    percent encoding, and their host is a unicast IPv4 address: not
    broadcast, multicast, loopback or unspecified.
17. **`bootID` is informational.** `Repeats` compares the system UUID, root
    disk, image digest and boot mode. An OS whose first `200` was lost and
    that rebooted before retrying sends a new boot ID; that retry is the
    same install and answers `repeated`, not a `409` duplicate that would
    fail a good install.
18. **A staff install's name must be one the API server generated.** The
    API server keeps a fixed name sent beside `generateName`; otherwise it
    names the object `generateName`, cut to 58 bytes, plus 5 characters from
    `bcdfghjklmnpqrstvwxz2456789` (k8s.io/apiserver v0.37.3
    `pkg/storage/names/generate.go:44-53`, k8s.io/apimachinery v0.37.3
    `pkg/util/rand/rand.go:83`; custom resources use that generator,
    k8s.io/apiextensions-apiserver v0.37.3
    `pkg/registry/customresource/strategy.go:82`; Milo pins v0.37.3). The
    staff installation's admission refuses any other name. A fixed name of
    exactly that shape cannot be told apart and is admitted. Commissioning
    and power rows are unchanged.
19. **The proof sees custody's record.** The coordinator hands every kind's
    proof a copy of the operation whose snapshot, admission time and
    deadline come from custody's active operation and whose finish time is
    the moment it accepts the result.

## Existing site workers

Until the worker slice lands, no site runs a staff installation. Each
existing installation worker refuses the staff shape in its check, before
anything is sent:

- Redfish network boot refuses any pinned download, and its target check
  accepts only the enrolled `disk-0`.
- The local VM site installs only its own verified image, booted in BIOS
  mode, so a UEFI-only image is refused.
- The simulator refuses target disks other than its enrolled ones.

The staging hardware site registers no installation worker and answers
`UnsupportedKind`. The worker slice adds explicit refusals of a
`serviceRequest` installation to these workers.

## Tests

```sh
go test ./internal/httpsboot/
go test ./internal/custody/ -run 'CheckTargetSerial|CheckServiceInstallationShape|APIServerGeneratedName|InstallationRowsAndDeclarations|InstallationEvidenceBounds'
KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.2 use 1.37.0 -p path)" go test ./internal/custody/ -run TestServiceInstallation
```

The envtest run covers admission from `None`, refusal from `Allocation` and
`Release`, the generated-name rule, the creator and authority pairs, the
input shape, a decommissioning Device, an allocation still naming a free
Device, a fixed name beside `generateName`, an ambiguous or unknown serial,
the storage-unknown fallback, each proof mismatch ending `InvalidEvidence`
(including a report stamped before admission or in the future, `{}`, `null`
and a tampered status snapshot), and a provider installation still
succeeding on its worker's evidence and failing on `null`.
