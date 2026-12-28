---
status: implementable
stage: alpha
---

# Progress of a running wipe

[Documentation overview](../../README.md) · [Device operations](../device-operations/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Terms](#terms)
- [What staff see](#what-staff-see)
- [Steps](#steps)
- [How a report travels](#how-a-report-travels)
- [Which report counts](#which-report-counts)
- [Progress is not evidence](#progress-is-not-evidence)
- [Events and logs](#events-and-logs)
- [Restarts](#restarts)
- [Left for later](#left-for-later)
- [Test plan](#test-plan)

## Summary

While a wipe runs, staff can see the step it is on, when that step began, the
step's own deadline where it has one, and when the server last reported. Fleet
records a Kubernetes Event on the wipe and on its server each time the step
changes and when the wipe ends. The site process logs each step. The staff
portal shows the step and the time since the server's last report where it now
shows "Wiping".

This covers every `DeviceWipe`: a release's, a recovery's and one that a
`DeviceWipeRequest` makes. The status block is not specific to wipes, so
installs and burn-ins can report the same way later.

## Motivation

A wipe can run for hours, and its deadline can be more than 10 hours away.
Today the wipe stays `Admitted` from admission until it ends, the site process
logs nothing in between, and Fleet records no Events. Staff cannot tell a
server that is erasing from one that never booted until the deadline passes.

### Goals

- Staff see what a running wipe is doing and whether the server reported
  recently, in the wipe's status, in `kubectl describe` and in the portal.
- A stalled wipe is visible long before its deadline.
- Nothing in a progress report can close the Cleaning gate, count as proof of
  erasure, or change custody.

### Non-goals

- Progress for each drive, and a timeline of a release's attempts.
- Progress for installs and burn-ins (datum-cloud/fleet#931).
- The `ServerStatus` summary. The portal reads the wipe itself.
- Changing when a wipe fails. The deadline and the site's own silence limits
  stay as they are.

## Terms

- **Custody** is the one record per server that names the operation running on
  it and its **fence**, a number that rises with each admission.
- The **coordinator** admits operations and is the only writer of their status.
- The **site process** runs operations at a location. It talks to the
  coordinator only through the operation's **handoff**, an object on the
  federation hub whose status the site writes and Karmada copies back to the
  hub.
- The **Cleaning gate** is the release obligation that only a wipe's verified
  final result closes.

## What staff see

A running wipe's status gains a `progress` block:

| Field | Meaning |
| --- | --- |
| `step` | The step the wipe is on, from the list below. |
| `stepStartedAt` | When the site began the step. |
| `stepDeadline` | When the step must end by, where the step has its own limit. Only `AwaitingInstaller` has one: the end of the installer fetch window. |
| `lastReportAt` | When the server last reported: a boot file it fetched, or a status post from its installer. Unset until the server reports. A reading of the server's BMC does not count. |
| `reportedAt` | When the site wrote the report. Shown only; it orders nothing. |
| `series`, `sequence` | The report's place in order: when the handoff it came from was created, and its number on that handoff. Only a later place replaces the block. |

Every time in the block is a whole second.

The block is set only while the wipe runs. Once the wipe ends, its phase,
reason, message and evidence say how it ended, and the block is gone.

The portal shows the step's name in place of "Wiping", with the time since the
server's last report. The tooltip gives when the step began and its deadline.
In `InstallerRunning`, `Erasing` and `Verifying` the installer must post within
5 minutes of its last accepted post, or it stops writing. The site writes the
server's report time at most once a minute. A time held back by that limit is
written at the site's first read of the server after the minute, and the copy
reaches the status within seconds after that. So the portal marks the wipe stalled when the last
report, or the step's start while there is none, is more than 10 minutes old.
Other steps are never marked stalled, because the server is not expected to
report in them.

## Steps

A wipe reports these steps. A step may be skipped, for example when no drive
sits behind a RAID controller.

| Step | Set when |
| --- | --- |
| `Resuming` | A new site process takes over a wipe an earlier one began, and reads the boot endpoint to learn what it left. |
| `PoweringOff` | The site powers the server off: before the boot, and again after the erase. |
| `ArmingBoot` | The site opens the boot window, prepares the firmware and arms the server's network boot. |
| `PoweringOn` | The site powers the server on into the installer. |
| `AwaitingInstaller` | The site waits for the server to fetch the installer. The step deadline is the end of the fetch window. |
| `InstallerRunning` | The boot endpoint shows the installer's configuration was fetched, and the installer has not begun erasing. |
| `BMCErasing` | The site sends the BMC an erase for a drive behind a RAID controller, while the installer waits. |
| `Erasing` | The site authorized the erase, and some drive is not yet fully written. |
| `Verifying` | The installer reports every drive fully written and is reading them back. |
| `CheckingEvidence` | The site checks the server's identity and closes the boot window before it reports the result. |
| `Undoing` | The wipe failed, and the site is closing the window and powering the server off. |

`Erasing` and `Verifying` are read from the installer's byte counts across all
drives. The counts for each drive are not shown in this slice.

The coordinator drops a report whose step is not on the list for the
operation's kind.

## How a report travels

The report uses the handoff, the path a wipe's result already takes. No new
connection, endpoint or polling loop is added.

1. The worker tells the site process when its step changes, and when it reads
   a new report from the server during its existing reads of the boot endpoint.
2. The site process writes the report on the wipe's handoff status, under its
   own field. It is a separate field from the `Dispatched` and `Verifying`
   progress results that some kinds report, and from the final result. The
   site writes when the step changes, and at most once a minute when only the
   server's last report time moves. Each write that changes the report takes
   the next number after the last one the handoff records. The handoff keeps
   that last number in a field of its own, which every later status write
   carries forward, with or without a report. The write is conditional on the
   handoff not having changed since it was read, so two site processes cannot
   give two reports one number. Once the site holds the wipe's result, it
   writes no more reports.
3. Karmada copies the handoff status to the hub.
4. The coordinator reads the report in the pass that already collects
   results, from the same list of the site's open handoffs, and copies it to
   the wipe's status after it records the results.

The coordinator stays the only writer of operation status, and the site the
only writer of handoff status. Custody is not written. Every other status field
is copied from custody; progress is the one field whose only source is the
handoff. If both the handoff and the status are lost, the progress is lost
with them. That is acceptable because progress proves nothing.

When the coordinator rewrites a running wipe's status from custody, it keeps
the progress block it holds. Only an accepted report changes the block, and
only a new fence or the end of the wipe clears it, so the block does not flap.
A fence is new when the operation is admitted again, such as after its custody
was lost, or when it is stopped. The write that copies the new fence, or the
stop, to the status clears the block, and the status then shows no step until
that fence's first report. A stop does not change the admission's fence, time or
deadline in the status, because the run did not start again.

The portal reads custody and the wipe's status apart. It shows a step only when
the status's fence is the one custody names.

## Which report counts

The coordinator copies a report only when all of these hold:

- Custody's active operation is the report's operation, at the fence the
  report names.
- The report comes from the site the operation was admitted at.
- Its step is on the kind's list.
- Its place in order is later than the one the status holds: a later series,
  or the same series and a higher sequence. An equal place is a duplicate and
  changes nothing; an earlier one is stale. A handoff that is recreated starts
  a later series, so its reports are not dropped as stale. Only a report from
  the same fence is compared: a new fence's first report always counts.

A server's last report time later than the site's write time is set to the
write time, because the two come from different clocks. A dropped report does
not fail the operation; the coordinator logs it and counts it in a metric.

## Progress is not evidence

- A report never enters custody, so it cannot change the phase, the fence, the
  Cleaning gate or any proof custody keeps.
- A report is not result evidence. Only the final result's evidence, checked by
  the wipe's own rules, proves erasure.
- No step means the wipe succeeded. `Verifying` and `CheckingEvidence` say only
  what the site is doing.

## Events and logs

The coordinator records a `Normal` Event on the wipe and on its Device when it
copies a report with a new step, and one when it accepts the site's final
result: `Normal` for `Succeeded`, `Warning` for `Failed` or `Cancelled`. A wipe
ended before a site ran it, such as one refused at admission, has no end Event.
It writes the Event before the status.

Events are best-effort:

- A step that begins and ends between two reads of the handoff has no Event.
- An Event that cannot be written is logged and does not hold back the status.
  It is not retried.
- An Event's name is derived from the operation, its fence, the step and when
  the step began, so a retry or a restarted coordinator does not record one
  twice while the first is kept, and a step taken twice, such as
  `PoweringOff`, has two.

The coordinator needs permission to create Events in the provider project.

The site process logs each step change at info level with the Device, the
operation, its fence and the step's deadline.

## Restarts

- A site process keeps reports in memory. A new process writes the handoff
  status without a report until its worker reports `Resuming`. A handoff with
  no report never clears the status, which keeps the last copied report while
  its last report time grows older. The new process numbers its reports after
  the last number the handoff records.
- A new coordinator reads the report from the handoff again and drops it as a
  duplicate.
- A report for an earlier admission names an older fence and is dropped.

## Left for later

These remain in datum-cloud/fleet#877 or #931:

- Progress for each drive: method, state and percent.
- A timeline of a release's or a recovery's attempts.
- Install and burn-in progress, which can use the same block with their own
  steps.
- Reports from the simulator, local VM and virtual media wipes, and from the
  interim site API that the standalone smoke uses. Those wipes show no
  progress block.
- Progress in the `ServerStatus` summary.
- Activity log sentences for the new Events.

## Test plan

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
