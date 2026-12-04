# Provider offerings and consumer access

[Implementation status](README.md) · [Configuration](../../config/README.md#offerings-and-access)

**Implemented and verified** by unit tests and by tests against a real API
server with the simulator site, in synthetic staging only. No production
manager serves it, and no run in a live environment exercises it yet.

## API

The `provider.metal.datumapis.com/v1alpha1` group holds two cluster-scoped
kinds whose parent is a Milo Project. They live only in the provider project.
Consumer roles hold no permission on the group.

- **MachineOffering** is the provider's definition of a class: the profiles it
  supports, whether consumers may bring custom profiles, management access
  (console modes, power control), and the capacity selector Fleet allocates
  from. It has no status.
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
profiles are allowed, and the offering's management access. Capacity selection
is never published.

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

The provider project is never a consumer: it is not published into, not served
by the staging handler, and not woken by provider events, even when it is an
engaged metal consumer itself.

## Publication

The publisher runs on watch events only: consumer classes, profiles and
Namespaces in every engaged project, and offerings, assignments and profiles in
the provider project. Engagement replays a project's Namespaces, so a project
that engages after its assignment exists gets its catalog then. For each
engaged consumer it writes one MachineClass per granted offering, named for the
offering, and one protected copy of each granted provider profile. It deletes
its own copies that no remaining grant needs, each only as the incarnation it
read. It never adopts, overwrites or deletes an object without its provenance;
a class does not list a profile whose name a customer object holds. When an offering is deleted and recreated under the same name, the publisher
replaces its own class for the old offering. Provenance annotations are not
authority: an object that carries them is treated as the publisher's, so
acquisition still needs an Active assignment, and the publisher deletes such an
object when no grant needs it. A published profile copy must keep its source's
name to be acquired.

## Acquisition

A new allocation is admitted only when the Machine's class is the publisher's
view of a current offering, its profile is the publisher's exact copy of a
provider profile or the consumer's own custom profile, and a current Active
assignment grants the project that offering and profile. The allocator then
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
  the next assignment, offering or profile event.
- Access is the synthetic service's own decision. Caller-preserving admission
  and Milo `use` permissions remain proposed.
