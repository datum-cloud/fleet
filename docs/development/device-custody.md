# Device custody and operations

[Documentation overview](../README.md) · [Implementation status](README.md)

This page records how Fleet implements the [device custody and operations
proposal](https://github.com/datum-cloud/fleet/pull/174) (#174, pinned at
`d4d17f9`). The proposal's API names are provisional. Each piece below is
marked **implemented and verified**, **implemented and inert**, or
**proposed**.

## Status

| Increment | What it covers | Status |
| --- | --- | --- |
| A: control-plane foundation | API types and CRDs for `DeviceCustody`, `DeviceInstallation` and `DeviceWipe`; CEL rules; IAM resources and roles; the creator webhook; the kind registry and admission rule table; the coordinator's custody reconciler, admission and results; the capacity projector | **Implemented and verified**, except the capacity projector, which is **implemented and inert**. Verified with unit tests and with tests against a real API server. Increment C wires the rest into every mode. |
| B: site execution | Per-Device fence store and journal, older-worker stop with a confirmation, deadlines, fenced typed results, per-Device credentials, pinned TLS, identity checks, the handoff payload, the site fence report, and the Redfish install and wipe phases behind the worker contract | **Implemented and verified.** Unit tested, including against TLS BMC stubs. Increment C delivers to it. |
| C: cutover | MachineAllocations and quota claims named from the Machine UID, allocation and release on custody, the delivery loop, the simulator, local VM and Redfish sites, the creator webhook in the production Milo root, the manager's power projector, and deletion of the Secret-backed records and executors. See [Cutover](#cutover-increment-c). | **Implemented.** Verified by unit tests, tests against a real API server, the standalone smoke (`task standalone:test`), and both multi-plane runs, local VM and Redfish. |
| D: end-to-end failure scenarios | Harness phases and evidence checks for the #174 acceptance tests, and the two site fixes they found. See [Failure scenarios](#failure-scenarios-increment-d). | **Implemented and verified** by unit tests and both multi-plane runs, local VM and Redfish. |
| Commissioning, step 1 | `DeviceCommissioning`, `DeviceCommissioningPlan` and `DeviceCommissioningPlanApproval`: CRDs, ProtectedResources, roles, the creator webhook route, the kind and its rows, plan qualification and the current plan. See [Commissioning](#commissioning). | **Implemented and inert.** Verified by tests against a real API server. No site runs a commissioning worker yet, and no mode creates one. |
| Power P1: control plane | `DevicePowerOperation`, its registry entry, rows, checks and evidence, its roles, and the Device field for offered reset types. See [Device power operations](#device-power-operations). | **Implemented.** The kind ships with the component in every root C wires, and the creator webhook, standalone's creator policy and each coordinator's access cover it. Customer power, P3 below, creates them. Discovery records the reset types each server offers. |
| Power P2: site worker | The power worker behind the site worker contract, registered at Redfish sites | **Implemented.** No end-to-end run creates power operations yet; see [Worker gaps that remain](#worker-gaps-that-remain). |
| Power P3: customer power | The Metal provider's power request from `Machine.spec.powerState`, the projector's proven power, and the simulator's power worker | **Implemented and verified** against a real API server with the simulator site. The manager's power projector makes the request under `--physical-customer-lifecycle`; no run on a physical site has verified it yet. |
| Power P4 | The UI | **Proposed** |
| Management sessions | `DeviceManagementSession`, the stop rule for stoppable kinds, stop assignments at the site, the site's relay endpoint, the site worker that serves a session through the relay, and progress results that publish its connection. See [Device management sessions](#device-management-sessions). | **Implemented.** Verified by unit tests, tests against a real API server, and worker tests through a real relay and connector against a fake BMC. A Redfish, hardware or simulator site runs the worker once its relay flags are set. The Fleet provider for Metal creates sessions behind `--management-sessions`; see [BMC management sessions](bmc-management-sessions.md). The standalone smoke verifies the whole path with the simulator site. |
| BMC resets | `DeviceBMCReset`, its row, checks and evidence, the operator role, and the worker at Redfish and hardware sites. See [BMC resets](#bmc-resets). | **Implemented.** Verified by tests against a real API server and worker tests against a fake BMC. No run on a physical site has verified it yet. |
| Wipe progress | A running `DeviceWipe`'s step and the server's last report in `status.progress`, carried on the handoff, Events at each step and at the end, the site's step log, and the portal's step line. See [Wipe progress](#wipe-progress). | **Implemented.** Verified by unit tests, tests against a real API server and worker tests against a fake BMC and boot endpoint. Only the HTTPS wipe worker reports steps. |
| Install and burn-in progress | Declared steps for `DeviceInstallation` and `DeviceCommissioning`, the kept step record in `status.steps`, `status.waiting`, `reportExpected` and the staff sentences, each wipe drive's erase in `progress.drives`, and the installer's `started` every minute. See [Install and burn-in progress](#install-and-burn-in-progress). | **Implemented.** Verified by unit tests, tests against a real API server and worker tests against a fake BMC, boot endpoint and media service. The HTTPS install, virtual media install, HTTPS burn-in and HTTPS wipe workers report steps. The customer Installation block is implemented, and the cloud portal reads it. The staff portal's reading of the new fields is proposed. |
| Operation outcomes | `status.outcome` on installs, wipes, disk wipes, burn-ins and BMC resets, custody's `lastResult.outcome`, `finalPower` on every kind, the site's cause and disk proofs on the handoff result, and the result Events. See [Operation outcomes](#operation-outcomes). | **Implemented.** Verified by unit tests and tests against a real API server. The HTTPS install worker names its causes and attaches its proofs; other workers send reasons, which the cause tables place. |
| Release wipes at hardware sites | The worker that erases a released physical server's drives, off unless the site's setting turns it on, the plan-derived deadline, and proof for each drive by serial number. See [The release wipe worker](#the-release-wipe-worker). | **Implemented.** Verified by tests against a fake BMC, a fake boot endpoint and disks in memory. It has not run on hardware. |

## What Increment A adds

- **Kinds.** `DeviceCustody` and the operation kinds in
  `fleet.datumapis.com`, served only in provider project control planes. The
  component that registers them, with their ProtectedResources, roles and
  webhook, is in the production Milo root. The synthetic Milo root has it
  without the webhook, and the standalone cluster has only the CRDs.
  `TestComponentRoots` pins this, and no root ships the test-only kinds.
- **Custody.** One `DeviceCustody` per Device, with the same name. Its fields
  are in `spec`, like a Lease, and it has no status. The finalizer
  `fleet.datumapis.com/custody` stays until the holder is `Retired`, and for
  good on custody of [a server an allocation held](#a-used-server-is-remembered).
  CEL keeps the fence from decreasing, keeps `Retired` terminal except on that
  custody, and requires the active operation to carry the current fence.
- **Operations.** Every kind starts with one envelope: `creator`, `deviceRef`
  (the Device's name) and `authority` (exactly one of `allocationRef` and
  `serviceRequest`). The spec is immutable after create. Status phases move
  forward only, and an ended phase is final.
- **The coordinator** (`internal/custody`) is the only writer of custody and of
  operation status. Every custody change is one update that carries the
  resourceVersion just read. On a conflict it reads again and decides again.
- **The creator webhook** (`internal/custody/creatorwebhook`) admits a create
  only when `spec.creator` is the authenticated caller's username, plus its UID
  when the caller has one, and an update only when the creator is unchanged.
  A `DeviceInstallation` create that sets `spec.bootstrapSecretRef` also needs
  the caller to be able to get every Secret in the namespace; see
  [Naming a bootstrap Secret](#naming-a-bootstrap-secret).
- **The capacity projector** is a pure function that derives `Prepared`,
  `Healthy` and `Available`. [Capacity status](#capacity-status) wires it.

Creating or importing a Device creates custody with holder `None` and fence
zero. That sends nothing to a BMC, and capacity becomes `Available` only
after commissioning.

Fault-handling tracking is removed for now, so the team can finish the base
path first: discover, commission, make available, allocate, install, release
and clean. There is no unknown outcome, no recovery hold, no `DeviceRecovery`
kind, no custody rebuild and no retention sweep. An operation whose deadline
passes, whose evidence is invalid or whose result is lost ends `Failed`.
Custody is freed, the fence rises, and the caller submits a new operation.
See [Failed operations](#failed-operations).

## Site execution (Increment B)

Increment B adds the site framework (`internal/site`) and the Redfish
install and wipe workers (`internal/site/redfishwork`). It is **implemented and
verified**. Increment C delivers assignments to it and deletes the old
executors and their site-wide journals. Every site, simulator, local VM and
Redfish, now runs on it.

### Where a site stores fences and its journal

The simulator, the site reached over the site API, keeps
its store in its own memory and claims no volume. For each Device the store
holds the highest fence the site has seen and the journal. It also holds per-operation
records, such as boot admissions, and the site's copy of results.

A site that restarts forgets all of it: every fence, every journal and any run
in progress. It then reports no fence for its Devices. The coordinator's fence
is in custody and never falls, so the next admission is above every fence the
site used before.

This holds for every site, the physical cell included. A cell runs one
long-lived site process that owns the store, receives the handoffs and runs
each kind's worker in the same process. No site claims a volume.

### The begun record

**Implemented and verified** for a cell's site, by unit tests and by tests
against a real API server. The lab suites have not been run with it.

A store that does not outlive the process cannot say whether an earlier
process started an operation. One record in the cluster does. Before a kind
runs, which is before its first effect on a server or a boot endpoint, the
runner writes a begun record for that exact admission and waits for the
write to be confirmed. If it is not confirmed, the kind does not run, nothing
is sent and no result is stored.

- **Where.** The `began` field of the status of the assignment's
  `MachineAllocationHandoff`: the operation, the fence and the time. The
  handoff is one admission of one operation, and its status is the surface
  the site already writes. A record that names another operation, fence,
  assignment digest or cell is not the assignment's record.
- **One writer.** The site, through the status subresource, as for results.
  The coordinator and the manager never write it. No kind, permission, volume
  or database was added, and the handoff schema did not change: its status
  already takes the site's observation as it is.
- **Read from the API server.** A worker with no journal reads its handoff
  from the API server before it decides, because a cache that is behind would
  show no record for an operation an earlier process began.
- **Closed handoffs.** A handoff that carries a result, or that the coordinator
  answered, is closed. No process begins its assignment, not even one that
  confirmed its own record before. Every start therefore reads the handoff from
  the API server again before the record is written. If that read fails, the kind
  does not run, and the worker is started again after its retry interval.
- **Lease.** A draining process keeps its Lease and writes records and
  results until the drain ends. A process that lost its Lease stops its
  workers and writes no record.

What a worker does when it starts:

| Journal in this process | Begun record | Before the deadline | After the deadline |
| --- | --- | --- | --- |
| Yes | Not read | Resumes: a journaled step is observed, not sent again | A kind that must not run twice is recovered; any other ends `DeadlineExceeded` |
| No | None | Runs from its first step, however long ago it was admitted | `Stale`: no site process began it, so nothing ran |
| No | None, but one may have been lost | Not run and not recovered; the server is sent nothing. Outcome unknown (`StepFailed`) | The same. Outcome unknown (`DeadlineExceeded`) |
| No | Present, and the kind must not run twice | Recovered, never run. Outcome unknown (`StepFailed`) | Recovered. Outcome unknown (`DeadlineExceeded`) |
| No | Present, and the kind runs again safely | Runs again from its first step | `DeadlineExceeded` |

A kind that must not run twice implements `Recoverer`: the HTTPS install, the
HTTPS burn-in and the power operation. Its recovery may undo what it finds,
such as its own window at the boot endpoint and its own boot override, and
it never reports that nothing ran: once the record is there, nothing a
server shows afterwards proves it. Every other kind is written to run again
from its first step and keeps doing so. `Stale` is therefore reported only
for an operation that no site process began.

A record may have been lost when the cell's copy of the handoff was deleted
and created again. The site takes that as possible when the operation was
admitted before the site process took the Lease and the copy was created long
after the admission. The rule is one check, where the record is read, so it
holds for every kind and for the stop of a run. The site does not recover such
an operation, because a recovery can change the server. It closes only the
operation's own window at the boot endpoint, which would otherwise keep the
server's next operation out until it expires. The check does not catch every
case, and it refuses some operations that never ran:
[what an operator does then](../operations/site-execution.md#an-operation-whose-record-may-be-lost).

This replaced the start-by window. A kind no longer refuses because its
worker started late: lateness alone says nothing about whether an earlier
process began the operation, and it failed operations that were created
while a site was rolling out although nothing had run. The rule above looks
at when the copy was created, not at when the worker starts, so those
operations still run while the clocks agree.

The simulator's site has no handoff, since it is reached over the site API,
and reaches no real server. It keeps its begun records in memory, so after a
restart it runs a redelivered assignment from its first step. With no copy
of a handoff it has no creation time to compare, so it never finds a record
in doubt.

Not done, and not proposed here: the record does not say how far an
operation got, so nothing is resumed after a restart. That would need a
journal that outlives the process.

### What the framework owns

- **Fences.** An assignment below the stored fence is refused and stores no
  result. An equal fence is accepted again, because delivery is repeated from
  custody. The fence is checked when a step is journaled and
  again just before it is sent.
- **Older-worker stop.** One worker runs per Device. A newer assignment raises
  the fence, then waits for the run lock. The older worker sees the higher
  fence within a second, stops, and releases the lock.
- **Stops.** A stop assignment carries the fence of the run it stops. It
  raises the fence like any newer assignment, which stops the run's worker,
  and never starts the kind. Once the run has stopped, the framework observes
  each step the run journaled and did not mark done, and stores the kind's
  evidence at the stop's fence. See [Stopping an
  operation](#stopping-an-operation).
- **Long workers.** A worker may run until its deadline. A kind that serves
  traffic, such as a management session, returns its evidence once
  `site.DeadlinePassed` reports the deadline was reached, and the result is
  stored as for any other run.
- **The journal.** Each step is journaled before it is sent and marked done
  after. The journal refuses any step below the stored fence. A step found
  journaled but not done is observed instead of sent again. If the observation
  cannot show it took effect, the operation ends `Failed`. Only a step that is safe
  to repeat, such as powering off before a boot was requested, is sent again.
- **Deadlines and shutdown.** A worker stops at its deadline exactly and
  reports `Failed`. A worker stopped from outside, such as a site process
  being shut down, stores no result.
- **Runs that go on without the site.** The effect of some kinds goes on at
  the server while no site process watches, such as an erase that takes days.
  Such a kind implements `site.Resumer`. A site process that is asked to stop
  leaves the run going and stores no result, so a rollout does not wait for
  it. The next process finds the begun record and follows the run to its end
  instead of recovering it as lost. A BMC that does not answer then is asked
  again, first after a minute and then less and less often, up to every 30
  minutes, for as long as the kind allows and never past the deadline. Only the
  release wipe works this way. It
  [gives up](#a-silent-bmc-after-a-restart) after 2 hours and 2 minutes.
- **One worker per assignment.** A redelivered assignment that already has a
  result returns it. One that finds a worker for the same assignment holding
  the run lock stores nothing and leaves the result to that worker. A copy
  that waits for the lock checks for a stored result again once it holds the
  lock, and returns that result without running, so it never sends after the
  first worker recorded the outcome. A newer
  assignment that cannot stop an older worker before its deadline ends
  `Failed`.
- **Checks before any effect.** The inputs must match the admitted digest. The
  site's enrollment must match the snapshot's BMC endpoint, system UUID and boot
  MAC. The per-Device credential Secret must exist, its operator-approved pin
  must equal the key discovery recorded at admission (O9), and the BMC is read
  only over a connection pinned to that key. A different key aborts the TLS
  handshake before any request, so no credential is sent. Each failure is a
  named refusal that ends the operation `Failed`.
- **Results.** Each result carries the operation's fence and typed evidence,
  and messages never carry a BMC response or an endpoint. A stored result is
  final: nothing replaces it. The site keeps its copy until the coordinator
  accepts it or rejects it for a stale fence.
- **The fence report.** Each site reports, for each Device it is configured to
  serve, the fence it has seen.
- **Boot admissions.** A network boot is served only while the operation's
  admission is open, unexpired, and at the Device's stored fence, so a
  superseded operation can never boot the server. The boot server reads
  admissions from the site store.

### The Redfish workers

The install and wipe workers port the executor's phases: power off, arm a
one-time boot, power on once, then wait for exactly one console receipt and,
for a network boot, the boot server's delivery evidence. Power-on is the only
step that is never repeated once journaled; it is observed instead. Each site
enrolls one disk per server, named `disk-0`, with its size (O12). An
installation or wipe that names other disks is refused before anything is
sent. Each verified phase is journaled.

The port differs from the old executor in three ways:

- After a lost response, a power-on is observed and never sent
  again. The old executor sent `On` again, up to a small budget, when the
  server was still off and armed after a settle window.
- Synchronized DHCP reservations are supported from Increment C. The feed
  reads the site store, and the worker waits for the DHCP owner's reports. See
  [Boot network](../operations/boot-network.md).
- Its timing values match the old executor's, including the five-minute
  power-off bound and the 30-second wait for a receipt after power-off, and
  each is configurable.

### Access to the server

How the framework reaches a server is behind an `Access` interface.
`RedfishAccess` performs the credential, pin and identity checks above. The
simulator and local VM sites use `fixture.Access`, which checks the site's
enrollment against the snapshot and has no BMC. Each has its own workers. That
added no change to the worker contract.

## Cutover (Increment C)

Increment C moves every mode onto custody and deletes the old path. All of it
is **implemented**. The standalone smoke (`task standalone:test`) and both
multi-plane runs, local VM and Redfish, verify it end to end. Increment C adds
no migration and no compatibility code. The Secret-backed coordinator and its
records are gone, and a person re-imports records where an environment needs
them.

| Piece | Status |
| --- | --- |
| MachineAllocation, allocation, installation and release | **Implemented and verified** by tests against a real API server and the standalone smoke |
| Quota claim | **Implemented and verified** by unit tests. **Inert** end to end: no run exercises it |
| Delivery and the coordinator loop | **Implemented and verified** by the standalone smoke and both multi-plane runs |
| Federation handoffs | **Implemented and verified** by unit tests and both multi-plane runs |
| Creator webhook in the production Milo root | **Implemented and verified** by unit tests and a test against a real API server. The root registers it, and nothing runs the coordinator there |
| Simulator site | **Implemented and verified** by the standalone smoke |
| Local VM site | **Implemented and verified** by unit tests and the multi-plane local VM run |
| Redfish site workers | **Implemented and verified** by unit tests and the multi-plane Redfish run |
| Synthetic staging mode | **Implemented.** The manager's flag handling is unit tested, and no run exercises the mode |
| Power projector | **Implemented and verified** by the standalone smoke |
| Synchronized DHCP feed on the site store | **Implemented and verified** by a unit test. Not exercised at a site |
| Boot addresses from IPAM as installation and wipe inputs | **Implemented and verified** by tests against a real API server with a stand-in for IPAM's claim API. **Inert** end to end: no run sets a provisioning class. See [Boot network](../operations/boot-network.md) |

### MachineAllocation

A `MachineAllocation` holds the allocation's private facts (O8). It lives in the
provider project, and only the Metal provider writes it.

- **Spec (immutable).** The consumer as a typed reference, the Machine by
  namespace and name, the capacity, the Device by name, the accepted class,
  provider offering and profile pinned by generation and spec digest, the CPU and memory, the
  hardware snapshot, the admission authority, an optional quota claim, a copy
  of the capacity's `CleaningPolicy` with its name, generation and digest, the
  boot interface and the target disks. An allocation marked
  `allocationOnly` pins no boot interface and no target disks; see
  [Reserved capacity](#reserved-capacity-and-allocation-only-binding).
- **Labels.** `fleet.datumapis.com/machine-uid`,
  `fleet.datumapis.com/consumer-uid` and
  `fleet.datumapis.com/device-uid` record the incarnations the allocation was
  made for. See [No object UIDs in spec](#no-object-uids-in-spec).
- **Status.** A phase, `Active`, `Releasing` or `Released`, the latest wipe,
  and the `Reclaimed` condition when the provider reclaimed the server; see
  [Reclaim on reservation removal](#reclaim-on-reservation-removal).
- **Name.** `alloc-` and the first 16 hex characters of the SHA-256 of
  `<consumer UID>/<Machine UID>`. See [the decision](#cutover-decisions).
- **Secrets.** None.

### Consumers

An allocation names its consumer with `consumerRef`, a typed reference of API
group, kind and name in the shape of Milo's quota consumer reference. The
consumer's UID is never in the spec; the allocation's name and
`consumer-uid` label carry it.

| Consumer | `consumerRef` | Served by |
| --- | --- | --- |
| Milo project | `{apiGroup: resourcemanager.miloapis.com, kind: Project, name: consumer-a}` | The managed and multi-plane modes, through project discovery |
| Standalone namespace | `{apiGroup: "", kind: Namespace, name: fleet-project-a}` | The standalone mode, where each namespace stands in for a project |

The allocator and the API both refuse any other kind. The allocator refuses
it before it reserves quota or looks for capacity.

A published MachineClass names its source the same way:
`source: {publisherRef: {apiGroup, kind, name}, machineOfferingRef: {name}}`,
the provider that publishes the class and the provider's MachineOffering it
shows. The same kinds are allowed. A claim allocates through a published class
only when its `publisherRef` resolves to the provider incarnation that
published it.

One tenancy interface resolves a reference to the consumer's current
incarnation, its UID, and the client of its API. The allocator, release,
quota claims, the Machine power projector, staging and the standalone and
multi-plane runners reach a consumer only through it. The managed mode
resolves a project through the engaged project runtimes, so a project that is
not engaged is unavailable, never assumed gone. Only a Milo project has
quota. A quota claim is never made in a project recreated under the same
name, and releasing the Machine's claim in a recreated project finds nothing,
because the claim went with the earlier project.

### Allocation, installation and release

`internal/allocation` writes in this order: the quota claim, then the
MachineAllocation (create only), then the custody claim (a conditional
update). A retry finds the same allocation by its name.

- **A lost race.** An allocation whose Device another holder took, and which
  never held it, is deleted, and the allocator selects again.
- **A claim that meets a release.** With two managers, or a reclaim, a release
  can end between the allocator's read of an allocation and its claim. These
  reads find such a claim:
  - The allocator reads the allocation after every claim that took the Device,
    or whose answer was lost. If the allocation is `Released` or deleted, it
    undoes the claim.
  - A release of an allocation that custody does not name reads custody just
    before it ends. If custody names the allocation by then, the release goes
    on with its gates. After the allocation is `Released` or deleted, the
    release reads custody once more, and undoes a claim that landed in between.

  An undo returns the Device to `None`, and only while custody shows that no
  operation was admitted since the Device was free, so no wipe is skipped: the
  claim records custody's fence on the holder as `claimFence`, and the undo
  needs the fence unchanged and no operation running. Otherwise the Device
  stays held, the manager reports an error, and staff
  [recover it](#staff-recovery-of-a-stranded-server). The undo reads the
  allocation itself after custody, and changes nothing while the allocation
  still holds the Device, so it is safe to retry at any time. The undo
  keeps the [mark of a used server](#a-used-server-is-remembered), so a server
  nobody used then counts as used, and under unverified handoff needs a verified
  wipe.

  A withdrawn allocation can be made again, with the same name and the same
  server, while its earlier claim is being undone. Custody names an allocation
  by name, so the new one finds the server already claimed. Before it becomes
  `Active`, it writes its own UID to custody's
  `fleet.datumapis.com/allocation-uid` label. An undo that read custody earlier
  then fails to write, reads again, and leaves the server to the new allocation.
  The label stays on a free server, where nothing reads it.

  Three rarer orders used to leave the Device held: a manager claims after the
  release ended, then stops or loses the API server before it reads the
  allocation again; a claim whose answer was lost is stored only after the
  undo looked; or the release's last read before it ends saw another holder,
  which left before a late claim landed. The reclaimer now retries the undo
  from watches: an allocation that becomes `Released` or is deleted, and a
  custody change that names an allocation, wake it, and it finds the custody
  that holds the allocation through a field index. There is no timer.
  A claim made before `claimFence` existed records none, so it is never undone
  by itself and needs a recovery.
- **Lost custody.** An `Active` allocation that no longer holds its Device is
  not repaired. The allocator returns `ErrCustodyLost`, the Machine reports
  `Pending` with reason `CustodyLost`. Once its release is asked for, or its
  project departed, staff [recover it](#staff-recovery-of-a-stranded-server).
- **Installation.** The `DeviceInstallation` is named from the allocation and the
  Installation UID, which its `fleet.datumapis.com/installation-uid` label
  records. Its predecessor must be the Machine's current installation, and no
  other installation of the allocation may be unended. Its
  `fleet.datumapis.com/predecessor` annotation records the last installation
  of the allocation, by fence, that may have changed the server when it was
  created, or `None`. Admission refuses it once that is another one, with
  `PredecessorMismatch` if the other succeeded and `PredecessorUnknown` if its
  result is unknown. One created before the annotation existed is refused
  unless the other finished more than the clock-skew margin before it was
  created.
  Bootstrap data from a Secret goes through the
  [sealed store](machine-images.md). [Public user-data](#public-user-data)
  does not.
- **Release.** The allocation's holder moves to `Release` with all six gates
  open. Then:
  - Access closes at once.
  - Network and Address close when every interface claim the allocation
    recorded is gone. See [Network attachment](../operations/network-attachment.md).
  - Operations closes when no installation of the allocation is active or
    unended.
  - Cleaning creates a `DeviceWipe`, step 1. A wipe that ended `Failed` is
    not proof of a clean disk, so it gets a new step, up to step 3. Then the
    release stops with `ErrWipeFailed`, and the `Cleaning` gate stays open.
  - Quota deletes the claim and observes it gone.

  **A release that stops says why.** The allocation's `Cleaning` condition is
  `False` while the release cannot go on. Only staff can read an allocation.

  | Reason | What stopped it | What clears it |
  | --- | --- | --- |
  | `WipeFailed` | The last wipe failed. The message names the wipe and its reason | Nothing today. A finished wipe never runs again |
  | `WipeUnproven` | A wipe succeeded, and its evidence does not show every drive erased | Nothing today |
  | `NoWipeMethod` | The site offers no network boot, so no wipe can be made, whatever the drives | The site offers it |
  | `DriveMissing`, `DriveUncovered` | Discovery does not report a drive, or no method covers it. The release waits ten minutes, then makes wipes anyway, which fail | The drive can be cleaned again, or the reason becomes `WipeFailed` |
  | `NoDriveToWipe` | The plan covers no drive, so a wipe would prove nothing | Discovery reports a drive again |
  | `CustodyLost` | Custody no longer names an `Active` allocation | Custody names the allocation again, or a reclaim is cancelled |
  | `DeviceRecreated` | The Device was deleted and recorded again, so it is not shown to be the server the allocation held | Nothing |
  | `ReleaseUnproven` | An operation was admitted on a server bound allocation-only, which no wipe cleans | Staff resolve the server |

  A release never uses a cleaning method that its pinned policy does not name.
  When a drive is behind a RAID controller and the pinned policy has a method
  for it only where the host reaches it, as with a policy from before such
  rules, the message of `DriveUncovered`, and then of `WipeFailed`, names the
  drive and the policy.
  A [staff recovery](#staff-recovery-of-a-stranded-server) wipes with the same
  policy, so it is refused for that cause, unless the capacity now names a
  policy that [may replace it](#recovery-cleaning-policy). Once the drive is in
  a bay that the host reaches directly, the pinned policy's rules apply to it
  again, and a recovery can free the server.

  Once the stop is recorded, the manager does not retry it as an error. While
  the release only waits out the ten minutes, it is retried as before. What
  tries a stopped release again:

  | What changes | How the release notices |
  | --- | --- |
  | Custody, which a staff recovery changes when it takes the server; the allocation; its capacity | A watch, for a deleted Machine and for a reclaim |
  | The Device, such as a drive that is reported again | A watch for a deleted Machine. A reclaim notices at its next recheck |
  | Which boot methods the site offers, a boot address claim that its owner releases, or a `DeviceWipe` that is deleted | No watch. The next recheck |

  The recheck is ten minutes after the last one. The release of a Machine that
  is already gone is woken by custody and the allocation. For the rest it keeps
  a retry, not logged as an error, that waits longer each time, up to about 17
  minutes. An allocation keeps the policy it was bound with, so neither a new
  `CleaningPolicy` nor another one named by the capacity moves its release. Only
  a staff recovery may use the capacity's.

  The server status shows the same, with a next step. See
  [Servers that stay out of use](server-status.md#servers-that-stay-out-of-use).
- **Done.** Custody returns the Device to `None` only when no gate or
  operation remains. Then the allocation becomes `Released`.

### Capacity Location

**Implemented and verified** by allocator and synthetic handler tests.

- `MachineCapacity.spec.locationRef` names the Location the server is in, by
  the same name a Machine puts in `spec.locationRef`. The provider sets,
  changes and clears it.
- A new allocation selects only capacity whose Location matches the
  Machine's. Capacity with no Location is never selected. There is no
  default Location.
- When no server in the Machine's Location can serve it, the Machine stays
  `Pending` with reason `InsufficientCapacity`, and the message names the
  Location.
- The reason is `AwaitingDelivery` instead when the Machine's consumer holds
  a reservation, in the offering's pool and the Machine's Location, on
  capacity that is not yet on sale, no Device attached or not `Enabled`, and
  that is expected to provide the requested profile: its
  `expectedMachineProfileRef` names it, or, with none declared on attached
  capacity, its inspected hardware matches. The allocator answers it from the
  capacity spec and live evidence after it finds no candidate, never from a
  condition, and it makes nothing a candidate. Every waiting Machine of the
  project gets it, however many reservations there are.
- A bound allocation keeps its server when the capacity's Location changes
  or is cleared. The new Location applies only to later allocations.
- A capacity change, its Location included, wakes the consumers' Machines,
  so a pending Machine is retried when a server moves into its Location.

### Reserved capacity and allocation-only binding

**Implemented and verified** by tests against a real API server with the
simulator site. No run at a site exercises it yet.

- **Reservation.** `MachineCapacity.spec.reservedFor` is a typed consumer
  reference, `{apiGroup, kind, name}`. The provider sets and clears it. The
  allocator offers reserved capacity only to the consumer it names, and
  offers a consumer its own reserved capacity before shared capacity. A
  reserved-only offering offers only the consumer's own reserved capacity. The
  registration webhook admits a reservation change on registered capacity,
  `Enabled` or `Disabled`, from a caller with the
  [reserve permission](inventory-capacity-registration.md#reservation-permission).
- **A reservation change before the claim.** An allocation that has
  selected capacity reads the capacity again before it claims custody, and is
  withdrawn if the capacity is now reserved for another consumer, or, for an
  allocation-only allocation or one made through a reserved-only offering,
  no longer reserved for its own consumer.
- **A reservation change after the claim.** By default a reservation
  written after the claim leaves the server with the allocation that holds
  it, and takes effect when that allocation is released. Release does not
  change the reservation. `MachineCapacity.spec.reservationReleasePolicy`
  (`Retain`, the default, or `Reclaim`) changes this for an allocation made
  through a reserved-only offering; see
  [Reclaim on reservation removal](#reclaim-on-reservation-removal).
- **The last reservation cleared.** A Machine that is not yet bound reports
  `Accepted` false with reason `AccessNotGranted`, before and after the
  publisher removes the class from its project: a missing class whose
  offering still exists and gives the project nothing is reported that way,
  not as `MachineClassPending`. The Machine is not deleted. A Machine whose
  server is only taken off sale stays accepted and waits for it; see
  [Reserved-only offerings](provider-offerings.md#reserved-only-offerings).
- **Allocation-only binding.** The allocator can be told which Devices have
  no boot or install inputs. It binds such a Device only through a
  reservation, never as shared capacity, and marks the allocation
  `allocationOnly`. Fleet refuses to install on that allocation, to power it,
  to attach its interfaces and to wipe it, so binding admits no operation.
  The allocation pins an empty drive manifest: Fleet accounts for none of
  the server's drives, so a drive the cleaning policy does not cover does
  not block the binding.
  The Machine reports `Bound` true and `Ready` false with reason
  `AllocationOnly`.
- **Release without a wipe.** An allocation-only allocation goes through the
  same gated release. Its `Cleaning` gate closes with no wipe when nothing
  ran on the server: the allocation records no boot claim, wipe or attached
  interface, and no installation, power operation or wipe under its
  authority was ever admitted. Custody then returns the Device to `None`,
  the quota claim is released and the allocation is `Released`.
- **A refused release.** If an operation was admitted under the allocation,
  nothing can clean the server, because the allocation pins no boot
  interface. The release is refused before anything changes: the allocation
  stays `Active`, custody keeps naming it, the quota and the Machine's
  finalizer stay, and the deleting Machine reports `Ready` false with reason
  `ReleaseUnproven`. The allocation's `Cleaning` condition says the same, with
  the operation, and the server status says that taking the server back was
  refused. Staff resolve the server.
- **Synthetic staging.** The manager's allocator treats every Device the
  synthetic site does not enroll as allocation-only. Such a Device is bound
  only after a provider reserves its capacity for the project.

The proof reads operation records, not custody. Custody admits staff power
and commissioning only while a Device has no holder, so staff cannot run one
on a bound server. An operation whose record was deleted is not seen. The
allocator, not custody admission, refuses hardware work for an
allocation-only allocation. See [Points for a person](#points-for-a-person).

#### Reclaim on reservation removal

**Implemented and verified** by tests against a real API server with the
simulator site. Only synthetic staging runs the reclaimer.

- **Policy.** `MachineCapacity.spec.reservationReleasePolicy` is `Retain`
  (the default) or `Reclaim`. It sits beside `reservedFor`, so the provider
  can change it on its own or in the same update that clears or moves the
  reservation, and it is still read once the reservation is gone. The
  registration webhook admits it as it admits a reservation change.
- **Rule.** An `Active` allocation marked `reservedOnly`, whose capacity's
  `reservedFor` no longer names the allocation's consumer and whose policy
  is `Reclaim`, is released. Nothing is released under `Retain`, while the
  reservation still names the consumer, or for an allocation not made
  through a reserved-only offering. A reservation moved to another project
  releases the first project's allocation; the server then goes to the new
  project's Machines through the ordinary allocator.
- **Reclaimer.** One controller in the manager, under its leader lease,
  evaluates the rule. It watches the provider project's MachineAllocations,
  MachineCapacity spec changes and DeviceCustody, and retries an unfinished
  release with backoff, and a stopped one every ten minutes. It reads only those provider objects, through to
  the API server, so nothing a consumer writes can cause or block a reclaim.
- **Release.** The reclaimer records the condition `Reclaimed` (`True`,
  reason `ReservationReleased`) on the allocation, then runs the same
  release as a deleted Machine: custody, the allocation's phase, the wipe or
  the allocation-only proof, and the quota claim behave the same way. An
  allocation-only release that is refused leaves the allocation `Active`
  with `Reclaimed` `False`, reason `ReleaseUnproven`. Like any
  allocation-only release, a reclaimed allocation-only server is not wiped:
  once released it is Available again with whatever its disks hold, and the
  next project it is reserved for can bind it.
- **Put back in time.** If the reservation names the consumer again, or the
  policy returns to `Retain`, before the release moved the allocation to
  `Releasing`, the next evaluation removes the condition and the allocation
  keeps the server. Once the allocation is `Releasing` the release finishes
  whatever the reservation says, because custody release is one-way. The
  reservation is left as the provider wrote it, so the project's next
  Machine can bind the server.
- **The customer's Machine.** Fleet does not delete it or write anything in
  the customer project except the Machine status it already owns, and the
  quota claim release that every release performs. The Machine reports
  `Bound` and `Ready` `False` with reason `ReclaimedByProvider`, phase
  `Pending` and no allocated hardware. The released allocation is named for
  the Machine and is terminal, so the Machine is never bound again, even if
  the server is reserved for its project again, and the reason stays: the
  handler reads it from the allocation before it checks any grant. Deleting
  the Machine then completes at once. Its Installations that never ran fail as
  [`ServerTakenBack`](README.md#a-server-taken-back).

### External workloads

**Implemented and verified** by tests against a real API server.

A server can run a workload Fleet did not install, such as a node of a
running cluster, long before any capacity [adopts](#adopted-capacity) it.
Custody then has no holder, which would admit staff work and erase the
workload. `Device.spec.externalWorkload` records that state on the server
itself, so it needs no capacity, reservation or cleaning policy.

- **The mark.** `state` is `Running` or `Ended`, with a `revision`, a `reason`
  and an optional `reference`. Staff write it with the permission that edits a
  Device. Fleet never sets it, and writing it sends nothing to the server.
- **It cannot be removed.** CEL refuses a removal and requires each change to
  raise `revision` by exactly one, so a client that does not know the field
  cannot drop it. Staff clear it by setting `Ended` with a new reason.
- **What is refused while it is `Running`,** with reason `ExternalWorkload`:
  every staff operation the adoption fence refuses (commissioning, power, disk
  wipe and installation), and a `DeviceWipeRequest` or a
  `DeviceReleaseRecovery`, when it is decided and again when each of its wipes
  is admitted. The coordinator reads the Device again before it writes custody
  and decides again if it changed.
- **Other records of the server.** The same refusals apply to any Device that
  shares the marked one's serial number or system UUID, even when the marked
  one is `Retired`. A placeholder serial number matches nothing.
- **Customers.** The capacity reads `Available` `False`, and an allocation that
  has not claimed the server is withdrawn, unless it adopts the server. The
  claim reads the mark again.
- **A server a customer already holds is not protected.** The customer asked
  for that work, so their installations, power operations, release and
  reclaim go on. Mark a server before anyone holds it.
- **The staff portal** offers no qualification, wipe or power action on a marked
  server, and its status keeps a duplicate record or a discovery problem as
  the second reason.
- **What still works.** BMC discovery and BMC resets, which do not touch the
  host, and adoption with everything the adopting customer does afterwards. A
  release of the adopted server still wipes it.
- **After such a release** the mark still reads `Running`, so staff work and new
  allocations stay refused until staff record `Ended`.
- **Limits.** The mark does not stop an operation admitted before it, and a
  Device deleted and created again starts without it. A manager from before
  the field ignores it, so roll out the CRDs and every manager before you
  rely on it. A rollback of the manager removes the protection, and one of the
  CRDs also drops the stored marks at the next write of each Device. A claim
  that lands in the moment between the claim's read and its write is not
  caught, so check the holder after you set the mark.

### Adopted capacity

**Implemented and verified** by tests against a real API server with the
simulator site. No run at a site or on hardware exercises it yet.

Adoption brings a server that already runs a customer's workload, installed
by another tool and never commissioned by Fleet, under a Machine of that
customer's project, with no hardware effect. It adds no kind: it is a marker
on the capacity, and the reserve flow's Machine binds it. The zero-effect
rule covers the adoption window, from the marker until the bind. After the
bind the customer powers, restarts and reinstalls the server as on any bound
Machine, and Fleet still starts nothing on it by itself.

- **The marker.** `MachineCapacity.spec.adoption` is `{hardware}`: the CPU
  architecture and cores and the memory capacity staff declare, with any
  other hardware detail. BMC discovery records no CPU or memory and Fleet
  has inspected nothing, so the declaration is what a profile is matched
  against and what the Machine reports. Registration admission accepts it
  only by an update of attached capacity that is `Disabled`, reserved for a
  Project, with the `Retain` reservation release policy and a cleaning
  policy that resolves, while no allocation that is not `Released` names the
  capacity and no allocation ever adopted that Device incarnation. While it
  is set the capacity stays `Disabled` and `Retain`. It cannot be set,
  changed or cleared while an allocation holds the capacity; the
  reservation can still be cleared or moved, and the bound Machine keeps
  its server.
- **Who binds it.** Only a Machine of a reserved-only offering of the
  project in `reservedFor`. The allocator looks for such a Machine's adopted
  capacity first, by name, in its offering's pool and Location, and binds it
  without an offer: no `Prepared`, `Healthy`, `Available` or `Enabled`. It
  keeps every other check a candidate passes: an `Active`, identified
  Device of the registered incarnation, custody with no holder and no
  active operation, no allocation still naming the Device, no shared
  identity, every site serving it reporting that its release wipe erases
  the drives the release would plan, and the declared hardware matching the
  Machine's profile. The
  normal search never offers adopted capacity, ordinary Machines of the
  project included, and another project's Machine never binds it. The
  quota claim is taken as for any Machine.
- **What the allocation pins.** The allocation records `adoption`, a copy
  of the capacity's, so later capacity edits cannot change how it is
  treated. It pins the cleaning policy, the drive manifest from discovery
  (at least one drive) and the boot interface the release wipes through.
  It pins an install target only from the disk staff declared for this
  server: under `--physical-customer-lifecycle`, the target disk serial and
  boot interface in `spec.httpsInstall`, which must name exactly one drive
  discovery lists, and the boot MAC. The target is staff-declared and
  checked against discovery, not chosen from it. Adopted capacity with no
  `spec.httpsInstall` under that flag, or whose declared serial is not one
  covered drive, is not bound; a Device the synthetic site does not enroll
  is not bound either. Without the flag nothing declares a target, and the
  allocator's global target disks, which name disks of servers Fleet
  provisioned, are never used for an adopted server, so a reinstall is
  refused (`ErrAdoptedNoTarget`, reason `UnsupportedInstallation`) until
  staff declare one. It pins no clean handoff: the disks hold the
  customer's own workload, and the wipe a handoff proves would destroy it.
  It also pins the Machine's generation, `spec.restartRequest` and
  `spec.powerState` at the bind, and the names of the Installations that
  already name the Machine (`installationsAtBind`), which the allocator
  needs from its caller before it binds adopted capacity. The caller reads
  those names from the consumer project past any cache. Adopted
  capacity that cannot be bound is skipped and the reasons are kept with
  the `InsufficientCapacity` error. A block that clears by itself, such as
  custody not yet free or the Device not yet `Active`, makes the Machine
  wait for its adopted server: it does not search on, so it never binds an
  ordinary reserved server in its place, and the reason is in the Machine's
  pending condition. A block that needs staff, such as a declaration that
  does not match the profile, is skipped and the search goes on.
- **No effect from the bind.** Custody claims the Device for the
  allocation with the ordinary `Claim`, which needs no commissioning
  evidence or wipe, also under `--physical-customer-lifecycle`. The holder
  `Allocation` refuses staff commissioning, power, wipes and installations.
  Binding creates no operation, boot claim or network attachment. A
  bound Machine's automatic effects are its network attachment and the
  power its spec states, and an adopted Machine gets neither by binding:
  the allocator serves `powerState` only once the customer has changed it
  from the value the allocation recorded at the bind, and the restart
  request the Machine carried at the bind asks for nothing. A Machine
  created with `powerState: Off` therefore leaves a running server on,
  however many restarts or other updates follow; its customer changes
  `powerState` to ask. Fleet has no automatic initial installation: it
  refuses `spec.initialInstallationRef`.
- **The customer's requests after the bind.** A change of `powerState`
  creates one power operation, and each new `spec.restartRequest` one
  restart, as for any Machine (see [Customer power](#customer-power)).
  Custody's power checks apply unchanged: the recorded system UUID,
  current discovery from the BMC endpoint, and the offered reset types. An
  Installation the customer creates after the bind is admitted through the
  same gates as on any bound Machine; the table below lists them.
- **Installations asked for before the bind never run.** A customer may
  create an Installation while its Machine waits, without knowing the
  Machine will hold a server that runs a workload, and Fleet runs nothing on
  that server that its owner did not ask for after the bind. The
  Installation is in the consumer project and the allocation in the provider
  project, which can be another API server, so no creation times are
  compared. Two records on the allocation name the Installations to refuse.
  The immutable `spec.installationsAtBind` lists the Installations that
  named the Machine when its handler read them, just before it created the
  allocation. An Installation created between that read and the create is
  not in it, so the handler lists them again once the allocation exists, in
  the same reconcile, and writes that list once to
  `status.installationsSeenAfterBind` with the resource version it read.
  The API server refuses any change to that list once it is written. An
  Installation named in either record is refused for good, reason
  `CreatedBeforeAdoption`, whose message tells the customer to create a new
  Installation under a new name that
  [says it may erase the workload](#installing-over-an-existing-workload). A new Installation under an old name is
  refused too, and so is one created after the bind but before the second
  list, which costs its owner a new Installation and never runs anything
  unasked. Until the second list is written, as after a lost write or a
  manager that stopped between the create and the list, the first
  Installation read takes and writes it, then judges against it: a failed
  read or write is retried and installs nothing, and a caller that cannot
  read the consumer project refuses. An allocation of the adoption release
  before the spec record existed has no Machine generation and is judged by
  the second list alone, taken at its first Installation read. A Machine
  binds adopted capacity only through a reserved-only offering, so only
  such a Machine's handler reads its Installations before the bind.
- **Network attach stays refused.** Fleet does not attach an adopted
  server's interfaces until the system that manages its switch ports hands
  them over, because attaching sooner would create a second writer. The
  allocator refuses with `ErrAdopted`. A Machine that requests
  interfaces still passes the network check before it binds, then reports
  `NetworkReady` and `Ready` false with reason `AdoptedNetworkNotAttached`.
  One constant, `AttachesAdopted`, lifts the refusal in the allocator and
  the Machine's status together once the ports are handed over.
- **Status.** A bound adopted Machine with no interfaces reports `Bound`
  true, `NetworkReady` true and the declared hardware. It reports `Ready`
  true with reason `Adopted`, phase `Ready`, only while the latest BMC
  discovery attempt of the server succeeded (`Discovered` true) and
  matched the server's identity (`IdentityMatched` true), both current for
  the Device: at its generation, or at the one discovery recorded when only
  `spec.addresses` changed since (see
  [address edits](README.md#physical-inventory-subset)). Otherwise it
  reports `Ready` unknown with reason `AdoptedUnobserved`, phase `Pending`. Fleet did not install the
  workload the server runs and does not vouch for it; the reason says so,
  and `Ready` says only that Fleet can see the server.

  `Ready` follows events, not the clock. Every discovery attempt, a failed
  one included, writes the Device's status, and a Device status change wakes
  the consumer's Machines through the provider event watch, so a failed
  attempt turns `Ready` unknown and a later success turns it true again.
  The limit is that the status says nothing about its own age: if the
  discovery process stops running altogether, no attempt is written, and
  `Ready` keeps its last computed value until the next event. Custody
  admission still re-checks discovery freshness before any effect, so
  nothing unsafe follows from it.
- **Before the Machine binds.** From the moment staff set the marker until
  a Machine binds the server, custody has no holder, which would admit staff
  commissioning, power, disk wipe and installation and destroy the workload
  the marker protects. The custody coordinator therefore refuses every staff
  operation on a Device whose capacity carries `spec.adoption`, with reason
  `AdoptedDevice`, until a `Released` allocation that adopted the Device
  incarnation exists, since its release wiped the server. To work on the
  server first, staff clear the marker. The coordinator reads MachineCapacity
  for this and waits when it cannot read it, so its role needs get, list and
  watch on `machinecapacities`. A marker set between the check and the write
  of custody is not caught; the window is one reconcile.
- **Release always wipes.** An adopted allocation is never allocation-only
  and never takes the release without a wipe: it runs the ordinary gated
  release, and its `Cleaning` gate closes only after a `DeviceWipe` under
  the pinned policy succeeds. A plan that covers no drive does not close it.
  Power operations and installations after the bind change neither the
  wipe nor the fence below: the release waits for them to end, as any
  release does, and the projector reads only the allocations that adopted
  the Device and the commissioning after them.
- **Back to the pool only through commissioning.** Commissioning evidence
  older than the adoption says nothing about the server. The capacity
  projector reads every allocation that adopted the Device incarnation, in
  any phase, and keeps `Prepared` `False` with reason `Adopted` until a
  commissioning that finished after the latest one passes. The adoption is
  fenced against binding again: a Device incarnation that was adopted once
  is never adopted again, by the allocator or by admission. Staff clear the
  marker, commission the server and put it on sale. A Released adopted
  allocation is the only evidence of the adoption, so it must not be
  deleted: removing it frees the server for adoption again and lets the
  commissioning that predates the adoption prepare it. An adopted allocation
  that never held the server, because its Machine was deleted before custody
  was claimed, is deleted by its release instead of Released, so it blocks
  nothing. The projector compares the allocation's creation time, from the
  API server, with the commissioning's finish time, from the coordinator,
  so it assumes the two clocks agree to within a second.
- **Two adopted servers in one project.** Adoption does not pin a Machine
  to a server. With two adopted servers reserved for one project, which
  reserved-only Machine binds which server is not fixed: each Machine takes
  the first adopted server, by capacity name, that it may bind.

The gates a customer Installation passes on an adopted Machine:

| Gate | On an adopted Machine |
| --- | --- |
| The Machine holds an `Active` allocation | Unchanged. |
| Allocation-only refusal | Does not apply: an adopted allocation is never allocation-only. |
| Created after the bind | Required. An Installation that existed when the Machine was bound, or that the allocation cannot show was not, is refused `CreatedBeforeAdoption` and nothing is created. |
| Intent to erase the workload | Required until an installation has succeeded on the server: `expectedPredecessor.type` must be `ExistingWorkload`. `None` is refused `WorkloadNotAcknowledged` and nothing is created. See [Installing over an existing workload](#installing-over-an-existing-workload). |
| Predecessor and image resolution | Unchanged. Once an installation has succeeded, the next one must name it. |
| Image compatibility (architecture, firmware mode, bootstrap) | Checked against the declared hardware. Without a declared firmware mode, an installation is refused `ImageIncompatible`, except under `--physical-customer-lifecycle`, which assumes UEFI as for any server. Staff declare `firmware.bootMode` to allow it. |
| Commissioning evidence and `Prepared` | Not an installation gate for any Machine: they gate the offer, which adoption skips. |
| An install target declared for the server | Required. Without one the Installation is refused `UnsupportedInstallation` and nothing is created; the allocator's global target disks are never used. |
| `httpsInstall` target: one covered drive with the target serial, a unicast boot MAC | The serial and boot interface staff declared in `spec.httpsInstall`, pinned at the bind after checking the serial against discovery's drive list; checked again by custody at admission and dispatch. |
| Current storage against the pinned drive manifest | Unchanged. |
| Clean handoff (a wipe after the last tenant) | Admitted without one for an adopted allocation: the disks hold the same customer's workload. A handoff that is recorded is always checked. |
| Delivery method offered and qualified | Unchanged: the qualification annotation on the Device. |
| Boot address claims and network boot | Unchanged. |
| Bootstrap data | Unchanged. |
| Custody holder and the queue behind other operations | Unchanged. |

### Installing over an existing workload

**Implemented and verified** by tests against a real API server, with no
hardware.

An adopted server runs a workload that no Installation names, so a request
cannot name it as the one it replaces. The request says it like this:

```yaml
spec:
  machineRef: {name: worker-01}
  imageRef: {name: debian-12}
  expectedPredecessor: {type: ExistingWorkload}
```

| Server | `expectedPredecessor.type` | Result |
| --- | --- | --- |
| Adopted, no installation has succeeded on it | `None` | Refused `WorkloadNotAcknowledged`, with `status.outcome.diskEffect: NothingSent` |
| The same, also after an install that failed and may have written the disk | `ExistingWorkload` | Installs, if every other gate passes |
| Any, with a current installation | `None` or `ExistingWorkload` | Refused `PredecessorMismatch`. The request must name that installation |
| Not adopted, nothing current | `ExistingWorkload` | The same as `None` |

- **It opens no other gate.** A request made before the bind is still refused
  `CreatedBeforeAdoption`, and one on a server with no declared target disk
  `UnsupportedInstallation`.
- **Fleet reads the adoption from the allocation,** which never changes it. So a
  Machine that reports `CustodyLost` gets the same answer. A client cannot see
  the adoption then, and `ExistingWorkload` is safe to send on any server.
- **Only recorded workloads count.** Fleet does not detect a workload that staff
  did not record as adopted.
- **Why a type and not a field of its own.** An older manager ignores a field it
  does not know. It refuses this type, because it takes only `None` when the
  Machine has no current installation. The name of the SSH key
  [bootstrap reference](machine-images.md#ssh-public-keys) works the same way.

**Rollout.** In this order:

1. The Installation CRD. An older one refuses the type when the request is
   created, and stores nothing.
2. Every manager. An older one refuses `ExistingWorkload` for good, as
   `PredecessorMismatch`, and its message suggests `None`. On that manager `None`
   erases the workload, so do not send customers to the new type before this step
   is complete.
3. The clients that send the type, such as `datumctl metal`.

A `datumctl metal` from before this type sends `None`, even when it has a
`--replace-workload` flag. From step 2 it cannot install on an adopted server
until an installation has succeeded there. Tell its users to update: the refusal
says so too. It can still install on every other server.

The protection starts with step 2. While any older manager can still run, it
installs a `None` request over the workload as before.

**Requests in flight** on an adopted server when the new manager starts:

- One with `None` and no `DeviceInstallation` is refused
  `WorkloadNotAcknowledged`, also when it was waiting. The customer creates a new
  one.
- One that already has a `DeviceInstallation` goes on, even if custody has not
  admitted it yet. The new check does not stop it.

An older manager can create such a `DeviceInstallation` until it stops. So list
them before the rollout, and again after the last older manager has stopped: those
that have not ended, whose allocation has `spec.adoption`, and whose Installation
says `None`. Ask the customer whether each one should run. For one that should not:

- **Before custody admits it** (no `status.admission`), move its Device to
  `Decommissioning`. Custody then ends the operation as `DeviceNotActive` instead
  of admitting it. It ran nothing, and the Installation reports the disk
  `Unchanged`. One that waits for other work or for a site ends only when its turn
  comes, so leave the Device there until the operation is `Failed`. Then move the
  Device back to `Active`. In between, no other install on the server is admitted.
  The Machine can report `AdoptedUnobserved` until BMC discovery has read the
  server again.
- **Custody can admit it first.** Check `status.admission` after the change. If it
  is set, move the Device back to `Active` at once, and expect the installation to
  run. Fleet cannot recall one that its site already has, and holds back one that
  was not delivered yet until the Device is `Active` and BMC discovery has read it
  again. One held back can end at its deadline, and then reads as one that may
  have changed the disk.
- **Do not delete the operation.** No packaged role can, an older manager would
  create it again, and the customer would read that the disk may have changed.

**Rollback.** An older manager installs `None` requests over the workload again.
It refuses `ExistingWorkload` requests that have no `DeviceInstallation`, and
finishes those that have one. Keep the CRD: with the earlier one, nobody can
create the type, and status writes to stored requests that have it were not
tested.

### Machine deletion and protection

**Implemented and verified** by tests against a real API server. Not verified
against a running Milo.

The finalizer `fleet.datumapis.com/machine-protection` holds a Machine until
its server, quota claim and network attachments are released. The manager adds
it before it allocates (the creator webhooks also add it on create where they
are installed) and removes it once the release has finished. Deleting a
Machine is how a customer gives a server back.

**Only the manager removes the finalizer.** The consumer and claimant roles
hold `update` and `patch` on Machines, so RBAC cannot stop a removal.
Admission does, matching the username as RBAC would:

| Mode | Guard | Admitted remover |
| --- | --- | --- |
| Production Milo root (`config/milo`) | The Machine protection webhook, `config/components/machine-protection-admission`, served by `fleet-registration` at `/validate-machine-protection`. Only updates that remove the finalizer are routed, fail-closed. | The username in `fleet-registration`'s `--machine-power-writer` flag, the manager's Milo identity. Unset, every removal is refused. |
| Plain clusters (`config/overlays/management-plane`) | The ValidatingAdmissionPolicy `fleet-machine-finalizer-protection` | The manager's service account |
| Synthetic Milo root and multi-plane local Milo | None | Anyone who can update the Machine. The release below still runs. |

Update, every kind of patch, apply, and a change made while the Machine is
being deleted are all refused, whether or not a finalizer of the caller's own
takes its place. A status write cannot change finalizers. Finalizers other
than Fleet's stay the caller's to add and remove, including the ones a
foreground or orphan delete adds. A Machine that never got the finalizer
deletes at once.

Staff have no exemption. To take the finalizer off by hand, someone who
administers the root must first remove the guard.

**A Machine that is gone is released anyway.** If a Machine disappears while it
still holds something, the manager runs the release a deleted Machine gets: the
same gates, the same wipe, custody back to `None`, then the quota claim.

- It starts only when a read that bypasses the cache says the Machine of that
  name is missing, or has another UID. Any other answer releases nothing,
  including a project that does not serve Machines.
- It is woken by the Machine's delete event, by the consumer project engaging,
  and by the provider project's allocation and custody events, which a starting
  manager lists once. There is no periodic re-sync.
- Nothing is released for a project that is not engaged, that is deleted, or
  that was recreated under the same name.
- What cannot be shown clean stays held, as in any release: an allocation-only
  allocation with an admitted operation, a wipe that does not succeed, or
  missing custody.
- A quota claim with no allocation is released only on the Machine's delete
  event. A manager that was not running then does not find it later.

### Quota claim

`internal/milo` creates a Milo `ResourceClaim` named `fleet-machine-` and the same
16 hex characters, in the Machine's namespace. Release deletes it and waits until
it is gone. No mode in this repository has Milo quota. The claim is **implemented
and verified** by unit tests, but **implemented and inert** end to end: no run
exercises it.

### Delivery and the coordinator loop

`internal/delivery` builds each assignment from custody's active operation and
the operation spec exactly as admitted. Custody records the site that served the
Device at admission, and the assignment is delivered only to that site, once the
admission is copied to operation status. It collects results and accepts them by
fence. A Device can
[move to another site](../operations/site-execution.md#moving-a-device-to-another-cell).
The coordinator loop runs reconcile, deliver and collect. The coordinator
configuration names the sites that serve each Device.

### Identities

Every mode uses three identities, one per component:

| Identity | Writes |
| --- | --- |
| The custody coordinator | Custody, operation status. It is the only custody writer. |
| The Metal provider | MachineAllocations and DeviceInstallations |
| The release controller | DeviceWipes |

An operation's creator is the identity a `SelfSubjectReview` reports.

- **Standalone** enforces the same creator rule as the webhook with a
  ValidatingAdmissionPolicy (`config/standalone/site.yaml`).
- **The production Milo root** (`config/milo`) includes the device-operations
  component, with the creator webhook served by `fleet-registration`.
- **The synthetic Milo root** (`config/milo-synthetic`) includes the kinds,
  ProtectedResources and roles, but not the webhook, because it installs no
  registration webhook.
- **The multi-plane local Milo** enforces the CRD rules but registers no creator
  webhook. This is a gap. See [Points for a person](#points-for-a-person).

### Sites

- **The simulator is a site.** `cmd/fleet-simulator` serves a site HTTP API
  (`internal/site/siteapi`). Its workers (`internal/site/simwork`) keep the
  simulated server in fenced records in the site store.
- **The local VM site** (`internal/site/vmwork`) ports the old executor. It
  gives each installation an exclusive disk. It proves the installer boot with one
  console receipt, and in PXE mode also with boot deliveries and a DHCP lease. It
  then does a disk boot. A boot is started once, and a resumed worker observes it.
  The boot server serves only an open admission at the Device's stored fence. A
  wipe deletes every installation disk of the Device.
- **The Redfish workers** (`internal/site/redfishwork`) are live. Each reads the
  Device's own credential Secret by the [BMC discovery](../operations/bmc-discovery.md)
  contract. There is no shared credential. The boot server and the synchronized
  DHCP feed read the site store.
- **Fixture access and discovery** (`internal/site/fixture`) serve synthetic
  Devices that have no BMC. Access checks the enrollment against the snapshot.
  Fixture discovery writes Device status the way BMC discovery would. Who writes
  it depends on the mode; see [Modes](#modes).

### Boot delivery methods (prototype)

A prototype of [#227](https://github.com/datum-cloud/fleet/pull/227). The
operations guide describes how it runs in the [Redfish lab](../operations/redfish-lab.md#virtual-media-suite-prototype).

- **Every installation records its method.** `spec.delivery` names
  `NetworkBoot` or `VirtualMedia`, and for virtual media the central media
  service, the address mode, the fetch and report windows, and the
  Machine's report address. The Metal provider claims that address from the
  same source as a network boot's provisioning address, and admission checks
  it is still bound to the operation's own claim. The media service takes the
  first-boot report only from it. A virtual
  media installation's deadline is the sum of its windows.
- **Sites declare their methods in their enrollment.** Each site's
  enrollment lists its methods in its order of preference. The site reports
  that declaration with its fence report, and `custody.Sites` returns it
  through `DeliveryMethods`. The coordinator keeps no copy. Admission sees
  the methods every serving site offers, and the Metal provider selects from
  the same report. A site that has not reported a current, valid
  declaration decides nothing: admission leaves the operation `Pending`, and
  the provider creates no installation until the site reports one.
- **Admission checks the method** under the custody update: offered,
  qualified, consistent with the other inputs, and every installer download
  pinned by digest. The admission snapshot records the method.
- **Wipes and commissionings need network boot.** Both only network-boot,
  so admission refuses either with `DeliveryMethodNotOffered` unless every
  serving site offers network boot. The Metal provider makes no release wipe,
  and claims no boot address for one, at a site that does not offer it, and
  the release reports why. A site that declares only virtual media, or
  nothing, therefore never uses its DHCP, boot addresses or boot NIC
  attachment.
- **Burn-in timing stays network boot only.** Burn-in starts when the boot
  server finished delivering the image, from its `write-complete` lines.
  Virtual media writes none: the central media service records the BMC's
  fetches. No burn-in runs over virtual media, because commissioning
  records no delivery method and admission refuses it without network boot.
- **Workers dispatch on the method.** The Redfish install worker hands the
  install to the method's own steps; network boot is unchanged. The local
  VM and simulator workers refuse any method but network boot.

### Federation

`internal/coordination` carries one site assignment per `MachineAllocationHandoff`
(`spec.device` and `assignmentJSON`), or a request for a Device's fence report.
The cell's site process writes the fence report and the stored result to the
handoff's status. A result that the status already carries for the assignment
stands, and the site does not write another over it. The coordinator accepts
only this cell's observation of exactly the
assignment the handoff carries. It then labels the handoff answered, and the cell
forgets its copy of the result.

The site process starts each delivered assignment itself. It starts nothing
for a handoff that is not for this cell, or for an assignment below the
Device's stored fence. The private custody namespace on the hub host is gone.

### Modes

| Mode | Where the coordinator runs | Site | Fixture discovery writer | Status |
| --- | --- | --- | --- | --- |
| Standalone smoke | A Deployment | The simulator | The simulator site | **Implemented and verified** by `task standalone:test`. The phases run as the Metal provider, with the coordinator's and release controller's tokens. |
| Synthetic staging | `fleet-manager`, under its leader lease | The simulator | The manager | **Implemented.** The manager's flag handling is unit tested. No run in this repository exercises it. |
| Multi-plane, local VM and Redfish | A workstation process for the run (`hack/multiplane/coordinator.sh`) | The cell, over Karmada | A separate discovery identity on the workstation | **Implemented and verified** by both runs. |

- **Synthetic staging.** The manager runs the coordinator loop and fixture
  discovery. Its flags are `--synthetic-coordinator-client-cert-dir`,
  `--synthetic-release-client-cert-dir`, `--synthetic-site-enrollment-file` and
  `--synthetic-device-namespace`. The coordinator and the release controller
  each sign in to Milo with their own client certificate, on the manager's
  endpoint and server CA and without its credentials. The overlay mounts two
  environment-supplied cert-manager Secrets,
  `fleet-custody-coordinator-client-cert` and
  `fleet-release-controller-client-cert`, each with `tls.crt` and `tls.key`,
  and a `fleet-synthetic-site-enrollment` ConfigMap. The ConfigMap in the overlay
  holds a synthetic placeholder, and an environment replaces it. The enrollment
  may be empty (`{}`), which leaves the synthetic site serving no Device. An environment
  must also make sure its records exist and create the two client-certificate
  identities; see [Points for a person](#points-for-a-person).
- **Multi-plane.** The provider project gets the inventory and custody CRDs and one
  token per component. The lab BMC serves TLS with a key generated per run, and
  each Device's credential carries that key's digest as its pin. Real BMC
  discovery is not part of the run. This is a lab gap. One lab BMC serves both
  targets with one key, and custody refuses a key that two active Devices
  record, so only target A is a Device. Target B stays enrolled at the site,
  with its own credential, to prove isolation.

### Machine power

The manager's `PowerProjector` is the only writer of `Machine.status.power`.
`state` is the newest reading that counts, whatever its age, and `Unknown`
only when none counts. `observedAt` is when that reading was taken, to the
second. A reading older than 10 minutes is stale: it keeps its value, clients
mark it from `observedAt`, and Fleet decides nothing on it. A Machine with no
active allocation has no power. The harness runners call the same projection.

The projector takes the newest of three readings, a tie going to the
operation and then to the power read:

| Reading | Written by |
| --- | --- |
| The final reading of custody's last operation | The coordinator. Until every result carries a final reading, only a succeeded power operation has one, the state its evidence proved. |
| The power-only read, `status.discovery.power` on the Device | BMC discovery, every 5 minutes for a server whose custody names an allocation. See [the power read](../operations/bmc-discovery.md#the-power-read). |
| The full read, `status.discovery.inventory` | BMC discovery, hourly and once after an operation that proved no power |

A reading counts only if it is `On` or `Off` and came from the Device's
current BMC endpoint; a discovery reading must also name the recorded system.
When any operation finished at or after the newest discovery reading, and its
final reading does not win, power is `Unknown` until the server is read
again, because that operation may have changed it. `bootOverride` comes from
the newest discovery read that counts. The Machine omits it when the BMC
reports an `enabled` value other than `Disabled`, `Once` or `Continuous`; the
Device keeps the value as read.

In the manager, custody, allocation, power operation and Device events in
the provider project wake the consumer's Machines. The projector also names
a wake for the moment its reading turns stale and for the `PowerPending`
warning, which the Machine's own controller serves, so no loop reads every
Device for them.

#### Why a power request waits

The projector also writes the Machine's `PowerRequestFulfilled` condition. A
Machine that asks for nothing does not have it. It follows the latest request:
it changes when the request is fulfilled, replaced or withdrawn, and
`observedGeneration` is the Machine generation it describes. Withdrawing a
request removes it, after any operation that already carries the request ends.

| Status | Reason | Meaning |
| --- | --- | --- |
| `True` | `Fulfilled` | A current reading shows the setting, or the latest restart was carried out. |
| `False` | `InProgress` | Fleet is carrying out the request. |
| `False` | `Retrying` | The last attempt to apply the setting ended without it shown, or the server left the setting soon after; Fleet tries again. The message says why. |
| `False` | `WaitingForOtherWork` | An installation, wipe or session holds the server first. |
| `Unknown` | `WaitingForPowerReading` | Fleet has no current reading of the server's power: none, or a stale one. |
| `Unknown` | `ServerNotResponding` | The same, because discovery reports `BMCSystemUnanswered` or `BMCRedfishStuck`. |
| `False` | `WaitingForProvider` | Staff must fix the server's records or BMC key first. Fleet tries again. |
| `False` | `NotSupported` | The server does not offer the action, or Fleet does no work on it. |
| `False` | `Refused` | The manager could not create the operation. The next event asks again. |
| `False` | `Failed` | A restart ended without restarting the server. |
| `Unknown` | `ResultUnknown` | A restart ended and nothing proves what it did. |

A customer reads this condition, so its messages are fixed text. They name no
server, address, operation or person, and quote no internal error. The operation
keeps the internal reason and message for staff. A test fails when a reason that
a power operation may carry has no customer answer.

#### The one writer of power

Admission keeps power to that one writer. RBAC alone cannot: Milo authorizes a
status write with the Machine's `update` and `patch` permissions, which the
consumer and claimant roles hold, and the manager's other status writers share
the projector's identity.

| Mode | Guard | Writer |
| --- | --- | --- |
| Production Milo root (`config/milo`) | The Machine power webhook, served by `fleet-registration` at `/validate-machine-power`. Only status writes that change `status.power` are routed, fail-closed. | The username in `fleet-registration`'s `--machine-power-writer` flag: the manager's Milo identity. Unset, every power change is refused. Set it before a power projector runs against this root. The same flag names the only remover of the [Machine protection finalizer](#machine-deletion-and-protection). |
| Standalone (`config/standalone`) | A ValidatingAdmissionPolicy on `machines/status` | The smoke runner's service account, which runs the projector for its fixtures |
| Synthetic Milo root and multi-plane local Milo | None. Neither runs `fleet-registration`, and Milo ignores policies stored in a project. RBAC grants Machine status only to the manager, but the consumer roles' `update` permission still reaches it. | See [Points for a person](#points-for-a-person) |

The webhook compares `status.power` only. `PowerRequestFulfilled` has the
protection of every other Machine condition.

Who can write Machine status, and who can change power:

| Identity | Machine status | Power |
| --- | --- | --- |
| The manager: the power projector, the staging handler and the requested-hardware projector | All fields | The only writer, once the flag names it |
| The standalone smoke runner | Its fixture Machine | The only writer in standalone |
| Milo consumer and claimant roles | All fields, through `update` and `patch` | Refused |
| The Metal provider and allocator, the release controller, the custody coordinator, discovery, the inventory and operation roles, Karmada and federation | None | None |

Within the manager, the staging handler, the requested-hardware projector and
the runners carry power forward unchanged; admission cannot tell them apart
from the projector. A render check over every root in `config` fails if any
other Kubernetes role gains Machine status writes, or any other Milo role gains
a Machine status, update or patch permission. It covers Installation status the
same way.

#### The one writer of Installation status

Milo authorizes a write to an Installation's status the same way, so the
consumer and claimant roles can write the status of their own Installations.
`config/components/installation-status-admission` closes that. Its webhook,
served by `fleet-registration` at `/validate-installation-status`, admits a
write to `installations/status` only from the identity in
`--machine-power-writer`, the manager's. It covers all of the status, not
selected fields. Customers still write the Installation itself: that write is
not routed, and the API server ignores any status in it, because the CRD
declares the status subresource.

The component is opt-in, and no root here includes it. Without it, consumers
can still write Installation status. Register it last, in this order:

1. Run a `fleet-registration` that serves the path on every replica. An older
   one answers 404, which refuses every status write.
2. Set `--machine-power-writer` on every replica to the username Milo reports
   for the manager. Unset or wrong, the manager's own writes are refused. If
   the manager already writes `status.power` through the
   [power webhook](#the-one-writer-of-power), the value is right.
3. Patch the webhook as the power webhook is patched: a URL that Milo's root
   API server reaches, and the serving CA in `clientConfig.caBundle`. On the
   same host and port, the API server presents the client certificate it
   already uses there, which `--client-identities` must name.
4. Add the component to the Milo root, after the `fleet-registration` rollout
   is healthy. Its readiness probe checks TCP only, so it does not prove that
   the webhook answers.
5. Check with server-side dry runs, which reach the webhook. A status write by
   a customer is refused with `only the Fleet manager writes Installation
   status`, and the same write by the manager's identity is admitted. If the
   manager's write gets that refusal too, `--machine-power-writer` is wrong:
   delete the webhook configuration, fix the flag, and register it again. A
   failure to call the webhook means that the API server did not get an answer.

To undo it, remove the component and delete the
`ValidatingWebhookConfiguration` `fleet-installation-status` from Milo, which an
apply without pruning leaves behind. Confirm that it is gone before you roll
`fleet-registration` back.

The webhook fails closed, so while `fleet-registration` is down the manager
cannot write Installation status either:

- An installation whose operation exists runs to its end. The operation is in
  the provider project, which this webhook does not cover. The Installation
  keeps its last status until the service returns; then the manager's retry
  reports the result, with the time the operation ended.
- An Installation that Fleet has not recorded yet does not start. The manager
  records which Machine it is for in its status before it creates an operation.
- One already recorded, such as a reinstall that waited for the install before
  it, can still start, because that needs no status write. It reads `Pending`
  while it runs, until the service returns.
- A Machine whose Installation shows a login is not released, because the
  manager removes the login first. Its release goes on once the service
  returns.

The standalone root needs no such guard: its RBAC grants `installations/status`
to the smoke runner alone. The synthetic Milo root runs no `fleet-registration`,
so consumers there can still write Installation status. In the multi-plane local
Milo, customer tokens have no status permission.

### Deleted, with no compatibility

- The Secret-backed coordinator and its records, the private-record RBAC, the
  private namespace and its admission policy, and the manager's private-namespace
  plumbing (`--private-namespace` is removed).
- The executor client, the simulator store, the local VM and Redfish executors and
  their journals, and the shared Redfish credential.
- The old handoff `requestJSON` shape.
- The single-plane local VM harness (`hack/local-vm/run.sh`,
  `task local-vm:acceptance`, `cmd/fleet-local-vm`). The multi-plane local VM
  mode runs the same workers. This is a decision for a person; see [Points for a
  person](#points-for-a-person).

### Unchanged and still open

- Only isolated tests deliver bootstrap data to federated network-boot workers. See
  [OS images and bootstrap data](machine-images.md).

## Failure scenarios (Increment D)

Both multi-plane runs, local VM and Redfish, run the #174 acceptance tests
end to end. The [coverage
inventory](../../test/acceptance/coverage.md#device-custody-and-operations) maps
each test to its phase, and the [multi-plane
phases](../operations/multiplane.md#acceptance-phases) describe each one.

| Scenario | How the run produces it |
| --- | --- |
| Importing sends nothing | Checked before any allocation: no operation, assignment, journal entry or BMC effect |
| Staff access | A staff token in the provider project reads custody, and is forbidden everything else |
| Contention | Custody names the one MachineAllocation, the winner's |
| Tenant isolation | The losing consumer's project has no Device API, and an installation for its unheld allocation is refused before delivery |
| Deadline | The coordinator restarts with a short installation deadline for one admission, and a lab-only boot hook withholds every boot while it is armed, so the installer is never served |
| Machine deleted mid-install | The customer deletes the Machine; release holds the Device and waits for the installation |
| Pin mismatch | The Redfish probe connects with another key's digest and reaches no request |

The scenarios found two site gaps, both fixed:

- **A worker stopped at its deadline left its boot admission open** until the
  boot window expired, so the server could still fetch the installer after
  the operation had ended. Both workers now close it at the deadline.
- **The local VM wipe refused to run while a guest was up**, so it could never
  settle an installation stopped at its deadline, which leaves its guest
  running. The wipe now powers the guest off first, as a Redfish wipe does,
  and still refuses if the guest keeps running.

The shorter installation deadline is a flag of the acceptance binary's
coordinator, and only the deadline scenario sets it. The boot hook lives in
the acceptance binary's boot service, and only the local multi-plane site's
Flux source configures it, which no production root may reference.
`TestOnlyTheLabSiteSourceSetsTheWithholdHook` fails if any production root
references that source or any other package names it, and
`TestNothingElseInTheRepositorySetsTheWithholdHook` fails if any file outside
the docs, the acceptance binary and the lab steps names it, or the boot
service sets it more than once. The hook counts each boot it denies, and the
`deadline-failed` phase requires at least one denial, so a boot that never
arrived for another reason does not pass as withheld. The emulator lab's limits
are listed in the coverage inventory.

## Implementation decisions

Each decision lists the open point from the implementation brief it settles.

### Who created an operation (O14)

- The client sets `spec.creator` to its own username, and to its UID only when
  its credential carries one. A caller is identified by username, as Kubernetes
  RBAC identifies it, because some credentials, such as client certificates,
  carry no UID. The webhook rejects any other value and any change. That is
  how #174 at `d4d17f9` reads, so "clients cannot set the creator" becomes
  "clients can set only themselves". CEL also makes the creator immutable, as
  part of the spec.
- Milo's root API server calls the webhook, because Milo v0.32.5 does not
  evaluate admission policies stored in a project. The webhook reads the
  original caller from the admission request, with the project in Milo's
  extras, and refuses a caller outside the configured provider projects. It
  keeps no state, and reads nothing else except for the one review below.
- The existing `fleet-registration` server serves the webhook on its own
  path, `/validate-operation-creator`. It shares that server because the caller,
  the transport and the provider-project scope are the same, and the handler
  keeps no state. The production Milo root registers it (Increment C).
- The coordinator classifies a creator by configuration. Each service class,
  such as the Fleet provider for Metal or the release controller, maps to
  configured principals by username. A principal configured with a UID
  matches only a creator with that UID; one without a UID matches the username
  alone. Any other creator is staff. IAM decides which staff may create which
  kind, and the API server has already authorized the create. No identity is
  hard-coded.

### Naming a bootstrap Secret

Step 6 of the [cloud-init install
enhancement](../enhancements/install-cloud-init/README.md#implementation-plan). A `DeviceInstallation` may name a Secret in its own namespace in
`spec.bootstrapSecretRef`, with a required `name` and an optional `digest`. The
CRD checks the name's form and the digest's (`sha256:` and 64 lowercase hex
digits), and keeps the reference immutable with the rest of the spec.

- **The create check.** For a create that sets the field, the creator webhook
  runs a SubjectAccessReview for the caller's username, UID, groups and extras:
  `get` on `secrets` in the installation's namespace, with no resource name.
  Only a caller who may read every Secret there passes. A grant on one Secret
  is not enough, because the coordinator will read the Secret by name later,
  and a Secret deleted and created again under that name in between would
  otherwise hand the caller content they could never read.
- **The reviewer.** `fleet-registration` serves the webhook, and its
  registration handler is the reviewer: it resolves the provider project and
  sends the review with the project credential it already uses for
  registration's reviews, which holds SubjectAccessReview create. `Authorize`
  takes every resource attribute from its caller, version and namespace
  included.
- **Fail closed.** A review that cannot be made, a project that does not
  resolve, or a handler with no reviewer refuses the create.
- **Not checked again.** The coordinator reads the Secret at admission, up to
  the staff expiry of five minutes after the create, and does not review the
  creator a second time. A creator who loses Secret read in between still gets
  that installation. This is accepted: see [the
  decision](../enhancements/install-cloud-init/README.md#the-requester-must-be-able-to-read-secrets-in-the-project).
- **Standalone.** The standalone creator policy makes the same check with the
  CEL authorizer.
- **Where it does not run.** Synthetic staging and the multi-plane local Milo
  register no creator webhook, so nothing checks the caller there. Custody's
  refusal below is what holds there.
- **Other requesters.** Custody refuses any requester but staff with
  `BootstrapUnsupported`, "only a staff installation names a bootstrap
  Secret", and an installation that also sets `spec.bootstrap` with
  `ServiceInstallInputs`, "an installation names a bootstrap Secret or a
  sealed payload, not both". The HTTPS install worker also refuses one, with
  `BootstrapUnsupported`.
- **Not verified against Milo.** That Milo's authorizer answers a review with
  no resource name as "every Secret in the project", denying the holder of a
  grant on one Secret, was not run. The tests run Kubernetes RBAC in a real
  API server, which does.

### Resolving a bootstrap Secret

Step 7 of the [cloud-init install
enhancement](../enhancements/install-cloud-init/README.md#implementation-plan).
At admission of a staff installation that names a Secret, after the staff
shape checks and before the delivery and network checks, the coordinator:

1. Refuses `BootstrapUnsupported` if its `AdmitBootstrapSecrets` setting is
   off or it holds no digest key, without reading the Secret.
   `fleet-manager --bootstrap-payloads` turns on both the setting and the hub's
   payload carriage; it is off by default.
2. Reads the Secret once, by name, through to the API server, with its own
   identity. Not found is `BootstrapNotFound`. Any other error leaves the
   installation `Pending` with `BootstrapUnavailable` and a `waiting:` message
   until the staff expiry. Forbidden waits too, because the role can be bound
   after the installation is created, and its message names the role that is
   missing. The expiry's message repeats what the installation waited for.
3. Checks the type `fleet.datumapis.com/cloud-init`, the one key `user-data`,
   that it is not empty, UTF-8, at most 64 KiB, and at most 96 KiB encoded.
   Each failure is `BootstrapInvalid`, with the design's message.
4. Computes the digest: the salt is HMAC-SHA256 of the Secret's UID under the
   key, and the digest is `sha256(salt || {"userData": ...})`, the sealed
   store's encoding. A pinned `digest` that differs is
   `BootstrapDigestMismatch`, and the message names the current digest.
5. Refuses `BootstrapUnsupported` unless every site serving the Device
   carries payloads.
6. On admission, deletes any other copy for the operation, writes the
   `SealedPayload` named `sealed.Name(operation, digest)` with no
   `allocationName`, then writes the operation's admission record and custody.
   Custody's snapshot records the Secret's name, UID, resourceVersion, the
   digest and the key ID, and the status copies them to
   `status.resolvedBootstrap`, with the admission time.

An installation refused after step 4 still shows `status.resolvedBootstrap`,
stamped with the refusal time. One refused earlier shows none, and one that
names no Secret is not affected by any of this: no Secret read, no key use,
no sealed store call and no status field. Its snapshot gets no field either,
unless it sets [public user-data](#public-user-data).

- **Proof.** A success needs `installerVerifiedBootstrap` equal to the digest
  in custody's snapshot. A result of any phase may carry no digest, or one
  in `sha256:<hex>` form.
- **The sweep.** A copy for an installation that names a Secret is deleted
  once the installation ends, or once its status snapshot names another
  digest. Before custody's snapshot is copied it is kept. A copy whose
  installation is gone and that names no allocation is deleted without an
  allocation read.
- **The key.** `fleet-manager --bootstrap-digest-key-file` names a file of 64
  hexadecimal characters. The base Deployment mounts it from the optional
  Secret `fleet-bootstrap-digest-key`, key `key`. A missing or unusable file
  is no key: the manager starts, logs the file and, for a usable key, its ID,
  and never the key. Replacing the key takes a restart.
- **Granted.** The coordinator role holds `sealedpayloads.create` and nothing
  on Secrets. `fleet.datumapis.com-device-bootstrap-reader` holds
  `core.miloapis.com/secrets.get` alone, and a deployment binds it to the
  coordinator's identity only where the manager runs with
  `--bootstrap-payloads`. Milo cannot limit
  the grant to the Secrets that installations name, so it reaches [every Secret
  in the provider
  project](../../config/README.md#the-bootstrap-reader-role-reads-every-secret-in-the-provider-project).

### Public user-data

A customer's HTTPS `DeviceInstallation` may carry cloud-init text in
`spec.publicUserData`, 1 to 8192 characters. Admission does not look at what the
text says: any cloud-config passes, `runcmd` included. No Secret or sealed
payload is involved, and anyone who can read the installation can read the text,
so it must hold no secret. How it reaches the disk is in the
[install contract](https-install-contract.md#public-user-data). The manager sets
it from an Installation's [SSH public keys](machine-images.md#ssh-public-keys),
after it has made the site check below itself, so a refusal normally leaves no
operation. Admission refuses:

| Condition | Reason |
| --- | --- |
| It is set beside `spec.bootstrap` or `spec.bootstrapSecretRef` | `ServiceInstallInputs` |
| It is set on a staff installation, or without `spec.httpsInstall` | `BootstrapUnsupported` |
| A site serving the Device does not report `publicUserData: true` | `BootstrapUnsupported` |
| Any installation's spec is over 16 KiB as JSON | `ServiceInstallInputs` |

- **The site's report.** A site that would ignore the field would install
  without the data and say nothing. So each site reports whether it carries it,
  beside `releaseWipe`, and a site that does not say does not carry it. Where
  no site reports at all, as when the site runs in the manager's process, the
  answer is no. The simulator and VM sites report no. While the site cannot be
  asked, the installation waits as `Pending`.
- **The snapshot's digest.** Admission records the text's digest in custody's
  snapshot as `bootstrapDigest`, the field a bootstrap Secret's digest uses.
  It also records `bootstrapDigestKey` as `00000000`, which means that no key
  made the digest. The fields that name a Secret stay unset, no payload is
  expected, and `status.resolvedBootstrap` stays empty, because no Secret was
  read.
- **An older site refuses the job.** A site build that predates the field
  ignores the text. But it refuses every allocation installation whose snapshot
  has `bootstrapDigest`. It does so before it reads a BMC credential or touches
  the server, so the disk is not erased. The installation ends `Failed` with
  `BootstrapUnsupported`. This covers an installation the site has not started.
  If the site is rolled back while one runs, the outcome is unknown and the disk
  may already be written.
- **A current site checks the digest.** It takes the text only when the
  snapshot has exactly this record: the text's digest, the key `00000000` and
  no Secret. Any other record, no record, or a record without the text is
  `BootstrapUnsupported`, also before it touches the server.
- **The courier asks again.** It hands the installation to no site that
  reports no when it delivers. The installation then stays admitted and
  undelivered until the site reports yes or the deadline passes. This does not
  catch a site rolled back to an older build, which can leave an earlier `true`
  in its report. The snapshot's digest does.
- **The size limit.** A site takes at most 16 KiB of inputs
  (`custody.MaxAssignmentInputs`). JSON writes some characters, such as `<`, as
  six bytes and a line break as two, so 8192 characters can come to 48 KiB.
  Without this check the server would be held for the hour until the deadline.
- **Proof.** Evidence of any phase may carry the text's digest or none. A
  success needs the digest.
- **SSH from the internet is not checked here.** Only the manager asks for it,
  before it creates the operation. The site reports `internetSSH` beside
  `publicUserData`, from a
  [setting](../operations/site-execution.md#ssh-from-the-internet).
- **Rollout.** Update the CRD first, then the sites and the manager. This field
  needs no order between those two: a site that does not report it does not carry
  it, and an older manager ignores the report. See
  [the whole order](machine-images.md#rollout-order). An API server with the
  older CRD drops the field. A site can be rolled back: it
  refuses these installations, as above, even while its report still says
  `true`. Before rolling the manager back, let every installation with public
  user-data end, including one that is still `Pending`: an older manager could
  admit that one and install without the data. An older manager also expects
  no verified digest and can record a success as `Failed` with
  `InvalidEvidence`. It can still expire or stop the installation. Meanwhile it
  shows a `status.resolvedBootstrap` that names no Secret.

### Admission

- **The rule table is data.** Each row names a kind, a creator class, an
  authority type, the holders it admits from, and whether it queues. A kind's rows are matched only against operations of that kind, so
  adding a row never changes how another row is evaluated.
- **Queueing.** Provider and release rows queue. They wait in `Pending` while
  another operation runs or while discovery is not current. Each
  of these can clear, and a queued operation's name is deterministic, so it
  could not be created again. Staff rows never queue: another running
  operation ends a staff operation `Failed`. Discovery that is not current
  leaves identity unknown rather than mismatched, so a staff operation waits
  for it in `Pending` with `DiscoveryNotCurrent` and a message naming what it
  waits for, until the staff expiry cancels it. The `Expired` message repeats
  the reason it was still pending with. A waiting installation asks BMC
  discovery for a read at once when discovery runs with
  [`refreshForInstallations`](../operations/bmc-discovery.md#scheduling).
- **Waiting shows.** A `Pending` operation carries a `Waiting` condition that is
  `True` with the reason and message of its status. Its `lastTransitionTime` is
  when the wait was first recorded and does not move when the reason changes;
  the message follows the latest check. An operation held back by an older one
  names that operation's kind and reason. The condition goes away once the
  operation is admitted or ends. A provider or release operation whose check
  cannot decide has no bound: its deterministic name could not be created
  again, and the allocation still expects its result. To list the waits:

  ```sh
  kubectl get deviceinstallations,devicewipes,devicepoweroperations -o json |
    jq -r '.items[] | . as $o | .status.conditions[]? | select(.type == "Waiting") |
      [.lastTransitionTime, $o.spec.deviceRef.name, $o.kind, .reason, .message] | @tsv' | sort
  ```

  With a definition older than the condition, the API server drops it, and the
  status reason and message still show the wait.

  An operation that reads `Admitted`, `Dispatched` or `Verifying` is not sent
  again after its custody was lost, because a site may have taken it and what it
  did is unknown. That includes one that reads `Admitted` and was not delivered
  yet. Custody admits it before any other operation, at a higher
  fence, only to hold the server until the operation's own deadline. It keeps
  its phase, because a phase never moves back, and the record of its admission.
  Its reason is `CustodyLost`. Its progress is dropped, so a session no longer
  reads as ready. A late result does not count. A stop cannot end it earlier,
  because no site ran the new admission. It ends `Failed` with
  `DeadlineExceeded`, and what follows such an end goes on as usual: a release
  makes its next wipe, unless that was the last one it may make. When no
  allocation names the server, the new custody is created with holder `Service`,
  so no allocation claims the server first.

  The rule needs the operation's own status and the same Device. It does not
  apply when the status was lost too, or when the Device was recorded again with
  another UID. The next rule covers that server.

  <a id="recorded-again"></a>
  **A server recorded again waits for its earlier operation.** Custody names one
  Device, so custody of a new Device does not show an operation that was admitted
  for an earlier record of its server. Until that operation's own deadline, plus
  the clock skew, no allocation claims the new Device and custody admits nothing
  for it except a BMC reset, which runs nothing on the host. An operation that has
  not ended counts when its admission recorded:

  - the same BMC key as the Device, also while its own Device is still recorded,
    so a server recorded a second time is not claimed while the first record's
    operation runs; or
  - the same system UUID, once its own Device is deleted or `Retired`. Two
    recorded Devices that share only a UUID are two servers.

  An operation that the coordinator refused after its custody was lost keeps the
  `CustodyLost` condition and counts the same way. It also holds its own Device
  when that was never recorded again, because its site may still run it.

  Every kind counts but the BMC reset. An operation that was never admitted, or
  whose end custody took from its site, holds nothing. A placeholder system UUID
  identifies no server, so then only the BMC key counts. The site does not matter,
  so the rule holds for a server that moved.

  An operation that queues waits `Pending`, and one that does not queue, such as
  one that staff order, is refused. Both have the reason `OperationInProgress`,
  and the message names the earlier operation and gives the time. The capacity is
  not `Available` meanwhile, with the same reason and message, so the allocator
  does not pick the server.

  The lookup lists custody, each operation kind and the Devices. One lookup is kept
  for a minute and serves every wait, the projector and the allocator's search, so
  passes that come each second cost one lookup a minute, however many servers are
  free or held. Nothing is admitted or claimed on a kept lookup: admission that
  finds no operation to wait for looks again first, and each claim looks again.
  Capacity can therefore read `Available` for up to a minute after such an
  operation begins to count, and a claim made then is refused. When the lookup
  fails, `Available` is `Unknown` with `EarlierWorkUnknown` for capacity that
  nothing else withholds, and other capacity keeps its own reason.

  An operation in any other phase was handed to no site, because the status says
  `Admitted` before the first delivery. It is decided again and may be sent, also
  when it already records an admission. If another operation runs, or custody
  names a holder that does not admit an operation whose custody was lost, that
  operation is decided as usual, and its end still says that it may have run.
- **Phases for refusals (O5).** A refusal ends `Failed` with a reason, and
  nothing is sent. Expired, superseded and no-longer-matching operations end
  `Cancelled`. A `Pending` operation whose holder no longer matches is
  `Cancelled`. One that never matched is `Failed`. Kinds add their own
  reasons.
- **Shared reasons.** The admission reasons use the names of #174's table:

  | Reason | Refused by |
  | --- | --- |
  | `CreatorNotPermitted` | Rule 2 |
  | `HolderMismatch` | Rule 2 or 3 |
  | `OperationInProgress` | Rule 4, also for an operation admitted for an earlier record of the server |
  | `DeviceIdentityMismatch` | Rule 5: discovery reports `IdentityMatched` false at the Device's current generation, or the Device records no BMC endpoint or system UUID |
  | `DiscoveryNotCurrent` | Rule 5, waiting: discovery has not matched identity at the current generation, its last complete read is too old (the message then quotes the reason and message of the read that failed), or it has not recorded the BMC key at the current endpoint |
  | `SharedPublicKey` | Rule 6 |
  | `DeviceUnplaced` | No rule of #174, waiting: facilities place the Devices and no site serves this one, such as when its DeviceClaim, Rack or Facility is missing or cannot be read. The operation is admitted, and its deadline starts, once one does |

  Rule 7 is a kind's own checks of its inputs, with its own reasons. They run
  before the shared identity and key checks of rules 5 and 6, so a kind's more
  specific reason, such as power's `SystemUUIDNotRecorded`, is the one
  reported. All rules must hold either way; the order decides only the
  reason. A rule 7 refusal may wait instead, for a condition that can clear
  by itself: an operation on a queue row then stays `Pending` with that
  reason for a bounded time the refusal sets, counted from when the operation
  was created or the Device's last operation finished, whichever is later,
  and ends `Failed` only after that. A staff row never waits. A staff
  operation not admitted within five minutes ends `Cancelled` with reason
  `Expired`. This implementation adds `NameMismatch`, for an operation not
  named by its rule, and outcome reasons: `Superseded`, `Withdrawn`,
  `DeadlineExceeded`, `InvalidEvidence`, `SnapshotInvalid` and
  `UndeclaredReason`.
- **Replacement.** Only an operation that passes the creator, authority,
  holder and allocation checks on a row that queues can replace an older
  pending one, of the same kind under the same allocation. A request refused
  its permission check therefore replaces nothing, and staff requests, whose
  rows never queue, never replace one another.
- **Current identity (O9).** Identity is current when BMC discovery reports
  `IdentityMatched` true for the Device's current generation, or for the
  generation it recorded when only `spec.addresses` changed since, its last
  complete inventory read is at most two hours old (twice the default
  discovery interval), and it recorded the BMC key at the current endpoint. Admission
  check 6 compares the observed key digest across Devices that are not
  retired. A list of Devices that fails decides nothing: the operation waits
  and is checked again. The snapshot carries the observed digest, and the site worker must
  check it against the operator-approved pin before sending anything
  (Increment B).
- **Names.** A row may set its own naming rule, such as generated names for
  staff power and generation-based names for provider power; otherwise the
  kind's rule applies. An operation that does not follow its rule ends
  `Failed` with `NameMismatch`. A `DeviceInstallation` is named from its allocation and
  a digest of the Installation UID in its `installation-uid` label. A `DeviceWipe` is named from its allocation
  and step. Staff kinds must use a generated name.
- **Order.** Pending operations are admitted oldest first. Ties break on kind,
  then name, then the object UID, so every coordinator picks the same one.
- **Refusals use current custody.** The coordinator reads custody, lists the
  operations, and reads custody again. It decides only if custody did not
  change in between. A claim followed by its installation's create is
  therefore seen before the installation could be refused.
- **Racing refusals.** Delivery must wait until operation status shows
  `Admitted`. If an operation's status ends after custody admitted it but
  before the status copy, and still records the admission, custody withdraws
  it (`Cancelled`, `Withdrawn`). Nothing was delivered, and the fence stays
  raised.
- **An active operation ends by its result or its deadline.** Custody keeps
  every other admitted operation active until the site reports its result or
  its deadline passes. That includes one whose object was deleted, whose status
  was ended after the copy, or whose status no longer records the admission.
  Deleting an operation's object neither stops the operation nor frees the
  server.
- **Fences.** Admission raises the fence above both custody's fence and every
  fence a serving site reports having seen.

### Deadlines and clock skew (O4)

| Kind | Deadline |
| --- | --- |
| `DeviceInstallation` | 40 minutes, the Redfish executor's install bound |
| `DeviceWipe` | The time its plan allows for the drives, one after the other: each drive's capacity times the cleaning policy's `timePerTiB`. Booting the server before them and shutting it down after them get 40 minutes more. 16 TiB at 6 hours per TiB is 96 hours and 40 minutes. A plan that comes to more than 7 days in all is refused with `WipeTooLong`, and the server stays held. A hardware site's installer erases the drives at once, so this is more than the drives need together; it is kept as the sum so that every drive still gets its own planned time |
| `DevicePowerOperation` | 8 minutes: two minutes for delivery and the site's checks, four BMC requests of at most 30 seconds, the three-minute observation of the outcome, and a minute of margin. A graceful restart gets 15 minutes, because the site observes it for ten |
| `DeviceManagementSession` | Its `ttl`, at most one hour. A stop keeps the deadline. |

The worker stops at the deadline exactly (Increment B). The coordinator
ends the operation `Failed` with `DeadlineExceeded` only after the deadline
plus a two-minute skew margin. A staff operation that is not admitted within five minutes expires,
and so does a management session.
Each value is configurable.

### Failed operations

- An operation ends `Failed` when its deadline passes or when the site
  reports `Failed`. It ends `Failed` with `InvalidEvidence` when its evidence
  is missing, does not match the kind's schema, or does not prove a reported
  success.
- Ending an operation clears `activeOperation` and records `lastResult`. A
  `Service` holder returns to `None`. An `Allocation` or `Release` holder
  stays, so a failed installation does not drop the allocation and a failed
  wipe leaves the `Cleaning` gate open.
- A passed deadline or invalid evidence also raises the fence, so a late
  result or a worker still running under the old fence is refused.
- Nothing retries an operation. The caller creates a new one.
- A result whose fence or operation does not match the active operation
  changes nothing. The site deletes its copy.

### Operation outcomes

The coordinator decides how an operation ended once, in the custody write
that ends it, as the [operation results design][results] describes. It
records the answer as `outcome` on custody's `lastResult` (or
`lastBMCResult`) and copies it to the operation's `status.outcome` in the
write that ends the operation. An operation the coordinator ends without
custody, because it was refused, cancelled or withdrawn before delivery,
gets its outcome in the status write that ends it. The CRD refuses any change
to a recorded `status.outcome`, and the coordinator never rewrites an ended
status that has one.

- **Which kinds.** A kind's registry entry names an outcome family:
  `Install` for `DeviceInstallation`, `Wipe` for `DeviceWipe` and
  `DeviceDiskWipe`, `BurnIn` for `DeviceCommissioning` and `BMCReset` for
  `DeviceBMCReset`. Power operations and management sessions name none and
  record only `finalPower`.
- **Inputs.** The phase and reason custody records, whether custody admitted
  the operation, the stop it recorded, the holder while it ran, the
  creator's class, the delivery method in the admission snapshot, and the
  site's accepted result: its `cause`, `stoppedAt`, `unsent` and evidence.
  Nothing comes from progress or from a message, so a new coordinator decides
  the same block.
- **Causes.** A site cause outside the family's list reads `Unknown` and is
  logged once at info, as is a cause that claims nothing was written without
  the proof. A result with no site cause is placed by the reason tables, and
  a `StepFailed` with an installer status by the installer code tables. An
  unplaced `StepFailed`, as from an older site, reads `Unknown`. Every
  declared reason and every installer code maps to a cause; a test fails
  when one is added without one. `InvalidEvidence` reads the proof cause
  only when the site claimed success; on a failure it keeps the site's cause,
  or reads `Unknown`.
- **Disk proofs.** `unsent` on the site result, or evidence whose
  `window.opened` is false, is proof 1. The site sets `unsent` only when the
  begun record proved no process began the assignment, and the coordinator
  ignores it when the evidence says the window opened or an installer ran. A
  `window` that does not say whether it opened, and evidence the coordinator
  refused, prove nothing. A closed `window` with its config
  never handed out and no installer status is proof 2, and a `failed`
  installer status with a before-write code is proof 3; both apply only to
  network boot. A `written` installer status gives `Written`. `Stale` always
  reads `MayHaveChanged`.
- **Retry.** An install failure that may have written the disk reads
  `Unsafe` with `Reinstall`. A wipe that may have changed the disk keeps its
  cause's retry, because another wipe replaces it.
- **Burn-in verdict.** A commissioning whose proven verdict is `Failed` ends
  `Succeeded`, as before, and its outcome reads `Failed` with
  `HardwareFailedTest`.
- **Final power.** The site's Redfish client remembers the last power state
  `Observe` read and forgets it when it sends a reset. The runner puts that
  reading on the result as `finalPower` when the run made it, so a run whose
  last command came after its last read, or whose BMC did not answer, reports
  none. The coordinator copies it to custody and status, and drops a reading
  the schema would refuse. It changes no phase and proves nothing.
- **Events.** Each end writes one Event on the operation and one on its
  Device before the status, with the outcome's result as the reason, the
  cause's staff words and the next step: `Normal` for `Succeeded`, `Warning`
  otherwise.
- **Rollout order.** The CRDs and the manager roll out before the sites. An
  older CRD prunes `outcome` and `finalPower`, and an older manager refuses
  the new `installer` and `window` evidence as `InvalidEvidence`. An older
  site sends none of the new fields, so its results never prove a disk
  unchanged.
- **The machine lifecycle.** `custody.CustomerWords` gives an install cause's
  customer sentence, and the Installation maps the outcome to its own; see
  [how an Installation ends](README.md#how-an-installation-ends). The installer
  failure prefix stays in the operation's staff message, where the disk wipe
  planner reads it.

[results]: ../enhancements/device-operations/README.md#operation-results

### What is on the boot disk

**Implemented and verified** by unit tests and by tests against a real API
server. The staff Server page's OS row reads it from the server summary; see
[the OS row](staff-inventory-ui.md#server-page-operation-banner-and-os-row).

Staff need to know what is on a server's boot disk whether or not a customer
holds it. Only a Machine recorded it before, so a free server, one held for
staff work, and one after a staff install showed nothing.

- **One owner.** The coordinator records it, as `operatingSystem` on custody.
  It already decides how every operation that can write the disk ended
  (installs, wipes, disk wipes and recovery wipes), one at a time and in
  fence order. It changes the record in the same write that records that
  end, so the record and the end are never apart, a retry or a restart
  changes nothing, and two coordinators cannot record two answers. The server
  summary copies it to `status.operatingSystem`; it decides nothing itself.
  It is not on the Device, whose status BMC discovery writes.
- **Shape.** Like a Machine's: a `state`; for `Installed` the `image` name,
  with its label and build date when the install recorded them, and
  `installedAt`; the `operation` whose end set it, by kind, name and fence;
  a `reason` only for `Unknown`; `since`; `driveSerials`, the drives the
  record was made on, or `drivesUnread` when it was made without a clean
  read of them; and for `ExistingSystem` the adopting allocation and the
  record its claim replaced.
- **Tied to its drives.** A wipe's record keeps the drives its evidence
  erased. An install's, or an adoption's, keeps the drives of discovery's
  last clean read of the server. Only those drives can end the record by
  turning up in another server, so a drive replaced before the record never
  ends it. A clean read of the server that lists another set of drives ends
  it too, such as a drive swapped in or taken out. A read from before the
  record counts for neither.
- **Only a clean read counts.** A clean read lists at least one drive, and
  every drive but the BMC's virtual media has a serial number that is not
  blank or a placeholder. Any other read neither makes nor ends a record, so
  one bad read does not lose a record Fleet proved. A drive serial read in
  another server still ends a record, whatever else that read lists. An
  install or adoption with no clean read records `drivesUnread`. The
  server's own reads do not end that record; its first clean read records
  its drives, in one conditional write, and from then on ends it as any
  other.
- **Records from before drives were kept.** Such a record lists no drives
  and does not say it was made without a read, so the server's next clean
  read ends it with `DrivesChanged`. An `ExistingSystem` record from then
  saved an earlier record only if it replaced an `Unknown` one, so undoing
  any other such adoption leaves no record.
- **Starts unknown.** Nothing is backfilled from history. Custody from before
  the record, new custody, and custody created again after it was lost all
  have no record, and the summary reads `Unknown` with `NotRecorded`. A new
  server stays so until a wipe proves it blank: Fleet cannot see what the
  factory or an earlier owner left on it. Custody that follows a Device
  recorded again under the same name reads `Unknown` with `DeviceRecreated`,
  because the new record may be another server.

| What ended | The record becomes |
| --- | --- |
| An install that succeeded and wrote the disk | `Installed`, with its image |
| An install that may have written the disk and did not succeed, or passed its deadline | `Unknown`, `InstallNotCompleted` |
| A wipe that succeeded with evidence for each drive by serial number | `NotInstalled` |
| A wipe that succeeded naming its drives only by name | `Unknown`, `WipeNotProven` |
| A wipe that may have changed the disk and did not succeed | `Unknown`, `WipeNotCompleted` |
| A disk wipe, even one that succeeded | `Unknown`, `DisksWiped`: it never touches the install target, so it proves nothing about the boot disk, but it changes the server's other disks |
| Anything whose outcome says nothing was sent or the disk is unchanged | No change |
| A power operation, a burn-in, a session or a BMC reset | No change |
| An adoption's claim, over any record | `ExistingSystem`, as on the Machine. The adoption is the newer word on the server, so it replaces `Installed` and `NotInstalled` too |
| That claim undone with nothing run since | The record it replaced, exactly |
| A drive the record was made on, read in another server since the record | `Unknown`, `DriveMoved` |
| A clean read of the server since the record that lists other drives | `Unknown`, `DrivesChanged` |
| The first clean read of the server after a record made without one | No change but its drives |
| Custody following a Device recorded again under the same name | `Unknown`, `DeviceRecreated` |

- **While an operation runs** the record keeps its last value. Custody, and
  the summary's `operation`, already name the running install or wipe, so
  nothing else marks it. A separate `Installing` state would need a second
  write at admission and a way back on every end, withdrawal and deadline,
  for no information custody lacks.
- **What it does not follow.** A running system changes its own disk, and a
  customer with a login can install another system. The record says what
  Fleet's operations last proved, as the Machine's does.
- **Rollout.** Apply the custody and summary definitions before the manager.
  An older manager drops the record at its next write of custody, and an
  older definition prunes it; both leave it unrecorded, never wrong.

### Missing custody

Missing custody is created with holder `None` and fence zero, and it is usable
at once. Admission raises the fence above every fence a serving site reports
having seen, so starting at zero reuses no fence. Custody follows a Device
recreated under the same name once no operation admitted against the earlier
one is running. Custody is not rebuilt from allocations or operations, so
deleting the custody of an allocated Device frees it.

### Where an allocation's private facts live (O8)

Decided: the allocation's facts live on its MachineAllocation, in the provider
project, and only Fleet writes it. This follows the [MachineAllocation
record](../enhancements/machine-lifecycle/README.md#machineallocation-record)
of the machine lifecycle: identity, the accepted contract, the hardware
snapshot, authority and quota evidence, and lifecycle and release obligations.
Immutable accepted inputs go in spec. Lifecycle goes in status. Each
allocation is named from its Machine UID, per #174. Nothing secret goes on it,
and staff roles may read it. Increment C implements this (**implemented**; see
[MachineAllocation](#machineallocation)). It replaces the private `AssetRecord`
and the other Secret records, which are deleted.

### Release gates (O17)

The gates are the machine lifecycle's release obligations: `Operations`,
`Access`, `Network`, `Address`, `Cleaning` and `Quota`. The release
controller closes each one with evidence. A gate the coordinator does not know
stays open. The Device returns to `None` only when no gate or operation
remains.

### Staff access and customer data (O10)

- The **device operations viewer** reads custody and operations, but not
  MachineAllocations, so it does not see which customer holds a server.
- Bootstrap data from a Secret lives in the [sealed store](machine-images.md).
  [Public user-data](#public-user-data) does not: anyone who can read the
  installation can read it. For sealed data, only the
  coordinator role can read it, the installation requester can only create
  it, and only the coordinator reads a Secret, with `get` alone, to resolve
  a staff installation's bootstrap Secret. That permission is in a role of
  its own, the bootstrap reader, and the coordinator role does not hold it. A
  test walks every role the repository ships to check this.

### Other decisions

- **Stale results.** A result whose fence or operation does not match the
  active operation is refused and changes nothing. A retry of a result
  already recorded is accepted without a second write.
- **Boot interface (O12).** `bootInterface` resolves by name against the
  Device's interfaces, and the snapshot records its MAC. Target disks stay a
  site-local enrollment fact that the worker checks (Increment B).
- **Cleaning policy (O11).** See [Cleaning policies](#cleaning-policies).
- **Capacity (O1).** Settled by commissioning: see [Capacity
  status](#capacity-status).

### No object UIDs in spec

No resource spec holds an object UID (#211). A deterministic name, a label or
status pins each incarnation. The one exception is an operation's
`creator.uid`, the authenticated caller's UID when its credential carries one,
as in a Kubernetes CertificateSigningRequest. Each same-name recreation is
guarded, and a test fails if its guard is removed:

| Recreated | Guard | Test |
| --- | --- | --- |
| Machine or consumer | The allocation's name hashes both UIDs, and its `machine-uid` and `consumer-uid` labels must match | `TestAnAllocationForAnotherMachineIncarnationIsAConflict` |
| Machine or consumer, against the authority | The allocator refuses an admission authority that records the Machine or consumer UID, so the decision is named by name | `TestTheAllocationAuthorityNamesNoIncarnation` |
| Consumer, under another kind or name | The allocation's `consumerRef` must name the Machine's consumer | `TestAnAllocationForAnotherConsumerIsAConflict` |
| Publisher, against a published class | A published class's `publisherRef` must resolve to the provider incarnation that published it | `TestAClassFromAnotherPublisherIsRejected` |
| Consumer project, against quota | Quota resolves the project and requires the incarnation the Machine was admitted in | `TestQuotaServesOnlyTheMachinesProjectIncarnation` |
| Device | Custody takes the Device's `device-uid` once no operation admitted against the earlier Device is running | `TestCustodyFollowsARecreatedDevice` |
| Device, against free capacity | Custody for another Device incarnation is never free | `TestCustodyForAnotherDeviceIncarnationIsNotFree` |
| Device, against a release wipe | The release controller plans a wipe only if the Device's UID is the allocation's `device-uid` label | `TestAWipeIsNeverPlannedForARecreatedDevice` |
| Device, against a claim | `Claim` takes the Device incarnation the allocation names, and refuses unless both the live Device and custody's label match it | `TestCustodyForAnotherDeviceIncarnationIsNeverClaimed`, `TestARecreatedDeviceIsNeverClaimedUnderItsStaleLabel`, `TestARecreatedDeviceIsNeverClaimedForTheEarlierIncarnation` |
| Allocation, against the undo of an earlier claim | An allocation that goes on with a claim it did not make writes its UID to custody's `allocation-uid` label before it becomes `Active` | `TestAClaimForAReleasedAllocationFreesTheServer` |
| Device, against an operation | An operation's `device-uid` label must match the Device at admission | `TestAdmissionPreconditions` |
| Device, against a delivery | The courier delivers an operation, other than its stop, only while its `device-uid` label and custody's both match the live Device. One whose status never showed an admission was delivered nowhere, and is withdrawn. Any other stays active, with reason `DeviceIdentityMismatch`, until the site's result or its deadline, because a site may already run it | `TestAnOperationIsNotDeliveredForAnotherDevice`, `TestTheCourierDeliversOnlyForTheAdmittedDevice`, `TestAnUndeliveredOperationIsWithdrawnWithItsDevice`, `TestAnOperationAdmittedAgainIsNotWithdrawn` |
| Device, against an existing operation | The Metal provider and release controller require an existing same-name operation to carry the same labels | `TestAnOperationForAnotherDeviceIncarnationIsAConflict` |
| Installation | The `DeviceInstallation` name hashes the Installation UID, so a same-name Installation gets a new operation | `TestAllocateInstallReleaseReuse` |
| Operation, as the active operation | Custody names an operation by kind and name with the fence it admitted it at, and an operation matches only if its `status.admission.fence` carries that fence | `TestARecreatedActiveOperationNeverGetsItsResult` |
| Operation, as the last result | The same match: the result is never copied to a same-name operation created later | `TestARecreatedOperationNeverInheritsItsLastResult` |

The coordinator writes `status.admission.fence` to the operation before it
writes custody, so custody never names an operation that cannot prove it is
the one admitted. A same-name object created later has no admission record,
so it never matches custody's active operation or last result.

The site keys its journal, results and boot records by the admission, not by
an object UID: `<lowercased kind>.<name>.<fence>`, with the name replaced by
its digest if the key would exceed the site store's 128-character limit. A
same-name operation admitted later has a higher fence and so another key.

### Cleaning policies

This section records how Fleet implements the [cleaning
proposal](https://github.com/datum-cloud/fleet/pull/183) (#183). The first
increment is **implemented and verified** with unit tests and tests against a
real API server. The rest of #183 is **proposed**.

- **Kind.** `CleaningPolicy` in `fleet.datumapis.com`, served only in provider
  project control planes, with its ProtectedResource and a
  `cleaning-policy-admin` role that can create and delete but not update. The
  viewer role reads policies, and the Metal provider role can get one. The CRD
  keeps the spec immutable.
- **Validation.** `internal/cleaning` rejects a policy whose methods cannot
  reach its assurance, that applies a method to the wrong protocol, that uses a
  check a method does not allow, or that qualifies `CryptographicErase` for a
  model that does not always encrypt. The `fleet-registration` server serves it
  as a webhook at `/validate-cleaning-policy` in `config/milo`, for creates
  only, because the spec cannot change. The synthetic Milo root and the
  standalone cluster have no such webhook.
- **Pinning.** The allocator reads the capacity's policy, validates it again,
  and copies its name, generation, SHA-256 digest and spec into the
  MachineAllocation. No spec holds the policy's UID: the copy and its digest
  pin the content, so a policy deleted and recreated under the same name, even
  at the same generation, changes no existing pin. Capacity whose policy is
  missing or invalid is skipped, and nothing is claimed. If no capacity is
  left, the error names the skipped policy. Each release `DeviceWipe` names
  the pinned policy, so release does not need the policy to exist.
- **Fixtures.** The standalone fixtures and the multi-plane seed create a
  `Clear` policy that overwrites and reads back, the only method the sites run.
  Synthetic staging ships a fixture policy that operators apply to the
  provider project, because the manager writes no policies. No capacity is
  allocated until it exists.

BMC discovery records each System's drives from Redfish in Device status, and
fixture discovery reports one simulated drive per enrolled disk. The Redfish
lab's targets each have one emulated NVMe drive.

- **Manifest.** The allocator pins every drive the server reports, named
  `disk-0`, `disk-1` and so on by protocol and serial number, with the rule
  that covers it. A server whose drives are unknown, back a RAID volume, lack
  a serial number or capacity, or have no planned method is skipped as
  uncovered.
- **Empty bays and BMC virtual media.** Two kinds of drive with no capacity
  are left out of the manifest, the plan and the comparison before an
  install. One is a drive the BMC reports `Absent`, an empty bay. The other is
  a USB drive whose model is exactly one the BMC gives its own emulated
  virtual media, even when it reports `Enabled`. Some BMCs list these under
  the System's Storage as `Virtual Cdrom Device` and `Virtual HDisk Device`,
  with no capacity, even with no media mounted. Those two strings are
  the whole list, matched exactly. Any other drive with no capacity, such
  as a USB stick or SD module whose BMC omits it, is uncovered. So is a drive
  reported `Absent` that still reports a capacity, because Fleet cannot tell
  whether it is there.
  Installation target disks must be names in the manifest.
- **Plan.** One shared planner turns the pin and current discovery into one
  step per drive. It matches a pinned drive by serial number and requires
  the same model, protocol, media type and capacity; firmware may change but
  must still be qualified. A drive that shares its serial number with another,
  reports no serial number or capacity, or is reported `Absent` with a
  capacity, is `Uncovered`. The release controller writes the plan into
  each `DeviceWipe`, and admission plans again and refuses a wipe whose plan
  differs, with reason `PlanMismatch`. Such a refusal does not count toward
  the release's three failed steps, but a release stops after 16 steps. A
  retried create that finds a wipe with another plan keeps it, because
  admission plans it again.
- **Missing and uncovered drives.** While a planned drive is `Missing` or
  `Uncovered`, the release controller sets the allocation's `Cleaning`
  condition to `False` with reason `DriveMissing` or `DriveUncovered`, and
  waits 10 minutes (the allocator's `CleaningGrace`) for discovery to report
  the drive again. A brief gap in discovery therefore spends no wipe step and
  pages nobody. After the grace it creates the wipe, and admission ends it
  `Failed` with that reason. The `Cleaning` gate stays open, so the server is
  not reused. Staff replace or remove the drive, and release continues when
  discovery reports a drive the plan covers.
- **Sites.** The simulator, VM and virtual media sites clean only by
  overwriting each planned drive and reading it back, and refuse any other
  plan before sending anything. A hardware site also runs an NVMe block
  erase, read back in full or, when the drive's rule names `Canary`
  verification, checked by Canary samples. It matches each planned drive on
  the server by its serial number and size; see
  [the release wipe worker](#the-release-wipe-worker). VM and
  virtual media sites match planned drives to their enrolled disks by name,
  and fixture drives' serial numbers sort in enrollment order so the names
  agree.
- **Evidence.** A wipe's success counts only with evidence that names the
  pinned policy's digest, at least one step, and each planned drive by name.
  A success without that proof ends `Failed` with `InvalidEvidence`, and the
  release starts the next step. The clean handoff makes the same check. A
  list of names only repeats the plan, so a physical server needs more: its
  evidence lists each planned drive in `drives` by name, serial number and
  size, the method that erased it, the verification, and as many bytes erased
  as the drive holds. The method is `Overwrite` or `BlockErase`, one the
  drive's plan lists, and the verification is the one the drive's rule
  names. For `Full` verification the evidence shows as many bytes read back
  as the drive holds. `Canary` verification counts only for `BlockErase`: the
  evidence names the rule's `samples` and shows as many bytes read back as
  those samples hold, which is `samples - 1` ranges of 1 MiB and the drive's
  last range. Full evidence for a drive planned with `Canary`, Canary evidence
  for a drive planned with `Full`, a Canary `Overwrite`, and other samples
  than planned are all refused. The coordinator refuses a success whose
  `drives` do not match the plan exactly.
  The release reads the evidence of a physical server's wipe again and keeps
  the server held without it, and so do the bind and the check before an
  installation.

Not implemented yet: drive inventory from commissioning, the in-band methods
other than overwrite and block erase, their evidence, and Canary verification
of any method but a block erase.

### Cutover decisions

Each decision was made while building Increment C. Each is open for review by a
person.

- **Allocation names.** An allocation is named from the Machine UID within its
  consumer project, and its labels record both UIDs. A retried create then
  collides with the first, and equal Machine UIDs in two consumer projects
  never share an allocation.
- **A failed commissioning takes the server out of the pool.** Capacity is
  decided by the Device's latest finished commissioning, whatever its phase.
  One that was admitted and then ended `Failed`, on its deadline, on invalid
  evidence or on a site failure, may have left the server booted into
  burn-in, so `Prepared` is `False` with reason `CommissioningFailed` until a
  newer commissioning passes. A request refused at admission sent nothing
  and changes nothing. Neither does an admitted commissioning a site ends
  as `UnsupportedKind` with no evidence: the site reports that it runs no
  worker for the kind, and the rule rests on that report, as a passed
  result rests on the site's evidence. Every other admitted failure counts,
  and so does an `UnsupportedKind` that carries evidence. A failed
  installation leaves the server held by its allocation, and a failed wipe
  leaves it held by the release with the cleaning gate open, so neither is
  offered.
  `TestAFailedCommissioningTakesTheServerOutOfThePool` covers it.
- **An allocation that held a server keeps it out of the pool.** The
  allocator and the custody claim both refuse a Device that an `Active` or
  `Releasing` allocation still names, even when custody reads free.
  `TestAServerAnAllocationStillNamesIsNotOffered` covers it.
- **Boot claims wait for a confirmed withdrawal.** An operation that failed
  after it was admitted, without proof that nothing ran, keeps its boot
  address and boot NIC claims until a later operation on the Device
  succeeds, which proves every earlier DHCP reservation withdrawn.
  `TestAnUnconfirmedWithdrawalKeepsItsBootClaims` covers it.
- **Staff recovery of a stranded server.** <a id="staff-recovery-of-a-stranded-server"></a>
  A `DeviceReleaseRecovery` is a staff request, like an `AssetNote` is a
  record: custody never admits it as an operation, and the release controller
  is the only writer of its status. Its spec names the Device, its system
  UUID, the allocation, and custody's holder and fence as the staff member
  read them; the `device-uid` label pins the Device's incarnation and the
  optional `allocation-uid` label the allocation's. No spec names an object
  UID. The release controller decides it from live reads, and refuses a
  server a customer's live Machine uses, one whose release goes on, and one
  only a replaced drive or a Device recorded again can free. It also refuses,
  with `NoReleaseWipe` or `DrivesNotErasable`, a server whose site reports that it
  would not erase the drives the recovery's pin plans, as a bind does. It waits
  while the site cannot be read or has not reported on the Device yet, such as
  right after the Device moved to its cell. For a server
  whose custody was lost it reads the Machine live from the consumer's
  project, through the project incarnation the allocation records: the
  allocation's `CustodyLost` condition says only that a release ran once. The
  release was asked for when the Machine is being deleted or is gone, or the
  reservation was released under the `Reclaim` policy; otherwise only a
  departed project is recovered, and a Machine it cannot read keeps the
  recovery waiting. It writes its
  acceptance, with the input digest, the fence, the states it found and the
  cleaning policy, drives and boot interface it will wipe with, before any
  effect. One coordinator write then makes custody a release of the
  allocation that names the recovery in `holder.recovery`. While a recovery
  holds a Device, only the recovery's own proven wipe closes its Cleaning
  gate: `CloseGate` refuses that gate. A wipe that names a recovery in
  `spec.recovery` is admitted only when custody names that recovery, its name
  is `<recovery>-wipe-<step>`, and its plan is the one the acceptance and
  current discovery give. The recovery makes up to three wipes of its own,
  then lets the allocation's release finish. A recovery that failed keeps the
  Device held; a later one takes it over. The Machine's Installations that never
  ran fail as [`ServerTakenBack`](README.md#a-server-taken-back). See
  [a server that stays out of use](../operations/site-execution.md#recovering-a-stranded-server).
  A server bound allocation-only is not covered: no wipe can clean it.

  <a id="recovery-cleaning-policy"></a>A recovery wipes with the policy that
  the allocation pinned. It uses the policy that the capacity names now only
  when both of these hold for the drives that discovery reports now:

  - the server has a drive behind a RAID controller for which the pinned policy
    has no rule. A rule whose methods are not qualified for the drive is still a
    rule;
  - every other drive gets the same methods, in the same order, and the same
    verification under both policies.

  The capacity's policy must also clean every drive and claim no lower
  assurance, and exactly one capacity must name the Device. Otherwise the
  recovery is refused with `NoCleaningPolicy`, and the message says why. While
  the capacity or its policy cannot be read, it waits. The allocation's pin
  never changes. The recovery's `status.acceptance.pin.cleaningPolicy` holds the
  policy it uses, its message names it, and each wipe names it in `spec.policy`.

  Admission reads the allocation, the capacity and its policy again, and
  applies the same rule before each wipe. It refuses the wipe with
  `RecoveryMismatch` when the rule no longer holds, when the capacity's policy
  is not the accepted one, or when the allocation was deleted since, so that its
  pin cannot be compared. It waits while a record cannot be read. Such a
  recovery fails after its third wipe, and a new one decides again. The
  coordinator needs `get` on `cleaningpolicies` for this; without it these
  wipes wait.

  `go test ./internal/allocation -run 'TestARecovery|TestTwoRecoveries'`,
  `go test ./internal/custody -run TestAReplacedPolicy` and
  `go test ./internal/staging -run TestARecoveryReadsTheMachineLive` cover
  it.
- **Lost custody stays held.** An allocation that never held its Device is
  deleted and the allocator selects again, because it exposed nothing. When a
  Device's custody record is missing, the coordinator creates it again. If an
  allocation that is not `Released` still names the Device, the new custody is
  held for that allocation: as its holder when it is active, or for its
  release with every gate open, the cleaning gate included, when it is
  releasing. The server is not offered again until that release wiped it.
  `TestCustodyLostUnderAnActiveAllocationStaysHeld` and
  `TestCustodyLostUnderAReleasingAllocationKeepsTheCleaningGate` cover it.
- **A used server stays marked.** The claim that gives a server to an
  allocation marks it in the same write. See
  [a used server is remembered](#a-used-server-is-remembered).
- **Release gates.** Access closes at once, because no mode provisions it.
  Network and Address close on the absence of every interface claim, because
  the network owner keeps a claim until it detached the port.
- **Wipe retries.** A wipe that ended `Failed` gets a new step, up to step 3.
- **Sites are configuration.** The sites that serve a Device are explicit
  coordinator configuration, because inventory has no sites field yet. They are
  never inferred from placement.
- **Three identities in every mode.** The coordinator is the only custody writer.
  The provider and the release controller each create only their own operation
  kinds. One identity per component keeps one writer per surface and lets the
  creator rule tell the callers apart.
- **The creator webhook shares `fleet-registration`.** The caller, transport and
  provider scope are the same, and the handler keeps no state.
- **Fixture discovery writer by mode.** In standalone the simulator site writes it.
  In synthetic staging the manager writes it, because the staging site has no API
  credential. In multi-plane a separate discovery identity on the workstation
  writes it, in both modes.
- **No migration.** The old records are deleted and nothing reads them. Fleet
  keeps no legacy compatibility, and re-importing records is acceptable.
- **Quota follows the Machine.** The quota claim is named from the Machine, as
  its allocation is. A Machine deleted before its allocation existed, such as
  one still waiting for capacity, releases its claim by that name.
- **The site reads each Device's own credential.** Each Device has its own
  BMC credential Secret, named from the Device (`bmc-` and 20 hex digits of
  the Device's SHA-256), bound to it by the discovery contract and its
  approved pin; there is no shared credential. No handoff field names a
  Secret, and the API refuses a handoff that names one. The site derives the
  name from the Device its assignment names, reads the Secret with one get,
  and still requires the contract's annotations and pin. The site's identity
  can get Secrets in the credential namespace and cannot list or watch them.
  One site process serves every Device of its cell, so it can read each of
  their credentials.
- **The site forgets answered results.** The site process is the only
  handoff status writer, and it drops its copy of a result once the
  coordinator answered it.
- **One staging process, three identities.** Synthetic staging runs the
  coordinator, the Metal provider and the release controller in the manager
  process with three credentials. Each write carries its component's identity,
  but one process can act as all three. This is the synthetic seam, not
  production separation.

### Extension points for power and commissioning

The agent rebuilding `DevicePowerOperation` on this foundation asked for
these seams. Each is decided here.

| # | Seam | Decision | Status |
| --- | --- | --- | --- |
| 1 | Kind checks see the Device the snapshot records, an injected clock and the discovery interval | Checks get the Device object the snapshot is built from, `Admission.Now` and `Admission.DiscoveryInterval`. Before the custody update, the coordinator reads the Device again. If its resourceVersion changed, it decides again, so discovery cannot change between the check and the update unseen. | Implemented and inert |
| 2 | Pending replacement is scoped to the kind and the authority | A newer pending operation replaces only an older one of the same kind under the same authority. A power request never cancels a pending installation. | Implemented and inert |
| 3 | Kinds add bounded snapshot fields | `SnapshotExtra` adds up to 16 camelCase fields of at most 256 bytes each. The snapshot goes to the operation, the active operation and the site. | Implemented and inert |
| 5 | Kinds register their refusal reasons | Each reason is declared with where it is raised. The registry refuses a malformed name, a shared name, a duplicate, or a missing source. A coordinator refusal, or a site result, with an undeclared reason is recorded as `UndeclaredReason`.  The site framework's own reasons are shared, and the Redfish workers' reasons are declared on their kinds. | Implemented and inert |
| 7 | End-to-end proof that Milo enforces the CRD rules | The `custody-crd-rules` phase of both local end-to-end runs installs only these CRDs into the provider project, requires the project API to refuse 16 forbidden writes, eleven of them to the commissioning kinds and two to `DeviceReleaseRecovery`, and removes them. | Implemented and verified in the local end-to-end runs; the two `DeviceReleaseRecovery` writes have not run end to end yet |
| 8 | Journal steps carry a kind's payload | A step records a payload of at most 1 KiB, such as the send time or the power state before, journaled before it is sent. A later observation reads it back. | Implemented and inert |
| 9 | Delivery carries the admission time, and the site records that it began | The site writes a begun record to the assignment's handoff status before a kind runs. A worker with no journal and no record runs before the deadline and ends `Stale` after it, with nothing sent. A kind that must not run twice implements `Recoverer`: found with a record and no journal, or with a journal after the deadline, it is handed to `Recover`, which undoes what an earlier process left and always reports the outcome unknown. See [the begun record](#the-begun-record). The start-by window this replaced is removed. | Implemented and verified |
| 10 | The TLS and identity check is separate from install capabilities | The framework verifies the pin and the System only, through the Redfish client's identity walk. Each kind checks the capabilities it uses, such as the Pxe and Hdd boot targets, and drives the System through a connection bound to it. | Implemented and inert |
| 11 | A worker refusal with nothing sent ends `Failed` | It ends `Failed` under the operation's fence and returns a `Service` holder to `None`. | Implemented and inert |
| 12 | The single writer of `Machine.status.power` | The manager's `PowerProjector` is the only writer. It reports the newest of discovery's two reads and custody's final reading, as [Machine power](#machine-power) describes. A Machine with no active allocation has no power. The harness runners call the same projection. | Implemented and verified by the standalone smoke, which reads the projected state |
| 13 | A deadline from the operation's inputs | `DeadlineFor` replaces the kind's fixed `Deadline` at admission. Commissioning uses its plan's burn-in duration plus one hour. | Implemented and verified by `TestCommissioning` |

Rows 1 to 11 keep the status recorded when Increment A added them. The
install and wipe kinds use some of them, such as step payloads and the refusal
rule. Rows 4, 6 and 14 covered recovery holds and retention, which are removed.

## Commissioning

This implements the kinds of the [commissioning
proposal](https://github.com/datum-cloud/fleet/pull/185). Step 1 is
**implemented and inert**: custody admits commissioning,
but no site runs its worker. Staff with the commissioning operator role can
still create one. It then holds the Device as `Service` until its deadline
and ends `Failed`, which frees the Device. Every mode's coordinator role can read the new kinds,
which a test pins, because the coordinator lists every registered kind.

- **Plans.** `DeviceCommissioningPlan` has an immutable spec with a creator, a
  non-empty Device selector, plans it supersedes and the content the site
  runs. Evidence does not expire: a passed commissioning under the current
  plan keeps capacity `Prepared` and `Healthy` until the plan changes, the
  Device identity changes or a newer commissioning fails. Burn-in runs 1 minute to 24
  hours, and an `HTTPSBootBurnIn` 1 minute to 30 minutes. No spec holds an object UID. An approval's name is the plan's name
  and a suffix derived from the plan's UID (`custody.ApprovalName`), and its
  spec names the plan's generation and the digest of its whole spec
  (`custody.PlanDigest`). A commissioning names the plan the same way plus
  the approval's name, which pins the plan incarnation. The creator webhook
  governs all three, so each creator is the caller.
- **Qualification.** A stored, non-deleting plan is eligible without a second person or approval object. An authorized operator must still create an exact, Device-bound request. The legacy approval-name field pins the plan lifetime, not a reviewer. Delete or supersede the plan to retire it. Review queued operations and formerly unapproved plans before rollout.
- **Retirement is not cancellation.** The coordinator checks the plan before the separate custody update. A request already past that check may still be admitted once after plan deletion or supersession; retiring the plan does not stop admitted hardware work. Before restart, resolve pending requests separately from draining admitted operations. See the [upgrade checklist](../../config/README.md#commissioning-the-synthetic-devices).
- **Current plan.** The qualified plans whose selector matches the Device's
  labels, minus those another of them supersedes. One left is the current
  plan. None left with none matching is `NoCurrentPlan`. More than one, or
  none left because the matching plans supersede each other, is
  `PlanAmbiguous`. A supersession reaches only Devices the superseding plan
  selects, and revoking it restores the old plan. `supersedes` names plans,
  so a plan re-created under a superseded name stays superseded. That fails
  closed: the supersession still covers the name.
- **Plan guard.** `fleet-registration` refuses a plan create or delete that
  would take a qualified server off sale, and names every such server. It is
  opt-in: see [what the guard needs](inventory-capacity-registration.md#commissioning-plans).
  A server counts as qualified when the projector would call it `Prepared`
  before the write, unless discovery found another identity than the Device
  records, or current discovery shows another BMC key than commissioning
  recorded. A server a customer holds counts, and so
  does one whose discovery is only old. A Device that is `Retired`, is being
  deleted or has no hardware ID does not.
  - *Going ahead.* To create the plan on purpose, set
    `fleet.datumapis.com/takes-off-sale` on it to the names of all the
    servers in the refusal, comma-separated. `commissioning-request
    burnin-plan --take-off-sale` writes it. Extra names are allowed. A delete
    has no override: first create a plan that supersedes the old one and every
    plan that one supersedes, directly or through another, then delete the old
    one. Where the delete would bring back a plan the old one
    supersedes beside a newer plan, delete that older plan first. State that cannot be read refuses the write, with or
    without the annotation. A create under a stored plan's name is left to
    the API server, which answers `AlreadyExists`.
  - *Not guarded.* The standalone and multi-plane setups do not run
    `fleet-registration`, so nothing guards plans there. Nor does the guard
    see a Device's labels or identity change, or a commissioning fail. A plan
    update needs no guard, since the spec is immutable. The contents of a
    namespace that is being deleted are deleted freely.
  - *Races left.* The guard checks, and then the API server stores. A
    commissioning that passes, or a Device that is relabelled, in between is
    not seen. Two plans written at once do not see each other. In each case a
    server can go off sale without a refusal. It is then not `Prepared`, so
    it is not sold; qualify it again.
- **Admission.** One staff row, from `None`. The kind refuses a Device that is not `Active`, one
  without a `primary` interface MAC (`BootInterfaceUnknown`), a plan that is
  missing, re-created or not qualified (`PlanNotQualified`), a copied
  content, generation or digest that differs from the plan (`PlanMismatch`), and a plan that is
  not the Device's current plan (`PlanNotCurrent`). Before any of these it
  refuses a plan that names the removed `RunningHostSSH` burn-in method
  (`BurnInMethodRemoved`); the CRDs refuse a new plan or commissioning that
  names it. A plan stored under the method still counts as a Device's
  current plan, so evidence that passed under it keeps the Device
  `Prepared`.
- **HTTPS boot burn-in.** A plan that names `HTTPSBootBurnIn` needs no
  approval, no `burnin-target` label and no `NetworkBoot` offer: the request
  pins the plan by its UID, and the server boots as a staff install's does.
  Admission refuses a duration that is not whole seconds from 1 to 30
  minutes (`BurnInDurationUnsupported`), which the CRD also refuses. The
  deadline is 45 minutes plus the duration: the endpoint's 20 minute fetch
  window, the run, 10 minutes of report retries and 15 minutes for the
  worker. A `Passed` result must also record the plan's image, the admitted
  system UUID as the image read it, the report's source as the boot's
  source, at least one pass over the plan's cores and a quarter of its
  memory (`custody.HTTPSBurnInFloors`), a run at least the plan's duration
  by the endpoint's clock, the boot override restored and the server off. A
  `Failed` burn-in must fail the commissioning in its `BurnIn` phase, name a
  code that is a finding about the hardware, and record the same image,
  pinned source, admitted system UUID, restored override and power off; no
  burn-in may end before it starts. Anything else is `InvalidEvidence`. The
  rules are consistency checks over fields the site writes: they catch a
  worker bug, and a compromised site can still record a pass. An
  unknown outcome is no result at all: the worker ends the operation
  `Failed`. `TestHTTPSBurnInEvidence` removes each requirement in turn.
  [HTTPS burn-in commissioning](../operations/https-burnin.md) has the
  worker and the outcomes.
- **Snapshot.** The kind adds the Device's serial number and, once discovery
  has read the system with the recorded UUID, its Redfish `systemID`, so a
  site finds the server without an enrollment.
- **Results.** A proven verdict ends `Succeeded` with result `Passed` or
  `Failed` in its evidence. Every result must record the serial number,
  system UUID and BMC key the admission snapshot holds, so no verdict is
  about another server. A `Passed` result must also record hardware that
  meets the plan, every firmware baseline at its version, and a passed
  burn-in at least as long as the plan's. A `Failed` result must name the
  phase and what failed. Other evidence proves nothing, and the operation
  ends `Failed` with `InvalidEvidence`. Evidence is limited to 16 KiB.

The boot interface is fixed at `primary`, like the allocator's in every mode.

### The Redfish commissioning worker

The Redfish worker for `DeviceCommissioning` is **implemented**. It is tested
against a TLS BMC stub, and the multi-plane Redfish site runs it against the
lab emulator in its `commission` phase (see [Capacity
status](#capacity-status)). The lab adapter reports each target's serial, its
one disk and a firmware inventory. No production site registers it yet.

- **Preflight.** It reads the system's identity, processors, memory, storage,
  network interfaces and firmware inventory with GETs only. A serial number
  or system UUID other than the admission snapshot's gets no verdict: the
  operation is refused with `DeviceIdentityMismatch` before anything is sent.
  Otherwise it compares the hardware and firmware with the plan, and a
  mismatch is a `Failed` result with nothing sent. The passing evidence is
  stored before burn-in sends anything, and a resumed worker reuses it.
- **Collections.** Every member of each hardware and firmware collection is
  read, following `Members@odata.nextLink`, so no component goes uncounted
  or unchecked. A collection that reaches 1,024 members or 64 pages, or a
  Storage controller set that links 1,024 drives, fails the inspection
  rather than being read in part. Each GET is bounded by the Redfish
  client's per-request timeout, 30 seconds for a pinned client, and the
  whole inspection by the operation's deadline.
- **Firmware.** A baseline component matches the inventory entry whose `Id`
  it names. Only when no entry has that `Id` does it match by `Name`, and
  only a `Name` exactly one entry has: a BMC may list a previous version
  beside the running one under the same name.
- **Health.** Only `Warning` or `Critical` is unhealthy. Redfish lets a
  component omit its health, and an omitted health counts as healthy.
- **Disks.** Drives come from `Storage`, or from `SimpleStorage` when
  `Storage` yields no disk, as on a BMC that links an empty `Storage`
  collection. A drive may sit under the System or under a Chassis, and a
  drive linked twice counts once. A Storage drive under a Chassis counts
  only when its Storage names that Chassis as an enclosure that links back
  to the System.
- **Memory.** An `Absent` or `Disabled` module does not count.
- **Burn-in.** The site serves one burn-in image, and a plan that names
  another digest is refused before anything is sent. The worker powers the
  server off, arms a one-time network boot, powers it on once, and waits for
  exactly one result receipt. The boot server passes the plan's duration to
  the image. Burn-in starts when the boot server finished delivering the
  image, not at power-on, so firmware start and the network boot do not
  count. It ends at the last time a worker saw the console without the
  receipt, which is never after the image reported. A worker stores that
  time at least every 30 seconds while burn-in runs, and exactly when it
  sees the receipt appear. A worker restarted after the receipt appeared
  uses the stored time, so a restart can shorten the recorded burn-in but
  never lengthen it. With no stored time, the burn-in measures zero. A
  burn-in shorter than the plan's duration is a `Failed` result. Its
  mismatch says the image reported early when a worker watched the receipt
  appear, and that the burn-in could not be proven long enough across a
  worker restart when none did, so staff know a re-run may pass. The boot
  server and the worker share the site's clock. The local VM worker times
  burn-in the same way.
- **Drive and port types.** Each drive records its media and interface,
  and each port its type, so a MachineProfile that names them matches. The
  media is the Redfish `MediaType` when it is `SSD` or `HDD`, the interface
  is the `Protocol` when it is `NVMe`, `SATA` or `SAS`, and every
  `EthernetInterfaces` member is an `Ethernet` port. Any other value, and a
  `SimpleStorage` device, which reports neither, is recorded empty, and a
  profile that names the field does not match that drive.
- **Port speed.** A port's speed is recorded as the Redfish `SpeedMbps`
  with an `Mbps` suffix, such as `100000Mbps`. That is not a Kubernetes
  quantity, so the allocator and the staff portal read `<n>Mbps` as `<n>M`
  bits per second, and a profile's `100G` matches `100000Mbps`. A speed in
  any other form is read as a quantity.
- **Evidence.** Strings the BMC supplies are cut to 128 bytes, and the
  component lists are dropped before the verdict if the evidence would pass
  the kind's limit.

### Rolling out the drive and port types

Custody decodes commissioning evidence strictly, so a coordinator from
before the drive and port types refuses evidence that carries them. The site
sends them only when the admitted snapshot sets
`commissioningEvidenceHardwareTypes` to `accepted`, which a coordinator from
this build does, so the coordinator and the sites may roll in either order.
The evidence is stored without a schema, so no CRD changes.

A server keeps the hardware of its latest passed commissioning. A server
commissioned before this build, or under a coordinator or a site from before
it, has no drive or port types, and a profile that names a drive's media or
interface or a port's type does not match it until it passes a new
commissioning. Do not roll the coordinator back while a commissioning it
admitted is running: that commissioning's evidence carries the types, and
the earlier coordinator refuses it.

## Capacity status

The capacity projector is **implemented** in every mode, and verified by tests
against a real API server and by the standalone smoke. It derives
`Prepared`, `Healthy`, `Available` and the hardware of every MachineCapacity
from the [commissioning proposal](https://github.com/datum-cloud/fleet/pull/185)'s
inputs, and nothing else writes them.

- **Where it runs.** The coordinator loop runs it after each pass, with the
  projector's own identity: the `fleet.datumapis.com-capacity-projector` role
  in Milo, a `fleet-capacity-projector` ServiceAccount in standalone, the
  `--synthetic-projector-client-cert-dir` client certificate in synthetic staging, and a
  `projector` token in the multi-plane run. The Metal controller role no
  longer holds `machinecapacities.updateStatus`. The projector role holds it
  and `machinecapacities/status.update`, which the MachineCapacity
  ProtectedResource declares, because a Milo with subresource authorization
  enabled checks a status write against the subresource permission.
- **The allocator does not read conditions.** It asks the projector to
  evaluate each candidate from live inputs (`Offer`), matches the profile
  against the hardware that evaluation returns, and pins that hardware on the
  allocation. Custody still decides. It reads each candidate's Device and
  custody first and evaluates only identified, visibly free capacity. One
  pass lists the provider project's Devices, plans and
  commissionings once, not once per capacity, and so does each projector
  pass. A capacity whose reads or evaluation fail is skipped; the error is
  returned only when nothing is offered.
- **Never Available by mistake.** These reasons cover a free server that
  nobody can be given. The allocator refuses each too.
  - `StillAllocated`: custody has no holder, but an `Active` or `Releasing`
    allocation names the server. It also shows for a moment at the end of each
    release.
  - `OperationInProgress`: an operation admitted for an earlier record of the
    server [may still run](#recorded-again). The message names it and gives the
    time. The projector may not read operations, so the coordinator reads them
    for it.
  - `WipeRequired`: an allocation held the server before, and its latest
    operation is not a wipe that proves each drive by serial number. It applies
    only where the manager serves physical customers, and only to capacity with
    an install target, because each customer who gets such capacity installs on
    it. Capacity with no install target is bound allocation-only, needs no wipe,
    and stays `Available`. The projector may not read `DeviceWipes`, so it does
    not see each reason the allocator has to refuse a wipe, such as a drive added
    since. A server that was never used stays `Available`, also on a site that
    asks for a verified wipe of every server.
  - `NoReleaseWipe`: the server's release would wipe it, and a site serving
    it does not report that it runs release wipes, so the release could never
    free it. Every release wipes but an allocation-only one, so this covers
    every adopted server and every server with an install target. A site that
    has not reported does not wipe here, though a staff recovery and a wipe
    request wait for its report. The allocator skips such a server and says
    why; a Machine waiting for an adopted one waits with that reason. A server
    already bound keeps its Machine. A site that cannot be asked leaves
    `Available` `Unknown` with `ReleaseWipeUnknown`.
  - `DrivesNotErasable`: a site serving the server wipes released servers,
    but would refuse this server's drives. The projector plans the drives as
    a bind now would, under the capacity's cleaning policy and what discovery
    reports, and checks them against what each serving site reports it
    erases. The message names the first drive the site would refuse and why,
    such as a drive that is not NVMe. The allocator makes the same check
    before it binds, skips the server and says why; a Machine waiting for an
    adopted one waits with that reason. A server whose policy does not
    resolve or cover its drives reads the cleaning reason instead.
- **Grants.** Every identity that evaluates capacity, the Metal provider and
  the projector, lists Devices across the provider project, because a
  duplicate in any namespace withdraws an offer.
  `TestEveryEvaluatorListsDevicesProjectWide` pins that in every mode. `TestOnlyEvidenceOffersCapacity` edits a
  failed server's status to `Available` and shows the allocator refuses it and
  the projector restores the derived status.
- **Inputs.** The Device and its lifecycle, custody for the same Device UID,
  the Device's current plan, its latest succeeded commissioning for the same
  Device UID, discovery currency by the admission rule, the cleaning policy
  resolver, and whether another Device in the namespace shares an identity
  alias anywhere in the provider project. Registration admission checks the
  other provider projects when capacity is registered and enabled; the
  projector does not read across projects. Aliases moved from registration to
  the inventory API package, so both compute them the same way.
- **Device pin.** Registered capacity counts its Device only while the
  Device's UID is the one registration recorded when it created the
  capacity. Capacity behind a Device recreated under the same name is not
  `Prepared` (`DeviceReplaced`), so the allocator never offers it.
- **Adoption.** The projector also lists the provider project's
  MachineAllocations, once per pass. Capacity whose Device incarnation an
  allocation adopted, in any phase, is not `Prepared` (`Adopted`) until a
  commissioning that finished after that allocation was created passes;
  see [Adopted capacity](#adopted-capacity). The projector's role reads
  MachineAllocations for this. A list the role does not allow yet
  (Forbidden) leaves every capacity not `Prepared`
  (`AllocationsUnreadable`), adopted or not, because the marker may already
  be cleared and an earlier commissioning must not re-pool a released
  adopted server. The other conditions and the status still write, and
  nothing is offered. Any other list error is returned. Projection resumes
  once the role grants the read.
  `TestAnUnreadableAllocationListNeverPreparesCapacity` pins this. Every
  environment must grant the capacity projector `machineallocations` get,
  list and watch before it takes the release that introduced adoption
  ([#664](https://github.com/datum-cloud/fleet/pull/664)): without the grant
  every server is withdrawn as `AllocationsUnreadable`.
- **Hardware ID.** A Device without a hardware ID never backs capacity
  ([#131](https://github.com/datum-cloud/fleet/issues/131)). The projector
  calls `inventory.CapacityBackingError` on the Device it reads and, when it
  fails, reads nothing else and leaves the capacity not `Prepared`
  (`DeviceUnidentified`). The allocator makes the same check on the Device it
  reads, whatever the evaluation offered.
  `TestAServerWithoutAHardwareIDIsNeverOffered` and
  `TestTheAllocatorNeverSelectsAServerWithoutAHardwareID` pin both.
- **Plan pin.** `Prepared` needs the latest commissioning's evidence to name
  the current plan's name, generation, digest and approval name. The approval
  name is derived from the plan's UID, so evidence under a plan recreated with
  the same name and content proves nothing (`PlanChanged`).
- **Cleaning policy.** The projector takes a resolver that returns a digest,
  `ErrUnresolved`, or another error, which makes `Available` `Unknown`. Standalone, synthetic staging and the multi-plane lab read and validate the
  named CleaningPolicy in the provider namespace. The allocator re-reads it
  before pinning its exact content.
- **Simulated commissioning.** The simulator site runs a `DeviceCommissioning`
  worker that inspects the hardware and firmware its enrollment records for
  the Device. Its burn-in sends nothing and takes no time: it journals one
  step named `simulated-burnin` and records the plan's duration, so its
  evidence is synthetic and says so. The enrollment gains `hardware` and
  `firmware` fields for it.
- **Standalone.** A `commission` phase runs before `allocate`, as two
  ServiceAccounts: a plan author and an operator. The fixture
  Device carries a `fleet.datumapis.com/hardware-model` label that the plan
  selects. The smoke checks that the provider cannot write capacity status
  and that the author cannot approve.
- **Multi-plane.** The provider project gets the projector, the two staff
  identities and a capacity operator, and the Metal provider reads
  commissioning evidence. The seed no longer writes capacity conditions. A
  `commission` phase runs before `allocate` in both runs: the plan author
  writes the local plan, another identity approves it, the operator
  commissions the Device, and the phase waits until the projector offers the
  capacity. The seeded Device carries the `fleet.datumapis.com/hardware-model`
  label the plan selects. The plan requires the fixture profile's hardware
  and a one-minute burn-in of the site image. In Redfish mode it also requires
  the lab's firmware inventory; the local VM reports no firmware, so its plan
  has no baseline.
  - The site must run the commissioning before any allocation exists, while
    the install must still be delivered before the site can start it, for
    the partition scenario. So one source revision enables dispatch for the
    commissioning and the next disables it again. The commissioning's
    handoff stays delivered and answered, and the site does not start an
    answered handoff again.
  - The local VM site runs a `DeviceCommissioning` worker. The local VM has
    no BMC, so inspection compares the hardware the site enrolls for the
    Device, which describes the guest it defines, with the plan. Burn-in is
    real: one network boot of the site image in burn-in mode on a scratch
    disk, proven by its one console receipt, after which the scratch disk is
    removed. It is timed like the Redfish worker's, from the boot server's
    delivery to the last sighting without the receipt, so a site that boots
    its guest directly, with no boot server, refuses commissioning.
  - The Redfish site registers the Redfish worker against the lab emulator.
    The `redfish-commission-mark` step requires exactly one effective `On` to
    target A, one passed burn-in receipt and no effect on target B, and the
    later Redfish counts start after it.
  - The harness keeps commissionings out of its install and wipe evidence by
    their site key.
- **Synthetic staging.** The staging handler no longer writes capacity
  status; the projector does.
- **Delivered.** The projector also writes `Delivered` on every capacity, from
  its spec, its DeviceClaim and the Devices recorded at that claim. A
  candidate Device is identified, not `Retired` and not being deleted. It is
  `True`, `Attached` when a Device is attached, and reads nothing then.
  Otherwise it is `False`, `AwaitingDelivery` with no candidate; `Arrived`
  with exactly one, whose model, and manufacturer when the claim names one,
  match the claim case-insensitively; `IdentityIncomplete` when that one lacks
  identity that attaching requires, naming what is missing; and `Mismatch` with another model or
  more than one candidate, naming them. A claim that does not exist, or a
  read that fails, gives `Unknown`, never `Arrived`. It is staff information:
  nothing allocates, counts supply or tells a consumer anything from it. The
  coordinator loop's pass recomputes it from the records, so a restart
  reproduces it. The projector reads DeviceClaims for it.

## Points for a person

These need a decision before the increment that depends on them.

- **What proves an allocation-only server was never touched.** Release
  checks the operations created under the allocation's authority. An
  operation whose record was deleted is not seen, and an installation or
  wipe created with the provider's or the release controller's identity,
  outside the allocator, is refused only at release, after it ran. Recording
  the custody fence at the claim, or an allocation-only check at custody
  admission, would close these at the cost of new custody rules.
- **Who may see which customer holds a server.** The provider UI lists
  MachineAllocations to show the Machine bound to each capacity. No staff
  role grants that list today, by the O10 decision, so the column reads
  unknown for staff without it.

- **Who approves commissioning plans.** No independent review is required. Plan writes and operation creation remain separate permissions.
- **O10: the sealed store for bootstrap payloads.** Chosen and implemented as
  `SealedPayload`; see [OS images and bootstrap data](machine-images.md).
- **Machine status writes by consumers in Milo.** Milo's authorizer, with
  subresource authorization off, checks a status write against `update` and
  `patch`, which the consumer and claimant roles hold. The power webhook refuses
  their power changes, but they can still write every other Machine status
  field. Closing it needs subresource authorization enabled in Milo, the
  Machine ProtectedResource to declare its status subresource, and the
  controller role alone to hold `machines/status.update` and `.patch`.
  Installation status has the same gap wherever the opt-in
  [Installation status webhook](#the-one-writer-of-installation-status) is not
  registered.
- **The power guard in synthetic staging and the multi-plane local Milo.**
  Neither runs `fleet-registration`, so neither has the power webhook, as
  neither has the creator webhook.
- **Synthetic staging needs its records imported again, new credentials and
  roles, and its old namespace deleted.** The cutover deletes the old records
  and reads none of them. Before the new manager runs in an environment, a
  person must, in order:
  1. Release every old synthetic allocation, or discard the synthetic state.
  2. Make sure each Device, with its BMC endpoint and identity, and each
     capacity exists in the provider project. Records GitOps already manages
     stay with it; import by hand only the ones it does not.
  3. Create three Milo identities that sign in with client certificates,
     bound to the `fleet.datumapis.com-device-coordinator`,
     `fleet.datumapis.com-device-wipe-requester` and
     `fleet.datumapis.com-capacity-projector` roles, and issue each a
     cert-manager client certificate. Where the manager runs with
     `--bootstrap-payloads`, also bind the first to
     `fleet.datumapis.com-device-bootstrap-reader`.
  4. Grant the manager's own identity, the Metal provider, the
     `metal.datumapis.com-controller`,
     `fleet.datumapis.com-device-installation-requester` and
     `fleet.datumapis.com-inventory-discoverer` roles in the provider project.
     Bind these roles and the projector's on the project, not on one
     namespace: evaluating capacity lists Devices in every namespace.
  5. Supply the site's enrollment.
  6. Delete the old `fleet-system-private` namespace and its Secrets.
  7. After rollout, verify a fresh allocation and a verified release.

  The commands are in [Moving from the Secret-backed
  staging](../../config/README.md#moving-from-the-secret-backed-staging). No
  run in this repository exercises synthetic staging, so a person runs these
  steps in a staging environment before merge.
- **Retiring the single-plane local VM harness.** C removed
  `hack/local-vm/run.sh`, `task local-vm:acceptance` and `cmd/fleet-local-vm`,
  because the multi-plane local VM mode runs the same workers. A person should
  confirm that the single-plane run is not needed.
- **The multi-plane creator webhook gap.** The local Milo in the multi-plane run
  enforces the CRD rules but registers no creator webhook. A forged
  `spec.creator` is therefore not refused in that run, and the run does not
  prove the webhook. A person decides whether the run must install it.

Already decided by a person: [where an allocation's private facts
live](#where-an-allocations-private-facts-live-o8). The [cutover
decisions](#cutover-decisions) are recorded for review and are not yet
confirmed by a person.

## Adding an operation kind

A new kind, such as `DevicePowerOperation` or `DeviceCommissioning`, plugs into
four seams. It needs no change to the coordinator. The test-only kinds in
`internal/custody/testkinds_test.go` use every seam. Copy them.

1. **Register the kind.** Add a `custody.Kind` to the registry with:
   - its GroupVersionKind, constructors, and an `Items` adapter;
   - a digest of its exact inputs (`custody.SpecDigest` covers the whole
     spec);
   - its naming rule: `DeterministicName` with a `Name` function for provider
     and release kinds, or `GeneratedName` for staff kinds. A row can override
     it with its own `Naming` and `Name`;
   - its `Deadline`, and `Effectful` if it can reach the server;
   - `Supersedes`, if a newer pending operation of the same kind and the
     same authority should cancel an older one, as power needs. It never
     cancels another kind's operation;
   - `Check` for kind-specific admission checks. They run after the shared
     preconditions, before the custody update, and return a named refusal,
     such as power's `SystemUUIDMismatch` or `DiscoveryNotCurrent`. A check
     sees the same Device object the snapshot records, the coordinator's
     injected clock as `Admission.Now`, and `Admission.DiscoveryInterval`.
     A refusal whose condition can clear by itself sets `Wait`, the most a
     queue row's operation waits for it in `Pending`;
   - `Reasons`, every refusal reason the kind raises, each marked as raised
     by the coordinator, the worker, or both. A refusal with a reason that is
     neither shared nor declared is recorded as `UndeclaredReason`;
   - `SnapshotExtra`, for bounded fields the kind adds to the snapshot, such
     as the reset types discovery offered. The worker sees what admission
     saw;
   - `Stoppable`, if the requester or a holder change may end a running
     operation early. Its Go type then implements `ops.Stoppable`: a
     `stopRequested` spec field and `InputSpec`, the spec without it, which
     is what the digest and the site see. See [Stopping an
     operation](#stopping-an-operation);
   - `AdmitWithin`, if a pending operation expires when it is not admitted
     in time, as a session does;
   - `BMCOnly`, if the kind acts on the BMC and leaves the server's disks and
     power alone, as a BMC reset does. See [BMC resets](#bmc-resets) for what
     that changes at admission and in custody;
   - `Disk`, exactly when its outcome records a disk effect: what the kind
     does to the boot disk (`DiskInstalls`, `DiskErases` or
     `DiskClearsOthers`), which decides the [boot disk
     record](#what-is-on-the-boot-disk). Registration refuses a kind that
     records a disk effect without one.

   Embed `OperationEnvelope` inline in the spec, and use `OperationStatus` as
   the status. Add the CRD with the same envelope, the immutable-spec rule and
   the phase rule, plus a ProtectedResource and roles.
2. **Add its rows.** Add one `custody.Rule` per row of the #174 operations
   table: the creator class, the authority type, the holders it admits from,
   and whether it queues. Staff rows never queue. To admit
   a new service principal, add its class to the coordinator's principal
   configuration. Never hard-code an identity.
3. **Implement its site worker.** Implement `site.Kind`: `Check` runs after the
   framework's checks and must not change the server, and checks the
   capabilities the kind uses. `Run` performs every effect through
   `Work.Step` with a `site.Step`. Give each step a bounded `Payload` for what
   its observation needs, and an `Observe` that reads the server and that
   payload to show whether the step took effect, for a resumed worker or
   a lost response. Mark a step `Idempotent` only if sending it twice is
   harmless. Implement `site.Recoverer` if the kind must not run a second
   time once a site process began it. A stoppable kind implements
   `site.Stopper`: `ObserveStep` shows whether one journaled step took
   effect, and `Stopped` builds the evidence from the settled steps. The
   framework never runs a stoppable kind again once an earlier process began
   it. Return the
   typed evidence. The framework owns the fence, the journal, the credential
   lookup, the TLS pin and identity checks, the deadline, and result delivery,
   and a kind never implements them. A Redfish kind reads its connection from
   `Work.Connection` as a `*site.RedfishConnection`. A `site.ManagerKind` gets a
   `*site.ManagerConnection` instead, which opens even when the BMC answers for
   its manager and not for the System. Register the worker in
   the site's `Runner.Kinds` under the kind's name. See
   `internal/site/redfishwork` and its tests.
4. **Define its evidence.** Set `Evidence` to `custody.StrictEvidence` over a
   typed, bounded Go struct. Its validator receives the operation, and sees
   the evidence of every phase, so it checks only what holds for all of them.
   Set `EvidenceRequired` if a success without evidence proves nothing, and
   `ProvesSuccess`, with `custody.TypedProof`, to require what only a success
   must prove, such as reset proof for a restart. A success it rejects ends
   `Failed` with `InvalidEvidence`. Unknown fields, oversized evidence and
   trailing data are rejected, and the result then proves nothing. Evidence
   never carries a credential or a raw BMC response.

Test the kind with the shared harness in `internal/custody`: register it
beside the defaults, and run its refusals, admission and results
against a real API server.

## Device power operations

This section records how Fleet implements the power kind of the [device power
operations proposal](https://github.com/datum-cloud/fleet/pull/173) (#173)
on this foundation. Step P1, the control plane, is
**implemented**: the coordinator admits power operations in
every mode the cutover wires. Step P2, the site worker, is **implemented**
behind the site worker contract. Only the manager's customer power request
creates power operations, under `--physical-customer-lifecycle`. It
follows [Adding an operation kind](#adding-an-operation-kind), and adds the
two [foundation seams](#foundation-seams-power-added) below. The worker
changes no coordinator behavior and no site framework code, and adds only
reasons to the kind's reason table. The kind joins the creator webhook's
governed kinds, standalone's creator policy and each coordinator's access, and
`TestEveryOperationKindIsGoverned` requires every operation kind to be
governed.

| Piece | Decision |
| --- | --- |
| Inputs | `action` is `On`, `ForceOff`, `ForceRestart`, `PowerCycle` or `GracefulRestart`, which only a customer restart uses. A provider restart also carries the Machine's `restartRequest`. A staff operation requires `expectedSystemUUID`, in lowercase canonical form. Its reason is the envelope's `serviceRequest.reason`, which is already required, rather than a second field. A provider operation omits `expectedSystemUUID` and requires `machineGeneration`. CEL enforces both. |
| Names | The kind's rule is a generated name, which the staff rows use. The provider row sets its own rule: a restart is `<allocation>-power-<Machine generation>`, and an operation that applies `powerState` carries `readingAt`, the time of the reading that showed the difference, and is `<allocation>-power-<Machine generation>-<readingAt in Unix seconds>`. So one reading never sends two commands, and an allocation name is at most 200 characters. CEL allows `readingAt` only on a provider `On` or `ForceOff`. |
| Rows | The Fleet provider for Metal, with `allocationRef`, from holder `Allocation`, queued. Staff, with `serviceRequest`, from holder `None`. |
| Admission checks | `SystemUUIDMismatch` compares `expectedSystemUUID` with the recorded UUID. `DiscoveryNotCurrent` requires the inventory read to come from the current BMC endpoint, within twice the discovery interval on the injected clock, and to include the recorded system. `ResetTypeNotOffered` refuses only when discovery observed the system's reset actions and they lack this one. Otherwise, as when the BMC offers none or discovery could not read its ActionInfo, admission goes ahead and the worker checks the live BMC, ending `Failed` with nothing sent if the action is not offered. Discovery marks each system whose reset actions it read in that pass, even when the list is empty, and only that mark counts as observed. `SystemUUIDNotRecorded` refuses a staff request for a Device with no recorded UUID. These run before rules 5 and 6, so their reasons are the ones reported. Discovery can return, so a provider operation refused `DiscoveryNotCurrent` waits in `Pending` for up to twice the discovery interval, counted from when it was created or the Device's last operation finished, and only then ends `Failed`. A staff operation fails at once. |
| Snapshot | `resetTypes`, the power actions the system offered; `systemID`; and `resetTypesObservedAt`, when discovery read them. |
| Replacement | The kind sets `Supersedes`, so a newer pending provider operation for the same allocation replaces an older one. It never replaces another kind's operation. Only an operation the provider row admits replaces anything, so staff requests, and a staff request naming a customer's allocation, replace nothing. |
| Evidence | `requestSentAt`, `power.before`, `power.after` and `resetEvidence`, typed in the CRD and decoded strictly, at most 1 KiB, and required for a `Succeeded` result. Observations are in time order. `resetEvidence` needs a sent command, and only a restart or power cycle may carry it. A success must also prove itself: both reads, `power.after` in the requested state (`Off` for `ForceOff`, `On` otherwise), a sent command unless `power.before` already showed that state, and for a restart or power cycle, a sent command and `resetEvidence`. Anything less ends `Failed` with `InvalidEvidence`. They are recorded in `status.evidence`, where every kind's evidence lives, not at the top level of status as #173's example shows. |
| Roles | The **device power operator** inherits the viewer and creates only `DevicePowerOperation`. It does not read MachineAllocations. The **device power requester** is the Fleet provider for Metal's role. The viewer and coordinator cover the new kind. |
| Discovery | Power reads the `ComputerSystem.Reset` types the Device's observed System offers, which BMC discovery records with GETs only. |

### The power worker

| Piece | Decision |
| --- | --- |
| Before the command | The framework checks the credential, the pin and the System's identity. The worker then checks the expected system UUID against that System (`SystemUUIDMismatch`) and that the BMC still offers the action (`ResetTypeNotOffered`). It reads the power state once: a transition state refuses with `PowerStateNotSettled`, and a restart or power cycle of a server that is off refuses with `NotPoweredOn`. Each refusal sends nothing and ends `Failed`. |
| Late and repeated starts | No start-by window. A power operation that no site process began runs at any time before its deadline, and ends `Stale` with nothing sent after it. One that a site process began, found by a later process with no journal, is never sent again: it ends `StepFailed` with the outcome unknown. See [the begun record](#the-begun-record). |
| Already in the requested state | `On` of a server that is on and `ForceOff` of one that is off send nothing and succeed, with no `requestSentAt`. |
| The one reset | One journaled step. Its payload records when the command was sent, the power state read before it, and the BMC's `LastResetTime` as the baseline. A response the BMC returns refusing the command is an error. A lost response is not: the worker watches for the effect. |
| Success | `On` and `ForceOff`: the requested state appears within three minutes of the command. A restart or power cycle: within three minutes, or ten for a `GracefulRestart`, the BMC's `LastResetTime` moves past the baseline, or the worker sees the server off, and then the server is on again. `resetEvidence` records which. When the BMC reported no reset time before the command, only seeing the server off proves a restart. A restart the server made by itself between the baseline read and the command would also move the reset time; the window is one request long, and the BMC's clock is not trusted enough to compare against the send time. |
| Lost response or resumed worker | A resumed worker reads the journaled payload instead of reading the server again, and watches for the effect. It never sends a second reset. |
| Not proven | A reset whose effect does not appear in time (a graceful restart's message says the server may still restart and the outcome is unknown), a BMC that refused the command, and a BMC that starts reporting another system after the command all end `Failed`. |
| Registration | A Redfish site registers the worker as `DevicePowerOperation`. The local VM and simulator sites have no BMC and no power worker, so they refuse a power operation as an unsupported kind, with nothing sent. |

The lab BMC records `LastResetTime` and adds faults for a withheld request, a
hidden reset time and an identity swap, as [the Redfish
lab](../operations/redfish-lab.md) describes.

### Customer power

| Piece | Decision |
| --- | --- |
| Request | The Metal provider asks the allocator for the Machine's power and its restart request. `powerState` `On` is the action `On`, and `Off` is `ForceOff`. `powerState` has no default: unset means Fleet does not manage the Machine's power, and no operation is created whatever the server's state, so a freshly installed server that boots on is never forced off. A request created before `powerState` was cleared still runs. Machines stored with `Off` before the default was removed keep it, and stay managed. A request whose full discovery read lapsed waits in `Pending`, as [the admission checks](#device-power-operations) describe, and runs once discovery reads the server again. If discovery stays away past that bound, the request ends `Failed` and is retried at once on the next current reading. |
| When it is due | `powerState` is a lasting setting. Every decision needs a current reading, one at most 10 minutes old by the allocator's clock; a reading ahead of the clock counts as current. A current reading that differs creates an operation unless one of this allocation's power operations is pending or running, another operation holds the server (custody's active operation is not one of them), or the retry wait has not passed. It is named from that reading, so a retry or a second pass finds the same operation. After an attempt, failed or succeeded, the next waits for a current reading taken after a wait that doubles from 1 minute to at most 60, counted from this generation's attempts in a row for the action; no counter is stored. The count starts again when the next attempt comes 2 hours or more after the last one ended and a reading between them showed the setting met. A succeeded attempt ended with such a reading; after a failed one, `pendingSince` shows it, for the present difference only. A server that reaches its setting and soon leaves it again therefore keeps backing off, and so does one whose attempt failed and that could not be read for that time. An attempt that ended before it ran (`Expired`, `Superseded`, `Withdrawn`, `Stale`, `Stopped`, `DiscoveryNotCurrent` and the other reasons that send nothing) is tried again on the next reading. `ResetTypeNotOffered` and `UnsupportedKind` are not tried again until the setting changes. A drift after a success, such as a shutdown from inside the OS, is applied again on the next current reading taken after that wait. One exception keeps an older request from undoing a newer one: a changed `powerState` replaces a pending operation for the other action even on a stale reading, named from that reading. It never replaces a restart of the current generation. |
| Restart | `spec.restartRequest` is a token. Each new value asks for one restart; clearing it, or setting a value an operation of the allocation already carries, asks for nothing. A value the Machine carried when it was bound asks for nothing either, so customer admission in the production Milo root refuses a Machine created with one; elsewhere the allocation's record has the same effect. The restart is named from the Machine generation like any provider power operation, and carries the token in `spec.restartRequest`, so the allocator finds it by listing the allocation's power operations and never creates a second one, after a crash or a manager restart included. The allocator also writes the token to the allocation's status as the last one served, with the version it read, before it creates the operation. A token equal to that record is never served, so deleting the old operations does not make the Machine's current token look new. A crash between the status write and the create loses that restart, and a create that fails gives the record back where it can; the owner asks again with a new token, and the server is never restarted twice for one. A restart comes first in its generation: the setting waits while it is pending or running, so the Machine's CRD refuses an update that sets a new `restartRequest` and changes `powerState` together, and the two are asked in separate updates. The refusal covers one update only: when the manager has not yet read a restart and the owner then changes `powerState`, it reads both at one generation, runs the restart, and applies the setting once the restart ends. The CRD also refuses an update that sets a new `restartRequest` while `powerState` is `Off`, with "Power is set to Off. Power on first.", because the setting would undo the restart. Otherwise the restart is created whatever the observed power; a server that is off refuses it at the site with `NotPoweredOn`, and the request is not repeated. |
| Restart action | `GracefulRestart` when discovery observed that the BMC offers it, otherwise `ForceRestart`. A BMC whose reset types discovery could not read gets `ForceRestart`, which the site checks against the live BMC. The site watches a graceful restart for ten minutes, because the operating system shuts down first, and the other actions for three. A graceful restart not seen in that window ends `Failed` with reason `StepFailed`, which custody counts as unproven: the operating system may still restart the server, and the message says the outcome is unknown. The operation model has no separate unknown phase. Fleet does not follow it with a forced restart, because the request asked for one restart. The customer asks again with a new token. Only a provider restart carries `restartRequest`, and only a customer restart is graceful: the staff menu keeps its four actions. |
| Adopted Machines | The allocation records the Machine's `powerState` at the bind, and `powerState` is served only once the customer has changed it from that value. Fleet records that change on the allocation's status, so setting the bind-time value again afterwards asks for it. A restart, or any update that leaves `powerState` alone, never turns the bind-time value into a request. An adopted allocation made before the bind-time value was recorded serves nothing until the customer changes `powerState` from the value Fleet first reads from its Machine. Restart needs no extra rule: the token the Machine carried at the bind is recorded as asking for nothing. |
| Rollout order | An older site worker refuses `GracefulRestart` with `InputMismatch`, because it does not know the action, and the restart ends `Failed`. Upgrade the site cell with or before the manager. |
| Observed power | The manager's power projector stays the only writer of `Machine.status.power`, with the time of the reading and `pendingSince`, as [Machine power](#machine-power) describes. `pendingSince` is the time of the first current reading that differed while nothing else held the server. It is kept through retries, waits and `Unknown`, and cleared by a matching current reading, a cleared setting or a new Machine generation. The `PowerRequestFulfilled` condition says [why a request waits](#why-a-power-request-waits). |
| Events | The projector records best-effort Events on the Machine in the consumer's project, with a name and UID derived from the Machine, its generation, the Event's kind and the reading time. The projector reads each name through an uncached client before it creates the Event, because Milo's Events API does not refuse a second Event of one name, so a repeated pass or a restarted projector records none twice; an Event whose read fails is skipped. `PowerApplied` follows a current reading that shows a setting Fleet acted on; `PowerPending` is a warning once per `pendingSince` after 10 minutes, but not while a server that left its setting after a succeeded attempt waits for the next one, for up to 70 minutes after that success; `PowerReapplied`, with `metal.datumapis.com/power`, follows the start of an operation that returns the server to a setting the condition last read as met, or that the last attempt reached before the retry wait, with no other operation finished since, so it never follows Datum's own install. A refused Event is logged and holds back nothing. The manager's Milo role grants `core.miloapis.com/events.create` and `core.miloapis.com/events.get` for these Events and the [Machine activity](../enhancements/machine-activity/README.md) result Events. |
| Simulator | The simulator site registers a power worker for its simulated servers, and its fixture discovery reports each server's power and offers every action. A restart is proven only by the server's reset time moving to the command. The reset step journals the power read before the command and the send time. A resumed run, whether the step finished or not, reports both, and never treats the command's effect as a server that needed none. A test-only fault makes a server ignore resets, so a power operation ends `Failed`. |
| Not yet verified | The manager's power projector makes the power request under `--physical-customer-lifecycle`. No run on a physical site has verified it. The synthetic staging provider does not make it: it accepts only Machines whose power is unset or `Off`, and the harness runners do not change power. |

### Foundation seams power added

Power needed two general seams in the foundation, and adds them rather than
working around their absence:

- **A kind check can wait.** Rule 7 runs before rule 5, and a kind check
  could only refuse, so a short discovery lapse failed a provider power
  request for good: it is named from the Machine generation, and is not
  created again until the generation changes. A check refusal now sets
  `Wait` for a condition that can clear by itself, and a queue row's
  operation waits for it in `Pending`, bounded as above.
- **A kind can require proof of a success.** The evidence hook sees every
  phase's evidence, so it could not require what only a success proves, and
  a `Succeeded` restart with no reset proof, or with the empty object `{}`,
  was accepted. `ProvesSuccess` runs on a `Succeeded` result's evidence only.

### Worker gaps that remain

Each needs a change in the site framework or the harness, and none is worked
around here.

- **No end-to-end run creates a power operation yet.** Both multi-plane runs
  and the synthetic staging write fixture discovery, which reports every
  server off and records no reset types. Admission then leaves the reset-type
  check to the worker's live read, but no run's phases create a power
  operation. The power phases
  need real BMC discovery in the Redfish run, or fixture discovery that
  reports the server's power.
- **Delivery latency.** A power worker has no start window, so a slow
  delivery no longer fails a power operation. It runs when it is delivered,
  if its deadline has not passed.
- **A swap before the command is reported as `DeviceIdentityMismatch`.** The
  framework verifies the System's identity before a kind runs, with the
  shared reason. #173 names this refusal `SystemUUIDMismatch` at the worker.
  Power raises `SystemUUIDMismatch` only for a swap after the framework's
  check.

## Device management sessions

A `DeviceManagementSession` lets a customer reach their server's BMC for a
bounded time, through the site's gateway and the session relay described in
the [BMC session data path](bmc-session-datapath.md). This section covers the
kind, the stop rule it needs, the site's handling of a stop, where the site
reports its relay, the site worker, and how the session's connection reaches
the requester. The Fleet provider for Metal creates sessions for a customer's
[`MachineManagementSession`](bmc-management-sessions.md).

| Piece | Decision |
| --- | --- |
| Inputs | `profile` is `Observe`, `Power` or `Boot`. `clientPublicKey` is the client's Ed25519 key, `ed25519:` and the standard base64 of its 32 bytes. `ttl` is more than zero and at most one hour. `sequence` numbers the allocation's sessions. `stopRequested` is the stop request. CEL enforces each, and the spec holds no object UID and no project name. |
| Names | `<allocation>-session-<sequence>`, so its allocation name is at most 200 characters. |
| Rows | The Fleet provider for Metal, with `allocationRef`, from holder `Allocation`, queued, like provider power. There is no staff row. |
| Deadline | Admission time plus `ttl`. A session that is not admitted within five minutes is cancelled with `Expired`. |
| Inputs the site sees | The spec without `stopRequested`. The digest covers the same, so asking to stop changes neither. |
| Snapshot | The Redfish System ID discovery read with the recorded system UUID, so a site with no enrollment for the Device finds the System. Until discovery has read that system, the session waits as `Pending` with `DiscoveryNotCurrent`. |
| Evidence | The commands the session sent: each command, when it was sent, and whether its effect was proven. At most 64, in time order, each allowed by the profile. `Observe` allows none, `Power` allows `On`, `ForceOff`, `ForceRestart` and `PowerCycle`, and `Boot` adds `BootOncePxe` and `BootOnceHdd`. A success needs evidence, and every command in it proven. While the session runs, its status evidence holds only `connection`: see [Publishing the connection](#publishing-the-connection). A final result never carries it. |
| Roles | The **device session requester** is the Fleet provider for Metal's role: it creates, reads and stops sessions, and reads custody. The viewer and coordinator cover the new kind. |
| Who may stop | Only the creator, matched by username, may change a session's spec, so only the creator asks to stop. The creator webhook enforces it in Milo, and standalone's creator policy on a plain cluster. |

### Stopping an operation

A kind marked `Stoppable` can be ended before its deadline. Only
`DeviceManagementSession` is stoppable. The coordinator stops a running
operation when:

- the requester asks, by setting `spec.stopRequested` to `true`. CEL lets it
  change only from `false` to `true`, never back, and keeps the rest of the
  spec immutable. Deleting an operation that was delivered also asks; or
- the holder no longer matches the operation's authority, as when
  `BeginRelease` moves an allocation's Device to `Release`.

A pending operation whose requester asks to stop is cancelled with `Stopped`.
A running one is stopped in this order:

1. In one custody update, the coordinator records the stop on the active
   operation, with its reason, `Requested` or `HolderChanged`, and raises
   custody's fence. The active operation keeps its admission fence, inputs
   and deadline; the stop records the new fence. The operation's status
   reads `Stopping`. A stop is recorded once and never changed or withdrawn
   while the operation is active; CEL enforces it.
2. The Courier delivers a stop assignment through either transport, the site
   API or the handoff. It is the run's assignment at the stop's fence, naming
   the run's fence.
3. The site's run lock raises the stored fence first, and the running
   worker sees it and stops. A cell that is draining still starts a stop.
4. The site never starts the kind for a stop. It observes each step the run
   journaled and did not mark done, records each proven step as done at the
   stop's fence, and stores the result at the stop's fence.
5. The coordinator accepts only a result at the stop's fence. The stopped
   worker's own result, at the admission fence, is refused as stale. A
   success becomes `Succeeded` with `Stopped`; evidence that does not prove
   every command ends `Failed` with `InvalidEvidence`.

A stop goes only to the site that admitted the operation. When that site was
removed from the configuration or renamed, the stop waits, and no other site
gets it or can report its result. The operation's status keeps the reason
`Stopping`, and its message names the site and says that it is not configured.
Configuring the site again under the same name delivers the stop. Otherwise the
operation ends `Failed` at its deadline plus the skew margin.

While an operation is stopping, it still holds custody, so a release's wipe
waits in `Pending` behind it and is admitted once the stop's result is in.

The stop can't prove what an earlier site process sent:

- A run no site process began sent nothing, so the stop succeeds with empty
  evidence. So does a run this process began that journaled no step.
- A run an earlier site process began, whose journal is lost, ends `Failed`
  with the outcome unknown. The site never runs a stoppable kind again in
  that case, because its evidence could not cover what was sent before.
- A step whose effect cannot be observed ends the stop `Failed`.
- A site that never answers leaves the operation `Failed` with
  `DeadlineExceeded` at the deadline plus the skew margin, as for any kind.

Each of these frees custody. Nothing about a stop is stored outside the site's
memory and the API objects.

### The relay endpoint

Each site may report one relay endpoint, the `https` origin where a session's
client reaches the site's gateway through the relay. It has a host, an
optional port, and no user, path, query or fragment. Over the site API it is
`GET /v1/relay-endpoint`; over the handoff it is on the Device's report
handoff, beside the delivery declaration. The coordinator side reads it per
Device from the serving site and keeps no copy. A site that reports no
endpoint reports none, as does a site API that answers 404 because it was
built before the endpoint existed, and a handoff with a missing or invalid
endpoint. The site API client refuses an invalid endpoint with an error. A
site reports the URL its `--bmc-session-relay-endpoint` flag names; see the
[relay runbook](../operations/bmc-session-relay.md).

### The site worker

A site registers the session worker when its relay flags are set. A Redfish
or hardware site reaches the real BMC; the simulator reaches its simulated
server's record in the site store. The worker:

1. Builds the virtual Redfish service on the connection the site's Access
   prepared, with the System's reset types and boot targets and the session's
   profile.
2. Makes a certificate for the session and a random route, registers the
   route with the relay as the site, and publishes the route and the
   certificate's pin once the relay holds it.
3. Serves the one connector that completes the gateway's handshake. A
   connection that takes the route without completing it, or a relay that
   drops the route, leads the worker to register the same route again.
4. Runs each command as a journaled step. Before it journals one, it prepares
   the server again through the site's Access: the operator's approved key,
   a new TLS handshake pinned to it, and the System's identity. It then sends
   the command and reads the server until it shows the effect, for up to 90
   seconds and never past the deadline. Only then is the step done. A
   response that is lost or refused is never sent again: the read decides
   it.
5. Ends at the deadline, when the customer's connector disconnects, or when
   a stop or a newer fence cancels it. Ending closes the stream.

| Outcome | Result |
| --- | --- |
| Deadline or disconnect, every command proven | `Succeeded`, with the commands. |
| A command whose effect was not shown | `Failed` with `StepFailed`, with every command and which were proven. |
| The server is no longer the admitted System, or its key is no longer the approved one | The command is not sent. The reply says the session ended and closes the stream. `Failed` with `DeviceIdentityMismatch`, `PublicKeyMismatch` or the Access refusal, with the commands sent before. |
| Stop | The run's own result is stale. The stop settles the journal: a step journaled done was proven, and one not done is read once. |
| The relay never held the route | `Failed`; nothing was sent. |
| The worker started again in the same process | `Failed`, with what the earlier run sent: a session does not resume. |

A transient Access refusal, such as an unreachable BMC, refuses that one
command and keeps the session.

### Publishing the connection

The customer's connector needs the relay endpoint, the route and the gateway
certificate's pin. The site reports the endpoint per Device. The route and
pin exist only once the site's gateway made them, so the site publishes them
as the operation's progress, on the path its final result takes. The hub
never writes to the site, and the site never writes to the customer's
project.

1. The worker calls `Work.Publish` with phase `Dispatched` and evidence that
   holds only `connection`: `route` and `gatewayPin`. The site stores it as a
   progress result for the assignment, apart from its final result.
2. Over the site API, `GET /v1/results` offers it beside final results.
   Forgetting it deletes only the progress. Over the handoff, the cell writes
   it to the assignment handoff's `observation.progress`. The hub reads it
   from there and never answers it, and a site that lost its store never
   adopts it as a result.
3. The coordinator checks it with the kind's evidence check and records it
   on the active operation as `activeOperation.progress`. Evidence it
   refuses ends the operation `Failed` with `InvalidEvidence`.
4. Custody's copy to status puts it in the operation's `status.evidence`
   while it runs. The final result replaces it, and storing the final
   result at the site deletes the progress.

A later progress result of the same phase changes nothing. The Fleet
provider for Metal reads `status.evidence.connection` and the site's relay
endpoint to give the customer the session's connection details; see
[Where the connection comes from](bmc-management-sessions.md#where-the-connection-comes-from).

### A draining site

A session can serve for up to an hour, which is longer than the site's
default drain limit. A drain starts no new run, but starts a stop. A session
still serving when the drain limit passes is cancelled and stores no result.
The next site process finds it begun with no journal, so it never serves it
again. A stop of it ends `Failed` with the outcome unknown, and the deadline
ends it if nothing stops it.

### Left to later work

- The session gateway worker, which implements `site.Stopper`.
- The session relay and the customer's connector.
- The Metal API that creates sessions and copies the relay endpoint to
  them.
- A flag that sets a cell's relay endpoint.

## Device disk wipes

An install refuses `target-disk-member` when its target shares a
filesystem, RAID set or volume group with another disk, and it never erases
that other disk. `DeviceDiskWipe` clears the signatures of disks staff name
by serial on one free server, so the next install can pass that check. One
Fleet admin holding the wipe operator role orders it alone, as #632 decided
in place of the second-person approval #627 chose, and the coordinator
checks the wipe against Fleet's own record of the server instead. Release's `DeviceWipe` is unchanged: it cleans an allocation's
disks under a cleaning policy on a network-boot site, and a hardware site
has no worker for it.

| Piece | Decision |
| --- | --- |
| Inputs | `expectedSystemUUID`, the recorded system UUID; `installTarget`, the serial of the disk the next install writes; and `disks`, 1 to 8 serials. CEL requires `serviceRequest` and refuses `installTarget` among `disks`, and a serial cannot be a kernel path. |
| Requester | The creator webhook sets `creator` to the caller, as it does for every operation, so the wipe records who ordered it. |
| Rows | Staff, with `serviceRequest`, from holder `None`, under a generated name. |
| Admission checks | `DiskWipeInputs` for the disks and install target. `DeviceNotActive`, `SystemUUIDNotRecorded` and `SystemUUIDMismatch` as power and install use them, and `HolderMismatch` while an allocation still names the Device. The hardware record is the drives BMC discovery records for the Device's System. `DiskWipeTargetMismatch` when that record does not list `installTarget` as exactly one drive outside a RAID volume. It is also raised when `installTarget` is not the target of the install the wipe unblocks: the Device's newest installation of this incarnation, in any phase, when it failed `target-disk-member`; otherwise its newest succeeded installation, while the record still lists the disk that install wrote, since staff may have replaced that disk. Only installations that ran count: admitted, and ended `Succeeded` or `Failed`. The newest is the latest to finish, then the latest created, then the last by name. When that install, or the newest succeeded one the check falls back to, names its disk another way than one drive serial, such as a path, a drive ID or several disks, the disk holding the installed OS is unknown, and `DiskWipeTargetMismatch` refuses the wipe. `DiskWipeDiskUnknown` when the record lists no drives, or does not list a named disk as exactly one drive outside a RAID volume. Each refusal fails the wipe at once. |
| No install on record | When the Device has no install on record, the requester alone chooses the disks and the install target: nothing checks which drive the server booted from, because a new server's old OS is what the wipe exists to clear. The evidence's `bootEntry` shows when the disk the firmware booted from was wiped. |
| Prerequisite | The BMC must report the server's drives, so BMC discovery records them, before a wipe is admitted. With one person ordering it, that record is the only check on the disks named, so a server whose BMC reports no storage cannot be wiped. An install does not need the record: it checks its target against the record only when the BMC reports drives. Discovery reads a Chassis's own Drives collection only when the System's Storage lists none, so a BMC whose Storage lists some drives while others appear only under a Chassis leaves those others out of the record, and the install and the wipe both refuse them. A drive that a Storage links under a Chassis it names as its enclosure, as on Supermicro BMCs, is a Storage drive and is recorded with the rest. Fleet keeps that rule: reading both would change the drive manifest existing allocations pinned and the disk count commissioning checks, and a drive a BMC lists in both places would become two drives with one serial, which both checks refuse. |
| Snapshot | `serialNumber`, `systemID`, the requester's username and UID, and the evidence fields this coordinator reads: `wipeEvidenceBootRoot`, `wipeEvidenceBootEntry`, `wipeEvidenceDropped` and `wipeEvidenceWindow`. The worker takes who ordered the wipe from here, never from the site. |
| Evidence | The steps, requester, when the wipe started and completed, the installer's source address, each disk's serial, size, device number and the signature kinds found and removed, how many kinds each of those lists left out, the `bootEntry` of at most one disk, and the power at the end. `bootEntry` is four uppercase hex digits, the `Boot####` the firmware's first disk boot entry used when it started from that disk. Custody accepts evidence without it. Typed in the CRD, decoded strictly and required for a success. A success must list every disk and leave the server off. |
| Roles | The **device disk wipe operator** creates `DeviceDiskWipe` and inherits the viewer. `DeviceDiskWipeApproval` and the approver role, which v0.0.13 shipped as alpha, are removed. |

### Identity limits

The wipe records the authenticated caller as its requester, and no second
person reviews it. The record names a person only as well as the role
bindings do:

- Bind the wipe operator role to personal accounts, one per person. A wipe
  ordered from a shared or service account names that account, not who
  ordered it.
- Anyone allowed to impersonate a holder of the role can order a wipe that
  records the holder as requester. The API server's audit log keeps the real
  caller beside the impersonated one. Grant impersonation only to those who
  may order wipes.
- A person with two accounts that both hold the role orders wipes under
  either name. Each wipe still names the account that ordered it.

### Upgrading from v0.0.13

A `DeviceDiskWipe` that v0.0.13 admitted and that is still running when
Fleet upgrades no longer matches its admitted spec digest, because its spec
named an approval, and it is refused. Before upgrading, let each running wipe
finish or reach its deadline. Deleting the wipe's object does not stop it and
does not free the server.

### A used server is remembered

Under the [unverified handoff](../../config/README.md#unverified-handoff)
setting, a server that nobody has held is bound without a wipe. A used server
taken for a new one would show one customer's data to the next, so custody
keeps a mark of its own, `DeviceCustody.spec.held`: the first allocation known
to have held the server, and every system UUID, serial number and drive serial
number it had while it was held.

**What can remove the other records.** No retention, garbage collection or
owner reference removes a `MachineAllocation`, `DeviceInstallation` or
`DeviceWipe`. The allocator deletes an allocation only when it never held its
server. Its release also deletes one that a crash left before its claim, and
only when custody shows that no claim was made: custody is of the same Device,
older than the allocation and without a mark, and no operation was admitted
under the allocation. Any other such allocation stays as `Released`, which
counts as use. No shipped role may delete an installation or a wipe, and only the
Metal controller's role may delete an allocation. A cluster or project
administrator can delete any of them, and so does deleting the namespace or the
project. A `Device` that is `Retired` can be deleted by inventory editors and
registered again, under its old name or a new one.

**The mark.**

- The claim writes it in the same update that names the holder.
- Discovery adds what it learns while the allocation holds the server, such as
  a replaced drive.
- Nothing Fleet does removes it, not even a verified wipe. A server with a
  verified wipe is bound with that wipe as proof, and the mark is not read.
- Custody with a mark outlives its Device. The coordinator no longer deletes
  it, and deleting it by hand leaves it `Terminating`. A Device registered again
  under the same name takes it over, out of `Retired` if it was there. Custody
  that is `Terminating` with a mark works like any other, so the name stays
  usable. It goes only when a person removes its finalizer, and the mark goes
  with it.

**The check.** A server counts as used when a mark, an allocation, an
installation or a wipe names its Device. It also counts when one of them shares
its system UUID, its serial number or a drive, compared without regard to case.
So registering it under another name does not hide it. A placeholder, such as
`Default string` or a serial number of zeros only, identifies nothing: it
matches no other server and counts as missing. A Device that lacks a
system UUID or a serial number, or whose drives discovery has not read with a
serial number each, counts as unknown. It is not bound, and an installation of
an allocation that already has it waits.

**Upgrading.** The coordinator marks servers that were used before this build
from the records that still exist, at its first pass over each Device. A server
whose records were all deleted before that cannot be recognized.

**Rolling out.** Roll out the `DeviceCustody` definition before the manager.
With an older definition the API server drops the mark, and the coordinator
reports an error on every pass over such a Device until the definition is
there. It still delivers that Device's operations, so customers who have a
server are served. No physical server is claimed for an installation meanwhile,
with a wipe or without: such a claim first asks the API server whether it would
keep the mark and the [wipe's proof](#a-wipes-proof-follows-its-drives).

**Rolling back.** Roll back the manager first, and the definition after it, so
this manager never runs with a definition that drops marks. An earlier manager
drops the mark from custody it writes, and deletes custody whose Device is gone.
So delete no records or Devices while the manager is rolled back. The next
manager marks the servers again from the records. It cannot restore a wipe's
proof that was dropped, so it refuses new installations on a server that was
claimed on that wipe until its next release.

**Servers claimed before the upgrade.** The same refusal meets a server that an
earlier manager claimed on a wipe, because that manager never recorded the
proof. During a rolling upgrade an earlier manager that still leads also drops
the proof from custody it writes. In both cases new installations on the server
are refused until its next release.

**Allocation-only customers are not covered.** An allocation-only customer
reaches the server outside Fleet, and neither its bind nor its release wipes
anything or looks for an earlier holder. So it can read what an earlier holder
left on the drives. That is how
[allocation-only binding](#reserved-capacity-and-allocation-only-binding)
works: the provider reserves such a server for a project by hand, and must
clean it first. An adopted server is not looked up either, because its disks
hold its own consumer's data.

**Limits.** The check covers one provider namespace. A server moved to another
provider project starts there with no record. Deleting the provider namespace or
project removes the marks with everything else, and waits until a person removes
the finalizers of marked custody.

**A server that is refused by mistake** needs a person. Someone who may write
`DeviceCustody` checks the server's drives, and then removes the mark that the
message names, and the old record if there is one.

`TestAUsedServerIsRememberedWhenItsRecordsAreDeleted`,
`TestTheClaimItselfMarksTheServer`,
`TestAnUpgradeMarksServersThatWereUsedBefore`,
`TestAnOlderDefinitionThatDropsTheMarkIsReported`,
`TestACurrentCustomerIsServedWhileMarksAreDropped`,
`TestAServerThatIsNotIdentifiedIsNeverTakenAsNew`,
`TestAServerIsLookedUpAgainOnceItsDrivesAreRead`,
`TestAMarkedServersNameStaysUsable`,
`TestAUsedServerWhoseCustodyWasDeletedByHandIsOfferedAgain`,
`TestAnAllocationThatNeverHeldItsDeviceIsDeleted` and
`TestAnAllocationThatMayHaveHeldItsDeviceKeepsItsRecord` cover it.

### A wipe's proof follows its drives

A wipe proves a server clean only while its drives stay put. A drive can be
moved into a server that a customer holds and back again, and the drive list
then matches the wipe once more.

- A claim on a wipe records that wipe in custody, as `spec.wipeProof`: its name
  and fence, when it began and the serial number of each drive. No operation
  replaces the record.
- On each pass the coordinator looks up the drives of every such record, and of
  every wipe that is a server's last result, in what discovery last read in the
  servers that allocations hold. When one was read there after the wipe began,
  it writes why to `spec.wipeProof.ended`. A wipe that is the last result also
  turns into `Failed` there with reason `DriveMoved`. The `DeviceWipe` itself
  keeps its status.
- This is final, also when the drive is back and whatever runs on the server
  later. Only a later wipe proves the server clean again.
- A claim on a wipe, and the admission and dispatch of an installation, read the
  record and make the same comparison with what is stored at that moment. An
  installation is also refused when custody does not record the wipe that the
  allocation names: after custody was lost and created again, after an earlier
  manager wrote it, and on a server claimed on a wipe before the upgrade.
- A refused operation's status says only that the server must be wiped, because
  the customer reads it. What names another server, allocation, wipe or drive is
  the refusal's `Detail`: the manager logs it, and custody keeps why a proof
  ended.
- A read from before the wipe changes nothing, so a drive that moved and was
  then wiped in its new place passes.
- With a `DeviceCustody` definition that drops the record, no server is claimed
  on a wipe, no installation that rests on one is admitted, and the coordinator
  reports an ended proof it could not keep.

**The way back.**

- **A server that a customer holds.** Its installations are refused, and its
  power still works. Delete the Machine. Its release wipes the server again, and
  that wipe replaces the ended proof.
- **A free server.** Its capacity reads `Available` `False` with reason
  `WipeProofEnded`, and the server status says the same. Order a
  [verified wipe of the free server](#a-verified-wipe-of-a-free-server). Its
  success replaces the ended proof. Do not edit custody to revive the proof.
  That would hand the next customer a server nothing shows to be clean.
- **Different hardware under the same name.** Custody, and so the ended proof,
  follows the Device's name. A server registered under the name of a retired
  Device whose proof ended reads `WipeProofEnded` although it never had that
  drive. Give different hardware a new Device name.

**What it cannot see.** Discovery reads each server every hour and keeps only
its last read. These are not detected:

- a drive that went into another server and left it between two reads of that
  server;
- a read that showed the drive, and was replaced by a later one while no
  manager ran;
- a drive in a held server whose storage discovery has not read, or whose
  discovered system UUID differs from the one its Device records: the comparison
  skips that server;
- a drive that was used in a server Fleet does not know, or in another provider
  namespace;
- a drive that a BMC does not report, or reports with no serial number or a
  placeholder.

Whoever moves a drive out of a customer's server must wipe it before it goes
into another one.

`TestAnEndedProofOutlivesLaterOperations`,
`TestTheNextReleaseReplacesAnEndedProof`,
`TestAnOlderDefinitionThatDropsAWipesProofIsReported`,
`TestAWipeProofDoesNotOutliveItsDrivesUseElsewhere`,
`TestARefusedInstallationNamesNoOtherCustomersServer` and
`TestAWipeProofEndsWhenAnotherHeldServerHadTheDrive` cover it.

### The release wipe worker

A hardware site registers `HTTPSDeviceWipe` for `DeviceWipe`. It erases
nothing until the site's `FLEET_DEVICE_WIPE` setting is `Enabled`; see
[release wipes](../operations/site-execution.md#release-wipes). Off, it refuses
each wipe with `UnsupportedKind`, as a site with no worker does.
The site reports what its release wipe erases with each Device's report, and
in the site API: the drive protocols, the cleaning methods it runs with a
`Full` read-back, the methods it runs with a `Canary` check
(`canaryMethods`), the most drives one wipe takes, and whether it hands the
drives to the HTTPS installer. It reports this only with a worker that is on
and has HTTPS boot settings it can use; otherwise it reports nothing, which
erases nothing. A hardware site reports NVMe, `Overwrite` and `BlockErase`
with a full read-back, `BlockErase` alone with a Canary check, 16 drives, and
the installer. The simulator, local VM and virtual media sites report every
protocol, `Overwrite` and 16 drives, no Canary method and no installer. A
site from before Canary checks reports no `canaryMethods`, so a drive whose
rule names `Canary` verification is not erasable there: the bind refuses the
server with `DrivesNotErasable`, and no Canary plan is ever sent to it.

**The bind and the wipe make one check.** One function decides whether a
wipe with a reported capability erases a set of planned drives. The manager's
bind runs it on the drives a release would plan, against each serving site's
report, counting only the methods whose evidence this manager takes. Each
site worker runs it on the admitted plan before anything is sent. It refuses
a plan with no drive or more than the site takes, a drive of a protocol the
site does not erase, a drive with no planned method the site runs with the
check its rule names (a `Full` read-back, or a `Canary` check for which only
`BlockErase` counts), a Canary check of fewer than 16 or more than 1024
samples or of a drive with fewer 1 MiB ranges than samples, a drive with no
serial number or no size, and two drives that share a serial number. Only for a site that hands its drives to the
installer does it also refuse a serial number the installer cannot name, such
as one with a space or over 56 characters. So the manager gives out no server
the site would refuse at release; see `NoReleaseWipe` and `DrivesNotErasable`
under [capacity status](#capacity-status). The check sees only the drives and
the site's report at the bind. A drive discovered after the bind, or firmware
that changes the methods a drive offers, can still make the release refuse
its wipe. Such a server strands, and once the drive or the policy is fixed, a
[staff recovery](#staff-recovery-of-a-stranded-server) wipes and releases it.
The bind does not check the boot NIC MAC and system UUID that the wipe's
admission snapshot needs: admission copies them from discovery when the
release admits the wipe, after the bind, and a server without them is refused
before any drive is written.

The worker boots the installer once in an
[erase window](https-install-contract.md#erase-windows), with the steps it
shares with the install worker under `devicewipe-` names. It refuses a plan
before it sends anything when the shared check refuses it. Each drive is
erased by the first method its plan lists, in the rule's order, that the
worker runs with the check the drive's rule names: `BlockErase` or
`Overwrite` with a `Full` read back, or `BlockErase` with a `Canary` check.
It counts `BlockErase` only when the coordinator that admitted the wipe takes
its evidence (`wipeEvidenceBlockErase: accepted` in the admitted snapshot),
and a Canary check only when it takes Canary evidence too
(`wipeEvidenceCanary: accepted`). It refuses a drive whose plan lists no
method it may run. The erase config names each disk's method, and for a
Canary disk `"verify": "Canary"` and its `samples`. Before it authorizes the
erase, and on each read after, it requires the installer to report each
disk's check and samples exactly as planned. The window serves only the boot
MAC the snapshot records.

**The installer writes nothing until it is let.** It finds each planned disk
by serial number, refuses a server with a missing, extra, duplicated or
resized disk, and posts `ready` with the disks it found under a random run
name. It also asks each planned disk's NVMe controller, with Identify, which
namespaces it has and how much capacity no namespace holds. Deleting or
detaching a namespace need not clear its flash, so the installer refuses a
drive with any unallocated capacity, any namespace allocated and not attached,
or any attached namespace other than the planned one, and a drive whose answer
it cannot read. A drive without namespace management has only the namespaces
it shipped with, and is refused only for a second one. A namespace that
native NVMe multipath reaches through several controllers is checked through
each of them. It asks again each time it checks the disks: once more after
the site authorizes the erase, before any disk is written, and once after
every disk's erase ended. The worker then checks,
in this order, that:

- the operation's fence is still the Device's highest, and it clears its own
  boot override;
- the BMC, over the connection pinned to the admitted key, still reports the
  admitted system UUID and serial number, and the server on;
- the window is still the one this operation opened, under its fence and boot
  secret, and the installer still waits in it;
- the disks the installer reported are exactly the planned ones, by serial
  number and size.

Only then does it authorize the erase. The authorization names the operation,
the fence, the boot secret's digest and the run, and the endpoint takes it for
no other. A report from another run, or from an earlier window, is refused.

**The erase.** Once authorized, the installer checks the server's whole disk
set again and then erases every planned disk at once, one goroutine for each,
overwrites and block erases alike. The first disk whose erase fails stops the
others, and its code is the erase's; the others' progress stays as far as it
came, and the erase is not complete. Once every disk's erase ended, the
installer checks the disk set a last time, and a change fails the erase with
`wipe-disk-changed` or the code of what changed, even though every disk was
erased. The disks share one record of progress and one lease, so progress
posts never overlap and each disk goes on only within the lease of the last
post the endpoint took.

An overwrite writes random data over the disk, flushes it, reads all of it
back and compares. A disk whose plan names a block erase is written by the
installer only for its Canary markers. Before it posts `ready`, the installer
requires that the drive's controller supports a Sanitize block erase and that
the namespace says its erased blocks read as zeros or as `0xFF`, and it
checks that again once authorized. The block erase opens the disk
exclusively before it sends the drive anything, waits out any sanitize the
drive still runs, starts its own block erase, polls the drive's sanitize
status, and then checks the disk:

- **Full** reads every byte back as the erased value.
- **Canary** writes a random marker to `samples` ranges of 1 MiB before the
  sanitize and reads exactly those ranges back after it. The disk is cut into
  ranges of 1 MiB from its first byte, the last one shorter when the size is
  not a multiple of 1 MiB. The first and the last range are always sampled,
  and the rest are drawn without repeats from `crypto/rand`. Each marker is
  the AES-256 counter-mode key stream under a fresh key from `crypto/rand`,
  so the installer can tell a surviving marker from other data without
  holding the markers in memory. It flushes the markers to the drive and
  reads each back before it sends the sanitize, and a marker that does not
  read back fails the erase with `erase-readback-mismatch` before the drive
  is sent anything. After the sanitize every byte of every sampled range must
  be the erased value: a surviving marker, or any other byte, fails the erase
  with `erase-readback-mismatch`. The markers are written after any earlier
  sanitize ended, so only this erase's own sanitize can remove them. 1 MiB is
  a multiple of every logical block size, and the largest check, 1024
  samples, writes and reads 1 GiB of each disk. A Canary disk counts as done
  once the sanitize covered it and every sampled byte read back; it does not
  claim that the rest of the disk was read.

A block erase that fails leaves the drive refusing reads and writes until
another sanitize succeeds. A sanitize carries on through a power loss, so a
later try waits for it before it starts another. Any mismatch ends the erase.
It posts its progress every minute, and starts no write later than five
minutes after the last post the endpoint took. Data it wrote before that may
still go from the server's memory to the drive, because it flushes a disk only
once it wrote all of it. After the five minutes it pauses, and after 30
minutes without an accepted post it gives up. It also gives up 10 minutes
before the operation's deadline, however long the server took to boot: the
endpoint tells it the time left when it serves the config. The deadline is
still planned as if the drives were erased one after the other, so a parallel
erase has more time than it needs.

What is verified, and what is not: the parallel erase, the Canary check and
the refusals around them are verified by unit tests against fake NVMe
controllers and disks in memory, under the race detector, and the erase
window's Canary fields by tests against a real API server with the
`BootWindow` CRD. No Canary check and no parallel erase has run on hardware.
How long a 10-drive server takes is therefore not measured, and neither is
whether a drive's block erase leaves any marker in place.

**The boot entries.** Once every disk is erased, checked and found unchanged,
the installer deletes the
[firmware boot entries Fleet's installs left](../operations/https-install.md#the-boot-entries-a-release-wipe-deletes).
The drives behind a RAID controller are erased before the installer is
authorized, so they are done by then too. The installer reports what became
of the entries with the finished erase, and no failure of theirs fails it. The site
writes the report to the evidence's `bootEntries` only when the admitted snapshot
sets `wipeEvidenceBootEntries` to `accepted`, because an earlier manager
refuses evidence with a field it does not know. Without that key the site
names the deleted entries in the operation's message. Custody checks the form of
`bootEntries` and nothing else: neither the wipe's proof nor the clean handoff
depends on it. Likewise the site adds a failed release wipe's boot window only
when the snapshot sets `wipeEvidenceWindow` to `accepted`, because an earlier
manager tries a refused wipe again when it carries any evidence. Unit tests cover this against a fake firmware, and tests against a
real API server cover the window's field. It has not run on hardware.

**What the worker watches.** It reads the endpoint every 30 seconds and the
BMC not at all, because some BMCs stop answering after about 780 reads of the
System. So a wipe reads the System as often for 16 TiB as for 1 TiB; see
[how often Fleet reads the System](../operations/site-execution.md#how-often-fleet-reads-the-system).
It gives up when the installer has posted nothing for 35 minutes.

**The end.** On `erased` the worker shows the server off, reads its identity
once more, closes the window and records each drive. It repeats an identity read
that the BMC refuses, one with no system UUID or no serial number, and one with
the right system UUID, another serial number and no SKU, because the recorded
serial number can be the SKU. It does so every 30 seconds for up to 10 minutes,
and reads the power each time. An identity
other than the admitted one fails the wipe at once. A BMC that does not answer
is waited for as [below](#a-bmc-that-stops-answering-after-a-wipe). Any failure closes the
window first, which stops an installer that is still writing, then clears the
boot override and forces the server off. There are four exceptions. When the
erase window was requested and never shown open, nothing was sent to the server,
so its power is left as it is. When a newer
operation holds the Device, the worker closes only its own window and sends the
server nothing. When a site process that takes over a begun wipe refuses it,
because the setting is off or the BMC's key differs, it also closes only the
window. When the server may have been started since it was wiped, its power is
left as it is.
The result is `Failed`, its message says how many drives were finished and
names the others by serial number, and the server stays held.

**Restarts.** The next site process follows an erase that
runs. One that finds the installer ready and not yet authorized makes every
check above and then authorizes it. One that finds the server still booting
ends the wipe as failed with no drive erased. That uses one of the release's
three steps, and the release starts the next. One that finds no window reports the outcome unknown.

A site sends its evidence only under an admission whose snapshot sets
`wipeEvidenceDrives` to `accepted`, which shows that the coordinator reads
`drives` and gave the wipe a deadline from its plan. It refuses any other wipe
before it sends anything. It plans a block erase only when the snapshot also
sets `wipeEvidenceBlockErase` to `accepted`, which shows that the coordinator
takes a block erase as proof. Under an earlier coordinator, a drive whose plan
also lists `Overwrite` is overwritten, and any other is refused.

The evidence names, for each drive, the method the installer reports in its
posts, not the one this worker would plan. Before it authorizes the erase, and
on each read after, the worker requires each reported method to be one the
drive's plan lists and the admission accepts, and a worker that opened the
window requires the method it asked for. A site process that takes over a wipe
an earlier build began records what that build asked for.

### A BMC that stops answering after a wipe

A release wipe and a [disk wipe](#the-disk-wipe-worker) are recorded only once
the server is shown off and its identity is read. A BMC that stops answering in
between does not lose the result at once, but a result is kept only when the
readings show that the server was not started in the gap:

- After a brief gap the worker asks again after 15 seconds, then at doubling
  intervals of up to 4 minutes. The site process that saw the erase end stops 30
  minutes after the first request the BMC did not answer, and always 4 minutes
  before the deadline. The wipe holds the Device until then, so a
  [BMC reset](#bmc-resets) of the silent BMC waits too. A site process that
  takes over from another and cannot reach the BMC has a
  [limit of its own](#a-silent-bmc-after-a-restart).
- A brief gap counts for nothing, because a server cannot boot and run anything
  in it. A gap is brief when the BMC answers again within 60 seconds of its last
  answer, or of the installer's report when that is later. Once the server
  should be off, a disk wipe allows 35 seconds from the first failed read, and
  either wipe allows 35 seconds from its own `ForceOff`. The worker reads the
  power every 5 seconds meanwhile.
- After a longer gap, `LastResetTime` must equal the one read before it. When it
  changed, or the BMC reports none, the wipe fails. **So a longer outage is
  survived only on a BMC that reports `LastResetTime`.** A BMC that reported none
  before the gap is not waited for any longer.
- A server that was shown off and then reads anything else fails the wipe, with
  a gap or without.
- The worker sends `ForceOff` only to a server that these rules show was not
  started again, never while the BMC is silent, and never once a newer operation
  holds the Device. The undo of a failed wipe follows the same rules, so it can
  leave a server on.

These rules refuse some good wipes. DMTF defines `LastResetTime` as the time the
system last came out of a reset, and Fleet's lab BMC moves it at a power on or
restart and not at `ForceOff`. No recording in this repository shows what a real
BMC does. One that reports no `LastResetTime`, moves it when the server turns
off, or changes it when the BMC itself restarts loses each wipe that has a gap
longer than a brief one.

While a release wipe waits, its `PoweringOff` or `CheckingEvidence` step has a
deadline, the end of the wait. The step does not name the BMC; the message of a
wipe that fails does. A disk wipe reports no steps.

A site process asked to stop does not leave a wipe at this point: the next one
has no reading from before the gap, and no proof of the drives the BMC erased.
The wait can therefore hold a rollout until the drain limit, for either kind.

A release wipe closes its erase window as soon as it sees that the erase is
done. A site process that takes over then goes by what it finds:

- The window closed: the wipe fails, because the earlier process left no result.
- The erase done, the window open, and drives the BMC erased: the wipe fails.
  Those drives are not erased a second time.
- The erase done, the window open, and no such drives: the wipe is recorded if
  the server reads off, or turns itself off within 30 seconds. A server that
  stays on is sent nothing, and the wipe fails.
- The erase still running: the process follows it to its end, as above. When
  the wipe has drives the BMC erased, it stops the erase instead, and the wipe
  fails: the proof of those drives is lost, and they are not erased a second time.

#### A silent BMC after a restart

A site process that takes a release wipe over needs the BMC before it can go on.
When the BMC does not answer, or answers but not for its System, the process
asks again for 2 hours and 2 minutes from the first failed try. An outage that
ends in that time does not stop the wipe. After it:

- The wipe ends `Failed` with reason `StepFailed`. Its message says that the BMC
  does not answer and that staff can reset it now. It has no evidence, so the
  server stays held and is not recorded as clean.
- The process closes the erase window, which stops an installer that still
  erases. It sends the server nothing, so the power stays as it is.
- The Device has no active operation, so custody admits a
  [BMC reset](#bmc-resets) that staff order. While the wipe runs, custody refuses
  one with `OperationInProgress`.
- When the BMC may still erase a drive, the message says so. Automatic resets are
  then held back [as after any failed wipe](#resets-and-bmc-erases). A reset that
  staff order is not.

The limit is longer than the 30 minutes that a wipe waits after its erase. Custody
admits the release's next wipe only on a complete discovery read of the last 2
hours. When the wipe gives up, the last such read is older, so the next wipe
waits until discovery reads the BMC again. After 30 minutes it could be admitted,
fail at once against the same BMC, and use up another of the release's three
wipes.

The limit counts for one site process. One that takes over during the wait starts
it again, but the wipe's deadline still ends it.

An outage that begins while a disk wipe clears the boot override, after the
server turned off, still fails the wipe at once.

### Wipe progress

The design is [wipe progress](../enhancements/operation-progress/README.md).
While the HTTPS wipe worker runs, it reports the step it is on, when the step
began, the step's deadline where it has one, and when the server last fetched a
boot file or posted to the installer endpoint. BMC reads do not count as a
report. The site keeps the latest report in memory, writes it at most once a
minute when only the report time moved, and logs each step change at info
level as `site operation step`. A report time held back by the one-minute limit
is written at the site's next read of the server after the minute.

The cell writes the report to the handoff's observation as `stepReport`, beside
the result, and numbers it with `stepSequence`. The number grows only when the
report changes, and the cell carries it forward from the handoff it holds, so a
site restart neither reuses nor loses it. The report's series is the cell
handoff's creation time. The manager's delivery pass reads each unanswered
handoff's report and the coordinator copies it to the wipe's `status.progress`.
It takes a report only for the active operation at its current fence and site,
in a known step, and later than the one it holds from that fence, by series and
then number. A new fence or a stop clears the step. It drops anything else, and a progress write the API server rejects, and counts
each dropped report once in `fleet_delivery_step_reports_dropped_total`, however
often the site sends it. It clamps the step's start and the
last report to the report's own time, so a fast site clock does not put either
in the future.

**Progress is status, never evidence.** The coordinator writes no custody field
from a report and reads none at the end. A wipe succeeds only on its result's
evidence, and the `Cleaning` gate opens only on that. Once the wipe ends,
`status.progress` is cleared and later reports are refused.

The coordinator records a Kubernetes Event on the wipe and on its Device at
each step change and once when it accepts the site's final result:
`Succeeded`, or a `Warning` with `Failed` or `Cancelled`. A wipe refused before
a site ran it has none. Event names and UIDs come from the wipe, the fence and
the step's start. The coordinator reads each name before it creates the Event,
because Milo's Events API does not refuse a second Event of one name, so a
retried pass or a restarted coordinator records nothing new. Events are best
effort; a failed read or write is logged and does not hold the status, and an
Event whose read failed is skipped. All the Events of one
delivery pass, for every wipe and for each retry of a status write that
conflicted, share two seconds. Once they are spent, the pass skips its remaining
Events, logs that once, and still writes the statuses, so a slow Events API adds
at most two seconds to a pass. A skipped Event is recorded later only if its
status write is retried in a later pass. The coordinator needs
`core.miloapis.com/events.create` and `core.miloapis.com/events.get`.

The staff portal shows the step in place of the phase on the Servers row and
the Server page, with the time since the last report, and the step's times in
the tooltip. In `InstallerRunning`, `Erasing` and `Verifying`, a wipe with no
report for 10 minutes reads `No report for …`.

The simulator, the local VM, virtual media wipes and the site API report no
steps, and their wipes show the phase as before. An attempt timeline is left
for later.

### Install and burn-in progress

The design is [operation progress](../enhancements/operation-progress/README.md).
`DeviceInstallation` and `DeviceCommissioning` declare steps as `DeviceWipe`
does, and their reports travel and are taken by the same rules. The HTTPS
install and virtual media install workers report the install steps, and the
HTTPS burn-in worker the commissioning steps. A step that expects a report
reads `reportExpected`, unless the site says the server is silent in it, as
the virtual media installer is while it writes. Each step carries its fixed
staff sentences in `stalledMessage` and `overdueMessage`.

**The kept step record.** The site keeps every step it began for the run, the
first and the latest 31, and sends the list with each report and, once it
holds the result, beside it. The coordinator merges the list into
`status.steps` by step and start, closes each entry at the next one's start,
`Failed` before `Undoing`, and keeps at most 32 entries, counting the rest in
`status.omittedSteps`. The record stays when the operation ends: the open
entry ends `Done` on success, `Failed` on a site failure, `Cancelled` on a
cancel and `Unknown` on a deadline, invalid evidence, a lost custody or a new
admission. A final list read beside the result is merged in a write just
before the ending write. `fleet_custody_step_entries_merged_total` counts the
entries added by kind.

**Waiting.** `status.waiting` names why an operation waits, from one set both
portals share, and since when. A pending operation maps its reason into the
set. An admitted operation of a kind that declares steps reads
`WaitingForSite` until its fence's first report clears it. The courier sets
`SiteUnavailable` after a minute of failed deliveries, or at once when no
site is configured for the Device, and `ServerCheck` while its check before
handing a customer install to the site cannot decide. It keeps the first
failure's time in memory, and only a change of reason is written. The
`Waiting` condition keeps the coordinator's own reason for staff.

**Each drive's erase.** A wipe's report carries each planned drive's state,
method, erased and read-back percent, and when its erase started and
completed. The site writes it at once when a drive changes state, and
otherwise at most once a minute. The coordinator drops an unplanned drive, an
unknown state, a repeat and a state that goes back, and keeps a drive's first
start and completion. `fleet_custody_drive_entries_dropped_total` counts the
dropped entries by kind. `Complete` is progress, never proof.

**The installer's heartbeat.** The network boot installer posts `started`
every minute while it writes, with the code `boot-data` once it writes the
first-boot data, and the boot endpoint records the last post's time. A
repeated post records no Event. The site reads that time as the server's
report.

### A verified wipe of a free server

A server that an allocation held is offered again only when its latest result
is a verified wipe. Before this, only a release made one. Any later operation,
such as a staff install, or a drive that was used in another server, left the
server out of use for good, with `WipeRequired` or `WipeProofEnded`.

A `DeviceWipeRequest` is a staff request to give such a server a verified
wipe while nobody holds it. Like a
[recovery](#staff-recovery-of-a-stranded-server), it is a request and not an
operation: custody never admits it, and the release controller is the only
writer of its status. The release controller plans the wipe and creates it as
an ordinary `DeviceWipe`. The coordinator admits that wipe, the release wipe
worker runs it, and custody checks its evidence exactly as it does a release's.
So there is one wipe, one worker and one proof, and a wipe made this way frees
the server as a release's wipe does.

**Which operations end a verified wipe.** The wipe stays the server's latest
result only while custody itself shows that no later operation was sent to the
server. The one record that shows it is that custody never admitted the
operation, because nothing is delivered before that:

| How the later operation ended | Is the wipe still valid? | Why |
| --- | --- | --- |
| Refused at admission, or expired, superseded, stopped or deleted while it waited | Yes | Custody never named it, so its fence and last result did not change |
| Refused after its status recorded an admission that custody did not take | Yes | The same |
| Ended after custody took its admission and before its status showed that (`Withdrawn`) | No | Nothing was delivered, but the withdrawal replaces the wipe as custody's last result |
| Deleted after its admission, or ended with no record of it left | No | Custody keeps it active until the site's result or its deadline, and then records how it ended |
| `Succeeded` | No | It ran |
| Failed at the site, for any reason, such as `Stale`, `UnsupportedKind` or `BMCUnavailable` | No | That nothing was sent is only the site's word, and its record that it began may be lost |
| Failed for evidence or a reason that custody cannot accept | No | What it did is unknown |
| Passed its deadline | No | Custody does not record whether it was delivered, so silence shows nothing |
| Stopped after its admission | No | The site may have begun it |
| Refused after custody was lost while it ran | No | The wipe's result was lost with custody, and the operation may have run |
| A BMC reset, however it ended | Yes | It does not touch the server's drives; its result is kept [apart](#bmc-resets) |

So a staff install that the site refuses before it changes anything still costs
the server its wipe, and the server needs a new one. To keep the wipe there,
custody would have to record each delivery before it is made, or to trust the
site's word. Neither is implemented.

**Why a request and not a staff `DeviceWipe`.** A wipe's spec carries its
plan: every drive with its rule, methods, check and time per TiB, from the
shared planner, under the cleaning policy pinned by name, generation and
digest. Admission refuses any other plan. A person, or the portal, cannot
write that plan by hand, and a second planner in the portal would drift from
the one admission compares against. The release controller already plans
release and recovery wipes with that planner. So staff name only the server
and why, and the release controller writes the plan.

| Piece | Decision |
| --- | --- |
| Request | `spec.creator`, which the creator webhook checks is the caller; `spec.deviceRef`; `spec.authority.serviceRequest.reason`; and `spec.expectedSystemUUID`, the Device's recorded system UUID. The `fleet.datumapis.com/device-uid` label pins the Device's incarnation. CEL requires the service request and refuses an `allocationRef`. The spec cannot change. No spec names an object UID. |
| Who | Only staff. A request whose creator is a configured Fleet identity is refused with `CreatorNotPermitted`. The **device wipe request operator** role creates requests and inherits the device operations viewer. |
| Which servers | A free server only: custody has no holder and runs no operation, the Device is `Active` and not being deleted, and exactly one capacity names it. Its site must report that it erases the drives the wipe would plan, or the request is refused with `NoReleaseWipe` or `DrivesNotErasable`, as a bind is; while the site cannot be read, or has not reported on the Device yet, the request waits. It need not read `WipeRequired`: staff may wipe any free server, such as one they installed and never held for a customer. A server whose current result already proves it clean is refused with `AlreadyWiped`, so a request never replaces a good proof with an uncertain run. A running BMC reset hides that result, so a request accepted during one looks again before its first wipe, once no reset runs, and then ends the same way. The result counts as proof only if nothing may have used the server since that Fleet recorded elsewhere: an allocation-only allocation, which no wipe follows, or an operation under another record of the server. Staff cannot ask for a wipe regardless of a proof. A second request for a server whose first has not ended is refused with `WipeRequestInProgress`. A request for an earlier incarnation of the Device does not count. |
| Never | A server a customer holds, one a release or a recovery holds, one held for a staff operation, one whose capacity adopts a server that may run a workload, and one bound allocation-only. Custody with no holder does not rule out a customer, so the request is also refused while any record shows one: an allocation that has not ended and names the Device, in this or an earlier incarnation, or pins one of its drive serials, or another Device's custody that holds or runs an operation on a server with the same identity. Each is refused with a reason, and nothing is sent. |
| Plan | The release controller accepts the request from live reads and records, before any effect, what it accepted: the input digest, custody's fence, and the pin: the cleaning policy the server's capacity names, the manifest of the drives discovery reports now under that policy, and the boot interface the allocator would pin. Each wipe is planned from that pin and the drives discovery reports when it is made. Before each wipe the release controller reads the capacity again. If its policy, boot interface or drives no longer match the pin, the request ends `Failed` with `ServerChanged`, so the wipe always proves what the allocator will compare against. |
| Wipe | `<request>-wipe-<step>`, so a request whose name leaves no room for that is refused with `NameTooLong`. Created by the release controller, with `authority.serviceRequest` (the request's reason), `spec.wipeRequest` naming the request, and a label with the request's UID, so a wipe left by an earlier request of the same name is never taken as this one's. The request records each wipe, with custody's fence, before it creates it. A wipe of that name that is not the request's own ends the request with `NameTaken`. |
| Steps | Step 1 first, up to step 3. A wipe that was admitted and failed, or that succeeded and does not prove the server clean, gets the next step. A wipe the coordinator refused before admission sent nothing: one refused for its plan, which discovery can change between the request and the coordinator, gets the next step, and any other ends the request with the wipe's reason. Before the next step the release controller checks that nothing but the request's own wipe ran since: custody runs no operation, and its last result is that wipe, at a higher fence than it was made at. Every later rise of the fence is the admission of a BMC reset, which touches no drive, or custody's own end of that wipe or reset at its deadline or for evidence it could not accept. A rise that no BMC reset on record accounts for is another operation's. Otherwise the request ends with `ServerChanged`, except that it waits while custody still names its own last wipe. The coordinator checks the same again at admission. |
| Waiting for the BMC | A wipe needs a BMC that answers, so the request makes none while it knows that the BMC does not. Before each step it waits while a BMC reset is pending or runs, while discovery reports that it cannot read the BMC, and, after one of its wipes ran, until discovery has read the server since that wipe and since any later reset. It skips that read only for a wipe whose outcome names `EraseFailed` or `EraseNotProven`, which do not concern the BMC, and never after a reset. It stays `Wiping` with `WaitingForBMC`, the message says what it waits for and until when, and the wait uses no step. It lasts at most four hours from the acceptance, the end of the request's last wipe or the time an earlier record's operation stopped holding the server, whichever is latest. That last time comes from the operation's own record, when it ended or its deadline and the clock skew if that is sooner, so a manager restart keeps it. Then the request ends with `BMCNotReady`. That is enough for both automatic resets, the hour between them and discovery's hourly read, but not always: Fleet holds an automatic reset back while an earlier wipe may still be working on the server, for as long as the policy allows its slowest drive, which can exceed four hours. The message then names that wipe and the time, and says not to reset the BMC before then. What discovery reports can also be a rejected credential or a wrong endpoint, which no reset corrects, so the last message says to correct what discovery reports. An allocation that takes the server meanwhile ends the request with `NotFree`. A request made while a reset runs is accepted and waits the same way. |
| Waiting for an earlier record | Custody admits nothing while an operation admitted for an earlier record of the server [may still run](#recorded-again), and a request's wipe never queues, so it would be refused at once. The request makes none in that time. It stays `Wiping` with `WaitingForEarlierRun`, and the message names the operation and the time custody holds the server for it: that operation's own deadline and the clock skew. That is the only limit, so the request goes on then, or as soon as the operation's record ends. The wait uses no step. An allocation that takes the server meanwhile ends the request with `NotFree`. |
| Admission | A row for the release controller with a service request, from holder `None` only. The wipe is admitted only while its request is accepted, unchanged and `Wiping`, lists the wipe by name and step, carries the request's UID, is for the same Device incarnation, the Device is still `Active` and not being deleted, and custody's fence is still the fence the request recorded for the wipe. Its plan and boot interface must be exactly those the request's pin and current discovery give. It is refused while any record above shows a customer, and the [adoption fence](#adopted-capacity) refuses it as it refuses a staff operation. A wipe not admitted within the staff expiry is cancelled with `Expired`, as a staff operation is. Custody moves to holder `Service` for the run and back to `None` at its end, as for a staff operation, so no allocation can claim the server while it is wiped. |
| Proof | The wipe is a `DeviceWipe` with the same evidence, the same strict decoding, and the same drive-serial proof. Its success is custody's last result, so the capacity's `wiped` check and the allocator's clean handoff accept it as they accept a release's: the allocator compares the wipe's plan with the plan its own pinned policy and manifest give, and a wipe made from the capacity's current policy and drives matches it. A later wipe's success replaces an ended proof, as a release's does, so it also clears `WipeProofEnded`. |
| Result | The request ends `Succeeded` with `Wiped` only when custody shows its wipe as the current proof: the wipe is custody's current result, it succeeded with drive-serial evidence, and no proof ended since. Where the manager serves physical customers, the evidence must also prove each planned drive, and the wipe must prove the handoff the allocator checks against the capacity as it reads then. A wipe that succeeded and proves nothing for a reason another wipe would share, such as evidence without serials or a capacity that changed, ends the request at once with `WipeUnproven`. A record that cannot be read decides nothing: the request reads it again, and ends with `WipeUnproven` if it still cannot at the first try after the staff expiry, counted from the wipe's end. Custody keeps the proof all the same. Otherwise it ends `Failed` with `WipeFailed` or `WipeUnproven` after its last step, or with the reason that refused it, and `Cancelled` with `Expired` when it is not accepted within the coordinator's staff expiry. A failed request leaves the server as it was: out of use if it was. |
| Site | The release wipe worker takes a wipe with a service request and a `wipeRequest` as it takes a release's. A site from before this refuses it with `TargetUnsupported`, or with `UnsupportedKind` if it runs no wipe worker, before it sends anything. The request ends with that reason instead of trying again. Roll out the sites before staff use it. |
| Server status | The next step for `WipeRequired` and `WipeProofEnded` is **Wipe the server**. While its wipe runs the server reads as busy with that `DeviceWipe`, as for any operation. |
| Portal | The staff portal lists requests and their wipes with the other operations, in the server's history, and on the server page. The server page offers **Wipe** to a person whose role may create a request, as it offers power and qualification, and shows why when custody makes it unavailable. It asks for a reason and a confirmation that names the server. The controller makes the other checks, and the page shows its refusal reason. |
| Boot addresses | Not supported where the manager gives out boot addresses from claims. Such a claim is made for an allocation, so a free server has none to name. The request is refused with `BootAddressClaims`. Hardware sites boot the installer by HTTPS and make no such claim. |
| Controller | The release controller runs it under the manager's leader lease, on the same cache as recoveries. A request is woken by its own changes, by changes of its wipes, and by custody and allocation changes of its Device and the Device's own changes. A decision that waits on a read sets its own requeue, and a request that waits for the BMC looks again each minute; there is no periodic resync. |

**Races.** The request decides nothing that a later read could make unsafe:

- An allocation that claims the server after the request made its wipe wins.
  The wipe is then refused with `HolderMismatch`, nothing is sent, and the
  request fails with that reason. The coordinator's admission and the
  allocator's claim both write custody conditionally, so exactly one of them
  takes a free server.
- An operation admitted after the acceptance, or between two steps, moves the
  fence. Unless it was a BMC reset, the next wipe is not made, or is refused
  at admission, and the request ends without sending anything.
- A BMC reset admitted after the request made a wipe and before that wipe is
  admitted moves the fence too. The wipe is refused and the request ends.
- A drive that is added, removed or changed after the acceptance changes the
  plan. The wipe is refused for its plan and the next step plans it again, or
  the request ends with `ServerChanged` when the capacity's pin no longer
  matches.
- A wipe whose admission landed and whose result is uncertain is not taken as
  clean. A wipe that a site process took over after a restart follows the
  release wipe worker's [restart rules](#the-release-wipe-worker): the outcome
  of a wipe whose window is gone is unknown, the wipe fails, and the request
  makes its next step.
- A manager that stops between recording a wipe and creating it creates the
  same wipe when it starts again, with the plan it was recorded with.
- A Device deleted, or deleted and recorded again, before the request's wipe
  was admitted ends the request `Failed` with `DeviceIdentityMismatch`. A wipe
  that already exists is ended first, with the same reason, and a wipe ended
  this way never runs, for this Device or a later one. An admission records
  itself in the wipe's status before custody names the wipe. If the wipe ends
  before that record, the admission is refused. If it ends after the record,
  custody may still name the ended wipe, but the courier delivers only an
  operation whose status says it is admitted at custody's fence, and the server
  stays in use until the wipe's deadline. A wipe that custody names and
  that has not ended keeps the request `Wiping` until its result or its deadline.
  If custody is lost while the wipe runs and the Device is then deleted, neither
  comes. The wipe ends `Failed` with the same reason, keeps what its admission
  recorded and says that nothing shows whether the disks were erased. The
  request then ends `Failed`. The site may still be working on the server until
  the wipe's deadline. The wipe's outcome and the request's message say to wait
  until then, and give the time. The wipe also keeps a `CustodyLost` condition,
  which only the coordinator sets. Its reason or outcome alone does not show that
  custody was lost, because a site's own failure can read the same.
- While a step fails and the next is made, the server is free. A server an
  allocation held before is not offered meanwhile, because its last result is
  a failed wipe. A server nobody held may be claimed, and the next wipe is then
  refused. A failed wipe's run may still be ending at the site: the worker
  closes the server's boot window and forces it off when the wipe fails, and
  the installer gives up before the wipe's deadline. This is the same risk a
  release's failed step carries, and it is accepted for the same reasons.

**What it does not do.** It does not wipe a server a customer holds; a
customer's server is wiped by its release. It does not wipe a server whose
release stopped; a [recovery](#staff-recovery-of-a-stranded-server) does that.
It does not clear signatures for an install target; `DeviceDiskWipe` does that,
and proves nothing.

### The disk wipe worker

A hardware site registers `HTTPSWipe` under the HTTPS install's boot
settings. It boots the installer once in a wipe window, with the steps the
burn-in borrows from the install worker under `diskwipe-` names: record,
window, enroll and power off when needed, arm, power on, the installer's
written status with the server off, restore, final power off, an identity
check, `diskwipe-remove-earlier-roots` when the site names earlier roots
and the list holds one, and close. Any failure undoes as the burn-in does:
it clears its own boot override, closes the window and forces the server
off, and leaves the boot root.

The wipe unblocks the install that runs after it, so it never removes the
current boot root: on a BMC that applies a DELETE at the next boot, that
would drop the root at the install's own boot. It removes the site's roots
of earlier builds, with the server shown off, and never records a removal
as waiting for a boot, since one DELETE drops only identical copies. The
removal never fails the wipe. The evidence records what the list shows
after it as `bootRoot`, `Removed`, `Absent` or `Kept`, and `bootRootReason`
when it is `Kept`: `left for the install that follows` for the current
root, and the reason when an earlier root may stay, a member cannot be
identified, or the list cannot be read. Those other reasons are also in the
`Succeeded` message. The site sends `bootRoot` and `bootRootReason` only
when the admitted snapshot sets `wipeEvidenceBootRoot` to `accepted`, which
this build's coordinator always does, because an earlier coordinator refuses
evidence with fields it does not know. Custody takes evidence without
`bootRoot`, a reason only with `Kept` and at most 512 bytes of it.

The installer, on the wipe config:

- checks the boot root and the system UUID, and requires the install target
  on the server;
- picks each disk by NVMe serial only, so boot media that is not NVMe is
  never chosen, takes any logical block size, and refuses a read-only
  disk (`wipe-disk-read-only`), removable media, the install target under any
  serial, a disk mounted or used as swap, a disk with a stacked device or a
  holder, one open in any process, and one the kernel will not open
  exclusively;
- reads the UEFI boot order and, when the first active disk entry whose
  partition some disk carries starts from a disk being wiped, records that
  entry's number as the disk's `bootEntry`. This is information only: an
  unreadable boot order records nothing and refuses nothing;
- reads every disk's signatures, then reads each disk's serial, size and
  device number again just before its wipe and refuses one that changed;
- addresses each disk and its partitions by device number: it finds the
  partitions under `/sys/dev/block/<major>:<minor>` and wipes through
  `/dev/block/<major>:<minor>`, which it creates because the installer runs
  no udev, so a kernel name that moves to another disk after the re-check
  cannot redirect the wipe;
- runs `wipefs --all` on each partition and then the disk, re-reads the
  partition table, reads the disk's serial, size and device number again,
  failing `wipe-failed` when they changed, and reads the disk back with
  `wipefs` and `blkid -p`, failing `wipe-signatures-remain` when any
  signature is left;
- keeps at most `min(32, 128 / (2 × disks))` signature kinds in each disk's
  `found` and `removed` lists, so its largest status fits the 8 KiB limit and
  a wipe that succeeded on disk can always be reported. `foundDropped` and
  `removedDropped` count the kinds each list leaves out, and 0 means the list
  is full. A record without a count does not say whether its list was trimmed.

A refusal before any wipe posts `failed` with a `wipe-` code and changes no
disk. Once a disk is wiped, a later refusal posts `wipe-refused-after-wipe`
instead. That code, `wipe-failed` and `wipe-signatures-remain` may leave
disks wiped or one partly wiped, and the `Failed` message says so. Their
`failed` status lists the disks wiped so far, and the site records them in
the `Failed` operation's evidence, which custody checks as it checks a
success's. The site framework stores evidence with a `Failed` result when a
worker returns `site.FailedWith`.

### Rolling out the boot entry and the dropped counts

Every reader of a wipe's result decodes it strictly, so a component from
before `bootEntry`, or before `foundDropped` and `removedDropped`, refuses a
status or evidence that carries them: the site's window status decoder,
custody's evidence check and the endpoint's status check.

The site sends `bootEntry` only when the admitted snapshot sets
`wipeEvidenceBootEntry` to `accepted`, and the two counts only when it sets
`wipeEvidenceDropped` to `accepted`. It sends a failed wipe's boot window only
when the snapshot sets `wipeEvidenceWindow` to `accepted`. So a coordinator
never gets evidence it refuses, whichever rolls first. Evidence under a
snapshot without the key does not say whether there was a boot entry, or
whether a list was trimmed.

The CRDs can also roll after the manager. An API server whose
`DeviceDiskWipe` schema does not declare the window drops it from the
operation's `status.evidence`. The outcome still says that the disks are
unchanged and why: the coordinator decides it from the site's result, and
custody's `lastResult` keeps any evidence.

The snapshot does not cover the status the installer posts to the endpoint.
An endpoint replica from before a field refuses it, and a refused written
status leaves disks wiped with no record of them. An API server with the old
`BootWindow` or `DeviceDiskWipe` CRD drops the field instead. Roll out in
this order, and run no wipe until the last step is done:

1. the CRDs, `DeviceDiskWipe` and `BootWindow`;
2. the coordinator;
3. the sites;
4. the boot endpoint, with the installer it serves.

This change moves the installer, and the endpoint refuses a window from a
site that expects another installer than it serves. Between steps 3 and 4,
wipes and installs therefore fail when the window opens, before anything
reaches a server.

## BMC resets

Some BMCs stop answering for the System while their manager still answers. A
restart of the manager recovers them and leaves the server running.
`DeviceBMCReset` orders that restart as an operation, so it never overlaps an
install, a wipe or a session, and each one stays on record with who ordered it
and what the site saw.

| Piece | Decision |
| --- | --- |
| Inputs | `expectedSystemUUID`, the recorded system UUID, and optionally `onlyIfHung` and `method`, which is `Redfish` or `IPMI`. Without `method` the site resets over Redfish, and over IPMI if it allows IPMI and Redfish cannot send a reset. A BMC that answers nothing over Redfish gets an IPMI reset only when staff ask for `IPMI`. CEL requires `serviceRequest`. |
| Rows | Staff and the release controller, with `serviceRequest`, under a generated name, from any holder but `Retired`. The release controller's row queues, for at most 15 minutes. A staff reset still expires after the 5 minutes every staff operation has. The server keeps running, so a customer's server is admitted too, and the holder does not change. |
| Admission checks | `SystemUUIDNotRecorded` and `SystemUUIDMismatch` as power uses them. `DiscoveryNotCurrent` when discovery never read the recorded System at the current BMC endpoint. The age of that read is not checked: a hung BMC is the reason for the reset, and it stops discovery. The identity, the endpoint and the BMC's TLS key discovery recorded must still hold. An adopted server is admitted, since nothing on it changes. The release controller may reset only a failed BMC: `CreatorNotPermitted` without `onlyIfHung`, and `BMCNotHung` unless discovery reports, for the Device as it stands, `BMCSystemUnanswered`, or `BMCRedfishStuck` with `method: IPMI`, and `BMCBusy`, for any method but `Redfish`, while the BMC [may still run an erase that Fleet started](#resets-and-bmc-erases). |
| Site checks | A hardware site refuses a BMC address outside its [management networks](../operations/site-execution.md#bmc-management-networks) with `NotEnrolled`, before it reads the credential or sends anything over Redfish or IPMI. The site connects only to the approved TLS key. If the System answers, it must be the recorded one. If it answers HTTP 5xx, the manager must serve the enrolled System alone. `BMCManagerUnproven`, `BMCBusy` and `ResetTypeNotOffered` refuse with nothing sent: another server may share the manager, media, an update or a task is in use, or the BMC offers no restart. `BMCManagerUnproven` and `BMCBusy` refuse an IPMI reset too. The site looks for media, an update and a task before every reset, also when it cannot read the manager or the manager offers no restart. In those two cases it sends the IPMI reset if it cannot read them, and `BMCBusy` needs one that it saw in use. `IPMINotAllowed` refuses `IPMI` at a site that does not allow it. |
| Effect | One `Manager.Reset`, `GracefulRestart` if offered and `ForceRestart` otherwise, or one IPMI cold reset. If the BMC refuses the `Manager.Reset` and the site allows IPMI, the cold reset follows. A reset the BMC may have acted on is never sent twice: a resumed run watches for the result, and a site process that lost its journal reports the outcome as unknown. |
| Evidence | The method, whether the System answered before, the reset type, when it was sent, when the System answered again, and the proof. `ObservedOutage` means the site saw the BMC go away, for at least three reads in a row, and return. `SystemRecovered` means a System that did not answer before answers now. A success needs one of them. `SystemRecovered` does not show that the BMC restarted, since a hung BMC may also have recovered by itself. A failure after the reset was sent keeps the rest. |
| Failures | `BMCSystemUnanswered` when the System does not answer within 10 minutes, so the BMC needs a reset out of band. `BMCResetUnproven` when a BMC that answered before never went away. `IPMIResetNotSent` when the IPMI login failed or the BMC refused the cold reset. |
| Deadline | 15 minutes. |
| Roles | The **device BMC reset operator** creates `DeviceBMCReset` and inherits the viewer. |

**Custody.** A reset raises the fence as every operation does, but its result
goes to `lastBMCResult`, not `lastResult`. `lastResult` keeps the last
operation on the server itself, so a reset between a release's wipe and the
next allocation does not void the wipe's clean handoff, and a customer's power
state stays known. `lastResult` counts as current only while the fence is the
one a BMC reset left: its own, or one more when the coordinator failed it. Any
other raise of the fence makes `lastResult` stale.

**Automatic resets.** The physical manager orders a reset itself when
discovery reports `BMCSystemUnanswered` and its route names the server's model
and BMC firmware under `bmcRecovery`. It is off for every other server:

```yaml
bmcRecovery:
  - model: EXAMPLE-1U
    firmware: ["1.2.3"]
```

Name a model and firmware only after a reset has recovered it on real
hardware. The values are the ones discovery recorded for the System and its
one Manager. Fleet resets the BMC of any such server of this cell, a customer's
included, so check first that the host keeps its network through a reset. A BMC
that shares a port with the host can drop it.

Fleet matches both values exactly, so a BMC that words its model differently is
not covered. The list is not a security boundary. The BMC reports its own model and firmware,
so whoever controls a BMC can make it match an entry. The limit of two resets in
24 hours is what bounds the effect.

`ipmi: true` on an entry also allows [IPMI resets](../operations/site-execution.md#ipmi-resets)
for that model. Fleet then resets over IPMI after a Redfish reset that did not
bring the System back, and when the BMC refuses every Redfish request
(`BMCRedfishStuck`). Without it Fleet orders Redfish resets only. The server's
site must allow IPMI resets too. After an IPMI reset that did not help, or that
the site could not send, Fleet orders no more resets until discovery has read
the BMC again.

- It orders none while another operation runs, and discovery must have seen
  the hang after the last reset ended.
- With `ipmi: true`, it orders none while the BMC [may still run an erase that
  Fleet started](#resets-and-bmc-erases).
- It orders one at most an hour after the last, and two in 24 hours. It counts
  the reset records, staff resets included, so both limits hold across a
  restart. Deleting a Device's reset records clears its count.
- The reset sets `onlyIfHung`. If the BMC answers by the time the site runs it,
  the site sends nothing and the reset ends `Failed` with `BMCAnswered`. If
  discovery reads the BMC before custody admits the reset, it ends `Failed`
  with `BMCNotHung`.
- Both limits count only the reset records whose
  `fleet.datumapis.com/device-uid` label holds the Device's UID. Custody ends a
  reset without that UID `Failed` with `DeviceIdentityMismatch`, and neither
  limit counts it. A reset with the UID can end with the same reason, for
  example when the BMC reports another system. Both limits count such a reset.
- For the limit of one reset an hour, the hour starts when the last reset
  ends, whatever its outcome. For example, a reset that ends `BMCAnswered`, or
  one that expired before custody admitted it, starts the hour again.
- The limit of two resets in 24 hours does not count a cancelled reset, or one
  that ends `BMCAnswered`, `BMCNotHung` or `BMCBusy`. It counts each other reset
  that ended in the last 24 hours, also one that sent nothing to the BMC. An
  example is a staff reset that custody refused with `SystemUUIDMismatch`. So
  while a BMC stays in use, Fleet orders about one reset an hour, and each ends
  `BMCBusy` with nothing sent.
- Custody checks the hang itself, so the release controller's credential cannot
  reset a healthy BMC. It does not check the model: only the manager reads
  `bmcRecovery`.
- The release controller's identity creates it. Its row queues, and it runs
  ahead of an installation that waits for discovery, since that wait cannot
  end while the BMC hangs. While it waits, it holds back operations queued after
  it, for at most 15 minutes.
- No BMC is reset while the manager is down.

#### Resets and BMC erases

A wipe has the BMC erase each drive behind a RAID controller, and the BMC goes on
with an erase after its wipe failed. A reset can cut that erase off. A failed BMC
often cannot show its tasks, so Fleet decides from the wipe records whether to
order a reset that may go over IPMI. The manager checks before it orders one, and
custody checks again before it admits one. A reset with `method: Redfish` is never
held back for these records: the site sends it only once it read that no media,
update or task is in use, and sends no IPMI reset in its place.

| What the records show | Automatic resets that may use IPMI |
| --- | --- |
| No wipe of the server planned a BMC erase, or the wipe was refused before it began | Not held back. |
| The wipe's evidence shows each of its BMC erases `Completed` | Not held back, by this wipe or an earlier one: the site starts no erase while the BMC runs a task. |
| The wipe failed after it began, and a drive has no such evidence | Held back from the wipe's end for the drive's size times the policy's `timePerTiB`. The slowest such drive counts, since the BMC erases one at a time. With `1h` and 8 TiB, that is 8 hours. |
| Fleet lost its custody record of the wipe after it was admitted | Held back for the same time, counted from the wipe's own deadline, because its site may still send an erase until then. |
| Nothing ended the wipe, for example because its Device is gone | Held back until the same time after its deadline. |
| The wipe failed after it began, and its plan gives such a drive no time | Held back from the wipe's end for the longest time a wipe may allow its drives, just under 7 days. |
| The wipe's record was deleted | Held back for the same time, but only while the wipe is custody's `lastResult`. The next operation on the server that is not a BMC reset replaces it, and then nothing holds resets back. Do not delete the record of a failed wipe. |

A wipe that failed after it began does not say whether it had sent an erase, so
one that failed before its first erase holds resets back as well. Only a wipe that
the site fails from its own run reports the erases that ended. One that ended at
the coordinator's deadline, or whose site process lost its journal, holds resets
back even if they had. Staff can reset
the BMC in that time. Fleet never holds a staff reset back for these records: a
`DeviceBMCReset` with `method: IPMI` is still sent to a BMC that answers nothing.
Check first how long the erase can take.

These times are not how long a wipe waits. A site gives all BMC erases of a wipe
[25 minutes together](../operations/https-install.md#drives-behind-a-raid-controller),
and then fails the wipe. The BMC may go on with the erase that still ran, for as
long as the policy allows the drive, so resets are held back for that long.

A site with `FLEET_BMC_CONTROLLER_RESET` enabled still resets a hung BMC before
an operation starts. Those resets have their own limit and are not counted
here.

**What to watch.** `fleet_device_bmcs` counts Devices by observed model and BMC
state: `Healthy`, `Hung`, `RedfishStuck` or `Unread`.
`fleet_device_bmc_resets_ordered_total` counts automatic resets by model.
Alert on `fleet_device_bmcs_recovery_exhausted` above zero: that many hung BMCs
used up the limit and need a person. `fleet_device_bmcs_reset_held` counts failed
BMCs whose automatic reset waits because the BMC may be in use. Either a wipe may
have left an erase running, and the manager logs that wipe's name once when the
wait starts, or the last reset ended `BMCBusy`. The first ends by itself. A BMC
counted for longer than an erase can take needs a person. A Device's reset records and its
`Discovered` condition show which one, and since when.

**Limits.** Nothing limits how often staff order a reset, so a script that orders
them must set its own limit. Fleet orders no automatic reset for a BMC that does
not answer at all, because it cannot tell one from a broken network. Staff can
order an IPMI reset for it. After a reset, discovery reads the BMC again on its
own schedule, so an operation that waits for it starts up to one discovery
interval later.

**Rollout.** Apply the CRDs first, because custody needs `lastBMCResult`. Then
roll the coordinator, then the sites. A site that does not know the kind
refuses it with `UnsupportedKind` and sends nothing. Name a model under
`bmcRecovery` only once every site runs a version that knows `onlyIfHung` and
`method`. An older site ignores both, so it resets a BMC that answers again and
tries Redfish where IPMI was asked for.

[Resets do not cut off a BMC erase](#resets-and-bmc-erases) only once the manager
and every site run a version with that check. An older manager orders resets
whatever the wipe records show. An older site sends an IPMI reset without a look
at the tasks when it cannot read the manager or the manager offers no restart, and
does not report the erases that ended when a wipe fails later. Leave `ipmi: true`
out until then.

**Rollback.** End every `DeviceBMCReset` before rolling the coordinator back,
because an older one does not know the kind. An older coordinator also ignores
`lastBMCResult`, so a server that was reset after its wipe needs a new wipe
before its next allocation, and a customer's power state is unknown until the
next power operation.

## Tests

Run `task test:envtest`. It runs these tests with the race detector against
a real API server:

| Area | Tests |
| --- | --- |
| Every admission precondition, names, kind checks, the sealed bootstrap payload check, staff expiry | `TestAdmissionPreconditions` |
| A waiting operation shows why and since when, also behind an older one, its message follows the latest check, and a definition without the condition causes no extra reconcile | `TestAWaitingOperationSaysWhyAndSinceWhen` |
| An operation whose custody was lost after it was admitted holds its server until its own deadline and ends with its outcome unknown. The release then goes on. One whose status never said it was admitted is still sent | `TestAnOperationIsHeldToItsDeadlineAfterCustodyIsLost`, `TestAReleaseWipeIsHeldToItsDeadlineAfterCustodyIsLost`, `TestAnInstallationIsHeldToItsDeadlineAfterCustodyIsLost`, `TestASessionWhoseCustodyWasLostHoldsItsServer`, `TestTheCourierDeliversOnlyForTheAdmittedDevice`, `TestAnOperationThatNeverReadAdmittedIsStillSent` |
| Every holder transition, pending order, supersede, cancellation on holder change, stale fences, results, deadlines | `TestLifecycle`, `TestANewDeviceGetsFreeCustody` |
| Two allocators, allocator against staff, two coordinators, admission against a holder change, two Devices, a lost claim response | `TestConcurrency` |
| Replacement only after the permission checks, staff never replacing, naming per row, a kind's reason before the shared identity check, evidence checked against its operation and required | `TestRowsAndReplacement` |
| A verified wipe stays valid after an operation that custody never admitted, and after no other way an operation ends | `TestAVerifiedWipeOutlivesOnlyAnOperationCustodyNeverAdmitted`, `TestOnlyABMCResetKeepsAnEarlierResultCurrent` |
| The extension points: the Device the checks see, scoped replacement, snapshot fields, declared reasons, a worker refusal returning a staff holder to `None` | `TestExtensionSeams`, `TestRegistryValidatesDeclaredReasons` |
| A crash between each pair of custody and status writes, with dropped and lost responses | `TestWriteOrderCrashRecovery` |
| CEL rules | `TestCRDRules` |
| Seams, rows, principals, ordering, evidence bounds, capacity for every input | `TestRegistryRejectsIncompleteKindsAndRows`, `TestAddingRowsLeavesExistingRowsAlone`, `TestPrincipals`, `TestCandidatesOrderOldestFirstWithADeterministicTieBreak`, `TestEvidenceIsTypedAndBounded`, `TestCapacityProjection` |
| Creator recording and caller preservation, including callers whose credential carries no UID | `TestHandler`, `TestCreatorAgainstAPIServer`, `TestStandaloneCreatorPolicyAgainstAPIServer`, `TestCreatorIdentifiesTheCallerByUsername` |
| CRD contract and roles | `TestCRDContract`, `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets` |
| Power: each refusal with custody unchanged, both rows and every other pair, staff racing an allocation, replacement only by the provider row, expiry, required evidence, a provider request waiting for discovery (its bound, its replacement, and two coordinators admitting it once), and proof of a success | `TestPowerOperations` |
| A check refusal that waits only on a queue row, within its bound from when the Device was last free, and only with a declared reason; proof of success needs required evidence | `TestExtensionSeams`, `TestRegistryRequiresEvidenceForProofOfSuccess` |
| Power: CEL inputs and evidence pruning, checks, input digest, evidence bounds, registration | `TestPowerCRDRules`, `TestPowerChecks`, `TestPowerInputDigestIsStable`, `TestPowerEvidenceIsTypedAndBounded`, `TestPowerRegistration` |
| Customer power: an unset `powerState` leaving power unmanaged after an install until the Machine asks for `Off`, power under an allocation, waiting behind an installation, a newer request replacing a pending one, a request waiting through a discovery lapse | `TestCustomerPower` |
| Power worker: one reset per action and its proof, sending nothing when already in the requested state, each refusal with nothing sent, a lost response, a request never applied, an unprovable restart, a swap after the command, a resumed worker, two workers for one assignment | `go test ./internal/site/powerwork` |
| The BMC's reset time and the lab's power faults | `TestObserveReadsTheLastResetTime`; the lab adapter self-test |
| Sessions: admission with the `ttl` as the deadline and the stop request outside the inputs, the wait for the discovered system and its ID in the snapshot, naming, waiting behind power, a pending session stopped or expired, a running session stopped on request and on release, a result at the old fence refused, the release's wipe waiting behind a stopping session, a silent site ending `Failed` at the deadline plus the skew margin, a deleted session stopped, evidence per profile, and the CEL rules | `TestManagementSessions`, `TestSessionInputs` |
| Only the creator may stop a session, matched by username | `TestOnlyTheCreatorStopsASession`, `TestStandaloneCreatorPolicyAgainstAPIServer` |
| A stop's assignment and inputs, and the relay endpoint from the serving site only | `go test ./internal/delivery` |

Increment A has no site, so "nothing was sent" means custody admitted nothing
and the fence did not rise. Increment D's phases prove it end to end, with the
site journal and, in the Redfish run, the lab BMC audit.

Both local end-to-end runs include the `custody-crd-rules` phase. It proves
that a Milo project API refuses every write the CRD rules forbid, which
envtest alone cannot show, because Milo ignores admission policies stored in a
project.

Increment B's site tests run with `go test -race ./internal/site/...`:

| Area | Tests |
| --- | --- |
| Stale fences and steps refused; a new store remembers nothing; replay observed | `TestStoreRefusesOlderFences`, `TestANewStoreRemembersNothing`, `TestStoreReplaysAJournaledStepAsAnObservation` |
| Two workers on one Device, two Devices in parallel | `TestTwoWorkersOnOneDevice`, `TestTwoDevicesInParallel`, `TestANewerFenceStopsTheOlderWorker` |
| A TLS pin mismatch and an identity mismatch send nothing, against TLS servers | `TestPinMismatchSendsNothing`, `TestIdentityMismatchSendsNothing` |
| Every pre-effect refusal, stale assignments, deadlines, result deletion, payload validation | `TestPreEffectRefusalsSendNothing`, `TestAStaleAssignmentIsRefusedAndStoresNothing`, `TestAWorkerStopsAtItsDeadline`, `TestResultsAreDeletedOnceTheCoordinatorAnswers`, `TestAssignmentValidation` |
| One worker per assignment, final results, shutdown at each stage, an older worker that does not stop, a fence raised between journal and send | `TestARedeliveryWhileTheSameOperationRunsStoresNothing`, `TestACopyWaitingForTheLockReturnsTheStoredResult`, `TestAStoredResultSurvivesARedelivery`, `TestAWorkerStoppedFromOutsideStoresNoResult`, `TestAShutdownWhileWaitingForTheRunLockStoresNothing`, `TestAShutdownDuringTheChecksStoresNothing`, `TestANewerAssignmentThatCannotStopTheOlderWorkerSendsNothing`, `TestAFenceRaisedBetweenJournalAndSendStopsTheStep` |
| Per-Device credentials, the fence report | `TestSecretCredentialsGetOnlyTheDevicesOwnSecret`, `TestReportGivesTheCoordinatorTheFenceSeen` |
| Step payloads, identity separate from capabilities, a resumed worker that cannot reach the BMC | `TestAStepPayloadIsJournaledAndReadBack`, `TestIdentityIsSeparateFromInstallCapabilities`, `TestAResumedWorkerThatCannotReachTheBMCFails` |
| The begun record: confirmed before the first effect and nothing sent without it; no record runs however old and ends `Stale` past the deadline; a record with no journal is recovered and never `Stale`; a stopped run resumes; a kind that may run twice runs again | `TestTheBegunRecordIsConfirmedBeforeTheFirstEffect`, `TestANeverBegunAssignmentRunsHoweverOld`, `TestABegunAssignmentWithNoJournalIsRecoveredNotRun`, `TestAStoppedRunResumesWhateverTheRecordSays`, `TestABegunKindThatMayRunTwiceRunsAgain` |
| Stops: the run stopped and its journal settled, an unproven step, a run no process began, a run an earlier process began, a lost run of a stoppable kind never run again, a kind that cannot stop, a worker serving until its deadline, stop validation | `go test ./internal/site -run 'Stop|Serving|Lost'` |
| Stops over each transport, a drain that still starts a stop, and the relay endpoint on the site API and the report handoff | `go test ./internal/site/siteapi`, `go test ./internal/coordination -run 'Stop|Drain|Relay'` |
| The record on the handoff: written before the kind runs and kept by later writes; an unconfirmed write or a lost answer; another fence, operation, digest or cell ignored; a stopping or draining site; an operation created during a drain run by the next site; a begun one recovered by the next site; a site that lost its Lease | `go test ./internal/coordination -run 'Begun|Record|Drain|Lease|EarlierSite'` |
| Install and wipe against a simulated BMC, one power-on per phase after an interruption in either phase, the power-off bound, fenced boot admission, bootstrap data the installer verifies on disk, bootstrap refused without a payload | `TestAWorkerInterruptedInTheDiskPhaseResumes`, `TestAServerThatNeverPowersOffEndsTheStep`, `TestInstallationRunsBothPhasesWithOneOnEach`, `TestWipeChecksTheEnrolledDisk`, `TestAnInterruptedWorkerResumesWithoutASecondOn`, `TestOnlyTheCurrentFenceHasAnOpenBootAdmission`, `TestTheInstallerVerifiesBootstrapDataOverRedfish`, `TestBootstrapWithoutAPayloadSendsNothing` |

Increment C's tests run with `task test:envtest`, and the smoke runs with
`task standalone:test`:

| Area | Tests |
| --- | --- |
| Allocation, a losing contender, a retried allocation, installation, reinstallation, release with a wipe, and reuse under a higher fence, against a real API server and a simulator site | `TestAllocateInstallReleaseReuse` |
| Six allocators race for one Device; one allocation remains and custody names it | `TestConcurrentAllocatorsOneWinner` |
| An allocation that never held its Device is deleted and the allocator selects again | `TestAnAllocationThatLostItsDeviceIsReplaced` |
| A claim and a release of one allocation by two managers, in each order: the Device ends free once the allocation is over, stays held while it is live or once an operation ran, and no wipe is skipped | `TestAClaimForAReleasedAllocationFreesTheServer` |
| The quota claim is named from the Machine and granted once; release is observed, not assumed | `TestTheQuotaClaimIsNamedFromTheMachineAndGrantedOnce`, `TestReleaseIsObservedNotAssumed` |
| A reserved server goes only to its project, before and after a release; a reservation made after selection withdraws the allocation; an allocation-only server is bound only through its reservation and refuses installation; deleting its Machine returns the server and the quota with no wipe and no admission; the release is refused once an operation was admitted | `TestReservedCapacityGoesOnlyToItsProject`, `TestAReservationMadeAfterSelectionWithdrawsTheAllocation`, `TestAnAllocationOnlyServerIsBoundOnlyThroughItsReservation`, `TestReleasingAnAllocationOnlyMachineReturnsTheServerAndQuota`, `TestAnAllocationOnlyReleaseIsRefusedOnceAnOperationWasAdmitted`, `TestAReservedServerIsBoundAndGivenBackWithoutHardwareWork`, `TestAMachineWhoseServerRanAnOperationKeepsItAndSaysWhy` |
| Removing or moving a reservation: kept by default; reclaimed under `Reclaim` when cleared, with the policy set in the same update, or moved, after which the new project binds the server; an ordinary-offering allocation untouched; a reservation put back before the release starts keeps the server; a started release finishes after a restart; an allocation-only reclaim wipes nothing; a refused reclaim says why; the reclaimed Machine reports `ReclaimedByProvider` and never binds again | `TestKeepRunningIsTheDefaultWhenAReservationIsRemoved`, `TestReclaimingInTheUpdateThatClearsTheReservationReleasesTheServer`, `TestReclaimingOnAMoveGivesTheServerToTheNewProject`, `TestAnAllocationNotMadeThroughAReservedOnlyOfferingIsNotReclaimed`, `TestAReservationPutBackBeforeTheReleaseStartsKeepsTheServer`, `TestAReclaimThatStartedFinishesAfterTheReservationIsPutBack`, `TestReclaimingAnAllocationOnlyServerWipesNothing`, `TestARefusedReclaimLeavesTheServerHeldAndSaysWhy`, `TestARemovedReservationUnderReclaimTakesTheServerFromTheMachine`, `TestARemovedReservationUnderRetainKeepsTheMachineBound` |
| Federation: an assignment's round trip, only this cell's observation accepted, a cell runs only its own assignments | `TestAssignmentRoundTrip`, `TestReflectionIsRejectedUnlessItIsThisCellsObservation`, `TestTheCellRunsOnlyItsOwnAssignments` |
| The local VM site: install then wipe, a wipe that powers off a running guest first and is not proven while the guest keeps running, a resumed boot observed and not repeated, the boot server serving only an open admission at the stored fence | `TestInstallThenWipe`, `TestAWipePowersOffARunningDomain`, `TestAWipeWithADomainThatKeepsRunningIsNotProven`, `TestAResumedBootIsObservedNotRepeated`, `TestTheBootServerServesOnlyAnOpenAdmissionAtTheStoredFence` |
| The simulator site's token, enrollment and server bounds | `TestReadToken`, `TestReadEnrollmentRequiresCompleteTargets`, `TestNewServerHasFiniteResourceBounds` |
| The manager's synthetic flags, and the creator webhook's trusted caller | `TestSyntheticFlagsRequireAndScopeStaging`, `TestRemovedSingleProjectFlagsAreRejected`, `TestWebhookRequiresTrustedAPIServerClient` |
| Where the component ships | `TestComponentRoots` |
| The standalone smoke: contention, install, a simulator restart, reinstall, release with a wipe, reuse, and the role checks that keep one writer per kind | `task standalone:test` |

Increment D's site tests run with `go test -race ./internal/site/...`:

| Area | Tests |
| --- | --- |
| A worker stopped at its deadline closes its boot admission, in both workers | `TestAWorkerStoppedAtItsDeadlineClosesItsAdmission` |
| A local VM wipe powers off a running guest, and is not proven while it keeps running | `TestAWipePowersOffARunningDomain`, `TestAWipeWithADomainThatKeepsRunningIsNotProven` |
