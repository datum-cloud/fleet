---
status: provisional
stage: alpha
---

# Track where a device is and where it is going

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md) ·
[Planned capacity](../planned-capacity/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [The device is the hardware](#the-device-is-the-hardware)
  - [A binding places a device](#a-binding-places-a-device)
  - [Which binding is active](#which-binding-is-active)
  - [Who writes what](#who-writes-what)
  - [Capacity follows the device](#capacity-follows-the-device)
  - [Moving a device](#moving-a-device)
  - [Hardware that has not arrived](#hardware-that-has-not-arrived)
  - [Inventory sources](#inventory-sources)
  - [Safety rules](#safety-rules)
  - [Changes to existing behavior](#changes-to-existing-behavior)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Out of scope](#out-of-scope)
- [Decisions](#decisions)
- [Open questions](#open-questions)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

Today a device is tied to one rack slot for its whole life. The slot record,
the device claim, holds a placement that cannot change, and a device names its
claim permanently. Moving a server to another rack means recording a new
device, which loses the server's identity, commissioning, custody history and
reservation.

This enhancement separates the hardware from where it sits. A device is the
hardware, from the day it is ordered until it is retired. A new record, the
device binding, places a device at a facility, a rack or a rack position. A
binding with no confirmation is a plan. A binding confirmed by a person, with
evidence, says the device was seen there. A controller marks the latest
confirmed binding of each device active, so a device has one current location
and any number of planned ones.

Machine capacity is named after its device, so a reservation stays with the
server when it moves. Hardware that has not arrived is a planned device with
no identity yet, which replaces the slot-anchored design of
[planned capacity](../planned-capacity/README.md).

## Motivation

Servers move. A rack is rebuilt, a row is reassigned to GPUs, or a server is
moved to a site that needs it more. Staff plan each move before it happens and
want the plan visible next to the rack it affects. Throughout, the server is
the same hardware with the same history, and Fleet should keep treating it
that way.

The current model cannot say any of this. A claim's placement is immutable, a
device's claim is immutable, and the reported placement on a device is a
correction of the record, not a plan. Planned capacity made the claim the
anchor of capacity, so a reservation belongs to a slot, not to the server in
it.

### Goals

- Keep one device record for a piece of hardware across every move.
- Let staff plan a device's next location, see it in the rack view, and cancel
  it, without changing the device.
- Record where a device is as an observation, with evidence, and derive the
  current location from it.
- Guarantee that a device has at most one current location.
- Keep a reservation on the server through a move within its location.
- Keep the planned capacity behavior: staff reserve a server before it
  arrives, and the customer's machine waits for delivery.

### Non-goals

- Detecting moves automatically. Network-link evidence is a later addition.
- Scheduling or tracking the physical work of a move.
- Moving a server that a customer machine holds.
- Changing how a server is checked, offered or assigned once it is placed.

## Proposal

The staff rack view shows each rack's current devices and, beside them, the
positions planned for devices that are moving in. A device's detail page shows
where it is, where it is going, and where it has been.

- **Plan a move.** Staff pick a device and its new placement. The rack view
  shows the target positions as planned. Nothing changes on the device.
- **Confirm a move.** After the server is moved, staff confirm the plan with an
  observation time, a reason and a reference to the evidence, such as a ticket.
  The new placement becomes the device's location and the old one ends.
- **Record an unplanned location.** Staff record where a device was found, and
  confirm it in the same step.
- **Cancel a plan.** Staff delete the unconfirmed plan.

For hardware on order, staff create a planned device with its expected model
and a planned placement, and reserve its capacity for a project. When the
server arrives, staff record its identity on the same device and confirm the
placement.

### What users can rely on

- A device keeps its identity, history and reservation when it moves.
- A device has at most one current location. While Fleet cannot tell which
  location is current, the location is unknown and the server is not sold.
- Planning, confirming or cancelling a move starts no work on any hardware.
- A move confirmed while a customer machine holds the server never moves the
  machine and stops the server from being sold again until the machine is
  released.
- A planned device with no identity is never treated as a real machine.

### User stories

- As a site operator, I plan the move of six servers to a new GPU row, see the
  target positions in the rack view, and confirm each one as it is moved.
- As a site operator, I find a server in a rack other than the recorded one
  and record where it is, with the ticket that says so.
- As a capacity planner, I reserve eight servers on order for a customer's
  project, and they reach the customer when they arrive and pass the normal
  checks.
- As a capacity planner, I move a reserved, unassigned server to another rack
  in the same location, and its reservation stays with it.

## Design details

### The device is the hardware

A device no longer names a claim and no longer records its own placement. It
gains one lifecycle state.

```yaml
# Provisional shape. Only the changed fields are shown.
kind: Device
metadata:
  name: d3h8w1nz6r
spec:
  deviceTypeRef: {name: gpu-chassis-a}
  lifecycle: Planned       # Planned, Active, Decommissioning, Retired
  identity: {}             # empty while Planned; set once
```

- `Planned` is hardware that is expected and not yet identified. A planned
  device has no identity, BMC endpoint or interfaces. It is the only state a
  device can be created in without an identity, besides deliberately
  unidentified equipment.
- The identity of a planned device is set once, by staff, in the same write
  that moves it to `Active`. After that it is immutable, as it is today.
- `Active`, `Decommissioning` and `Retired` keep their meaning and rules.
  `Planned` moves only to `Active`, or the device is deleted.
- A device's location is not on the device. It is the device's active binding.

### A binding places a device

```yaml
# Provisional shape.
kind: DeviceBinding
metadata:
  name: b7k2m9qx4t
spec:
  deviceRef: {name: d3h8w1nz6r}   # required, immutable
  placement:                      # required, immutable
    scope: RackUnits              # Facility, RackMembership, RackUnits, ZeroU
    rackRef: {name: rack9}
    position: 20
    height: 2
    face: front
  cableRefs: []                   # the cables of this installation
  reason: Move to the GPU row     # optional, shown to staff
  confirmation:                   # optional; set once, then immutable
    observedAt: "2027-02-11T15:58:00Z"
    reason: Moved during the row rebuild
    reference: ticket-4411
status:
  phase: Active                   # Planned, Active, Ended
  activeSince: "2027-02-11T16:05:00Z"
  endedAt: null
  conditions:
  - type: Conflict
    status: "False"
    reason: NoOverlap
```

- The placement uses today's placement scopes and rules unchanged, including
  the check that a rack-unit placement's height matches the device's model.
  A binding that knows only the rack uses rack membership scope.
- A binding names one device and never another. A different placement is a
  new binding.
- A binding without a confirmation is a plan. A confirmation says a person
  saw the device at this placement. It is set once and never cleared. A
  mistaken confirmation is corrected by confirming the right binding.
- Cables belong to an installation, so they move from the claim to the
  binding.
- Network equipment, power distribution and passive equipment are placed the
  same way as servers.

### Which binding is active

One controller, the placement controller, is the only writer of binding
status. It works from the bindings and devices alone, so a restart produces
the same result.

| Phase | Meaning |
| --- | --- |
| `Planned` | The binding has no confirmation. |
| `Active` | The binding has the latest confirmation among its device's bindings. |
| `Ended` | The binding is confirmed, and a later confirmation exists for its device. |

- When a newer confirmation arrives, the controller ends the old binding
  before it activates the new one. Between the two writes the device has no
  active binding and its location is unknown. A device therefore never has two
  active bindings.
- Two confirmations of one device with the same observation time are a
  conflict. Neither is active until staff confirm one of them again.
- Registration admission refuses a confirmation whose observation time is in
  the future, so a wrong clock cannot pin a device in place.
- A binding whose device does not exist is never active.
- `Conflict` is true when the binding's rack units overlap those of another
  active or planned binding. It is shown to staff and blocks nothing: two
  plans for one position, or a record that disagrees with the rack, need a
  person.

A device's history is its ended bindings, ordered by observation time.

### Who writes what

| Surface | Writer |
| --- | --- |
| Device spec | The inventory source or staff |
| Binding spec, without the confirmation | Planners, staff, or the inventory source for planned devices |
| Binding confirmation | Staff with the confirm permission (see [Open questions](#open-questions)) |
| Binding status | The placement controller |
| Machine capacity spec | Staff, through the registration rules |
| Machine capacity status | The existing capacity controllers |

Confirming is a separate permission from planning. Registration admission
checks it whenever a confirmation is set, so the people who plan moves and the
people who attest to them can be different.

### Capacity follows the device

Machine capacity is named after its device again. The slot reference is
removed, and the device reference is required and immutable. One device backs
at most one capacity, by construction.

```yaml
# Provisional shape. Only the changed fields are shown.
kind: MachineCapacity
metadata:
  name: d3h8w1nz6r                  # the device's name
spec:
  deviceRef: {name: d3h8w1nz6r}     # required, immutable
  expectedMachineProfileRef:
    name: gpu-large                 # required while the device is Planned
  locationRef: {name: loc-a}
status:
  conditions:
  - type: Delivered
    status: "True"
    reason: Identified
  - type: Placed
    status: "True"
    reason: InLocation
```

| Condition | Meaning |
| --- | --- |
| `Delivered` False, `AwaitingDelivery` | The device is planned and has no identity. |
| `Delivered` True, `Identified` | The device has an identity. |
| `Placed` False, `NoActiveBinding` | The device has no active binding, or its location is unknown. |
| `Placed` False, `OutsideLocation` | The active binding's facility is not in the capacity's location. |
| `Placed` False, `MovedWhileAssigned` | The active binding changed while a customer machine held the server. |
| `Placed` True, `InLocation` | The active binding's facility is in the capacity's location. |

- A capacity is supply, a candidate, or eligible to be enabled only when both
  conditions are true. A planned capacity stays disabled, as today.
- `MovedWhileAssigned` lasts until that machine releases the server. The
  machine is not moved, stopped or deleted. Staff decide what happens next.
- A move to another location ends in `OutsideLocation`. Staff delete the
  capacity, which is refused while a customer machine holds it, and register
  it again in the new location with a fresh reservation decision.
- The reservation, release policy, pool label and location are unchanged.

### Moving a device

1. Staff create a binding for the device at the new placement. It is planned,
   and the rack view shows its positions as planned.
2. Staff disable the server's capacity if it is on sale. A server a customer
   machine holds is not moved.
3. The server is moved.
4. Staff confirm the binding. The placement controller ends the old binding
   and activates the new one.
5. Capacity reports `Placed` again from the new binding. Staff enable it.

The device, its commissioning, custody history, credentials and reservation
are unchanged throughout. Cables are recorded on the new binding.

### Hardware that has not arrived

This replaces the slot-anchored flow of [planned capacity](../planned-capacity/README.md).
The customer-facing behavior is unchanged.

1. Staff create a planned device with its expected model, and a planned
   binding at the slot it will occupy.
2. Staff register capacity for the device, with the expected machine profile,
   and reserve it for a project. The project sees the machine type and can
   request a machine, which waits with reason `AwaitingDelivery`.
3. When the server arrives, staff record its identity on the device, which
   becomes active, and confirm the binding.
4. The server goes through the normal checks, staff enable the capacity, and
   the waiting machine is assigned to it.

| Case | Outcome |
| --- | --- |
| Different model delivered | Staff correct the device's model before recording its identity, or leave it planned. A server whose hardware does not satisfy the machine type is not assigned to the waiting machine in any case. |
| Installed somewhere else | Staff confirm a binding where it was installed. The planned binding stays planned until staff delete it. |
| The hardware is already a device | When an existing server is used to fill a planned one, staff delete the planned device's capacity and the planned device, and reserve the existing device's capacity. A reservation never passes between devices without a person. |
| Late delivery | Nothing changes automatically. |
| Reservation cancelled before delivery | As in planned capacity: staff clear it, and the project's waiting machines report that access is not granted. |

### Inventory sources

An inventory source maps to the model directly. Where the NetBox provider is
the source:

- A device marked planned or staged with no reviewed serial becomes a planned
  device and an unconfirmed binding. It gains its identity once a serial is
  recorded.
- A device marked active becomes an active device and a binding at its
  recorded location.
- A location change in the source becomes a new binding.

Whether the source may confirm a binding is an [open question](#open-questions).
Until it is decided, the source writes only unconfirmed bindings, and staff
confirm them.

### Safety rules

- A device has at most one active binding. Only the placement controller
  writes binding status, and it ends the old binding before it activates the
  new one.
- Unknown location is not a location. A capacity whose device has no active
  binding is not supply.
- A planned device is never a real machine: it cannot back enabled capacity,
  be assigned, be installed or be reported ready.
- An identity is set once, and only on a planned device.
- Planning, confirming or deleting a binding starts no operation on any
  hardware and takes no custody.
- A move never changes the machine that holds a server.
- A reservation exists in one place, on the device's capacity.
- An active binding cannot be deleted. A device with an active binding cannot
  be deleted.

### Changes to existing behavior

- The device claim kind is removed.
- A device loses its claim reference and its reported placement.
- Machine capacity is named after its device, and the slot reference is
  removed.
- Inventory is removed and imported again under the new model, and capacity is
  removed and registered again. There is no compatibility path.
- Every reader of a device's claim or reported placement reads the device's
  active binding instead: the rack views, registration, delivery, server
  status, boot addressing and network attachment.

### Acceptance tests

- A binding with no confirmation is planned. Confirming it makes it active and
  ends the device's previous active binding.
- The device never has two active bindings, including across a controller
  restart between the two writes.
- Two confirmations with the same observation time leave the device with no
  active binding and report a conflict.
- A confirmation with a future observation time is refused.
- A confirmation cannot be changed or cleared, and an active binding cannot be
  deleted.
- A planned device cannot record a BMC endpoint, and its identity can be set
  once, with the move to active, and never changed.
- A capacity is named after its device, and a second capacity for the same
  device is refused.
- A capacity is not supply while its device is planned, has no active binding,
  or is placed outside its location.
- A move confirmed while a machine holds the server reports
  `MovedWhileAssigned` and leaves the machine bound and unchanged, until the
  server is released.
- After a move within its location, a capacity keeps its reservation and is
  available again once enabled.
- A machine requested against a planned device waits with `AwaitingDelivery`,
  and is assigned after the device is identified, confirmed, checked and
  enabled.
- Overlapping planned or active bindings report a conflict.
- Confirming needs the confirm permission. Planning alone does not grant it.

## Production readiness review questionnaire

### How do operators enable or disable the feature?

It replaces the claim model. Inventory and capacity are removed before the
upgrade, and inventory is imported and capacity registered again after it.

### Does enabling the feature change any default behavior?

Capacity is named after devices. A device can change location without being
recorded again. Planned capacity is recorded as a planned device.

### What must operators monitor?

Devices with no active binding, bindings in conflict, capacity reporting
`MovedWhileAssigned` or `OutsideLocation`, planned bindings that stay
unconfirmed, and planned devices past their expected delivery.

### What does the feature depend on?

Physical inventory, capacity registration, provider offerings, and the
inventory source writing planned devices without identity.

### Does the feature add API types or calls?

One kind, the device binding. It removes the device claim. Devices gain a
lifecycle state and lose two fields. Machine capacity gains one condition and
loses its slot reference.

## Out of scope

- Automatic move detection from switch neighbor data or BMC network location.
  A later enhancement can add it as a condition on the binding.
- Moving a server a customer machine holds.
- Scheduling, ticketing or tracking the physical work of a move.
- Billing for reserved or undelivered machines.

## Decisions

1. **The device is the hardware for its whole life.** A move is never a new
   device.
2. **A binding is both the plan and the observation.** A confirmation turns a
   plan into an observed placement. One kind replaces the claim and the
   reported placement.
3. **The current location is derived, not written.** It is binding status,
   written by one controller from confirmations, because a location is an
   observation. No field on the device points at it.
4. **The latest confirmation wins.** A correction is a new confirmation, so
   history is never rewritten.
5. **Capacity follows the device.** A reservation stays with the server
   through a move within its location. A move to another location needs a new
   capacity and a fresh reservation decision.
6. **Planned hardware is a planned device.** Its identity is set once on
   arrival, so no placeholder can become the wrong machine.
7. **A move never touches a customer machine.** It stops the server from being
   sold again, and a person decides.

## Open questions

1. **Is a staff confirmation enough to make a binding active?** The design
   assumes it is. A stricter rule would wait for independent evidence, such as
   network links, once Fleet gathers it.
2. **May an inventory source confirm bindings?** If it may, an import can move
   a device. If it may not, staff confirm every location the source reports,
   including at first import.
3. **What should the kind be called?** Device binding is used here. Device
   placement says what it is more directly. Device installation is taken by
   the operating system install operation.

## Implementation history

- 2026-12-23: Proposed.

## Drawbacks

- Every reader of the claim changes, in the API, the controllers and the staff
  portal.
- Inventory and capacity are removed and imported or registered again.
- A device's identity is no longer fixed at creation for planned devices.
- Finding a device's location is a lookup of its active binding, not a read of
  the device.
- Clock time decides the current location. A confirmation with a wrong time
  that is not in the future can still hide a later one until staff confirm
  again.

## Alternatives

- **Keep the claim and let a device change its claim.** A smaller change, but
  the reservation stays with the slot and is re-entered after every move.
- **A current and a planned placement on the device.** Two answers to where a
  device is, and every reader must choose between them.
- **A separate move record beside one placement on the device.** It works for
  moves but still needs another record for planned hardware, and the current
  placement is written, not observed.
- **A pointer from the device to its current binding.** It makes one current
  location true by construction, but writes an observation into the device's
  spec and lets anyone who can edit a device move it.
- **A separate placement report beside the binding.** It keeps the latest
  sighting per device, but every report must be matched field by field against
  the plans, and partial reports need their own rules.
- **Capacity on the binding.** No planned device is needed, but every move
  creates a new capacity and the reservation stays with the old slot.
