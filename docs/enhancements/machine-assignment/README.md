---
status: proposed
stage: alpha
---

# Machine assignment to consumer projects

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Fleet will let a provider operator reserve one registered `MachineCapacity` for
one consumer project. The consumer can then request a `Machine` through the
ordinary allocator. If the operator must also deliver the server, the operator
can request that Fleet create and allocate a named `Machine` in the consumer
project once. Releasing that Machine ends the allocation, not the reservation.

The proposed provider resource is `MachineAssignment`. It records which project
may allocate the server. The [machine lifecycle enhancement](../machine-lifecycle/README.md)
continues to define who owns the hardware, how a Machine binds, what authorizes
installation, and when the server can be reused. The assignment API and delivery
protocol described here are proposed, not verified behavior.

## Motivation

A provider may promise a particular server to a customer before that customer
needs it. Publishing a `MachineClass` lets the customer request matching hardware;
it does not exclude other projects that can allocate the same server through
another class. Quota limits consumption but cannot keep that server idle for the
customer. Conversely, reserving it should not consume quota or start a machine.

### Goals

- Enforce a reservation at allocation commit for standalone and managed consumers.
- Let an authorized operator deliver the exact server without requiring the
  customer to submit a request or acquire provider-project permissions.
- Preserve the reservation across release without recreating a deleted Machine.

### Non-goals

Assignment does not transfer a Device, evict an existing allocation, reserve a
quantity of interchangeable machines, or promise replacement hardware. It does
not publish a class, authorize power or installation, or establish billing terms.

## Proposal

An operator in `infra-ops` assigns `rack-a-07` to project `acme`. Once the
assignment takes effect, requests from other projects cannot bind that server.
Acme sees no new object and uses no allocation quota. An ordinary request from
Acme may bind this or another eligible server; the reservation restricts who can
use `rack-a-07`, not which server every Acme request must select.

If Acme instead needs `apps/database-01` delivered on that server, the operator
specifies the destination and its local class, profile, and location. Fleet must
allocate `rack-a-07` or report why it cannot do so. The customer uses the resulting
Machine through the same API as a customer-created Machine. Delivery does not
install an OS. See the [provider and consumer API examples](api-examples.md).

## Design details

### API design and resource ownership

![Proposed provider and consumer resources: an assignment restricts capacity to a project; a separate allocation binds a Machine to the asset.](diagrams/resource-relationships.svg)

The arrows identify references or retained identities. The beneficiary is the
project, not a particular Machine; reserving the server creates none of the
allocation or installation resources shown below the assignment.

`spec.machineCapacityRef` names capacity in the provider namespace;
`spec.projectRef` names the beneficiary. Fleet retains their exact identities
privately. Recreating the project or registering replacement hardware under the
same name does not transfer the assignment. The operator may specify `delivery`
at creation or add it once. Neither the beneficiary nor the delivery destination
can be retargeted. Consumers cannot use delivery metadata to select an asset.

| Resource | Authority and lifetime |
| --- | --- |
| `MachineAssignment` | Provider policy for one beneficiary. It can outlive several allocations. |
| `MachineCapacity` | Provider supply and eligibility. Assignment does not override withdrawal, failed commissioning, or cleanup. |
| `Machine` and protected `MachineAllocation` | Consumer request and allocator-owned custody for one allocation. Neither is evidence of authority to install. |
| `Installation` | Separate request for work on an allocated Machine. Assignment creates no Installation. |

### Admission and status

Creating the provider object is not the point at which a reservation takes
effect. The allocator must order assignment changes and custody commits for the
same physical asset. If another project's claim wins first, the operator sees a
conflict; Fleet does not evict the holder. If assignment wins first, even a
candidate selected before the reservation cannot bind for another project.
When delivery is requested at creation, an ordinary beneficiary request must
not slip between assignment and selection of the exact delivery target.

`Assigned=True` means the allocator enforces the restriction. `Delivered=True`
means the destination Machine created for this delivery bound the exact asset;
it remains a historical result after release. A denied create or an exhausted
quota may block delivery without cancelling assignment. A timeout with no
conclusive evidence is unknown, not a denial and not a successful delivery.

### Cross-project authority and recovery

![Proposed integration components for reservation enforcement, destination creation, quota, and the common custody commit.](diagrams/integration-components.svg)

These are logical responsibilities, not separate deployment requirements.
Only delivery uses the destination create path. Both customer-created and
delivered Machines must acquire quota and pass the same custody check; the
arrows show component interactions, not the order of admission steps.

Authority to reserve supply in the provider project does not authorize a create
in the destination namespace. Fleet verifies both for delivery, then applies
the lifecycle entitlement, class, location, and quota checks to the allocation.
Before creating the Machine, Fleet retains the authorized destination, request
inputs, and delivery identity. If the response is lost, recovery must identify
the Machine created by that request, even if the customer has since deleted it.
A matching name is not proof. Fleet must not adopt a different Machine, allocate
substitute stock, or retry an ambiguous create as a new delivery.

### Release and project lifecycle

Deleting the Machine starts normal release. Until cleanup is verified, no new
request can bind the asset, including one from the beneficiary. After release,
the asset can serve that project again if it is still assigned and otherwise
eligible. Removing an assignment does not delete the customer's Machine or
make the asset clean. If the destination project disappears, provider-side
allocation, delivery, and cleanup records survive until obligations settle.
The [coordination and recovery design](architecture.md) specifies these transitions.

### Acceptance tests

Run two projects against one asset through overlapping classes. Exercise both
commit orders, quota denial, a lost create response followed by destination
deletion, and a release whose cleanup cannot be verified. Check allocation and
quota records as well as public status: a pending Machine alone does not prove
that Fleet kept exclusive custody. The [acceptance scenarios](architecture.md#acceptance-gates-not-results)
describe required observations, not tests that have passed.

## Production readiness review questionnaire

### How do operators enable or roll back the feature?

Qualify reservation enforcement on every allocator path before accepting
assignments. Enable delivery separately, after destination authorization and
create recovery have been demonstrated under distinct project identities. To
roll back, stop admitting new assignments and deliveries; continue enforcing
existing reservations and completing release. An allocator that ignores a live
reservation cannot safely serve the affected capacity.

### How can operators distinguish a blocked delivery from lost custody?

Inspect provider-side assignment conditions, the destination create receipt,
the quota hold, and the protected allocation for the exact Machine lifetime.
Track unresolved creates and custody commits separately from known conflicts,
and monitor how long release waits for cleanup. Consumer-facing diagnostics
must not disclose another project's identity or the provider inventory.

## Implementation history

The [source review](source-review.md) records the allocator and registration
paths inspected on December 3, 2026. That inspection did not exercise assignment
or cross-project delivery. Before a billable pilot, the billing owner must decide
whether idle reservation is chargeable and who may authorize delivery charges.

## Drawbacks

An assigned server may remain idle while another project's request waits. A
delivery whose create outcome cannot be recovered may also keep capacity out
of use. Releasing the reservation on a timeout would trade a visible delay for
the risk of assigning one server to two consumers.

## Alternatives

A beneficiary field on `MachineCapacity` could express reservation alone. With
one-time delivery on a second object, Fleet would still have to order the two
writes against ordinary claims on the asset. One assignment lets the operator
request both in one transition while observing their outcomes independently.
A dedicated class would change discovery, but would not exclude claims through
other classes. A second allocator would duplicate the custody decision.

## Infrastructure needed

Validation needs one provider, two consumer projects, overlapping offerings,
independent allocator writers, and a durable simulated asset. Cross-project
delivery additionally needs destination admission and a recoverable create
receipt. Until those dependencies are qualified, assignment status or a ready
controller is not evidence that a Machine can be delivered safely.
