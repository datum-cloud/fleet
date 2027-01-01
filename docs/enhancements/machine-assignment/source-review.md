# Related work

The table lists the allocator and registration paths this proposal extends and
the work it must coordinate with. Neither path has an operator delivery route
today, and none of the proposed behavior has been exercised.
Neither a green build nor a ready manager proves a customer received a Machine.

| Area | Requirement and implication |
| --- | --- |
| Inventory and supply | [Registration](../../development/inventory-capacity-registration.md) does not allocate. [Commissioning-backed capacity #200](https://github.com/datum-cloud/fleet/pull/200) and [registration #201](https://github.com/datum-cloud/fleet/pull/201) connect inventory to supply. Reuse its evaluator; keep project exclusivity separate from [offer/withdraw/hold #120](https://github.com/datum-cloud/fleet/issues/120). |
| Allocation and quota | The [allocator](../../../internal/allocation/allocator.go) starts with a Machine request and claims Device custody. [Creator admission #188](https://github.com/datum-cloud/fleet/pull/188) and [quota custody #189](https://github.com/datum-cloud/fleet/pull/189) define the creator and quota checks. Extend candidate selection and the custody commit rather than creating a second allocator. |
| Work to coordinate | [Offering audiences #58](https://github.com/datum-cloud/fleet/pull/58) and [production admission #187](https://github.com/datum-cloud/fleet/pull/187) are draft proposals, not prerequisites to assume delivered. Before a pilot, qualify [trusted destination project context #254](https://github.com/datum-cloud/fleet/issues/254), [status writers #253](https://github.com/datum-cloud/fleet/issues/253), and [quota return #255](https://github.com/datum-cloud/fleet/issues/255) under deployed identities. |
