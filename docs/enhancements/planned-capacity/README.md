---
status: provisional
stage: alpha
---

# Reserve planned machines before delivery

> Proposed replacement: [Device placement](../device-placement/README.md)
> anchors capacity to the device instead of the slot, and records planned
> hardware as a planned device. This design stays implemented until that one is.

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
  - [Machine capacity belongs to a slot](#machine-capacity-belongs-to-a-slot)
  - [Who writes what](#who-writes-what)
  - [Status](#status)
  - [Where planned slots come from](#where-planned-slots-come-from)
  - [Reserving for a project](#reserving-for-a-project)
  - [What the customer sees](#what-the-customer-sees)
  - [When the machine arrives](#when-the-machine-arrives)
  - [When the plan and the delivery differ](#when-the-plan-and-the-delivery-differ)
  - [Safety rules](#safety-rules)
  - [Changes to existing behavior](#changes-to-existing-behavior)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Out of scope](#out-of-scope)
- [Decisions](#decisions)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

A provider plans a site months before its servers arrive: which rack, which
position, which kind of machine. Customers commit to that capacity during the
same months. Today the provider can only mark a server as capacity, and reserve
it for a customer's project, after the server is installed and identified.

This enhancement lets staff do both for a planned server, with the same record
and the same actions. Machine capacity is created for a rack slot, and the
server is attached to it when it arrives. Staff reserve the capacity for a
project at any point. The project sees the machine type in its catalog and can
request a machine, which waits with a clear "awaiting delivery" reason. When
the server arrives, staff attach it, it passes the normal checks, and the
waiting machine is assigned to it. The reservation never moves, because it was
on the capacity all along.

Capacity with no server attached is never treated as a real machine. It cannot
be put on sale, assigned, installed, or reported ready, and it is never counted
as available supply.

This enhancement is implemented, with the gaps listed under
[Implementation history](#implementation-history).

## Motivation

Staff already plan new sites slot by slot in their inventory system. Each
planned server has a rack and a position long before it has a serial number.
The commitment to a customer is made against those planned servers, but the
only place to record it is outside the service that will later deliver the
machine. On delivery day someone re-enters the commitment by hand, and the
customer has seen nothing in the meantime.

### Goals

- Let staff mark a planned server as capacity and reserve it for a project,
  with the same two actions they use for an installed server.
- Let the project see the reserved machine type and hold a machine request
  that waits for delivery.
- Keep one reservation, in one place, from the plan through delivery.
- Show staff every planned machine that is outstanding, arrived, or does not
  match what was planned.
- Keep capacity with no server out of available supply, with no exception.

### Non-goals

- Ordering hardware, tracking shipments, or forecasting demand.
- Promising a delivery date to the customer.
- Billing for reserved or undelivered machines.
- Reserving a quantity that has no planned slots behind it.
- Changing how a delivered server is checked, offered, or assigned.

## Proposal

The staff servers view lists planned server slots beside installed servers. A
slot is listed when its hardware model is a server. A planned row shows its
site, rack, position, and expected model, with a Planned state.
The existing actions apply to it:

- **Mark as capacity.** Staff say which machine type the slot is expected to
  provide and which pool it will be sold from.
- **Reserve for a project.** Staff pick the project, in the same dialog they
  use for an installed server.

The project then sees the machine type in its catalog. A user can request a
machine of that type at that location. The request is accepted and waits. It
says it is awaiting delivery; it never says ready.

When the server is installed and recorded, the row shows that it has arrived.
Staff attach the server to the capacity. Nothing is re-entered: the pool and
the reservation are already there. The server then goes through the normal
checks. Once it is available, the project's waiting machine is assigned to it.

### What users can rely on

- Capacity with no server attached cannot be assigned to anyone.
- Recording a plan, marking it as capacity, or reserving it starts no work on
  any hardware.
- A server is attached to capacity only by a staff member, and only once.
- If the delivered server is not what was planned, it is not attached until
  staff decide.
- A waiting request counts against the project's machine quota from the moment
  it is created, and stops counting when it is deleted.

### User stories

- As a capacity planner, I reserve eight planned GPU servers across four racks
  of a site that opens next quarter for one customer's project.
- As a customer, I see the GPU machine type in my catalog, request the machines
  I was promised, and see each one waiting for delivery.
- As a site operator, I install a server in a planned slot and attach it
  without looking up who it was promised to.
- As a capacity planner, I see that two of the eight servers arrived as a
  different model and decide whether the customer accepts them.
- As a capacity planner, I cancel a reservation for a server that has not
  arrived, and the capacity becomes unreserved again.

## Design details

### Machine capacity belongs to a slot

Today a machine capacity is created for one identified device and named from
it. This enhancement makes the slot the anchor. A slot is a device claim: the
existing inventory record of an expected hardware model, from the hardware
catalog, at a fixed rack position. The model says what the equipment is for:
server, network, power or passive. Every device already belongs to exactly one
claim.

```yaml
# Provisional shape. Only the changed and new fields are shown.
metadata:
  name: <derived from the device claim name>
  labels:
    <pool label>: gpu-reserved
spec:
  deviceClaimRef:
    name: <device claim name>     # required, immutable
  deviceRef:
    name: <device name>           # optional; set once, then immutable
  expectedMachineProfileRef:
    name: <expected profile>      # required while no device is attached
  locationRef:
    name: <location>
  reservedFor:
    apiGroup: resourcemanager.miloapis.com
    kind: Project
    name: <project>
  expectedDelivery: 2027-03-01    # optional, staff only
```

- A capacity is named from its device claim, so a slot has at most one.
- `deviceClaimRef` is required and never changes.
- `deviceRef` may be empty. A capacity with no device is *planned*. The device
  is set once, by the attach action, and after that it can be neither changed
  nor cleared.
- A device can be attached only to the capacity of its own claim. Because a
  device has one claim and a claim has one capacity, a device still backs at
  most one capacity. This holds by construction, not by a check that can race.
- `expectedMachineProfileRef` is what staff expect the machine to satisfy. It
  is a declaration, not evidence. It is needed because one machine type can be
  built from different vendors' chassis, so the claim's model alone does not
  say what is being sold. Once a device is attached, what the machine satisfies
  comes from evidence, as today.
- A planned capacity must have its allocation policy disabled. It cannot be
  enabled until a device is attached.
- The spec holds names only. It never holds an object UID.
- Reservation, release policy, pool label, and location are unchanged.

The device claim stays pure physical inventory. The tenant is on the capacity,
where it already is for an installed server.

### Who writes what

| Surface | Writer |
| --- | --- |
| Device claims and devices | The inventory source or staff, as today |
| Machine capacity spec, including the attached device and the reservation | Staff, through the registration rules |
| Machine capacity status | The existing capacity controllers |

No controller attaches a device. An inventory import therefore cannot change
what is reserved or what is on sale. There is no new kind and no new
controller. All state is in these records, and every update is a
compare-and-swap on the record's version.

### Status

A capacity gains one condition, provisionally `Delivered`.

| Condition | Meaning |
| --- | --- |
| False, `AwaitingDelivery` | No identified device is recorded at the slot. |
| False, `Arrived` | Exactly one identified, non-retired device is recorded at the slot and is of the claim's hardware model, with complete identity. It is not attached yet. |
| False, `IdentityIncomplete` | That one device is of the claim's hardware model, but lacks identity that attaching requires. The message names what is missing. |
| False, `Mismatch` | The device at the slot is not the expected model, or more than one candidate device is recorded there. |
| True, `Attached` | A device is attached. |
| Unknown | The controller cannot read what it needs. Unknown is never shown as arrived. |

The existing prepared, healthy, and available conditions are never true for a
capacity with no device.

### Where planned slots come from

Planned slots are device claims. They are created by whichever inventory source
the provider runs, or by staff. Fleet does not import them and gains no source
fields.

Where the NetBox provider is the source, it supplies the slots:

- It writes a device claim for each reviewed physical device, with rack
  position when the source has one. It does not import tenants or custom
  fields.
- For a device the source marks as planned or staged, with no reviewed chassis
  serial, it writes the device claim only. It creates the device on that same
  claim once a serial is recorded. This matters because device identity is
  immutable: a placeholder device with no identity could never become the real
  machine and would occupy the slot when the real one arrived.

### Reserving for a project

Reservation is a staff action in Fleet. Any tenant recorded in an inventory
source plays no part: it is not imported and does not seed a reservation.

Reserving a planned capacity is the same write as reserving an installed one,
with the same check that the tenant kind is supported.

A reserved-only offering is granted to a project that holds a reservation
within the offering's pool. A planned capacity is a capacity, so its
reservation already counts. The grant needs no second input.

### What the customer sees

- The machine type appears in the project's catalog once a capacity in the
  offering's pool is reserved for the project, planned or not.
- The project can create a machine of that type at that location. Quota is
  claimed when the machine is created, as for any machine, and before any
  server is chosen.
- The machine is accepted and stays unassigned. Its condition gives the reason
  `AwaitingDelivery` when the project holds a reservation for that machine
  type and location on a capacity that has no server attached, or has one that
  is not yet on sale. Otherwise it gives today's reason for no free server.
- The reason is not counted per machine. If a project requests more machines
  than it has reservations, every waiting one says it is awaiting delivery.
  Staff see the difference between requests and reservations in their view.
- The reason is explanation only. A planned capacity is never a candidate.
- The machine is never bound or ready before a real server is available.
- Deleting a waiting machine releases its quota. This already holds for a
  machine deleted before a server was chosen.
- The expected delivery date is not shown to the customer.

The quota consequence is deliberate and should be stated to customers: a
project needs quota for its planned machines when it requests them, not when
they arrive, and a waiting machine uses that quota while it waits.

The customer portal offers one location today. It must offer the reserved
location before customers can request a machine there themselves. Until then
staff create the waiting machine for the project.

### When the machine arrives

1. The server is installed and a device with real identity is recorded at the
   slot's device claim. The capacity reports `Arrived`.
2. Staff attach the device. Attaching runs the same checks as registering a
   server today, and additionally requires that the device belongs to the
   capacity's claim, is of the claim's hardware model, and is the only
   identified, non-retired device at the slot.
3. The server goes through commissioning and the usual checks. Staff put it on
   sale as they do today.
4. When the capacity is available, the allocator assigns it to the project's
   waiting machine. Reserved capacity is already preferred for its project, so
   no new allocation rule is needed.

The reservation is on the same record throughout, so the offering stays granted
and nothing is handed over.

An installed server that was never planned is registered as today, in one
write that names both its claim and its device.

### When the plan and the delivery differ

| Case | Outcome |
| --- | --- |
| Different model delivered | `Mismatch`. The device cannot be attached. Staff either correct the claim to accept the substitute, then attach, or leave the capacity planned. A server whose hardware does not satisfy the machine type is not assigned to the waiting machine in any case. |
| Fewer servers delivered | The missing capacities stay `AwaitingDelivery` and are counted in the staff view. |
| Late delivery | Nothing changes automatically. A reservation is never released because a date passed. |
| Installed in a different slot | Claim placement is immutable. Staff reserve the capacity of the slot actually used and clear the other. |
| Reservation cancelled before delivery | Staff clear the reservation, as on an installed server. If it was the project's last reservation in the pool, the offering grant ends and the project's waiting machines report that access is not granted. They are not deleted. |
| Server replaced after delivery | The attached device never changes. Staff delete the capacity, which is refused while a customer machine is on it, and create a new one for the slot. The reservation is entered again, so a replacement never inherits a customer without a person deciding. |
| Plan removed | A device claim cannot be deleted while a capacity names it. |

Substitution always needs a person. No controller accepts a different machine
on the customer's behalf.

### Safety rules

- A capacity with no device is never available supply. Supply counts, the
  allocator's candidate list, and capacity status do not include it.
- A capacity with no device cannot be put on sale. The rule is enforced when
  the record is written, not only when it is read.
- Nothing unbuilt can be bound. Binding still requires an attached device with
  real identity and current evidence.
- The registration rules apply to every machine capacity, whatever its name.
- Creating, importing, or reserving a planned capacity starts no operation on
  any hardware and takes no custody.
- A reservation exists in exactly one place for the whole life of the slot's
  capacity.
- Anything the controller cannot establish is unknown.
- All consumers use the same allocator. A waiting machine is an ordinary
  machine with a more specific reason.

### Changes to existing behavior

- Existing capacity is removed before the upgrade and registered again
  after it, under the name of its device claim. There is no compatibility
  path: capacity left from before the upgrade cannot be changed or disabled.
- The device reference changes from required and immutable to optional and
  set once.
- Registration today refuses new registrations when any capacity has no
  matching device. It must instead expect planned capacities and ignore them.
- Every reader of a capacity's device must treat a missing device as "not a
  real machine": the allocator, the supply summary, the offering and catalog
  publishers, custody, activity records, and both portal plugins.

### Acceptance tests

- A capacity with no device cannot be enabled, and cannot be selected by the
  allocator.
- A project with only a planned reservation is granted the reserved-only
  offering, and loses it when the reservation is cleared.
- A machine created against a planned reservation is accepted, claims quota,
  reports `AwaitingDelivery`, and is never bound or ready.
- Deleting a waiting machine releases its quota claim.
- Recording a device with complete identity at the slot reports `Arrived`; one
  that lacks some reports `IdentityIncomplete`; a different model, or a second candidate device, reports `Mismatch`.
- A device cannot be attached to the capacity of another claim, to a capacity
  that already has a device, or while the slot reports `Mismatch`.
- An attached device cannot be changed or cleared.
- After attach and the normal checks, the waiting machine is assigned, and the
  reservation was never rewritten.
- A planned capacity does not block the registration of any other server.
- A device claim named by a capacity cannot be deleted.
- Two staff reserving, or attaching to, the same capacity at once: one write
  wins and the other is told to retry.
- A controller restart at any step produces the same status from the records
  alone.

## Production readiness review questionnaire

These controls are implemented.

### How do operators enable or disable the feature?

The changed machine capacity schema and registration rules ship together.
Existing capacity is removed before the upgrade and registered again after
it. To stop using the feature, stop
creating capacity for slots that have no server.

### Does enabling the feature change any default behavior?

Capacity names change. For projects named by a planned reservation, the
reserved-only offering is granted earlier, and their unassigned machines can
report a new reason. Nothing else changes for delivered servers.

### What must operators monitor?

Capacities reporting `Mismatch` or unknown delivery, arrived servers not yet
attached, reserved planned capacities past their expected delivery date, and
projects whose machine quota is below their count of reservations.

### What does the feature depend on?

Physical inventory for device claims and devices, capacity registration,
provider offerings, and Milo for project APIs, IAM, and quota. An inventory
source that records planned slots without inventing a device.

### Does the feature add API types or calls?

No new kind. Machine capacity gains three fields and one condition, and its
device reference becomes optional.

## Out of scope

- Purchasing, shipment tracking, and demand forecasting.
- Billing or metering for reserved, waiting, or undelivered machines.
- Importing tenants or commercial terms from an inventory source.
- Showing customers a delivery date.
- Reserving capacity that has no planned slot.
- Planned network equipment, power, and addressing.

## Decisions

1. **Planned capacity is machine capacity.** One record and one reservation
   from plan to delivery. Existing capacity is removed before the upgrade
   and registered again under its slot's name.
2. **The expected machine type is required while no server is attached.**
   Without it the customer cannot be told which requests are awaiting
   delivery.
3. **A waiting machine holds quota.** There is one quota path for every
   machine. The staff view warns when a project's machine quota is below its
   count of reservations.
4. **Cancelling a reservation does not remove the customer's waiting
   machines.** Fleet does not delete customer objects; the reason changes and
   the customer deletes them.
5. **The role that reserves installed capacity reserves planned capacity.**
6. **The delivery date does not reach the customer.** A shown date is a
   promise.
7. **A person attaches the server.** No controller does, so an import never
   changes reserved supply.
8. **An attached server is never swapped.** Replacement hardware gets a new
   capacity and a fresh reservation decision.
9. **Capacity status writes fail closed.** Every capacity write passes the
   registration check, so while that service is down, capacity status stops
   updating and staff see status that is behind. It recovers on its own: the
   next refresh after the service returns writes whatever changed. Failing
   open was rejected because the check is what guarantees one writer of
   capacity status. During an outage any identity allowed to write status
   could mark capacity available, and capacity wrongly shown available is
   worse than status that is stale. Allocation does not trust the shown
   status; it re-checks the server's live state before it assigns capacity.
10. **Only staff register capacity.** Fleet's own service identities, the
    manager included, cannot create, attach, change or delete capacity, even
    where a role would let them.

## Implementation history

- 2026-12-09: Proposed as a separate planned-capacity kind.
- 2026-12-10: Redesigned to reuse machine capacity, anchored to the slot.
- 2026-12-10: Implemented, with these known gaps:
  - The customer portal still offers one location, so staff create the
    waiting machine for the project.
  - A slot reports its server arrived when that server is being
    decommissioned, although it cannot be attached.
  - The delivered status refreshes when the capacity status is next
    refreshed, about a second later, not at once.
  - A slot deleted at the moment its capacity is created leaves capacity that
    reports unknown and can only be deleted.
  - A machine whose project loses its last reservation before the machine
    was first accepted keeps saying its machine type is pending, not that
    access is not granted.
- 2026-12-10: Follow-ups. Capacity left over from before slots existed is
  never sold: it is not assigned, not counted as supply and grants no catalog
  access, and Fleet reports each one in its logs and a metric until an
  operator deletes it. A second server recorded at a slot after one is
  attached is reported on the capacity, naming it, and changes nothing else.
- 2026-12-14: A slot names its hardware model from the catalog, and each model
  says what it is for. The servers view lists a planned slot only when its
  model is a server, and a slot is refused for a model that is not in the
  catalog or whose rack height differs from the slot's.
- 2026-12-23: Quota is not claimed yet. Fleet admits machines without a quota
  claim, so a waiting machine holds no quota, and the staff warning for a
  project whose quota is below its reservations is not built. The quota
  statements above describe the design, not current behavior.

## Drawbacks

- The device reference loses its unconditional guarantee. Every reader must
  handle a capacity with no device, and a missed one is a defect.
- Existing capacities must be registered again.
- Customers can hold quota for machines that arrive late or never.
- Replacing a delivered server means re-entering its reservation.
- It depends on the inventory source not recording a placeholder device for
  a planned slot.

## Alternatives

- **A separate planned-capacity kind.** It leaves machine capacity untouched,
  but the reservation lives in two places and must be handed from one to the
  other at delivery, the offering grant and the waiting reason each need a
  second input, and staff get a second reserve flow.
- **Keep device-named capacity and name only planned ones from the slot.** No
  recreation, but "one device, one capacity" becomes a check that can race.
- **Let a controller attach the arrived device.** It saves a click, makes a
  second writer of capacity, and lets an import change reserved supply.
- **A planned state on the device.** A device needs real identity and identity
  is immutable, so a planned device could never become the real one.
- **Put the reservation on the device claim.** It would mix a tenant into
  physical inventory and give an inventory source a say in allocation.
- **Create machine capacity early with a placeholder device.** It would need a
  fake identity, and a mistake could expose a machine that does not exist.
- **Seed reservations from the inventory source's tenant.** Two writers, and a
  label that is not a project.
- **Reserve a quantity, not slots.** Nothing would tie the reservation to the
  server that arrives, so someone would still assign it by hand.
- **Show nothing to the customer until delivery.** Simpler, and claims no quota
  early, but the customer cannot see or act on a commitment for months.
