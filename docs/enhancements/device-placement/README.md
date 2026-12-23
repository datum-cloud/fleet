---
status: provisional
stage: alpha
---

# Device placement

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [Moving a server](#moving-a-server)
  - [Hardware on order](#hardware-on-order)
  - [Resource relationships](#resource-relationships)
- [Design details](#design-details)
  - [API design](#api-design)
    - [DeviceBinding](#devicebinding)
    - [DeviceMove](#devicemove)
    - [Device](#device)
    - [MachineCapacity](#machinecapacity)
    - [Status contract](#status-contract)
  - [Authorization](#authorization)
  - [What a move changes downstream](#what-a-move-changes-downstream)
  - [Capacity and allocation integration](#capacity-and-allocation-integration)
  - [Planned hardware](#planned-hardware)
  - [Inventory source integration](#inventory-source-integration)
  - [Converting from device claims](#converting-from-device-claims)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

A `Device` records one piece of hardware for its whole life, from the day it is
ordered until it is retired. Its location is kept beside it, in a
`DeviceBinding` named after the Device: one binding per Device, holding where
the Device was last seen and the evidence for it. A move or a correction is an
update to that one binding. A planned move is a `DeviceMove`, a separate record
that names the Device and its target placement and reports when the binding
reaches the target.

`MachineCapacity` is named after its Device, so a reservation stays with the
server when it moves within its location. A move makes the server unsellable
until it is commissioned again at its new placement. Hardware on order is a
Device in a new `Planned` lifecycle, with no identity until it arrives.

This replaces `DeviceClaim`, the Device's claim reference and its reported
placement, and the slot-anchored design of
[planned capacity](../planned-capacity/README.md). Existing records are
converted in place, so every Device keeps its identity, commissioning, custody
and credentials. Nothing in this enhancement is implemented.

## Motivation

Servers move. A rack is rebuilt, a row is reassigned to GPUs, or a server goes
to a site that needs it more. Staff plan each move before it happens and want
the plan visible beside the rack it affects. Throughout, the server is the
same hardware with the same history.

The current model cannot represent this. A `DeviceClaim`'s placement is
immutable and a Device's `claimRef` is immutable, so a Device is tied to one
slot for its whole life. Moving a server means recording a new Device, which
loses its identity, its commissioning, its custody history, the BMC credential
bound to it, and its reservation. `Device.spec.reportedPlacement` corrects the
record of where a Device is but cannot express a plan. Planned capacity named
capacity after the claim, so a reservation belongs to a slot, not to the
server in it.

### Goals

- Keep one Device for a piece of hardware across every move.
- Give every Device at most one current location, held in one record, so a
  change is one atomic write and a reader needs one read.
- Keep the Device's own spec free of location.
- Let planners plan a move, see it in the rack view, and cancel it, without
  changing where the Device is recorded.
- Keep a reservation on its server through a move within the server's
  location, and never sell a moved server before it is checked again.
- Keep the customer-facing behavior of planned capacity: staff reserve a
  server before it arrives, and the customer's Machine waits for it.
- Convert existing records without recreating any Device or touching any
  allocation.

### Non-goals

This enhancement excludes automatic move detection, scheduling or tracking
the physical work of a move, moving a server that a customer Machine holds,
and billing for reserved or undelivered machines. It does not change how a
placed server is commissioned, offered, or allocated, beyond requiring
commissioning again after a move.

## Proposal

Staff see each rack's current devices and, beside them, the positions planned
for devices moving in. A Device's detail page shows where it is, the evidence
for it, and its open plan. Planning, recording a location, and cancelling a
plan are record changes: none of them powers, boots, or touches any hardware.

### User stories

- A site operator plans the move of six servers to a new GPU row, sees the
  target positions in the rack view, and completes each move as it is done.
- A site operator finds a server in a rack other than the recorded one and
  corrects its location, citing the ticket that says so.
- A site operator corrects a location entered by mistake by entering the
  right one.
- A capacity planner orders eight servers for a customer's project and
  reserves them. The customer requests them, and each Machine binds once its
  server arrives and passes the normal checks.
- A capacity planner moves a reserved, unallocated server to another rack in
  the same location. Its reservation stays with it, and it is sold again once
  it is commissioned at the new rack.

### Moving a server

A planner creates a DeviceMove for the Device with its target placement and,
optionally, the cables it will use there. The rack view shows the target
positions as planned. Where the Device is recorded does not change.

After the server is moved, a site operator completes the move in the portal.
That updates the Device's binding to the target placement, with an observation
time, a reason, and a reference to the evidence such as a ticket. The
DeviceMove reports `Completed`. Staff record or correct a location without a
plan by updating the binding directly. A planner cancels a plan by deleting
the DeviceMove.

A wrong location is corrected by entering the right one. The binding holds the
latest record; the audit log and completed moves hold the history.

A move makes the server's capacity unsellable until it is commissioned again,
because its cabling and network path may have changed. A server that a
customer Machine holds is not moved. If its location is changed anyway, the
Machine keeps the server and is not changed, the server is flagged, and it
cannot be sold again until that Machine releases it and it is commissioned
again.

### Hardware on order

A planner records a server on order as a Device in the `Planned` lifecycle,
with its expected model, and opens a DeviceMove to the slot it will occupy.
Staff register capacity for the Device and reserve it for a project. The
project sees the machine type, and its Machines wait with reason
`AwaitingDelivery`.

When the server arrives, a site operator records its identity on the Device,
which becomes `Active`, and completes the move, which creates its binding. The
server is discovered, commissioned and enabled as today, and the waiting
Machine binds it. The reservation is on the same capacity throughout.

### Resource relationships

Solid arrows are references in a spec. The dashed arrow from capacity to
location is the placement check.

![MachineCapacity and DeviceBinding are named after their Device; a DeviceMove plans the binding's next placement](diagrams/resources.svg)

### Notes, constraints, and caveats

The APIs are provisional. The placement scopes and their rules are those of
`DeviceClaim` today. Fleet cannot observe rack positions itself, so a binding
is a person's or an inventory source's record of what was seen; independent
evidence is an [implementation decision](#implementation-decisions). The
conversion from claims is a one-time step in the upgrade, not a compatibility
path: nothing reads a claim after it.

### Risks and mitigations

- **Two current locations:** A binding is [named after its Device](#devicebinding),
  so a Device has at most one, and every change is one compare-and-swap.
- **A moved server is sold on stale cabling:** A move [ends its commissioning](#what-a-move-changes-downstream),
  and network attachment and boot refuse a Device whose binding changed since
  it was last commissioned.
- **An operation runs at two sites:** A Device's [site changes](#what-a-move-changes-downstream)
  only while custody has no operation in flight.
- **A wrong or forged location moves a server:** Writing bindings is a
  [separate permission](#authorization), and a change under an allocation
  [never moves the Machine](#capacity-and-allocation-integration).
- **A placeholder becomes the wrong machine:** A planned Device is never
  delivered until BMC discovery [matches its identity](#planned-hardware).
- **Losing what Fleet knows about each server:** The [conversion](#converting-from-device-claims)
  keeps every Device, so commissioning, custody, credentials and system UUIDs
  are kept.

Inventory, capacity registration, network, delivery and staff portal
maintainers must review the downstream rules and the conversion before
implementation.

## Design details

### API design

References are names in the same namespace. No spec holds an object UID.
`DeviceBinding` and `DeviceMove` carry an owner reference to their Device, so
they are deleted with it and never pass to a later Device of the same name.
Identifiers, names, and timestamps in the examples are synthetic.

#### DeviceBinding

Site operators and the inventory source own it. It has no status.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceBinding
metadata:
  # Must equal spec.deviceRef.name, so a Device has at most one binding. A
  # move or a correction updates this record; it is never replaced.
  name: d3h8w1nz6r
  namespace: default
  ownerReferences:
    - {apiVersion: fleet.datumapis.com/v1alpha1, kind: Device, name: d3h8w1nz6r, uid: <Device UID>}
spec:
  # Required and immutable.
  deviceRef: {name: d3h8w1nz6r}

  # Required. Where the Device was seen, in today's placement scopes:
  # Facility takes facilityRef; RackMembership, RackUnits and ZeroU take
  # rackRef; only RackUnits takes position and height, and it needs face.
  # fullDepth is new and optional; unset falls back to the model's shape.
  # Admission checks a RackUnits height against the Device's model.
  placement:
    scope: RackUnits
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front

  # Required evidence for the current placement. Every change of placement
  # replaces all three. observedAt is recorded, not used for ordering.
  observedAt: "2027-02-11T15:58:00Z"
  reason: Moved during the row rebuild
  reference: ticket-4411
```

- The binding's `metadata.generation` is its location revision. Readers that
  need to know whether a Device moved compare generations, never times.
- A binding that knows only the rack uses `RackMembership`. A storage room,
  loading dock, or vendor repair uses `Facility` scope on a facility record.
- No binding means the location is unknown. Deleting a binding is allowed and
  fails closed: nothing that needs a location proceeds.
- Network, power, and passive equipment have bindings the same way as servers.

#### DeviceMove

Planners own the spec. The move controller owns the status. Nothing depends on
a move for safety: it is a plan and a history record.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceMove
metadata:
  name: m5t8c2kq9w                # a random ID
  namespace: default
  ownerReferences:
    - {apiVersion: fleet.datumapis.com/v1alpha1, kind: Device, name: d3h8w1nz6r, uid: <Device UID>}
spec:
  # Required and immutable.
  deviceRef: {name: d3h8w1nz6r}

  # Required and immutable: where the Device is going, in the same scopes as
  # a binding. A different target is a new move.
  target:
    scope: RackUnits
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front

  # The cables planned at the target, shown as planned connections. Cables
  # stay Cable records; this lists them.
  cableRefs:
    - {name: c4p9v2hq7m}

  # Optional, shown to staff.
  purpose: Move to the GPU row

status:
  observedGeneration: 1
  # Pending until the Device's binding is at the target, then Completed.
  # Completed is terminal. Deleting a pending move cancels it.
  phase: Completed
  # The binding generation that completed the move.
  completedBindingGeneration: 7
  conditions:
    - type: Overlaps
      status: "False"
      reason: NoOverlap
```

- Admission refuses a second pending move for the same Device, and a move
  whose target is where the Device already is. The first check can race; two
  pending moves are harmless and are reported.
- Completing a move in the portal is one write: the binding's placement
  becomes the target, with the operator's evidence. The move controller then
  marks the move `Completed`.
- Completed moves are kept as history. Whether they are pruned is an
  [implementation decision](#implementation-decisions).

#### Device

The Device loses `claimRef` and `reportedPlacement` and gains the `Planned`
lifecycle. Its spec holds no location.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: Device
metadata:
  name: d3h8w1nz6r
  namespace: default
spec:
  # Changeable while Planned, so a planner can correct the order. Set once
  # after that, as today.
  deviceTypeRef: {name: gpu-chassis-a}

  # Planned is new. Planned moves only to Active, or the Device is deleted.
  # Active, Decommissioning and Retired keep today's rules.
  lifecycle: Planned

  # Optional, Planned only: the serial the vendor gave before delivery.
  expectedSerial: SYNTH-0001

  # Absent while Planned. Set in the same write that moves the Device to
  # Active, with today's identity rules. A planned Device records no BMC
  # endpoint and no interfaces.
  identity: null
```

These existing rules change for planned Devices:

- The identity is required unless the Device is `Planned`, and forbidden while
  it is.
- A planned Device can be deleted. The deletion policy still refuses deleting
  any other Device that is not retired.
- `deviceTypeRef` can change while the Device is `Planned`.
- The registration scan that refuses new registrations while a capacity names
  a Device without identity ignores planned Devices.

The UUID completer is unchanged: it adds a missing system UUID to an active
Device, as today.

#### MachineCapacity

Staff own the spec through the registration rules. The capacity controllers
own the status.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineCapacity
metadata:
  # New capacity is named after its Device. Capacity converted from the claim
  # model keeps its name. Either way admission refuses a capacity for a Device
  # another capacity names, and two new ones collide on the name.
  name: d3h8w1nz6r
  namespace: default
  labels:
    fleet.datumapis.com/capacity-pool: gpu-reserved
spec:
  # Required and immutable. spec.deviceClaimRef is removed.
  deviceRef: {name: d3h8w1nz6r}

  # Required while the Device is Planned: what staff expect it to satisfy.
  expectedMachineProfileRef: {name: gpu-large}
  # Optional, staff only, as in planned capacity.
  expectedDelivery: 2027-03-01

  # Unchanged. Changeable while Disabled, which is how a server moved to
  # another location is placed there.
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
      reason: LocationUnknown
```

#### Status contract

Conditions use the [machine lifecycle status contract](../machine-lifecycle/README.md#status-contract).
An absent condition means unknown, and no reader infers a location or
readiness from absence.

- **DeviceMove:** `phase` is `Pending` until the Device's binding placement
  equals the target, then `Completed`. `Overlaps=True` with
  `RackUnitsOverlap` when the target overlaps another Device's binding or
  another pending move; the message names the other record. It is shown to
  staff and blocks nothing.
- **MachineCapacity:** `Delivered=False` with `AwaitingDelivery` while the
  Device is `Planned`, or with `IdentityUnconfirmed` until BMC discovery
  reports the identity matched. `Delivered=True` with `IdentityMatched`
  after that.
- **MachineCapacity:** `Placed=True` with `InLocation` when the Device's
  binding has a rack scope and its rack's facility is in the capacity's
  location. Otherwise `Placed=False` with one of:
  - `LocationUnknown`: the Device has no binding.
  - `NotRacked`: the binding has `Facility` scope.
  - `InOtherLocation`: the binding's facility is in another location; the
    message names both.
  - `MovedWhileAllocated`: the binding changed while an allocation held the
    server.

  `Placed` is `Unknown` when the controller cannot read what it needs.
- **MachineCapacity:** `Prepared` is true only from a commissioning that ran
  at the binding's current generation (see
  [what a move changes](#what-a-move-changes-downstream)). Its reason is
  `MovedSinceCommissioning` otherwise.
- **ServerStatus:** its placement comes from the binding, it gains the
  Device's pending move, and its `Racked` stage means the binding names a
  rack. Its reasons gain `AwaitingDelivery`, `LocationUnknown`,
  `InOtherLocation`, `MovedWhileAllocated` and `MovedSinceCommissioning`.

### Authorization

| Surface | Writer |
| --- | --- |
| Device spec | The inventory source or staff, as today |
| DeviceBinding | Site operators, and the inventory source where it is granted |
| DeviceMove spec | Planners, and the inventory source where it is granted |
| DeviceMove status | The move controller |
| MachineCapacity spec | Staff, through the registration rules |
| MachineCapacity status | The existing capacity controllers |

Writing bindings and writing moves are permissions on different kinds, so
standard RBAC separates who may plan from who may record where a server is.
It holds in every deployment root, including those without the registration
webhook.

Rules that need only the object itself are CRD validation rules, so they hold
without the webhook:

- A binding's name equals `deviceRef`.
- `deviceRef` and a move's `target` are immutable.
- The placement scope rules.
- A planned Device has no identity, BMC endpoint or interfaces.
- Identity is set in the write that moves the Device to `Active`.

Rules that read other objects are in registration admission:

- The model's rack height is checked.
- A second pending move for the same Device is refused.
- A move whose target is the current placement is refused.
- A capacity for a Device another capacity names is refused.

Admission also returns warnings, which kubectl prints and the portal shows
before saving, when a binding change:

- moves a Device whose capacity is enabled or held by an allocation;
- moves a Device to a facility in another location;
- moves a Device to a facility served by another site.

### What a move changes downstream

A binding change is a move whenever the placement changes. Each consumer
reacts as follows.

- **Commissioning.** A commissioning records the binding generation it ran at.
  A capacity is `Prepared` only from a commissioning at the current
  generation, so a moved server is never a candidate until it is commissioned
  again. Staff do not have to remember to disable it, and no controller
  writes the capacity spec.
- **Network attachment and boot.** Both still find a Device's switch ports
  through Cable records. A Cable records no placement, so Fleet cannot tell
  old cabling from new. Both refuse a Device whose binding changed since its
  last commissioning, so a customer network is never attached through cables
  recorded before a move. Staff update the Device's cables as part of the
  move; commissioning at the new placement exercises them.
- **Site routing.** Delivery routes a Device to the site that serves its
  binding's facility. An operation already admitted stays with the site that
  admitted it until it ends. A new operation uses the new site. A Device
  with no binding is served by no site, so no new operation reaches it.
- **Rack views.** Current bindings are drawn as occupied, and pending moves'
  targets as planned. A Device with no binding is listed as unplaced.

### Capacity and allocation integration

A capacity is supply, an allocation candidate, or eligible to leave
`Disabled` only when `Delivered`, `Placed` and `Prepared` are all true. A
planned Device's capacity stays `Disabled`, as planned capacity does today.

The allocator reads the Device's binding itself at commit time, instead of
trusting `Placed` in status. It records the binding's name and generation in
the allocation. `MovedWhileAllocated` is reported while an allocation holds
the capacity and the binding's generation differs from the recorded one. It
compares two records, so it survives a restart and needs no clock. The
allocation and its Machine are not changed. When the allocation is released,
`Placed` is assessed normally again, and `Prepared` requires commissioning at
the new placement.

A move within the location keeps the reservation. A move to another location
reports `InOtherLocation`. Staff change the capacity's `locationRef` while it
is `Disabled`, as today, and decide whether its reservation still applies
there.

### Planned hardware

| Case | Outcome |
| --- | --- |
| Arrival | A site operator records the identity, which moves the Device to `Active`, and completes its move. Delivered becomes true when BMC discovery matches the identity. |
| Identity mistyped | Until BMC discovery reports a match, the capacity is not delivered. The planned Device's identity can be corrected only while discovery has never matched it and its capacity is `Disabled`; after the first match it is immutable. |
| Different model delivered | A planner corrects `deviceTypeRef` while the Device is `Planned`, or leaves it planned. A server that does not satisfy the machine type is not allocated to the waiting Machine. |
| Installed elsewhere | The operator records the binding where it was installed. The move stays pending until a planner deletes it. |
| An existing server fills the order | Staff delete the planned Device's capacity and the planned Device, and reserve the existing Device's capacity. A reservation never passes between Devices without a person. |
| Order cancelled | Staff delete the planned Device's capacity, then the planned Device. |
| Late delivery | Nothing changes automatically. |
| Reservation cleared before delivery | As in planned capacity: the project's waiting Machines report that access is not granted and are not deleted. |

### Inventory source integration

The deploying repository decides how far an inventory source is trusted, by
which kinds it may write:

- **Source of record for location.** The source may write bindings. A
  location in the source becomes the Device's binding, and a location change
  in the source is a move, with the same downstream effects as one made by
  staff.
- **Advisory.** The source may write moves only. A location in the source that
  differs from the binding becomes a pending DeviceMove for staff to complete.
  The source names each move it creates from the Device and target, so
  repeated imports find it rather than create another.

In both modes, a device the source marks as planned or staged with no
reviewed serial becomes a planned Device with a pending move to its slot. A
source never writes the identity of a planned Device; a site operator records
it on arrival. Where the NetBox provider is the source, its writes follow its
existing ownership rules.

### Converting from device claims

The upgrade runs a one-time conversion with Fleet's controllers stopped. It
creates and updates records only; no step powers, boots, wipes, or releases a
server, and no allocation changes.

1. For each Device, create its binding from its reported placement, or from
   its claim's placement when it has no report. The evidence is the report's,
   or reason `Converted from claim` with the claim's name as the reference. A
   reported position that is not a whole number becomes `RackMembership`.
2. For each claim with no Device, create a planned Device with the claim's
   model and expected serial, and a pending move to the claim's placement.
   Planned capacity on that claim gains the new Device as its `deviceRef`.
3. Copy each claim's cables to a pending move only where the claim had a
   planned Device.
4. Record each capacity's current binding generation on its allocation, and
   mark each capacity's latest commissioning as run at that generation, so
   converted servers stay prepared.
5. Delete the claims. Install the release that removes the claim kind and the
   two Device fields.

Devices keep their names and UIDs, so commissioning, custody, BMC
credentials, reset budgets and system UUIDs are kept. Capacity keeps its name.
The conversion saves every claim before it deletes them, for rollback.

### Implementation decisions

Before this enhancement becomes implementable, record these decisions in the
repository:

- **Independent evidence:** Decide whether a move between sites needs BMC
  discovery through the new site before the capacity is placed, in addition
  to the binding.
- **Inventory source mode:** Decide which mode each deployment uses. The
  conversion does not depend on it.
- **History retention:** Decide whether completed moves are kept for the
  Device's life or pruned after a period.
- **Commissioning at a generation:** Decide how commissioning records the
  binding generation, and whether a move of non-server equipment invalidates
  the commissioning of servers cabled to it.
- **Names:** `DeviceBinding` and `DeviceMove` are used here. Binding also
  describes a Machine binding its server elsewhere in Fleet.

### Acceptance tests

Run the [acceptance inventory](acceptance-tests.md) against a real API server
with the registration webhook, the capacity and move controllers, network
attachment and delivery. It covers concurrent location writes, moves under an
allocation and across sites, commissioning after a move, planned hardware
through to allocation, and the conversion. These tests are required and have
not been implemented.

## Production readiness review questionnaire

These controls and tests are proposed, not implemented. Reviewers must approve
this questionnaire before the enhancement becomes implementable.

### Feature enablement and rollback

#### How do operators enable or disable the feature in a live cluster?

Stop Fleet's controllers, run the conversion, install the release, and start
the controllers. There is no switch that runs both models.

#### Does enabling the feature change any default behavior?

A Device can change location without being recorded again. A moved server is
not sold until it is commissioned again. Planned capacity is recorded as a
planned Device. Servers that did not move stay prepared and on sale.

#### Can operators disable the feature after enabling it?

Yes, by stopping the controllers, installing the previous release, and
restoring the saved claims. Locations changed after the upgrade are lost, and
moved servers keep the claim of their original slot.

#### What happens if operators reenable the feature after rollback?

Run the conversion again. It is idempotent: it skips Devices that already
have a binding.

#### Are there tests for feature enablement and disablement?

Not yet. Test the conversion on a copy of production-shaped synthetic
records, with allocations, adopted machines and planned capacity, and the
rollback from it.

### Rollout, upgrade and rollback planning

#### How can a rollout or rollback fail? Can it impact running workloads?

A conversion that stops partway leaves some Devices without a binding. They
are unplaced and fail closed, and running the conversion again completes it.
A missed reader of the claim fails to place a server, which keeps it unsold.
No step affects a running machine.

#### What specific metrics should inform a rollback?

Devices without a binding after the conversion, capacity with `Placed=False`
or `Prepared=False` that was on sale before, and registration refusals.

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

Yes. It removes `DeviceClaim`, `Device.spec.claimRef`,
`Device.spec.reportedPlacement`, and `MachineCapacity.spec.deviceClaimRef`.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count bindings, pending and completed moves, planned Devices, and capacity by
`Delivered`, `Placed` and `Prepared` reason.

#### How can a consumer tell whether the feature works for its instance?

A customer sees no change. A Machine waiting for planned hardware reports
`AwaitingDelivery`, as today.

#### What service-level objectives are reasonable?

No baseline exists. A completed move should report `Completed` within a
minute. "At most one location per Device" holds by construction and has no
error budget.

#### Which service-level indicators show service health?

Devices without a binding, pending moves older than a set age, overlaps,
capacity reporting `MovedWhileAllocated`, and move controller reconciliation
errors.

#### Which useful metrics are missing?

All proposed metrics await implementation.

### Dependencies

#### Does the feature depend on specific services?

- **The inventory API:** Bindings and moves cannot be written while it is
  down. Recorded locations are unaffected.
- **The registration webhook:** Cross-object checks and warnings need it.
  Single-object rules hold without it.
- **The move controller:** While it is down, moves stay `Pending`. Nothing
  else depends on it.
- **An inventory source:** Optional.

### Scalability

#### Does the feature add API calls?

One binding write per move or correction, one DeviceMove per plan, and one
status write per completed move. Readers get a Device's location by name.

#### Does the feature introduce API types?

Two: `DeviceBinding` and `DeviceMove`. It removes `DeviceClaim`.

#### Does the feature add cloud-provider calls?

No.

#### Does the feature increase existing object sizes or counts?

Bindings replace claims one for one. Moves add one record per planned move,
kept until pruned.

#### Does the feature increase latency for operations with existing objectives?

No. Allocation reads the binding by name where it read the claim.

#### Does the feature significantly increase component resource usage?

No.

#### Can the feature exhaust node resources?

No.

### Troubleshooting

#### How does the feature react when an API server becomes unavailable?

No location or plan is written. Recorded locations remain, and the controllers
converge when the server returns.

#### What other failure modes should operators investigate?

- **A Device with no binding:** Its location was never recorded or was
  deleted. Record it.
- **A pending move that never completes:** The binding was set to another
  placement. Complete it at the right target or delete it.
- **`MovedWhileAllocated`:** A server's location changed under an allocation.
  Decide with the customer before releasing it.
- **`MovedSinceCommissioning`:** Commission the server at its new placement.
- **`InOtherLocation`:** Change the capacity's location while disabled and
  review its reservation.

#### How should operators investigate missed service-level objectives?

Check the move controller's leader and reconciliation errors.

## Implementation history

- 2026-12-23: Proposed, to replace device claims and the slot-anchored design
  of planned capacity.
- 2026-12-23: Revised after adversarial and usability review. The current
  location moved from many confirmed bindings, ordered by observation time,
  to one binding per Device; plans moved to `DeviceMove`; moves end
  commissioning; site routing waits for in-flight operations; re-import was
  replaced by an in-place conversion.

## Drawbacks

Every reader of the claim changes in one release, in the API, the
controllers, network attachment, delivery, and the staff portal. A move
always costs a commissioning run. History of locations is in the audit log
and completed moves, not in the binding. A Device's location is a second
record to read, though one read by the same name. A one-time conversion has
to be written, tested, and run.

## Alternatives

- **Keep the claim and let a Device change its claim:** A smaller change, but
  the reservation stays with the slot and is entered again after every move.
- **Location fields on the Device's spec:** One read and one record, but it
  mixes a fact about where the hardware is with the hardware's own record,
  and one permission covers both.
- **A current and a planned placement on the Device:** Two answers to where a
  Device is, and every reader must choose between them.
- **Location derived in the Device's status:** It needs a controller to order
  confirmations and adds a second writer to status Fleet trusts for identity.
- **Many bindings per Device, the latest confirmation active:** The first
  version of this proposal. One current location could not be guaranteed by
  per-object compare-and-swap, ties and back-dated corrections erased good
  locations, and readers needed a list and a generation check.
- **Plan in the binding's spec and location in its status:** One kind with
  separate permissions, but a person's record in status is lost to restores
  and GitOps, and only one plan exists at a time.
- **Capacity on the binding:** No planned Device is needed, but every move
  would need a new capacity and the reservation would stay with the old slot.
- **A placeholder Device with a fake identity:** No new lifecycle, but a fake
  identity can collide with a real one and could be sold.
- **Re-import every record:** No conversion to write, but every Device would
  be recreated, losing commissioning, custody, credentials and UUIDs, and no
  capacity could be removed while an allocation held it.

## Infrastructure needed

The test environment needs one provider project with the inventory and
capacity APIs, the registration webhook, the capacity and move controllers,
network attachment and delivery against the simulator, two sites, and a
consumer project with a reserved-only offering. Conversion tests need a
synthetic record set in the claim model with allocations, adopted machines,
and planned capacity. No hardware is needed.

Fleet owns the design and implementation in this repository. The deploying
repository owns role bindings, including who may write bindings and moves,
and the inventory source mode.
