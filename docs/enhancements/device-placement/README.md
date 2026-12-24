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
  - [Correcting a record](#correcting-a-record)
  - [Hardware on order](#hardware-on-order)
  - [Resource relationships](#resource-relationships)
- [Design details](#design-details)
  - [API design](#api-design)
    - [DevicePlacement](#deviceplacement)
    - [DeviceMove](#devicemove)
    - [Device](#device)
    - [MachineCapacity](#machinecapacity)
    - [Status contract](#status-contract)
  - [Moves and corrections](#moves-and-corrections)
  - [After a move](#after-a-move)
  - [Servers a customer holds](#servers-a-customer-holds)
  - [Capacity and allocation integration](#capacity-and-allocation-integration)
  - [Planned hardware](#planned-hardware)
  - [Authorization](#authorization)
  - [Inventory source integration](#inventory-source-integration)
  - [Reading placements](#reading-placements)
  - [Upgrading from device claims](#upgrading-from-device-claims)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

A `Device` records one piece of hardware for its whole life, from the day it is
ordered until it is retired. Where it is lives beside it, in a
`DevicePlacement` named after the Device: one per Device, holding the current
placement and the evidence for it. A planned move is a `DeviceMove`, which
names the Device, its target, and the cables it will use there.

Completing a move is the only way to record a physical move. It updates the
placement, replaces the Device's cables with the planned ones, and requires a
short placement check before the server is sold again. Any other change to a
placement is a correction of the record: it fixes what Fleet knows and
triggers nothing. A move is refused while a customer Machine holds the
server, unless a person overrides it.

`MachineCapacity` keeps its reservation through a move, and staff can point it
at a substitute or replacement server. Hardware on order is a Device in a new
`Planned` lifecycle. This replaces `DeviceClaim`, the Device's claim reference
and its reported placement, and the slot-anchored design of
[planned capacity](../planned-capacity/README.md). Existing records are
converted by a one-way, two-release upgrade that keeps every Device and
allocation. Nothing in this enhancement is implemented.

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
- Give every Device at most one current placement, held in one record, so a
  change is one atomic write and a reader needs one read.
- Keep the Device's own spec free of location.
- Tell a physical move apart from a correction, and attach every consequence
  of a move to the move alone.
- Never sell a moved server until its new cabling is recorded and it has been
  checked at its new placement.
- Never change what a customer's server does because its record changed.
- Keep a reservation through a move, a substitute, or a replacement.
- Keep the customer-facing behavior of planned capacity.
- Upgrade without recreating any Device or releasing any allocation.

### Non-goals

This enhancement excludes verifying cabling against what the switches observe,
automatic move detection, scheduling or tracking the physical work of a move,
moving a server that a customer Machine holds without an override, and billing
for reserved or undelivered machines.

## Proposal

Staff see each rack's current devices and, beside them, the positions planned
for devices moving in or out. A server's detail page shows where it is, the
evidence for it, its open move, and where it has been. The staff portal and
`datumctl metal` offer the same actions: **Plan move**, **Complete move**,
**Cancel move**, **Correct location**, **Order servers**, and **Mark
arrived**. None of them powers, boots, or wipes a server.

### User stories

- A site operator plans the move of six servers to a new GPU row, with the
  cables each will use, sees the target positions in the rack view, and
  completes each move as it is done.
- A site operator finds a server recorded in the wrong rack and corrects the
  record, citing the ticket that says so. Nothing else changes.
- A capacity planner orders eight servers for a customer's project and
  reserves them. The customer requests them, and each Machine binds once its
  server arrives and passes the normal checks.
- A capacity planner fills one of those orders with a spare that is already
  installed. The reservation moves to the spare in one change.
- A site operator replaces a failed chassis under warranty, and its
  reservation passes to the replacement.

### Moving a server

1. A planner creates a DeviceMove with the target placement and the
   connections the server will use there. The rack view shows the target as
   planned. Nothing else changes.
2. The server is moved.
3. A site operator completes the move with an observation time, a reason and
   a reference to the evidence, such as a ticket. In one action the portal
   records the new placement, naming the move, and replaces the Device's
   Cable records with the planned connections.
4. The server's capacity stops being a candidate until a placement check
   passes at the new placement. The check inspects the hardware and reaches
   the BMC through the site that serves the new facility. It does not run a
   burn-in.
5. The capacity is sold again, with its reservation unchanged.

A planner cancels a move by deleting it while it is pending, or changes its
target while it is pending.

### Correcting a record

A site operator corrects a placement that was recorded wrong by updating the
DevicePlacement without naming a move. A correction says the server was there
all along. It triggers no check, changes no cables, and never affects a
customer Machine. A wrong correction is undone by correcting it back.

Because a correction triggers nothing, recording a physical move as a
correction skips the placement check and the cable replacement. Fleet trusts
the record, as it does today; verifying cabling against what the switches
report is a [follow-up](#implementation-decisions).

### Hardware on order

A planner records each server on order as a Device in the `Planned` lifecycle
with its expected model, optionally its expected serial, and a DeviceMove to
the slot it will occupy. Staff register capacity for the Device and reserve it
for a project. The project sees the machine type, and its Machines wait with
reason `AwaitingDelivery`.

When the server arrives, a site operator or the inventory source records its
identity and BMC endpoint on the planned Device. BMC discovery checks the
identity. Once discovery reports a match, the Device can be made `Active`, and
the move is completed. The server is commissioned and enabled as today, and
the waiting Machine binds it.

### Resource relationships

Solid arrows are references in a spec. The dashed arrow from capacity to
location is the placement check.

![MachineCapacity names a Device; a DevicePlacement named after the Device records where it is; a DeviceMove plans where it is going](diagrams/resources.svg)

### Notes, constraints, and caveats

The APIs are provisional. The placement scopes and their rules are those of
`DeviceClaim` today. Fleet cannot observe rack positions or cabling itself, so
placements and cables are records that people or an inventory source write.
The placement check depends on the commissioning worker running at the site
that serves the new facility.

### Risks and mitigations

- **Two current placements:** A placement is [named after its Device](#deviceplacement),
  so a Device has at most one, and every change is one compare-and-swap.
- **A record edit sold as a move, or a move missed:** Only [completing a move](#moves-and-corrections)
  counts as a move, and it is identified by the move's name, which never
  resets.
- **A moved server sold on stale cabling:** Completing a move [replaces the
  Device's cables](#after-a-move), and the server is not a candidate until a
  placement check passes.
- **A customer affected by a record change:** A held server [keeps the site
  and cabling it was bound with](#servers-a-customer-holds), and a move under
  it is refused without an override.
- **A placeholder becomes the wrong machine:** A planned Device becomes
  `Active` only after BMC discovery [matches its identity](#planned-hardware).
- **Losing what Fleet knows about each server:** The [upgrade](#upgrading-from-device-claims)
  keeps every Device, allocation, commissioning record and credential.
- **Servers drop out of supply at upgrade:** A dry run [reports every server
  whose state would change](#upgrading-from-device-claims) before the
  upgrade is applied.

Inventory, capacity registration, commissioning, network, delivery, and staff
portal maintainers must review this before implementation.

## Design details

### API design

References are names in the same namespace. No spec holds an object UID.
`DevicePlacement` and `DeviceMove` carry an owner reference to their Device,
which registration admission requires and checks against the current Device,
so they are deleted with it and never pass to a later Device of the same name.
Identifiers, names, and timestamps in the examples are synthetic.

#### DevicePlacement

Site operators own the spec. The move controller owns the status.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DevicePlacement
metadata:
  # Must equal spec.deviceRef.name, so a Device has at most one placement.
  # A move or a correction updates this record; it is never replaced.
  name: d3h8w1nz6r
  namespace: default
  ownerReferences:
    - {apiVersion: fleet.datumapis.com/v1alpha1, kind: Device, name: d3h8w1nz6r, uid: <Device UID>}
spec:
  # Required and immutable.
  deviceRef: {name: d3h8w1nz6r}

  # Required. Where the Device is, in today's placement scopes: Facility
  # takes facilityRef; RackMembership, RackUnits and ZeroU take rackRef;
  # only RackUnits takes position and height, and it needs face. fullDepth
  # is new and optional. Admission refuses a rack or facility that does not
  # exist, and a RackUnits height that differs from the Device's model.
  placement:
    scope: RackUnits
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front

  # The move that put the Device here, or absent if no move ever did. A
  # correction leaves it unchanged. Admission accepts a new value only when
  # it names a pending move of this Device whose target equals the new
  # placement, so it changes only when a move completes.
  moveRef: {name: m5t8c2kq9w}

  # Required evidence for the current placement. observedAt is recorded,
  # never used for ordering.
  observedAt: "2027-02-11T15:58:00Z"
  note: Moved during the row rebuild
  reference: ticket-4411

status:
  conditions:
    - type: Overlaps
      status: "False"
      reason: NoOverlap
```

- A placement that knows only the rack uses `RackMembership`. A storage room,
  loading dock, or vendor repair uses `Facility` scope on a facility record.
- No placement means the location is unknown, which fails closed.
- Network, power, and passive equipment have placements the same way as
  servers.
- `Overlaps=True` with `OccupiedByDevice` when another Device's placement
  covers the same rack units. It is shown to staff and blocks nothing.

#### DeviceMove

Planners own the spec. The move controller owns the status. A move is never
read to decide whether a server can be sold; the placement's `moveRef` is.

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

  # Where the Device was when the move was planned, or absent for a planned
  # Device. Set at creation; admission checks it equals the current
  # placement. Immutable.
  origin:
    scope: RackUnits
    rackRef: {name: rack4}
    position: 8
    height: 2
    face: front

  # Required. Where the Device is going. Changeable while the move is
  # pending; immutable once it completes.
  target:
    scope: RackUnits
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front

  # The connections the Device will use at the target, in the shape of a
  # Cable's spec. They are not Cable records, so nothing reads them as
  # cabling until the move completes.
  connections:
    - medium: copper
      lanes:
        - id: "1"
          a: {deviceRef: {name: d3h8w1nz6r}, componentID: nic0, position: 1}
          b: {deviceRef: {name: s7r3d1wq0e}, componentID: swp20, position: 1}

  # Required while a customer Machine holds the Device: why it must move
  # anyway. See "Servers a customer holds".
  allocationOverride: null

  # Optional, shown to staff.
  purpose: Move to the GPU row

status:
  observedGeneration: 1
  phase: Completed                # Pending or Completed
  conditions:
    - type: Completed
      status: "True"
      reason: MoveCompleted       # or Corrected, or PlacementElsewhere
    - type: Overlaps
      status: "False"
      reason: NoOverlap
```

- A target equals a placement when the scope, the rack or facility, the
  position, height, face and side are equal. `fullDepth` is compared only
  when the target sets it.
- `Completed=True` with `MoveCompleted` when the placement's `moveRef` names
  this move. `Completed=True` with `Corrected` when the placement reached the
  target by a correction; such a move changes nothing downstream.
  `Completed=False` with `PlacementElsewhere` while pending, with a message
  giving the current placement and the target.
- `Overlaps=True` with `OccupiedByDevice` when the target covers another
  Device's placement, or `PlannedByOtherMove` when it covers another pending
  move's target. An occupant with its own pending move away is reported as
  `OccupantMovingOut`, which is not an overlap.
- Admission refuses a second pending move for a Device, naming the existing
  one, and a target equal to the current placement. A completed move cannot
  be deleted while its Device exists, because placements name it; completed
  moves are the history of where a Device has been.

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
  # Required. Changeable while Planned, so a planner can correct the order;
  # set once after that, as today.
  deviceTypeRef: {name: gpu-chassis-a}

  # Planned is new. Planned moves only to Active, or the Device is deleted.
  # Active, Decommissioning and Retired keep today's rules.
  lifecycle: Planned

  # Optional: the serial the vendor gave at order. Kept and immutable after
  # the Device is Active, for comparison.
  expectedSerial: SYNTH-0001

  # Optional while Planned, and changeable while Planned, so a mistyped
  # serial is fixed before it matters. Required and immutable once Active,
  # with today's rules. A planned Device may also record its BMC endpoint
  # and interfaces, so discovery can check it.
  identity:
    serial: SYNTH-0001
    model: Example GPU Chassis A
  bmc:
    endpoint: https://192.0.2.10:443
```

- A planned Device cannot back enabled capacity, be allocated, be installed
  or be reported ready.
- The move to `Active` is refused unless the Device has an identity and BMC
  discovery reports it matched. After that the identity is immutable, as
  today. An admission warning is returned when the identity's serial differs
  from `expectedSerial`.
- A planned Device can be deleted. The deletion policy still refuses deleting
  any other Device that is not retired.
- The registration scan that refuses new registrations while a capacity names
  a Device without identity ignores capacity whose Device is planned.
- The UUID completer is unchanged.

#### MachineCapacity

Staff own the spec through the registration rules. The capacity controllers
own the status.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineCapacity
metadata:
  # Named when it is created, after the Device it was created for. The name
  # is not tied to the Device afterwards.
  name: d3h8w1nz6r
  namespace: default
  labels:
    fleet.datumapis.com/capacity-pool: gpu-reserved
spec:
  # Required. Changeable by staff only while the capacity is Disabled and no
  # allocation holds it, to point it at a substitute or replacement server.
  # Admission refuses a Device another capacity names, and applies the
  # registration checks to the new Device. spec.deviceClaimRef is removed.
  deviceRef: {name: d3h8w1nz6r}

  # Present when the capacity was created for a planned Device; required
  # while its Device is Planned. It marks capacity whose delivery is tracked.
  expectedMachineProfileRef: {name: gpu-large}
  expectedDelivery: 2027-03-01      # optional, staff only

  # Unchanged. Changeable while Disabled.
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
      reason: NotPlaced
```

The registration UID annotation follows `deviceRef`: repointing the capacity
records the new Device's UID, and allocation refuses any other incarnation, as
today.

#### Status contract

Conditions use the [machine lifecycle status contract](../machine-lifecycle/README.md#status-contract).
An absent condition means unknown, and no reader infers a placement or
readiness from absence.

- **MachineCapacity `Delivered`:** for capacity with an expected machine
  profile, `False` with `AwaitingDelivery` while the Device is `Planned`, and
  `True` with `Delivered` once it is `Active`. For other capacity, `True` with
  `NotPlanned`. The reasons `Arrived`, `Mismatch`, `Attached`,
  `SlotContested`, `SlotMissing` and `DeviceClaimMissing` are removed.
- **MachineCapacity `Placed`:** `True` with `InLocation` when the Device's
  placement has a rack scope and the rack's facility is in the capacity's
  location. Otherwise `False` with one of:
  - `NotPlaced`: the Device has no placement.
  - `NotRacked`: the placement has `Facility` scope.
  - `PlacementUnresolved`: the rack or facility does not exist, or the
    facility is in no location.
  - `InOtherLocation`: the facility is in another location; the message
    names both and says to disable the capacity and change its location.

  `Placed` is `Unknown` when the controller cannot read what it needs.
- **MachineCapacity `Prepared`:** additionally `False` with
  `PlacementCheckRequired` when the placement's `moveRef` differs from the
  move the latest passing commissioning or placement check ran after.
- **MachineCapacity `MovedWhileAllocated`:** a new condition, `True` while an
  allocation holds the capacity and the placement's `moveRef` differs from
  the one recorded at commit. It is staff information and never changes the
  allocation.
- **ServerStatus:** its placement comes from the DevicePlacement, it gains the
  Device's pending move, and `Racked` means the placement names a rack. Its
  reasons gain `AwaitingDelivery`, `NotPlaced`, `NotRacked`,
  `InOtherLocation`, `PlacementCheckRequired` and `MovedWhileAllocated`, each
  with its next action.

### Moves and corrections

| | Move | Correction |
| --- | --- | --- |
| What it says | The server was physically moved | The record was wrong; the server was there all along |
| How it is written | Completing a pending DeviceMove: the placement is set to its target with `moveRef` naming it | Updating the placement without changing `moveRef` |
| Cables | The Device's Cable records are replaced by the move's connections | Unchanged; corrected separately if needed |
| Before the server is sold again | A placement check at the new placement | Nothing |
| Under an allocation | Refused without an override | Allowed; the customer is unaffected |
| History | The completed move: origin, target, evidence | The audit log and the activity timeline |

"Has this Device moved since X" is answered by comparing `moveRef` names. A
move's name is a random ID, a completed move cannot be deleted while its
Device exists, and a Device's placement and moves are deleted with it, so a
`moveRef` never repeats and never resets. Editing evidence, re-saving a
placement, or deleting and recreating it never looks like a move.

### After a move

Completing a move is three writes, in this order, by the portal or
`datumctl metal move complete`:

1. The placement, with the target and `moveRef`. From this write on, the
   server is not a candidate and network attachment refuses it, because no
   placement check has run after this move.
2. The Device's Cable records: those with an end on the Device are deleted
   and the move's connections are created.
3. Nothing else. The move controller marks the move `Completed`.

If the action stops after the first write, the server stays unsellable and
its cables can be fixed by hand; nothing reaches a customer.

Each consumer then reacts as follows.

- **Placement check.** A commissioning plan with the hardware inspection
  only: no firmware step and no burn-in. Admission of a commissioning or a
  placement check records the placement's `moveRef` at that moment, so a move
  completed while one runs is not covered by it. A capacity is `Prepared`
  only when the latest passing run recorded the current `moveRef`. A Device
  that has never moved needs no check, so adopted capacity, which has no
  commissioning, is unaffected until it moves.
- **Network attachment and boot.** Both still read Cable records. They refuse
  an unallocated Device whose placement check is outstanding.
- **Site routing.** An unallocated Device is routed to the site that serves
  its placement's facility. An operation already admitted stays with the site
  that admitted it, as today. A Device with no placement is served by no
  site.
- **Rack views.** Placements are drawn as occupied, pending targets as
  planned, and devices with a pending move away as moving out.

Moving a switch or a patch panel is a move like any other, and its own cables
are replaced. Whether it also requires a placement check of every server
cabled to it is an [implementation decision](#implementation-decisions).

### Servers a customer holds

Completing a move is refused while an allocation holds the Device, unless the
move carries `allocationOverride` with a reason. The override exists for
emergencies, such as a rack that must be evacuated.

Whatever happens to the record, a held server keeps what it was bound with:

- The allocation records, at commit, the site that served the Device and the
  placement's `moveRef`. Until release, the Device's operations are routed to
  that site, whatever its placement now says.
- A correction changes neither, so the customer never notices one.
- After an overridden move, `MovedWhileAllocated` is `True`. Power and
  console operations continue at the bound site. New network attachments and
  installs are refused, because the recorded cabling no longer matches what
  the customer was bound on, and the Machine reports why. Existing
  attachments are left as they are.
- After release, the server needs a placement check before it is sold again.

### Capacity and allocation integration

A capacity is supply, an allocation candidate, or eligible to leave
`Disabled` only when `Delivered`, `Placed` and `Prepared` are all true. A
planned Device's capacity stays `Disabled`.

When it commits, the allocator reads the Device's placement and latest
commissioning directly, not from a cache or from capacity status. It commits
only if the placement is racked and in the capacity's location and the
latest passing check recorded the current `moveRef`. It records the
`moveRef` and the serving site in the allocation.

A reservation stays on its capacity through every move. A move to another
location reports `InOtherLocation`; staff change the capacity's `locationRef`
while it is `Disabled` and decide whether the reservation still applies.

Staff point a capacity at another Device while it is `Disabled` and nothing
holds it:

- **A spare fills an order.** Repoint the planned Device's capacity to the
  spare, then delete the planned Device. The reservation is never re-entered.
- **A chassis is replaced.** Record the replacement as a new Device, repoint
  the capacity, and retire the old Device.

Admission refuses repointing to a Device another capacity names. Two
concurrent repoints to the same Device can both pass; custody still lets only
one allocation hold the Device, and the registration scan reports the
duplicate.

### Planned hardware

| Case | Outcome |
| --- | --- |
| Arrival | Identity and BMC endpoint recorded on the planned Device, discovery matches, the Device is made `Active`, the move is completed, and the server is commissioned. |
| Identity mistyped | Discovery reports a mismatch on the Device and it cannot be made `Active`. The identity is corrected while it is still planned. |
| Different model delivered | A planner corrects `deviceTypeRef` while the Device is planned, or leaves it planned. A server that does not satisfy the machine type is not allocated to the waiting Machine. |
| Installed elsewhere | The planner changes the move's target before completing it. |
| A spare fills the order | Repoint the capacity, then delete the planned Device. |
| Order cancelled | Delete the planned Device's capacity, then the planned Device. Capacity of a planned Device can be deleted. |
| Late delivery | Nothing changes automatically. |
| Reservation cleared before delivery | The project's waiting Machines report that access is not granted and are not deleted. |

### Authorization

| Surface | Writer |
| --- | --- |
| Device spec | Staff, or the inventory source, as today |
| DevicePlacement spec | Site operators; the inventory source creates it only |
| DevicePlacement status | The move controller |
| DeviceMove spec | Planners, and the inventory source for moves it creates |
| DeviceMove status | The move controller |
| Cable records | Site operators, including through completing a move, as today |
| MachineCapacity spec | Staff, through the registration rules |
| MachineCapacity status | The existing capacity controllers |

Writing placements and writing moves are permissions on different kinds, so
standard RBAC separates who records where a server is from who plans where it
goes. Completing a move needs both, plus Cable write.

Rules that need only the object itself are CRD validation rules and hold in
every deployment root: a placement's name equals its `deviceRef`; the
immutable fields; the placement scope rules; the planned Device's identity
rules; and a completed move's target. Rules that read other objects are in
registration admission:

- references to racks, facilities and Devices exist, and the owner reference
  names the current Device;
- the model's rack height;
- `moveRef` names a pending move whose target equals the new placement;
- a move's origin, the one-pending-move rule, and the allocation refusal;
- the move to `Active` requires a discovery match;
- capacity repointing and uniqueness.

Deployment roots without the registration webhook do not enforce those, and
should not run moves or sell servers.

Admission returns warnings for a placement change that leaves an enabled
capacity, moves a Device to another location or site, or overlaps another
placement. The portal sends every write as a dry run first and shows the
warnings before saving.

### Inventory source integration

An inventory source is trusted for what a Device is and, at first import, for
where it is. After that it proposes moves; it never changes a placement.

- At first import, the source creates a Device and its placement.
- A later location in the source that differs from the placement becomes a
  pending DeviceMove that the source labels as its own. The source changes
  that move's target if the source changes again, and deletes it if the
  source returns to the recorded placement.
- A site operator completes a source's move as a move, or applies it as a
  correction when the server never moved. Either way the placement has one
  writer after creation, and a stale import cannot undo a staff change.
- A device the source marks as planned or staged becomes a planned Device with
  a pending move to its slot. The source may record the identity and BMC
  endpoint once a serial is recorded, and may make the Device `Active` once
  discovery matches it.

The NetBox provider follows these rules with its existing ownership labels.
It changes in the same release as Fleet.

### Reading placements

| Question | kubectl | datumctl |
| --- | --- | --- |
| Where is the server with this serial? | `kubectl get devices --field-selector spec.identity.serial=SYNTH-0001`, then `kubectl get deviceplacement <name>` | `datumctl metal where --serial SYNTH-0001` |
| What is in rack9? | `kubectl get deviceplacements --field-selector spec.placement.rackRef.name=rack9` | `datumctl metal rack rack9 [--u 20]` |
| What is planned for rack9? | `kubectl get devicemoves --field-selector spec.target.rackRef.name=rack9,status.phase=Pending` | `datumctl metal rack rack9 --planned` |
| Where has this server been? | `kubectl get devicemoves --field-selector spec.deviceRef.name=<name>` | `datumctl metal where <name> --history` |
| Why can't this server be sold? | `kubectl get serverstatus <name>` | `datumctl metal why <name>` |

The kinds get short names `dplace` and `dmove` and the `fleet` category.
Selectable fields are added for the fields in the table, for
`spec.expectedSerial` on Device, and for `spec.deviceRef.name` on
MachineCapacity. Printer columns:

```
$ kubectl get dplace --field-selector spec.placement.rackRef.name=rack9
NAME         SCOPE      RACK   U   HEIGHT  FACE   MOVE        OBSERVED  REFERENCE
d3h8w1nz6r   RackUnits  rack9  20  2       front  m5t8c2kq9w  2d        ticket-4411

$ kubectl get dmove --field-selector status.phase=Pending
NAME         DEVICE       FROM   TO     U   PHASE    OVERLAPS  PURPOSE
q2w7e4r9t1   k8n3b6v1c5   rack4  rack9  22  Pending  False     Move to the GPU row
```

ServerStatus gains Rack and U columns. Every placement change is recorded in
the activity timeline, so corrections have a readable history as well as
moves.

### Upgrading from device claims

The upgrade is one-way and takes two releases. Neither powers, boots, wipes,
or releases a server, and no allocation is changed.

1. **Dry run.** Run the conversion against a copy of the provider project. It
   reports every Device it would place, every claim it cannot convert, and
   every server whose `Delivered`, `Placed` or `Prepared` would change. Staff
   resolve the report, for example by giving facilities a location, before
   continuing.
2. **Intermediate release.** It adds `DevicePlacement`, `DeviceMove` and the
   `Planned` lifecycle beside the claim model. Readers still read claims.
   Every inventory writer is frozen: the inventory source, staff portal
   inventory writes, and the UUID completer. The conversion then runs:
   - Each Device that is not retired gets a placement from its reported
     placement where the report is complete, or else from its claim, with the
     report's evidence or note `Converted from claim`.
   - A claim with two or more Devices that are not retired is not converted
     and stays in the report until staff retire the stale one.
   - A claim with no Device becomes a planned Device of the claim's model and
     expected serial, with a pending move to the claim's placement and the
     claim's planned cables as its connections. Planned capacity on that
     claim names the new Device.
   - A claim with a Device and planned capacity that was never attached is
     reported for staff to attach or delete before continuing.

   No commissioning or allocation record is written. A Device that has never
   moved has no `moveRef`, so its existing commissioning still counts and its
   existing allocation needs nothing recorded. The conversion can run again
   and skips Devices that already have a placement. Until the final release,
   rolling back means reinstalling the previous release; the claims are
   untouched.
3. **Final release.** Readers switch to placements, the claim kind and the two
   Device fields are removed, the conversion is deleted from the codebase,
   and writers are unfrozen. There is no rollback after this release.

The conversion is migration code, used once and removed in the final
release. It is needed because production already holds allocated and adopted
servers, which cannot be re-imported without releasing, and so wiping, them.

### Implementation decisions

Before this enhancement becomes implementable, record these decisions in the
repository:

- **Cabling verification:** Boot images already report a server's network
  ports. Adding the neighbor each port sees would let a placement check
  compare real switch ports with the Cable records. Propose it as a follow-up
  enhancement; until then Fleet trusts the recorded cables.
- **Switch moves:** Decide whether moving network equipment requires a
  placement check of the servers cabled to it.
- **Placement check plan:** Define the plan's inspection and how a site
  without the commissioning worker is handled.
- **Writer freeze:** Define how each inventory writer is paused during the
  intermediate release, and how the pause is verified.

### Acceptance tests

Run the [acceptance inventory](acceptance-tests.md) against a real API server
with the registration webhook, the capacity and move controllers,
commissioning, network attachment and delivery against the simulator, and the
inventory source. These tests are required and have not been implemented.

## Production readiness review questionnaire

These controls and tests are proposed, not implemented. Reviewers must approve
this questionnaire before the enhancement becomes implementable.

### Feature enablement and rollback

#### How do operators enable or disable the feature in a live cluster?

Run the dry run and resolve its report, install the intermediate release,
freeze the inventory writers, run the conversion, then install the final
release. There is no switch that runs both models after that.

#### Does enabling the feature change any default behavior?

A Device can change location without being recorded again. A moved server is
not sold until a placement check passes. Planned capacity is recorded as a
planned Device. Servers the dry run does not report keep their state.

#### Can operators disable the feature after enabling it?

Before the final release, by reinstalling the previous release; the claims
are untouched. After it, no.

#### What happens if operators reenable the feature after rollback?

Run the conversion again. It skips Devices that already have a placement.

#### Are there tests for feature enablement and disablement?

Not yet. Test the dry run, the conversion, and a rollback from the
intermediate release on synthetic records with allocations, adopted machines,
planned capacity, and claims with several Devices.

### Rollout, upgrade and rollback planning

#### How can a rollout or rollback fail? Can it impact running workloads?

A conversion that stops partway leaves some Devices without a placement. They
are unplaced and fail closed, and the next run completes them. A writer that
was not frozen can write claims the conversion has passed; the dry run is run
again before the final release to catch it. Held servers keep their bound
site, so no step affects a running machine.

#### What specific metrics should inform a rollback?

Devices without a placement after the conversion, and capacity whose
`Delivered`, `Placed` or `Prepared` changed that the dry run did not report.

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

Yes. It removes `DeviceClaim`, `Device.spec.claimRef`,
`Device.spec.reportedPlacement`, `MachineCapacity.spec.deviceClaimRef`, and
six `Delivered` reasons.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count placements, pending and completed moves, planned Devices, and capacity
by `Delivered`, `Placed`, `Prepared` and `MovedWhileAllocated`.

#### How can a consumer tell whether the feature works for its instance?

A customer sees no change. A Machine waiting for planned hardware reports
`AwaitingDelivery`, as today. A Machine on a server moved under an override
reports why new network attachments are refused.

#### What service-level objectives are reasonable?

No baseline exists. A completed move should report `Completed` within a
minute. "At most one placement per Device" holds by construction.

#### Which service-level indicators show service health?

Devices without a placement, pending moves older than a set age, overlaps,
servers waiting for a placement check, `MovedWhileAllocated`, and move
controller reconciliation errors.

#### Which useful metrics are missing?

All proposed metrics await implementation.

### Dependencies

#### Does the feature depend on specific services?

- **The inventory API:** Placements and moves cannot be written while it is
  down. Recorded placements are unaffected.
- **The registration webhook:** Cross-object rules need it; without it,
  moves and sales should not run.
- **The move controller:** While it is down, moves stay `Pending` and
  overlaps are stale. Nothing that decides a sale depends on it.
- **Commissioning:** A moved server is sold again only after a placement
  check, which needs the commissioning worker at its site.
- **An inventory source:** Optional.

### Scalability

#### Does the feature add API calls?

One placement write per move or correction, one DeviceMove per plan, the
cable writes of a completed move, and the move controller's status writes.

#### Does the feature introduce API types?

Two: `DevicePlacement` and `DeviceMove`. It removes `DeviceClaim`.

#### Does the feature add cloud-provider calls?

No.

#### Does the feature increase existing object sizes or counts?

Placements replace claims one for one. Moves add one record per move, kept
for the Device's life.

#### Does the feature increase latency for operations with existing objectives?

The allocator adds two direct reads at commit.

#### Does the feature significantly increase component resource usage?

No.

#### Can the feature exhaust node resources?

No.

### Troubleshooting

#### How does the feature react when an API server becomes unavailable?

No placement or move is written. Recorded placements remain, and the
controllers converge when the server returns.

#### What other failure modes should operators investigate?

- **`NotPlaced`:** Record the Device's placement.
- **A move that stays pending:** Its condition gives the current placement
  and the target. Complete it, change its target, or delete it.
- **`PlacementCheckRequired`:** Run the placement check.
- **`MovedWhileAllocated`:** A server was moved under an override. Decide
  with the customer before releasing it.
- **`InOtherLocation`:** Disable the capacity, change its location, and review
  its reservation.

#### How should operators investigate missed service-level objectives?

Check the move controller's leader and reconciliation errors.

## Implementation history

- 2026-12-23: Proposed, to replace device claims and the slot-anchored design
  of planned capacity.
- 2026-12-23: Revised after review. One placement per Device replaced many
  bindings ordered by observation time; plans moved to `DeviceMove`.
- 2026-12-23: Revised after a second review. Only completing a move counts as
  a move, identified by the move's name; corrections trigger nothing. Planned
  connections live on the move and replace the Device's cables when it
  completes. A placement check replaces full commissioning after a move. A
  move under an allocation is refused without an override, and a held server
  keeps its bound site. Capacity can be repointed to a substitute or
  replacement. The upgrade became a one-way, two-release conversion with a
  dry run. Renamed the placement kind to `DevicePlacement`.

## Drawbacks

Every reader of the claim changes, in the API, the controllers, commissioning,
network attachment, delivery, and the staff portal. The upgrade needs a
short-lived release with migration code and an inventory freeze. A move costs
a placement check, which needs the commissioning worker at the site. A move
recorded as a correction skips every safeguard. Capacity uniqueness becomes
an admission check rather than a consequence of its name.

## Alternatives

- **Keep the claim and let a Device change its claim:** A smaller change, but
  the reservation stays with the slot and is entered again after every move.
- **Location fields on the Device's spec:** Mixes where the hardware is with
  the hardware's own record, and one permission covers both.
- **Location derived in the Device's status:** Needs a controller to order
  confirmations and a second writer to status Fleet trusts for identity.
- **Many bindings per Device, the latest confirmation active:** One current
  location could not be guaranteed by per-object compare-and-swap, and ties
  and back-dated corrections erased good locations.
- **Plan in the placement's spec and location in its status:** One kind, but a
  person's record in status is lost to restores and GitOps.
- **Detect moves by the placement's generation:** Every evidence edit and
  every recreation would look like a move, or hide one.
- **Full commissioning after every move:** Simpler, but a burn-in costs hours
  and proves nothing about cabling.
- **Planned cables as Cable records:** Network attachment reads every Cable,
  so planned cables would change the current server's cabling.
- **Warn, not refuse, moves under an allocation:** A warning arrives after the
  write, and the customer's server would already be moved in the record.
- **Inventory source as the writer of placements:** A stale or early import
  would undo a staff change or move a server before it moved.
- **Re-import every record:** No migration code, but allocated and adopted
  servers would have to be released, which wipes them.

## Infrastructure needed

The test environment needs one provider project with the inventory and
capacity APIs, the registration webhook, the capacity and move controllers,
commissioning, network attachment and delivery against the simulator, two
sites, an inventory source, and a consumer project with a reserved-only
offering. Upgrade tests need a synthetic claim-model record set with
allocations, adopted machines, planned capacity, and claims with several
Devices. No hardware is needed.

Fleet owns the design and implementation in this repository. The deploying
repository owns role bindings, including who may write placements, moves and
cables.
