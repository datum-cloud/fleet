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

**Member-side gap.** The commissioning member still opens one explicitly bound
retained journal and reads a single enrolled HTTPS Redfish target. There is no
runtime producer here that supplies a site worker with the authorized join of
provider project, cell, Device namespace/name and UID to enrolled endpoint,
Redfish System ID/UUID and pinned credential identity, and the matching retained
journal. The credential reader derives the Secret name from the Device rather
than accepting a caller's selector. A producer must preserve that restriction,
withdraw stale bindings, and distinguish new authority from a missing journal.
A discovery observation, assignment or heartbeat alone cannot establish this
join. Do not synthesize it from a handoff or provision per-Device manifests.
The two-Device manager test exercises route eligibility, not member dispatch,
receipt production, hardware execution or readiness.

Legacy physical snapshots without a Device UID retain their route-token check outside the commissioning profile. An explicit UID must match; a missing UID never qualifies for commissioning.

When migrating from per-Device settings to site commissioning, stop new physical submissions and keep the old manager and route running until all admitted work drains and uncertain outcomes are reconciled. This includes UID-pinned commissioning work: a Device UID does not preserve its route token across a restart or route replacement. If an outcome remains unknown, defer the cutover; do not resubmit the operation to obtain a new token. Only after the drain, replace the old settings with the site configuration and restart the manager.

Run the synthetic checks with `go test -race ./cmd/fleet-manager ./cmd/fleet-multiplane ./internal/coordination ./internal/custody ./internal/delivery ./internal/redfish ./internal/site/...`.
