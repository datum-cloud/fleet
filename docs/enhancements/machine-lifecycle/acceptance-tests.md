# Acceptance tests

Required validation for the [machine lifecycle contract](README.md).

The proposed PXE/Redfish extension additionally requires the concrete
[cross-system acceptance scenarios](../pxe-installation/README.md#acceptance-tests):
competing boot/power/release operations, session closure with a live installer,
offering withdrawal followed by reinstall, hub/cell partitions and stale reflected
results, and managed-consumer assurance enforcement. These scenarios are not
implemented or executed by this documentation change.

Implement the following tests through Milo tenancy, IAM, entitlement, and quota.
No implementation tests exist yet.

The end-to-end scenario uses two consumer projects competing for one provider
machine. One Machine binds while the other remains pending. The winner installs,
reinstalls, and releases; the waiting consumer acquires the machine only after
cleanup. The simulator persists state independently of Fleet. Tests restart each
component, lose responses, and delay old workers to verify recovery.

- **Projects reuse object names in `default`; clients forge context or recreate
  projects/namespaces:** Isolate CRUD, list/watch, caches, and status; reject
  forged context and stale UID work.
- **Consumer admin lacks source use; two local principals have different
  grants:** Deny unauthorized effects and source disclosure, including cached
  summaries and watches.
- **One profile serves multiple classes or projects:** Retain each local and
  canonical identity; keep capacity and authorization scoped to the offering.
- **Public references use names:** Accept scoped names without client-supplied
  UIDs; expose names in status references. Retain resolved UIDs privately and
  reject attempts to supply UIDs in Fleet reference fields.
- **Consumer copies a named profile or reuses its name:** Require the custom
  path or protected publication provenance; reject lifetime substitution.
- **Provider recreates an allowed profile under the same name:** Block use until
  the provider removes and re-adds the entry in separate accepted offering revisions,
  or selects a new name. An unrelated class edit cannot renew approval.
- **Custom profiles are disabled, unsupported, or temporarily unverifiable:**
  Report the specific admission result without reserving capacity or purchasing.
- **Profiles require physical cores, per-device GPU memory, or multiple disks:**
  Reject aggregate-only matches, double-counted devices, and missing or stale
  observations. Distinguish supported configurations from available supply.
- **Profile deletion, catalog changes, or hardware drift:** Order pending
  admission against invalidation; retain active requirements, assigned hardware,
  exact execution inputs, and cleanup targets.
- **Inactive entitlement or suspension:** Block new work while preserving
  authorized cleanup.
- **Two projects, overlapping classes, or duplicate enrollment target one
  asset:** Commit one allocation; reject duplicate supply.
- **Replicas reconcile one Machine after lost quota/allocation responses:** Recover
  one hold and one machine; repair status from private state.
- **Revocation, deletion, suspension, quota loss, or policy withdrawal races
  allocation:** Enforce the defined admission order through real integrations.
- **Quota denial or interrupted preparation:** Produce no effects; settle the
  same hold before aborting.
- **Existing project networks, namespace reuse, or a forged foreign reference:**
  Check network-use permission in the referenced namespace, pin exact lifetimes,
  and reject substitution or cross-project access.
- **Multiple interfaces or an unsupported address family:** Report results per
  interface; withhold network readiness until every requested requirement passes.
- **Provider IP without Galactic membership, or preparation without programming:**
  Do not report the interface attached merely because an address or backing
  object exists.
- **Lost network responses:** Recover the same assignments without allocating twice.
- **Evidence expires without a spec change:** Reevaluate from internal freshness
  limits. Report affected machine and network conditions as `Unknown` with
  `EvidenceStale`; preserve known blocking results as `False`. A stale power
  reading keeps its value and `observedAt`, and no decision uses it. Withhold readiness that depends on the missing evidence. Keep the
  allocation, completed installation results, and dated hardware snapshot intact.
- **The status projector stops while conditions remain successful:** Block any
  allocation, installation, power change, or release whose required internal
  evidence is stale or unavailable. Condition timestamps and generations cannot
  substitute for these checks. Refresh conditions when projection resumes.
- **Assignment drift or stale network evidence during installation:** Block
  affected effects and readiness; never replace retained execution inputs.
- **Reinstall, network deletion, or release with a reserved address:** Preserve
  valid assignments through reinstall; verify old-allocation detachment and address
  obligations before reuse. Machine release must preserve the shared Network.
- **Consumer lists requested and allocated machines:** Return its Machines with
  pending or bound state and sanitized allocation details, without requiring
  access to provider MachineCapacity resources.
- **Machine omits the initial Installation:** Allow prepared, powered-off handoff
  once the other gates pass; omit current installation status. Admit a later
  first Installation against the same Machine with predecessor `None`.
- **Consumer reinstalls an allocated machine:** Create a new Installation with
  the same Machine name and its current Installation as predecessor. Preserve the
  allocation and `initialInstallationRef`; report disruptive work through Machine
  readiness and the new request's status. Reject edits to an existing
  Installation's spec.
- **Initial Installation or network input arrives after the Machine:** Resolve
  dependencies without deadlock or premature activation. Admit only the retained
  initial request while its gate remains unsatisfied.
- **Two first installs use `None`, or two reinstalls name the same predecessor:**
  Admit one operation. Consume the precondition and retain exact inputs atomically
  before dispatch; reject the loser with `InstallationPredecessorConflict` even
  when public status has not caught up.
- **Reinstall names a stale or foreign predecessor, or a Machine name is recreated:**
  Reject the precondition with no effects. Internal Machine and allocation identity
  prevent a predecessor from moving to another lifetime. Name possession does
  not bypass permissions.
- **Admission succeeds but its response is lost:** Recover the same operation
  for the same retained request identity without consuming another predecessor.
  Recreating its name cannot inherit that operation.
- **Installation succeeds:** Publish the resulting Installation name as the
  Machine's current installation; subsequent work changes only that reference.
- **Cancellation or failure proves the prior state is unchanged:** Admit another
  successor only after fencing work and verifying no effects. Keep the initial
  handoff gate; do not reset an allocated machine to predecessor `None`.
- **Inputs change or dependency names recur after resolution:** Execute only
  retained identities and content; public names cannot retarget admitted work.
- **Executor response disappears or a retired worker returns after reuse:**
  Recover the existing operation; reject stale effects and callbacks.
- **Installation fails after partial effects:** Report the OS as `Unknown` and
  keep `currentInstallationRef` on the last success. Admit a successor that
  names it only after the failed operation is fenced; only its success makes
  the OS known.
- **Consumer Machine, namespace, class, or project disappears during work:**
  Preserve allocations, operations, and required inputs in the provider project;
  complete cleanup or quarantine without reconstructing authority from status.
- **Provider retirement races preparation, quota acquisition, allocation, or operation
  admission:** Order the transition. Either reject new work or retain its
  obligations before retirement can proceed.
- **Provider project or namespace deletion, record deletion, or finalizer removal
  is requested while obligations remain:** Reject bypass attempts by ordinary
  provider administrators. Keep records, artifacts, credentials, quota anchors,
  cleanup permissions, and the project API available; do not wipe active machines
  merely because retirement was requested.
- **Provider retirement encounters unknown operations, quarantine, or unsettled
  quota:** Keep the deletion guard closed. After authorized release and verified
  cleanup, retire enrollment and execution authority, satisfy history retention,
  and allow purge in the defined order. Exercise the same-project consumer case.
- **Provider API outage or forced storage loss:** Never treat absence as release.
  Restore exact identities and retained state, reconcile external executor and
  quota evidence, and reject stale work before resuming. Unresolved recovery
  blocks effects and deletion.
- **Cleanup or quota-release acknowledgment remains unknown:** Keep the machine
  unavailable.
- **Consumer deletes a completed Installation:** Preserve the OS, allocation,
  initial gate, and predecessor history. Reusing its name cannot replace the
  retained predecessor identity or authorize another operation.
- **Fleet, project API, simulator, or backing store restarts/restores:** Recover
  the same identities and predecessor admission; verify fences before resuming
  effects. Restoring an old public object cannot make it usable again.

## Installation outcome

These cover the proposed [Installation outcome](README.md#how-an-installation-ended).
Each test ends an install one way and checks the Installation's `outcome` and
conditions.

- **Each operation result:** Each device result gives its Installation result
  and customer label. No input gives `Installed` without accepted evidence.
- **Controller refusals:** Each refusal before an operation exists gives
  `NotAccepted` and `NothingSent`, with `completedAt` set.
- **Nothing sent cannot be shown:** An Installation whose operation is gone, and
  a `NameTaken` refusal that found an operation it did not make, give
  `NotConfirmed` and `MayHaveChanged`.
- **Firmware booted its own disk:** Gives `InstallerNotStarted`, `ProviderSide`,
  `Unchanged`, retry `Safe` and `TryAgain`.
- **Interrupted with the disk possibly changed:** Gives `Interrupted`,
  `MayHaveChanged`, retry `Unsafe` and `Reinstall`.
- **Sides:** Every customer cause gives `NeedsYou` and every other gives
  `ProviderSide`. A customer cancelling their own waiting install has no side.
- **Customer words:** No cause sentence names a site, server serial, BMC or
  controller.
- **Retry narrowing:** Every failure with `MayHaveChanged` or `Written` gives
  `Unsafe` and `Reinstall`. Every `AfterFix` cause names its next request.
- **Conditions:** An ended Installation's `Ready` and `Accepted` carry the
  cause's reason and message.
- **One writer:** Only the Installation controller writes the outcome, and
  repeated reconciles and a restart write nothing new.
- **Older Installations:** An ended Installation without an outcome gets one
  once. With its operation gone, a failed one reads `NotConfirmed`,
  `MayHaveChanged` and `Reinstall`. `status.disk` is never read.
- **A withdrawn image after a failure:** Try again from the old answer is
  refused by the new request's own check.
- **Cloud portal:** Try again shows only for `Safe`; a disabled one carries
  `retry.reason`. Install not confirmed and Install interrupted are grey.

## OS status

These cover the proposed [OS status](README.md#os-status) and
[`Replaced` phase](README.md#replaced-installations). The end-to-end scenario
installs on one Machine, reinstalls it with a newer build, interrupts a third
install while it writes the disk, installs again, and releases. Tests restart
the manager, reorder reports, and lose writes between the Installation
controller and the OS projector.

- **Each state from its records:** A Machine not bound, allocation-only, bound
  with nothing installed, adopted, with an install waiting, installing,
  reinstalling, installed, unknown and releasing gives its state, or no block.
- **Fence order:** Installs reported out of order, or created in another order
  than they ran, give the state of the last admitted.
- **Failure with the disk unchanged:** A failed first install reads
  `NotInstalled` with `lastFailure`; a failed reinstall reads `Installed` with
  the old image and `lastFailure`.
- **OS unknown:** An interrupted or unconfirmed install reads `Unknown`. A later
  install that fails with the disk unchanged leaves it `Unknown`. A later success
  clears it. Deleting the failed Installation, a power cycle and a manager
  restart do not. A failed install on an adopted server reads `Unknown`.
- **Cancelled and refused attempts:** An Installation deleted while it waited
  sets no marker. A refusal counts as `lastFailure` only when its `completedAt`
  is after the current install's.
- **Replacement timing:** `Replaced` is set only after the new install succeeds,
  never at its start, and not after a failed reinstall. The login is removed in
  the same write; `completedAt`, `outcome` and `resolvedImage` are unchanged.
- **Replaced as predecessor:** An Installation that names a `Replaced` one is
  refused.
- **Several unmarked installs:** After an outage, each is marked against the one
  current install, and `replacedBy` names it.
- **Disagreeing inputs:** Custody names a new current install before
  `currentInstallationRef` does; the projector writes nothing until it does and
  never shows `Installed` with the old image.
- **Concurrent writers:** Writes by the Machine handler, the power projector, the
  Machine status reconciler, the Installation controller and the OS projector
  leave each field with its own writer's value.
- **Deleted current Installation:** The block keeps the image it last wrote.
- **CRD upgrade:** Machines and Installations stored before the change still
  read and update.
- **Portal:** The Machine list renders from Machines alone. Every image shows its
  build, a reinstall shows the build change, and the exact image name appears
  only in a tooltip. No Installation name, digest or software version appears.

## Power readings and settings

These cover the proposed [power readings and
settings](README.md#power-readings-and-settings), in envtest against the
simulator site and the Redfish lab BMC. The end-to-end scenario sets `web-1` to
Off, installs on it, and watches the install power the server on and Fleet power
it off again. The lab BMC then ignores one power-off and stops answering for 12
minutes. Tests restart the manager, discovery and the site process mid-scenario.

- **The newest of three readings:** The power read, the full pass and the
  operation's final reading each win when newest. A tie goes to the final
  reading, then to the power read. A reading from an earlier BMC endpoint or
  another system UUID does not count.
- **An operation with no reading:** An operation that ended with no final
  reading after the newest reading makes `state` `Unknown` with no `observedAt`.
  One discovery read follows, and its reading replaces `Unknown`.
- **A proven first boot:** An install that ends with a final reading of On
  leaves the Machine `On` with the read time, never `Unknown`.
- **A stale reading:** A reading 11 minutes old keeps its value and time. The
  allocator creates nothing on it, and the condition turns
  `WaitingForPowerReading` at the 10-minute mark with no other trigger.
- **Drift after a fulfilled setting:** A current reading that differs creates a
  new operation named from that reading. `PowerChangedSince` never appears.
- **Retries:** Failed attempts wait 1, 2 and 4 minutes, up to 60. An attempt that
  expired or was superseded before it ran is retried at once. A refusal for the
  provider's setup is retried after the wait. An action the server does not
  offer is not retried until the setting changes.
- **One command per reading:** Two manager passes on one reading create one
  operation. A manager restarted between status and create creates none twice.
- **`pendingSince`:** Set on the first unmet current reading while nothing else
  holds the server. Kept through a retry, a wait and `Unknown`. Cleared on a
  matching reading or a cleared setting. A new setting starts a new time.
- **Installs:** With Off, the install powers the server on, and one power-off
  follows its end. With On or unset, no operation follows. No power operation is
  created while the install holds the server.
- **Sessions:** A power session's change is undone after the session when the
  setting differs, and left alone when the setting is unset.
- **Restart while Off:** The CRD refuses a new `restartRequest` while
  `powerState` is `Off` with "Power is set to Off. Power on first.", and accepts
  it once power is set to On.
- **The power read:** Only servers whose custody names an allocation get the
  5-minute read. It honours the minimum contact interval, writes nothing on
  failure, and refuses a system with another UUID.
- **Events:** `PowerApplied`, `PowerPending` once per `pendingSince`, and
  `PowerReapplied` after a change Fleet did not ask for. A restarted projector
  records none twice, and a failed Event write does not hold back the status.
- **Portals:** Both portals show the reading's age, mark a stale reading, show
  "Powering off" while pending, and turn it amber after 10 minutes with the
  condition's message. The staff portal shows the same value and time as the
  Machine.

## Drives

These cover the proposed [drive summary](README.md#drives) and [erase
progress](README.md#erase-progress-during-release), against a fake BMC, envtest
and the site's handoff path. The end-to-end scenario allocates a server with six
NVMe drives and an install target by serial, reads health while it is in use,
then releases it. One drive reports a predicted failure partway through, and the
site restarts during the erase.

The first two are implemented in unit, CRD validation and envtest tests, and
so are erase progress, a failed wipe without the `Failed` drive, a new fence and
a restarted reconciler. The rest remain proposed.

- **A manifest of three drives:** Report three entries with `sizeBytes` and
  `type`. No serial number, model, firmware, location label or server text
  appears anywhere in the Machine's status.
- **A target by serial:** Mark exactly the manifest drive with that serial as
  `boot`. A target that resolves to none or two drives marks no drive. An
  allocation-only Machine gets no `status.storage`.
- **Bays:** Distinct `Bay` or `Slot` ordinals on every drive set `bay` and order
  by it. One drive without a location, or two with the same ordinal, leave `bay`
  off every drive and order the boot disk first, then by manifest name.
- **A drive outside the manifest:** Stays off the Machine. A manifest drive
  discovery stops listing reports `Failing` with reason `NotListed`.
- **Health readings:** `Critical`, `Warning` and a predicted failure report
  `Failed`, `Degraded` and `FailurePredicted` with their fixed messages and
  `readAt`. An `OK` reading reports nothing, and a later `OK` clears an earlier
  entry. An omitted health, a failed read or no read sets and clears nothing.
- **A BMC health message that names a serial number:** Never reaches the
  Machine.
- **Erase progress:** A drive moves from `Pending` through `Erasing` to `Erased`
  with `startedAt` and `erasedAt` set once, and `status.release.erase.step`
  follows the step table and is removed when the wipe ends.
- **A failed wipe:** Marks `Failed` only on the drive the result names, removes
  every other `erase`, and leaves the cleaning gate open. A cancelled wipe
  removes every drive's `erase`.
- **A new fence:** Clears the drive entries; the Machine shows `Pending` until the
  new fence's first report.
- **A restarted reconciler with nothing changed:** Writes nothing.
- **The cloud portal:** Shows the boot disk, per-drive erase progress, and one
  mark on a failing drive with its reason and reading time. It shows no mark,
  and never the word Healthy, on any other drive.

## Lifecycle reference

The tests cover these allocation transitions, including later installation and
reinstallation on an active allocation, as well as the required
[release gates](README.md#release-and-project-lifecycle).

```mermaid
stateDiagram-v2
    [*] --> Preparing
    Preparing --> Aborted: preparation and quota settled
    Preparing --> Bound: exclusive commit
    Bound --> Activating: installation and handoff
    Activating --> Active: verified handoff
    Bound --> Active: blank powered-off handoff
    Active --> Activating: admitted install or reinstall
    Bound --> Releasing: release request
    Activating --> Releasing: safe boundary
    Active --> Releasing: release request
    Releasing --> Quarantined: unresolved obligations
    Quarantined --> Releasing: verified recovery
    Releasing --> CleanupVerified: external obligations complete
    CleanupVerified --> Released: quota release confirmed
    Released --> [*]
```
