# Opt-in physical commissioning

The commissioning profile narrows an existing physical route to one Device name
and UID. Both `commissioningDeviceName` and `commissioningDeviceUID` are required
to opt in. A replacement Device does not inherit the route. Enrollment alone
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

Legacy physical snapshots without a Device UID retain their original route-token check outside the commissioning profile. An explicit UID must match; a missing UID never qualifies for commissioning. A token is not restored after a process restart or route replacement, so legacy work must drain before either transition.

Run the synthetic checks with `go test -race ./cmd/fleet-manager ./cmd/fleet-multiplane ./internal/coordination ./internal/custody ./internal/delivery ./internal/redfish ./internal/site/...`.
