# Machine assignment: authority, allocation, and delivery

**Proposed contract, not deployed behavior.** A provider can reserve one exact
`MachineCapacity` for one project without allocating it. The provider may also
ask Fleet to deliver that capacity once as an ordinary Machine in that project.
For example, reserving `rack-a-07` for Acme and delivering `apps/database-01`
are separate outcomes: the first can succeed while the second is blocked by quota.

## One policy object, two decisions

`MachineAssignment` is namespaced in the provider project. Its two immutable
references identify one provider-local capacity and one beneficiary project. Admission
pins their incarnations, the provider identity, and the canonical physical asset;
neither a replacement nor a same-name recreation inherits the assignment. The
optional `spec.delivery` can be supplied at creation or added once, never cleared
or retargeted. It specifies the beneficiary namespace and Machine name and the
consumer-local class, profile and location. It cannot name a different project.
Pin the destination namespace lifetime and resolved offering identities privately.

The assignment is the **only writable assignment authority**. There is no
editable beneficiary on capacity, no separate handoff resource, and no second
allocator. Private lock records enforce this decision; projections report it but
cannot change it. Inventory still owns the Device, supply policy controls whether
it is offered, and the allocation owns custody. Assignment alone creates no
Machine, quota claim, installation, power operation, or network attachment. It
does not confer class use, ownership of the asset, or a promise of replacement.

| Provider condition | Meaning |
| --- | --- |
| `Assigned` | True only after the exact asset is fenced for the beneficiary. A conflicting assignment or occupied asset cannot be reported as assigned. |
| `Delivered` | `False/NotRequested` without delivery; otherwise true only after proof that the exact destination Machine was created by this delivery and bound to the exact capacity. This is a historical result, not current availability or installation readiness. |

Report the observed generation. Distinguish known blockers (for example,
`QuotaExceeded` or `NameConflict`) from unknown creation or custody outcomes. A
delivery failure does not turn `Assigned` off. Consumer status and published
summaries expose neither the provider asset nor another beneficiary's identity.

## Where assignment and claims meet

At the pinned staging revision, [`Allocate`, `claim`, and `candidate`][allocator]
start with a Machine request, prepare a MachineAllocation and use Device custody
to decide which contender wins. [Capacity registration][registration] connects
inventory to supply, not to a beneficiary. These are integration points, not
evidence of an assignment API. Extend the common path for standalone, managed,
same-project and cross-project claims; do not implement exclusivity in the UI,
class publisher, or candidate list. [Publication][publication] still controls
offering discovery; stale visibility is never a grant.

Use one serialization point per canonical asset for assignment acquisition,
adding delivery, closing/removing the assignment, and committing **any** custody
claim. A possible implementation is a conditional transition on the authoritative
asset guard with an assignment UID/revision, selection constraint, and holder.
The guard is controller-private. A cached absence check followed by a separate
custody write is not sufficient. Pending API objects do not confer exclusivity:
the following are the success boundaries, regardless of API write order.

- **Create assignment:** acquire the guard only for the pinned capacity/Device,
  with no competing assignment, active allocation, unresolved claim or cleanup.
  Two differently named assignments cannot both win. If a claim committed first,
  report conflict; never evict or adopt its holder. If assignment won, even a
  previously selected candidate must satisfy the new guard to commit.
- **Assignment only:** eligible ordinary claims by the beneficiary may compete;
  all others are excluded through every overlapping class or capacity alias.
  Assignment cannot override hold, withdrawal, commissioning, location, health,
  fencing or cleanup checks. Unknown evidence cannot justify a claim.
- **Delivery requested:** acquire the exact-delivery selection constraint in the
  *same transition* as a combined assignment. When adding delivery later, race
  against existing claims at the same guard. If already occupied, report blocked,
  never seize it. Before creating the destination, reserve selection for this
  delivery alone, including against ordinary beneficiary claims. This is not an
  allocation. Never substitute another capacity when the target cannot bind.
- **Commit claim:** compare the assignment revision, beneficiary and any delivery
  constraint at the custody transition. Apply the existing [allocation and quota
  contract][lifecycle]: one live holder per asset, one allocation per Machine
  lifetime, one recoverable quota hold, and no dispatch from a preparation record.
  Revalidate authority under the lifecycle admission fence, not an earlier list
  result. A losing ordinary claim can retry elsewhere; exact delivery cannot.

## Cross-project delivery and crash recovery

1. Authenticate the operator and authorize assignment of this source. For
   delivery also require authority to create in the exact destination on behalf
   of the beneficiary; check entitlement, source use, class/profile/location,
   quota and retirement gates as for a customer request. Derive project context
   from trusted routing/identity, not a caller-supplied label. Separate spec,
   protected record, destination-create and status-writer permissions.
2. Before any remote create, persist the assignment UID, a single delivery key,
   exact destination lifetimes/name, request digest, accepted authority and
   selection constraint. Destination admission must atomically associate the
   create with this authenticated service request. Customer annotations cannot
   assert this binding. Ordinary reconciliation must not allocate the new Machine
   without its constraint, even if its watch event precedes the create response.
3. Use create-only semantics and a durable destination receipt keyed by delivery
   identity. Creation and recording the resulting Machine UID must be indivisible
   or recoverable even if the Machine is immediately deleted. Replays recover
   the same receipt; a foreign occupant is a conflict, never patched or adopted.
   After timeout, absence by name proves neither failure nor permission to retry.
   If the destination cannot distinguish never-created from created-and-deleted,
   stop with an unknown outcome. Do not enable delivery until this protocol exists.
4. Submit the pinned Machine lifetime through the common allocator. Replay the
   same allocation and quota keys after a crash; report delivery only from the
   committed binding. Keep a terminal receipt after Machine deletion; do not
   recreate it. This is exactly-once **logical** delivery, not exactly-once RPC.
   The blank Machine requests no initial installation or provisioning effects;
   later customer installation uses normal `Installation` admission.

## Locations, release, and deletion

Route coordination to the authoritative location for the pinned asset, not the
location of a publisher or a controller replica. A location worker may cache
offers but must possess the current fenced authority to commit custody. A
partitioned worker cannot allocate offline or fail over to different hardware.
Recover the same delivery across restarts; on relocation or authority transfer,
fence the old writer before the successor can commit. Bind remote acknowledgments
to location, assignment revision, delivery key and exact allocation identity;
late messages cannot revive a retired claim. Loss of a location, consumer API or
quota service leaves the corresponding outcome pending or unknown, not free.

Deleting the assignment first closes new admissions at the same guard. Order
cancellation against delivery create and allocation commit: settle any in-flight
create, fence the unbound Machine against ordinary matching, and release a
provisional hold only with proof. If allocation won, do not delete the customer's
Machine or revoke it by clearing policy. Wait for normal release, verified wipe,
fencing, network cleanup and quota settlement. While the assignment remains,
verified release returns the asset to beneficiary-only supply, never triggers
redelivery. Only explicit removal after all obligations settle releases the
assignment guard; general availability still requires ordinary supply eligibility.
Use finalization plus protected records outside the disposable destination.
Project or namespace deletion closes admissions without losing evidence; a
recreated project cannot inherit stock. Orphaned or uncertain custody stays
unavailable until reconciled and explicitly disposed of by the operator.

## Acceptance gates (not results)

| Exercise | Required observation |
| --- | --- |
| Barrier two assignment creates, an ordinary claim and a managed claim on one Device through overlapping classes. Reverse the commit order. | One winning transition; no conflicting holder, transient public stock, or stale-policy commit. |
| Race combined assignment/delivery and later addition of delivery against a beneficiary request. Try changing the beneficiary, removing delivery, or naming another location. | Combined action leaves no claim window; a prior ordinary holder is untouched. No retarget or substitution. |
| Drop replies after create, quota acquisition and custody commit; restart both controllers. Delete and recreate the Machine, namespace or project between attempts. | At most one logical create, hold and binding; only authenticated receipts recover success. No adoption, duplicate charge or redelivery. |
| Use distinct provider, consumer and location credentials. Spoof delivery metadata, deny destination create, revoke entitlement, exhaust quota, hold supply and withdraw publication. | No unauthorized Machine or commitment; assignment alone survives delivery denial. Status cannot be forged by either customer or operator. |
| Partition the location, replay an old worker's claim after failover, and deliver a delayed success after cancellation. | No split custody or cross-location fallback; stale acknowledgments have no effect. |
| Delete the assignment during create, after bind, and during failed wipe; delete the beneficiary project. Then complete verified release. | No premature reuse, quota return, or cascade deletion of the customer's Machine. Protected obligations survive; verified release honors the remaining assignment. |

Run the races with independent writers and real storage preconditions, then
repeat cross-project delivery under deployed staging identities before enabling
the operator action. Simulator success alone cannot qualify admission or recovery.

[allocator]: https://github.com/datum-cloud/fleet/blob/f8190eb2b88175958dacf3cd7e221e38a5a385e5/internal/allocation/allocator.go#L248-L492
[registration]: https://github.com/datum-cloud/fleet/blob/f8190eb2b88175958dacf3cd7e221e38a5a385e5/docs/development/inventory-capacity-registration.md
[publication]: ../../proposals/fleet-management/capacity-publication.md
[lifecycle]: ../machine-lifecycle/README.md
