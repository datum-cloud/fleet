# Network-booted burn-in: contract

Commissioning burns a server in by booting it, over the same HTTPS boot path
the [staff OS install](https-install-contract.md) uses, into an image that
loads every CPU, writes and verifies memory, reports one verdict and powers
the server off. Nothing is stored on the Device and nothing is configured per
device or per site: the site worker generates everything a run needs when it
opens the run's window.

This page is the contract between the boot endpoint, the site worker and the
burn-in image. The endpoint, the image, the worker's client and the site
worker are implemented and tested;
[HTTPS burn-in commissioning](../operations/https-burnin.md) covers the
worker and what staff see. `internal/httpsboot/burnin_contract.go` holds the
types, limits and validators.

## What stays the same as an install

A burn-in window is an install window of another kind. It keeps every rule
in [No source address lists](https-install-contract.md#no-source-address-lists):

- The worker opens it on the evidence port with the bearer token and gets
  the boot secret back once. It arms the BMC with the window's loader URL.
- The first `GET` of that loader URL is the only request that pins the window
  to a source. Every other route answers that source alone, and answers
  everyone else exactly as it answers an unknown path.
- `config.json` is served to the capability's holder at the pinned source,
  again until the image posts its first status, and answers `410` from
  then on.
- The report is matched by the SHA-256 of its token and accepted once.
- The fetch may last 20 minutes and the report window 60, from the open.
- Burn-in and install windows share `-max-windows`, and a Device or a MAC is
  in at most one live window of either kind.

## What differs

| | Install | Burn-in |
|---|---|---|
| `kind` in the open request | absent or `install` | `burnin` |
| Image the window boots | installer, `installerDigest` | burn-in image, `imageDigest` |
| Config | `config`, an `InstallConfig` | `burnIn`, a `BurnInConfig` |
| Initrd route | `installer.cpio.gz` | `burnin.cpio.gz` |
| Statuses | `started`, `written`, `failed` | `started`, `running`, `failed` |
| Who reports | the installed OS, at first boot | the image itself, when the workload ends |
| Status the worker reads | `installer`, `report` | `kind` and `burnIn` |

The burn-in image has its own digest, the SHA-256 of its own `SHA256SUMS`.
It is never the installer's.

## Opening a window

The worker `PUT`s this at `/evidence/v1/windows/<key>`. The request carries
exactly one config: a burn-in request with `config` or `installerDigest`, and
an install request with `burnIn` or `imageDigest`, are refused.

```json
{
  "device": "default/server-example",
  "operation": "<custody operation key>",
  "fence": 3,
  "macs": [
    "02:00:00:00:00:0a"
  ],
  "kind": "burnin",
  "loaderDigest": "sha256:<sha256 of the loader the window's URL serves>",
  "imageDigest": "sha256:<sha256 of the burn-in SHA256SUMS>",
  "fetchExpires": "2026-12-06T12:20:00Z",
  "reportExpires": "2026-12-06T13:00:00Z",
  "burnIn": {
    "version": "fleet.datumapis.com/burnin-config/v1",
    "operation": "<window key>",
    "systemUUID": "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
    "durationSeconds": 600,
    "report": {
      "url": "https://<boot address>/boot/v1/report/<window key>",
      "token": "<64 hex characters, generated for this window>"
    },
    "trustPEM": "<the boot root, one PEM certificate>"
  }
}
```

`durationSeconds` is 60 to 1800. The endpoint refuses a window whose
`reportExpires` is sooner than the open plus `durationSeconds` plus 15
minutes: 5 to boot the image and 10 for it to retry its verdict. The longest
run therefore needs 45 of the 60 minutes a report window may last, so this
version has no longer window and no separate limit on burn-in windows.

Refusals, each before any window exists:

| Answer | `Fleet-Refusal` header | Client error | Meaning |
|---|---|---|---|
| `501` | `no-burnin-image` | `ErrBurnInOff` | The endpoint serves no burn-in image |
| `503` | `other-burnin-image` | `ErrEndpointUnavailable` and `ErrBurnInImage` | This endpoint process does not hold the burn-in image `imageDigest`, as its own or as one carried from an earlier build. Another process may hold it |
| `503` | `other-installer` | `ErrEndpointUnavailable` and `ErrInstallerImage` | An install window only: this endpoint process does not hold the installer `installerDigest`. Another process may hold it |
| `503` | `other-loader` | `ErrEndpointUnavailable` and `ErrLoaderImage` | This endpoint process does not hold the loader `loaderDigest`. Another process may hold it |
| `409` | none | `ErrWindowConflict` | The key, the Device or a MAC is taken, or the endpoint has no room |
| `400` | none | `ErrWindowInvalid` | The request does not validate, trusts another root, or its report window is too short for its duration |
| `501` | none | `ErrInstallsOff` | The endpoint serves no windows at all |

The three `503` answers close the connection, so the worker's next try can
reach another process. A process holds the files of its own build and of
the builds its image carries, so during a rollout a process on the newer
build opens a window for the older one, and only a process on the older
build answers this way, for a worker that is already on the newer. The
worker sends the open again for its usual 45 seconds, and when every answer
in that time names the file it reads the refusal as final: no process holds
it. A window this request already opened is looked up first, by its key and
the request's digest, and answered by any process whatever files it holds.

`loaderDigest` is required for both kinds. The window records it, and the
window's loader URL serves the loader with that digest and no other.

An endpoint from before burn-in windows decodes requests strictly, so it
answers a burn-in request `400`.

## What the image is served

The next script for a burn-in window chains the burn-in kernel and initrd
with the same two command line keys the installer reads:

```
#!ipxe
kernel --timeout 120000 https://<boot address>/boot/v1/w/<capability>/vmlinuz initrd=burnin.cpio.gz fleet.config=https://<boot address>/boot/v1/w/<capability>/config.json fleet.mac=<mac> console=tty0 quiet loglevel=3 && goto kernel_loaded ||
exit 1
:kernel_loaded
initrd --timeout 900000 https://<boot address>/boot/v1/w/<capability>/burnin.cpio.gz && goto initrd_loaded ||
exit 1
:initrd_loaded
boot
```

Each fetch line is written out 40 times with a pause of 1, 2, 3 and 4
seconds and then 5 seconds between them, 3 minutes 5 seconds of pauses in
all, left out above. A fetch that fails is tried again, so a boot survives
an endpoint process that answers `503` or is being replaced, and the script
ends with an error after the last attempt. The image fetches its config on
the same schedule. The loader, the script and the image of one generation
are served by endpoints of later builds, so this exchange is covered by
[compatibility between generations](https-install-contract.md#compatibility-between-generations).

| Route | Method | Answer |
|---|---|---|
| `/b/<boot secret>.efi`, or `/boot/v1/b/<boot secret>/ipxe.efi` for an older worker | `GET`, `HEAD` | The loader; the `GET` pins the window |
| `/boot/v1/next/<mac>` | `GET` | The script above |
| `/boot/v1/w/<capability>/vmlinuz` | `GET` | The burn-in kernel |
| `/boot/v1/w/<capability>/burnin.cpio.gz` | `GET` | The burn-in initrd |
| `/boot/v1/w/<capability>/config.json` | `GET` | The `BurnInConfig` with `status.url` set, until the image's first status; then `410` |
| `/boot/v1/w/<capability>/status` | `POST` | Takes a status |
| `/boot/v1/report/<window key>` | `POST` | Takes the verdict |

A burn-in window does not serve `installer.cpio.gz`, and an install window
does not serve `burnin.cpio.gz`.

## Statuses

The image posts `{"state": "<state>"}`, with a `code` for `failed` only.

| State | When | Endpoint |
|---|---|---|
| `started` | The config is fetched | `204` |
| `running` | The workload starts, then every 60 seconds | `204`; the first one sets `runStartedAt` |
| `failed` with a code | A check refused the run before the workload | `204`; final |

The endpoint answers `409` to `started` after `running`, to anything but an
identical repeat after `failed`, and to every status after the verdict. It
answers `404` once the window is closed, expired or lost in a restart. The
image treats `404` and `409` on a heartbeat as its window being gone and
powers the server off at once.

Codes of a `failed` status, and the one code of a failed verdict. The
class says what the code tells the worker about the server, and
`ClassifyBurnInCode` returns it, so the worker keeps no list of its own.

| Code | Check | Class |
|---|---|---|
| `trust-root-mismatch` | The config's `trustPEM` is not the root baked into the image | Refusal |
| `sysfs-unreadable` | `/sys` is not mounted, or its block device listing does not read | Refusal |
| `disk-visible` | The kernel lists a block device | Refusal |
| `system-uuid-unreadable` | DMI `product_uuid` is unreadable or empty | Refusal |
| `wrong-server` | DMI `product_uuid` is not `systemUUID` | Refusal |
| `cpu-affinity` | An online CPU is outside the process's affinity set, or is numbered 1024 or higher | Refusal |
| `meminfo-unreadable` | `/proc/meminfo` does not read, or has no `MemAvailable` line | Refusal |
| `memory-unmappable` | Memory sized from `MemAvailable` did not map | Refusal |
| `cpu-pin-failed` | A thread could not be pinned to a CPU that was online and in the affinity set | Hardware finding |
| `no-memory` | Half of available memory leaves no 1 MiB block per CPU | Hardware finding |
| `memory-mismatch` | A block read back differently than it was written; verdict only | Hardware finding |

A refusal is the image declining to test. It describes the image, how it
was booted or which server it landed on, and says nothing about whether the
hardware is fit: the burn-in did not happen. A hardware finding is something
the image measured on the server. A code this version does not know is
unclassified.

Four of these are judgement calls:

- `cpu-affinity` is a refusal. A CPU the kernel found faulty is offline and
  is never counted, so an online CPU outside the affinity set comes from
  boot parameters or from the image's 1024-CPU limit.
- `cpu-pin-failed` is a finding. The CPU was online and in the affinity set
  a moment earlier, and the usual reason it will not take a thread is that
  it went offline in between. Calling that a refusal could hide a fault.
- `memory-unmappable` is a refusal. The workload sized its request from half
  of `MemAvailable`, so a mapping the kernel then refuses says the kernel's
  figure or limits were off, not how much memory the server has.
- `no-memory` is a finding. It is a measurement: the kernel reports under
  2 MiB available per CPU on an image whose own footprint is fixed, which is
  far less usable memory than any admitted server should have.

## The verdict

The image posts one report to its report URL when the workload ends:

```json
{
  "token": "<the window's report token>",
  "result": "passed",
  "systemUUID": "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
  "cpus": 64,
  "testedBytes": 137438953472,
  "passes": 41
}
```

`result` is `passed` or `failed`; `failed` carries `"code": "memory-mismatch"`,
the only verdict code. `cpus` is how many CPUs ran the workload,
`testedBytes` the memory they wrote and verified between them, and `passes`
the fewest complete passes any one of them made.

| Outcome | Answer | Meaning |
|---|---|---|
| `accepted` | `200` | The first report with the window's token |
| `repeated` | `200` | The same report again; nothing changes |
| `duplicate` | `409` | A different report with the token, or any report once the state is `failed`; counted in `duplicates` and never recorded |
| `rejected-token` | `403` | Another token, or a body that does not validate |
| `rejected-window` | `403` | The report window has ended or the window is closed |

The image retries every 15 seconds for up to 10 minutes when no answer
arrives or the endpoint answers `408`, `429` or `5xx`, then powers off.

## What the worker reads

`GET /evidence/v1/windows/<key>` returns the window's status. For a burn-in
window it carries `kind` and `burnIn`; an install window's status carries
neither, so it reads as it did before.

```json
{
  "operation": "<custody operation key>",
  "fence": 3,
  "bootSecretSHA256": "<64 hex characters>",
  "source": "192.0.2.22",
  "fetchOpen": false,
  "reportOpen": true,
  "closed": false,
  "served": {
    "loader": true,
    "script": true,
    "vmlinuz": true,
    "initrd": true,
    "config": true
  },
  "installer": {
    "state": ""
  },
  "duplicates": 0,
  "rejected": 0,
  "kind": "burnin",
  "burnIn": {
    "state": "running",
    "runStartedAt": "2026-12-06T12:03:10Z",
    "lastStatusAt": "2026-12-06T12:13:10Z",
    "report": {
      "result": "passed",
      "systemUUID": "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
      "cpus": 64,
      "testedBytes": 137438953472,
      "passes": 41
    },
    "reportReceivedAt": "2026-12-06T12:13:14Z",
    "from": "192.0.2.22"
  }
}
```

Every time in `burnIn` is the endpoint's clock when the request arrived. The
image sends no time, and a status or report that carries an unknown field is
refused. The worker therefore decides without trusting the image's clock:

| Outcome | Evidence |
|---|---|
| Failed | `state` is `failed` with a code, whatever else the window holds |
| Passed | `report.result` is `passed` and everything below holds |
| Failed | `report.result` is `failed` and everything below but the two floors holds |
| Unknown | Anything else when the worker's deadline passes |

When `VerifyBurnIn` returns no verdict, its error says which of four things
the worker does next:

| Error | Meaning | Worker |
|---|---|---|
| `ErrBurnInPending` | No verdict yet, in a window that can still take one | Reads the status again until its deadline |
| `ErrBurnInUnverifiable` | No verdict in a window that is closed or whose report window has ended, or a verdict that can never be accepted: a second one arrived, it came from another source or names another server, it arrived before `running` or sooner than the duration, or it is a pass under a floor | Stops; the outcome is unknown for good |
| `ErrBurnInExpectation` | The expectation leaves a check off | A bug in the caller |
| `ErrNotBurnInWindow` | The status is an install window's | A bug in the caller |

`WindowStatus.VerifyBurnIn` takes what the worker expects:

| Field | Meaning |
|---|---|
| `SystemUUID` | The admitted server's |
| `Duration` | The workload's, 60 to 1800 seconds |
| `MinCPUs` | The fewest CPUs a pass may report, at least 1 |
| `MinTestedBytes` | The fewest bytes a pass may report, at least 1 MiB |

Every field is required. An expectation that leaves one out is an error,
since a zero would switch its check off. The worker derives the two floors
from what it knows of the server: its CPU count, and somewhat under half of
its memory.

A `failed` state returns a failed verdict carrying the status's code and
nothing else. The endpoint takes no verdict after a `failed` status, so a
window never holds both, and `VerifyBurnIn` would still return failed if one
did. Otherwise it checks: one report and `duplicates` is 0; `from` equals
`source`; `report.systemUUID` is the admitted one; `runStartedAt` is set;
`reportReceivedAt` − `runStartedAt` is at least the duration; and, for a
pass, `cpus` and `testedBytes` reach the floors. The worker also requires
`bootSecretSHA256` to be that of the window it opened and `lastStatusAt` to
be fresh.

A run that hangs sends no heartbeat and no report. That is an unknown
outcome, never a failed one and never a pass. So is a worker thread that
dies: the image posts no verdict for it. An endpoint or site restart loses
the window; the run's next heartbeat is answered `404` and the image powers
the server off.

## What a pass covers

A pass means every online CPU ran the workload for the whole duration and
read back every block it wrote, over about half of the memory that was
available when the run began, split evenly between the CPUs. The other half
is not written, and neither is memory the kernel and the image occupy.

It does not detect a correctable memory error: ECC corrects the read before
the workload compares it, and the image does not read the error counters. An
uncorrectable error raises a machine check, which kills the workload or
halts the kernel. No verdict is posted either way, so the outcome is
unknown, not failed. The same holds for any fault that kills a thread.

## What a pass proves

A pass proves that the source the window is pinned to fetched this window's
config, which is served to that source alone, held the report token, kept
reporting for at least the
duration by the endpoint's clock, and reported the admitted system UUID with
every block read back as written. The boot path proves the rest: firmware
verified the endpoint under the enrolled boot root, and the loader and the
image verify it under the root built into them.

It does not prove the report came from the burn-in image. The same exposure
installs have applies: if firmware falls through to the disk instead of
taking the armed HTTPS boot, an operating system already on that disk can
read the boot URL, with its secret, from the BMC over the in-band host
interface, fetch the config from the server's own address, and report a pass
without running anything. The source pin does not tell the two apart,
because both are the server. The worker's own evidence that firmware took
the HTTPS boot narrows this, as it does for an install.

## The image

`build/boot-https.Dockerfile` builds the image from the installer's kernel
and root in the `burnin-root` and `burnin-build` stages, and the endpoint
image carries it under `/boot/burnin/`:

| File | What |
|---|---|
| `vmlinuz` | The installer's Debian kernel |
| `burnin.cpio.gz` | The installer's root with `fleet-burnin` in place of `fleet-install` |
| `SHA256SUMS` | `sha256sum burnin.cpio.gz vmlinuz`; its SHA-256 is the burn-in digest |

What keeps the image off a disk is that it loads no storage driver, so no
block device exists. The build removes the filesystem modules and fifteen
storage driver directories (NVMe, ATA, SCSI, MD and device mapper, the block
drivers, which include loop, brd, nbd, zram and virtio-blk, USB storage,
MMC, MTD, NVDIMM and the rest `hack/burnin/check-no-storage` lists), and the
check fails the build if a module remains under one of them or carries a
known storage driver's name. That is a deny-list, not a proof, and it reads
`modules.builtin`, which lists only what the kernel could have built as a
module.

The backstop runs on the server. `fleet-burnin` lists `/sys/block` after it
has fetched its config and before anything else, and if the kernel lists any
entry it posts `failed` with `disk-visible` and powers off. It first checks
that `/sys/class` is a directory, and posts `sysfs-unreadable` if it is not
or if the listing does not read, so an unmounted `/sys` never reads as "no
disk". `/init` also stops if its sysfs mount fails. Every entry
counts, with no exceptions for loop, ram, zram, dm, md or nbd devices, since
the image ships none of their drivers. A kernel that built loop or brd in
would list `loop0` or `ram0` at boot and be refused on every run; the Debian
kernel the image uses builds both as modules.

`efibootmgr`, `gdisk`, `fleet-install` and the partitioning, filesystem,
swap, loop and discard tools the check names (`wipefs`, `blkdiscard`,
`mkswap`, `swapon`, `losetup`, `fstrim`, `mkfs.*`, `fsck.*`, the e2fsprogs
tools and others) are removed, and the build fails if one is left. busybox
keeps its own applets of some of them, and general tools such as `dd`
remain. Without a block device they have nothing to act on.

`fleet-burnin` opens no block device; it reads `/proc/cmdline`,
`/proc/meminfo`, DMI's `product_uuid` and the online CPU list, and lists
`/sys/block`. Its console lines carry no URL, since every URL it requests
holds the window's capability and the console is readable over the BMC.

`/init` keeps the DHCP lease renewed for the whole run. A failure before
`fleet-burnin` can start leaves nothing to tell the endpoint with. That is
a failed sysfs mount, a command line without a boot MAC, no NIC with that
MAC or no DHCP lease. `/init` shows the reason on the console and powers the
server off after 5 minutes. It powers off at once if the workload ends
without doing so.

The workload runs one thread per online CPU, each pinned to its CPU and
owning an equal share of half the available memory, mapped outside the Go
heap in 1 MiB blocks. Each pass fills the share with one of two fixed
patterns and reads every block back by its SHA-256, then does the same with
the other. These are the patterns and digests of the SSH burn-in this
replaces. A thread stops when its own monotonic clock passes the duration
and its pass is complete. Whatever state it is in, the image powers the
server off 15 minutes after the duration. Affinity sets hold CPUs 0 to 1023,
so a server with a higher-numbered online CPU is refused with
`cpu-affinity`.

```sh
hack/boot-https/fixture-root /tmp/root.pem
hack/burnin/build-burnin /tmp/root.pem /tmp/burnin   # builds twice, compares, checks for storage, prints the digest
```

## Digests and rollout

The installer and the burn-in image both link the package that holds this
contract and the install contract. A change to that package moves both
digests, and the change that added burn-in moved the installer's. Nothing
is moved by hand: the endpoint derives its digests from the image it
serves, and a published site image carries the digests of the same publish
run; see [Following a build](../operations/https-install.md#following-a-build).
A plan's burn-in digest is the one value a person pins, and a build that
moves it takes a new plan. A window opened against the old digest is
refused once the endpoint serves the new image.

## The endpoint's flags

| Flag | Meaning |
|---|---|
| `-burnin-dir` | The directory holding `vmlinuz`, `burnin.cpio.gz` and `SHA256SUMS`; `/boot/burnin` by default |
| `-burnin-digest` | Optional: asserts the digest of that `SHA256SUMS`, `sha256:<hex>` |

The endpoint serves the burn-in image it finds in `-burnin-dir`, verifies
the directory at start exactly as it verifies the installer, and takes the
image's digest from its `SHA256SUMS`. With the default directory absent, or
`-burnin-dir` empty, it serves installs and refuses every burn-in window.
`-burnin-digest` that names another digest, a named directory that holds no
image, and a burn-in image without an installer are refused at start.

## Tests

`internal/httpsboot/burnin_window_test.go` covers the endpoint and the
client, and `internal/burnin` runs the workload against a real endpoint with
a fake machine and clock. `hack/burnin/e2e-qemu` boots the built image under
QEMU against a local endpoint and requires `started`, `running`, one passed
verdict, a VM that powers itself off, and attached NVMe, virtio-blk and SATA
disks that did not change. It starts the kernel the window serves directly,
so it does not exercise firmware or iPXE, and the endpoint sees the VM and
the script from the same address.
