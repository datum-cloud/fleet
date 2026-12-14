# Device custody and operations

[Documentation overview](../README.md) · [Implementation status](README.md)

This page is the implemented contract for device custody and operations: how
Fleet decides who may act on a server, how an operation reaches the server,
and how allocation and release use that decision. The [device custody and
operations enhancement](../enhancements/device-operations/README.md) holds the
intent and the reasons. Where the two differ, this page and the code win.

- [Status](#status)
- [Overview](#overview)
- [Kinds and fields](#kinds-and-fields)
- [Lifecycle and admission](#lifecycle-and-admission)
- [Site execution](#site-execution)
- [Installation](#installation)
- [Wipe and cleaning policies](#wipe-and-cleaning-policies)
- [Device disk wipes](#device-disk-wipes)
- [Device power operations](#device-power-operations)
- [Commissioning](#commissioning)
- [Allocation and release](#allocation-and-release)
- [Capacity status](#capacity-status)
- [Modes and identities](#modes-and-identities)
- [Machine power](#machine-power)
- [Failure scenarios](#failure-scenarios)
- [Points for a person](#points-for-a-person)
- [Adding an operation kind](#adding-an-operation-kind)
- [Tests](#tests)

## Status

| Area | Status |
| --- | --- |
| Custody, the operation kinds, admission, results, the creator webhook | **Implemented and verified** by unit tests, tests against a real API server, the standalone smoke (`task standalone:test`) and both multi-plane runs, local VM and Redfish. |
| Site execution: fences, journal, begun record, deadlines, the Redfish, local VM and simulator workers | **Implemented and verified** by unit tests, tests against TLS BMC stubs and the multi-plane runs. |
| Allocation, installation, release, reserved capacity, reclaim, Machine protection | **Implemented and verified** by tests against a real API server and the standalone smoke. |
| Capacity projector | **Implemented and verified** in every mode. |
| Quota claim | **Implemented and verified** by unit tests. No mode in this repository has Milo quota, so no run exercises it. |
| Power | **Implemented.** The control plane and the Redfish and simulator workers run. The Machine's power request is made only under `--physical-customer-lifecycle`, and no run on a physical site has verified it. |
| Commissioning | **Implemented.** The control plane and the simulator, local VM and Redfish workers run, and staff create requests with `hack/commissioning-request`. No packaged production site registers a commissioning worker. |
| Synthetic staging mode | **Implemented.** The manager's flag handling is unit tested, and no run in this repository exercises the mode. |
| Boot delivery by virtual media | **Prototype.** See [Boot delivery methods](#boot-delivery-methods). |

Fault tracking is deliberately small. There is no unknown outcome, no recovery
hold, no recovery operation, no custody rebuild and no retention sweep. An
operation whose deadline passes, whose evidence is invalid or whose result is
lost ends `Failed`, and the caller creates a new operation. A `Service` holder
is freed; an `Allocation` or `Release` holder stays. See [Failed
operations](#failed-operations).

## Overview

- **Custody** is one `DeviceCustody` per Device. It names the holder, the one
  active operation and a fence. The coordinator (`internal/custody`) is its
  only writer, and it writes operation status too.
- **Operations** are typed requests: `DeviceInstallation`, `DeviceWipe`,
  `DevicePowerOperation`, `DeviceCommissioning` and `DeviceDiskWipe`. Requesters
  create them in the provider project. The coordinator admits one at a time per
  Device with a conditional update to custody, then delivers it to the sites
  that serve the Device.
- **Sites** (`internal/site`) run one fenced worker per operation and return a
  typed, bounded result. Workers exist for Redfish servers, the local VM and
  the simulator.
- **Allocation and release** (`internal/allocation`) use custody. The Metal
  provider claims a Device for a `MachineAllocation`, then creates the
  installation. Release closes six gates, wipes the server and returns the
  Device to `None`.
- **Capacity** (`MachineCapacity` conditions) is derived by a projector from
  commissioning evidence, discovery and custody. Nothing else writes it.

Creating or importing a Device creates custody with holder `None` and fence
zero. That sends nothing to a BMC, and capacity becomes `Available` only after
commissioning.

## Kinds and fields

`DeviceCustody` and the operation kinds are in `fleet.datumapis.com`, served
only in provider project control planes. The component that registers them,
with their ProtectedResources, roles and webhook, is in the production Milo
root. The synthetic Milo root has it without the webhook, and the standalone
cluster has only the CRDs. A test pins this, and no root ships the test-only
kinds.

### DeviceCustody

One per Device, with the same name. Its fields are in `spec`, like a Lease, and
it has no status. The finalizer `fleet.datumapis.com/custody` stays until the
holder is `Retired`.

| Field | Meaning |
| --- | --- |
| `deviceRef` | The Device's name. No UID. A label records the Device incarnation. |
| `holder` | `type` is `None`, `Allocation`, `Release`, `Service` or `Retired`. `allocationRef` is set for `Allocation` and `Release`. `openGates` is set only for `Release`. |
| `fence` | Rises when an operation is admitted and when one ends without an accepted result. Never falls. |
| `activeOperation` | The one admitted operation: kind, name, fence, phase, admission time, deadline, the digest of its exact inputs, the Device snapshot and the creator. |
| `lastResult` | How the last operation ended, with its typed evidence. |

CEL keeps the fence from decreasing, keeps `Retired` terminal, and requires the
active operation to carry the current fence. Every custody change is one update
that carries the resourceVersion just read. On a conflict the coordinator reads
again and decides again.

### Operations

Every kind starts with one envelope: `creator`, `deviceRef` (the Device's name)
and `authority` (exactly one of `allocationRef` and `serviceRequest`). The spec
is immutable after create. The phases are `Pending`, `Admitted`, `Dispatched`,
`Verifying`, `Succeeded`, `Failed` and `Cancelled`. They move forward only, and
an ended phase is final. A refusal ends `Failed` with a reason and nothing is
sent. An operation that expired, was replaced or no longer matches the holder
ends `Cancelled`.

### The creator webhook

The client sets `spec.creator` to its own username, and to its UID only when its
credential carries one, because some credentials, such as client certificates,
carry none. The webhook (`internal/custody/creatorwebhook`) admits a create only
when `spec.creator` is the authenticated caller, and an update only when the
creator is unchanged.

- Milo's root API server calls it, because Milo does not evaluate admission
  policies stored in a project. It reads the original caller from the admission
  request, with the project in Milo's extras, and refuses a caller outside the
  configured provider projects.
- `fleet-registration` serves it at `/validate-operation-creator`, because the
  caller, transport and provider-project scope match registration's.
- The coordinator classifies a creator by configuration. Each service class,
  such as the Fleet provider for Metal or the release controller, maps to
  configured principals by username. A principal configured with a UID matches
  only a creator with that UID. Any other creator is staff, and IAM decides
  which staff may create which kind. No identity is hard-coded.
- Standalone enforces the same rule with a ValidatingAdmissionPolicy
  (`config/standalone/site.yaml`). The multi-plane local Milo and synthetic
  staging register no webhook; see [Points for a person](#points-for-a-person).

### No object UIDs in spec

No resource spec holds an object UID. A deterministic name, a label or status
pins each incarnation. The one exception is an operation's `creator.uid`. Each
same-name recreation is guarded, and a test fails if its guard is removed:

| Recreated | Guard |
| --- | --- |
| Machine or consumer | The allocation's name hashes both UIDs, and its `machine-uid` and `consumer-uid` labels must match. The allocator refuses an admission authority that records either UID. |
| Consumer under another kind or name | The allocation's `consumerRef` must name the Machine's consumer. |
| Publisher, against a published class | The class's `publisherRef` must resolve to the provider incarnation that published it. |
| Consumer project, against quota | Quota requires the project incarnation the Machine was admitted in. |
| Device | Custody takes the Device's `device-uid` label once no operation admitted against the earlier Device is running. Custody for another incarnation is never free, never claimed and never wiped under a stale label. |
| Device, against an operation | An operation's `device-uid` label must match the Device at admission, and the provider and release controller require an existing same-name operation to carry the same labels. |
| Installation | The `DeviceInstallation` name hashes the Installation UID, so a same-name Installation gets a new operation. |
| Operation | Custody names an operation by kind and name with the fence it admitted it at, and an operation matches only if its `status.admission.fence` carries that fence. A same-name operation created later never receives the active operation's result. |

The coordinator writes `status.admission.fence` to the operation before it
writes custody, so custody never names an operation that cannot prove it is the
one admitted. The site keys its journal, results and boot records by the
admission, `<lowercased kind>.<name>.<fence>`, with the name replaced by its
digest if the key would exceed the site store's 128-character limit.

## Lifecycle and admission

### Admission

The coordinator admits an operation with one conditional update to custody,
only if all of these hold:

1. The creator class, authority type and holder match a row of the rule table.
2. An `allocationRef` names the holder's allocation.
3. No operation is active.
4. The Device's identity matches current discovery.
5. No other Device that is not retired records the same BMC key digest.
6. The kind's own checks of its inputs pass.

The rule table is data. Each row names a kind, a creator class, an authority
type, the holders it admits from, and whether it queues. A kind's rows match
only operations of that kind, so adding a row never changes another row.

| Reason | Refused by |
| --- | --- |
| `CreatorNotPermitted` | The creator class or authority has no row |
| `HolderMismatch` | The holder is not one the row admits, or the allocation differs |
| `OperationInProgress` | Another operation is active |
| `DeviceIdentityMismatch` | A mismatched identity, or discovery that is not current |
| `SharedPublicKey` | Another active Device records the same BMC key |

A kind's own checks run before the identity and key checks, so a more specific
reason, such as power's `SystemUUIDNotRecorded`, is the one reported. All checks
must hold either way. The coordinator also records `NameMismatch` for an
operation not named by its rule, and the outcome reasons `Superseded`,
`Withdrawn`, `DeadlineExceeded`, `InvalidEvidence`, `SnapshotInvalid` and
`UndeclaredReason`. Kinds add their own reasons.

- **Queueing.** Provider and release rows queue. They wait in `Pending` while
  another operation runs or while discovery is not current, because each can
  clear and a queued operation's name is deterministic, so it could not be
  created again. Staff rows never queue: those conditions end a staff operation
  `Failed`, and a staff operation not admitted within five minutes ends
  `Cancelled` with reason `Expired`. A kind's check can ask to wait for a
  condition that clears by itself. A queue row's operation then stays `Pending`
  for a bounded time, counted from its creation or the Device's last finished
  operation, whichever is later, and ends `Failed` after that.
- **Replacement.** A newer pending operation replaces an older one only when
  both are of the same kind under the same allocation and the newer one passes
  the creator, authority, holder and allocation checks on a row that queues.
  Staff requests never replace one another.
- **Current identity.** Identity is current when BMC discovery reports
  `IdentityMatched` true for the Device's current generation, its last complete
  inventory read is at most two hours old (twice the default discovery
  interval), and it recorded the BMC key at the current endpoint. The snapshot
  carries the observed key digest, and the site worker checks it against the
  operator-approved pin before sending anything.
- **Names.** A row may set its own naming rule, such as generated names for
  staff power and generation-based names for provider power. A
  `DeviceInstallation` is named from its allocation and a digest of the
  Installation UID, and a `DeviceWipe` from its allocation and step. Staff kinds
  use a generated name.
- **Order.** Pending operations are admitted oldest first. Ties break on kind,
  name, then object UID, so every coordinator picks the same one.
- **Current custody.** The coordinator reads custody, lists the operations, and
  reads custody again, and decides only if custody did not change in between.
- **Racing refusals.** Delivery waits until operation status shows `Admitted`.
  If a racing coordinator ends an operation, or it is deleted, after custody
  admitted it but before the status copy, custody withdraws it (`Cancelled`,
  `Withdrawn`). Nothing was delivered, and the fence stays raised.
- **Fences.** Admission raises the fence above both custody's fence and every
  fence a serving site reports having seen.

### Deadlines and clock skew

| Kind | Deadline |
| --- | --- |
| `DeviceInstallation` | 40 minutes |
| `DeviceWipe` | 40 minutes |
| `DevicePowerOperation` | 8 minutes: two for delivery and the site's checks, four BMC requests of at most 30 seconds, the three-minute observation, and a minute of margin |
| `DeviceCommissioning` | The plan's burn-in duration plus one hour; see [Commissioning](#commissioning) |

The worker stops at the deadline exactly. The coordinator ends the operation
`Failed` with `DeadlineExceeded` only after the deadline plus a two-minute skew
margin. Each value is configurable.

### Failed operations

- An operation ends `Failed` when its deadline passes or when the site reports
  `Failed`. It ends `Failed` with `InvalidEvidence` when its evidence is missing,
  does not match the kind's schema, or does not prove a reported success.
- Ending an operation clears `activeOperation` and records `lastResult`. A
  `Service` holder returns to `None`. An `Allocation` or `Release` holder stays,
  so a failed installation does not drop the allocation and a failed wipe leaves
  the `Cleaning` gate open.
- When the coordinator ends the operation itself, at its own expiry (the
  deadline plus the skew margin) or on invalid evidence, it also raises the
  fence, so a late result or a worker still running under the old fence is
  refused. A `Failed` result the site reports, including one at the deadline,
  leaves the fence where it is; the next admission raises it.
- A failed installation leaves `Machine.status.currentInstallationRef` naming
  the previous Installation, even when its outcome on the disk is not proven, so
  a successor that names it is admitted. Withholding a usable predecessor after
  uncertain work is not implemented.
- A `DeviceInstallation` created while another operation runs stays `Pending`
  with the reason `OperationInProgress` and is admitted when that one ends.
- Nothing retries an operation. The caller creates a new one.
- A result whose fence or operation does not match the active operation changes
  nothing, and the site deletes its copy. A retry of a result already recorded
  is accepted without a second write.

### Missing custody

Missing custody is created with holder `None` and fence zero, and it is usable at
once. Admission raises the fence above every fence a serving site reports, so
starting at zero reuses no fence. Custody follows a Device recreated under the
same name once no operation admitted against the earlier one is running. Custody
is not rebuilt from allocations or operations, so deleting the custody of an
allocated Device frees it, with one exception: when the coordinator creates
custody again and an allocation that is not `Released` still names the Device,
the new custody is held for that allocation. It is the holder when the
allocation is active, and holds the release with every gate open, `Cleaning`
included, when it is releasing, so the server is not offered again until that
release wiped it.

### Release gates and staff access

The gates are the machine lifecycle's release obligations: `Operations`,
`Access`, `Network`, `Address`, `Cleaning` and `Quota`. The release controller
closes each one with evidence. A gate the coordinator does not know stays open,
and the Device returns to `None` only when no gate or operation remains.

The **device operations viewer** reads custody and operations, but not
MachineAllocations, so it does not see which customer holds a server. Bootstrap
data lives in the [sealed store](machine-images.md): only the coordinator role
can read it, and the installation requester can only create it. A test walks
every role the repository ships to check this.

## Site execution

The site framework (`internal/site`) runs each kind behind one worker contract.
`internal/site/redfishwork`, `vmwork`, `simwork` and `powerwork` hold the kinds.
Every site, simulator, local VM and Redfish, runs on it.

### Where a site stores fences and its journal

The site keeps its store in its own memory and claims no volume. For each Device
the store holds the highest fence the site has seen and the journal. It also
holds per-operation records, such as boot admissions, and the site's copy of
results. A site that restarts forgets all of it and reports no fence for its
Devices. The coordinator's fence is in custody and never falls, so the next
admission is above every fence the site used before. This holds for the physical
cell too: it runs one long-lived site process that owns the store, receives the
handoffs and runs each kind's worker in the same process.

### The begun record

A store that does not outlive the process cannot say whether an earlier process
started an operation. One record in the cluster does. Before a kind runs, which
is before its first effect on a server or a boot endpoint, the runner writes a
begun record for that exact admission and waits for the write to be confirmed.
If it is not confirmed, the kind does not run, nothing is sent and no result is
stored.

- **Where.** The `began` field of the status of the assignment's
  `MachineAllocationHandoff`: the operation, the fence and the time. A record
  that names another operation, fence, assignment digest or cell is not the
  assignment's record.
- **One writer.** The site, through the status subresource, as for results.
- **Read from the API server.** A worker with no journal reads its handoff from
  the API server before it decides, because a cache that is behind would show no
  record for an operation an earlier process began.
- **Lease.** A draining process keeps its Lease and writes records and results
  until the drain ends. A process that lost its Lease stops its workers and
  writes no record. A lease does not stop a stalled old leader, so it can
  still write a handoff result after a new one starts, and the result write
  carries no version check
  ([fleet#572](https://github.com/datum-cloud/fleet/issues/572)).

What a worker does when it starts:

| Journal in this process | Begun record | Before the deadline | After the deadline |
| --- | --- | --- | --- |
| Yes | Not read | Resumes: a journaled step is observed, not sent again | A kind that must not run twice is recovered; any other ends `DeadlineExceeded` |
| No | None | Runs from its first step, however long ago it was admitted | `Stale`: no site process began it, so nothing ran |
| No | Present, and the kind must not run twice | Recovered, never run. Ends `Failed` (`StepFailed`) | Recovered. Ends `Failed` (`DeadlineExceeded`) |
| No | Present, and the kind runs again safely | Runs again from its first step | `DeadlineExceeded` |

A kind that must not run twice implements `Recoverer`: the HTTPS install, the
HTTPS burn-in and the power operation. Its recovery may undo what it finds, such
as its own window at the boot endpoint and its own boot override, and it never
reports that nothing ran, because once the record is there nothing a server
shows afterwards proves it. Every other kind runs again from its first step.
Lateness alone does not refuse an operation, because it says nothing about
whether an earlier process began it. The record does not say how far an
operation got, so nothing is resumed after a restart. The simulator's site has
no handoff, since it is reached over the site API, and keeps its begun records in
memory.

### What the framework owns

- **Fences.** An assignment below the stored fence is refused and stores no
  result. An equal fence is accepted again, because delivery is repeated from
  custody. The fence is checked when a step is journaled and again just before it
  is sent.
- **Older-worker stop.** One worker runs per Device. A newer assignment raises
  the fence, then waits for the run lock. The older worker sees the higher fence
  within a second, stops, and releases the lock. If it cannot stop before the
  deadline, the newer assignment ends `Failed`.
- **The journal.** Each step is journaled before it is sent and marked done
  after, with an optional payload of at most 1 KiB, such as the send time. A step
  found journaled but not done is observed instead of sent again. If the
  observation cannot show it took effect, the operation ends `Failed`. Only a
  step safe to repeat, such as powering off before a boot was requested, is sent
  again.
- **Deadlines and shutdown.** A worker stops at its deadline exactly and reports
  `Failed`. A worker stopped from outside, such as a site process being shut
  down, stores no result.
- **One worker per assignment.** A redelivered assignment that already has a
  result returns it. One that finds a worker for the same assignment holding the
  run lock stores nothing and leaves the result to that worker. A copy that
  waits for the lock checks for a stored result again once it holds the lock.
- **Checks before any effect.** The inputs must match the admitted digest. The
  site's enrollment must match the snapshot's BMC endpoint, system UUID and boot
  MAC. The per-Device credential Secret must exist, its operator-approved pin
  must equal the key discovery recorded at admission, and the BMC is read only
  over a connection pinned to that key. A different key aborts the TLS handshake
  before any request, so no credential is sent. Each failure is a named refusal
  that ends the operation `Failed`, and a refusal with nothing sent returns a
  `Service` holder to `None`. A swap of the System before the kind runs is
  `DeviceIdentityMismatch`. Each kind checks the capabilities it uses, such as
  the Pxe and Hdd boot targets.
- **Results.** Each result carries the operation's fence and typed evidence, and
  messages never carry a BMC response or an endpoint. A stored result is final.
  The site keeps its copy until the coordinator accepts it or rejects it for a
  stale fence.
- **The fence report.** Each site reports, for each Device it is configured to
  serve, the fence it has seen.
- **Boot admissions.** A network boot is served only while the operation's
  admission is open, unexpired, and at the Device's stored fence, so a superseded
  operation can never boot the server. The boot server reads admissions from the
  site store.

### Workers and access

`RedfishAccess` performs the credential, pin and identity checks above.
`fixture.Access`, used by the simulator and local VM sites, checks the site's
enrollment against the snapshot and has no BMC.

| Site | Workers |
| --- | --- |
| Simulator (`cmd/fleet-simulator`, `simwork`) | Installation, wipe, commissioning and power, over the site HTTP API. It keeps each simulated server in fenced records in the site store and reaches no real server. |
| Local VM (`vmwork`) | Installation, wipe and commissioning, with no power worker. It gives each installation an exclusive disk, proves the installer boot with one console receipt, and in PXE mode also with boot deliveries and a DHCP lease, then does a disk boot. A boot is started once, and a resumed worker observes it. A wipe powers the guest off first, refuses if it keeps running, and deletes every installation disk of the Device. |
| Redfish (`redfishwork`, `powerwork`) | Installation, wipe, commissioning and power. Each reads the Device's own credential Secret by the [BMC discovery](../operations/bmc-discovery.md) contract, with no shared credential. The boot server and the synchronized DHCP feed read the site store. |

The Redfish install and wipe workers power off (bounded at five minutes), arm a
one-time boot, power on once, then wait for exactly one console receipt (30
seconds after power-off) and, for a network boot, the boot server's delivery
evidence. Power-on is the only step never repeated once journaled: after a lost
response it is observed, never sent again. Each site enrolls one disk per
server, named `disk-0`, with its size, and an installation or wipe that names
other disks is refused before anything is sent. Synchronized DHCP reservations
are supported; the worker waits for the DHCP owner's reports. See [Boot
network](../operations/boot-network.md). Timing values are configurable.

Fixture access and discovery (`internal/site/fixture`) serve synthetic Devices
that have no BMC. Fixture discovery writes Device status the way BMC discovery
would; who writes it depends on the mode.

### Boot delivery methods

A prototype. The [Redfish
lab](../operations/redfish-lab.md#virtual-media-suite-prototype) describes how
it runs.

- Every installation records its method in `spec.delivery`: `NetworkBoot` or
  `VirtualMedia`. For virtual media it names the central media service, the
  address mode, the fetch and report windows, and the Machine's report address.
  The Metal provider claims that address from the same source as a network
  boot's provisioning address, admission checks it is still bound to the
  operation's own claim, and the media service takes the first-boot report only
  from it. The deadline is the sum of the windows.
- Each site declares its methods in its enrollment, in its order of preference,
  and reports that declaration with its fence report. The coordinator keeps no
  copy. Admission and the Metal provider both select from that report. A site
  that has not reported a current, valid declaration decides nothing: the
  operation stays `Pending`, and the provider creates no installation.
- Admission checks the method under the custody update: offered, qualified,
  consistent with the other inputs, and every installer download pinned by
  digest. The snapshot records it.
- Wipes and commissionings need network boot. Admission refuses either with
  `DeliveryMethodNotOffered` unless every serving site offers it, and the Metal
  provider makes no release wipe, and claims no boot address, at a site that does
  not. Burn-in timing and burn-in itself stay network boot only.
- The Redfish install worker dispatches on the method. The local VM and simulator
  workers refuse any method but network boot.

### Federation

`internal/coordination` carries one site assignment per
`MachineAllocationHandoff` (`spec.device` and `assignmentJSON`), or a request for
a Device's fence report. Its name derives from the Device, the operation kind,
its name and the fence. The cell's site process starts each delivered assignment
itself, and nothing for a handoff that is not for this cell or for an assignment
below the Device's stored fence. It writes the fence report and the stored result
to the handoff's status. The coordinator accepts only this cell's observation of
exactly the assignment the handoff carries, labels the handoff answered, and the
cell forgets its copy of the result. The sites that serve a Device are explicit
coordinator configuration, because inventory has no sites field yet, and are
never inferred from placement.

## Installation

A `DeviceInstallation` is named from the allocation and the Installation UID,
which its `fleet.datumapis.com/installation-uid` label records. Its predecessor
must be the Machine's current installation. Bootstrap data goes through the
[sealed store](machine-images.md). `bootInterface` resolves by name against the
Device's interfaces, and the snapshot records its MAC. Target disks must be names
in the allocation's drive manifest, and the site checks them against its
enrollment.

### Naming a bootstrap Secret

A `DeviceInstallation` may name a Secret in its own namespace in
`spec.bootstrapSecretRef`, with a required `name` and an optional `digest`. The
CRD checks the name's form and the digest's (`sha256:` and 64 lowercase hex
digits) and keeps the reference immutable. See the [cloud-init install
enhancement](../enhancements/install-cloud-init/README.md#the-api-a-user-sees).

- **The create check.** For a create that sets the field, the creator webhook
  runs a SubjectAccessReview for the caller's username, UID, groups and extras:
  `get` on `secrets` in the installation's namespace, with no resource name. Only
  a caller who may read every Secret there passes, because the coordinator reads
  the Secret by name later, and a Secret deleted and created again under that
  name in between would otherwise hand the caller content they could never read.
  `fleet-registration` sends the review with the project credential it already
  uses for registration's reviews. A review that cannot be made, a project that
  does not resolve, or a handler with no reviewer refuses the create.
- **Where it does not run.** Standalone makes the same check in its creator
  policy. Synthetic staging and the multi-plane local Milo register no creator
  webhook, so only custody's refusal holds there.
- **Other requesters.** Custody refuses any requester but staff with
  `BootstrapUnsupported`, and an installation that also sets `spec.bootstrap`
  with `ServiceInstallInputs`. The HTTPS install worker also refuses one with
  `BootstrapUnsupported`.
- **Not verified against Milo.** That Milo's authorizer answers a review with no
  resource name as "every Secret in the project" was not run. The tests run
  Kubernetes RBAC in a real API server, which does.

### Resolving a bootstrap Secret

At admission of a staff installation that names a Secret, after the staff shape
checks and before the delivery and network checks, the coordinator:

1. Refuses `BootstrapUnsupported` if it holds no digest key, without reading the
   Secret.
2. Reads the Secret once, by name, through to the API server, with its own
   identity. Not found is `BootstrapNotFound`. Forbidden is
   `BootstrapUnavailable`. Any other error leaves the installation `Pending` with
   `BootstrapUnavailable` until the staff expiry.
3. Checks the type `fleet.datumapis.com/cloud-init`, the one key `user-data`, that
   it is not empty, UTF-8, at most 64 KiB, and at most 96 KiB encoded. Each
   failure is `BootstrapInvalid`.
4. Computes the digest: the salt is HMAC-SHA256 of the Secret's UID under the key,
   and the digest is `sha256(salt || {"userData": ...})`, the sealed store's
   encoding. A pinned `digest` that differs is `BootstrapDigestMismatch`, and the
   message names the current digest.
5. Refuses `BootstrapUnsupported` unless the coordinator's `AdmitBootstrapSecrets`
   setting is on and every site serving the Device carries payloads.
   `fleet-manager --bootstrap-payloads` turns on both and is off by default.
6. On admission, deletes any other copy for the operation, writes the
   `SealedPayload` named `sealed.Name(operation, digest)` with no
   `allocationName`, then writes the admission record and custody. Custody's
   snapshot records the Secret's name, UID, resourceVersion, the digest and the
   key ID, and the status copies them to `status.resolvedBootstrap`.

An installation refused after step 4 still shows `status.resolvedBootstrap`. One
refused earlier shows none, and one that names no Secret is not affected.

- **Proof.** A success needs `installerVerifiedBootstrap` equal to the digest in
  custody's snapshot.
- **The sweep.** A copy for an installation that names a Secret is deleted once
  the installation ends, or once its status snapshot names another digest. A copy
  whose installation is gone and that names no allocation is deleted too.
- **The key.** `fleet-manager --bootstrap-digest-key-file` names a file of 64
  hexadecimal characters, mounted by the base Deployment from the optional Secret
  `fleet-bootstrap-digest-key`, key `key`. A missing or unusable file is no key:
  the manager starts and never logs the key. Replacing the key takes a restart.
- **Granted.** The coordinator role holds `core.miloapis.com/secrets.get` and
  `sealedpayloads.create`, and no other verb on Secrets.

## Wipe and cleaning policies

The release controller creates a `DeviceWipe`, named from the allocation and the
step. Every site cleans only by overwriting each planned drive and reading it
back, and refuses any other plan before sending anything.

### The CleaningPolicy kind

- **Kind.** `CleaningPolicy` in `fleet.datumapis.com`, served only in provider
  project control planes, with a `cleaning-policy-admin` role that can create and
  delete but not update. The viewer role reads policies, and the Metal provider
  role can get one. The CRD keeps the spec immutable.
- **Validation.** `internal/cleaning` rejects a policy whose methods cannot reach
  its assurance, that applies a method to the wrong protocol, that uses a check a
  method does not allow, or that qualifies `CryptographicErase` for a model that
  does not always encrypt. `fleet-registration` serves it as a webhook at
  `/validate-cleaning-policy` in `config/milo`, for creates only. The synthetic
  Milo root and the standalone cluster have no such webhook.
- **Pinning.** The allocator reads the capacity's policy, validates it again, and
  copies its name, generation, SHA-256 digest and spec into the MachineAllocation.
  A policy deleted and recreated under the same name changes no existing pin.
  Capacity whose policy is missing or invalid is skipped, and if none is left the
  error names the skipped policy. Each release `DeviceWipe` names the pinned
  policy, so release does not need the policy to exist.
- **Fixtures.** The standalone fixtures and the multi-plane seed create a `Clear`
  policy that overwrites and reads back, the only method the sites run. Synthetic
  staging ships a fixture policy that operators apply to the provider project,
  because the manager writes no policies. No capacity is allocated until it
  exists.

### Drives and the wipe plan

BMC discovery records each System's drives from Redfish in Device status, and
fixture discovery reports one simulated drive per enrolled disk.

- **Manifest.** The allocator pins every drive the server reports, named `disk-0`,
  `disk-1` and so on by protocol and serial number, with the rule that covers it.
  A server whose drives are unknown, back a RAID volume, lack a serial number, or
  have no planned method is skipped as uncovered.
- **Plan.** One shared planner turns the pin and current discovery into one step
  per drive. It matches a pinned drive by serial number and requires the same
  model, protocol, media type and capacity; firmware may change but must still be
  qualified. A drive that shares its serial number with another, or reports none,
  is `Uncovered`. The release controller writes the plan into each `DeviceWipe`,
  and admission plans again and refuses a wipe whose plan differs (`PlanMismatch`),
  which does not count toward the release's failed steps.
- **Missing and uncovered drives.** While a planned drive is `Missing` or
  `Uncovered`, the release controller sets the allocation's `Cleaning` condition
  to `False` with reason `DriveMissing` or `DriveUncovered`, and waits 10 minutes
  (the allocator's `CleaningGrace`) for discovery to report the drive again, so a
  brief gap spends no wipe step. After the grace it creates the wipe, and
  admission ends it `Failed` with that reason. The `Cleaning` gate stays open, so
  the server is not reused. Staff replace or remove the drive, and release
  continues when discovery reports a drive the plan covers.
- **Sites.** Sites match planned drives to their enrolled disks by name, and
  fixture drives' serial numbers sort in enrollment order so the names agree.
- **Evidence.** Custody accepts a wipe's success only with evidence that names
  the pinned policy's digest, at least one step, and each planned drive by
  name. Without that proof it ends `Failed` with `InvalidEvidence` and the release starts the
  next step, and the clean handoff makes the same check. The release does not
  read the evidence again, because it trusts the `Succeeded` phase that carries
  the proof, and each worker echoes the plan's drive names, so the proof is by
  name, not by serial number.

Not implemented: drive inventory from commissioning, in-band methods other than
overwrite and their evidence, and a plan-derived deadline.

## Device disk wipes

An install refuses `target-disk-member` when its target shares a filesystem,
RAID set or volume group with another disk, and it never erases that other
disk. `DeviceDiskWipe` clears the signatures of disks staff name by serial on
one free server, so the next install can pass that check. One Fleet admin with
the wipe operator role orders it alone, and the coordinator checks it against
Fleet's own record of the server. Release's `DeviceWipe` is separate: it cleans
an allocation's disks under a cleaning policy on a network-boot site, and a
hardware site has no worker for it.

| Piece | Rule |
| --- | --- |
| Inputs | `expectedSystemUUID`, `installTarget` (the serial of the disk the next install writes) and `disks` (1 to 8 serials). CEL requires `serviceRequest`, refuses `installTarget` among `disks`, and refuses a kernel path as a serial. |
| Requester | The creator webhook sets `creator` to the caller, so the wipe records who ordered it. The snapshot keeps the Device's `serialNumber` and `systemID` and the requester's username and UID, and the worker takes who ordered the wipe from there, never from the site. |
| Rows | Staff, with `serviceRequest`, from holder `None`, under a generated name. |
| Admission | `DiskWipeInputs` for the disks and install target. `DeviceNotActive`, `SystemUUIDNotRecorded` and `SystemUUIDMismatch` as power and install use them, and `HolderMismatch` while an allocation still names the Device. Each refusal fails the wipe at once. |
| Drive record | The record is the drives BMC discovery recorded for the Device's System, so a server whose BMC reports no storage cannot be wiped. `DiskWipeDiskUnknown` when the record lists no drives, or lists a named disk other than as exactly one drive outside a RAID volume. `DiskWipeTargetMismatch` when it does not list `installTarget` that way, or when `installTarget` is not the target of the install the wipe unblocks. |
| Install the wipe unblocks | The newest installation of this incarnation that ran (admitted, and ended `Succeeded` or `Failed`; latest to finish, then latest created, then last by name) when it failed `target-disk-member`; otherwise the newest succeeded one, while the record still lists the disk it wrote. An install that names its disk other than by one drive serial leaves the installed OS's disk unknown, and the wipe is refused. With no install on record, the requester alone chooses the disks and target, and the evidence's `bootEntry` shows when the disk the firmware booted from was wiped. |
| Drives outside Storage | Discovery reads a System's Chassis drives only when its Storage lists none, so drives a BMC lists only under a Chassis next to listed Storage are missing from the record, and the install and the wipe both refuse them. |
| Evidence | The steps, requester, start and completion times, the installer's source address, each disk's serial, size, device number and the signature kinds found and removed, the `bootEntry` of at most one disk, the boot root outcome, and the power at the end. Typed in the CRD, decoded strictly and required for a success, which must list every disk and leave the server off. `bootEntry` is the four uppercase hex digits of the `Boot####` the firmware's first disk boot entry used when it started from a wiped disk, and custody accepts evidence without it. |
| Roles | The device disk wipe operator creates `DeviceDiskWipe` and inherits the viewer. No approval kind or approver role exists. |

The wipe records the authenticated caller, and no second person reviews it, so
the record names a person only as well as the role bindings do. Bind the
operator role to personal accounts, one per person: a wipe from a shared or
service account names that account. Anyone allowed to impersonate a holder of
the role can order a wipe that records the holder, and the API server's audit
log keeps the real caller, so grant impersonation only to those who may order
wipes. A person with two accounts that hold the role orders under either name.

A `DeviceDiskWipe` that is running when Fleet upgrades from a build whose spec
named an approval no longer matches its admitted spec digest and is refused, so
let running wipes finish before the upgrade.

### The disk wipe worker

A hardware site registers `HTTPSWipe` under the HTTPS install's boot settings.
It boots the installer once in a wipe window with the steps the burn-in borrows
from the install worker under `diskwipe-` names: record, window, enroll and
power off when needed, arm, power on, the installer's written status with the
server off, restore, final power off, an identity check,
`diskwipe-remove-earlier-roots` when the site names earlier roots and the list
holds one, and close. A failure undoes as the burn-in does: it clears its own
boot override, closes the window, forces the server off and leaves the boot root.

The wipe never removes the current boot root, because on a BMC that applies a
DELETE at the next boot that would drop the root at the install's own boot. It
removes the site's roots of earlier builds with the server shown off, never
records a removal as waiting for a boot, and never fails because of the removal.
The evidence's `bootRoot` is `Removed`, `Absent` or `Kept`, and `bootRootReason`
accompanies `Kept`: `left for the install that follows` for the current root,
or the reason an earlier root may stay, a member cannot be identified, or the
list cannot be read (also in the `Succeeded` message). The site sends both
fields only when the admitted snapshot sets `wipeEvidenceBootRoot` to
`accepted`, which this coordinator always does. Custody takes evidence without
`bootRoot`, and a reason only with `Kept`, at most 512 bytes.

The installer, on the wipe config:

- checks the boot root and system UUID, and requires the install target on the
  server;
- picks each disk by NVMe serial only, accepts any logical block size, and
  refuses a read-only disk (`wipe-disk-read-only`), removable media, the install
  target under any serial, a disk that is mounted, used as swap, stacked or
  held, open in any process, or that the kernel will not open exclusively;
- reads every disk's signatures, then reads each disk's serial, size and device
  number again just before its wipe and refuses one that changed;
- addresses each disk and its partitions by device number, through
  `/sys/dev/block/<major>:<minor>` and a `/dev/block/<major>:<minor>` node it
  creates, so a kernel name that moves cannot redirect the wipe;
- runs `wipefs --all` on each partition and then the disk, re-reads the
  partition table and the disk's identity (`wipe-failed` when it changed), and
  reads the disk back with `wipefs` and `blkid -p` (`wipe-signatures-remain`
  when any signature is left);
- records the `bootEntry` for a wiped disk the UEFI boot order starts from,
  information only, so an unreadable boot order records nothing and refuses
  nothing;
- keeps at most `min(32, 128 / (2 × disks))` signature kinds in each disk's
  `found` and `removed` lists, so its largest status fits the 8 KiB limit.

A refusal before any wipe posts `failed` with a `wipe-` code and changes no disk.
After a disk is wiped, a later refusal posts `wipe-refused-after-wipe`, and that
code, `wipe-failed` and `wipe-signatures-remain` may leave disks wiped or one
partly wiped, which the `Failed` message says. Their status lists the disks
wiped so far, and the site records them in the `Failed` operation's evidence,
which custody checks as it checks a success's (`site.FailedWith`).

### Rolling out a wipe change

Every reader of a wipe's result decodes it strictly: the site's window status
decoder, custody's evidence check and the endpoint's status check. A component
older than a field the result carries refuses it, and a refused written status
leaves disks wiped with no record of them. A change that adds a field to the
wipe result is therefore the one exception to
[rolling the endpoint before the sites](../operations/boot-endpoint.md#a-rollout-to-another-image).
Roll it out in this order and run no wipe until the last step is done: the CRDs
(`DeviceDiskWipe` and `BootWindow`), the coordinator, the sites, then the boot
endpoint with the installer it serves. Between the sites and the endpoint,
wipes and installs fail when the window opens, before anything reaches a
server, because the endpoint refuses a window from a site that expects another
installer than it serves.

## Device power operations

`DevicePowerOperation` follows [Adding an operation
kind](#adding-an-operation-kind). The coordinator admits it in every mode, and
only the manager's customer power request creates it, under
`--physical-customer-lifecycle`. The kind is governed by the creator webhook,
standalone's creator policy and each coordinator's access, and a test requires
every operation kind to be governed.

| Piece | Contract |
| --- | --- |
| Inputs | `action` is `On`, `ForceOff`, `ForceRestart` or `PowerCycle`. A staff operation requires `expectedSystemUUID`, in lowercase canonical form, and its reason is the envelope's `serviceRequest.reason`. A provider operation omits `expectedSystemUUID` and requires `machineGeneration`. CEL enforces both. |
| Names and rows | Staff names are generated. The provider row uses `<allocation>-power-<Machine generation>`, so its allocation name is at most 200 characters. Rows: the Fleet provider for Metal, with `allocationRef`, from holder `Allocation`, queued; staff, with `serviceRequest`, from holder `None`. |
| Admission checks | `SystemUUIDMismatch` compares `expectedSystemUUID` with the recorded UUID. `DiscoveryNotCurrent` requires the inventory read to come from the current BMC endpoint, within twice the discovery interval, and to include the recorded system. `ResetTypeNotOffered` refuses when discovery observed the system's reset actions and they lack this one (`internal/custody/power.go`); otherwise admission goes ahead and the worker checks the live BMC (`internal/site/powerwork/power.go`). Only a pass that read the system's reset actions, even an empty list, marks them observed. `SystemUUIDNotRecorded` refuses a staff request for a Device with no recorded UUID. A provider operation refused `DiscoveryNotCurrent` waits in `Pending` for up to twice the discovery interval, then ends `Failed`. A staff operation fails at once. |
| Snapshot | `resetTypes`, the power actions the system offered; `systemID`; and `resetTypesObservedAt`. |
| Replacement | A newer pending provider operation for the same allocation replaces an older one. It never replaces another kind's operation, and staff requests replace nothing. |
| Evidence | `requestSentAt`, `power.before`, `power.after` and `resetEvidence`, typed and decoded strictly, at most 1 KiB, and required for `Succeeded`. A success must prove itself: both reads, `power.after` in the requested state (`Off` for `ForceOff`, `On` otherwise), a sent command unless `power.before` already showed that state, and for a restart or power cycle, a sent command and `resetEvidence`. Anything less ends `Failed` with `InvalidEvidence`. Evidence is in `status.evidence`. |
| Roles | The **device power operator** inherits the viewer and creates only `DevicePowerOperation`, and does not read MachineAllocations. The **device power requester** is the Fleet provider for Metal's role. |

### The power worker

| Piece | Contract |
| --- | --- |
| Before the command | The framework checks the credential, the pin and the System's identity. The worker then checks the expected system UUID (`SystemUUIDMismatch`, raised only for a swap after the framework's check) and that the BMC still offers the action (`ResetTypeNotOffered`). It reads the power state once: a transition state refuses with `PowerStateNotSettled`, and a restart or power cycle of a server that is off refuses with `NotPoweredOn`. Each refusal sends nothing and ends `Failed`. |
| Late and repeated starts | A power operation no site process began runs at any time before its deadline, and ends `Stale` with nothing sent after it. One a site process began, found by a later process with no journal, is never sent again: it ends `Failed` (`StepFailed`). See [the begun record](#the-begun-record). |
| Already in the requested state | `On` of a server that is on and `ForceOff` of one that is off send nothing and succeed, with no `requestSentAt`. |
| The one reset | One journaled step. Its payload records when the command was sent, the power state read before it, and the BMC's `LastResetTime` as the baseline. A response refusing the command is an error. A lost response is not: the worker watches for the effect, and a resumed worker reads the payload instead of the server and never sends a second reset. |
| Success | `On` and `ForceOff`: the requested state appears within three minutes of the command. A restart or power cycle: the BMC's `LastResetTime` moves past the baseline, or the worker sees the server off, and then on again. `resetEvidence` records which. When the BMC reported no reset time before the command, only seeing the server off proves a restart. |
| Not proven | A reset whose effect does not appear in time, a BMC that refused the command, and a BMC that starts reporting another system after the command all end `Failed`. |
| Registration | Redfish sites and the simulator register the worker as `DevicePowerOperation`. The local VM has no BMC and no power worker, so it refuses a power operation as an unsupported kind, with nothing sent. |

The lab BMC records `LastResetTime` and adds faults for a withheld request, a
hidden reset time and an identity swap, as [the Redfish
lab](../operations/redfish-lab.md) describes.

### Customer power

| Piece | Contract |
| --- | --- |
| Request | The Metal provider asks the allocator for the Machine's power. `powerState` `On` is the action `On`, and `Off` is `ForceOff`. `powerState` has no default: unset means Fleet does not manage the Machine's power, and no operation is created whatever the server's state, so a freshly installed server that boots on is never forced off. The operation is named from the allocation and the Machine generation, so a refused one is not created again until the generation changes. |
| When it is due | When `powerState` differs from the Machine's observed power, or when this allocation's request for another action has not run yet, so a newer request replaces it. A Machine generation runs at most one power operation, so power that drifts after it succeeded is not corrected until the generation changes. Observed power must be `On` or `Off`; power not yet observed, or `Unknown`, asks for nothing. |
| Observed power | The manager's power projector is the only writer of `Machine.status.power`. It reports the newer of discovery's power state and the state custody's last succeeded power operation proved, a tie going to the operation. When any other operation finished at or after discovery's read, power is `Unknown` until discovery reads it again. |
| Simulator | The simulator's fixture discovery reports each server's power and offers every action. A restart is proven only by the server's reset time moving to the command. A test-only fault makes a server ignore resets, so a power operation ends `Failed`. |
| Not yet verified | No run on a physical site has verified the request. The synthetic staging provider does not make it: it accepts only Machines whose power is unset or `Off`, and the harness runners do not change power. No multi-plane phase creates a power operation, because fixture discovery there reports every server off and records no reset types. |

## Commissioning

`DeviceCommissioning`, `DeviceCommissioningPlan` and
`DeviceCommissioningPlanApproval` are served with the other kinds. The simulator,
local VM and Redfish workers run commissioning, and staff create a request with
`hack/commissioning-request`. No packaged production site registers a
commissioning worker. Every mode's coordinator role can read the kinds, which a
test pins, because the coordinator lists every registered kind.

- **Plans.** `DeviceCommissioningPlan` has an immutable spec with a creator, a
  non-empty Device selector, plans it supersedes and the content the site runs.
  Evidence does not expire: a passed commissioning under the current plan keeps
  capacity `Prepared` and `Healthy` until the plan changes, the Device identity
  changes or a newer commissioning fails. Burn-in runs 1 minute to 24 hours, and
  an `HTTPSBootBurnIn` 1 minute to 30 minutes. An approval's name is the plan's
  name and a suffix derived from the plan's UID, and its spec names the plan's
  generation and the digest of its whole spec. A commissioning names the plan the
  same way plus the approval's name, which pins the plan incarnation. The creator
  webhook governs all three.
- **Qualification.** A stored, non-deleting plan is eligible without a second
  person or approval object. An authorized operator must still create an exact,
  Device-bound request. The approval-name field pins the plan lifetime, not a
  reviewer. Delete or supersede the plan to retire it. Retirement is not
  cancellation: a request already past the coordinator's plan check may still be
  admitted once after plan deletion or supersession. See the [upgrade
  checklist](../../config/README.md#commissioning-the-synthetic-devices).
- **Current plan.** The qualified plans whose selector matches the Device's
  labels, minus those another of them supersedes. One left is the current plan.
  None left with none matching is `NoCurrentPlan`. More than one, or none left
  because the matching plans supersede each other, is `PlanAmbiguous`. A
  supersession reaches only Devices the superseding plan selects, and revoking it
  restores the old plan. `supersedes` names plans, so a plan re-created under a
  superseded name stays superseded.
- **Admission.** One staff row, from `None`. The kind refuses a Device that is not
  `Active`, one without a `primary` interface MAC (`BootInterfaceUnknown`), a plan
  that is missing, re-created or not qualified (`PlanNotQualified`), a copied
  content, generation or digest that differs from the plan (`PlanMismatch`), and a
  plan that is not the Device's current plan (`PlanNotCurrent`). Before any of
  these it refuses a plan that names the removed `RunningHostSSH` burn-in method
  (`BurnInMethodRemoved`); the CRDs refuse a new one. The deadline is the plan's
  burn-in duration plus one hour. The snapshot adds the Device's serial number
  and, once discovery has read the system with the recorded UUID, its Redfish
  `systemID`, so a site finds the server without an enrollment.
- **Results.** A proven verdict ends `Succeeded` with result `Passed` or `Failed`
  in its evidence. Every result must record the serial number, system UUID and
  BMC key the admission snapshot holds, so no verdict is about another server. A
  `Passed` result must also record hardware that meets the plan, every firmware
  baseline at its version, and a passed burn-in at least as long as the plan's. A
  `Failed` result must name the phase and what failed. Other evidence proves
  nothing, and the operation ends `Failed` with `InvalidEvidence`. Evidence is
  limited to 16 KiB.
- **A failed commissioning takes the server out of the pool.** Capacity follows
  the Device's latest finished commissioning, whatever its phase. One that was
  admitted and ended `Failed` may have left the server booted into burn-in, so
  `Prepared` is `False` with reason `CommissioningFailed` until a newer
  commissioning passes. A request refused at admission sent nothing and changes
  nothing, and neither does an admitted commissioning a site ends as
  `UnsupportedKind` with no evidence, because that is the site reporting it runs
  no worker for the kind.

### HTTPS boot burn-in

A plan that names `HTTPSBootBurnIn` needs no approval, no `burnin-target` label
and no `NetworkBoot` offer: the request pins the plan by its UID, and the server
boots as a staff install's does. Admission refuses a duration that is not whole
seconds from 1 to 30 minutes (`BurnInDurationUnsupported`). The deadline is 45
minutes plus the duration. A `Passed` result must also record the plan's image,
the admitted system UUID as the image read it, the report's source as the boot's
source, at least one pass over the plan's cores and a quarter of its memory, a run
at least the plan's duration by the endpoint's clock, the boot override restored
and the server off. A `Failed` burn-in must fail the commissioning in its `BurnIn`
phase, name a code that is a finding about the hardware, and record the same
image, source, system UUID, restored override and power off. Anything else is
`InvalidEvidence`. These are consistency checks over fields the site writes: they
catch a worker bug, and a compromised site can still record a pass. An unknown
outcome ends the operation `Failed`. [HTTPS burn-in
commissioning](../operations/https-burnin.md) has the worker and the outcomes.

### The commissioning workers

The Redfish worker is tested against a TLS BMC stub, and the multi-plane Redfish
site runs it against the lab emulator.

- **Preflight.** It reads the system's identity, processors, memory, storage,
  network interfaces and firmware inventory with GETs only. A serial number or
  system UUID other than the snapshot's is refused with `DeviceIdentityMismatch`
  before anything is sent. A hardware or firmware mismatch with the plan is a
  `Failed` result with nothing sent. The passing evidence is stored before burn-in
  sends anything, and a resumed worker reuses it.
- **Reading.** Every member of each collection is read, following
  `Members@odata.nextLink`. A collection that reaches 1,024 members or 64 pages,
  or a Storage controller set that links 1,024 drives, fails the inspection rather
  than being read in part. Each GET is bounded by the client's per-request timeout
  (30 seconds for a pinned client), and the whole inspection by the deadline.
  Firmware matches by `Id`, and by `Name` only when exactly one entry has it. Only
  `Warning` or `Critical` health is unhealthy. Drives come from `Storage`, or from
  `SimpleStorage` when `Storage` yields none, and a drive linked twice counts
  once. An `Absent` or `Disabled` memory module does not count. Strings the BMC
  supplies are cut to 128 bytes.
- **Burn-in.** The site serves one burn-in image, and a plan that names another
  digest is refused before anything is sent. The worker powers the server off,
  arms a one-time network boot, powers it on once, and waits for exactly one
  result receipt. Burn-in starts when the boot server finished delivering the
  image, not at power-on, and ends at the last time a worker saw the console
  without the receipt, never after the image reported. A worker stores that time
  at least every 30 seconds, and exactly when it sees the receipt appear, so a
  restart can shorten the recorded burn-in but never lengthen it. A burn-in
  shorter than the plan's duration is a `Failed` result. The boot server and the
  worker share the site's clock.

The local VM worker compares the hardware the site enrolls for the Device with the
plan, then runs a real burn-in on a scratch disk, timed the same way. A site that
boots its guest directly, with no boot server, refuses commissioning. The
simulator worker inspects the hardware and firmware its enrollment records, and
its burn-in sends nothing and takes no time: it journals one step named
`simulated-burnin` and records the plan's duration, so its evidence is synthetic.

## Allocation and release

### MachineAllocation

A `MachineAllocation` holds the allocation's private facts. It lives in the
provider project, only the Metal provider writes it, and it holds no secrets.
Staff roles may read it. The [MachineAllocation
record](../enhancements/machine-lifecycle/README.md#machineallocation-record)
describes its purpose.

- **Spec (immutable).** The consumer as a typed reference, the Machine by
  namespace and name, the capacity, the Device by name, the accepted class,
  provider offering and profile pinned by generation and spec digest, the CPU and
  memory, the hardware snapshot, the admission authority, an optional quota claim,
  a copy of the capacity's `CleaningPolicy` with its name, generation and digest,
  the boot interface and the target disks. An `allocationOnly` allocation pins no
  boot interface and no target disks.
- **Labels.** `fleet.datumapis.com/machine-uid`, `consumer-uid` and `device-uid`
  record the incarnations the allocation was made for.
- **Status.** A phase, `Active`, `Releasing` or `Released`, the latest wipe, and
  the `Reclaimed` condition when the provider reclaimed the server.
- **Name.** `alloc-` and the first 16 hex characters of the SHA-256 of
  `<consumer UID>/<Machine UID>`, so a retried create collides with the first and
  equal Machine UIDs in two consumer projects never share an allocation.

### Consumers

An allocation names its consumer with `consumerRef`, a typed reference of API
group, kind and name in the shape of Milo's quota consumer reference.

| Consumer | `consumerRef` | Served by |
| --- | --- | --- |
| Milo project | `{apiGroup: resourcemanager.miloapis.com, kind: Project, name: consumer-a}` | The managed and multi-plane modes, through project discovery |
| Standalone namespace | `{apiGroup: "", kind: Namespace, name: fleet-project-a}` | The standalone mode, where each namespace stands in for a project |

The allocator and the API refuse any other kind, and the allocator refuses it
before it reserves quota or looks for capacity. A published MachineClass names its
source the same way: `source: {publisherRef: {apiGroup, kind, name},
machineOfferingRef: {name}}`. A claim allocates through a published class only
when its `publisherRef` resolves to the provider incarnation that published it.

One tenancy interface resolves a reference to the consumer's current incarnation,
its UID, and the client of its API. The allocator, release, quota claims, the
Machine power projector, staging and the runners reach a consumer only through it.
The managed mode resolves a project through the engaged project runtimes, so a
project that is not engaged is unavailable, never assumed gone. Only a Milo
project has quota, and a quota claim is never made in a project recreated under
the same name.

### Allocation, installation and release

`internal/allocation` writes in this order: the quota claim, then the
MachineAllocation (create only), then the custody claim (a conditional update). A
retry finds the same allocation by its name.

- **A lost race.** An allocation whose Device another holder took, and which never
  held it, is deleted, and the allocator selects again.
- **Lost custody.** An `Active` allocation that no longer holds its Device is not
  repaired. The allocator returns `ErrCustodyLost`, the Machine reports `Pending`
  with reason `CustodyLost`, and an operator resolves it. A Device an `Active` or
  `Releasing` allocation still names is never offered, even when custody reads
  free.
- **Installation.** See [Installation](#installation).
- **Release.** The allocation's holder moves to `Release` with all six gates open.
  Access closes at once, because no mode provisions it. Network and Address close
  when every interface claim the allocation recorded is gone, because the network
  owner keeps a claim until it detached the port; see [Network
  attachment](../operations/network-attachment.md). Operations closes when no
  installation of the allocation is active or unended. Cleaning creates a
  `DeviceWipe`, step 1. A wipe that ended `Failed` or `Cancelled`, which does
  not prove a clean disk, gets a new step. After three such wipes, not counting
  `PlanMismatch` refusals, the release stops with `ErrWipeFailed` and the gate
  stays open. A release stops after 16 steps in all. Quota deletes the claim and observes it
  gone.
- **Done.** Custody returns the Device to `None` only when no gate or operation
  remains. Then the allocation becomes `Released`.
- **Boot claims wait for a confirmed withdrawal.** An operation that failed after
  it was admitted, without proof that nothing ran, keeps its boot address and boot
  NIC claims until a later operation on the Device succeeds, which proves every
  earlier DHCP reservation withdrawn.

`internal/milo` creates the quota claim, a Milo `ResourceClaim` named
`fleet-machine-` and the same 16 hex characters, in the Machine's namespace.
Release deletes it and waits until it is gone. It is named from the Machine, so a
Machine deleted before its allocation existed releases its claim by that name. No
mode in this repository has Milo quota. `internal/delivery` builds each assignment
from custody's active operation and the operation spec exactly as admitted,
delivers it once the admission is copied to status, and accepts results by fence.

### Capacity Location

- `MachineCapacity.spec.locationRef` names the Location the server is in, by the
  same name a Machine puts in `spec.locationRef`. The provider sets, changes and
  clears it.
- A new allocation selects only capacity whose Location matches the Machine's.
  Capacity with no Location is never selected. There is no default Location.
- When no server in the Machine's Location can serve it, the Machine stays
  `Pending` with reason `InsufficientCapacity`, and the message names the
  Location.
- The reason is `AwaitingDelivery` instead when the Machine's consumer holds a
  reservation, in the offering's pool and the Machine's Location, on capacity that
  is not yet on sale, no Device attached or not `Enabled`, and expected to provide
  the requested profile: its `expectedMachineProfileRef` names it, or, with none
  declared on attached capacity, its inspected hardware matches. The allocator
  answers it from the capacity spec and live evidence after it finds no candidate,
  never from a condition, and it makes nothing a candidate.
- A bound allocation keeps its server when the capacity's Location changes or is
  cleared. A capacity change wakes the consumers' Machines, so a pending Machine
  is retried when a server moves into its Location.

### Reserved capacity and allocation-only binding

- **Reservation.** `MachineCapacity.spec.reservedFor` is a typed consumer
  reference, `{apiGroup, kind, name}`. The provider sets and clears it. The
  allocator offers reserved capacity only to the consumer it names, and offers a
  consumer its own reserved capacity before shared capacity. A reserved-only
  offering offers only the consumer's own reserved capacity. The registration
  webhook admits a reservation change on registered capacity, `Enabled` or
  `Disabled`.
- **A change before the claim.** An allocation that has selected capacity reads it
  again before it claims custody, and is withdrawn if the capacity is now reserved
  for another consumer, or, for an allocation-only allocation or one made through a
  reserved-only offering, no longer reserved for its own consumer.
- **A change after the claim.** By default a reservation written after the claim
  leaves the server with the allocation that holds it, and takes effect when that
  allocation is released. Release does not change the reservation.
  `reservationReleasePolicy` (`Retain`, the default, or `Reclaim`) changes this for
  an allocation made through a reserved-only offering; see [Reclaim on reservation
  removal](#reclaim-on-reservation-removal).
- **The last reservation cleared.** A Machine that is not yet bound reports
  `Accepted` false with reason `AccessNotGranted`, before and after the publisher
  removes the class from its project, not `MachineClassPending`. The Machine is not
  deleted.
- **Allocation-only binding.** The allocator can be told which Devices have no boot
  or install inputs. It binds such a Device only through a reservation, never as
  shared capacity, and marks the allocation `allocationOnly`. Fleet refuses to
  install on that allocation, to power it, to attach its interfaces and to wipe it,
  so binding admits no operation. The allocation pins an empty drive manifest, so a
  drive the cleaning policy does not cover does not block the binding. The Machine
  reports `Bound` true and `Ready` false with reason `AllocationOnly`.
- **Release without a wipe.** An allocation-only allocation goes through the same
  gated release. Its `Cleaning` gate closes with no wipe when nothing ran on the
  server: the allocation records no boot claim, wipe or attached interface, and no
  installation, power operation or wipe under its authority was ever admitted.
- **A refused release.** If an operation was admitted under the allocation, nothing
  can clean the server, because the allocation pins no boot interface. The release
  is refused before anything changes: the allocation stays `Active`, custody keeps
  naming it, the quota and the Machine's finalizer stay, and the deleting Machine
  reports `Ready` false with reason `ReleaseUnproven`. Staff resolve the server.
- **Synthetic staging.** The manager's allocator treats every Device the synthetic
  site does not enroll as allocation-only, bound only after a provider reserves its
  capacity for the project.

The proof reads operation records, not custody. Custody admits staff power and
commissioning only while a Device has no holder, so staff cannot run one on a bound
server. An operation whose record was deleted is not seen. See [Points for a
person](#points-for-a-person).

#### Reclaim on reservation removal

Only synthetic staging runs the reclaimer.

- **Rule.** An `Active` allocation marked `reservedOnly`, whose capacity's
  `reservedFor` no longer names the allocation's consumer and whose
  `reservationReleasePolicy` is `Reclaim`, is released. Nothing is released under
  `Retain`, while the reservation still names the consumer, or for an allocation
  not made through a reserved-only offering. The provider can change the policy in
  the same update that clears or moves the reservation, and it is still read once
  the reservation is gone. A reservation moved to another project releases the
  first project's allocation, and the server then goes to the new project's
  Machines through the ordinary allocator.
- **Reclaimer.** One controller in the manager, under its leader lease, evaluates
  the rule. It watches the provider project's MachineAllocations, MachineCapacity
  spec changes and DeviceCustody, retries an unfinished release with backoff, and
  reads only those provider objects, through to the API server, so nothing a
  consumer writes can cause or block a reclaim.
- **Release.** It records the condition `Reclaimed` (`True`, reason
  `ReservationReleased`) on the allocation, then runs the same release as a deleted
  Machine. A refused allocation-only release leaves the allocation `Active` with
  `Reclaimed` `False`, reason `ReleaseUnproven`. A reclaimed allocation-only server
  is not wiped: once released it is Available again with whatever its disks hold.
- **Put back in time.** If the reservation names the consumer again, or the policy
  returns to `Retain`, before the allocation reached `Releasing`, the next
  evaluation removes the condition and the allocation keeps the server. Once
  `Releasing`, the release finishes whatever the reservation says, because custody
  release is one-way.
- **The customer's Machine.** Fleet does not delete it or write anything in the
  customer project except the Machine status it already owns and the quota claim
  release. The Machine reports `Bound` and `Ready` `False` with reason
  `ReclaimedByProvider`, phase `Pending` and no allocated hardware. The released
  allocation is terminal, so the Machine is never bound again, even if the server
  is reserved for its project again. Deleting the Machine then completes at once.

### Machine deletion and protection

The finalizer `fleet.datumapis.com/machine-protection` holds a Machine until its
server, quota claim and network attachments are released. The manager adds it
before it allocates (the creator webhooks also add it on create where installed)
and removes it once the release has finished. Deleting a Machine is how a customer
gives a server back. This is verified by tests against a real API server, not
against a running Milo.

**Only the manager removes the finalizer.** The consumer and claimant roles hold
`update` and `patch` on Machines, so RBAC cannot stop a removal. Admission does,
matching the username as RBAC would:

| Mode | Guard | Admitted remover |
| --- | --- | --- |
| Production Milo root (`config/milo`) | The Machine protection webhook, `config/components/machine-protection-admission`, served by `fleet-registration` at `/validate-machine-protection`. Only updates that remove the finalizer are routed, fail-closed. | The username in `fleet-registration`'s `--machine-power-writer` flag, the manager's Milo identity. Unset, every removal is refused. |
| Plain clusters (`config/overlays/management-plane`) | The ValidatingAdmissionPolicy `fleet-machine-finalizer-protection` | The manager's service account |
| Synthetic Milo root and multi-plane local Milo | None | Anyone who can update the Machine. The release below still runs. |

Update, every kind of patch, apply, and a change made while the Machine is being
deleted are all refused, whether or not a finalizer of the caller's own takes its
place. A status write cannot change finalizers. Finalizers other than Fleet's stay
the caller's to add and remove. A Machine that never got the finalizer deletes at
once. Staff have no exemption: to take the finalizer off by hand, someone who
administers the root must first remove the guard.

**A Machine that is gone is released anyway.** If a Machine disappears while it
still holds something, the manager runs the release a deleted Machine gets.

- It starts only when a read that bypasses the cache says the Machine of that name
  is missing, or has another UID. Any other answer releases nothing, including a
  project that does not serve Machines, is not engaged, is deleted, or was
  recreated under the same name.
- It is woken by the Machine's delete event, by the consumer project engaging, and
  by the provider project's allocation and custody events, which a starting manager
  lists once. There is no periodic re-sync.
- What cannot be shown clean stays held: an allocation-only allocation with an
  admitted operation, a wipe that does not succeed, or missing custody.
- A quota claim with no allocation is released only on the Machine's delete event.

## Capacity status

The capacity projector derives `Prepared`, `Healthy`, `Available`, `Delivered` and
the hardware of every MachineCapacity, and nothing else writes them.

- **Where it runs.** The coordinator loop runs it after each pass, with the
  projector's own identity: the `fleet.datumapis.com-capacity-projector` role in
  Milo, a `fleet-capacity-projector` ServiceAccount in standalone, the
  `--synthetic-projector-client-cert-dir` client certificate in synthetic staging,
  and a `projector` token in the multi-plane run. The Metal controller role does
  not hold `machinecapacities.updateStatus`.
- **The allocator does not read conditions.** It asks the projector to evaluate
  each candidate from live inputs (`Offer`), matches the profile against the
  hardware that evaluation returns, and pins that hardware on the allocation.
  Custody still decides: the allocator reads each candidate's Device and custody
  first and evaluates only identified, visibly free capacity. One pass lists the
  provider project's Devices, plans and commissionings once. A capacity whose reads
  or evaluation fail is skipped; the error is returned only when nothing is offered.
- **Grants.** Every identity that evaluates capacity lists Devices across the
  provider project, because a duplicate in any namespace withdraws an offer.
- **Inputs.** The Device and its lifecycle, custody for the same Device UID, the
  Device's current plan, its latest succeeded commissioning for the same Device UID,
  discovery currency by the admission rule, the cleaning policy resolver, and
  whether another Device in the namespace shares an identity alias anywhere in the
  provider project. Registration admission checks the other provider projects when
  capacity is registered and enabled; the projector does not read across projects.
- **Device pin and hardware ID.** Registered capacity counts its Device only while
  the Device's UID is the one registration recorded; capacity behind a Device
  recreated under the same name is not `Prepared` (`DeviceReplaced`). A Device
  without a hardware ID never backs capacity (`DeviceUnidentified`), and the
  allocator makes the same check.
- **Plan pin.** `Prepared` needs the latest commissioning's evidence to name the
  current plan's name, generation, digest and approval name. The approval name is
  derived from the plan's UID, so evidence under a plan recreated with the same name
  and content proves nothing (`PlanChanged`).
- **Cleaning policy.** The projector takes a resolver that returns a digest,
  `ErrUnresolved`, or another error, which makes `Available` `Unknown`. The allocator
  re-reads the policy before pinning its exact content.
- **Standalone and multi-plane.** A `commission` phase runs before `allocate`. In
  standalone, a plan author and an operator ServiceAccount commission a fixture
  Device that carries a `fleet.datumapis.com/hardware-model` label the plan selects,
  and the smoke checks that the provider cannot write capacity status and that the
  author cannot approve. In the multi-plane runs the plan author writes the plan,
  another identity approves it, the operator commissions the Device, and the phase
  waits until the projector offers the capacity. The plan requires the fixture
  profile's hardware and a one-minute burn-in of the site image, and in Redfish mode
  also the lab's firmware inventory; the local VM reports no firmware.

### Delivered

The projector also writes `Delivered` on every capacity, from its spec, its
DeviceClaim and the Devices recorded at that claim. A candidate Device is
identified, not `Retired` and not being deleted. It is staff information: nothing
allocates, counts supply or tells a consumer anything from it. The coordinator loop
recomputes it from the records, so a restart reproduces it.

| Status | Reason | Meaning |
| --- | --- | --- |
| `True` | `Attached` | A Device is attached to the capacity. |
| `True` | `SlotContested` | A Device is attached, and other candidate Devices are also recorded at the slot. The message names them. |
| `False` | `AwaitingDelivery` | No candidate Device is recorded at the slot. |
| `False` | `Arrived` | Exactly one candidate is recorded, its model (and manufacturer, when the claim names one) matches the claim case-insensitively, and it is not attached. |
| `False` | `Mismatch` | The one candidate has another model or manufacturer, or more than one candidate is recorded. The message names them. |
| `Unknown` | `SlotMissing` | The capacity names no DeviceClaim. |
| `Unknown` | `DeviceClaimMissing` | The DeviceClaim does not exist. |
| `Unknown` | `InventoryUnreadable` | The Devices or the claim could not be read. |

## Modes and identities

| Mode | Where the coordinator runs | Site | Fixture discovery writer | Status |
| --- | --- | --- | --- | --- |
| Standalone smoke | A Deployment | The simulator | The simulator site | Verified by `task standalone:test`. The phases run as the Metal provider, with the coordinator's and release controller's tokens. |
| Synthetic staging | `fleet-manager`, under its leader lease | The simulator | The manager | Flag handling unit tested. No run exercises it. |
| Multi-plane, local VM and Redfish | A workstation process for the run (`hack/multiplane/coordinator.sh`) | The cell, over Karmada | A separate discovery identity on the workstation | Verified by both runs. |

- **Synthetic staging.** The manager runs the coordinator loop and fixture
  discovery, because the staging site has no API credential. The coordinator and the
  release controller each sign in to Milo with their own client certificate, set by
  `--synthetic-coordinator-client-cert-dir` and
  `--synthetic-release-client-cert-dir`, with `--synthetic-site-enrollment-file` and
  `--synthetic-device-namespace` naming the site's enrollment and the Device
  namespace. The overlay mounts environment-supplied cert-manager Secrets and a
  `fleet-synthetic-site-enrollment` ConfigMap holding a synthetic placeholder that an
  environment replaces; see the [deployment guide](../../config/README.md). An empty
  enrollment (`{}`) leaves the synthetic site serving no Device. One process acts as
  the coordinator, the Metal provider and the release controller with three
  credentials; that is the synthetic seam, not production separation.
- **Multi-plane.** The provider project gets the inventory and custody CRDs and one
  token per component. The lab BMC serves TLS with a key generated per run, and each
  Device's credential carries that key's digest as its pin. Real BMC discovery is
  not part of the run. One lab BMC serves both targets with one key, and custody
  refuses a key that two active Devices record, so only target A is a Device.
  Target B stays enrolled at the site, with its own credential, to prove isolation.

Every mode uses three identities, one per component, so there is one writer per
surface and the creator rule can tell the callers apart:

| Identity | Writes |
| --- | --- |
| The custody coordinator | Custody and operation status. The only custody writer. |
| The Metal provider | MachineAllocations and DeviceInstallations |
| The release controller | DeviceWipes |

An operation's creator is the identity a `SelfSubjectReview` reports. Each Device
has its own BMC credential Secret, named from the Device (`bmc-` and 20 hex digits
of the Device's SHA-256), bound to it by the discovery contract and its approved
pin. No handoff field names a Secret, and the API refuses a handoff that names one.
The site's identity can get Secrets in the credential namespace and cannot list or
watch them.

## Machine power

The manager's `PowerProjector` is the only writer of `Machine.status.power`. It
reports the power state discovery last observed, joined with custody's last
succeeded power operation (see [Customer power](#customer-power)). A Machine with no
active allocation has no power. The harness runners call the same projection. In
the manager, custody, allocation and Device events in the provider project wake the
consumer's Machines.

Admission keeps power to that one writer. RBAC alone cannot: Milo authorizes a
status write with the Machine's `update` and `patch` permissions, which the consumer
and claimant roles hold, and the manager's other status writers share the
projector's identity.

| Mode | Guard | Writer |
| --- | --- | --- |
| Production Milo root (`config/milo`) | The Machine power webhook, served by `fleet-registration` at `/validate-machine-power`. Only status writes that change `status.power` are routed, fail-closed. | The username in `fleet-registration`'s `--machine-power-writer` flag: the manager's Milo identity. Unset, every power change is refused, so set it before a power projector runs against this root. The same flag names the only remover of the [Machine protection finalizer](#machine-deletion-and-protection). |
| Standalone (`config/standalone`) | A ValidatingAdmissionPolicy on `machines/status` | The smoke runner's service account |
| Synthetic Milo root and multi-plane local Milo | None. Neither runs `fleet-registration`, and Milo ignores policies stored in a project. RBAC grants Machine status only to the manager, but the consumer roles' `update` permission still reaches it. | See [Points for a person](#points-for-a-person) |

| Identity | Machine status | Power |
| --- | --- | --- |
| The manager: the power projector, the staging handler and the requested-hardware projector | All fields | The only writer, once the flag names it |
| The standalone smoke runner | Its fixture Machine | The only writer in standalone |
| Milo consumer and claimant roles | All fields, through `update` and `patch` | Refused |
| The Metal provider and allocator, the release controller, the custody coordinator, discovery, the inventory and operation roles, Karmada and federation | None | None |

Within the manager, the staging handler, the requested-hardware projector and the
runners carry power forward unchanged; admission cannot tell them apart from the
projector. A render check over every root in `config` fails if any other Kubernetes
role gains Machine status writes, or any other Milo role gains a Machine status,
update or patch permission.

## Failure scenarios

Both multi-plane runs, local VM and Redfish, run the failure acceptance tests end to
end. The [coverage
inventory](../../test/acceptance/coverage.md#device-custody-and-operations) maps each
test to its phase, and the [multi-plane
phases](../operations/multiplane.md#acceptance-phases) describe each one.

| Scenario | How the run produces it |
| --- | --- |
| Importing sends nothing | Checked before any allocation: no operation, assignment, journal entry or BMC effect |
| Staff access | A staff token in the provider project reads custody, and is forbidden everything else |
| Contention | Custody names the one MachineAllocation, the winner's |
| Tenant isolation | The losing consumer's project has no Device API, and an installation for its unheld allocation is refused before delivery |
| Deadline | The coordinator restarts with a short installation deadline, and a lab-only boot hook withholds every boot while it is armed, so the installer is never served |
| Machine deleted mid-install | The customer deletes the Machine; release holds the Device and waits for the installation |
| Pin mismatch | The Redfish probe connects with another key's digest and reaches no request |

A worker stopped at its deadline closes its boot admission, so the server cannot
fetch the installer after the operation ended, and the local VM wipe powers a running
guest off first, so it can settle an installation stopped at its deadline. Only the
deadline scenario sets the shorter deadline, and only the local multi-plane site's
Flux source configures the boot hook, which no production root may reference; tests
fail if one does. The `custody-crd-rules` phase of both runs installs only the
custody CRDs into the provider project, requires the project API to refuse 14
forbidden writes, eleven of them to the commissioning kinds, and removes them. That
proves a Milo project API enforces the CRD rules, which envtest cannot show.

## Points for a person

These need a decision before the work that depends on them.

- **What proves an allocation-only server was never touched.** Release checks the
  operations created under the allocation's authority. An operation whose record was
  deleted is not seen, and an installation or wipe created with the provider's or the
  release controller's identity, outside the allocator, is refused only at release,
  after it ran. Recording the custody fence at the claim, or an allocation-only check
  at custody admission, would close these at the cost of new custody rules.
- **Who may see which customer holds a server.** The provider UI lists
  MachineAllocations to show the Machine bound to each capacity. No staff role grants
  that list today, so the column reads unknown for staff without it.
- **Who approves commissioning plans.** No independent review is required. Plan
  writes and operation creation remain separate permissions.
- **Machine status writes by consumers in Milo.** Milo's authorizer, with
  subresource authorization off, checks a status write against `update` and `patch`,
  which the consumer and claimant roles hold. The power webhook refuses their power
  changes, but they can still write every other Machine status field. Closing it
  needs subresource authorization enabled in Milo, the Machine ProtectedResource to
  declare its status subresource, and the controller role alone to hold
  `machines/status.update` and `.patch`.
- **The creator and power guards in synthetic staging and the multi-plane local
  Milo.** Neither runs `fleet-registration`, so neither has the creator or power
  webhook. A forged `spec.creator` is not refused in the multi-plane run, and the run
  does not prove the webhook. A person decides whether the run must install it.
- **Synthetic staging setup.** Before the manager runs in an environment, a person
  creates the three client-certificate identities for the coordinator, the release
  controller and the projector, grants the manager's identity the Metal provider and
  discovery roles on the provider project (not on one namespace, because evaluating
  capacity lists Devices in every namespace), makes sure each Device and capacity
  exists, supplies the site's enrollment, and verifies a fresh allocation and release
  after rollout. The commands are in [the staging
  setup](../../config/README.md#moving-from-the-secret-backed-staging). No run in this
  repository exercises synthetic staging.
- **Bootstrap payload delivery.** Only isolated tests deliver bootstrap data to
  federated network-boot workers. See [OS images and bootstrap
  data](machine-images.md).

## Adding an operation kind

A new kind plugs into four seams and needs no change to the coordinator. The
test-only kinds in `internal/custody/testkinds_test.go` use every seam. Copy them.

1. **Register the kind.** Add a `custody.Kind` to the registry with its
   GroupVersionKind, constructors and an `Items` adapter, and:
   - a digest of its exact inputs (`custody.SpecDigest` covers the whole spec);
   - its naming rule: `DeterministicName` with a `Name` function for provider and
     release kinds, or `GeneratedName` for staff kinds. A row can override it;
   - its `Deadline`, or `DeadlineFor` to derive it from the operation's inputs, and
     `Effectful` if it can reach the server;
   - `Supersedes`, if a newer pending operation of the same kind and authority should
     cancel an older one. It never cancels another kind's operation;
   - `Check` for kind-specific admission checks. They run after the shared
     preconditions, before the custody update, and return a named refusal. A check
     sees the Device object the snapshot records, `Admission.Now` and
     `Admission.DiscoveryInterval`, and the coordinator reads the Device again before
     the update and decides again if it changed. A refusal that can clear by itself
     sets `Wait`, the most a queue row's operation waits for it in `Pending`;
   - `Reasons`, every refusal reason the kind raises, each marked as raised by the
     coordinator, the worker or both. The registry refuses a malformed, shared or
     duplicate name or a missing source, and an undeclared reason is recorded as
     `UndeclaredReason`;
   - `SnapshotExtra`, for up to 16 camelCase fields of at most 256 bytes each that the
     kind adds to the snapshot. The worker sees what admission saw.

   Embed `OperationEnvelope` inline in the spec, and use `OperationStatus` as the
   status. Add the CRD with the same envelope, the immutable-spec rule and the phase
   rule, plus a ProtectedResource and roles, and add the kind to the creator
   webhook's governed kinds, standalone's creator policy and each coordinator's
   access.
2. **Add its rows.** Add one `custody.Rule` per row of the operations table: the
   creator class, the authority type, the holders it admits from, and whether it
   queues. Staff rows never queue. To admit a new service principal, add its class to
   the coordinator's principal configuration. Never hard-code an identity.
3. **Implement its site worker.** Implement `site.Kind`: `Check` runs after the
   framework's checks and must not change the server. `Run` performs every effect
   through `Work.Step` with a `site.Step`, with a bounded `Payload` and an `Observe`
   that reads the server and that payload to show whether the step took effect, for a
   resumed worker or a lost response. Mark a step `Idempotent` only if sending it twice
   is harmless. Implement `site.Recoverer` if the kind must not run a second time once
   a site process began it. Return the typed evidence. The framework owns the fence,
   journal, credential lookup, TLS pin and identity checks, deadline and result
   delivery. A Redfish kind reads its connection from `Work.Connection` as a
   `*site.RedfishConnection`. Register the worker in the site's `Runner.Kinds` under the
   kind's name. See `internal/site/redfishwork`.
4. **Define its evidence.** Set `Evidence` to `custody.StrictEvidence` over a typed,
   bounded Go struct. Its validator sees the evidence of every phase, so it checks
   only what holds for all of them. Set `EvidenceRequired` if a success without
   evidence proves nothing, and `ProvesSuccess`, with `custody.TypedProof`, to require
   what only a success must prove. A success it rejects ends `Failed` with
   `InvalidEvidence`. Unknown fields, oversized evidence and trailing data are
   rejected. Evidence never carries a credential or a raw BMC response.

Test the kind with the shared harness in `internal/custody`: register it beside the
defaults, and run its refusals, admission and results against a real API server.

## Tests

`task test:envtest` runs the tests below with the race detector against a real API
server. The site tests run with `go test -race ./internal/site/...`, and the smoke
with `task standalone:test`.

| Area | Tests |
| --- | --- |
| Admission, holder transitions, ordering, replacement, results, deadlines | `TestAdmissionPreconditions`, `TestLifecycle`, `TestRowsAndReplacement`, `TestConcurrency`, `TestWriteOrderCrashRecovery` |
| Kind seams, declared reasons, CEL rules and the CRD contract | `TestExtensionSeams`, `TestRegistryValidatesDeclaredReasons`, `TestCRDRules`, `TestCRDContract` |
| Creator recording and roles | `TestCreatorAgainstAPIServer`, `TestStandaloneCreatorPolicyAgainstAPIServer`, `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets` |
| Power control plane, customer power and the worker | `TestPowerOperations`, `TestPowerChecks`, `TestCustomerPower`, `go test ./internal/site/powerwork` |
| Site framework: fences, journal, pin and identity mismatches, deadlines, the begun record | `TestStoreRefusesOlderFences`, `TestTwoWorkersOnOneDevice`, `TestPinMismatchSendsNothing`, `TestAWorkerStopsAtItsDeadline`, `TestTheBegunRecordIsConfirmedBeforeTheFirstEffect`, `go test ./internal/coordination -run 'Begun|Record|Drain|Lease|EarlierSite'` |
| Install and wipe workers, the local VM site | `TestInstallationRunsBothPhasesWithOneOnEach`, `TestAnInterruptedWorkerResumesWithoutASecondOn`, `TestInstallThenWipe` |
| Allocation, release, reservation, reclaim and custody loss | `TestAllocateInstallReleaseReuse`, `TestConcurrentAllocatorsOneWinner`, `TestReservedCapacityGoesOnlyToItsProject`, `TestReclaimingOnAMoveGivesTheServerToTheNewProject`, `TestCustodyLostUnderAnActiveAllocationStaysHeld` |
| Capacity projection and commissioning evidence | `TestCapacityProjection`, `TestOnlyEvidenceOffersCapacity`, `TestAFailedCommissioningTakesTheServerOutOfThePool`, `TestHTTPSBurnInEvidence` |
| Federation | `TestAssignmentRoundTrip`, `TestReflectionIsRejectedUnlessItIsThisCellsObservation` |
| Where the component ships, and the manager's synthetic flags | `TestComponentRoots`, `TestSyntheticFlagsRequireAndScopeStaging` |
| The standalone smoke: contention, install, a simulator restart, reinstall, release with a wipe, reuse, and the role checks that keep one writer per kind | `task standalone:test` |
