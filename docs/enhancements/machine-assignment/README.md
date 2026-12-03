---
status: proposed
stage: alpha
---

# Assign a provider machine to a customer project

An operator can dedicate a specific server to a customer and, optionally, put
an already allocated `Machine` in the customer's project. The customer need not
submit a request or accept a transfer. **The assignment lasts; delivery happens
once.** Neither action transfers ownership of the physical Device. This is a
proposed Metal API, not functionality verified in staging.

[API examples](api-examples.md) · [Architecture and acceptance tests](architecture.md) ·
[Staging baseline and related work](source-review.md)

## Motivation and scope

Publishing a class lets Acme ask for eligible machines. Quota caps what Acme can
allocate; it does not stop another project from taking the last server. An
operator promising Acme a specific machine needs exclusivity even while it is
idle. Sometimes the operator also needs to give Acme a usable project object
before anyone at Acme has made a request.

The unit of assignment is **one registered capacity and one beneficiary project**.
This is not a quantity guarantee, a replacement policy, a lease with automatic
expiry, or a way to transfer an active allocation between tenants. It does not
publish an offering, grant console access, bypass quota, or provision an OS.

## Product journeys

| Action | What the operator or customer sees |
| --- | --- |
| Dedicate only | The operator selects `rack-a-07` and project `acme`. Once `Assigned=True`, no other project can allocate that server, through any class. Acme sees no new Machine and consumes no allocation quota. Its ordinary eligible requests can use that stock. |
| Deliver now | The operator also selects namespace `apps`, Machine name `database-01`, and local class, profile, and location. Fleet targets *only* `rack-a-07`. Acme sees an ordinary Machine; `Delivered=True` on the provider side means the allocation committed, not that the OS booted. |
| Deliver later | The operator can add delivery once to an existing assignment. If an Acme request already won the server, Fleet cannot take it away to fulfill delivery. A blocked delivery is visible to the operator; no substitute server is allocated. |
| Quota or policy blocks delivery | The operator sees the reason. A successfully assigned server remains Acme-only. Correcting a recoverable prerequisite can resume the same delivery; a name collision never adopts an unrelated Machine. |
| Use and release | Acme chooses an Installation later through the normal API. Deleting the Machine ends this delivery; Fleet does not recreate it. After verified release the server becomes Acme-only supply again, subject to all normal eligibility checks. |
| End dedication | The operator deletes the assignment. Fleet stops new claims and waits for outstanding custody, quota and cleanup obligations. Removing the assignment never evicts Acme or certifies the machine clean. |

## API and ownership decisions

`MachineAssignment` is a namespaced provider resource. Its spec identifies the
local capacity and beneficiary; optional `delivery` specifies the consumer
Machine to create. Adding delivery is an explicit operator action, not the
consequence of importing inventory or publishing a class. Customers need no
new API or provider read permission. The allocator continues to own the
private `MachineAllocation` and Device custody. An assignment is neither.

We considered a writable project field on `MachineCapacity` plus a separate
handoff resource. That splits a single operator promise between two objects
and requires ordering their writes when the customer wants delivery immediately.
One assignment instead gives the operator a single place to see both outcomes.
A read-only capacity summary may point operators to it, but is never evidence
that allocation is authorized. A second allocator or a consumer-editable asset
selector would bypass the existing admission boundary and is not proposed.

## Rollout and readiness

1. Enforce exclusivity in **every** admission and commit path before accepting
   assignments. Qualify conflicting claims, overlapping classes and stale
   coordinators in the synthetic environment. With no assignments, ordinary
   shared supply should behave as before.
2. Pilot dedication only, then enable delivery for explicitly authorized
   provider and destination identities. Verify the customer can see the Machine
   without provider access, request a first installation, and release it. Verify
   the quota hold closes and the cleaned server is still Acme-only.
3. Monitor pending deliveries by reason and age, ambiguous creates or commits,
   and assignments waiting on release. Use provider-only audit records for
   actor and resource identities; never expose asset names or other projects
   in public capacity summaries.

To roll back, stop admitting new assignments and deliveries while retaining
exclusivity, recovery and release for existing ones. Do not downgrade to an
allocator that ignores assignments while any assignment or unresolved claim
exists. If enforcement cannot be guaranteed, withdraw the affected supply.

**Before a billable pilot:** agree with the billing owner on whether idle
dedication is billable and who may authorize delivery charges in the target
project. Allocation quota is not a billing agreement. A replacement commitment
or multi-machine reservation would need a separate product decision.

Related: [machine lifecycle](../machine-lifecycle/README.md), [capacity supply](../capacity-supply/README.md),
and [capacity publication](../../proposals/fleet-management/capacity-publication.md).
