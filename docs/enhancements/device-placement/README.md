---
status: provisional
stage: alpha
---

# Device placement

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [Planning and confirming a move](#planning-and-confirming-a-move)
  - [Hardware on order](#hardware-on-order)
  - [Resource relationships](#resource-relationships)
- [Design details](#design-details)
  - [API design](#api-design)
    - [DeviceBinding](#devicebinding)
    - [Device](#device)
    - [MachineCapacity](#machinecapacity)
    - [Status contract](#status-contract)
  - [Placement controller](#placement-controller)
  - [Authorization](#authorization)
  - [Capacity and allocation integration](#capacity-and-allocation-integration)
  - [Planned hardware](#planned-hardware)
  - [Inventory source integration](#inventory-source-integration)
  - [Replacing device claims](#replacing-device-claims)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

A `Device` records one piece of hardware for its whole life, from the day it is
ordered until it is retired. A new `DeviceBinding` places a Device at a
facility, a rack, or a rack position. A binding without a confirmation is a
plan. A binding confirmed by a person, with evidence, records that the Device
was seen there. One controller marks the latest confirmed binding of each
Device active. A Device therefore has at most one current location, any number
of planned ones, and a history of past ones.

`MachineCapacity` is named after its Device, so a reservation stays with the
server when it moves within its location. Hardware on order is a Device in a
new `Planned` lifecycle, whose identity is set once when it arrives. This
replaces `DeviceClaim`, the Device's claim reference and its reported
placement, and the slot-anchored design of
[planned capacity](../planned-capacity/README.md). Nothing in this enhancement
is implemented.

## Motivation

Servers move. A rack is rebuilt, a row is reassigned to GPUs, or a server goes
to a site that needs it more. Staff plan each move before it happens and want
the plan visible beside the rack it affects. Throughout, the server is the
same hardware with the same history.

The current model cannot represent this. A `DeviceClaim`'s placement is
immutable, and a Device's `claimRef` is immutable, so a Device is tied to one
slot for its whole life. Moving a server means recording a new Device. That
loses its identity, its commissioning, its custody history, the BMC credential
bound to it, and its reservation. `Device.spec.reportedPlacement` corrects the
record of where a Device is but cannot express a plan. Planned capacity named
capacity after the claim, so a reservation belongs to a slot, not to the server
in it.

### Goals

- Keep one Device for a piece of hardware across every move.
- Let staff plan a Device's next location, see the plan in the rack view, and
  cancel it, without changing the Device.
- Record a Device's location as an observation with evidence, and derive the
  current location from those observations.
- Guarantee at most one current location per Device, and treat an uncertain
  location as unknown.
- Keep a reservation on its server through a move within the server's
  location.
- Keep the customer-facing behavior of planned capacity: staff reserve a
  server before it arrives, and the customer's Machine waits for it.

### Non-goals

This enhancement excludes automatic move detection, scheduling or tracking
the physical work of a move, moving a server that a customer Machine holds,
and billing for reserved or undelivered machines. It does not change how a
placed server is commissioned, offered, or allocated.

## Proposal

Staff see each rack's current devices and, beside them, the positions planned
for devices moving in. A Device's detail page shows where it is, where it is
going, and where it has been. Planning, confirming, and cancelling are
record changes: none of them powers, boots, or touches any hardware.

### User stories

- A site operator plans the move of six servers to a new GPU row, sees the
  target positions in the rack view, and confirms each server as it is moved.
- A site operator finds a server in a rack other than the recorded one and
  records where it is, citing the ticket that says so.
- A capacity planner reserves eight servers on order for a customer's project.
  The customer requests them, and each Machine binds once its server arrives
  and passes the normal checks.
- A capacity planner moves a reserved, unallocated server to another rack in
  the same location, and its reservation stays with it.

### Planning and confirming a move

Staff plan a move by creating a binding for the Device at its new placement.
The rack view shows the target positions as planned. The Device and its
current binding are unchanged.

After the server is moved, staff confirm the binding with an observation time,
a reason, and a reference to the evidence, such as a ticket. The placement
controller ends the Device's previous binding and makes the new one active.

Staff record an unplanned location by creating a binding that is already
confirmed. Staff cancel a plan by deleting its unconfirmed binding. A mistaken
confirmation is corrected by confirming the right binding: the later
confirmation wins, and history is never rewritten.

A server that a customer Machine holds is not moved. If a move is confirmed
anyway, the Machine keeps the server and is not changed, and the server cannot
be sold again until that Machine releases it.

### Hardware on order

Staff record a server on order as a Device in the `Planned` lifecycle with its
expected model, and plan a binding at the slot it will occupy. Staff register
capacity for the Device and reserve it for a project. The project sees the
machine type, and its Machines wait with reason `AwaitingDelivery`.

When the server arrives, staff record its identity on the same Device, which
becomes `Active`, and confirm its binding. The server is commissioned and
enabled as today, and the waiting Machine binds it. The reservation is on the
same capacity throughout.

### Resource relationships

Solid arrows are references in a spec. The dashed arrow from a binding to a
facility shows that a rack-scoped binding is in its rack's facility. The dashed
arrow from capacity to location is the placement check.

![MachineCapacity names a Device; a Device has planned, active and ended bindings, each placing it in a rack or facility](diagrams/resources.svg)

### Notes, constraints, and caveats

The APIs are provisional. The placement scopes and their rules are those of
`DeviceClaim` today, moved unchanged to the binding. Fleet cannot observe rack
positions itself, so a confirmation is a person's attestation; later evidence
sources are [out of scope](#implementation-decisions). Inventory and capacity
are imported and registered again, with no compatibility path.

### Risks and mitigations

- **Two current locations:** [The placement controller](#placement-controller)
  is the only writer of binding status and ends a binding before it activates
  the next, so a Device never has two active bindings.
- **A wrong or forged confirmation moves a server:** Confirming is a
  [separate permission](#authorization), its time cannot be in the future, and
  a confirmation under an allocation [never moves the Machine](#capacity-and-allocation-integration).
- **A placeholder becomes the wrong machine:** A planned Device's identity is
  [set once](#device), by staff, and an existing server is never merged into a
  planned one.
- **An unbuilt server is sold:** A planned Device's capacity is [never supply](#capacity-and-allocation-integration).
- **A reader still uses the claim:** Every claim reader changes in the same
  release, and [acceptance tests](#acceptance-tests) cover each.

Inventory, capacity registration, and staff portal maintainers must review the
placement controller, the confirmation permission, and the capacity changes
before implementation.

## Design details

### API design

References are names in the same namespace. No spec holds an object UID.
Only the placement controller writes `DeviceBinding` status, and only the
existing capacity controllers write `MachineCapacity` status. Identifiers,
names, and timestamps in the examples are synthetic.

#### DeviceBinding

Planners and staff own the spec. The placement controller owns the status.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceBinding
metadata:
  # A random ID, like every inventory record. A binding is never renamed; a
  # different placement is a new binding.
  name: b7k2m9qx4t
  namespace: default
  labels:
    # Required, and admission refuses a value other than spec.deviceRef.
    # Readers list a Device's bindings by it.
    fleet.datumapis.com/device: d3h8w1nz6r
spec:
  # Required and immutable. A binding places one Device and never another.
  deviceRef: {name: d3h8w1nz6r}

  # Required and immutable. These are today's placement scopes and rules:
  # Facility takes facilityRef; RackMembership, RackUnits and ZeroU take
  # rackRef; only RackUnits takes position and height, and it needs face.
  # Admission checks a RackUnits height against the Device's model.
  placement:
    scope: RackUnits
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front

  # The cables of this installation. A move records its cables again.
  cableRefs:
    - {name: c4p9v2hq7m}

  # Optional. Why the placement is planned, shown to staff.
  reason: Move to the GPU row

  # Optional; set once, then immutable. Without it the binding is a plan.
  # With it, a person attests that the Device was seen at this placement.
  # Admission refuses an observedAt in the future and requires the confirm
  # permission. A mistaken confirmation is corrected by confirming the right
  # binding, never by editing this one.
  confirmation:
    observedAt: "2027-02-11T15:58:00Z"
    reason: Moved during the row rebuild
    reference: ticket-4411

status:
  observedGeneration: 2
  # Planned, Active or Ended. Absent means the controller has not assessed
  # the binding, which readers treat as unknown.
  phase: Active
  activeSince: "2027-02-11T16:05:00Z"
  conditions:
    - type: DeviceResolved
      status: "True"
      reason: DeviceFound
    - type: Conflict
      status: "False"
      reason: NoOverlap
```

A binding that knows only the rack uses `RackMembership` scope. A binding at a
storage room or loading dock uses `Facility` scope. Network, power, and passive
equipment are placed the same way as servers.

An active binding cannot be deleted unless its Device is `Retired`, so a
Device's current location cannot be erased. Planned and ended bindings can be
deleted. Deleting a planned binding cancels the plan; deleting ended bindings
discards history.

#### Device

The Device loses `claimRef` and `reportedPlacement`, gains the `Planned`
lifecycle, and records no location.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: Device
metadata:
  name: d3h8w1nz6r
  namespace: default
spec:
  deviceTypeRef: {name: gpu-chassis-a}

  # Planned is new. Planned moves only to Active, or the Device is deleted.
  # Active, Decommissioning and Retired keep today's rules.
  lifecycle: Planned

  # Empty while Planned. Staff set it once, in the same write that moves the
  # Device to Active, and it is immutable after that, as today. A planned
  # Device records no BMC endpoint and no interfaces.
  identity: {}
```

A planned Device is the only Device that can exist without an identity, apart
from equipment deliberately recorded as unidentified. A planned Device does
not need a binding: hardware can be ordered before its slot is chosen.

#### MachineCapacity

Staff own the spec through the registration rules. The capacity controllers
own the status.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineCapacity
metadata:
  # The Device's name. Because the name is the Device's, one Device backs at
  # most one capacity, without a check that can race.
  name: d3h8w1nz6r
  namespace: default
  labels:
    fleet.datumapis.com/capacity-pool: gpu-reserved
spec:
  # Required and immutable. spec.deviceClaimRef is removed.
  deviceRef: {name: d3h8w1nz6r}

  # Required while the Device is Planned: what staff expect it to satisfy.
  # Once the Device is identified, what it satisfies comes from evidence.
  expectedMachineProfileRef: {name: gpu-large}

  # Unchanged. The capacity is placed only when its Device's active binding
  # is in a facility of this location.
  locationRef: {name: loc-a}
  reservedFor:
    apiGroup: resourcemanager.miloapis.com
    kind: Project
    name: project-a
  allocationPolicy: Disabled
  reclaimPolicy: Retain
  cleaningPolicyRef: {name: ""}

status:
  conditions:
    - type: Delivered
      status: "False"
      reason: AwaitingDelivery
    - type: Placed
      status: "False"
      reason: NoActiveBinding
```

#### Status contract

Conditions use the [machine lifecycle status contract](../machine-lifecycle/README.md#status-contract).
An absent phase or condition means unknown, and no reader infers a location or
readiness from absence.

- **DeviceBinding:** the phase is `Planned` with no confirmation, `Active`
  with the latest confirmation of its Device, and `Ended` when a later
  confirmation of its Device exists. A binding is active for readers only when
  its phase is `Active` and `observedGeneration` equals its generation.
- **DeviceBinding:** `DeviceResolved=False` with `DeviceNotFound` when its
  Device does not exist. Such a binding is never active.
- **DeviceBinding:** `Conflict=True` with `Overlaps` when its rack units
  overlap those of another active or planned binding. The message names the
  other binding. A conflict is shown to staff and blocks nothing.
- **MachineCapacity:** `Delivered=False` with `AwaitingDelivery` while the
  Device is `Planned`, and `Delivered=True` with `Identified` once it has an
  identity.
- **MachineCapacity:** `Placed=True` with `InLocation` when the Device's
  active binding is in a facility of the capacity's location. Otherwise
  `Placed=False` with `NoActiveBinding`, `OutsideLocation`, or
  `MovedWhileAssigned`, or `Unknown` when the controller cannot read what it
  needs.

A Device's current location is its active binding. While no binding is
active, its location is unknown, and nothing that needs a location proceeds.

### Placement controller

The placement controller watches bindings and Devices and writes only binding
status. It computes each Device's phases from the bindings and the Device
alone, so a restart produces the same result.

![Planned bindings become active when confirmed, active bindings end when a later confirmation exists, and planned bindings can be deleted](diagrams/binding-phases.svg)

For each Device, the confirmed binding with the latest `observedAt` should be
active. When that changes, the controller writes the previous active binding
`Ended` first, and only after that write succeeds writes the new one `Active`.
Between the two writes the Device has no active binding. If the controller
stops between them, it resumes from the same records and makes the second
write. Every write is a compare-and-swap on the binding's resource version.

Two confirmations of one Device with the same `observedAt` are a conflict.
Neither is made active, the earlier active binding is ended, and the location
is unknown until staff confirm one of them again. A binding whose Device is
deleted is ended.

Being the only writer is what makes "at most one active binding" hold.
Admission prevents any other identity from writing binding status, and the
controller runs with leader election.

### Authorization

| Surface | Writer |
| --- | --- |
| Device spec | The inventory source or staff |
| DeviceBinding spec, without `confirmation` | Planners, staff, or the inventory source |
| DeviceBinding `confirmation` | Staff holding the confirm permission |
| DeviceBinding status | The placement controller |
| MachineCapacity spec | Staff, through the registration rules |
| MachineCapacity status | The existing capacity controllers |

Confirming is a separate permission from creating bindings. Registration
admission checks it with a subject access review of the caller whenever a
create or update sets `confirmation`, so planners and the people who attest to
moves can hold different roles. The same admission requires the device label to match `deviceRef`,
refuses a future `observedAt`, refuses changes to `deviceRef`, `placement`,
and `confirmation` once set, refuses deleting an active binding of a Device
that is not retired, and checks the model's rack height.

Setting a planned Device's identity is a Device update and needs the existing
inventory editor role. Admission refuses it unless the Device is `Planned` and
the same write moves it to `Active`.

### Capacity and allocation integration

A capacity is supply, an allocation candidate, or eligible to leave
`Disabled` only when `Delivered` and `Placed` are both true. A planned
Device's capacity stays `Disabled`, as planned capacity does today.

`Placed` reads the Device's active binding, the binding's facility (a rack's
facility for rack scopes), and that facility's location. A move within the
location keeps `Placed=True`, so the capacity and its reservation carry on
after staff enable it again.

`MovedWhileAssigned` is reported when an allocation holds the capacity and the
Device's active binding became active after that allocation was committed. It
is computed from the two records, so it survives a restart. The allocation and
its Machine are not changed. When the allocation is released, `Placed` is
assessed normally again. The allocator re-checks `Placed` before it commits an
allocation, as it re-checks the server's other live state.

A move to another location ends in `OutsideLocation`. Staff delete the
capacity, which is refused while an allocation holds it, and register it again
in the new location with a fresh reservation decision.

### Planned hardware

| Case | Outcome |
| --- | --- |
| Different model delivered | Staff correct the Device's model before recording its identity, or leave it planned. A server that does not satisfy the machine type is not allocated to the waiting Machine. |
| Installed somewhere else | Staff confirm a binding where it was installed. The planned binding stays planned until staff delete it. |
| The server is already a Device | When an existing server fills a planned one, staff delete the planned Device's capacity and the planned Device, and reserve the existing Device's capacity. A reservation never passes between Devices without a person. |
| Late delivery | Nothing changes automatically. A reservation is never released because time passed. |
| Reservation cleared before delivery | As in planned capacity: the project's waiting Machines report that access is not granted and are not deleted. |

### Inventory source integration

An inventory source writes Devices and bindings with its own field manager.
Where the NetBox provider is the source:

- A device marked planned or staged with no reviewed serial becomes a planned
  Device and an unconfirmed binding. It gains its identity once a serial is
  recorded.
- A device marked active becomes a Device and a binding at its recorded
  location.
- A location change becomes a new binding. The source never edits or deletes
  a binding it did not create.

Until the [confirmation decision](#implementation-decisions) is made, the
source writes only unconfirmed bindings, and staff confirm them, including at
first import.

### Replacing device claims

- `DeviceClaim` is removed.
- `Device.spec.claimRef` and `Device.spec.reportedPlacement` are removed.
- `MachineCapacity.spec.deviceClaimRef` is removed, and capacity is named
  after its Device.
- Readers of a Device's claim or reported placement read its active binding:
  rack elevations and the staff inventory views, capacity registration, boot
  delivery, server status, boot addressing, and network attachment.
- Inventory is removed and imported again, and capacity is removed and
  registered again. There is no compatibility path, and no record written
  under the claim model is read after the upgrade.

### Implementation decisions

Before this enhancement becomes implementable, record these decisions in the
repository:

- **Confirmation evidence:** Decide whether a staff confirmation alone makes a
  binding active, or whether an active binding later needs independent
  evidence, such as switch neighbor data for the server's ports. Independent
  evidence would be reported as a condition on the binding.
- **Inventory source confirmation:** Decide whether an inventory source may
  confirm bindings. If it may, an import can move a Device. If it may not,
  staff confirm every location the source reports.
- **History retention:** Decide whether ended bindings are kept for the
  Device's life or pruned after a period.
- **Kind name:** `DeviceBinding` is used here. `DevicePlacement` says more
  directly what it is. `DeviceInstallation` is taken by the operating system
  install operation.

### Acceptance tests

Run the [acceptance inventory](acceptance-tests.md) against a real API server
with the registration webhook and the placement and capacity controllers. It
covers concurrent confirmations, controller restarts between writes, the
confirmation permission, planned hardware through to allocation, and moves
under an allocation. These tests are required and have not been implemented.

## Production readiness review questionnaire

These controls and tests are proposed, not implemented. Reviewers must approve
this questionnaire before the enhancement becomes implementable.

### Feature enablement and rollback

#### How do operators enable or disable the feature in a live cluster?

The binding kind, the Device and capacity schema changes, the placement
controller, and the admission rules ship together and replace the claim model.
Operators remove inventory and capacity, upgrade, import inventory again, and
register capacity again. There is no switch that runs both models.

#### Does enabling the feature change any default behavior?

Capacity is named after Devices. A Device can change location without being
recorded again. Planned capacity is recorded as a planned Device. Every server
is unsold until its capacity is registered again and enabled.

#### Can operators disable the feature after enabling it?

Not without removing inventory and capacity again and installing the previous
release. No server is touched either way.

#### What happens if operators reenable the feature after rollback?

The same as a first enablement. Records from the claim model are not read.

#### Are there tests for feature enablement and disablement?

Not yet. Test an import into an empty project, registration of every imported
server, and a full allocation on the result.

### Rollout, upgrade and rollback planning

#### How can a rollout or rollback fail? Can it impact running workloads?

A capacity cannot be removed while an allocation holds it, so the upgrade waits
for every allocation to be released or adopted again. A missed reader of the
claim fails to place a server, which keeps it unsold rather than selling it
wrongly. No step powers, boots, or wipes a server.

#### What specific metrics should inform a rollback?

Devices with an imported binding but no active binding, capacity with
`Placed=Unknown`, and registration refusals after import.

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

Yes. It removes `DeviceClaim`, `Device.spec.claimRef`,
`Device.spec.reportedPlacement`, and `MachineCapacity.spec.deviceClaimRef`.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count bindings by phase, planned Devices, and capacity by `Delivered` and
`Placed` reason.

#### How can a consumer tell whether the feature works for its instance?

A customer sees no change. A Machine waiting for planned hardware reports
`AwaitingDelivery`, as today.

#### What service-level objectives are reasonable?

No baseline exists. A confirmed binding should become active within a minute.
"At most one active binding per Device" is a correctness requirement with no
error budget.

#### Which service-level indicators show service health?

The time from a confirmation to its binding becoming active, the number of
Devices with no active binding, conflicts, and placement controller
reconciliation errors.

#### Which useful metrics are missing?

All proposed metrics await implementation.

### Dependencies

#### Does the feature depend on specific services?

- **The inventory API and registration webhook:** Bindings and confirmations
  cannot be written while either is down. Existing placements are unaffected.
- **The placement controller:** While it is down, new confirmations do not
  take effect and binding status goes stale. Readers treat a binding whose
  status is behind its generation as unknown.
- **An inventory source:** Optional. Without one, staff write Devices and
  bindings.

### Scalability

#### Does the feature add API calls?

One binding write per planned move and one per confirmation, plus the
controller's status writes. Readers list a Device's bindings by label.

#### Does the feature introduce API types?

One: `DeviceBinding`. It removes `DeviceClaim`.

#### Does the feature add cloud-provider calls?

No.

#### Does the feature increase existing object sizes or counts?

Bindings replace claims one for one at import. Each move adds one binding, so
a Device's count grows with its moves until ended bindings are pruned.

#### Does the feature increase latency for operations with existing objectives?

No. Allocation reads the active binding where it read the claim.

#### Does the feature significantly increase component resource usage?

No. The placement controller watches two kinds and keeps one index by Device.

#### Can the feature exhaust node resources?

No.

### Troubleshooting

#### How does the feature react when an API server becomes unavailable?

No binding or status is written. Existing active bindings remain, and the
controller converges from the records when the server returns.

#### What other failure modes should operators investigate?

- **A Device with no active binding:** It has no confirmation, or two
  confirmations share an observation time. Confirm the right binding.
- **A conflict:** Two bindings claim the same rack units. Delete the wrong plan
  or confirm the right placement.
- **`MovedWhileAssigned`:** A server was moved under an allocation. Decide
  with the customer before releasing it.
- **`OutsideLocation`:** A server moved to another location. Register its
  capacity again there.

#### How should operators investigate missed service-level objectives?

Check the placement controller's leader, its reconciliation errors, and
whether the binding's `observedGeneration` is behind its generation.

## Implementation history

- 2026-12-23: Proposed, to replace device claims and the slot-anchored design
  of planned capacity.

## Drawbacks

Every reader of the claim changes in one release, in the API, the
controllers, and the staff portal, and inventory and capacity must be imported
and registered again. A planned Device's identity is set once instead of at
creation. A Device's location is a lookup of its active binding, not a field
on the Device. Clock time orders confirmations, so a wrong past time can hide
a later confirmation until staff confirm again.

## Alternatives

- **Keep the claim and let a Device change its claim:** A smaller change, but
  the reservation stays with the slot and is entered again after every move.
- **A current and a planned placement on the Device:** Two answers to where a
  Device is, and every reader must choose between them.
- **A move record beside one placement on the Device:** It covers moves but
  needs another record for planned hardware, and the current placement is
  written rather than observed.
- **A pointer from the Device to its current binding:** One current location
  holds by construction, but an observation is written into the Device's spec,
  and anyone who can edit a Device can move it.
- **A placement report beside the binding:** It keeps the latest sighting per
  Device, but every report must be matched field by field against the plans,
  and partial reports need their own rules.
- **Capacity on the binding:** No planned Device is needed, but every move
  creates a new capacity and the reservation stays with the old slot.
- **A placeholder Device with a fake identity:** It needs no new lifecycle,
  but a fake identity can collide with a real one and could be sold.

## Infrastructure needed

The test environment needs one provider project with the inventory and
capacity APIs, the registration webhook, the placement and capacity
controllers, and a consumer project with a reserved-only offering. Tests must
restart the placement controller between its two writes and run concurrent
confirmations. No hardware is needed.

Fleet owns the design and implementation in this repository. The deploying
repository owns role bindings, including who holds the confirm permission.
