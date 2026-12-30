# Provider offerings and consumer access

[Implementation status](README.md) · [Configuration](../../config/README.md#offerings-and-access)

Catalog publication can run in [physical-only staging](../operations/site-execution.md#routing-a-providers-physical-devices)
without customer acquisition. Local tests cover publication without a simulator;
acquisition is tested against an API server with the simulator site. Neither
is a production admission path or evidence of a live physical installation.

## API

The `provider.metal.datumapis.com/v1alpha1` group holds two cluster-scoped
kinds whose parent is a Milo Project. They live only in the provider project.
Consumer roles hold no permission on the group.

- **MachineOffering** is the provider's definition of a class: the profiles it
  supports, whether consumers may bring custom profiles, management access
  (console modes, power control), and the capacity selector Fleet allocates
  from. `spec.capacity.reservedOnly` (default `false`) makes it a
  reserved-only offering: see [Reserved-only offerings](#reserved-only-offerings).
  Its status lists the projects a reserved-only offering reaches through
  reservations.
- **MachineOfferingAssignment** grants one offering to an audience.
  `spec.machineOfferingRef` and `spec.audience` are immutable. The audience is
  exactly one of `entitledProjects: {enabled: true}`, every engaged consumer of
  the service, or `projectRef: {name}`, one consumer project by plain name,
  granted only while that project is engaged. `spec.profiles.mode` is
  `AllSupported` (the default when omitted), which follows the offering and
  forbids a list, or `Selected`, which needs a nonempty list of at most 32
  unique profile names. `spec.state` is `Active` or `Suspended`.

A MachineClass has no provider-side form any more. Its spec is only
`source: {publisherRef, machineOfferingRef}`, immutable, and its status carries
the permitted summary: the granted profiles by local name, whether custom
profiles are allowed, the offering's management access, and the Locations the
offering has servers in for the project. Capacity selection is never
published: no server, count or selector.

A class lists a Location when some capacity within the offering's selector
names it, has a slot, is not being deleted, and is one the project could be
allocated: shared, `Enabled`, attached to a Device and not adopted, for an
ordinary offering, or reserved for the project with a reservation that counts,
and not adopted unless the offering is reserved-only. The list reads only
capacity specs, so it does not say whether a server there is free now, and a
Machine in a listed Location can still wait for capacity. It does not know
which servers a deployment runs allocation-only, which go only to the project
they are reserved for, so a shared one of those can list a Location no other
project gets a server in. A class lists at most 64 Locations, the first in
name order.

## Access

Grants are additive. For one project and one offering, the grant is the union
of every Active assignment of that offering whose audience includes the
project:

- `AllSupported` grants every profile the offering supports, and custom
  profiles when the offering permits them.
- `Selected` grants the listed profiles the offering still supports, and never
  custom profiles. A copy of a published profile under another name is a
  custom profile, so it cannot bypass a Selected grant.
- A suspended assignment, or one whose offering is missing, grants nothing.
- A reservation grants a reserved-only offering, as `AllSupported` would, to
  the project it names, while that reservation counts. See below.

The provider project is never a consumer: it is not published into, not served
by the staging handler, and not woken by provider events, even when it is an
engaged metal consumer itself.

## Publication

The publisher runs on watch events only: consumer classes, profiles and
Namespaces in every engaged project, and offerings, assignments and profiles in
the provider project. It also watches the provider's MachineCapacities. A
reservation change, a change in whether the reservation counts, or a label
change on reserved capacity wakes the project that lost the reservation and the
one that gained it. A change of a shared capacity's Location, or of the labels,
sale policy, adoption, slot, Device or deletion of a shared capacity that names
one, wakes every engaged consumer. Status writes wake nothing. It watches the
MachineAllocations made through a reserved-only offering too, and is woken when
one is created, deleted or `Released`. Engagement replays a project's
Namespaces, so a project that engages after its assignment exists gets its
catalog then. For each engaged consumer it writes one MachineClass per granted
offering, named for the offering, and one protected copy of each granted
provider profile. It deletes its own copies that no remaining grant needs, each
only as the incarnation it read. It never adopts, overwrites or deletes an
object without its provenance; a class does not list a profile whose name a
customer object holds. When an offering is deleted and recreated under the same
name, the publisher replaces its own class for the old offering. Provenance
annotations are not authority: an object that carries them is treated as the
publisher's, so acquisition still needs an Active assignment or a reservation,
and the publisher deletes such an object when no grant needs it. A published
profile copy must keep its source's name to be acquired.

## Acquisition

A new allocation is admitted only when the Machine's class is the publisher's
view of a current offering, its profile is the publisher's exact copy of a
provider profile or the consumer's own custom profile, and a current Active
assignment, or for a reserved-only offering a current reservation, grants the
project that offering and profile. The allocator then
selects from the offering's capacity and records the accepted offering's name,
generation and spec digest on the allocation, next to the class and profile.
Suspending or deleting an assignment, or changing the offering, blocks only new
allocations. An existing allocation keeps its accepted contract, keeps working,
and is released normally.

Revocation is not instantaneous. The check reads assignments and offerings from
the watch cache, and it is not atomic with the allocation, so a suspension or
deletion takes effect once the cache has observed it. A Machine whose
MachineAllocation record already exists, but is not yet Active, is past the
check: it completes its claim after a suspension. Capacity reservations (`MachineCapacity.spec.reservedFor`)
and allocation-only binding are unchanged.

## Reserved-only offerings

A provider sells dedicated servers with an offering whose
`spec.capacity.reservedOnly` is `true`. Reserving a server in its pool for a
project is then all the project needs to create a Machine on it.

- **Supply.** A Machine through the offering takes only capacity within the
  offering's selector that is reserved for its own project. Unreserved
  capacity and capacity reserved for another project are never taken. An
  ordinary offering is unchanged: it takes the project's reserved capacity
  first, then shared capacity.
- **Access.** A project holding at least one reservation that counts within
  the offering's selector is granted the offering with every supported
  profile, and custom profiles when the offering permits them, without an
  assignment. The grant is added to any assignments: an assignment of a reserved-only offering is
  allowed and publishes the class before any reservation exists, but it never
  widens which servers can be taken. A suspended assignment does not remove
  what a reservation grants. Only a reservation for a Project counts.
- **Which reservations count.** A server is *reserved* when
  `MachineCapacity.spec.reservedFor` names a project, and then only that
  project's Machines are given it. It is *off sale* while its
  `allocationPolicy` is `Disabled`. A reservation counts by itself while its
  capacity is not being deleted and is one of:

  | Capacity | Why it counts |
  | --- | --- |
  | `Enabled` | It is on sale. This reads only the spec, so a server that is `Enabled` but Retired, unhealthy or in use also counts, though the allocator does not offer it. |
  | Adopted | It is always off sale, and the project's reserved-only Machine binds it. |
  | Planned: it names an expected profile, with or without a Device attached | The project's Machine is accepted and waits for it, with reason `AwaitingDelivery`. This includes a planned server taken off sale after delivery, because nothing on the capacity tells it from one not yet put on sale. |

  Capacity registered with its Device and off sale does not count, even when
  its inspected hardware matches a profile.
- **A waiting Machine whose server goes off sale.** A Machine that Fleet
  accepted and that has no server stays accepted while a server within the
  selector is reserved for its project, off sale and not being deleted. It
  reports `Bound` false with reason `InsufficientCapacity` and the message
  "The server reserved for this project is not available now.", before and
  after the class is pruned, and binds once the server is back on sale.
  A new Machine is refused, and a waiting one reports `Accepted` false with
  reason `AccessNotGranted` once the reservation is cleared or moved, or the
  capacity's deletion starts. It is not deleted.
- **What says a Machine was accepted.** Fleet records it in
  `status.acceptedProfileRef`. That is a record, not proof: Milo lets anyone
  who may update a Machine write its status, so a customer who edits it can
  learn whether the provider has an offering of the name the Machine asks
  for, but is granted nothing by it. After a rollback, an older manager
  erases the record on its next write of a waiting Machine's status, and an
  accepted Machine that then reports `MachineClassPending` counts as new
  again.
- **A server taken off sale under a Machine.** A project keeps the offering
  while an allocation of one of its Machines, made through that offering and
  not yet `Released`, holds capacity within the selector that is still
  reserved for the project. The allocation must carry the project's current
  UID, so a project recreated under the same name inherits nothing. Taking
  the server off sale, or starting to delete its capacity, therefore leaves the class, and the power control the
  customer portal reads from it, in place until the Machine is released. It
  does not cover a server that is relabelled out of the selector, whose
  reservation is cleared or moved, or whose capacity no longer exists: the
  class is pruned then. The Machine keeps its server and its status, unless
  the release policy reclaims the server, but the customer portal stops
  showing its power buttons.
- **Publication.** The class and profiles are published into the project
  when its first reservation in the pool counts, and pruned when its last
  one is cleared, moved or no longer counts, unless an assignment still
  grants the offering. Publication and admission read the same combined grant.
- **A reservation cleared before the claim.** The allocation records that it
  was made through a reserved-only offering. Before it claims custody it
  reads the capacity again, and it is withdrawn when the capacity is no
  longer reserved for its project, whether the reservation was cleared or
  moved. The record is on the allocation, so the check does not depend on
  the offering still existing or being unchanged.
- **Bound Machines.** What a reservation cleared or moved after the claim
  does is the capacity's `spec.reservationReleasePolicy`. Under `Retain`,
  the default, the server stays with the Machine: it keeps its accepted
  contract and is released normally, and the class is pruned, so the
  project makes no new Machine through it. Under `Reclaim`, Fleet releases
  the server from the provider's objects alone; the Machine stays, reports
  `Bound` false with reason `ReclaimedByProvider` and is never bound again.
  The policy can be set in the same update that clears or moves the
  reservation. See
  [Reclaim on reservation removal](device-custody.md#reclaim-on-reservation-removal).

## Offering status

One reconciler is the only writer of offering status. For a reserved-only
offering it lists `status.reservations`, one entry per project a reservation
in the pool grants the offering to, by name and at most 256: `published` (`True`,
`False` or `Unknown`) and a `reason`: `Published`, `PublicationPending`,
`PublicationConflict`, `NotEngaged` (the project is not an engaged consumer,
so nothing can be published there) or `DeliveryUnknown`. An ordinary offering
lists none. The reconciler runs on the same events as the publisher.

## Assignment status

One reconciler is the only writer of assignment status. It reports
`observedGeneration`, `delivery` counts (eligible engaged projects and those
whose catalog holds everything the assignment grants), and three conditions:

| Condition | Meaning |
| --- | --- |
| `Accepted` | The spec is valid against its offering; `OfferingNotFound` or `ProfileNotOffered` otherwise. |
| `Revoked` | `True` when the assignment grants nothing: `Suspended`, `OfferingNotFound` or `NoPermittedProfiles`. |
| `Published` | `True` when every eligible project holds the catalog; `NoEligibleProjects`, `PublicationPending`, `PublicationConflict` or `Revoked` otherwise. |

Evidence that cannot be read is `Unknown`, never a guess.

## Gaps

- The offering carries the capacity selector. The proposal keeps supply
  selection in private provider state; moving it is future work.
- Assignments name no service. Only the one Metal service exists.
- A `projectRef` names a project by plain name. A project deleted and recreated
  under the same name is granted again; the publisher and handler still verify
  the engaged project lifetime before every write.
- The standalone mode and the multi-plane lab runner check no assignments:
  each allocates through the class and offering from its own fixtures.
- A project that disengages does not refresh assignment delivery counts until
  the next assignment, offering or profile event, nor offering status until
  the next offering, reservation or profile event.
- A reservation cleared in the moment between an allocation's last check and
  its custody claim still lets that claim complete; the server then follows
  the release policy, as for any reservation written after a claim.
- Access is the synthetic service's own decision. Caller-preserving admission
  and Milo `use` permissions remain proposed.
