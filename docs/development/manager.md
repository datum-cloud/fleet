# The manager

[Implementation status](README.md) · [Deployment manifests](../../config/README.md)

`cmd/fleet-manager` runs one set of controllers over every Milo project that
consumes the `metal` service. This page records what it registers and how a
project is engaged. Module versions are in `go.mod`.

## Project discovery

There is no `--project-name`. `--config` names a `FleetManager` file
(`internal/projectdiscovery`).

- `discovery.mode: milo` requires `consumerScopedProjection` with exactly
  `serviceNames: [metal.datumapis.com]`. A project is engaged while it has an
  Active, not-deleting ServiceConsumer. Watching every project is rejected.
- `discovery.mode: single` with `discovery.project` serves one named project
  through the same wiring, for standalone use and tests.
- Unknown configuration fields are rejected.

On engagement `manager.Projects` resolves the project's identity from Milo,
refuses a second cluster name for the same project lifetime, builds the
project's runtime (client, cache reader, verifier, mappers, lifecycle owners
and handlers) and registers it before it engages the controllers. When the
engagement context ends it unregisters the runtime.

Every request carries its cluster name. The reconciler looks up that
project's runtime, requires its identity to match, runs its verifier and
delegates. A request for a project that is not engaged is dropped.

A MachineAllocation lives in the provider project and is named from the
consumer project UID and the Machine UID, so equal Machine UIDs in two projects
never share one. Exclusivity belongs to Device custody, which is global to the
Device.

The provider project may also be an Active `metal` consumer. It engages with
blocked handlers, its handlers never write MachineCapacity status, and provider
events never wake it.

Leader election uses one host-cluster lease, `fleet-manager.fleet.datumapis.com`.
Only the holder reconciles. Project engagement runs on every replica, so a
standby is warm.

### Departure

A project that leaves the consumer set is no longer reconciled. The manager
does not release custody, call a provider, delete records or rewrite status,
including for a project with active custody. Queued events are dropped, and
re-engagement resumes from the retained allocations. Before it removes a
runtime, it waits for reconciliations that already acquired it, so a retained
runtime cannot start work afterwards. A handler that never returns delays
departure. Discovery clients refuse every write, and the manager adds no
ServiceConsumer finalizer.

### Readiness

`/readyz` requires discovery to have synced, every consuming project to be
engaged and every engaged project cache to have synced. It fails with
`ErrDiscoveryMisconfigured` while the metal Service is missing or its producer
project differs from `consumerScopedProjection.providerProject`. Readiness
enables no effect.

## What the manager registers

The controllers in this table are event-driven, with no periodic resync.

| Controller | Watches | Wakes |
| --- | --- | --- |
| Machine events | `Machine` | That Machine's lifecycle owner |
| Machine routes | `MachineClass`, `MachineProfile`, `Installation`, NSO `Network`, NSO `NetworkInterfaceClaim`, Milo `ResourceClaim`, `Location`, `ServiceAvailability` | The Machines that depend on the object, through reverse indexes (`routing.go`) |
| Provider events | `MachineCapacity`, `DeviceCustody`, `MachineAllocation`, `Device`, `DeviceInstallation`, `MachineOffering`, `MachineOfferingAssignment` in the provider project | The Machines of every engaged consumer, through that consumer's own runtime |
| Installation events | `Installation` | That Installation's lifecycle owner |
| Installation routes | `Machine` | The Installations of the Machine |

Public status-only updates do not wake the lifecycle owner. A dependency route
keeps the source object's UID and a routing snapshot, so an old route is
dropped when the name was recreated, and an update wakes the union of the old
and new relationships. A lookup that fails is returned as an error so the same
work item is retried.

Each handler pair is one keyed lifecycle owner per project: it runs the
coordinator before the projector for an exact request. Machines are indexed by
requested location, so a Location or ServiceAvailability change reaches every
affected Machine. The manager also runs the hardware telemetry reconciler when
`--hardware-telemetry-config` is set, and, when a provider site is configured,
the custody coordinator loop and capacity projector under the leader lease.
These poll: the hardware telemetry reconciler requeues on its configured
interval, the custody coordinator loop makes a pass every second, and
synthetic staging writes fixture discovery every minute. See
[Explicit gaps](README.md#explicit-gaps).

### Handlers

`manager.DefaultHandlers` gives each project blocked lifecycle handlers and the
requested-hardware projector. The flags in the
[status page](README.md#production-readiness) replace them: `staging.ConsumerHandlers`
installs the staging handler for every engaged consumer project, each bound to
its own client and identity, and never for the provider project.
`--synthetic-staging` accepts only networkless claims whose power is unset or
`Off`. The physical flags bind granted capacity, create power operations and
install on the boot interface and disk the capacity names; see
[routing a provider's physical devices](../operations/site-execution.md#routing-a-providers-physical-devices).

## Requested hardware

`requestedhardware.Project` is the one projection that writes
`status.requestedHardware` and `RequestResolved`, and
`manager.RequestedHardwareProjector` is its only caller. The manager builds one
per engaged project in every configuration. There is no switch to disable it.

The first exact resolution pins the profile's generation and spec digest and
sets `RequestResolved=True`. After that the snapshot is never re-resolved, and
a CRD transition rule rejects a status write that changes or removes it. A
missing, deleting or inexact profile leaves the snapshot absent and sets
`RequestResolved=False` with `ProfileNotFound`, `ProfileDeleting` or
`ProfileInvalid`. MachineProfile `cpu.cores` and `memory.capacity` are exact
values, and the allocator matches capacity only on equal cores and memory. A
MachineAllocation records the accepted class, offering and profile references
with the exact CPU and memory. See
[requested hardware](../enhancements/machine-lifecycle/README.md#requested-hardware).

## Location authority

No handler calls `internal/location` yet. The allocator matches capacity to a
Machine's `spec.locationRef` by name only, so a Location that is not `Ready`
still receives Machines. The resolver resolves a requested Location only when
the project's Location has `Ready=True` and exactly one Fleet
`ServiceAvailability` names it with `Available=True`. Missing, deleting, unavailable or ambiguous inputs fail
closed. Milo omits `observedGeneration` from mirrored Location conditions, so
it is not compared. The Milo bundle declares a Draft `ServiceConfiguration`
supporting the platform `datum-managed` location class; an environment promotes
the Service and its configuration before a Location is projected into
entitled projects.

## Admission

Two webhooks served by `fleet-registration` record the authenticated caller in
`spec.creator` on Machines and Installations, replacing any client value, and
refuse a later change. Only Machine create adds the protection finalizer.
Another webhook admits a change to `status.power` only from the manager's
identity.

The [customer preflight component](../../config/components/customer-preflight/webhook.yaml)
is built but in no root. On Machine and Installation create it resolves the
Milo consumer project, issues project-local SubjectAccessReviews as the caller
and reads the project's `metal` entitlement. It creates no claims, allocations
or operations, and a passed preflight is not a retained authorization decision.

## Allocation and quota

`internal/allocation` allocates, installs and releases through Device custody.
It writes in a fixed order: the quota claim when a quota client is set, the
MachineAllocation (create only), then the custody claim (a conditional update).
A retry finds the same allocation by name. The component identities are
separate: the Metal provider creates allocations and installations, the release
controller creates wipes, and the custody coordinator alone writes custody and
operation status. See [Device custody](device-custody.md#allocation-and-release).

`internal/milo` holds one quota claim, `ResourceClaim` named `fleet-machine-`
and a hash of the consumer project UID and Machine UID. Only a granted claim
reserves quota, and Fleet holds each claim with its own finalizer until
release. No packaged mode configures a Milo quota client, so the claim has no
end-to-end run, and planned-capacity quota holding applies only where quota is
wired.

### Network

`internal/network/nso` implements `Adapter{Check, Ensure, Release}` against NSO
`NetworkInterfaceClaim` objects. Allocation reaches it through a `Networks`
interface, and the manager watches NSO `Network` and `NetworkInterfaceClaim`.
No binary sets `Allocator.Network`, so a Machine that names an interface is
refused with `NetworkAttachmentUnsupported`. Fleet writes
`MachineAllocation.status.network.interfaces[].claim.uid`, the NSO claim's UID,
and keeps no other Kubernetes UID in a spec. See
[network attachment](../operations/network-attachment.md).

## Tests

The tests run the production wiring (`projectdiscovery.NewManager`,
`manager.NewProjects`, `manager.Setup`) over a fake provider and fake project
API servers (`internal/multiclustertest`). They cover project isolation,
departure with active custody, re-engagement, identity failures, and synthetic
staging end to end. An envtest test runs the real consumer provider against
separate API servers behind a Milo-shaped router; it needs envtest binaries and
is skipped without them.
