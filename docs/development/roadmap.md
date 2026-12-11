# Implementation roadmap

[Documentation overview](../README.md) · [Architecture guide](../architecture/README.md)

This sequence follows the [reviewed Fleet designs](../architecture/design.md). Stage 1
is done and stage 2 is partly done. Stage 3 is partly implemented, and stages 4 to 6
are not implemented. Owned-metal qualification and rented/managed adoption can
progress independently while sharing allocation and installation contracts.

## 1. Define the service contracts

Status: done. The enhancement and the code define the contracts, and the allocator
recovers an exclusive reservation on Device custody. The Milo quota claim is
implemented and unused: no packaged mode configures a quota client.

The [Machine lifecycle enhancement](../enhancements/machine-lifecycle/README.md) defines the five
public resources, the provider-project allocation and operation records, Milo tenancy
boundaries, and recovery acceptance criteria. Its functional target uses a persistent
simulated provider; real hardware qualification remains in stage 3 below.

The decisions on API scope and field ownership, project identity, and durable
reservation and operation storage are recorded in the enhancement and the
[implementation status](README.md). Artifact retention and provider fact schemas
remain open.

Acceptance: demonstrate a recoverable exclusive reservation and quota protocol,
including two projects racing for one machine, policy withdrawal at commit,
retries, and project/object recreation. No hardware effects are needed.

## 2. Introduce inventory and observation

Status: partly done. Physical records, trusted registration, BMC discovery and
commissioning evidence exist, and capacity is offered only from that evidence.
The inventory importers were removed, so importing existing inventory and
provider state is not supported: records are created, or registered again, by
staff. Contradictions and unknown facts surface through conditions only where a
controller evaluates them.

Implement physical plans, reservations, trusted registration, and evidence
evaluation. Observe existing inventory, provider state, and active allocations
without changing them. Expose contradictions and unknown facts.

Acceptance: conflicting rack/port claims and wrong-host registration are rejected;
registering a Device does not alter power, boot, networking, or an active reservation.

## 3. Qualify provisioning and the standalone lifecycle

Status: partly implemented. Allocation, installation of a managed image, network
handoff and release with cleaning run on a persistent simulator and, in the lab,
against a Redfish emulator. Power is implemented behind a flag. Console is only a
field on the offering; no console service exists. Nothing is qualified against
physical hardware.

Integrate one execution adapter on disposable lab capacity and independent
management infrastructure. Connect class publication, shared allocation, networking,
OS installation, console/power, and release.

Acceptance: a supported non-Talos customer OS completes claim, installation,
network handoff, operation, reinstall, and release without Cluster/NodeClaim or a
mandatory ongoing guest agent. Two consumer projects share provider inventory
without double allocation. Lost responses, stale executors, access revocation,
and incomplete cleaning cannot cause duplicate effects or premature reuse.

### Device custody and operations

The [device custody and operations work](device-custody.md) replaces
per-allocation fencing with one custody record per Device, ahead of real
hardware qualification. Increment A (the control-plane foundation), Increment B
(site execution) and Increment C (the cutover) are implemented. C moves every
mode onto custody and deletes the Secret-backed path. An allocation's private
facts live on its MachineAllocation. The standalone smoke and both multi-plane
runs, local VM and Redfish, verify C. Increment D (end-to-end failure
scenarios) is implemented, and both multi-plane runs verify it.

Acceptance: the #174 acceptance tests pass, in envtest and in fresh local
end-to-end runs, with "nothing sent" proven by the lab BMC audit.

## 4. Adopt rented capacity and managed clusters

Status: not implemented.

Normalize hosting-provider facts, retain existing identities and
reservations, and compare candidate configuration with current outputs. Introduce
managed recipes, membership, consumer pool gates, and observed capabilities.
Transfer each generated output to one Fleet-controlled writer only after parity.

Acceptance: adoption causes no reinstall or silent rename; replacement uses new
claims with proven predecessor fencing; paused-rollout repair preserves each
node's admitted revision; procurement follows operator policy.

## 5. Pilot node services and regional independence

Status: not implemented.

Observe existing Private DNS deployments. Introduce a resolver NodeService as a
third producer behind a new frontend in one test cell, then enable readiness
gating and migrate the existing frontends. Coordinate runtime class installation
through OS configuration before retiring the old per-host wiring.

Acceptance: new nodes wait for every gated slot, a single failed slot degrades
without evicting tenants, rolls preserve a serving slot, drains preserve service
until tenants leave, and replacement never activates unfenced shared addresses.
Before expanding to another region, prove independent broker storage and writers
allow it to publish and serve during another region's outage.

## 6. Expand through recovery evidence

Status: not implemented.

Qualify bounded rollouts, provider failure and takeover, backup restoration,
physical maintenance, and another execution integration. Add deployment/release
automation and operational guidance for the qualified implementation.

Acceptance: recovery cannot replay stale authority, discard cleanup obligations,
or allocate quarantined capacity. Wider rollout follows demonstrated lifecycle
and failure handling rather than controller process health alone.
