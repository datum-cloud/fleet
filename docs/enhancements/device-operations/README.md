---
status: provisional
stage: alpha
---

# Device custody and operations

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [API design](#api-design)
  - [Admission](#admission)
  - [Site execution](#site-execution)
  - [How an operation ended](#how-an-operation-ended)
  - [Unknown outcomes](#unknown-outcomes)
  - [Write order and crash recovery](#write-order-and-crash-recovery)
  - [Rebuilding custody](#rebuilding-custody)
  - [Customer data](#customer-data)
  - [Capacity status](#capacity-status)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Fleet records custody for each server in one `DeviceCustody` object. Custody
names who holds the server, the one operation running on it, and a fence.
Fleet admits every physical action on the server by updating that object.

Customers keep using the Metal API. Fleet fulfills Metal requests with typed
Device operations. Staff use the same operations for servers that no customer
holds.

When an operation ends, Fleet records how it ended in one answer: the result,
the cause and whose side it is on, what it did to the disk, whether trying
again is safe, and the request to make next. Staff read that answer on the
operation. The machine lifecycle shows customers the install part of it in
their own words.

The [implementation status][status] records what is implemented: custody,
admission, site execution, the operation kinds it lists, the outcome answer
and the final power reading on each result. Unknown outcomes, recovery holds
and custody rebuilds are deferred. Today an operation whose outcome cannot be
proven ends `Failed` and frees custody, and its outcome says so.

## Motivation

Customer installs, customer power changes, cleaning between customers,
commissioning, and staff power changes all act on the same BMC, disks, and boot
path. Today each has its own lock, or none, so two actions can reach one BMC at
once. A lock per allocation cannot cover staff work, because staff work has no
allocation.

### Goals

- One record per server says who holds it and what runs on it.
- Every physical action on a server goes through that record.
- Customer and staff work share one operation contract and one executor.
- Staff cannot act on a server that a customer holds.
- Every ended operation names one cause from a closed set, and whose side it
  is on.
- "Disk unchanged" appears only with proof, and an unproven result never reads
  as success.
- Try again is offered only when it is safe and can help.
- Staff cannot read customer secrets.
- No new database.

### Non-goals

- Image catalog and bootstrap APIs. Metal owns them.
- Network attachment and address management.
- Cleaning policy content and assurance levels.
- Customer console access.
- How other Metal providers run their hardware.
- Retrying anything automatically.
- Customer words for an install's outcome, which the [machine
  lifecycle](../machine-lifecycle/README.md) defines.

## Proposal

Three requesters create Device operations in the provider project:

- the Fleet provider for Metal, from Machines and Installations;
- the release controller, from deleted Machines; and
- staff.

The custody coordinator, called the coordinator below, admits each operation
by updating the server's custody, then delivers it to the site that can reach
the server.

![Every effect on a server passes through its custody record](diagrams/layers.svg)

### User stories

- A customer installs an operating system, then reinstalls it.
- A staff member commissions a new server so that it can be offered.
- A staff member power-cycles an unallocated server that stopped responding.
- A customer deletes a Machine, and Fleet wipes the server before reuse.
- A staff member reads why an install failed, whose side the problem is on,
  whether the disk changed, and the request to make next.

### Relationship to other proposals

This enhancement changes these parts of the [machine
lifecycle](../machine-lifecycle/README.md):

- **[Provider execution and
  recovery](../machine-lifecycle/README.md#provider-execution-and-recovery):**
  per-Device custody and fencing replace per-allocation serialization and
  fencing. Operations add a `Pending` phase before `Admitted`.
- **[MachineAllocation
  record](../machine-lifecycle/README.md#machineallocation-record):** each
  allocation is named from its Machine's UID instead of a generated name.

The machine lifecycle's admission ordering, release gates, and status contract
are unchanged. The machine lifecycle's Installation reads its outcome from the
[operation outcome](#how-an-operation-ended).

This enhancement also absorbs the staff power proposal in [#173][power-pr] as
one operation kind, and replaces the relational ledger in [#60][admission-pr]
and [#62][execution-pr].

## Design details

### API design

All kinds are in `fleet.datumapis.com` and live in the provider project, in the
namespace of their Device. The custody coordinator is the only writer of custody
and of operation status. Names are provisional. Examples use synthetic data.

#### DeviceCustody

Each Device has one `DeviceCustody` with the same name.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceCustody
metadata:
  name: server-example-001
  namespace: default
  finalizers: [fleet.datumapis.com/custody]
  labels:
    fleet.datumapis.com/device-uid: 6f1c0b52-1d7e-4a35-9e0b-2c41f7a0d9e3
spec:
  deviceRef: {name: server-example-001}
  holder:
    type: Release              # None | Allocation | Release | Service | Retired
    allocationRef: {name: alloc-3b9d61c2}
    # Release only. Each entry is a machine lifecycle release gate.
    openGates: [Cleaning, Quota]
  fence: 43
  activeOperation:
    kind: DeviceWipe
    name: alloc-3b9d61c2-wipe-1
    fence: 43
    phase: Dispatched
    deadline: "2026-11-24T19:10:00Z"
  # The last accepted result, with its outcome. See Operation results.
  lastResult: {name: alloc-3b9d61c2-install-1, phase: Succeeded}
```

Custody keeps its fields in `spec` because it is a coordination record, like a
Kubernetes `Lease`, not desired state. The coordinator removes the finalizer
only after the holder is `Retired`.

No spec in this design holds an object UID. A record pins an object incarnation
with a deterministic name, a label, or status. The one exception is the
authenticated creator of an operation, which records the caller's username and
UID, as a Kubernetes CertificateSigningRequest does.

| Holder | Meaning |
| --- | --- |
| `None` | Nobody holds the server. |
| `Allocation` | A customer Machine holds the server. |
| `Release` | The allocation ended, and release gates are still open. |
| `Service` | A staff operation holds the server. |
| `Retired` | The server is out of service permanently. |

![Device custody holders and transitions](diagrams/custody-states.svg)

`Allocation` and `Release` name the same allocation. The release controller
reports evidence for each release gate, and the coordinator removes the gate
from `openGates`. The server leaves `Release` only when `openGates` is empty.

The coordinator sets holder `Retired` when inventory retires a Device whose
holder is `None`.

The fence rises only when an operation is admitted and when one ends without a
result the coordinator accepted: its deadline passed, or its evidence was
invalid. A holder change does not raise it, so an operation that is running
when its Machine is deleted can still report its result.

#### Operations

Every operation has a device, an authority, inputs, and a creator. The creator
must equal the authenticated caller. A Fleet validating webhook rejects any
other value and any change to it. Milo calls the webhook from its root API
server, because Milo does not apply admission policies stored in a project.

| Kind | Creator | Authority | Required holder | Inputs |
| --- | --- | --- | --- | --- |
| `DeviceInstallation` | Fleet provider for Metal | `allocationRef` | `Allocation` | Image digest, bootstrap reference and digest, boot interface, target disks |
| `DevicePowerOperation` | Fleet provider for Metal | `allocationRef` | `Allocation` | Power action |
| `DevicePowerOperation` | Staff power operator | `serviceRequest` | `None`, or `Service` under a power hold | Power action, reason, expected system UUID |
| `DeviceWipe` | Release controller | `allocationRef` | `Release` | Cleaning policy digest pinned at allocation, target disks |
| `DeviceCommissioning` | Staff commissioning operator | `serviceRequest` | `None`, or `Service` under a commissioning hold | Commissioning plan and digest |
| `DeviceRecovery` (deferred) | Staff recovery operator | `serviceRequest` | Any with a recovery hold, or `Unverified` custody | Evidence and a decision: `Settle`, `Retry`, `Retire`, or `Resolve` |

No other creator and authority pairs are valid. Staff roles can read custody,
operations, and MachineAllocations. `DeviceRecovery` belongs to the deferred
[unknown outcomes](#unknown-outcomes) design. The implementation adds
`DeviceDiskWipe`, `DeviceBMCReset` and `DeviceManagementSession`, and the
[implementation status][status] lists their rows.

For example, an installation:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  name: alloc-3b9d61c2-install-1
  namespace: default
spec:
  creator: system:serviceaccount:fleet-system:metal-provider   # must be the caller
  deviceRef: {name: server-example-001}
  authority:
    allocationRef: {name: alloc-3b9d61c2}
  image: {name: debian-12, digest: "sha256:9f4ad8d8b8a6..."}
  bootstrap: {ref: sealed-5e0a7d, digest: "sha256:0c2b77e1d9a4..."}
  bootInterface: primary
  targetDisks: [disk-0]
```

Provider and release operations get names from the allocation and the request:
the Installation for installs, the Machine generation for power, and the step
number for wipes. Staff operations get generated names, because each one is a
new request.

The operation phases are those of the [machine lifecycle
operation](../machine-lifecycle/README.md#provider-execution-and-recovery),
plus `Pending`:

| Phase | Meaning |
| --- | --- |
| `Pending` | Not yet admitted. |
| `Admitted` | Custody names the operation. Nothing has been sent. |
| `Dispatched` | The site accepted the operation. |
| `Verifying` | The site is checking the success test. |
| `Succeeded` | The success test passed. |
| `Failed` | Admission refused it, the site reported a failure, its deadline passed, its evidence did not prove the result, or its result was lost. |
| `Cancelled` | Ended before admission: replaced, expired, or no longer matching the holder. |

No phase holds the server after an operation ends. Ending clears the active
operation and records the result. A `Service` holder returns to `None`. An
`Allocation` or `Release` holder stays, so a failed installation keeps its
allocation and a failed wipe leaves the `Cleaning` gate open. Whether a failed
operation may have changed the server is part of its
[outcome](#how-an-operation-ended), not its phase.

Custody holds the phase, result, and result evidence of the active operation,
and operation status copies them. The coordinator admits the next operation
only after it copies the previous result to the previous operation's status.
If that operation no longer exists, the coordinator skips the copy.

#### Operation results

*Implemented. Shared with the staff portal design.* `DeviceInstallation`,
`DeviceWipe`, `DeviceDiskWipe`, `DeviceCommissioning` (burn-in) and
`DeviceBMCReset` gain one `outcome` block on their status. Every kind gains a
`finalPower` reading beside it. The [implementation
notes](#how-the-implementation-differs) list where the code differs.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  name: inst-7c2e91d4
  namespace: default
status:
  phase: Failed
  # The technical reason and message stay. Staff read them beside the cause;
  # customers never see them.
  reason: StepFailed
  message: "the fetch window ended before an installer reported: ..."
  finishedAt: "2026-12-20T10:14:00Z"
  # Copied from custody's accepted result in the write that ends the
  # operation. It never changes after.
  outcome:
    result: Failed
    # The last declared step the run reached. It chooses words and which
    # proof to look for. It is never the proof.
    stoppedAt: AwaitingInstaller
    cause:
      reason: InstallerNotStarted
      side: Server
      message: >-
        The fetch window ended with no installer running: firmware did not
        take the boot override, did not reach the endpoint, or never used the
        fetched configuration.
    diskEffect: Unchanged
    diskProof: InstallerConfigNeverTaken
    retry:
      safety: Safe
    next: Retry
    # Fixed per cause, and may name the object to act on.
    nextMessage: Check the server's console during the next boot.
  # The site's read after the operation's last command to the server. Absent
  # when the BMC did not answer. A reading, never evidence.
  finalPower:
    state: "On"
    observedAt: "2026-12-20T10:13:52Z"
```

- `result` is `Succeeded`, `Failed`, `Refused`, `Interrupted`, `Unknown`,
  `Stopped` or `Cancelled`, decided as [Results](#results) says. It classifies
  how the operation ended. It is not a phase, and no result holds the server.
- `stoppedAt` is a step the kind declares. It is unset on `Succeeded`,
  `Refused` and `Cancelled`, when no step was taken, and when a new site
  process took over the run and failed before its next step.
- `cause.reason` is one cause from [Causes](#causes), unset only on
  `Succeeded`. `cause.side` is `Customer`, `Datum`, `Site` or `Server`, unset
  on `Succeeded`, and on a stop it follows whoever asked for it.
  `cause.message` is the cause's fixed staff sentence.
- `diskEffect` is `NothingSent`, `Unchanged`, `MayHaveChanged` or `Written`,
  set only on installs and wipes. `diskProof` is `NotAdmitted`,
  `NotDelivered`, `BootWindowNeverOpened`, `InstallerConfigNeverTaken`,
  `InstallerBeforeWrite`, `InstallerWritten`, `Erased` or `None`.
- `retry.safety` is `Safe` (the same request again is safe and can help),
  `AfterFix` (it helps only after something changes, such as the image, the
  keys or the server) or `Unsafe` (the disk may have been written, so only a
  request that replaces it helps). `retry.reason` says why, in staff words,
  whenever `safety` is not `Safe`.
- `next` is `Retry`, `ResetBMC`, `Reinstall`, `Wipe`, `FixServer`,
  `ChooseImage` or `None`.
- `nextMessage` is the staff sentence for what to do next, unset on
  `Succeeded`. Each cause declares it, and it may name the object to act on,
  such as "Free a boot address in pool ex1-boot" for `BootNetworkNotReady` or
  "Approve the BMC key" for `BMCNotTrusted`. The staff portal shows it as
  written, so a cause split keeps its own next step without a client word
  list. A cause without its own sentence below uses its staff sentence.

| Cause | `nextMessage` |
| --- | --- |
| `InstallerNotStarted`, `EraserNotStarted`, `BurnInNotStarted` | Check boot settings |
| `BootNetworkNotReady` | Free a boot address in pool `<pool>` |
| `BMCNotTrusted` | Approve the BMC key |
| `ServerUnreachable` | Reset the BMC |
| `DiskNotReady` | Wipe the server |
| `HardwareFailedTest` | Check the hardware before offering it again |
| `Interrupted`, `Unknown`, `TimedOut`, or `Stopped` with the disk `MayHaveChanged` | Customer reinstalls, or the release wipes, while a customer holds the server; otherwise Wipe the server |
| Image causes | Customer chooses another image |
| `KeysInvalid` | Customer fixes the SSH keys |
| `WrongServer` | Check the server's record and cabling |
- `finalPower` sits beside `outcome`, not inside it. It is on every kind.

Custody's accepted result gains the same `outcome` and `finalPower`, so
operation status can be rebuilt from custody like every other field:

```yaml
spec:
  lastResult:
    kind: DeviceInstallation
    name: inst-7c2e91d4
    fence: 12
    phase: Failed
    reason: StepFailed
    finishedAt: "2026-12-20T10:14:00Z"
    # Decided when the coordinator accepts the result, from the site's cause,
    # the kind's cause list and the proof rules.
    outcome:
      result: Failed
      stoppedAt: AwaitingInstaller
      cause: {reason: InstallerNotStarted, side: Server}
      diskEffect: Unchanged
      diskProof: InstallerConfigNeverTaken
      retry: {safety: Safe}
      next: Retry
    finalPower: {state: "On", observedAt: "2026-12-20T10:13:52Z"}
```

Custody keeps no progress, so nothing in the outcome comes from progress
reports.

The site's result on the handoff gains a cause, `finalPower`, and, on a failed
install, the evidence that proves the disk effect:

```yaml
status:
  observation:
    result:
      operation: {kind: DeviceInstallation, name: inst-7c2e91d4}
      fence: 12
      phase: Failed
      reason: StepFailed
      # The cause the site observed, from the kind's declared list. Free text
      # no longer carries it.
      cause: InstallerNotStarted
      evidence:
        steps:
          - {name: ArmingBoot, completedAt: "2026-12-20T10:02:00Z"}
        # The installer's last state and code, as the boot endpoint holds them.
        installer: {state: "", code: ""}
        # The boot endpoint closed the window and never handed out the
        # installer's configuration.
        window: {closed: true, configHandedOut: false}
      finalPower: {state: "On", observedAt: "2026-12-20T10:13:52Z"}
```

A cause not on the kind's list reads `Unknown`. A site that sends no cause is
placed by the [cause tables](#causes). The coordinator reads proofs from the
evidence, never from the message.

The site reads power after the last effect of every kind: an install's checked
first boot, a wipe's final power-off, a power command's seen effect, a
restart, a disk wipe, a commissioning, a BMC reset, and a management session's
last command. A failed operation reads it after its undo. `finalPower` proves
no success, changes no phase and closes no gate. A power operation's typed
evidence still proves its result; its `power.after` is the same read. Disk wipe
and commissioning drop their untimed `powerAfter` strings for `finalPower`. The
machine lifecycle's power projector reads `finalPower` from custody.

### Admission

![One Device operation from request to outcome](diagrams/operation-sequence.svg)

The coordinator admits an operation with one conditional update to custody,
only if all of these hold:

1. Custody is `Verified`, or the operation is a `DeviceRecovery` with
   `Resolve`. This rule is deferred with [custody
   rebuilds](#rebuilding-custody); today every custody is usable.
2. The creator, authority, and holder match a row of the operations table.
3. An `allocationRef` names the holder's allocation.
4. No operation is active.
5. The Device UID matches custody's `device-uid` label, and the Device's
   identity matches current discovery.
6. No other Device that is not retired records the same BMC key digest.
7. Every check that the operation's kind defines for its own inputs passes.

A kind can add checks of its own inputs, such as the expected system UUID, and
its own refusal reasons. Every kind uses these shared reasons:

| Reason | Refused by |
| --- | --- |
| `CustodyUnverified` | Rule 1 (deferred) |
| `CreatorNotPermitted` | Rule 2 |
| `HolderMismatch` | Rule 2 or 3 |
| `OperationInProgress` | Rule 4 |
| `DeviceIdentityMismatch` | Rule 5 |
| `SharedPublicKey` | Rule 6 |
| `RecoveryHold` | A [recovery hold](#unknown-outcomes) (deferred) |

A refused operation ends `Failed` with its reason, and its outcome reads
`Refused`, `NothingSent` and `NotAdmitted`. Each reason maps to one cause in
the [cause tables](#causes). In this example the coordinator refuses an
install at admission, so no site receives it:

![The manager creates the DeviceInstallation, the custody coordinator refuses it at admission, no site gets it, and the Installation reads Install not accepted with nothing sent](diagrams/refused-request.svg)

The update sets the active operation, raises the fence, and sets a deadline. A
staff operation admitted from holder `None` also sets the holder to `Service`.
If another writer changed custody first, the update fails, and the coordinator
evaluates again.

Provider and release operations wait in `Pending` while another operation
runs, and are admitted oldest first. A newer power operation for the same
allocation cancels an older pending one. When the holder changes, the coordinator cancels every pending operation that no longer
matches it.

Staff operations never wait behind another operation. Admission refuses a staff
operation that cannot run now, because a queued request could run after its
reason is gone. A staff operation not admitted within five minutes, for
example because the coordinator is down, ends as `Cancelled` with reason
`Expired`.

A `Pending` operation has a `Waiting` condition with the reason it waits and
the time the wait was first recorded.

Metal admission, including IAM, entitlement, and quota, still follows the
[machine lifecycle admission
ordering](../machine-lifecycle/README.md#admission-ordering). Custody orders
only physical work.

### Site execution

The federation layer delivers each admitted operation, its device snapshot,
and its sealed inputs to the site. The snapshot holds the BMC endpoint, system
UUID, boot MAC address, and BMC key digest that the coordinator captured at
admission. Sites hold no credentials that can change custody, operations, or
allocations. BMC discovery runs in the site and can write only the status of
the Devices that site serves.

Each site stores the highest fence it has seen for each Device. When an
operation arrives with a higher fence, the site raises its stored fence and
stops every older worker for that Device before it starts the new one.

The site runs one worker per operation. The worker:

1. reads that Device's BMC credential from the site;
2. checks the BMC's TLS key and the system identity, and fails without sending
   anything on a mismatch;
3. records each step in the site journal before sending it, and the journal
   refuses a step whose fence is below the stored fence;
4. after a crash or lost response, queries the server instead of sending again;
   and
5. stops at its deadline.

The site returns results with the operation's fence. The coordinator accepts a
result only if its fence matches the active operation's fence.

Each kind defines the evidence its result carries, such as the power state
before and after a reset. The coordinator records the evidence in custody with
the result. The site deletes its copy after the coordinator accepts or rejects
the result.

The site names the cause it observed on the result, from the causes its kind
declares, and attaches the evidence the coordinator needs to prove the disk
effect: for an install, the installer's last state and code and the boot
window's fate. After the last effect it reads the server's power once and
reports it as `finalPower`.

### How an operation ended

*Implemented. Shared with the staff portal design.* The coordinator classifies
every ended operation once, when it accepts the result into custody. That
classification, the [outcome](#operation-results), is the only answer about
what happened and what to do next. The staff portal, the cloud portal and
`datumctl metal` show it and keep no list of their own.

This diagram shows a failed install's result travelling from the site's cause
and evidence, through custody, to the operation and the Installation:

![The site names the cause and attaches the boot window record, the custody coordinator checks the proof and records the outcome in custody and on the operation, and the manager writes the Installation's outcome](diagrams/result-path.svg)

#### Results

The first row that holds wins.

| Result | Phase | When |
| --- | --- | --- |
| `Succeeded` | `Succeeded` | Custody accepted the evidence by the kind's rules. |
| `Cancelled` | `Cancelled` | Ended before any work began: stopped on request or replaced by a newer pending request before admission, or withdrawn after admission and before delivery. |
| `Stopped` | `Succeeded` or `Failed` | A stop was recorded after delivery, and the site settled it. |
| `Refused` | `Failed` or `Cancelled` | Ended with no admission for any other reason: a check refused it, or it was not admitted in time. Nothing was sent. |
| `Interrupted` | `Failed` | Admitted, and the run stopped partway on the provider's side: the site lost its journal, a new site process could not tell what an earlier one ran, a step's outcome could not be observed, the worker stopped, a newer operation replaced it while it ran, or no site recorded that it began (`Stale`). |
| `Unknown` | `Failed` | Admitted, and the work may have finished, but its result could not be checked: the deadline passed with no result (`DeadlineExceeded`), the evidence did not prove the result (`InvalidEvidence`), the installed OS did not report from its first boot, or the site sent a reason the kind does not declare. |
| `Failed` | `Failed` | Admitted, and the site reported a failure with a known cause. |

Anything the rules do not place is `Unknown`. No step, progress report or
partial evidence makes a result `Succeeded`.

`Unknown` and `Interrupted` say the result is uncertain. They hold nothing:
the operation has ended `Failed`, custody is freed, the fence has risen, and
the requester makes the next request. The uncertainty lives in the outcome
itself, as `diskEffect` `MayHaveChanged` unless evidence proves otherwise, and
as the cause. The machine lifecycle shows them to customers as Install not
confirmed and Install interrupted, and maps every other result to the
Installation's own.

#### Disk effect

| `diskEffect` | Staff words | When | `diskProof` |
| --- | --- | --- | --- |
| `NothingSent` | Nothing sent | Never admitted, or withdrawn before delivery. | `NotAdmitted`, `NotDelivered` |
| `Unchanged` | Disk unchanged | Delivered, and the evidence proves no installer or eraser wrote. | `BootWindowNeverOpened`, `InstallerConfigNeverTaken`, `InstallerBeforeWrite` |
| `Written` | Disk written | The installer reported the disk written, or the wipe's evidence shows each drive erased and checked by its policy. | `InstallerWritten`, `Erased` |
| `MayHaveChanged` | May have changed | Everything else. | `None` |

`Unchanged` needs one of three proofs from evidence custody accepted:

1. **The boot window never opened.** The site's journal shows `ArmingBoot`,
   the step that opens the boot window or mounts the media, was never sent.
   Without a window no installer gets its configuration, so none can write.
2. **The installer's configuration was never taken.** The boot endpoint shows
   the window closed, its configuration never handed out, and no installer
   status. The endpoint takes the configuration and closes the window in one
   write, and a closed window hands out nothing, so this holds whatever the
   clocks say. It covers firmware that booted its own disk, and an installer
   that never started.
3. **The installer failed before the write.** The installer posted `failed`
   with a code from the before-write group of the [installer status
   contract][contract]. An unknown code is never this proof.

`stoppedAt` chooses the words and the proof to look for. It is progress, a
step can be lost when a site process restarts, and where it and the evidence
differ, the evidence wins. The [operation
progress](../operation-progress/README.md) design defines the steps and their
customer mapping.

| Step reached (customer step) | Disk effect |
| --- | --- |
| Waiting for the site | `NothingSent` if not delivered; `Unchanged` once delivered, by proof 1 |
| Preparing the server | `Unchanged` by proof 1 while the window is not yet open; then as below |
| Starting the installer | `Unchanged` only by proof 2 or 3; otherwise `MayHaveChanged` |
| Writing the disk | `Unchanged` only by proof 3; otherwise `MayHaveChanged` |
| First boot | `Written` |
| Unknown | `MayHaveChanged` |

- A virtual media install has no installer status and no fetch window, so only
  proof 1 applies. Once its media is mounted, a failure reads `MayHaveChanged`.
- A new site process that takes over a run reads the boot endpoint before it
  reports. Proof 2 there makes an interrupted install `Unchanged`, with retry
  `Safe`. An unreadable window reads `MayHaveChanged`.
- `Stale` stays `MayHaveChanged`, because an older site may lack the record
  that it began.
- A `written` installer status gives `Written`, also when the result is
  `Unknown`.
- Wipes use the same values. Before-erase codes, such as `wipe-disk-absent` or
  `erase-not-authorized`, prove `Unchanged`. After-erase codes, such as
  `erase-failed` or `erase-sanitize-failed`, read `MayHaveChanged`. `Written`
  needs every planned drive erased and checked.
- A burn-in stores nothing on the server and a BMC reset touches no disk, so
  neither sets `diskEffect`.

#### Causes

A cause is a fixed code from a closed set, safe to show a customer: it names no
site, server, BMC or controller. The site names it for the failures it raises.
The coordinator names it for its own reasons, and for a site result without
one, from these tables. An unknown cause reads `Unknown`. Staff see the cause's
staff sentence beside the operation's reason and message.

##### Install causes

Customer words are what the Installation shows.

| Cause | Side | Customer words | Staff words | Today's reasons and installer codes |
| --- | --- | --- | --- | --- |
| `ImageUnavailable` | Customer | This image isn't available any more. | The image is withdrawn, missing, or not offered to this project. | `ImageWithdrawn`, `ImageNotFound`, `ImageNotEntitled` |
| `ImageIncompatible` | Customer | This image can't start on this server. | The image and the server do not share a firmware mode. | `ImageIncompatible` |
| `ImageTooLarge` | Customer | This image is too large for this server's disk. | The image does not fit the target disk. | `image-too-large` |
| `NotEnoughMemory` | Customer | This server doesn't have enough memory to install this image. | The installer could not reserve the memory the image needs. | `insufficient-memory` |
| `ImageDefective` | Datum | This image couldn't be installed. | The image's download is not pinned, its digest did not match, its layout is not installable, or it has no cloud-init to read the first-boot data. | `InstallDownloadUnpinned`, `image-digest-mismatch`, `image-layout`, `bootstrap-no-cloud-init` |
| `DownloadFailed` | Site | The server couldn't download the image. | The installer's image download failed. | `image-size-unknown`, `image-dns-no-resolver`, `image-dns-failed`, `image-connect-failed`, `image-tls-failed`, `image-redirect-refused`, `image-request-failed`, `image-http-status`, `image-source-changed`, `image-stage-failed`, `image-body-cut-*` |
| `KeysInvalid` | Customer | One of the SSH keys can't be used. | The request's SSH keys or first-boot data are invalid or missing. | `SSHKeyInvalid`, `BootstrapNotFound`, `BootstrapInvalid`, `BootstrapDigestMismatch` |
| `KeysNotSupported` | Datum | SSH keys can't be delivered to this server yet. | The delivery method or site does not carry first-boot data. | `BootstrapUnsupported`, `SSHLoginUnavailable` |
| `KeysNotApplied` | Server | The SSH keys couldn't be written or checked. | The first-boot data could not be read, sealed, written or read back. | `BootstrapUnavailable`, `BootstrapUnverified`, `bootstrap-digest-mismatch`, `bootstrap-undecodable`, `bootstrap-readback-mismatch` |
| `MachineGone` | Customer | The machine this install was for no longer exists. | The Machine was deleted, is being deleted, or was recreated under its name. | `MachineNotFound`, `MachineDeleting`, `MachineReplaced`, `MachineConflict` |
| `ServerTakenBack` | Datum | Datum took the server back before the install started. | The allocation ended before the install ran. | `ServerTakenBack` |
| `OvertakenByInstall` | Customer | Another install on this machine came first. | The expected predecessor is not the Machine's current installation. | `PredecessorMismatch`, `PredecessorUnknown` |
| `NameTaken` | Customer | Another install already uses this name. | An operation exists under this Installation's name with other inputs. | `InstallationConflict` |
| `WorkloadNotAcknowledged` | Customer | This server runs a workload, and the request didn't say to replace it. | The adopted server needs an `ExistingWorkload` predecessor. | `WorkloadNotAcknowledged`, `CreatedBeforeAdoption` |
| `ServerNotSetUp` | Datum | This server isn't set up for installs right now. | Installs are not offered, the server is protected, adopted or out of service, or the prepared inputs or permissions are not in order. | `AllocationOnly`, `UnsupportedInstallation`, `TargetUnsupported`, `UnsupportedKind`, `AdoptedDevice`, `ExternalWorkload`, `DeviceNotActive`, `HolderMismatch`, `DeliveryMethodNotOffered`, `DeliveryMethodUnqualified`, `DeliveryMethodMismatch`, `MediaWindowRefused`, `InputMismatch`, `InputsUnreadable`, `ServiceInstallInputs`, `DeliveryInputsMismatch`, `CreatorNotPermitted`, `NameMismatch`, `SnapshotInvalid` |
| `BootNetworkNotReady` | Site | This server isn't set up for installs right now. | The site cannot give the server the boot interface, boot address or report address an install needs. | `BootInterfaceUnknown`, `BootAddressUnavailable`, `BootAddressClaimMismatch`, `UnsupportedBootAddressClaim`, `BootNetworkRequired`, `BootNetworkUnsupported`, `ReportAddressRequired` |
| `BMCNotTrusted` | Datum | This server isn't set up for installs right now. | Fleet holds no credential, approved pin or enrolment for the BMC, its key does not match or is shared, or its virtual media TLS is not verified. | `CredentialMissing`, `PinNotApproved`, `PublicKeyMismatch`, `SharedPublicKey`, `NotEnrolled`, `VirtualMediaTLSUnverified` |
| `ServerBusy` | Datum or Site | Other work on the server was still running. | Another operation held the server (side Datum), or an older worker at the site had not stopped (side Site). | `OperationInProgress`, `OlderWorkerRunning` |
| `SiteUnavailable` | Datum | The server's site wasn't ready. | No configured site served the server. | `DeviceUnplaced` |
| `NotStartedInTime` | Datum | The install didn't start in time. | Admission did not come within the kind's limit. | `Expired` |
| `ServerUnreachable` | Server | Datum couldn't reach the server. | The BMC did not answer, or did not answer for the system. | `BMCUnavailable`, `BMCSystemUnanswered` |
| `WrongServer` | Datum | Datum couldn't confirm this is the right server. | The server's identity or trust root did not match the record. | `DeviceIdentityMismatch`, `system-uuid-mismatch`, `system-uuid-unreadable`, `trust-root-mismatch`, a BMC that reports another system |
| `DiskNotReady` | Server | The server's disk wasn't ready for an install. | The target disk could not be found, read or confirmed, holds members of another volume, or is not shown clean. | `TargetDisksUnknown`, `target-disk-absent`, `target-disk-ambiguous`, `target-disk-read-only`, `target-disk-sector-size`, `target-disk-in-use`, `target-disk-member`, `target-signature-ambiguous`, `target-signature-unreadable`, `target-disk-too-small`, `target-disk-changed`, `disk-probe-failed`, `fs-uuid-collision`, `part-uuid-collision` |
| `FirmwareNotReady` | Server | The server's firmware isn't set up for this install. | The server is not in UEFI mode, or its EFI variables cannot be read. | `not-uefi`, `efi-vars-unavailable` |
| `InstallerNotStarted` | Server | The server didn't start the installer. | The fetch window ended with no installer running: firmware did not take the boot override, did not reach the endpoint, or never used the fetched configuration. | `StepFailed` from the fetch window |
| `ConnectionLost` | Site | The server lost its connection during the install. | The installer lost its address lease or could not reach the status endpoint. | `dhcp-lease-lost`, `status-unreachable` |
| `ServerPoweredOff` | Server | The server turned off before the install finished. | The server powered off before the installer reported the disk written. | `StepFailed` from the power watch |
| `DiskWriteFailed` | Server | Writing the disk failed. | A write, read-back, partition table, seed, boot entry or unmount step failed. | `write-failed`, `readback-mismatch`, `partition-table-failed`, `target-changed-after-write`, `seed-failed`, `boot-entry-failed`, `unmount-failed` |
| `FirstBootNotConfirmed` | Server | The installed system didn't report from its first boot. | The first-boot report is missing, came early, or did not match. | `InvalidEvidence`, `written-unreachable`, `written-conflict` |
| `TimedOut` | Datum | The install didn't finish in the time allowed. | The deadline passed with no result, or the install window closed before the installer finished. | `DeadlineExceeded`, `StepFailed` from a closed window |
| `Interrupted` | Site | The install was interrupted on Datum's side. | The site lost its journal, could not tell what an earlier process ran, could not observe a step, or the run was replaced or never recorded. | `StepFailed` from recovery, `Superseded` while running, `Stale` |
| `Stopped` | Customer, Datum or none | The install was stopped. | Stopped on request, stopped because the holder changed, or withdrawn before delivery. | `Stopped`, `Withdrawn`, `Superseded` before admission |
| `Unknown` | Datum | The install didn't complete. | The site sent a reason or code this coordinator does not know. | `UndeclaredReason`, installer code `internal`, any other reason or code |

`Stopped` takes its side from whoever asked for the stop:

- `Customer` for a customer's request, or for a `HolderChanged` stop that the
  customer's release caused.
- `Datum` for a staff request, a staff reclaim, a withdrawal, or a newer
  request that replaced it before admission.
- Unset only when the requester and the side are the same and nothing needs
  explaining, such as a customer who cancelled their own waiting install. A
  `HolderChanged` stop keeps its side, because the staff banner reads "because
  the holder changed".

`ServerBusy` reads `Datum` for `OperationInProgress` and `Site` for
`OlderWorkerRunning`.

##### Wipe, burn-in and BMC reset causes

The shared causes `ServerNotSetUp`, `BootNetworkNotReady`, `BMCNotTrusted`,
`ServerBusy`, `SiteUnavailable`, `NotStartedInTime`, `ServerUnreachable`,
`WrongServer`, `Interrupted`, `TimedOut`, `Stopped` and `Unknown` apply to
every kind, with the same reasons. Each kind adds its own:

| Kind | Cause | Staff words | Today's reasons and codes |
| --- | --- | --- | --- |
| Wipe | `EraserNotStarted` | The server did not start the eraser. | `StepFailed` from the fetch window |
| Wipe | `DriveNotErasable` | A planned drive is missing, not covered, read-only, in use, or cannot be erased by the plan's method. | `DriveMissing`, `DriveUncovered`, `DrivesNotErasable`, `WipeTooLong`, `DiskWipeTargetMismatch`, `DiskWipeDiskUnknown`, `wipe-disk-*`, `wipe-install-target`, `wipe-boot-media`, `erase-disk-unplanned`, `erase-disk-size`, `erase-capacity-unallocated`, `erase-namespaces-hidden`, `erase-drive-unreadable`, `erase-sanitize-unsupported`, `erase-sanitize-unverifiable` |
| Wipe | `EraseFailed` | An erase began and failed, or its read-back did not match. | `wipe-failed`, `wipe-signatures-remain`, `wipe-refused-after-wipe`, `erase-failed`, `erase-readback-mismatch`, `erase-sanitize-failed`, `erase-revoked`, `erase-endpoint-silent`, `erase-time-limit` |
| Wipe | `EraseNotProven` | The wipe's evidence does not show every drive erased. | `InvalidEvidence` on a wipe |
| Burn-in | `HardwareFailedTest` | The burn-in image ran and reported a failed verdict. | A `Failed` burn-in report |
| Burn-in | `BurnInNotStarted` | The server did not start the burn-in image. | `StepFailed` from the fetch window |
| BMC reset | `ResetNotNeeded` | The BMC answered, or is not hung, so no reset was sent. | `BMCAnswered`, `BMCNotHung` |
| BMC reset | `ResetNotSent` | The reset could not be sent. | `IPMINotAllowed`, `IPMIResetNotSent`, `ResetTypeNotOffered`, `BMCBusy` |
| BMC reset | `ResetNotProven` | The reset was sent and no proof shows it took effect. | `BMCResetUnproven`, `BMCManagerUnproven` |

Customers never see wipe, burn-in or BMC reset causes.

##### Where a cause comes from

- The site names the cause in the handoff result's `cause`. A free-text
  `StepFailed` message no longer carries it. Each kind declares the causes its
  site may name, as it declares its steps.
- A failed install's evidence carries the installer's last state and code and
  the window's fate. The coordinator reads proofs 2 and 3 from them. A failed
  wipe's evidence carries the window only when it gives proof 1 or 2: the site
  never asked for a window, or the endpoint shows it closed with its
  configuration never handed out.
- A run that ended because the BMC did not answer, or answered a read of the
  System with a 5xx, names `ServerUnreachable` unless the kind named another
  cause. A 5xx to any other request, or a reply that is too large or cannot be
  decoded, is an answer, so it names nothing. While an erase the run sent to
  the BMC is not known to have ended, a worker names `Unknown`, because staff
  must not reset the BMC then. A boot override, a power on or a restart that
  got no reply still names `ServerUnreachable`: that is what ended the run, and
  its next step is the useful one. The message says that the outcome of what
  was sent is unknown, and the disk effect never rests on the cause.
- The fixed message prefix that the manager and the coordinator parse today is
  removed. Nothing reads a cause out of a message.

#### Retry and the next request

Each cause has a retry rule and a next request, and the disk effect narrows
them:

- `retry.safety` is `Safe` only when the cause allows a retry and
  `diskEffect` is `NothingSent` or `Unchanged`.
- After `MayHaveChanged` or `Written` on a failure, `retry.safety` is `Unsafe`,
  the reason says the disk may have changed, and `next` is `Reinstall`.
- A cause that needs a change first reads `AfterFix`.
- A request not offered still says why, in one sentence.

| Cause | `retry.safety` |
| --- | --- |
| `DownloadFailed`, `InstallerNotStarted`, `ConnectionLost`, `ServerPoweredOff`, `ServerBusy`, `SiteUnavailable`, `NotStartedInTime`, `ServerUnreachable`, `KeysNotApplied`, `Interrupted`, `TimedOut`, `FirstBootNotConfirmed`, `Unknown`, `Stopped` | `Safe`, or `Unsafe` after a write |
| `ImageUnavailable`, `ImageIncompatible`, `ImageTooLarge`, `NotEnoughMemory`, `ImageDefective` | `AfterFix`: the same image fails again |
| `KeysInvalid` | `AfterFix`: the same keys fail again |
| `KeysNotSupported`, `WorkloadNotAcknowledged` | `AfterFix` |
| `OvertakenByInstall` | `AfterFix`: the Machine runs another install now |
| `NameTaken` | `AfterFix`: the name is taken |
| `MachineGone`, `ServerTakenBack` | `Unsafe` |
| `ServerNotSetUp`, `BootNetworkNotReady`, `BMCNotTrusted`, `WrongServer`, `DiskNotReady`, `FirmwareNotReady` | `AfterFix`: the provider must act first |

`next` is `Retry` where the table allows a retry, `ResetBMC` after
`ServerUnreachable`, `Reinstall` after a write, `Wipe` when the server is not
shown clean, `FixServer` after `ServerNotSetUp`, `BootNetworkNotReady`,
`BMCNotTrusted`, `WrongServer`, `DiskNotReady`, `FirmwareNotReady` or
`HardwareFailedTest`, `ChooseImage` after an image cause, and `None` after
success. `next` stays coarse. The staff portal chooses its Next words from
`cause.reason` through a fixed table both portals share, so `next` needs no
staff-only values. The machine lifecycle derives the Installation's customer
next request from the same rules.

The answer is fixed when the operation ends. A new request is checked again
when it is made, and that check wins: an image withdrawn after a failure
refuses the retry then. Nothing retries automatically.

#### Writers, restarts and older sites

| Field | Only writer | Source |
| --- | --- | --- |
| Handoff result `cause`, evidence and `finalPower` | Site process | The worker's failure, the boot endpoint, the site's journal and the BMC |
| Custody `lastResult.outcome` and `finalPower` | Custody coordinator | The handoff result, the kind's cause list and the proof rules |
| Operation `status.outcome` and `finalPower` | Custody coordinator | Copied from custody in the write that ends the operation |

- **Coordinator restart.** The outcome is a function of custody's accepted
  result and the kind's tables, so a new coordinator writes the same block.
- **Site restart.** A new site process that takes over a run reports
  `Interrupted`, or the cause it can prove after it reads the boot endpoint.
  It never reports a cause it did not observe. A resumed worker with no
  `finalPower` for an ended operation reports none.
- **An older site.** A site from before this change sends no `cause` and no
  window fate. The coordinator places its reasons by the tables, reads an
  unplaced `StepFailed` as `Unknown`, and proves `Unchanged` only from what the
  evidence carries. This is the ordinary unknown-cause rule, not code kept for
  an old model.
- **Rollout order.** CRDs and the coordinator first, so the new handoff and
  custody fields are kept. Then the sites, then the manager, then the command
  line and the portals.

The coordinator records an end Event for every kind in scope, with the result
and the staff words: `Normal` for `Succeeded`, `Warning` otherwise. It is
written before the status, and it is best-effort. The coordinator logs at info
each time it records a weaker effect than the site claimed, such as an
undeclared cause or evidence without the proof it needs.

#### How the implementation differs

- **Proof 1 on the handoff.** The site sends `unsent` on its result when its
  journal holds no step of the run, and an install's evidence carries
  `window.opened`. Either proves the boot window never opened.
- **Boot pool.** The operation names no pool, so `BootNetworkNotReady` reads
  "Free a boot address in the site's boot pool".
- **Burn-in verdict.** A proven failed verdict keeps phase `Succeeded`, and
  its outcome reads `Failed` with `HardwareFailedTest`.
- **Wipe retry.** A wipe that may have changed the disk keeps its cause's
  retry: another wipe is the request that replaces it.
- **Not yet done.** Only the HTTPS install worker names its causes and
  attaches the installer status and window fate; wipe and burn-in workers
  send reasons, which the cause tables place. Disk wipe and commissioning
  still carry `powerAfter`. The Installation reads the outcome; the installer
  failure prefix stays in the operation's staff message for the disk wipe
  planner.

### Unknown outcomes

*Deferred. Not implemented.* Fault handling is removed for now, so the base
path can finish first. Today an operation whose deadline passes, whose
evidence is invalid or whose result is lost ends `Failed`. Custody is freed,
the fence rises, and the requester submits a new operation. Its
[outcome](#results) reads `Unknown` or `Interrupted`, with the disk
`MayHaveChanged` unless evidence proves otherwise. The design below is kept
for when the team returns to fault handling. It would add a phase, a hold, and
the `DeviceRecovery` kind.

The deferred design adds the phase `OutcomeUnknown`: a command may have
reached the server, and Fleet cannot prove the result. An operation would end
there when its deadline passes without a proven result, or when the site
cannot prove what the server did. The coordinator then moves it from
`activeOperation` to a `recoveryHold` in custody, which records the held
operation, its `Retry` count, and whether a `Retry` is unused. The holder
stays.

While a hold exists:

- the server cannot return to `None`;
- a held `Allocation` can still move to `Release`, and the hold moves with it;
  and
- the coordinator admits only the settling operations in this table. A newer
  power operation does not cancel a pending one that settles a hold, and other
  operations wait in `Pending` until the hold is settled.

Admitting a settling operation raises the fence, so the site stops the held
worker before it starts newer work. A `DeviceRecovery` sends nothing to the
server, but it is delivered the same way. The coordinator applies it only after
the site reports the raised fence.

| Held operation | Settled by |
| --- | --- |
| Power | A `DeviceRecovery` with `Settle` and fresh discovery evidence of the power state, or with `Retry`, then a later `DevicePowerOperation` that succeeds |
| Installation | A later `DeviceInstallation` that succeeds, or a `DeviceWipe` that succeeds after release |
| Wipe | A `DeviceRecovery` with `Retry`, then a later `DeviceWipe` that succeeds |
| Commissioning | A later `DeviceCommissioning` that succeeds |

`DeviceRecovery` decisions:

- `Settle` clears the hold. It returns a `Service` holder to `None` and leaves
  an `Allocation` or `Release` holder in place.
- `Retry` lets the held operation's requester create one settling operation.
  Fleet never retries an operation automatically. Admission accepts a `Retry`
  only for a hold whose row in the settlement table requires one, and only
  when no earlier `Retry` for that hold is unused. The `Retry` raises the
  hold's count and is used when its settling operation is admitted.
- `Retire` sets a `Service` or `Release` holder to `Retired`. Retiring from
  `Release` records how the disks were disposed of.
- `Resolve` names the holder of `Unverified` custody. See [Rebuilding
  custody](#rebuilding-custody).

An operation created after a `Retry` takes the held operation's name plus
`-retry-` and the number of `Retry` decisions for that operation.

### Write order and crash recovery

A conditional update on one object is atomic. Where one change spans two
objects, Fleet writes them in a fixed order and recovers from any crash between
them:

| Change | Order | After a crash between the writes |
| --- | --- | --- |
| Reserve quota and allocate | Quota claim, then MachineAllocation, both named from the Machine UID | The coordinator finds both by name. A claim for a deleted Machine is released. |
| Allocate a server | MachineAllocation, then custody | Creating the allocation fails if the name exists, so each Machine gets one allocation. An allocation without custody claims custody again. If another holder took the server, the coordinator deletes the allocation and selects again. No effect ran. |
| Admit or finish an operation | Custody, then operation status | Operation status is copied from custody again. |
| Deliver an operation | Custody, then site delivery | The coordinator delivers again from custody. The site ignores a fence it has already seen. |
| End a release | Custody to `None`, then MachineAllocation to `Released` | The coordinator marks the allocation `Released`. |

Fleet keeps finished operations for 30 days. Platform audit records keep the
history after that.

### Rebuilding custody

*Deferred. Not implemented.* Today missing custody is created with holder
`None` and fence zero, and it is usable at once. Admission raises the fence
above every fence a serving site reports having seen, so no fence is reused.
Custody is not rebuilt from allocations or operations, so deleting the custody
of an allocated Device frees it. The design below is kept for later. It adds a
custody `state` of `Verified` or `Unverified`.

If custody is missing for an existing Device, for example after a restore, the
coordinator creates it as `Unverified`. An `Unverified` server cannot be
allocated and admits only a `DeviceRecovery` with `Resolve`. The coordinator
rebuilds custody from:

- the Device's inventory lifecycle and `Retire` recoveries, which set
  `Retired`;
- live MachineAllocations for the Device, which set `Allocation` or `Release`.
  A rebuilt `Release` reopens every release gate, and the release controller
  verifies each again;
- operations that have not ended, even if their status still says `Pending`,
  which set a recovery hold, and set `Service` for a staff operation; and
- each site's stored fence, which sets the new fence above every fence already
  used.

The coordinator marks custody `Verified` only after every site that serves the
Device reports its fence. Custody stays `Unverified` until an operator resolves
the conflict if two sources set different holders, if two live
MachineAllocations name the Device, or if the Device UID differs from
custody's `device-uid` label. If a site is lost, an operator removes it from the
Device's sites in inventory, and the rebuild continues without it.

### Customer data

Operations carry no customer secrets and no consumer project names. The Fleet
provider copies each bootstrap payload into a sealed store in the provider
project. Only the coordinator and the federation layer can read that store.
The operation carries an opaque reference and a digest.

Federation delivers the payload to the site with the operation. Only that
operation's worker can read it, and the site deletes it when the operation
ends. Fleet treats a bootstrap payload as secret as a whole, because customers
put passwords and tokens in user data.

Staff identify the customer through the MachineAllocation, which names the
consumer project and Machine.

### Capacity status

The capacity projector derives MachineCapacity conditions:

- `Prepared` needs a succeeded commissioning under the current plan.
- `Healthy` needs current evidence from commissioning and discovery.
- `Available` also needs holder `None` and an enabled allocation policy. The
  deferred designs add `Verified` custody and no recovery hold.

### Implementation decisions

Record these decisions before implementation:

- What makes a commissioning plan qualified, and who approves it.
- Whether a second person must confirm a `DeviceRecovery`.
- Which staff roles can read MachineAllocations, and so see customer identity.
- Where each site stores its fences and journal.
Decided on 2026-12-28:

- **Words in the API or in the clients:** The API could write only cause
  codes and let each client hold the words, which brings back a list per
  client. Decided: the API writes the staff sentence, and clients show
  it as written. Translation can key on the cause code later.
- **Whether the retry answer follows later changes:** The coordinator could
  rewrite `retry` as images and servers change, but the outcome would then
  change after the end. Decided: fix the answer at the end, and let a
  new request's own check refuse a retry that no longer fits.
- **Whether `HardwareFailedTest` is always `FixServer`:** A burn-in can fail on
  a loose cable that a retry would pass. Decided: `FixServer` with no
  retry, so a person looks before the server is offered.
- **When to bring back fault handling:** Without [unknown
  outcomes](#unknown-outcomes), a server whose last result is `Unknown` or
  `Interrupted` is free for the next request. Decided: keep the outcome
  as the only record until the base path is finished, then decide whether
  `Unknown` results need a hold.

### Acceptance tests

The [implementation status][status] records which of these tests the
multi-plane runs cover. Tests that depend on the deferred designs are marked.

- Two allocators race for one server, and one wins.
- An allocator retries after a lost response and does not claim a second
  server for the same Machine.
- A staff operation names a customer allocation, and admission refuses it.
- *Deferred:* a commissioning times out, and a later commissioning settles
  the hold.
- A staff operation targets an allocated or releasing server, or a held
  server it cannot settle, and admission refuses it without sending anything.
- A worker passes its deadline, the operation ends `Failed` with outcome
  `Unknown`, custody is freed, and the fence rises so the site refuses the
  old worker's later steps.
- *Deferred:* a worker passes its deadline, the operation ends as
  `OutcomeUnknown`, and a settling operation waits until the site stops that
  worker.
- A delayed worker tries a step after a newer operation is admitted, and the
  site journal refuses it.
- Custody is deleted, and the recreated custody admits only fences above
  every fence a serving site reports.
- *Deferred:* custody is deleted and restored, and the server stays
  unallocatable until rebuilt with a higher fence.
- A Machine is deleted during installation. Release waits for the installation
  outcome or its deadline. *Deferred:* a wipe settles an installation hold.
- No staff role can read a bootstrap payload.

These outcome tests are implemented as unit tests and tests against a real
API server:

- **Each result row:** A custody result for each row of the result table gives
  that result. A reason the kind does not declare gives `Unknown`. No input
  gives `Succeeded` without accepted evidence.
- **Unknown holds nothing:** A deadline, invalid evidence and a lost result
  each end `Failed` with result `Unknown` or `Interrupted`, free custody,
  raise the fence, and read `MayHaveChanged` unless evidence proves otherwise.
- **Proof 1, boot window never opened:** A failure before `ArmingBoot` gives
  `Unchanged` and `BootWindowNeverOpened`.
- **Proof 2, configuration never taken:** A closed window with its
  configuration never handed out gives `Unchanged` and
  `InstallerConfigNeverTaken`. An unreadable window gives `MayHaveChanged`.
- **Proof 3, installer before the write:** Each before-write installer code
  gives `Unchanged`. An unknown code gives `MayHaveChanged`.
- **Written:** A `written` installer status gives `Written`, also when the
  result is `Unknown`.
- **Stale:** `Stale` gives `Interrupted` and `MayHaveChanged`.
- **Progress is not proof:** A step record that shows an early step, with
  evidence that shows a later one, gives the evidence's effect.
- **Virtual media:** A failure after the media is mounted gives
  `MayHaveChanged`.
- **Firmware booted its own disk:** Gives `InstallerNotStarted`, side
  `Server`, `Unchanged` and retry `Safe`.
- **A new site process cannot resume:** With proof 2 in the window, gives
  `Interrupted`, `Unchanged` and retry `Safe`. With an unreadable window,
  gives `MayHaveChanged`, retry `Unsafe` and `Reinstall`.
- **Cause coverage:** Every reason and installer code on main maps to one
  cause. The test fails when a reason or code is added without one.
- **Cause sides:** `ServerBusy` reads `Datum` for `OperationInProgress` and
  `Site` for `OlderWorkerRunning`. `BootNetworkNotReady` reads `Site`;
  `BMCNotTrusted`, `ServerNotSetUp`, `SiteUnavailable` and `WrongServer` read
  `Datum`. Installer code `internal` gives `Unknown`.
- **Stop sides:** A customer's stop and a `HolderChanged` stop caused by the
  customer's release read `Customer`. A staff stop and a staff reclaim read
  `Datum`. A customer cancelling their own waiting install has no side.
- **Customer words:** No cause name or customer sentence names a site, server
  serial, BMC or controller.
- **Retry narrowing:** Every failure with `MayHaveChanged` or `Written` gives
  `Unsafe` and `Reinstall`. Every `AfterFix` cause names its next request.
- **Single writer:** Only the coordinator writes operation and custody
  `outcome` and `finalPower`. Repeated reconciles write nothing, and a new
  coordinator rewrites the same outcome.
- **Older site:** A result with no `cause` and no window fate is placed by the
  tables and never proves `Unchanged` from its message.
- **Undeclared cause:** A site cause not on the kind's list gives `Unknown` and
  one info log.
- **`finalPower` is not evidence:** The coordinator copies it from the handoff
  to custody and the operation's status. It changes no phase, closes no gate,
  and a success without valid typed evidence still fails.
- **Every kind reads at its end:** Install, wipe, disk wipe, commissioning,
  BMC reset, power, restart and management session each report `finalPower`,
  a failed one after its undo, and none when the BMC does not answer.

## Production readiness review questionnaire

These controls are proposed, not implemented.

### How do operators enable or disable the feature?

Register the kinds, webhook, and IAM resources, then deploy the coordinator and
site executors. To disable it, pause admission of new requests. Running
operations, settling operations, and recoveries continue.

### Does enabling the feature change any default behavior?

No. Missing custody is created with holder `None`, and admission raises its
fence above every fence a serving site reports. The proposed outcome changes
only words and fields: an ended operation gains `outcome` and `finalPower`.

### What must operators monitor?

Operations whose outcome is `Unknown` or `Interrupted`, failures whose cause is
`Unknown`, weakened disk effects in the coordinator's info log, long-running
releases, rejected fences, and sites that stop reporting. A sudden rise in
`Unknown` causes after a site rollout points at a site that does not name
causes.

### What does the feature depend on?

Milo for project APIs, IAM, and quota. Federation to reach sites. Inventory and
BMC discovery for Device facts.

### Does the feature add API types or calls?

It adds `DeviceCustody`, five operation kinds, and one admission webhook. Each
operation phase change is one custody write and one status copy. The outcome
and `finalPower` add fields to existing results, under 1 KiB each, and no API
calls.

## Implementation history

- 2026-11-24: Proposed.
- 2026-12-28: Added the operation outcome (result, cause and side, disk effect
  and proof, retry and next) and `finalPower` on every operation result, and
  marked unknown outcomes, recovery holds and custody rebuilds deferred to
  match the implementation.
- 2026-12-29: Implemented the operation outcome, the site's cause and disk
  proofs on the handoff result, `finalPower`, and the result Events.

## Drawbacks

- Every action depends on the coordinator and the custody object.
- Five operation kinds add resources to register and grant.
- With fault handling deferred, a server whose last result is `Unknown` is
  free for the next request. Only its outcome records that the disk may have
  changed.
- The cause tables must grow with every new reason and installer code, and a
  code left out reads `Unknown` until it is added. The stricter proof rules
  keep some failures at `MayHaveChanged` that a person could judge safe.
- The allocator claims one server at a time, so it cannot claim several servers
  atomically.

## Alternatives

- **One operation kind with a `type` field:** IAM grants permissions per kind,
  not per field. A staff role that can request power could also request an
  installation.
- **Desired state per Device:** Wipes and resets are one-time actions.
  Reapplying desired state can repeat them, and recovery needs the exact
  admitted operation.
- **Private records for customer work:** Customer and staff work would keep two
  admission paths and two locks.
- **A relational ledger:** It adds a database. Fixed write order and
  deterministic names give the same guarantees without one.
- **A lock per allocation:** Staff work has no allocation.
- **Free-text causes parsed from messages:** Messages change with code, and the
  prefix parsed today already says "before writing" for codes from after the
  write. Structured causes cannot drift that way.
- **The disk effect from the step reached:** Steps are progress and can be lost
  on a restart, so they could promise an unchanged disk that was written.
- **A finer `next` for staff:** The staff portal picks its words from the cause
  through a shared table, so finer values would duplicate the cause.

## Infrastructure needed

Testing needs one provider project, two consumer projects, one site, BMC
emulators that can drop responses, stall, and rotate TLS keys, and a fake boot
endpoint that can report a closed window with its configuration never handed
out. Hardware
qualification needs reachable BMCs and a boot network.

[status]: ../../development/device-custody.md
[contract]: ../../development/https-install-contract.md
[power-pr]: https://github.com/datum-cloud/fleet/pull/173
[execution-pr]: https://github.com/datum-cloud/fleet/pull/62
[admission-pr]: https://github.com/datum-cloud/fleet/pull/60
