# HTTPS OS install: contract and custody

[Development guide](README.md) · [Device custody](device-custody.md)

Custody and the physical HTTPS worker implement this contract. The interfaces
between the endpoint, site worker, installer and installed OS are in
`internal/httpsboot/install_contract.go`.

The frozen contract has changed twice, on purpose. The window no longer
carries a source address: [No source address lists](#no-source-address-lists)
says what changed and why. The config and the installer status gained the
fields cloud-init configuration needs, accepted and not yet used:
[Fields for cloud-init configuration](#fields-for-cloud-init-configuration).
An OS image may now be kept in a private bucket, which the endpoint serves
to the window's server only: [Private OS images](#private-os-images).

## What changes for staff

A staff member creates one `DeviceInstallation` for a free physical server.
It reaches `Succeeded` only when the freshly installed OS reports in from its
first boot, from that server, off the chosen disk, running the admitted image.
Before this change, custody refused every staff installation with
`CreatorNotPermitted`.

### Allocation-authorized physical HTTPS installations

The Metal provider uses the allocation authority row, **not** a staff service
request. It names the operation from the allocation name and Installation UID,
and copies the allocation's `spec.httpsInstall.bootMACAddress`, `bootInterface`
and `targetDisks` into the operation. The image name and digest are the
provider image's; the sole `os` download pins the raw OS image. Neither names
an installer: the site boots the installer of its own build, and no check
compares an installation with it.

Custody requires the matching allocation holder, an active allocation for the
same Device incarnation, and matching allocation pins. It rejects a changed
boot MAC. At admission and again before the courier sends the assignment,
fresh discovery must account for every drive in the cleaned handoff. Fleet
rebuilds the manifest under the allocation's pinned policy and compares every
field, including serial, firmware and capacity. An added, changed, missing or
unidentifiable non-target drive blocks dispatch too. The site checks the
admission snapshot's Installation UID and boot MAC before opening a window;
only that MAC is allowed, not every NIC the BMC can enumerate. The installer
must find the target disk by serial, and success requires the same checked
first-boot report as a staff install. Custody remains with the allocation.
For allocation installs the endpoint starts with first-boot reports disabled.
A valid early report gets HTTP 425 and is not retained; the installed reporter
retries. After observing power on from disk, the worker confirms the
operation, fence and boot-secret digest over the evidence listener.
Only that window can then accept the report. The confirmation can be replayed
without repeating a power action. A legacy verified or closed journal without
that phase cannot prove a customer installation.
This path accepts plain UEFI network boot without a boot-network attachment
or bootstrap payload. It can carry
[public user-data](#public-user-data) in the spec. Generic provider installations without `httpsInstall`
retain their previous evidence contract and cannot run on this HTTPS worker.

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
    name: <image name>
    digest: sha256:<image digest>
    firmwareModes:
      - UEFI
    downloads:
      - name: os
        reference: https://cloud.debian.org/images/cloud/bookworm/<build>/debian-12-generic-amd64-<build>.raw@sha256:<image digest>
  bootInterface: <name of one of the Device's spec.interfaces with a MAC>
  targetDisks:
    - serial:<NVMe serial>
  delivery:
    method: NetworkBoot
```

Three fields are easy to get wrong:

- **No `spec.httpsInstall`.** A staff installation takes its boot MAC from
  the Device interface `bootInterface` names. `httpsInstall` carries the MAC
  an allocation pinned, so only an allocation's installation sets it, and a
  staff installation that sets it is refused with `ServiceInstallInputs`.
- **The `os` download is pinned.** Its `reference` ends in
  `@sha256:<64 lowercase hex>`, the digest of the image file it names, and
  the installed OS's first-boot report must name that digest. Write the
  image's digest in `image.digest` too; admission does not compare the two.
  A reference with no digest, or a short one, is refused with
  `ServiceInstallInputs`, and the message suggests `image.digest` when that
  field holds a `sha256:` digest.
- **`bootInterface` is a Device interface name.** It must equal the `name`
  of one of the Device's `spec.interfaces` that records a `macAddress`, the
  name the inventory registrar wrote, such as a NetBox interface name.
  Admission never matches it against the Redfish `EthernetInterface` IDs
  discovery records under `status.discovery`, so an ID such as
  `NIC.Slot.1-1` that is not also a spec interface name is refused with
  `BootInterfaceUnknown`. The refusal lists up to eight of the interface names
  the Device has with a MAC, and counts the rest.

One optional field changes what the installer overwrites.
`overwriteMembersWithAbsentPartners: true` lets it overwrite a stale md or
LVM member on the target whose other members are on no disk it can see,
such as one half of an old mirror whose other disk was wiped. A member with
a partner on another visible disk is refused all the same, and so is any
member while another visible disk carries a signature other than a
partition table, a plain filesystem, swap or an LVM physical volume that
belongs to no volume group. Only a staff network boot
installation sets it: the CRD refuses it beside `allocationRef` or without
`delivery.method: NetworkBoot`, admission refuses it with
`ServiceInstallInputs` or `DeliveryInputsMismatch`, and the site worker
refuses it before it opens a window. The worker sends it to the installer as
`targetDisk.overwriteMembersWithAbsentPartners`, and the installation's
evidence records `overwriteMembersWithAbsentPartners: true`. Custody refuses
evidence that records it for an installation that did not set it. See
[installer step 7](../../hack/installer/README.md#what-the-installer-does).

## Admission

Custody's operations table gains one row:

| Kind | Creator | Authority | From holder | Naming | Queues |
|---|---|---|---|---|---|
| `DeviceInstallation` | Staff | `serviceRequest` | `None` | generated | no |

While it runs, the holder is `Service`; when it ends, `None`. The deadline is
60 minutes (`ServiceInstallationDeadline`), also used for allocation-authorized
physical HTTPS installs. A generic provider installation keeps its
40 minutes or its virtual media phases.

A staff installation is refused, ending `Failed` with nothing sent, when:

| Condition | Reason |
|---|---|
| No row: staff with `allocationRef`, or a service principal with `serviceRequest` | `CreatorNotPermitted` |
| The server is allocated, releasing, already in service, or retired (custody holder `Retired`) | `HolderMismatch` |
| Custody's holder is `None` but an `Active` or `Releasing` allocation still names the Device, as after custody was lost and recreated | `HolderMismatch` |
| Created with a fixed `metadata.name`, or with a fixed name beside `generateName` (the name is not `generateName` plus the API server's 5-character suffix) | `NameMismatch` |
| Another operation is running | `OperationInProgress` |
| The Device is `Decommissioning` or is being deleted | `DeviceNotActive` |
| `spec.httpsInstall` set; a sealed payload in `spec.bootstrap`; a method other than plain `NetworkBoot`; a `bootNetwork`; `firmwareModes` other than exactly `[UEFI]`; downloads other than exactly one `os` at `https://…@sha256:<hex>` or `gs://<bucket>/<object>@sha256:<hex>`; `targetDisks` other than exactly one `serial:<serial>` | `ServiceInstallInputs` |
| `spec.publicUserData` set, which only an allocation's install takes | `BootstrapUnsupported` |
| The spec is over 16 KiB (16384 bytes) as JSON, the most a site takes | `ServiceInstallInputs` |
| Discovery has not read the system with the Device's UUID; or discovery reports storage and no drive, more than one drive, or a RAID member with the serial | `TargetDisksUnknown` |
| Every check an installation already has: delivery offered and qualified, boot interface with a MAC, current identity, unique BMC key | as before |

A read of the allocations that fails decides nothing: the installation stays
`Pending` and is checked again until the staff expiry cancels it. So does
discovery that is not current, such as while a BMC stops answering and its
last inventory read grows older than two hours: the installation stays
`Pending` with `DiscoveryNotCurrent` and a message that it waits for
discovery, and is admitted once discovery reads the BMC again. BMC discovery
running with
[`refreshForInstallations`](../operations/bmc-discovery.md#scheduling) reads
the BMC at once for it. Discovery that found another identity ends it `Failed`
with `DeviceIdentityMismatch`. If no read completes within the five-minute
staff expiry, it ends `Cancelled` with `Expired`, and the message names the
discovery it waited for.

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
    "systemUUID": "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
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

The evidence also keeps its existing bounds: at most 10 steps, 8 KiB in all, no
unknown field, and no `installerVerifiedBootstrap` unless the install carries
bootstrap data. One that does succeeds only with the admitted data's digest
there. No CRD changes: the status `evidence` field already preserves unknown fields.

An install that overwrote stale LVM or md members also records them in the
evidence as `overwrittenMembers`, each with `device`, `type`, `uuid`, an
optional `volume` and an optional `partnerAbsent`, under the installer status's `overwritten` bounds: at
most 8, each device once. The evidence limit is 8 KiB because 8 of the
widest members come to about 2.7 KiB on top of the rest. Rolling the coordinator back to an earlier
build brings back its 4 KiB limit, which refuses up to 8 KiB of evidence
from an installation this build admitted and that is still in flight, so
let in-flight installations finish before rolling the coordinator back. The site copies them from the installer's written
status when it intends the disk boot, keeps them in a site record rather
than the journal's 1 KiB step payload, and sends the field only when the
admitted snapshot sets `installEvidenceOverwritten` to `accepted`. This
build's coordinator always sets it, because an earlier coordinator refuses
evidence with a field it does not know. If the endpoint cannot be read at
that moment and the installation names no bootstrap data, the disk boot goes
ahead without the list; the window still holds it until it is evicted.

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
  "loaderDigest": "sha256:<hex>",
  "installerDigest": "sha256:<hex>",
  "fetchExpires": "2026-12-05T12:15:00Z",
  "reportExpires": "2026-12-05T13:00:00Z",
  "config": {}
}
```

- **A request names the loader its server must be given.** `loaderDigest`
  is required. The window records it beside `installerDigest`, and the
  endpoint serves the window that loader and that installer, its own or
  ones its image carries from an earlier build. A request without it is
  refused with 400.
- **A request that still names `source` is refused with 400.** The decoder
  rejects unknown fields, and a worker that believes it chose the source must
  not be answered as if it had. The site worker and the endpoint therefore
  move together: an older worker cannot open a window on a newer endpoint.
- **A window opens with no source, and only its boot secret pins it.** The
  endpoint mints a boot secret at the open and returns it to the worker,
  which arms the BMC with the window's loader URL. A `GET` of that URL pins
  the window to the request's source address. No other request pins a
  window. [The boot secret](#the-boot-secret) has the rules.
- **A report never pins a window.** A report for a window that is not
  pinned, or from another source than its pin, is answered as an unknown
  path and is not counted.
- **Two live windows never share a MAC.** The open is refused with 409 if
  another live window holds any of the MACs, whichever site opened it, or
  the Device, when either window records no site or both record the same one.
  This replaces the one-window-per-source rule, and it is what makes a MAC
  name one window.
  Two servers behind one address may now install at once.
- **`WindowStatus` gains `source`,** the pinned address, empty until the pin.
  `VerifyReport` takes no source argument: it requires the window to be
  pinned and the report's `from` to equal the pin. The result evidence's
  `firstBoot.from` is unchanged, so it still records where the server
  booted from. `WindowStatus` is decoded strictly, so an older worker also
  cannot read a newer endpoint's status.
- **`configTaken` is answered only to a worker that asks.** A window read with
  the header `Fleet-Window-Fields: config-taken` gets `configTaken`, true once
  the endpoint began to hand the config out and false before. Without the
  header the status has no such field, so an older worker's strict decoding
  still accepts it. A newer worker that gets no field from an older endpoint
  treats it as unknown, and leaves the server's power and boot order alone.
  `false` is proof only in a status that is also `closed`: both are written to
  one object, and a closed window hands out nothing.
- **`bootEntries` is answered only to a worker that asks.** A read names each
  field on a `Fleet-Window-Fields` line of its own: `config-taken` first, then
  `boot-entries`. An endpoint from before the second field looks at the first
  line only, so it still answers `configTaken`. The answer to an open never
  carries `bootEntries`.
- **`unplannedDisk` is answered only to a worker that asks**, on a
  `Fleet-Window-Fields` line of `unplanned-disk`. An older worker sends no such
  line, so its strict decoding never sees the field.
- **The report outcome `rejected-source` is removed.** The endpoint no
  longer tells a caller that a window exists and they are the wrong source.
- **The endpoint's `-allow` and `-evidence-allow` flags are removed.** It
  refuses to start with either. The loader was always public. The evidence
  and window routes on the public port are admitted from any source and
  guarded by a bearer token alone, each site's own or one that sites share
  (see [evidence tokens](../operations/https-install.md#evidence-tokens)); a request without one gets 401 before
  its path, method or body is read, so it cannot tell an open window from an
  unknown one and cannot open, read or close one.
- **The enrollment's `httpsInstall` field and the per-Device opt-in are
  removed.** A site configured for HTTPS install installs any Device it
  enrolls once staff create the installation. An enrollment that still
  carries `httpsInstall` stops the site at start.

### The boot secret

A boot MAC is a string in a URL path. It is not a secret, so naming one
proves nothing about the caller. The window is bound instead to a secret
that only the worker, the BMC and the endpoint hold.

The open answers with the window's status and the secret:

```json
{
  "key": "<window key>",
  "operation": "<operation key>",
  "fence": 7,
  "source": "",
  "bootSecretSHA256": "<64 hex>",
  "bootSecret": "<26 base32>",
  "fetchOpen": true,
  "reportOpen": true
}
```

The worker arms the BMC's one-time HTTP boot with the window's loader URL.
Before, every server was armed with the same public URL:

```text
https://<boot address>/boot/v1/ipxe.efi
```

Now each window has its own:

```text
https://<boot address>/b/<boot secret>.efi
```

- **The secret is 128 bits from the system's random source, as 26 lowercase
  base32 characters.** The endpoint mints one per window. An identical repeat of the open
  answers with the same secret, so a worker that lost the answer can ask
  again. The window status, read with `GET`, carries only
  `bootSecretSHA256`.
- **The URL is short because some BMCs cannot hold a long one.** A BMC can
  accept a long `HttpBootUri` and then fail every read of the System until it
  restarts. The loader URL is at most 56 characters, since the host is always an
  IPv4 address. Before its first write to the server the worker refuses a
  URL over 64, `MaxWindowURLLength`. 128 bits are enough: the secret lives for
  one fetch window, and the first source to present it is the only one
  served. Unlike base64, base32 does not rely on firmware keeping case.
- **An older worker gets the older form.** A worker asks for the short secret
  with the header `Fleet-Boot-Secret: short` on the open. Without it the
  endpoint mints 256 bits as 64 lowercase hex and the URL is
  `/boot/v1/b/<boot secret>/ipxe.efi`. The endpoint serves both forms, so a
  window opened before an upgrade keeps working. An endpoint that ignores the
  header answers with the long form, which a newer worker refuses to arm.
- **`GET` of the window's loader URL is the only request that pins.** While
  the window is live and its fetch is open, the first such request pins the
  window to its source and is served the loader. The same source may fetch
  it again. The loader binary and its embedded script are unchanged: the
  loader still asks for `/boot/v1/next/<mac>`.
- **Every other case is answered exactly as an unknown path.** A wrong
  secret, a secret whose window is closed or past its fetch expiry, and the
  right secret from a source other than the pin all get the same 404 the
  endpoint gives any path it does not serve. `HEAD` of the URL, which
  firmware may send first, answers the loader's size under the same rules
  and pins nothing.
- **Two sources that present the secret at once: exactly one is pinned.**
  The lookup and the pin happen under one lock. The other is answered as an
  unknown path.
- **Nothing else pins.** `/boot/v1/next/<mac>`, the capability routes and
  the report route answer the pinned source only. From any other source,
  and from every source while the window is unpinned, they answer as an
  unknown path, whether or not the MAC, the capability or the window key is
  right.
- **The public loader stays.** `GET /boot/v1/ipxe.efi` serves the same
  bytes to anyone and says nothing about any window. A server booted from
  it finds no next script.
- **The secret ends with its window.** A close, or the end of the fetch
  window, retires it. The endpoint keeps windows in the cluster's API, so a
  restart retires nothing: the next process serves the same window under
  the same secret.
- **The secret is handled as the report token is.** It is never logged. The
  endpoint's events and delivery records name a route and a source, never a
  URL. The worker keeps it in the site store with the window record and
  deletes it when the window closes. The journaled arm step, the result
  evidence and the BMC audit record the URL with the secret replaced by
  `[redacted]`, plus `bootSecretSHA256`.
- **The worker proves the BMC's boot URI by that digest.** Before it
  restores boot settings it reads the URI the BMC stores and treats it as
  its own only if the path is a window loader URL on the configured boot
  address whose secret hashes to the digest it journaled. After a site
  restart that lost the store it reads the digest from the endpoint's
  window status instead. With neither, the URI is unproven and the usual
  rule applies: the worker changes nothing it cannot prove it set.
- **A site never arms a second secret for one operation.** If the stored
  secret does not hash to the digest the arm step journaled, the install
  ends with its outcome unknown and no second boot is armed.
- **Old and new do not mix, and fail before any BMC write.** `WindowStatus`
  always carries `bootSecretSHA256` and is decoded strictly, so an older
  worker cannot read a newer endpoint's answer to the open. A newer worker
  refuses an answer with no valid `bootSecret` that matches the digest, so
  it cannot open a window on an older endpoint. Either way the window step
  fails with "the install window was requested and its outcome is unknown",
  nothing has been sent to the BMC, and the undo closes the window.

### What a caller without the secret can do

Anyone can reach the public port. Without the boot secret, with or without
a boot MAC:

- They cannot pin a window, so they cannot get the next script, the
  capability, the installer files or the config with its report token.
- They cannot stop the real server from pinning its own window. Their
  requests change no window state.
- They cannot tell an open window from none: every install route answers
  them as an unknown path, and so does the report route.
- They cannot post a report a window counts. `rejected` and the
  `install-report` event are written only for the pinned source, and stop
  at 16 refusals per window.
- They can fetch the public loader, and they can send requests. Each one
  adds a delivery record to the last 512 the endpoint keeps, which the
  HTTPS boot diagnostic reads; installs do not depend on those records.

What the binding rests on:

- **The secret stays between worker, BMC and endpoint.** It crosses the
  site's Redfish session to the BMC and the server's own TLS request to the
  endpoint. Whoever can read the BMC's boot settings while the window is
  open can read it. That is BMC administrator access, which could already
  boot the server from anything.
- **The endpoint sees the server's real source address.** The pin is that
  address. If a load balancer or a NAT in front of the boot port rewrites
  it, every server behind it looks like one source: any of them, or
  anything else behind that address, is the pinned source once one server
  pins, and `firstBoot.from` names the translator. Put nothing in front of
  the boot port that rewrites the client address. Servers that share an
  address because they sit behind one site NAT are told apart by their
  secrets up to the pin, and not after it.
- **The pinned source can still do what it could.** After the pin the
  server at that address holds the capability and the report token. The
  installer still writes nothing unless DMI's system UUID is the admitted
  one, and the report must carry the admitted UUID, disk serial and image
  digest.

## Fields for cloud-init configuration

The [cloud-init design](../enhancements/install-cloud-init/README.md) adds
four optional fields. Every strict decoder accepts them: the boot endpoint,
the installer and the site worker.

What uses them so far:

- **`hostname`.** An installation for a customer's Machine records the
  Machine's name, and the worker sends that. For a staff installation that
  records no hostname, it sends the Device's name. It sends none when any
  dot-separated label of the name is not a valid hostname label, and never
  sends the Device's name for a customer's Machine. The installer writes it
  to the seed's `meta-data` as `local-hostname`, a quoted YAML string.
  Without it, `meta-data` holds `instance-id` only and the image's default
  hostname applies.
- **`report.expires`.** The installer copies it into
  `/etc/fleet/report.json` as `expires` when the config carries it. No
  worker sends it yet.
- **`bootstrap` and the status `bootstrap`.** The endpoint checks the
  digest at window open. The installer checks it again before the
  download, decodes the payload's `userData`, writes it as the seed's
  `user-data`, reads it back from a read-only mount, and posts the digest
  on `written`. The worker sends it for a staff installation that names a
  [bootstrap Secret](device-custody.md#naming-a-bootstrap-secret), and for a
  customer installation with [public user-data](#public-user-data).

Every installation's seed changed with `hostname`:

| File on the installed root | Mode | Content |
|---|---|---|
| `/var/lib/cloud/seed/nocloud/` | `0700` | The NoCloud seed directory |
| `/var/lib/cloud/seed/nocloud/meta-data` | `0644` | `instance-id: fleet-<window key>`, and `local-hostname` when the config names one |
| `/var/lib/cloud/seed/nocloud/user-data` | `0600` | `#cloud-config` with an empty map, or the bootstrap data's `userData` |
| `/var/lib/cloud/seed/nocloud/network-config` | `0644` | DHCP on the boot NIC, matched by MAC |
| `/etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg` | `0644` | `datasource_list` naming `NoCloud` only. It sorts after Debian's `90_dpkg.cfg`, so its list wins |

Two constraints bind the later steps:

- **Rollout order.** An older decoder refuses an unknown field. The
  endpoint and the installer must run this build before any worker sends a
  new config field. The site worker must run it before any installer posts
  a status carrying a bootstrap digest: an older worker's strict window
  status decoder would refuse that status in the middle of an install.
- **The site store must not hold the bytes.** The worker stores its window
  record, which holds the whole open request, as JSON in the site store.
  Redaction covers printing and logging, not that marshal. The step that
  attaches bootstrap data to the open request must keep the data and the
  salt out of the stored record, which holds the digest only.

```json
{
  "version": "fleet.datumapis.com/install-config/v1",
  "operation": "<window key>",
  "systemUUID": "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
  "hostname": "server-example",
  "targetDisk": {
    "serial": "S5XXNA0R123456",
    "minBytes": 8589934592,
    "overwriteMembersWithAbsentPartners": true
  },
  "image": {
    "url": "https://cloud.debian.org/images/cloud/bookworm/<build>/debian-12-generic-amd64-<build>.raw",
    "digest": "sha256:<hex>"
  },
  "report": {
    "url": "https://192.0.2.200/boot/v1/report/<window key>",
    "token": "<64 hex>",
    "expires": "2026-12-05T13:00:00Z"
  },
  "trustPEM": "<boot root>",
  "bootstrap": {
    "digest": "sha256:<hex>",
    "salt": "<32 bytes, base64>",
    "data": "<sealed payload encoding, base64>"
  }
}
```

### Public user-data

`spec.publicUserData` is cloud-init text, 1 to 8192 characters, that an
allocation's HTTPS install writes to the installed OS's seed.

- **What it accepts.** Any cloud-init user-data: a cloud-config with any key,
  `runcmd` included, or a script. cloud-init runs it as root on the installed
  OS. Fleet checks the length, and that the whole spec is at most 16 KiB as JSON.
  It neither parses the text nor warns about what is in it.
- **Who can read it.** Anyone who can read the installation. It is not sealed: it
  is plain text in the installation, in the site's assignment and in the site's
  handoff. **Put no secret in it**, such as a password, a token or a private key.
- **What sets it.** Only the manager, from an Installation's
  [SSH public keys](machine-images.md#ssh-public-keys). It writes a cloud-config
  with `ssh_authorized_keys` and nothing else. The cloud portal asks for
  keys when it installs.

The coordinator and the site each derive the same three values from the
admitted operation, with `sealed.PublicUserData`, so no Secret and no
`SealedPayload` is involved:

| Value | Derivation |
|---|---|
| `data` | `{"userData": <text>}` in the sealed store's encoding |
| `salt` | The 32 raw bytes of SHA-256 of `fleet-public-user-data/` followed by the operation's name |
| `digest` | `sha256:` and the hex of `sha256(salt \|\| data)`, as for every bootstrap payload |

Custody also records the digest in the admission snapshot, as
`bootstrapDigest`, with `bootstrapDigestKey` set to `00000000` because no key
made it. The site refuses the install with `BootstrapUnsupported`,
before it reads a BMC credential or touches the server, when:

- the text is set and the snapshot does not have exactly that record;
- the snapshot has a digest and the text is not set.

The second rule is older than the field. A site build that predates public
user-data does not see the text, but it sees the digest and refuses the job. So
it never erases the disk and installs without the data.

The worker sends the three values as the config's `bootstrap`. The endpoint and the
installer treat them as any other bootstrap data. The worker boots the disk
only when the installer's `written` status carries the digest; otherwise the
install fails `BootstrapUnverified`. A resumed worker derives the same values
again.

The site reports `publicUserData: true` only while its HTTPS install worker is
registered and its HTTPS boot settings let it run. The report does not look at
the installer the site expects, and does not need to:

- Every installer since the first one in this repository either writes
  `bootstrap`, reads it back from the disk and confirms its digest, or fails the
  install. It fails for an image that takes no cloud-init data, such as Talos.
- The installer refuses a config that has a field it does not know. So one that
  did not know `bootstrap` would stop before it touched a disk.

An installer must keep both. One that ignored the field would erase the disk
before the install failed `BootstrapUnverified`. Custody's checks are in
[device custody](device-custody.md#public-user-data).

A `failed` status for `target-disk-member`, `fs-uuid-collision` or
`part-uuid-collision` may name the device behind it. For a filesystem the
target shares with another device, `target` is the target's device and
`device` the other one:

```json
{
  "state": "failed",
  "code": "target-disk-member",
  "conflict": {
    "target": "nvme0n1p2",
    "device": "nvme1n1p2",
    "serial": "<serial>",
    "uuid": "<filesystem UUID>",
    "type": "btrfs"
  }
}
```

When the target itself carries a member signature, such as one half of
an old OS's md mirror, `target` and `device` are the same device, `serial`
is the target disk's, and `uuid` is the member's, when blkid reports one:

```json
{
  "state": "failed",
  "code": "target-disk-member",
  "conflict": {
    "target": "nvme0n1p1",
    "device": "nvme0n1p1",
    "serial": "<serial>",
    "uuid": "<array UUID>",
    "type": "linux_raid_member"
  }
}
```

For `fs-uuid-collision` and `part-uuid-collision`, `device` is the other
device that already carries one of the image's identifiers, and `uuid` is
that identifier. `disk-probe-failed` names the device that could not be read,
when one device was at fault; before the target is found, `target` and
`device` both name it. Every other refusal code posts no detail, and the full
error is only on the server's console. The site adds the target's serial to
the message of a `target-` code that carries none.

A `target-disk-member` refusal over an LVM or md member, and every
`disk-probe-failed` conflict, also carries a `reason`. With one, `uuid` is
optional, so a disk with no identifier is still named:

```json
{
  "state": "failed",
  "code": "target-disk-member",
  "conflict": {"target": "nvme0n1p3", "device": "vda", "reason": "no-capacity"}
}
```

| `reason` | `device` |
|---|---|
| `partner-on-disk` | Holds another member of the target's volume or array |
| `partner-absent` | The target's member, whose other members are on no visible disk |
| `not-newest-generation` | The target's md member with no active role in its array's newest generation |
| `may-hide-partner` | Holds a signature the installer cannot trace through |
| `no-capacity` | Reports no capacity |
| `partitions-not-shown` | Has a partition table and no partition the kernel shows |
| `unreadable` | Could not be read |
| `untraceable` | The target's member whose metadata does not prove where its volume is |
| `too-many-members` | One of more stale members than a status can list |

A site that does not know a reason names the device and prints the reason.

The window keeps the conflict, and the site names it in the `Failed`
message, for example `the installer failed before writing the disk:
target-disk-member; the target's nvme0n1p1, on the disk with serial
"<serial>", is a linux_raid_member with UUID <uuid>, so erasing the target
would damage the volume, array or pool it belongs to`.

An installer that cannot fit a value into the bounds below drops the type,
then the serial, then the UUID where it is optional, and sends no conflict when even the
device names do not fit.

#### Rolling out refusal detail

The widened `uuid` and `type` and the member and collision conflicts are new
values in a strict contract. An earlier site's window status decoder, an
earlier endpoint and an earlier `BootWindow` CRD refuse them. Roll the CRDs
first; the coordinator is unaffected.

A new endpoint before the sites is safe for a published site image. Such a
site names the installer its own build carries: a digest setting that
disagrees with the build keeps the build's digest and refuses every install
(`expectedDigest` in `cmd/fleet-multiplane/httpsinstall.go`). The endpoint
serves only the installer a window names, refusing an open whose installer
it does not hold with `RefusalOtherInstaller`. So an earlier site's window
runs the earlier installer, which posts only the values that site reads; a
release's boot image carries the two releases before it. Only an
unpublished site image whose digest setting names a newer installer can
read a status it cannot decode. A site from this change on fails such an
install at once, with a message that names the build skew, and clears its
boot override, instead of retrying it as an unreachable endpoint. An
earlier installer's body is unchanged, and the endpoint keeps accepting it.

Rolling the endpoint back past this change is not safe while a window holds
a member conflict with no UUID: an earlier endpoint writes the stored
conflict back with an empty `uuid`, which the CRD refuses, so that window
can no longer be updated. Let such windows close before rolling back.

`reason` and an overwritten member's `partnerAbsent` roll out the same way:
the CRD, then the endpoint, then the sites. Out of that order, they fail safe:

- **Earlier endpoint.** It answers 400 to a field it does not know. The
  installer then posts the same outcome again without `reason`, and then
  without `conflict`; a written status drops `partnerAbsent`, and then
  `overwritten`. Only an endpoint that refuses the bare outcome too makes the
  installer disarm the disk. A 409 is never posted again.
- **Earlier CRD.** The API server drops both fields. A conflict left with no
  `uuid` and no `reason` is not shown, and the code stands.
- **Earlier coordinator.** The site sends `partnerAbsent` only when the
  snapshot sets `installEvidencePartnerAbsent` to `accepted`, and otherwise
  sends the list without it. `reason` reaches the coordinator only as text in
  the `Failed` message.
- **Earlier site.** Its window names its own build's installer, which posts
  neither field.

A `written` status lists the stale LVM physical volumes and md RAID members
the installer erased on the target
([installer step 7](../../hack/installer/README.md#what-the-installer-does)).
Each is from a volume group or array with every member on the target, unless
`partnerAbsent` marks it: then other members were on no disk the installer
could see, and the installation had opted in:

```json
{
  "state": "written",
  "overwritten": [
    {"device": "nvme0n1p3", "type": "LVM2_member", "uuid": "<PV UUID>", "volume": "<VG name>"},
    {"device": "nvme0n1p4", "type": "linux_raid_member", "uuid": "<array UUID>", "partnerAbsent": true}
  ]
}
```

It is new in the request body under the same rule. The `BootWindow` keeps
it in `status.installer.overwritten`, and the installation's evidence keeps
it as `overwrittenMembers` (see the evidence bounds above). Only this
build's installer posts it, and a published site names its own build's
installer digest, which the endpoint serves alone. So an endpoint that
moves before a site serves that site's windows the earlier installer, which
refuses the stale member as before, and an earlier site never reads a
window that carries `overwritten`. The `BootWindow` CRD ships with the
endpoint; the coordinator must accept `overwrittenMembers` before a site
of this build sends it, which the snapshot gate below ensures.

### Wipe windows

A [disk wipe](device-custody.md#device-disk-wipes) boots the same installer
in a window of kind `wipe`. The open names the installer digest and a wipe
config, and no install config, burn-in config or image digest. The endpoint
adds the status URL and serves it as `config.json`:

```json
{
  "version": "fleet.datumapis.com/wipe-config/v1",
  "operation": "<window key>",
  "systemUUID": "<lowercase UUID>",
  "installTarget": "<serial>",
  "disks": ["<serial>"],
  "status": {"url": "https://<endpoint>/boot/v1/w/<capability>/status"},
  "trustPEM": "<boot root>"
}
```

The installer reads the version first and runs the wipe for this version
only, so an install config is never read as a wipe. Its `written` status
lists each disk it wiped:

```json
{
  "state": "written",
  "wiped": [{"serial": "<serial>", "sizeBytes": 1099511627776, "device": "259:4",
             "found": ["gpt", "PMBR", "btrfs"], "removed": ["btrfs", "gpt", "PMBR"],
             "foundDropped": 0, "removedDropped": 0}]
}
```

| Field | Rule | Refused with |
|---|---|---|
| `disks` | 1 to 8 distinct serials of `[A-Za-z0-9][A-Za-z0-9._-]{0,55}`, so never a kernel path, and never `installTarget` | `a wiped disk serial is not [A-Za-z0-9._-]{1,56}`; `a wipe never names the install target`; `a wipe names each disk once`; `a wipe names 1 to 8 disks` |
| Installer status `wiped` | In a wipe window only. Required on `written`, and allowed on `failed` with `wipe-refused-after-wipe`, `wipe-failed` or `wipe-signatures-remain`, where it lists the disks wiped before the wipe stopped. `device` is `major:minor`, `sizeBytes` is positive, and `found` and `removed` each hold at most 32 signature kinds of `[A-Za-z0-9_.-]{1,32}`. `bootEntry`, on at most one disk, is four uppercase hex digits: the number of the first active disk entry in the UEFI boot order, when it starts from that disk. The installer keeps each list to `min(32, 128 / (2 × disks))`, so a status of 8 disks at the longest serial, device number, code and signatures still fits the 8 KiB limit. `foundDropped` and `removedDropped` count the kinds each list left out: 0 is a full list, and an absent count is unknown | `only a written status, or a failed wipe that may have changed a disk, lists wiped disks`; `only a wipe window's status lists wiped disks`; `a wiped disk's device number is not major:minor`; `a wiped disk's count of dropped signatures is negative`; at the endpoint, 400 `a wipe's written status lists the disks it wiped` |

A wipe window takes no first-boot report. Its status body is limited to
8 KiB, and an install or burn-in status that lists wiped disks is refused.

### Erase windows

A [release wipe](device-custody.md#the-release-wipe-worker) boots the same
installer in a window of kind `erase`. The open names the installer digest,
exactly one MAC and an erase config. The endpoint adds the status URL and serves
it as `config.json`:

```json
{
  "version": "fleet.datumapis.com/erase-config/v1",
  "operation": "<window key>",
  "systemUUID": "<lowercase UUID>",
  "disks": [{"serial": "<serial>", "sizeBytes": 3840755982336}],
  "limitSeconds": 347400,
  "status": {"url": "https://<endpoint>/boot/v1/w/<capability>/status"},
  "trustPEM": "<boot root>"
}
```

A disk may also name `"method": "BlockErase"`. Without it the installer
overwrites the disk. With it the drive erases itself with an NVMe Sanitize
block erase, which also reaches flash the host cannot address, and the
installer reads every byte back as the value the namespace says an erased
block holds. `writtenBytes` then counts how much of the disk the sanitize
covered. An endpoint or installer from before the method refuses the config.

A block erased disk may also name `"verify": "Canary"` and `"samples"`, 16
to 1024, in place of a check of every byte:

```json
{"serial": "<serial>", "sizeBytes": 3840755982336, "method": "BlockErase", "verify": "Canary", "samples": 64}
```

Before the sanitize the installer writes a random marker to `samples` ranges
of 1 MiB, cut from the disk's first byte, the last one shorter when the size
is not a multiple of 1 MiB, always among them the first and the last range.
After the sanitize it reads back exactly those ranges and requires every byte
to be the erased value. A disk with fewer ranges than `samples` is refused,
and so are `verify` on an overwrite, `samples` without `verify`, and any other
value of `verify`. Without `verify` the check reads every byte, as before;
the field is left out rather than named `Full`, so a config of full checks is
the same bytes an earlier installer took. An endpoint or installer from before
`verify` decodes strictly, so it refuses a Canary config, and the erase fails
with no disk written rather than run another check.

Each disk the installer posts names the method, `verify` and `samples` its
config gave it, and leaves `method` out for an overwrite and `verify` and
`samples` out for a check of every byte. The first post fixes them, as it
fixes the serial number and size. `verifiedBytes` counts what the check read
back: every byte for a full check, and the sampled ranges for a Canary one,
whose most is `(samples - 1) × 1 MiB` plus the last range. The site also
requires each disk's `verify` and `samples` to be exactly the ones it planned. Before it authorizes the erase, and on each read after, the
site requires each disk's method to be one the drive's plan lists and the
wipe's admission accepts. A site process that opened the window also requires
the method it asked for. One that took the erase over cannot know which an
earlier process asked for, so it records the method the post names.

`limitSeconds` is how long the installer may work, counted from when it asked
for the config. The site sends the time from the open until 10 minutes before
the window ends. Each time the endpoint serves the config, it lowers that to
the time left by its own clock, so a server that boots slowly stops at the same
moment as a fast one. The server's clock is used only to measure elapsed time.
With no time left the endpoint answers 404, and nothing is erased.

The installer posts its state to the status URL. `run` is random for each start
of the installer, and the first post fixes it for the window:

```json
{
  "run": "<16 lowercase hex>",
  "state": "erasing",
  "disks": [{"serial": "<serial>", "sizeBytes": 3840755982336, "writtenBytes": 3840755982336, "verifiedBytes": 1099511627776}]
}
```

| State | Meaning | The endpoint answers |
|---|---|---|
| `ready` | Every planned disk was found and no other, and nothing was written | 202 until the site authorizes the erase, then 204 |
| `erasing` | Posted every minute while the disks are erased, all at once | 204 only when authorized |
| `erased` | Every byte of every disk was erased, and each disk's check read back all it reads. Final | 204 only when authorized |
| `failed` | With a `code` of `[a-z-]{1,32}`. Final | 204 |

An `erased` post also says what the installer did with the
[boot entries Fleet's installs left](../operations/https-install.md#the-boot-entries-a-release-wipe-deletes):

```json
"bootEntries": {
  "outcome": "Clean",
  "deleted": [{"number": "0004", "label": "Fleet Debian 12"}],
  "bootNext": "Cleared"
}
```

| Field | Rule |
|---|---|
| `outcome` | `Clean`, `Incomplete` or `Unknown`. `Clean` leaves nothing, `Incomplete` names what is left, and `Unknown` names no entry |
| `deleted`, `left` | At most 16 entries each, no number twice. `number` is four uppercase hex digits, and `label` is `[A-Za-z0-9 ._-]{1,64}` |
| `deletedMore`, `leftMore` | How many entries a full list leaves out |
| `bootNext` | `Cleared` or `Left`, only when a one-time boot setting named a deleted entry |

The installer deletes the entries after it checked the planned disks a last
time and the endpoint accepted one more `erasing` post. It works on them for at
most a minute and then posts `erased`, whatever became of them. An endpoint
from before the field answers the post with 400 and records nothing, so the
installer posts the same erase again without it. A repeated `erased` post is
answered 204 with or without `bootEntries`, and 409 only when both posts carry
them and they differ. The first post's are kept.

A `failed` post with the code `erase-disk-unplanned` also names the device that
stopped the erase, as far as the kernel shows it:

```json
"unplannedDisk": {
  "device": "sda",
  "sizeBytes": 240057409536,
  "serial": "SYNTH0001",
  "model": "Example SSD",
  "vendor": "ATA",
  "transport": "sata"
}
```

| Field | Rule |
|---|---|
| `device` | Required. The kernel name, `[A-Za-z0-9][A-Za-z0-9_.:-]{0,31}`: a block device such as `sda` or `nvme2n1`, or an NVMe controller such as `nvme3` that shows no namespace |
| `sizeBytes` | The block device's size. Left out for a controller |
| `serial`, `model`, `vendor` | What sysfs shows, white space folded, at most 64 of `[A-Za-z0-9._:+/()# -]`. A value with any other character is left out |
| `transport` | `nvme`, `sata` or `usb`, when the installer can tell. Left out otherwise |

No other post carries it. An endpoint from before the field answers the post
with 400 and records nothing, so the installer posts the same failure again
without it, as it does for `bootEntries`. A repeated `failed` post is answered
204 with or without it, and 409 only when both posts carry it and they differ.

Anything else changes nothing and is answered 409: a post from another run,
other disks, sizes, methods, checks or samples than before, less progress than before, and a
post after a final one. Once the window closed, every post is answered 404. The installer
stops at either.

The site lets the installer write with
`POST /evidence/v1/windows/<key>/authorize-erase` on the evidence port. The body
names the operation, the fence, the SHA-256 of the window's boot secret and the
run. The endpoint takes it only when all four match an open window whose
installer is `ready`.

| Limit | Value |
|---|---|
| Disks in one erase | 1 to 16, each serial once, each with a size, all erased at once |
| Canary samples of one disk | 16 to 1024 ranges of 1 MiB |
| Config and status body | 8 KiB |
| Longest erase window | 8 days |
| Time between the installer's limit and the window's end | 10 minutes |
| Time the installer may start a write after its last accepted post | 5 minutes, then it pauses |
| Time without an accepted post before it gives up | 30 minutes |

An erase window holds its Device and its MAC for as long as it is open. Once
its installer has posted it no longer counts toward the endpoint's limit of open windows,
so wipes that take days do not keep other servers from installing.

The `BootWindow` CRD keeps the boot entries in `status.bootEntries`, beside
the erase and not in it. A final `status.erase` never changes, and an endpoint
replica from before the field drops it when it writes the window. Inside
`status.erase`, that would keep the replica from closing the window. A write may
drop the field and may not change it. A CRD from before the field drops it, and
the erase is stored without it.

The CRD keeps the unplanned disk in `status.unplannedDisk` for the same reason,
with `transport` as `NVMe`, `SATA` or `USB`. Only a window whose erase failed
with `erase-disk-unplanned` holds it. A write may drop it and may not change
it, and a CRD from before the field drops it.

The `BootWindow` CRD keeps the erase in `status.erase`, and `spec.purpose` is
`Erase`. Roll the CRD out before the endpoint, and the endpoint before the
site. A CRD from before a disk's `method` drops it. The site then refuses an
erase whose ready post lacks the method it asked for, before any disk is
written. If it read the method before the API server dropped it, the
installer's next post for that disk is answered 409, which ends the erase
after that disk was erased. An endpoint from before the method answers the
installer's first post with 400, before any disk is written. A CRD from before
`verify` drops a disk's `verify` and `samples` in the same way; the site then
refuses the erase's ready post for the check it lacks, and a finished Canary
erase fails the CRD's rule that a finished erase read every byte back, so the
status is not stored and the erase does not end `erased`. The CRD rejects a
Canary check of anything but a block erase, `samples` without `verify`, and an
`erased` status whose Canary disk did not read back exactly its samples. An
endpoint from before `verify` refuses the site's open of a window with a
Canary disk, so nothing is sent to the server. An earlier
endpoint cannot read a window of this kind, so do not roll it back while one
is open.

### Installer bootstrap status

The installer's `written` status may carry the digest it verified on disk:

```json
{
  "state": "written",
  "bootstrap": "sha256:<hex>"
}
```

| Field | Rule | Refused with |
|---|---|---|
| `hostname` | Optional. Lowercase labels of `a-z`, `0-9` and `-`, each 1 to 63 characters that start and end with a letter or digit, joined by dots, at most 253 in all | `the install config hostname is not lowercase dot-separated labels of letters, digits and hyphens, at most 63 characters each and 253 in all` |
| `report.expires` | Optional. An RFC 3339 time, the report window's end. A burn-in config carries none | `the install config report expiry is not an RFC 3339 time`; `the burn-in config report carries no expiry` |
| `bootstrap.digest` | `sha256:<64 lowercase hex>`. The endpoint recomputes it at window open as `sha256(salt || data)`, the sealed store's digest, with `BootstrapConfig.Matches`, and refuses the open with 400 on a mismatch | `the install config bootstrap digest is not sha256:<hex>`; at window open, `the window config's bootstrap data does not match its digest` |
| `bootstrap.salt` | Exactly 32 bytes | `the install config bootstrap salt is not 32 bytes` |
| `bootstrap.data` | 1 to 98304 bytes (96 KiB), the sealed store's encoded bound | `the install config bootstrap data is empty`; `the install config bootstrap data is over 98304 bytes` |
| Installer status `bootstrap` | `sha256:<64 lowercase hex>`, on `written` only. A burn-in status carries none | `only a written installer status names a bootstrap digest`; `an installer status bootstrap digest is sha256:<hex>`; `a burn-in status names no bootstrap digest` |
| Installer status `overwritten` | Optional, on `written` only, in an install window. 1 to 8 entries, each device once. `device` is a kernel name as in `conflict`, `type` is `[A-Za-z0-9_]{1,32}`, `uuid` is `[0-9A-Za-z:-]{1,64}`, `volume` is optional, `[A-Za-z0-9+_.:-]{1,128}`, and `partnerAbsent` is an optional boolean. A wipe or burn-in status carries none | `only a written installer status lists overwritten members`; `a status lists at most 8 overwritten members`; `a status lists each overwritten device once`; `an overwritten member names its device by kernel name`; `a wipe window's status lists no overwritten members`; `a burn-in status lists no overwritten members` |
| Installer status `conflict` | Optional, on `failed` with code `target-disk-member`, `disk-probe-failed`, `fs-uuid-collision` or `part-uuid-collision` only, the device behind it. `target` and `device` are kernel names of 1 to 63 characters, `A-Z`, `a-z`, `0-9` and `/_.:-`, starting with a letter or digit. `serial` is optional, 1 to 64 of `A-Z`, `a-z`, `0-9`, space and `._:+/-`. `uuid` is `[0-9A-Za-z:-]{1,64}`, required on a collision, and when `device` is not `target` and no `reason` is given; `device` equals `target` only on `target-disk-member` and `disk-probe-failed`. `type` is optional, `[A-Za-z0-9_]{1,32}`. `reason` is `[a-z-]{1,32}`, required on `disk-probe-failed`. A burn-in status carries none | `only a failed installer status with code target-disk-member, disk-probe-failed, fs-uuid-collision or part-uuid-collision names a disk conflict`; `a disk conflict names its devices by kernel name`; `a disk conflict's serial is 1 to 64 plain characters`; `a disk conflict with another device names the identifier they share`; `a disk conflict with another device names the identifier they share or a reason`; `only target-disk-member and disk-probe-failed name a conflict on the target itself`; `a disk conflict of disk-probe-failed names its reason`; `a disk conflict's reason is [a-z-]{1,32}`; `a disk conflict's UUID is [0-9A-Za-z:-]{1,64}`; `a disk conflict's type is [A-Za-z0-9_]{1,32}`; `a burn-in status names no disk conflict` |

Limits. A body is refused over its limit, never truncated, with `the body is
over <limit> bytes`:

| Body | Without `bootstrap` | With `bootstrap` |
|---|---|---|
| `config.json`, as the installer decodes it and as the contract validates it | 8 KiB (8192) | 192 KiB (196608) |
| Window open request, as the endpoint reads and decodes it | 16 KiB (16384) | 208 KiB (212992) |
| Installer status | 4 KiB (4096); a burn-in status 512 bytes | 4 KiB (4096) |

The endpoint reads an open request up to 208 KiB, then refuses one with no
`bootstrap` that is over 16 KiB, so a request without bootstrap data keeps
its old limit. The largest valid bootstrap data, 96 KiB, is 128 KiB in
base64, which leaves the rest of the config its 8 KiB inside 192 KiB.

Redaction. `BootstrapConfig` prints and logs as `[redacted]` under every
`fmt` verb and through `slog`, on its own, as a pointer, and inside
`InstallConfig` and `OpenRequest`. A redacted config marshals the field as
`"bootstrap":"[redacted]"`, so `slog`'s JSON handler does not carry the
bytes either. JSON marshaling of the value itself carries the bytes, as the
wire needs. The JSON-handler caveat below applies to wrappers.

## Private OS images

A Talos image carries Omni's join token, so anyone who can download it can
join a machine to Omni. Such an image must not sit at a URL anyone can
fetch. An installation may now name an image in a private Cloud Storage
bucket, and the boot endpoint serves it to the server holding the install
window, and to nothing else.

```yaml
downloads:
  - name: os
    reference: gs://<bucket>/<object>@sha256:<hex>
```

- **The reference.** `gs://<bucket>/<object>`: a bucket of 3 to 63
  characters of `[a-z0-9._-]` that start and end with a letter or digit,
  and an object of at most 1024 bytes of slash-separated `[A-Za-z0-9._-]`
  segments, none of them `.` or `..`. Custody, the provider image's
  `osReference` and the worker accept it beside `https://`.
- **The worker's config names the location.** The worker puts
  `gs://<bucket>/<object>` in the config's `image.url`. `ValidateRendered`
  accepts it; `Validate`, which checks the config the installer is
  served, does not.
- **The endpoint serves it under the window's capability.** At the open,
  the endpoint refuses with 400 a location in a bucket it was not
  configured to read, and records the location in the window's
  `spec.osImage`. `WithStatus` replaces the location with the window's
  image URL, `https://<boot address>/boot/v1/w/<capability>/os.raw`. The
  installer never learns the bucket.
- **Only the window's server, and only while it installs.** The image
  route answers only a `GET` that presents the window's capability from
  the source the window is pinned to, after the config was taken, while
  the report window is open and until the installer posts `written` or
  `failed`. A window that is closed, ended, or finished answers 404, and so
  does any other source or capability. The store is read only after
  those checks pass. It stays open past the fetch window, because the
  download may run for 30 minutes after it starts.
- **The digest is still the installer's check.** The endpoint does not
  check the image's bytes. It passes `Range` and `If-Range` through to the
  store and passes back `Content-Length`, `Content-Range`, `ETag`,
  `Last-Modified` and `Accept-Ranges`, so the installer resumes a cut
  download as it does from a mirror. The installer stages the whole image
  in RAM, compares its SHA-256 with the pinned digest, and refuses with
  `image-digest-mismatch` before it writes any disk.
- **The installer trusts the boot root for it.** An image URL that is a
  window image path must be on the config's endpoint and capability, or
  the config is refused before any status is posted. The installer
  fetches it with a client that trusts only the boot root, not the system
  CA bundle.
- **One stream at a time.** An endpoint process streams a window's image
  to one request at a time. A second request while the first runs is
  answered 503 on a closed connection, which the installer retries. A
  capability that leaked from the pinned source cannot start parallel
  pulls through one process. Each replica keeps its own count, so the
  bound is one stream per replica.
- **A store failure is transient.** A store that does not answer, or
  answers other than 200, 206 or 416, is answered 502 on a closed
  connection, which the installer retries within its attempts.

### Why the endpoint serves the image

Two designs were weighed:

| | The endpoint serves the image (chosen) | The worker mints a signed URL |
|---|---|---|
| Who can fetch | The window's pinned source, with its capability, while the install runs | Anyone holding the URL, from anywhere, until it expires |
| What a leak costs | Nothing outside the window: the capability works only from the pinned source | The image, and so the join token, for the URL's lifetime |
| Contract change | None to the config's shape: `image.url` is an https URL on the endpoint, a new file under the window's route | A query string in `image.url`, which every validator refuses (decision 16), and signing credentials at every site |
| Ends with | The window: close, report expiry, `written` or `failed` | The URL's expiry only |
| Cost | Endpoint bandwidth: each image passes through the endpoint once per install, plus resumes | None at the endpoint |

The endpoint already decides who may fetch a window's files: the boot
secret pins the window to one source, the capability names it, the
config goes to one holder, and every file ends with the window. Serving
the image the same way puts it behind those rules instead of beside them.
A signed URL is a bearer secret: it would sit in the config, readable by
anyone who reads the config, fetchable from any address, and it would
outlive a window closed early. The bandwidth is bounded by the window
limit, 4 installs at once by default.

### Rollout

- **Endpoint and CRD before worker.** An endpoint from before this change
  refuses a `gs://` config with 400. A `BootWindow` CRD from before it
  prunes `spec.osImage` without an error, so the endpoint compares the
  window the store answered with the one it opened. When the location is
  missing it deletes the window and answers 500 with
  `OSImageDroppedMessage`, which names the CRD to apply. The open leaves
  nothing behind, and a public image still opens.
- **No earlier installer is served a private image.** The worker names
  its own build's installer, and only a worker of this build or later
  sends `gs://`, so the installer the window boots trusts the boot root
  for the image.
- **Public images are unchanged.** An `https://` image is served to the
  installer as before, from its own host, and the endpoint serves no
  `os.raw` for its window.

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
| `config.json` | worker → endpoint → installer | `InstallConfig`, `BootstrapConfig`, `BootstrapConfig.Matches`, `InstallConfigVersion`, `ValidateRendered`, `WithStatus`, `Validate`, `DecodeInstallConfig`, `ValidHostname`, `MaxBootstrapInstallConfigBytes`, `MaxBootstrapOpenRequestBytes`, `MaxBootstrapDataBytes`, `BootstrapSaltBytes` |
| Installer status | installer → endpoint | `InstallerStatus`, `InstallerStarted`, `InstallerWritten`, `InstallerFailed`, `DecodeInstallerStatus` |
| First-boot report | installed OS → endpoint → worker | `InstallReport`, `ReceivedReport`, `ReportPrefix`, `ReportURL`, `DecodeInstallReport`, `Received`, `Repeats`, `Report*` outcomes |
| Worker's check | worker | `ReportExpectation`, `WindowStatus.VerifyReport` |
| Spec fields | staff → custody, worker | `ParseTargetDisk`, `TargetDisk`, `ParseOSImage`, `ParseStoreImage`, `ImageStoreScheme`, `OSDownloadName` |
| Private OS image | endpoint → installer | `WindowOSImage`, `WindowImageURL`, `InstallConfig.WithStatus` |
| Keys and secrets | all | `WindowKey`, `ValidWindowKey`, `NewSecret`, `ValidSecret`, `SecretSHA256`, `SecretMatches`, `CanonicalMAC`, `HexHypMAC` |

`ReportConfig`, `InstallConfig`, `OpenRequest` and `InstallReport` print
and log the report token as `[redacted]` under every `fmt` verb and through
`slog`, as values or pointers; JSON still carries it. `InstallConfig` and
`OpenRequest` print and log their bootstrap data as `[redacted]` the same
way. The redaction covers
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
   (another window for the key, the Device or one of the MACs; no room),
   401 and 403 are `ErrWindowDenied`, and 400 is `ErrWindowInvalid`. Each
   means no window state changed. An open that names a loader or an
   installer the answering process does not hold is not one of them: it is
   answered 503 with the header `Fleet-Refusal: other-loader` or
   `other-installer` on a connection the endpoint closes, which the client
   maps to `ErrEndpointUnavailable` and to `ErrLoaderImage` or
   `ErrInstallerImage`. Another process may hold the file, so the worker
   sends the open again, and reads the refusal as final only when every
   answer for 45 seconds names it. The repeat of an open is looked up
   before the files are checked, and any process answers it.
   `GET /evidence/v1/loaders/sha256:<hex>` answers the same question
   before an open: 200 with the loader when the process holds it, and the
   `other-loader` 503 when it does not. `HoldsLoader` checks the bytes it
   gets against the digest. An endpoint from before this route answers
   404, which the client maps to `ErrEndpointUnavailable` and
   `ErrOlderEndpoint`: the worker asks again for its 45 seconds and then
   refuses the operation before any effect, saying the endpoint runs an
   older build.
   **The loader URL of a window always answers with a loader of the
   window's scope.** Firmware asks once, so a 503 there fails the boot.
   The open records the boot root, as the SHA-256 of its PEM, and the
   boot address the opening process was built for. A process built for
   both serves the loader the window names when it holds it and its own
   loader when it does not, and records the digest of the loader it sent
   in full as `served.loaderDigest`. A process built for another root or
   address answers 503. `WindowStatus` carries `loaderDigest`,
   `bootRootSHA256` and `bootAddress` beside `served`, and the worker
   accepts a served loader other than the one it named only when the
   root and the address are its own. The endpoint's word is the
   attestation: it is the party that read the loader from its image and
   checked it against the image's index, and the worker already trusts
   it for every other fact of the window. The worker puts the served
   digest in the operation's message.
6. **`WindowStatus` also names its `operation` and `fence`,** so a worker that
   finds a window can tell whether it is its own, the `source` the window
   is pinned to, and `bootSecretSHA256`, the digest of the window's boot
   secret. The secret itself is in the answer to the open only.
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
    fragment,** or, in the worker's config only, a private store location
    (see [Private OS images](#private-os-images)). A mirror for the
    simulated mode is a different URL with the same digest and needs its
    own installation.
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
20. **The worker prepares the firmware before the window, within the same
    deadline.** When the firmware lists no UEFI HTTP boot option for the boot
    NIC, the worker turns on the one BIOS setting the attribute registry
    describes as IPv4 HTTP boot support, powers the server on once with no
    boot override for firmware to apply it, forces it off once the setting
    and the HTTP boot option read back, and leaves the setting on. A boot
    into firmware setup applied nothing on the one CX171-S4056 it ran on,
    so the OS on the disk may begin to boot before the power off. It needs
    no API change: the `Succeeded` or `Failed` message names the setting and
    its old and new value, and the evidence's step list is unchanged. That
    takes up to 26 minutes at its bound, and the worker refuses
    an install whose deadline does not leave it plus the 10-minute fetch
    minimum, so the 60-minute deadline stays.
21. **Each image download failure has its own code.** The installer posts
    `image-dns-no-resolver`, `image-dns-failed`, `image-connect-failed`,
    `image-tls-failed`, `image-redirect-refused`, `image-request-failed`,
    `image-http-status`, `image-source-changed`, `image-stage-failed`, a
    quarter-bucketed `image-body-cut-*-quarter`, or `dhcp-lease-lost` in
    place of the single `image-download-failed`, chosen by error type and
    never from error text. The codes fit `InstallerStatus`'s
    `[a-z-]{1,32}`, so the status contract and the endpoint are unchanged;
    the progress bucket is in the code because the status carries nothing
    else. At its bound the download ends 30 minutes after it starts, which
    leaves about 20 minutes of the 60-minute deadline for the write and
    the first boot. The table is in
    [installer failure codes](../operations/https-install.md#installer-failure-codes).
22. **Fleet's boot root leaves the firmware with the install.** Once the
    restore shows the boot override and URI cleared, and a read of power
    shows the server off, the worker deletes every `Boot.Certificates` member
    that is the boot root, by its body or by the fingerprint the BMC gives,
    and reads the collection until it lists neither the root nor a member it
    cannot identify, before the disk power on. A server that does not
    read off is sent no DELETE. A successful install removes the root
    whoever enrolled it, a person included: the firmware needs it only for
    the HTTPS boot the restore just ended, and the next install or burn-in
    enrolls it again. A failed install and a burn-in remove nothing and leave
    the root for the next install: some BMCs apply a removal only at the
    next boot, which would take the root away from that install. So the root
    stays on a server that is never installed again, or that is next installed
    by a build with another root. A removal the BMC
    refuses or that never reads back does not fail a verified install: the
    `Succeeded` message says the root could not be shown removed, and the
    evidence names the restore step `install-restore boot-root-kept`. A
    removal read back gone names it `install-restore boot-root-removed`, and
    a list with no root to remove `install-restore boot-root-absent`. A
    journal the worker cannot read counts as kept. That keeps the evidence
    within custody's 10 steps, which an install that prepared the server
    already fills. Custody checks only that a step name has 1 to 63
    characters, so this needs no API change. The journal keeps the removal as
    `install-remove-root`.

## Compatibility between generations

An endpoint image carries the loaders, installers and burn-in images of
earlier builds, and serves a window the ones it names. So a loader, an
installer, the first-boot report an installer leaves on the disk and a
burn-in image all talk to endpoints built after them. What they send and
what they are answered is a contract between published generations, for as
many generations as an image carries: three with the packaged setting.
A build carries a generation only from an image whose build record it
verified, so the carried set can be shorter than that after a new
generation history starts; see
[the build record of a previous image](../operations/https-boot-diagnostic.md#the-build-record-of-a-previous-image).

The rule, for every route under `/boot/v1`:

- **A route keeps its path, its method and its meaning.** A new exchange
  gets a new route.
- **The endpoint keeps accepting every request body an earlier image
  sends.** It decodes strictly, so a field an earlier image sends cannot
  be removed, renamed or retyped, and a value it sends cannot become
  invalid.
- **An answer keeps its status code where an image acts on it.** `200`
  and `204` end a retry. `503`, with the connection closed, is asked
  again. `404`, `409` and `410` are final. A request sent again gets the
  answer the first one got.
- **An answer body gains no field.** The installer and the burn-in image
  decode their config strictly and refuse a field they do not know. A
  field can be added only with a new config version, served only to a
  window whose image knows it.
- **The next script keeps to what an earlier loader runs.** The commands,
  the form of each line, the kernel arguments `initrd=`, `fleet.config=`
  and `fleet.mac=`, and the file names are fixed. The loader has no
  loops, so the script stays a run of lines it can execute top to bottom.
- **The loader's own request keeps its route.** A loader asks for
  `/boot/v1/next/<mac>` and nothing else.

Something that must break the rule waits until no image carries a
generation that depends on it: publish the change in the images first,
let the earlier generations age out of the carried set, and only then
change the endpoint. Raising `BOOT_GENERATIONS` lengthens that wait.

This is not migration code. Nothing translates between versions: the
endpoint has one behaviour, and the rule limits how it may change.

Three tests pin the contract and fail with a pointer to this section:

- the installer's test records every request an install that succeeds,
  an install that fails and the first-boot report send;
- the burn-in image's test records the same for a run that passes, a run
  that finds a fault and a run that refuses;
- the endpoint's test sends exactly those requests to a real endpoint,
  each twice, and records the status code and the shape of each answer,
  the script for an install and a burn-in window, and the 503 of a
  process that does not hold a window's image.

Each compares what it recorded with a file in the repository. A change to
either side changes a file, and the reviewer reads the change against the
rule.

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
go test ./internal/httpsboot/ ./internal/osinstall/ ./internal/burnin/ -run 'EarlierGenerations'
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
