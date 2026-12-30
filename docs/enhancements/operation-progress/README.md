---
status: implementable
stage: alpha
---

# Operation progress

[Documentation overview](../../README.md) · [Device operations](../device-operations/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Terms](#terms)
- [What staff see](#what-staff-see)
- [Steps](#steps)
- [Each drive's erase](#each-drives-erase)
- [The kept step record](#the-kept-step-record)
- [What customers see](#what-customers-see)
- [Waiting reasons](#waiting-reasons)
- [Stall rule](#stall-rule)
- [How a report travels](#how-a-report-travels)
- [Which report counts](#which-report-counts)
- [Progress is not evidence](#progress-is-not-evidence)
- [Events and logs](#events-and-logs)
- [Restarts](#restarts)
- [Left for later](#left-for-later)
- [Implementation decisions](#implementation-decisions)
- [Test plan](#test-plan)
- [Implementation history](#implementation-history)

## Summary

While an operation runs, staff can see the step it is on, when that step
began, the step's own deadline where it has one, and when the server last
reported. The custody coordinator records a Kubernetes Event on the operation
and on its server each time the step changes and when the operation ends. The
site process logs each step.

Wipes, hardware installs and burn-ins report this. It covers every
`DeviceWipe`, a network boot or virtual media `DeviceInstallation`, and a
`DeviceCommissioning` burn-in. The staff portal shows a wipe's step and the
time since the server's last report where it showed "Wiping". For
datum-cloud/fleet#931 and datum-cloud/fleet#932, the operation also:

- keeps every step it took after it ends, so staff and History can open
  them;
- says why it waits when it was accepted but has not started, in words both
  portals share;
- reports, for a wipe, each drive's erase as well as its step.

A customer's Installation shows five steps, from Waiting for the site to
First boot, with each step's state and duration. The cloud portal shows them.
Still proposed: the staff portal reads them.

Progress is shown, never trusted. Only the checked result decides how an
operation ended. Sections below mark what is proposed.

## Motivation

A wipe can run for hours, and its deadline can be more than 10 hours away.
Before this work the wipe stayed `Admitted` from admission until it ended, the
site process logged nothing in between, and Fleet recorded no Events. Staff
could not tell a server that was erasing from one that never booted until the
deadline passed.

Installs still have that gap. An install on a real server takes 15 to 25
minutes. For all of it, staff see an admitted operation, customers see
"Installing", and `datumctl metal installations wait` prints nothing new. A
working install and one that stopped in its first minute look the same until
the deadline. In testing, customers read that the image was being installed
before anything had started. When any operation ends, its step is cleared, so
nobody can see where a failed attempt stopped or how long each part took.

### Goals

- Staff see what a running wipe, install or burn-in is doing and whether the
  server reported recently, in its status, in `kubectl describe` and in the
  portal.
- Customers see what their install is doing, and nothing of the provider's:
  no servers, site internals, addresses or software details.
- An accepted install that has not started says so, with the reason.
- A stalled operation is visible long before its deadline.
- Every attempt keeps its steps after it ends.
- Nothing in a progress report can close the Cleaning gate, count as proof of
  erasure, decide an outcome or change custody.

### Non-goals

- How an operation ended: its outcome, cause, side, disk effect and retry
  safety. [Device operations](../device-operations/README.md) covers them.
- The Machine's OS status, drive summary and erase view, which
  [Machine lifecycle](../machine-lifecycle/README.md) covers, and History
  entries, which [Machine activity](../machine-activity/README.md) covers.
- The `ServerStatus` summary. The portal reads the operation itself.
- Changing when an operation fails or how long it may take. Deadlines and the
  site's own silence limits stay as they are.
- How much of an install image is written, and one record across a release's
  attempts.

## Terms

- **Custody** is the one record per server that names the operation running on
  it and its **fence**, a number that rises with each admission.
- The **custody coordinator** admits operations and is the only writer of
  their status.
- The **courier** is the part of the custody coordinator that delivers an
  admitted operation to its site.
- The **site process** runs operations at a location. It talks to the custody
  coordinator only through the operation's **handoff**, an object on the
  federation hub whose status the site writes and Karmada copies back to the
  hub.
- The **Installation controller** writes a customer's Installation status in
  the customer's project.
- The **Cleaning gate** is the release obligation that only a wipe's verified
  final result closes.

## What staff see

A running operation's status has a `progress` block:

| Field | Meaning |
| --- | --- |
| `step` | The step the operation is on, from the list in [Steps](#steps). |
| `stepStartedAt` | When the site began the step. |
| `stepDeadline` | When the step must end by, where the step has its own limit, such as the end of the installer fetch window. |
| `lastReportAt` | When the server last reported: a boot file it fetched, or a status post from its installer. Unset until the server reports. A reading of the server's BMC does not count. |
| `reportedAt` | When the site wrote the report. Shown only; it orders nothing. |
| `series`, `sequence` | The report's place in order: when the handoff it came from was created, and its number on that handoff. Only a later place replaces the block. |
| `reportExpected` | Whether the kind's step list says the server reports in this step, and the site did not say the server is silent in it. Readers mark a stall only when it is true. |
| `stalledMessage`, `overdueMessage` | The step's fixed staff sentences for what to do next when the step is stalled and when its deadline or the operation's has passed before the result arrives, such as "Check the server's console". The kind declares them with each step: every step that expects reports stalls with "Check the server's console", and every step is overdue with "Check the site". Readers show them as written. |
| `drives` | Wipes only. Each planned drive's erase. See [Each drive's erase](#each-drives-erase). |

Every time in the block is a whole second.

The block is set only while the operation runs. Once it ends, its phase,
reason, message and evidence say how it ended, and the block is gone. The
[kept step record](#the-kept-step-record) stays.

The portal shows the step's name in place of "Wiping", with the time since the
server's last report. The tooltip gives when the step began and its deadline.
The [stall rule](#stall-rule) says when the step reads stalled.

## Steps

Each kind declares its steps. Steps that mean the same in two kinds share a
name. A step may be skipped, for example when no drive sits behind a RAID
controller, and some repeat. `DeviceWipe`, `DeviceInstallation` and
`DeviceCommissioning` declare steps; other kinds report none.

| Step | Kinds | Set when | Server reports |
| --- | --- | --- | --- |
| `Resuming` | all | A new site process takes over a run an earlier one began, and reads the boot endpoint to learn what it left. | No |
| `Inspecting` | commissioning | The site reads the server's hardware and firmware over its BMC. | No |
| `PoweringOff` | all | The site powers the server off: before the boot, after a wipe's erase, and after a burn-in's verdict. | No |
| `ArmingBoot` | all | The site opens the boot window or mounts the media, prepares the firmware and arms the server's one-time boot. | No |
| `PoweringOn` | all | The site powers the server on into the installer, eraser or burn-in image. | No |
| `AwaitingInstaller` | all | The site waits for the server to fetch what it boots. The step deadline is the end of the fetch window. | No |
| `InstallerRunning` | install, wipe | The boot endpoint shows the installer's configuration was fetched, and the installer has not begun erasing or writing. | Yes |
| `BMCErasing` | wipe | The site sends the BMC an erase for a drive behind a RAID controller, while the installer waits. | No |
| `Erasing` | wipe | The site authorized the erase, and some drive is not yet fully written. | Yes |
| `Verifying` | wipe | The installer reports every drive fully written and is reading them back. | Yes |
| `WritingImage` | install | The installer posted `started`, and has not begun the first-boot data. | Yes |
| `WritingBootData` | install | The installer is writing and checking the first-boot data. | Yes |
| `RestartingToDisk` | install | The installer reported the disk written. The site restores the boot order and powers the server on from the disk. | No |
| `AwaitingFirstBoot` | install | The site waits for the installed OS's first-boot report. The step deadline is the end of the report window. | No |
| `BurningIn` | commissioning | The burn-in image runs its workload. | Yes |
| `CheckingEvidence` | all | The site checks the result and the server's identity, and closes the boot window before it reports the result. | No |
| `Undoing` | all | The run failed, and the site closes the window, clears the boot override and powers the server off or returns its power. Staff read it as "Stopping". | No |

`Erasing` and `Verifying` are read from the installer's byte counts across all
drives.

A virtual media install has no `InstallerRunning` or `WritingBootData`. Its
installer posts nothing, so the site reports `WritingImage` from the power on
into the media until the server powers off. The site says the server is
silent in that step, and the custody coordinator clears `reportExpected` for
it, so the step does not stall.

On a network boot install the site sets `WritingBootData` only when the
installer's post says it began that part; otherwise the run stays in
`WritingImage` until the disk is written.

The custody coordinator drops a report whose step is not on the list for the
operation's kind.

## Each drive's erase

A wipe's `progress` gains one entry for each planned drive. The
installer already posts each drive's written and read-back byte counts to the
boot endpoint, and the site already reads them to set `Erasing` and
`Verifying`. This copies them to status.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceWipe
metadata:
  name: release-web-1
status:
  phase: Admitted
  progress:
    step: Erasing
    stepStartedAt: "2026-12-28T15:02:11Z"
    lastReportAt: "2026-12-28T15:30:02Z"
    reportedAt: "2026-12-28T15:30:05Z"
    series: "2026-12-28T15:00:30Z"
    sequence: 41
    reportExpected: true
    # One entry per planned drive, keyed by the plan's name, never by serial.
    drives:
      - name: disk-0
        state: Complete
        method: BlockErase
        erasedPercent: 100
        verifiedPercent: 100
        startedAt: "2026-12-28T15:02:11Z"
        completedAt: "2026-12-28T15:14:40Z"
      - name: disk-1
        state: Erasing
        method: Overwrite
        erasedPercent: 42
        verifiedPercent: 0
        startedAt: "2026-12-28T15:02:11Z"
      - name: disk-2
        state: Waiting
        method: Overwrite
        erasedPercent: 0
        verifiedPercent: 0
```

| `state` | Set when |
| --- | --- |
| `Waiting` | Planned, nothing written yet. |
| `Erasing` | Some bytes written, or the BMC's erase task runs. |
| `Verifying` | Every byte written, read-back running. |
| `Complete` | Every byte written and read back, or the BMC's erase task done. |

Rules:

- The site reads each drive's byte counts from the installer's posts, and a
  drive behind a RAID controller from the BMC's erase task, in reads it
  already makes. It writes the report when a drive changes state, and
  otherwise at most once a minute. A wipe plans at most 16 installer drives,
  so the report stays small.
- The custody coordinator is the only writer, from the handoff report, under
  [Which report counts](#which-report-counts).
- An entry whose name is not in the plan is dropped. So is an entry whose
  state goes back within one fence. A dropped entry is logged and counted.
- `method` is as the plan names it, `Overwrite` or `BlockErase`, and is for
  staff only. `verifiedPercent` is of the bytes the drive's check reads back.
- Times are the site's clock in whole seconds, within a minute of the event.
- The entries clear with the rest of the block when the wipe ends. They never
  enter custody or evidence. `Complete` is progress, never proof.

`progress.drives` is shared with the staff portal design. The Machine's erase
view during a release is built from it; see
[Machine lifecycle](../machine-lifecycle/README.md).

## The kept step record

Each operation that declares steps keeps every step it took in
`status.steps`, which stays after the operation ends.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  name: alloc-7-install-3f9a1c2b4d5e
status:
  phase: Admitted
  fence: 41
  admittedAt: "2026-12-24T14:24:12Z"
  deadline: "2026-12-24T14:54:12Z"
  progress:
    step: WritingImage
    stepStartedAt: "2026-12-24T14:31:05Z"
    lastReportAt: "2026-12-24T14:36:40Z"
    reportedAt: "2026-12-24T14:36:41Z"
    series: "2026-12-24T14:24:12Z"
    sequence: 9
    reportExpected: true
  # The custody coordinator merges the site's step list into it and never
  # removes or reorders an entry.
  steps:
    - {step: PoweringOff, startedAt: "2026-12-24T14:24:20Z", endedAt: "2026-12-24T14:24:51Z", state: Done}
    - {step: ArmingBoot, startedAt: "2026-12-24T14:24:51Z", endedAt: "2026-12-24T14:26:02Z", state: Done}
    - {step: PoweringOn, startedAt: "2026-12-24T14:26:02Z", endedAt: "2026-12-24T14:26:15Z", state: Done}
    - {step: AwaitingInstaller, startedAt: "2026-12-24T14:26:15Z", endedAt: "2026-12-24T14:30:48Z", state: Done}
    - {step: InstallerRunning, startedAt: "2026-12-24T14:30:48Z", endedAt: "2026-12-24T14:31:05Z", state: Done}
    - {step: WritingImage, startedAt: "2026-12-24T14:31:05Z", state: Running}
  # Entries dropped to keep the bound.
  omittedSteps: 0
```

A failed install keeps its record. Here the server never fetched the
installer, and the site cleaned up:

```yaml
status:
  phase: Failed
  fence: 52
  admittedAt: "2026-12-24T09:02:10Z"
  finishedAt: "2026-12-24T09:24:40Z"
  steps:
    - {step: PoweringOff, startedAt: "2026-12-24T09:02:18Z", endedAt: "2026-12-24T09:02:44Z", state: Done}
    - {step: ArmingBoot, startedAt: "2026-12-24T09:02:44Z", endedAt: "2026-12-24T09:03:50Z", state: Done}
    - {step: PoweringOn, startedAt: "2026-12-24T09:03:50Z", endedAt: "2026-12-24T09:04:02Z", state: Done}
    - {step: AwaitingInstaller, startedAt: "2026-12-24T09:04:02Z", endedAt: "2026-12-24T09:24:02Z", state: Failed}
    - {step: Undoing, startedAt: "2026-12-24T09:24:02Z", endedAt: "2026-12-24T09:24:40Z", state: Failed}
  omittedSteps: 0
  outcome:
    stoppedAt: AwaitingInstaller
```

Rules:

- The custody coordinator is the only writer of `steps` and `omittedSteps`.
  Custody holds neither.
- An entry is `{step, startedAt, endedAt, state}`. `step` is one the kind
  declares, and every time is a whole second. The entry carries no fence: the
  operation's status names the fence it runs at.
- `state` is `Running`, `Done`, `Failed`, `Skipped`, `Cancelled` or
  `Unknown`. `Skipped` marks a declared step the run passed over, such as one
  a delivery method does not use.
- An entry is identified by its step and its start. A merge adds the entries
  it lacks.
- When a later entry begins, the one before ends `Done`. The entry before an
  `Undoing` ends `Failed`.
- When the operation ends, the open entry ends at the finish time: `Done` on
  success, `Failed` on a site failure, `Cancelled` on a cancel, and `Unknown`
  on a failure without a site result, such as the deadline.
- A new admission, such as after custody was lost, closes the open entry
  `Unknown` and continues the record.
- An operation that ends before any step was copied, or was never admitted,
  has no entries.
- At most 32 entries: the first and the latest 31. Each is under 150 bytes as
  JSON, so the record adds at most about 5 KiB.
- The step the operation stopped at is `outcome.stoppedAt`, which
  [Device operations](../device-operations/README.md) defines and writes in
  the same ending write: the last entry before any `Undoing`. This design adds
  no field for it.
- `Done` says the site moved on. It never means the step's work happened.

The record lives on the operation's status in the provider project, for as
long as the operation. Fleet deletes no operation today. No new object or
store is added. If the handoff and the status are both lost, the record is
lost; it proves nothing.

## What customers see

Implemented. The Installation controller copies the install operation's steps to
the Installation as five customer steps. The block appears at admission and
stays until the customer deletes the Installation.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: web-1-debian-12
status:
  phase: Installing
  # It names no staff step, fence, site or server.
  progress:
    steps:
      - {name: WaitingForSite, state: Done, startedAt: "2026-12-24T14:24:12Z", endedAt: "2026-12-24T14:24:20Z"}
      - {name: PreparingServer, state: Done, startedAt: "2026-12-24T14:24:20Z", endedAt: "2026-12-24T14:26:15Z"}
      - {name: StartingInstaller, state: Done, startedAt: "2026-12-24T14:26:15Z", endedAt: "2026-12-24T14:31:05Z"}
      - {name: WritingDisk, state: Running, startedAt: "2026-12-24T14:31:05Z"}
      - {name: FirstBoot, state: Pending}
    # When the server last reported. Unset until it reports, and after the
    # install ends.
    lastReportAt: "2026-12-24T14:36:40Z"
    reportExpected: true
    # When the current step must end by, where it has its own limit.
    stepDeadline: null
    # When the whole install must end by.
    deadline: "2026-12-24T14:54:12Z"
  conditions:
    - type: Ready
      status: "False"
      reason: Installing
      message: "The server is installing the image."
```

| Customer step | Staff steps |
| --- | --- |
| Waiting for the site | None. It runs from admission to the site's first step. |
| Preparing the server | `PoweringOff`, `ArmingBoot`, `PoweringOn` |
| Starting the installer | `AwaitingInstaller`, `InstallerRunning` |
| Writing the disk | `WritingImage`, `WritingBootData` |
| First boot | `RestartingToDisk`, `AwaitingFirstBoot`, `CheckingEvidence` |

This table is the one mapping between the two records. Staff see the finer
steps under the same five headings.

- `Resuming` stays in the customer step the run was in, or Preparing the
  server if no step was copied.
- `Undoing` stays in the customer step that failed, which reads `Stopping`
  until the operation ends.
- The step holding the open staff entry is `Running`. Earlier steps are
  `Done`, or `Skipped` if the run never entered them, such as Starting the
  installer under virtual media. Later steps are `Pending`.
- At the end, the step holding `outcome.stoppedAt` takes that entry's end
  state: `Done`, `Failed`, `Cancelled` or `Unknown`.
- `steps[].state` is `Pending`, `Running`, `Stopping`, `Done`, `Skipped`,
  `Failed`, `Cancelled` or `Unknown`.
- `startedAt` is the start of the first staff step mapped into the customer
  step. `endedAt` is the start of the next customer step, or the end of the
  install. Waiting for the site starts at admission.
- `steps` always holds the five customer steps in order once the install is
  admitted. A never-admitted Installation has no block, so a refused install
  never shows as started.
- The Installation's own `outcome.stoppedAt` names the customer step that
  holds the operation's `outcome.stoppedAt`. An admitted install that ends
  before any staff step stops at `WaitingForSite`.
- The Installation controller is the only writer. It writes only when the
  copy changes, which a running install does at most about once a minute. The
  copy is a function of the operation's status, so two reconciles write the
  same block, and a conflict is retried.

Burn-ins run only on servers no customer holds, so they have no customer
mapping.

`datumctl metal installations wait` prints each customer step as it starts,
and the waiting reason while the install waits; see
[Installing an OS with the Bare Metal CLI](../metal-cli-os-installation/README.md#follow-progress).
The cloud portal draws the checklist from the Installation's `progress`, and
an earlier attempt's steps from that attempt's Installation.

## Waiting reasons

An install waits before admission, while its operation is `Pending`
or does not exist yet, and after admission, in Waiting for the site. One
closed set covers both, so both portals name a wait the same way.

The sequence shows how a waiting install reads before admission, after
admission, and once the first step clears the wait.

![Before admission the Installation has only a waiting reason; at admission the steps appear, and the first step report clears the wait](diagrams/install-waiting.svg)

The custody coordinator sets the operation's `waiting`:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  name: alloc-11-install-1a2b3c4d5e6f
status:
  phase: Pending
  waiting:
    reason: ServerBusy
    since: "2026-12-24T11:40:00Z"
  conditions:
    - type: Waiting
      status: "True"
      reason: OperationInProgress
      lastTransitionTime: "2026-12-24T11:40:00Z"
```

- `waiting` holds `reason`, from the set below, and `since`, when the
  operation began waiting for that reason. A new reason resets `since`.
- It is set while the operation is `Pending`, or admitted with no copied
  step. It clears in the write that copies the first step, and in the write
  that ends the operation. The `Waiting` condition keeps the custody
  coordinator's own reason for staff, such as `DeviceUnplaced`, and its
  message.
- The Installation controller copies the reason to the Installation's
  `Ready` condition with its fixed message, and sets reasons from the same
  set before the operation exists. `AwaitingAdmission`, `InstallationAdmitted`
  and `InstallationDelayed` are removed.
- No customer message quotes an operation message, which can name servers,
  sites or addresses.

| Reason | Customer message | Set when |
| --- | --- | --- |
| `PredecessorInstalling` | "Waiting for the install before it to finish." | Another Installation of the Machine has not ended. Installation only. |
| `ServerBusy` | "Waiting for earlier work on this server to finish." | `OperationInProgress` on the operation. A busy boot port or a full set of boot claims before the operation exists. |
| `ServerCheck` | "Datum is checking the server before the install starts." | `DiscoveryNotCurrent`, unread storage, or a server or other installs not yet shown clean, before admission. After admission, the courier's repeated check before handing a customer install to the site could not decide. |
| `SiteUnavailable` | "The server's site isn't ready yet. Datum keeps trying." | `DeviceUnplaced`, or a site that has not reported its delivery methods. After admission, delivery has failed for a minute or more, or the site is not configured. |
| `AddressUnavailable` | "Waiting for the network address the install needs." | No boot address yet, or no way to give the server the address an install needs. |
| `WaitingForSite` | "Waiting for the site to start the install." | Admitted, and the site has taken no step. The default after admission. |
| `Delayed` | "Datum couldn't start the install yet. It keeps trying." | Any other wait, such as a failed read or an unanswered question to the site. |

The courier keeps the first failed delivery's time in memory, so one failed
pass changes nothing, and a restarted courier counts the minute again. It
decides a reason, never a phase, and writes only a change of reason. An
install the custody coordinator refuses ends and does not wait;
[Device operations](../device-operations/README.md) words it.

The waiting set is shared with the staff portal design.

## Stall rule

Today the portal marks a wipe stalled in `InstallerRunning`, `Erasing` and
`Verifying` when the last report, or the step's start while there is none, is
more than 10 minutes old. In those steps the installer must post within 5
minutes of its last accepted post, or it stops writing. The site writes the
server's report time at most once a minute. A time held back by that limit is
written at the site's first read of the server after the minute, and the copy
reaches the status within seconds after that. Other steps are never marked
stalled, because the server is not expected to report in them.

Decided on 2026-12-28: readers mark the current step stalled when `reportExpected` is true
and the later of `lastReportAt` and the step's start is more than 10 minutes
ago. The portals and the command line apply it, and the wipe view moves to it.
Counting from the later time keeps a report from an earlier step from
stalling the next one at once. The status carries `reportExpected` and both
messages. The cloud portal applies the rule; the staff portal and the command
line moving to it is proposed.
Status stores no stalled flag, and a stall
changes nothing in the run. A stalled step shows `stalledMessage`, and a step
past its deadline shows `overdueMessage`, until the result replaces them with
the outcome's `nextMessage`.

For the rule to hold, the server reports more often than every 10 minutes in
each step that expects reports:

- The network boot installer reposts `started` every minute while it runs,
  as the burn-in image posts `running`. Once it begins the first-boot data,
  the post says so. The boot endpoint accepts a repeated `started` and
  records the last post's time, as it does for burn-ins and erases.
- A fetched boot file counts, at the time the site first sees it.
- The site writes the server's report time at most once a minute.

A server that posts every minute reaches status at most about two minutes
late. Steps that expect no reports never stall; they show their step deadline
where they have one. A site process that stops writing leaves the last report
time growing older, so a stall still shows.

## How a report travels

The report uses the handoff, the path an operation's result already takes. No
new connection, endpoint or polling loop is added.

The sequence shows a step travelling from the server to the customer's
Installation, and the result ending it.

![The site writes step reports on the handoff, the custody coordinator merges them into the operation, and the Installation controller copies five customer steps](diagrams/install-step-report.svg)

1. The worker tells the site process when its step changes, and when it reads
   a new report from the server during its existing reads of the boot
   endpoint. Reading the media service's reports is proposed.
2. The site process writes the report on the operation's handoff status,
   under its own field. It is a separate field from the `Dispatched` and
   `Verifying` progress results that some kinds report, and from the final
   result. The site writes when the step changes, and at most once a minute
   when only the server's last report time moves. Each write that changes the
   report takes the next number after the last one the handoff records. The
   handoff keeps that last number in a field of its own, which every later
   status write carries forward, with or without a report. The write is
   conditional on the handoff not having changed since it was read, so two
   site processes cannot give two reports one number. Once the site holds the
   operation's result, it writes no more reports.
3. The report also carries `steps`, every step this site process
   began for the run, with each start, under the record's bound. That list
   keeps a step that began and ended between two custody coordinator reads.
   When the site holds the result, it writes the result and the final list in
   one handoff status write.
4. Karmada copies the handoff status to the hub.
5. The custody coordinator reads the report in the pass that already collects
   results, from the same list of the site's open handoffs, and copies it to
   the operation's status after it records the results. It merges `steps`
   into the record. A final list read beside the result is merged in a status
   write just before the one that ends the operation, and the ending write
   closes the open entry. An ended status is final, so a later list is
   dropped.
6. The Installation controller copies the install operation's status
   to the Installation.

| Field | Writer | Source |
| --- | --- | --- |
| Handoff step report and step list | Site process | The worker's steps and the server's reports |
| Operation `progress`, `steps`, `omittedSteps`, `waiting` | Custody coordinator | The handoff, and the courier's delivery outcome |
| Operation `outcome.stoppedAt` | Custody coordinator | [Device operations](../device-operations/README.md) |
| Installation `progress`, `outcome.stoppedAt`, waiting `Ready` reason | Installation controller | The install operation's status, and its own waits before the operation exists |

The custody coordinator stays the only writer of operation status, and the
site the only writer of handoff status. Custody is not written. Every other
status field is copied from custody; progress and the step record are the
fields whose only source is the handoff. If both the handoff and the status
are lost, the progress is lost with them. That is acceptable because progress
proves nothing.

When the custody coordinator rewrites a running operation's status from
custody, it keeps the progress block it holds. Only an accepted report changes
the block, and only a new fence or the end of the operation clears it, so the
block does not flap. A fence is new when the operation is admitted again, such
as after its custody was lost, or when it is stopped. The write that copies the
new fence, or the stop, to the status clears the block, and the status then
shows no step until that fence's first report. A stop does not change the
admission's fence, time or deadline in the status, because the run did not
start again.

The portal reads custody and the operation's status apart. It shows a step
only when the status's fence is the one custody names.

## Which report counts

The custody coordinator copies a report only when all of these hold:

- Custody's active operation is the report's operation, at the fence the
  report names.
- The report comes from the site the operation was admitted at.
- Its step is on the kind's list.
- Its place in order is later than the one the status holds: a later series,
  or the same series and a higher sequence. An equal place is a duplicate and
  changes nothing; an earlier one is stale. A handoff that is recreated starts
  a later series, so its reports are not dropped as stale. Only a report from
  the same fence is compared: a new fence's first report always counts.

A report for an older fence is dropped with its step list and drive entries. A
server's last report time later than the site's write time is set to the
write time, because the two come from different clocks. A dropped report does
not fail the operation; the custody coordinator logs it and counts it in a
metric.

## Progress is not evidence

- A report and the step record never enter custody, so they cannot change the
  phase, the fence, the Cleaning gate or any proof custody keeps.
- A report is not result evidence. Only the final result's evidence, checked by
  the kind's own rules, proves erasure or an install.
- No step means the operation succeeded. `Verifying` and `CheckingEvidence`
  say only what the site is doing. A drive's `Complete` proves nothing about
  that drive.
- `outcome.stoppedAt` reports where the run was, not what it did. An install
  that stopped before `WritingImage` has not proven the disk unchanged, since
  a step can be lost when a site process restarts. The disk effect comes from
  the result's evidence.
- Uncertain endings stay `Unknown`. An install that reached its deadline
  never shows a step `Done` that it did not leave.

## Events and logs

The custody coordinator records a `Normal` Event on the operation and on its
Device when it copies a report with a new step, and one when it accepts the
site's final result: `Normal` for `Succeeded`, `Warning` for `Failed` or
`Cancelled`. An operation ended before a site ran it, such as one refused at
admission, has no end Event. It writes the Event before the status. Wipes,
installs and burn-ins record step Events.

Events are best-effort:

- A step that begins and ends between two reads of the handoff has no Event.
- An Event that cannot be written is logged and does not hold back the status.
  It is not retried.
- An Event's name is derived from the operation, its fence, the step and when
  the step began, so a retry or a restarted custody coordinator does not
  record one twice while the first is kept, and a step taken twice, such as
  `PoweringOff`, has two.

Events land in the provider project, and the custody coordinator needs
permission to create Events there. No Event lands in a customer's project;
[Machine activity](../machine-activity/README.md) owns customer entries.

The site process logs each step change at info level with the Device, the
operation, its fence and the step's deadline. The custody coordinator logs
each change of waiting reason with the operation and its fence. Metrics count
merged step entries, dropped step reports and dropped drive entries by kind.

## Restarts

- A site process keeps reports in memory. A new process writes the handoff
  status without a report until its worker reports `Resuming`. A handoff with
  no report never clears the status, which keeps the last copied report while
  its last report time grows older. The new process numbers its reports after
  the last number the handoff records.
- A new site process starts with an empty step list. The custody
  coordinator keeps what it merged, so only a step that began and ended while
  no process wrote is lost.
- A new custody coordinator reads the report from the handoff again and drops
  it as a duplicate. It finds every step entry held and writes nothing.
- A report for an earlier admission names an older fence and is dropped.

## Left for later

These remain in datum-cloud/fleet#877 or #931:

- A timeline of a release's or a recovery's attempts.
- Reports from the simulator, the local VM site, virtual media wipes, the
  lab network boot install and the interim site API that the standalone
  smoke uses. Those operations show no progress block, and an admitted one
  reads `WaitingForSite` until it ends.
- The virtual media installer's `started` post to the media service.
- The customer steps on the Installation, its waiting reason, and the
  portals and command line reading the new fields.
- Progress in the `ServerStatus` summary.
- How much of an install image is written.
- Technical reasons in the customer view.

## Implementation decisions

Decided on 2026-12-28:

- **First boot reports:** The installed OS reports once, after firmware and
  the OS boot; power-on self test alone can take minutes on a large server.
  Decided: `AwaitingFirstBoot` expects no reports and shows the report
  window's end. Revisit with lab timings.
- **Virtual media reports:** The virtual media installer posts nothing, so
  `WritingImage` cannot stall there. Decided: post `started` every
  minute to the media service under the network boot contract, and record the
  time there. Until then the site says the server is silent in that step.
- **Test sites:** The simulator, the local VM site and the interim site API
  report no steps, so their installs stay in Waiting for the site.
  Decided: report the customer-mapped steps they can tell, so the
  standalone smoke covers the customer view.
- **Rollout:** A site that reports steps to a custody coordinator that does
  not declare them has its reports dropped, as for any undeclared step.
  Readers of the removed Installation reasons change in the same release as
  the new waiting set. Test a rollout and a rollback in the middle of an
  install.

## Test plan

These tests cover the implemented wipe progress:

- Ordering: reports applied out of order leave the highest sequence in status.
- Duplicates and stale reports: a duplicate changes nothing and records no
  second Event. A report for an older fence, another operation or another site
  is dropped.
- A new fence: the status drops the earlier fence's step, a late report does not
  bring it back, and the new fence's first report is taken. The portal shows no
  step from a fence custody has left.
- No flapping: reconciles with no new report leave the status unchanged and
  write nothing.
- Progress is not evidence: a report changes no custody field, and a success
  without valid evidence still fails.
- Site restart: the status keeps the last report until the new process reports,
  a write with no report keeps the handoff's last number, and the new process
  numbers its reports after it.
- A recreated handoff: its reports, numbered from 1, replace the status's.
- A repeated step records a second Event.
- The worker reports each step of a hardware wipe in order, and the site writes
  them to the handoff.
- The portal shows the step and the time since the last report, and marks a
  stall only in the installer's steps, after 10 minutes.

These cover installs, burn-ins, the step record, waiting and drives:

- Each declared list matches the step enum in the operation definitions, and
  only kinds that declare steps carry the record.
- The network boot install, the virtual media install and the burn-in each
  report their steps in order, only declared ones; a failed install reports
  `Undoing` last; the virtual media `WritingImage` says the server is silent.
- The site keeps every step it began, the first and the latest 31, and
  writes the final list beside the result; the hub reads it only beside a
  result for the same fence.
- Merging keeps entries ordered and unique, ends each at the next start,
  ends the one before `Undoing` `Failed`, and keeps the first and the latest
  31. A success, a site failure, a cancel and a deadline end the open entry
  `Done`, `Failed`, `Cancelled` and `Unknown`.
- An admitted operation waits `WaitingForSite` until its first step; a
  minute of failed deliveries reads `SiteUnavailable`; every pending reason
  maps into the shared set.
- Drive entries leave out unplanned drives and states that go back, and
  write at once on a change of state.
- The installer posts `started` on every beat while it writes.

### Proposed acceptance tests

None of these exist yet. Run them through the custody coordinator, a site
process and the Installation controller, with a network boot install, a
virtual media install, a burn-in and a hardware wipe. Restart each component,
reorder and repeat handoff reads, and lose reads between steps.

- **Every staff step of a network boot and a virtual media install:** Each
  lands in its customer step. `Resuming` and `Undoing` stay in the step
  before them. A customer step the run never entered reads `Skipped`.
- **Reports applied out of order, repeated, or read again after a custody
  coordinator restart:** The record is the same, and a repeated read writes
  nothing.
- **A step begins and ends between two custody coordinator reads:** The
  site's step list keeps it in the record.
- **More than 32 steps:** The record keeps the first entry and the latest 31,
  and counts the rest in `omittedSteps`.
- **A run succeeds, fails at the site, reaches its deadline, or is
  cancelled:** The open entry ends `Done`, `Failed`, `Unknown` or
  `Cancelled`. `outcome.stoppedAt` is the entry before `Undoing`.
- **The final step list arrives with the result, or after it:** With it, the
  list lands in the ending write. After it, nothing changes.
- **Custody is lost and the operation is admitted at a new fence:** The open
  entry closes `Unknown`, the record continues, and the old fence's late
  reports are dropped.
- **A report or record claims a step the result contradicts:** No custody
  field changes, and a success without valid evidence still fails.
- **A site process restarts mid-run:** The new process reports `Resuming`,
  and the record keeps every entry merged before the restart.
- **Each pending reason on the operation, and each wait before the operation
  exists:** The Installation reads the matching reason and its fixed message.
- **An admitted install with no step:** It reads `WaitingForSite`. One failed
  delivery pass leaves the reason unchanged; a minute of failures reads
  `SiteUnavailable`. The first copied step clears `waiting`.
- **A refused install:** The Installation has no `progress` block.
- **The customer block:** It names no staff step, fence, site, server or
  address, and stays after the install ends.
- **A server posting every minute, and one that stops:** The portal and the
  command line never mark the first stalled, and mark the second after 10
  minutes only in a step with `reportExpected` true.
- **A step that expects no reports runs past 10 minutes:** It is not marked
  stalled and shows its step deadline.
- **Installer posts with rising byte counts:** A wipe drive moves from
  `Waiting` through `Erasing` and `Verifying` to `Complete`, with `startedAt`
  and `completedAt` set once.
- **A drive behind a RAID controller:** Its entry follows the BMC's erase
  task.
- **Drive entries out of order, going back within a fence, or naming an
  unplanned drive:** The highest sequence is kept; the others are dropped and
  counted.
- **A wipe that fails after some drives read `Complete`:** The Cleaning gate
  stays open.

## Implementation history

- 2026-12-28: Added install and burn-in steps, the kept step record, the
  customer steps on the Installation, waiting reasons, the reports-expected
  stall rule and each drive's erase progress, all proposed.
- 2026-12-29: Implemented install and burn-in steps, the kept step record,
  waiting reasons on the operation, the reports-expected fields, each drive's
  erase progress and the installer's repeated `started`. The customer block
  stays proposed.
- 2026-12-29: Implemented the customer block: the five customer steps on the
  Installation, `outcome.stoppedAt`, and the waiting reasons on its `Ready`
  condition. The portals reading them remains proposed.
- 2026-12-30: The cloud portal shows the customer steps, the waiting reasons
  and each drive's erase. The staff portal reading them remains proposed.
