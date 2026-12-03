# Opt-in physical commissioning

Set `commissioning: true` on a dedicated physical manager route. This replaces
the per-Device manager settings; the strict decoder rejects those old keys.
The same configuration serves Devices placed at its inventory Site. Each needs
a fresh member fence for its provider project, cell, namespaced name and UID;
the request must name and label that same Device. A replacement cannot inherit
an old fence or admission snapshot. Synthetic enrollment cannot share this route.
Passing the route check does not bypass plan approval or custody admission. Enrollment alone
does not authorize an operation. The profile permits commissioning and a staff
Resolve-to-None decision; it does not permit wipe, general power control, or
repeating a burn-in whose outcome is unknown.

The member requires retained state bound to the same Device, UID, project and
cell. Missing or conflicting state is not an empty journal. Commissioning also
requires fresh evidence from the authenticated system that its firmware supports
both network boot and a one-time override. A fence heartbeat cannot renew that
evidence. Recovery requires the stopped fence and does not perform hardware work.

The receipt reader binds each response to a fresh challenge, the Device, system
UUID, assignment digest and boot receipt. The external producer must authenticate
the caller and make a fresh, complete observation after receiving the challenge.
Only that observation can establish that a receipt is absent. A delayed feed,
ambiguous result or unavailable source cannot establish absence or readiness.
The profile includes a reader, not a receipt producer or a hardware qualification.

The site owner publishes the approved join of provider project, cell, Device
namespace/name and UID, enrolled HTTPS target, pinned credential and journal
object UID. The physical worker and observer require that join; the credential
reader derives the Secret name from the Device, not a caller's selector.
Commissioning admission and steps use a [site-local Kubernetes status journal](../operations/commissioning-journal.md),
not the replaceable handoff. Neither discovery, a handoff nor a heartbeat can
authorize journal initialization. There is no automatic physical dispatcher.
The two-Device manager test exercises route eligibility, not member dispatch,
receipt production, hardware execution or readiness.

Legacy physical snapshots without a Device UID retain their route-token check outside the commissioning profile. An explicit UID must match; a missing UID never qualifies for commissioning.

The PXE capability and boot receipt requirements above apply to the default network-boot plan. The distinct [running-host staging plan](../operations/running-host-commissioning.md) instead qualifies a digest-pinned CPU/memory workload on an already running OS. Its worker neither offers nor proves a boot method. Both use the same custody, identity, restart journal, result validation and capacity projector.

When migrating from per-Device settings to site commissioning, stop new physical submissions and keep the old manager and route running until all admitted work drains and uncertain outcomes are reconciled. This includes UID-pinned commissioning work: a Device UID does not preserve its route token across a restart or route replacement. If an outcome remains unknown, defer the cutover; do not resubmit the operation to obtain a new token. Only after the drain, replace the old settings with the site configuration and restart the manager.

Run the synthetic checks with `go test -race ./cmd/fleet-manager ./cmd/fleet-multiplane ./internal/coordination ./internal/custody ./internal/delivery ./internal/redfish ./internal/site/...`.
