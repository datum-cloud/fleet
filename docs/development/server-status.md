# Server status summary

`ServerStatus` (`fleet.datumapis.com/v1alpha1`) is a read-only summary of one
physical server. It answers "what stage is this server in, is it OK, what do I
do next, and who holds it?" from one record, for the staff portal, the CLI and
agents. It implements decision D4 of the asset-clarity proposal ("its own
read-only, projector-written kind") and slice 11 of its build list.

Status: **implemented and verified against envtest.** It is not yet verified
in a live Milo environment. The staff UI's Servers list, Device page and
Machines views read this summary (slice 12); the browser no longer computes a
verdict. Staff need `fleet.datumapis.com-server-status-viewer` to see it:
without it every server reads Unknown and Reserve is unavailable.

## Reading it

```sh
kubectl get serverstatuses -n default
kubectl get serverstatuses -n default -o wide              # adds Reserved For and Facility
kubectl get serverstatuses -n default --field-selector status.stage=Offered
kubectl get serverstatuses -n default --field-selector status.displayName=node7-rack9-ex1
datumctl get serverstatuses --project <provider-project> -n default
```

The printer columns are Display Name, Stage, Health, Reason, Next, Held By and
Computed. `status.displayName`, `status.stage` and `status.health` are
selectable fields.

Reading a summary needs `fleet.datumapis.com-server-status-viewer`. That role is
separate from `fleet.datumapis.com-device-operations-viewer` because a summary
names the customer project that holds the server, which the operations viewer
deliberately does not show.

## Who writes it

The server status projector (`internal/serverstatus`) is the only writer. It
runs in the custody loop (`internal/delivery.Loop`) right after the capacity
projector, so each pass reads the `Prepared`, `Healthy` and `Available`
conditions that pass just wrote. It uses the capacity projector's identity, so
an environment binds nothing new: the `fleet.datumapis.com-capacity-projector`
role now also reads DeviceTypes (for `IsServer`), lists and watches
DeviceReleaseRecoveries, and writes ServerStatus (it already reads
MachineAllocations). No other role
holds a write verb (pinned by
`TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`).

The manager wires it in the Milo modes that run the custody loop (synthetic
staging and the physical site). The standalone smoke and the multi-plane
acceptance runs do not run it.

Each pass:

1. Lists Devices, DeviceTypes, MachineCapacities, DeviceCustodies,
   MachineAllocations and DeviceReleaseRecoveries once. A cluster that does not
   serve recoveries yet has none. A list that fails fails the pass: a summary is never derived from a
   partial read.
2. Builds the set of servers: every Device for which `inventory.IsServer`
   holds (its own `spec.function`, else its DeviceType's class, which the pass
   reads with the Devices), every Device a MachineCapacity names, and the
   Device name of a MachineCapacity whose Device does not exist. This is the
   test the Servers list and the registration picker use, so a server counts
   before its BMC is recorded, and a switch or PDU gets no summary even with a
   BMC endpoint. Planned capacity, which names no Device, is skipped.
3. Derives each summary with `serverstatus.Derive`, a pure function, and
   writes the ones that changed. An unchanged summary is rewritten only once a
   minute, to refresh `computedAt`.
4. Deletes the summaries it wrote (label
   `app.kubernetes.io/managed-by=fleet-server-status-projector`) for servers
   that no longer exist.

Nothing reads a ServerStatus to decide anything. The allocator, the coordinator
and admission keep reading live inputs, so editing a summary cannot make a
server allocatable.

A reader should treat a summary whose `computedAt` is much older than the
custody loop's interval (one second by default) as Unknown: the projector has
stopped.

## The site's burn-in image

`status.burnInImageDigest` is the digest a burn-in plan pins to run the image
that the server's site serves. The site asks its boot endpoint once a minute
and puts the answer in each Device's report handoff, beside whether it runs
release wipes. The projector copies it from there and asks each site at most
once a minute, so a new image shows within about two minutes.

The field is absent when the site runs no HTTPS burn-in, when its boot endpoint
or the site itself is a build from before the field, or when nothing serves the
Device. When a site or an endpoint cannot be reached, the last answer stays.
A plan that pins an outdated digest runs that older image while the endpoint
still carries it from an earlier build. Once it does not, the run is refused
when its window opens, which can be after the worker has prepared the server's
firmware; see
[a rollout to another image](../operations/https-install.md#a-rollout-to-another-image).

Apply the ServerStatus definition before the manager that writes the field.
Without it the API server drops the field, and the manager rewrites each
affected summary on every pass.

## The boot disk

`status.operatingSystem` is what is on the server's boot disk: `NotInstalled`,
`Installed` with the image, `ExistingSystem` for an adopted server, or
`Unknown` with a reason. The projector copies it from custody, whose
coordinator records it when an operation that can change the disk ends; see
[what is on the boot disk](device-custody.md#what-is-on-the-boot-disk). A
server whose custody records nothing reads `Unknown` with `NotRecorded`.
While `status.operation` names an install or a wipe, the disk may be
changing.

## Stages

A server is in exactly one of the nine stages. Retirement and customer use win
over the sale ladder; otherwise the stage is the furthest step the evidence
proves.

| Stage | When |
| --- | --- |
| Planned | The Device has no serial number or system UUID, or a sale record names a Device that does not exist |
| Received | A Device with a serial number or system UUID exists |
| Racked | Its reported placement names a rack |
| Reachable | BMC discovery matched the hardware at the current generation, read it within the discovery age, recorded the key at the current endpoint, and `Authenticated` is True (the key is approved) |
| Qualified | The sale record's `Prepared` is True: qualification (commissioning) passed under the current approved plan |
| Offered | For sale, in a Location and `Available` is True. A reserved server is Offered too, with `reservedFor` set |
| InUse | A live MachineAllocation names the server (Pending or Active), or custody's holder is Allocation |
| Releasing | The allocation is Releasing or being reclaimed, or custody's holder is Release |
| Retired | The Device's lifecycle is Decommissioning or Retired, or custody's holder is Retired |

Planned slots without any Device (DeviceClaims nothing fulfils) and planned
capacity get no summary, by design: the Servers page reads their state from the
capacity's Delivered condition (Awaiting delivery, Arrived, Identity incomplete, Mismatch), as it
always has, and shows them in their own filter group. The Planned slots page
lists the slots.

## Health and reasons

`health` is `OK`, `NeedsAction` or `Unknown`. `reasons` explains it, most
important first; the first reason's code is stable, so filters and
InsightPolicies can match it. `summary` is one plain sentence and `next` is the
step staff take, in the §2 staff words ("Qualify the server", "Put up for
sale"), which slice 12 will show unchanged on the Server page.

`Derive` ports the reading order of the UI's former `capacityState`, so a
server read the same as on the Servers page before the page switched to this
summary: an allocation's phase first, then
`Prepared`, then `Healthy` (with stale discovery explained from the Device, as
`discoveryCause` does), then `Available`. The UI's eleven states fold into
health like this:

| UI state | Health |
| --- | --- |
| Not ready, Unhealthy, No Location | NeedsAction |
| Unknown | Unknown |
| Available, Reserved, In use, Releasing, Busy, Disabled, Retired | OK, unless a held server's evidence has a problem, its BMC is at fault, or its release has stopped, which makes it NeedsAction |

A BMC can keep answering for itself while it fails every request for its server.
Discovery then records `Discovered=Unknown` with reason `BMCSystemUnanswered`,
and the summary raises the same reason on the first such read, also while
`Healthy` still reads True. The fault never hides or outranks another problem:

- It is the last of `reasons`, and the stage does not change.
- When something else is wrong, that problem keeps its own next step. The fault
  gives one, "Reset the BMC", only if the problem has none.
- When health was OK without the fault, its next step replaces one that only
  moves the server forward, such as "Put up for sale" or "Qualify the server".
- Fleet refuses that reset when it never read the server on this BMC, or while
  the server's identity or the BMC's key is in doubt. The verdict does not always
  read such a problem itself. The server then keeps the step it has, and one that
  has none gets the step that clears the refusal.
- It stands in for `DiscoveryStale`, which it causes, when Fleet accepts the
  reset and no other Device shares the server's identity.
- A server with a Retired holder, or whose Device is not Active, does not show it.

A connection that fails is recorded under another reason and never reads as this
fault. The next read the server answers clears it. A failed operation that met
the same fault does not raise it yet; only discovery does.

`BMCRedfishStuck` follows the same rules. The BMC's Redfish service refuses every
request, the anonymous one too. Fleet cannot reset a BMC through a Redfish
service that refuses it, so the next step is a reset out of band, for example
with an IPMI cold reset. Fleet does not have to accept that one, so this fault
stands in for every reason that asks to retry discovery, also on a server that
was never read: `IdentityNotChecked`, `BMCNotRead`, `BMCKeyNotRecorded` and
`DiscoveryStale`. It also replaces the `BMCNotRead` of the failed read itself.

A server for sale stays Offered with the fault, because the allocator can still
give it out. The portal keeps Reserve disabled on it and shows the fault as the
reason, because an install there would fail.

Qualify follows the next step in the portal. On a free server that runs no other
workload it is disabled, with the fault as the reason, where the step is to reset
the BMC, and enabled where the step is to qualify the server. Where the step is to
wait, it is disabled and its reason says so. Reserve names only the fault.

Do not reset a BMC while Fleet works on its server. A reset, above all one out of
band, can cut off a wipe or an erase that the BMC runs itself. The summary takes
Fleet to be working on the server while:

- custody has an active operation. This can be a `DeviceBMCReset`: Fleet orders one
  by itself for the models its [automatic resets](device-custody.md#bmc-resets)
  cover;
- a `DeviceReleaseRecovery` of the server has not ended;
- the server is being released or taken back, also between two wipes, and that
  release has not stopped; or
- the server has no custody the summary can read, so nothing shows it idle.

The fault is still the last reason then, and health still needs action. A step the
verdict already has stays. Without one, the step is "Wait until … has ended, then
reset the BMC", which names the operation when there is one. A custody list that
fails writes no summary at all, and the portal reads the old one as out of date.

One such wait never ends by itself. Fleet admits a wipe only when discovery read
the server within the discovery age, which a faulty BMC prevents. Once the last
read is older than that, a release, a take-back or a recovery with no active
operation keeps its wipe `Pending` with `DiscoveryNotCurrent` until the BMC is
reset. The step is then "Check that no wipe or erase still runs on the BMC, then
reset the BMC", also in place of "Watch recovery …". While the read is current the
wipe can be admitted at any moment, so the step stays to wait. Where Fleet would
refuse the reset, the step is what clears the refusal.

A server that is being released cannot be qualified, so in that state the step
also replaces one that asks to qualify the server or to give it a plan. Every
other problem, such as an identity in doubt or a project that is gone, keeps its
own step.

A release that has stopped keeps its own step, or gets the reset if it has none.
That does not show the BMC idle: an erase that the BMC runs itself can go on after
its wipe ended as failed or timed out, and the summary cannot see it. Before any
reset of a BMC, read the summary again and check the BMC's own tasks, under
`/redfish/v1/TaskService/Tasks/`.

Fleet makes part of that check itself:

- Before every reset, over Redfish or IPMI, the site looks for inserted media,
  updates and tasks, and refuses a `DeviceBMCReset` with `BMCBusy` when it finds
  one in use. When it can read the BMC's manager, and the manager offers a restart
  that the site can send, it also refuses if it cannot read them, with `method:
  IPMI` too. If the BMC stays like that, staff have to reset it out of band.
- When the site cannot read the manager, or the manager offers no such restart, an
  IPMI reset is sent unless the site finds something in use.
- Fleet orders no automatic reset that may use IPMI while an erase that a wipe
  started [may still run](device-custody.md#resets-and-bmc-erases). A reset that
  staff order is not held back for that.
- Nothing checks before a reset out of band.

A wipe follows its BMC erases for at most 25 minutes, all drives together, and then
fails, but the BMC may go on with the one that still ran. When the tasks cannot be
read, wait for as long as an erase can take: the cleaning
policy's `timePerTiB` times the size of the largest drive in TiB, counted from when
the erase started. The site has the BMC erase one drive at a time. With `1h` and a
largest drive of 8 TiB, that is 8 hours. If you do not know when the erase started,
count from when its wipe ended. Only Fleet's automatic resets wait by themselves.

Fleet refuses to qualify an adopted server while an allocation holds it. Until
its release the summary therefore leaves `Prepared=False` with reason `Adopted`
out. Only another problem makes the server NeedsAction: a duplicate Device, no
recorded BMC, or a discovery problem. Once it is free, the summary says to
qualify it.

The reason codes are the projector's condition reasons where one applies
(`NotCommissioned`, `CommissioningFailed`, `AllocationDisabled`,
`CleaningPolicyUnresolved`, …), discovery causes (`BMCUnreachable`,
`BMCKeyNotApproved`, `BMCKeyChanged`, `DiscoveryStale`, …), and a few the
summary adds: `NotRegistered` (a reachable server with no sale record),
`ExternalWorkload` (staff recorded a [workload Fleet did not
install](device-custody.md#external-workloads), so the next step is never to
qualify it), `DiscoveryPending`, `NoInventoryRecord`, `CapacityAmbiguous`,
`AllocationsAmbiguous`, `ReclaimRefused`, `WaitingForDrive`, and the reasons of
[servers that stay out of use](#servers-that-stay-out-of-use).
`TestReasonCoverage` fails when a code
in `verdict.go` has no test case, and `TestWordingForEveryProjectorReason`
fails when the capacity projector writes a reason the summary has no words for.

`TestMatchesTheServersPage` pins the verdict over 12,320 combinations of the
three conditions (every reason, Unknown and absent), the allocation policy, the
Location and a reservation. Its golden file was first written from the Servers
page's own `capacityState`, so the port began by reading every combination as
the page did; that TypeScript function is gone now that the page reads this
summary, and the file records that agreement. A change there is a change to
what staff see: after a deliberate one, run
`go test ./internal/serverstatus -run TestMatchesTheServersPage -update`. The
allocation phases and Device-only states are covered case by case in
`verdict_test.go`.

`TestUIFixtures` derives the staff UI preview's summaries
(`ui/provider/src/lib/server-status-fixtures/summaries.json`) from the
preview's records with `Projector.Inputs` and `Derive`, so the preview shows
what Fleet would write. See "Servers" in
[staff-inventory-ui.md](staff-inventory-ui.md) for how to regenerate it.

Where the summary differs from what the Servers page showed before it read the summary:

- It reads custody's holder directly instead of parsing the `Available`
  message, when custody exists.
- It does not resolve project display labels or organizations: `heldBy` and
  `reservedFor` carry the project name. The portal resolves labels.
- A server that is released or taken back is held by the release, and
  `heldBy.summary` says `Release`. `heldBy.project`, `consumerRef` and `machine`
  still name where the server comes from. The summary reads "Released by
  <project>, wiping after <Machine> was deleted." It says "finishing the release"
  in place of "wiping" once the `Cleaning` gate is closed, and neither while no
  custody shows the release. It names the Machine only when its deletion started
  the release: not for a reclaim, a staff recovery or a project that is gone.
- It does not yet check that an active offering selects the server's pool;
  Offered means allocatable now, as the Servers page's Available does.

## Servers that stay out of use

A server can be held, or free, and still be of no use to anyone. Each such
server has one of these reasons, `NeedsAction` health and a next step. The gauge
`fleet_stranded_servers{state}` counts them. It names no server, and a server in
two states counts in both.

| Reason | `state` | What it means |
| --- | --- | --- |
| `WipeFailed` | `wipe_failed` | The release made its last wipe and it failed. The summary has that wipe's reason |
| `WipeUnproven` | `wipe_unproven` | A wipe succeeded, but its evidence does not show every drive erased |
| `NoWipeMethod` | `no_wipe_method` | The site offers no network boot, so the release cannot wipe the server |
| `DriveMissing`, `DriveUncovered` | `drive_missing`, `drive_uncovered` | A drive is not there, or no method covers it, and the ten-minute grace is over |
| `NoDriveToWipe` | `no_drive_to_wipe` | The plan covers no drive |
| `CustodyLost` | `custody_lost` | An `Active` allocation names the server, and custody does not |
| `DeviceRecreated` | `device_recreated` | The Device was deleted and recorded again during the release |
| `ReleaseUnproven` | `release_unproven` | The release of a server bound allocation-only stopped, because an operation may have run on it. While the allocation is still `Active`, the summary says instead that taking the server back was refused, with the reason `ReclaimRefused` |
| `HolderEnded` | `holder_ended` | Custody holds the server for an allocation that is `Released` or deleted, so no release frees it. The stage is Releasing, because nobody uses the server. When custody shows nothing ran since the claim, Fleet undoes it by itself and the summary has no next step; otherwise the next step is a recovery |
| `NotACustomer` | `not_a_customer` | The project that has the server is deleted or is no longer a customer. This reason comes after how the server is used. Once the release has begun it comes first, or after another reason that stopped the release |
| `WipeProofEnded` | `wipe_proof_ended` | A drive was used in another customer's server since the wipe |
| `WipeRequired` | `wipe_required` | The server was allocated before and no verified wipe is current, so no customer can install on it. Staff [wipe the free server](device-custody.md#a-verified-wipe-of-a-free-server) |
| `NoReleaseWipe` | `no_release_wipe` | Its release would wipe it, and a site serving it does not report that it runs release wipes, so nobody is given it |
| `DrivesNotErasable` | `drives_not_erasable` | Its release would wipe it, and a site serving it would refuse one of its drives, so nobody is given it. The message names the drive and why |
| `Recovering` | `recovering` | A staff `DeviceReleaseRecovery` of the server has not ended. It comes first, with the step to watch it, and health is OK while it runs |
| `RecoveryFailed` | `recovery_failed` | The staff recovery that holds the server failed or was deleted before the server was clean, which stops the release. Or the latest one failed and the server is still out of use; it then comes after the other reasons |

The next step of `WipeFailed`, `WipeUnproven`, a `CustodyLost` whose release
was asked for, `HolderEnded` and `NotACustomer` is to create a
`DeviceReleaseRecovery`, unless the recovery would be refused. For an
allocation bound allocation-only, which no wipe cleans, the step is to keep
the server out of use, and `NotACustomer` asks only for the project back.
When the allocation is gone, a capacity that names no cleaning policy, or one
that does not exist, asks for the policy first. Whether a capacity is bound
allocation-only is the site's configuration, which the projector does not
read, so for an allocation that is gone the step says the recovery does not
cover such a server. When the allocation's pinned policy has no rule for a
drive behind a RAID controller, the step is to create the recovery only once the
[capacity's policy may replace it](device-custody.md#recovery-cleaning-policy).
Until then, and while that policy cannot be read, the step is to keep the server
out of use until the drive is moved or the capacity names such a policy.
`NotACustomer` asks only for the project back, too, while the release has
stopped or waits for a cause that a recovery cannot resolve: `NoWipeMethod`,
`NoDriveToWipe`, `DriveMissing`, `DriveUncovered` or `DeviceRecreated`.

Fleet decides a recovery from its own reads, so it can still refuse one that a
step asks for. The projector does not read what the server's site erases: a
recovery is refused with `NoReleaseWipe` when the site runs no release wipes,
and with `DrivesNotErasable` when it cannot erase every drive.

An allocation that a recovery took is not reported
`NotACustomer`: the recovery releases it without the project.

While a recovery holds the server, only its outcome says whether the release has
stopped: one that failed or was deleted stops it, and one that runs does not.
The allocation's `Cleaning` condition can be from before that recovery, so it
does not count then. It does not count either once the `Cleaning` gate is
closed, or once custody has returned the server or no longer exists. Custody that
is being deleted, or is for another incarnation of the Device, still says this
about the release it names. While custody has an active operation, the step is to
wait until it has ended, because custody refuses a recovery before that. When the
recovery that holds the server is gone and the latest one failed, the reason names
both.

For what staff can do, see [a server that stays out of
use](../operations/site-execution.md#a-server-that-stays-out-of-use). The
reasons of a release come from the allocation's `Cleaning` condition; see
[Allocation, installation and
release](device-custody.md#allocation-installation-and-release). The last four
are reasons of the capacity's `Available` condition.

During the grace a release reads `WaitingForDrive`. It is not counted, and does
not need action by itself.

`HolderEnded` is shown only after the allocation, then custody, were read again.

`NotACustomer` uses the customer set that the manager already keeps from the
provider project's ServiceConsumers. It cannot tell a deleted project from one
that stopped being a customer. A project is reported once two good reads in a
row did not name it. While the set cannot be read, or is empty, nobody is added,
and those already reported stay so for ten minutes. A manager in `single` mode
reports nobody. A reclaim needs no project, so a server that one is taking back,
or is about to, is left out. A server whose Machine was deleted is not, because
that release waits for the project, also under the `Reclaim` policy.

**Alerting.** Wait longer than the ten-minute grace, because some states clear by
themselves. Alert on the states that staff can fix, and only track the others:

```yaml
- alert: FleetServersNeedStaff
  expr: max by (state) (fleet_stranded_servers{state=~"no_wipe_method|drive_missing|drive_uncovered|no_drive_to_wipe|not_a_customer"}) > 0
  for: 30m
- alert: FleetServersOutOfUse
  expr: max by (state) (fleet_stranded_servers{state!~"no_wipe_method|drive_missing|drive_uncovered|no_drive_to_wipe|not_a_customer"}) > 0
  for: 1d
  labels:
    severity: info
- alert: FleetServerStatusStale
  expr: time() - max(fleet_server_status_last_pass_timestamp_seconds) > 300
  for: 5m
```

The second alert stays on while such a server exists. Most of its states need a
staff recovery, and `wipe_proof_ended` and `wipe_required` have no fix yet. Send it where work is tracked, not to on-call. Of its
states, `custody_lost` and `holder_ended` can clear by themselves.

A pass that fails to read the servers leaves the gauge at its last values. The
last series, the time of the last pass that read them all, shows that.

## Reservations and MachineAssignment

`reservedFor` is read through the `serverstatus.Reservations` interface. Today
`CapacityReservations` reads `MachineCapacity.spec.reservedFor` and sets
`reservationSource: MachineCapacity`. When `MachineAssignment` (fleet#313)
lands, an implementation that lists assignments replaces it and sets
`reservationSource: MachineAssignment`; `Derive` does not change. The
assignment's `Assigned` condition then decides whether a reservation shows,
which needs one more field read in that implementation.

## Platform capabilities

- **Quota**: does not apply. One summary per physical server, written by Fleet.
- **Insights**: applies, as the next slice. The stable first reason code,
  `health`, `stage` and `stageSince` are what InsightPolicies match. The rules
  the proposal says need a joined record now have one, for example
  `capacity-without-device` (`reasons[0].reason == 'NoInventoryRecord'` or a
  `NoInventoryRecord` entry) and `server-ready-not-for-sale` (`stage ==
  'Qualified' && reasons[0].reason == 'AllocationDisabled'` for 7 days since
  `stageSince`). No InsightPolicy ships in this change.
- **Telemetry**: applies, later. `fleet_servers{stage,facility}` is a count over
  summaries. `fleet_stranded_servers{state}` counts the
  [servers that stay out of use](#servers-that-stay-out-of-use).
- **Activity**: the summary itself is derived state and needs no
  ActivityPolicy. Stage changes are visible through `stage` and `stageSince`;
  the actions behind them are audited on the records that changed (slice 10).

## A contested slot

A second Device recorded at an attached server's slot does not change its
stage or health: the capacity's `Delivered` condition reads `SlotContested`
with Fleet's message. The staff plugin adds that message after the summary's
sentence and shows a warning mark on the badge, in one place
(`withContestedSlot` in `ui/provider/src/lib/server-status.ts`), so the
Servers page, the Machines pages, the Device page strip and the Devices list
read it alike. The projector does not write it into the summary.
