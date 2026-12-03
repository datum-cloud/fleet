# Staging baseline and related work

Read-only snapshot, **December 3, 2026, 17:44 UTC**. The [infra source](https://github.com/datum-cloud/infra/blob/a9adcca3e89d14ead6068f7ace68cc0fd4ae705d/apps/fleet-system/staging/source.yaml#L8)
tracks a mutable tag built from `feat/manual-inventory-records` ([draft PR #90](https://github.com/datum-cloud/fleet/pull/90)),
not `main`. Flux had fetched [build `2dabd5be`](https://github.com/datum-cloud/fleet/actions/runs/47163460523),
but the ready manager pod and last applied host artifact pointed to
[build `f8190eb2`](https://github.com/datum-cloud/fleet/actions/runs/47149745013).
The host rollout was waiting on `fleet-milo-configuration`. Neither a green
branch build nor a ready manager proves a customer received a Machine.

| Area | Evidence and implication |
| --- | --- |
| Inventory and supply | [Registration](https://github.com/datum-cloud/fleet/blob/f8190eb2b88175958dacf3cd7e221e38a5a385e5/docs/development/inventory-capacity-registration.md) does not allocate. [Commissioning-backed capacity #200](https://github.com/datum-cloud/fleet/pull/200) and [registration #201](https://github.com/datum-cloud/fleet/pull/201) merged into the staging branch. Reuse its evaluator; keep project exclusivity separate from [offer/withdraw/hold #120](https://github.com/datum-cloud/fleet/issues/120). |
| Allocation and quota | The [running allocator](https://github.com/datum-cloud/fleet/blob/f8190eb2b88175958dacf3cd7e221e38a5a385e5/internal/allocation/allocator.go#L248) starts with a Machine request and claims Device custody. [Creator admission #188](https://github.com/datum-cloud/fleet/pull/188) and [quota custody #189](https://github.com/datum-cloud/fleet/pull/189) landed on the staging branch. Extend candidate selection and the custody commit rather than creating a second allocator. Neither investigation found an existing operator delivery path; none was exercised live. |
| Work to coordinate | [Offering audiences #58](https://github.com/datum-cloud/fleet/pull/58) and [production admission #187](https://github.com/datum-cloud/fleet/pull/187) are draft proposals, not prerequisites to assume delivered. Before a pilot, qualify [trusted destination project context #254](https://github.com/datum-cloud/fleet/issues/254), [status writers #253](https://github.com/datum-cloud/fleet/issues/253), and [quota return #255](https://github.com/datum-cloud/fleet/issues/255) under deployed identities. |
