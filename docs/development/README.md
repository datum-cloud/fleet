# Fleet implementation status

[Documentation overview](../README.md) · [Operations guide](../operations/README.md)

This development guide records the implemented subset and its limitations.
See [build, test, and run](#build-test-and-run) for local commands and the
[implementation roadmap](roadmap.md) for proposed milestones and required evidence.

Status: public API foundation, the persistent simulator site, an
allocation and release library on Device custody, an unwired NSO network
lifecycle adapter, a Milo quota claim, and an event-only manager wiring scaffold
with an injected Machine lifecycle handler. The public allocation API uses
customer `Machine`, provider `MachineCapacity`, protected immutable
`MachineAllocation`, and `Installation.machineRef`. Authored references contain
names. A MachineAllocation names its consumer, a Milo Project or a standalone
Namespace, with a typed `consumerRef`, and its name and labels record the exact
incarnations. A packaged
standalone synthetic smoke scenario exercises local-scope contention, install
recovery, release with a wipe, and capacity reuse on Device custody. An explicit
Milo-routed synthetic staging overlay exercises event-driven Machine allocation,
contention, release, and reuse through the public project API. Production
caller-preserving allocation admission, replayable Milo event adapters, and
production provider integration are not implemented.
Inert [inventory-backed capacity registration](inventory-capacity-registration.md)
now has a stateless caller-preserving admission service that checks live
Devices, one capacity per slot through a DeviceClaim-derived name, a Device
lifecycle (`Active`, `Decommissioning`, terminal `Retired`), an opt-in Device
deletion protection component that admits deletes only for Retired Devices or
a deleting namespace, and a session-fenced default-namespace Device picker. It admits only Disabled/Retain records with cleaning explicitly
unconfigured, and governs every capacity write, status writes included; roots
that create capacity without registration do not install it. Deployment trust
inputs and live Milo acceptance remain required. Capacity named for its Device
by earlier releases is removed before upgrading and registered again after;
see [Upgrading from Device-named capacity](inventory-capacity-registration.md#upgrading-from-device-named-capacity).

[Planned capacity](../enhancements/planned-capacity/README.md) is
**implemented**. Staff register capacity for a rack slot before its server
arrives, with no Device and an expected machine profile, and reserve it for a
project. The reserved-only offering is published to that project, whose Machines
are accepted and wait with reason `AwaitingDelivery`, unbound. No mode claims
machine quota yet, so a waiting Machine holds none; see [Milo quota
claim](#milo-quota-claim). The capacity projector reports the slot's `Delivered`
condition from the Devices recorded at its DeviceClaim. Staff attach the Device
once, through the registration webhook, and enable the capacity as before; a
waiting Machine then binds it. A DeviceClaim that capacity names cannot be
deleted. The
[enhancement](../enhancements/planned-capacity/README.md#implementation-history)
lists what is not yet done.

[Device custody and operations](device-custody.md) is **implemented** through
Increment C, the cutover. Every mode allocates, installs and releases on
`DeviceCustody`, with the custody coordinator as its only writer. The
Secret-backed coordinator, its private records and the old executors are deleted,
and an allocation's private facts live on its MachineAllocation. The standalone
smoke and both multi-plane runs verify it. The end-to-end failure scenarios
(Increment D) are implemented, and both multi-plane runs verify them.
The [power kind's control plane](device-custody.md#device-power-operations)
is implemented on the same custody. The allocator creates power operations for
a Machine's lasting power setting and its restart requests, and BMC discovery
reads the power of an allocated server every five minutes.
[Management sessions](device-custody.md#device-management-sessions) are
implemented on the same custody: the kind, the stop rule for stoppable kinds,
the site's relay endpoint, the site worker, and progress results that publish
a session's connection. The Fleet provider for Metal creates them for a
customer's `MachineManagementSession`.
[Operation outcomes](device-custody.md#operation-outcomes) are implemented:
the coordinator records how each install, wipe, disk wipe, burn-in and BMC
reset ended, and every kind's final power reading, on custody and on the
operation's status. The Installation maps an install's outcome to its own, and
the Machine's OS status reads them; see
[how an Installation ends](#how-an-installation-ends). From the same outcomes
the coordinator records [what is on each server's boot
disk](device-custody.md#what-is-on-the-boot-disk), held or free, and the server
summary publishes it.

The [server status summary](server-status.md) is **implemented and verified
against envtest**: a read-only `ServerStatus` per physical server, written by
the capacity projector's identity after each capacity pass, with the nine
lifecycle stages, health with reasons, the next step and who holds the server.
It is not yet verified in a live Milo environment, and the staff UI does not
read it yet.

[Asset notes](asset-notes.md) are **implemented**: an immutable `AssetNote`
about one physical record, whose author admission sets from the caller, listed
by field selector on its target and described in activity. Only the note admin
role deletes one. No portal writes notes yet.

[Recovering a stranded server](../operations/site-execution.md#recovering-a-stranded-server)
is **implemented and verified against envtest**: a staff `DeviceReleaseRecovery`
that the release controller decides from live reads, wipes with its own
`DeviceWipe`s, and finishes the release with, for a server whose release
stopped, that is held for an ended allocation, whose custody was lost while
its release was asked for, or whose project departed. A late claim is undone
from watches when custody shows nothing ran since it. A server bound
allocation-only is not covered. The [Redfish lab acceptance](../operations/redfish-lab.md#acceptance-phases)
keeps the ordinary release wipe, and on a later cycle of the same server
strands a release with `WipeFailed`, refuses a recovery with a stale fence,
and recovers the server; no run of it has passed yet. No portal creates recoveries
yet, and no run on a physical site has verified one.

[Wiping a free server](../operations/site-execution.md#wiping-a-free-server) is
**implemented and verified against envtest**: a staff `DeviceWipeRequest` that
the release controller accepts only for a server nobody holds and no record
shows in a customer's use, wipes with up to three ordinary `DeviceWipe`s, and
ends `Succeeded` only once custody shows its wipe as the server's current
proof. That proof clears `WipeRequired` and `WipeProofEnded`, and the
allocator's clean handoff accepts it. The staff portal's server page creates
requests. No run on a physical site has verified one.

[Erasing drives behind a RAID controller](../operations/https-install.md#drives-behind-a-raid-controller)
is **implemented and unit tested** against a fake BMC: discovery records a
drive behind a RAID controller, a cleaning rule for that attachment plans a
BMC `SecureErase`, the site sends it while its installer holds the server and
waits for the task, and custody proves the drive only from a completed task. It
has not run on a physical server.

[OS images and bootstrap data](machine-images.md) has its image catalog
**implemented**: a provider-published, digest-pinned `MachineImage` that
admission resolves through a publication record and checks against the
server's architecture and firmware mode. A new definition must carry an
[image label](machine-images.md#image-labels), which the Installation keeps
after the image is gone. The manager can install a customer's
[SSH public keys](machine-images.md#ssh-public-keys) and report the login, but
the cloud portal asks for them when it installs. The CRD takes them only with
`bootstrapConfigRef.name: ssh-authorized-keys`. The simulator uses the sealed
bootstrap store. Federation and guest seed delivery are exercised only by
isolated tests, not enabled in deployments.

The opt-in [multi-plane acceptance harness](../operations/multiplane.md) composes
the [local VM site](../operations/local-vm.md) with native Milo project APIs, the
custody coordinator, and actual Karmada delivery. On the selected cell the site
runs as [one Flux-owned site process](../operations/site-execution.md).
Each local cluster's [Flux](../operations/gitops.md) installs Milo, Karmada and the site from
an OCI artifact staged from the checkout. Run it
with `task multiplane:acceptance`. Its exit codes, bounded phases and sanitized
`evidence/` directory are documented there; `task multiplane:test-harness` runs its
offline tests, which CI also runs. The run passes every phase on custody. The
Redfish site workers (`internal/site/redfishwork`) read each
Device's own credential and connect only to its approved TLS key.
[Redfish-mode acceptance](../operations/redfish-lab.md)
(`task multiplane:redfish-acceptance`) exercises them against the unmodified DMTF
Redfish Interface Emulator and a lab-only libvirt adapter, and that run passes
every phase on custody too. They are not qualified against a physical BMC or server, and the
production manager does not use them.

The [BMC session data path](bmc-session-datapath.md) is **implemented and
tested in process**: the customer's connector, the session relay, the site
gateway, and the virtual Redfish service it serves. A site with its
[relay flags](../operations/bmc-session-relay.md) set runs it for each session,
and `config/components/bmc-session-relay` packages the relay.

The customer's [BMC management session API](bmc-management-sessions.md) is
**implemented behind a flag and verified end to end** in the standalone smoke:
`MachineManagementSession`, the session profiles on an offering, admission and
status in fleet-manager with `--management-sessions`, the connection joined
from the operation's progress and the site's relay endpoint, the session
roles, and the connector's use of the API through datumctl or a kubeconfig.
The `datumctl metal` plugin's `power`, `boot` and `bmc` commands, its Bare
Metal access check and its release workflow are **implemented and tested
against a simulated session**; no release has published the plugin yet.
Its OS install commands, `images`, `install`, `reinstall` and
`installations`, are **implemented and tested against a fake project API
and an envtest API server with the packaged CRDs**,
as [OS installs from the plugin](bmc-management-sessions.md#os-installs-from-the-plugin)
describes. With `--ssh-key`, the plugin sends the keys with the fixed
`bootstrapConfigRef.name: ssh-authorized-keys` the CRD requires.
The smoke's `session` phase opens a session with the real connector, power
cycles the simulated server, sets a one-time network boot, and deletes the
Machine, which stops the session before the release's wipe. No physical site
has served a session yet.

Machine and Installation creator admission is **implemented** and not packaged in any root.
Two webhooks that the registration server serves record the authenticated
caller in each request's `spec.creator`, replacing any value the client sent. An
Installation retains its own caller, not the Machine's creator. Only Machine
create adds the Machine protection finalizer. The webhooks refuse a caller
without a Milo project context and any later change to the creator, and a CRD
rule keeps the creator unchanged if the webhooks are bypassed. Tests against a
real API server verify it. No handler reads the creator yet, and no Machine
without one is refused. See the [production admission
proposal](https://github.com/datum-cloud/fleet/pull/187).

The independent [customer preflight component](../../config/components/customer-preflight/webhook.yaml)
is implemented but not in any deployment root. On Machine and Installation
CREATE the registration server resolves the authenticated Milo consumer project,
issues project-local SubjectAccessReviews with the original username, UID,
groups and extras, then reads that project's cluster-scoped `metal` entitlement.
It requires Active phase, the canonical Metal service, and current-generation
Ready=True and Suspended=False evidence. Missing or stale evidence, a provider
project, or a changed project lifetime fails closed. Machine creation checks
create and named local class/profile use; Installation checks create, install on
the named Machine and use of the named local image. Networks, initial installs,
powered-on requests and references to a bootstrap Secret are not admitted by this
component. It creates no claims, allocations or operations, including on dry-run. The
registration identity would need project-scoped review creation and entitlement
read access, verified root API-server routing, and webhook TLS trust before use.

**Not execution authority:** a passed preflight is not a retained authorization
decision. Physical manager startup rejects synthetic mode, and physical catalog
publication alone does not install customer lifecycle handlers.
`--physical-customer-lifecycle` installs them: the Machine handler binds granted
capacity and the Installation handler creates the allocation's one
`DeviceInstallation` and reports its result, as the
[site guide](../operations/site-execution.md#routing-a-providers-physical-devices)
describes. That path takes the Installation's accepted create as its
authorization and holds no quota claim. A stricter design would resolve the retained caller's **current** identity and groups; check
source grants on verified provider offering/profile/image provenance, effective
assignment or reservation, location and namespace lifetime and suspension; and
fence revocation against bind. After the Machine has a UID, acquire its exact
Milo quota claim and retain custody through release: a summary Granted condition
alone is insufficient without the matching one-machine allocation. Installations
must verify the target Machine/allocation incarnation, retained capabilities and
predecessor rather than acquire a second Machine quota claim. The create webhook
cannot do this atomically with a later controller write. Neither component grants
permission to turn on the physical allocator or installer.

Local checks: `go test ./internal/registration ./internal/milo ./cmd/fleet-manager`
and, with `KUBEBUILDER_ASSETS` set, `go test ./internal/machineadmission`.

Production Kustomize roots now package the implemented manager, admission, API,
Milo IAM, service, and quota boundaries; packaging is not runtime readiness.

## API group naming

The additive [shared hardware catalog](hardware-catalog.md) implements
Manufacturer/DeviceType records and denial-aware staff readers under the
provenance-free inventory contract. New registrations can select catalog models;
external import and existing-device migration are deferred. Templates never modify
installed assets.

The allocation APIs now use `metal.datumapis.com/v1alpha1`. Milo registers the
Bare Metal service as `metal`; entitlement and location-availability readers use
that reference. Physical Device references use `fleet.datumapis.com`, which
holds the operator-written physical inventory kinds and the device-operations
kinds. The [API boundaries](../architecture/README.md#api-boundaries) table
lists every packaged kind, including the coordination group, with control-plane
placement and rollout constraints. Group renaming does not migrate stored
allocations or establish live acceptance.

## Allocation API migration

The implemented alpha surface follows the current machine-allocation proposal:

- consumer projects create `Machine` objects with required
  `machineClassRef`, `machineProfileRef`, and `locationRef` names;
- provider projects publish `MachineCapacity` objects named for their
  DeviceClaim, the rack slot, whose `deviceRef`, set at registration or once
  by a later attach and then immutable, names the separately owned physical
  inventory record;
- Fleet owns `MachineAllocation` records in the provider project. Each is named
  `alloc-` and 16 hex characters of the SHA-256 of the consumer UID and
  the Machine UID, its spec is immutable, and `Released` is terminal; and
- `Installation` names its Machine and, for reinstalls, the preceding
  Installation. A MachineAllocation records the exact Machine, project and Device
  incarnations, so authored specs and status expose no Kubernetes UIDs.

CRDs, Go types, scheme registration, IAM ProtectedResources and roles, manager
watches and routes, quota labels, standalone fixtures, and smoke assertions use
those names. The MachineAllocation is the stored record, and no customer role can
write it. Fences are Device custody's, not an epoch or token in a record; see
[Device custody](device-custody.md#cutover-increment-c).

## Requested hardware

MachineProfile `cpu.cores` and `memory.capacity` are exact values: a positive
integer and a positive integer byte quantity. The former min/max shapes were
removed as a breaking `v1alpha1` change with no conversion or migration. Stored
profiles with the old shape must be recreated before upgrading. The allocator
matches capacity only when the observed cores and memory equal the request.

A MachineAllocation records the accepted class, offering and profile
references, with the exact CPU and memory it allocated against. Fleet keeps no decoder or release
path for older record shapes, because the Secret-backed records are deleted. See
the [MachineProfile notes](../enhancements/machine-lifecycle/README.md#machineprofile).

Its `spec.authority` names the manager that made it: `physical-manager:` on
physical servers and `synthetic-staging:` on simulated ones, followed by the
project in `principal` and the Machine's namespace and name in `decision`. It
does not name the user who created the Machine, because the manager cannot tell
whether `spec.creator` was verified. The spec is immutable, so an allocation
made on a physical server before `physical-manager:` existed still says
`synthetic-staging:`. Nothing decides on the stored value: that allocation binds
and releases like any other. To tell a physical allocation from a simulated one,
do not rely on this field alone.

`requestedhardware.Project` is the one projection that writes
`status.requestedHardware` and `RequestResolved`, and
`manager.RequestedHardwareProjector` is its only caller. `cmd/fleet-manager`
builds one projector per engaged project, bound to that project's identity and
client, in every configuration, including the default one whose lifecycle
handlers are blocked. There is no second writer and no switch to disable it.

The projector reads the Machine and its profile from the project cache. The first exact resolution writes
`status.requestedHardware` with Machine generation, profile generation, and
spec-digest provenance, and sets `RequestResolved=True`. After that the snapshot
is never re-resolved, and a CRD transition rule rejects status writes that
change or remove it. A missing, deleting, or inexact profile leaves the snapshot
absent and sets `RequestResolved=False` (`ProfileNotFound`, `ProfileDeleting`,
or `ProfileInvalid`). Unknown read results are retried.

The synthetic staging handler and the standalone runner carry the snapshot
forward. Staging rejects a conflicting recreated profile with
`RequestedHardwareConflict`. The behaviour needs only an engaged project; allocation,
providers, and quota are not required. Tests cover CRD
validation and CEL pinning with the API server's validators, resolver
provenance, missing and invalid profiles, post-acceptance profile changes,
inert-mode wiring, and staging and standalone carry-forward. See
[requested hardware](../enhancements/machine-lifecycle/README.md#requested-hardware).

The two writers of a bound Machine's status, the synthetic staging handler and
the standalone runner, write `status.storage` from the allocation's pinned
drive manifest. No other writer sets it. Each manifest drive is one row, named
as in the manifest, with its size and a type of `NVMe`, `SSD` or `HDD`. The
allocation's one install target marks the boot drive only when it is a
`serial:` target that matches exactly one manifest drive. A plain target name
agrees with the site's enrolled disk by name only, so it marks none, as the
design decided. No target, several, or no single match marks none. The boot
drive is listed first, then the rest in manifest order. An allocation-only
Machine pins no manifest and gets no `status.storage`.
`status.allocatedHardware.hardware` no longer carries disks; the allocation
and MachineCapacity keep theirs. The CRD prunes any field other than `name`,
`sizeBytes`, `type` and `boot`, so no serial number reaches the Machine, and
refuses two boot drives. Bays and drive health are not implemented. See
[drives](../enhancements/machine-lifecycle/README.md#drives).

The same two writers set `status.addresses` from the bound Device's
`spec.addresses`, read from the Device on every pass rather than from the
allocation. A Device change already wakes the consumer's Machines, so a
renumbering shows without a Machine event. Each address becomes a bare IP, a
prefix length, a family and the primary mark; the source interface name stays
on the Device. The list is sorted primary first, then IPv4 before IPv6, then by
address, so an unchanged list writes nothing. It is set on every Machine that
holds a server, adopted and allocation-only ones included, and cleared once
the Machine holds no server or its release starts. `status.network` stays the
network owner's attachment report and is not filled from it.
`datumctl get machines` shows the first address in its Host Address column.

While a deleted Machine's release runs, the synthetic staging handler also
writes `status.release.erase.step` and each listed drive's `erase` from the
allocation's current release wipe, by drive name. It copies the wipe's
`progress.drives` and maps its step to `Preparing`, `StartingEraser`,
`Erasing` or `Verifying`, only at the fence custody names. Before a fence's
first report every planned drive reads `Pending`. Only a succeeded wipe whose
Cleaning gate custody closed marks every planned drive `Erased`. A failed,
cancelled or refused wipe removes every drive's `erase`, because no wipe
result names a failed drive, so `Failed` is never set. A staff recovery's own
wipes are not shown. The status is written in the same write as the release's
`Ready` condition, only on a change, and gates nothing. The manager watches
DeviceWipes through the release controller's cache to wake the consumer's
Machines. The standalone runner does not write it. See [erase progress during
release](../enhancements/machine-lifecycle/README.md#erase-progress-during-release).

## Multi-project discovery

`cmd/fleet-manager` runs one set of controllers over every project that
consumes the metal service, through `sigs.k8s.io/multicluster-runtime` and the
service catalog's consumer provider (`internal/projectdiscovery`). There is no
`--project-name`; `--config` names a `FleetManager` file.

- **Discovery.** `discovery.mode: milo` requires `consumerScopedProjection`
  with exactly `serviceNames: [metal.datumapis.com]`; watching every project is
  rejected. A project is engaged while it has an Active, not-deleting
  ServiceConsumer. `discovery.mode: single` with `discovery.project` serves one
  named project through the same wiring, for standalone use and tests. Unknown
  configuration fields are rejected.
- **Per-project runtime.** `manager.Projects` is the Aware that discovery
  engages through. On engagement it resolves the project's identity from Milo
  (`ResolveProjectIdentity`), refuses a second cluster name for the same
  project lifetime, builds the project's runtime (client, cache reader,
  verifier, mappers, lifecycle owners, handlers), registers it, and only then
  engages the controllers. When the engagement context ends it unregisters the
  runtime.
- **Requests.** `ProjectRequest`, `RouteRequest`, and `ProviderEventRequest`
  carry the cluster name. `ClusterProjectReconciler` and
  `ClusterRouteReconciler` look up the runtime for that name, require
  `SameProject` against its identity, run its verifier, and delegate to the
  existing `ProjectReconciler` and `RouteReconciler`. A request for a project
  that is not engaged is dropped with no effect.
- **Allocations.** A MachineAllocation lives in the provider project and is named
  from the consumer project UID and the Machine UID, so equal Machine UIDs in two
  consumer projects never share one. Exclusivity belongs to Device custody, which
  is global to the Device and so spans consumers.
- **Handlers.** `manager.DefaultHandlers` gives each project blocked lifecycle
  handlers and the requested-hardware projector. `--synthetic-staging` uses
  `staging.ConsumerHandlers`, which installs the staging handler for every
  engaged consumer project, each bound to its own client and identity, and
  never for the provider project. What each project sees and may acquire
  comes from the provider's assignments; see [Provider offerings and
  consumer access](provider-offerings.md). Provider events (capacity, custody,
  allocation, Device, offering and assignment changes) wake the Machines of
  every engaged consumer through that consumer's own runtime.
- **Provider as consumer.** The synthetic provider project may also be an
  Active metal consumer. It engages with `DefaultHandlers`; its runtime maps
  only its own Machines, its blocked handlers never write MachineCapacity
  status, the publisher never writes into it, and provider events never wake
  it.
- **ServiceConsumer filtering.** The consumer provider enqueues every
  ServiceConsumer in the producer project under its own key, filters by
  service only inside its reconcile, and returns an error on the first failed
  engagement. One failing project was therefore retried by every key.
  ServiceConsumers carry no service label and declare no selectable fields, so
  the provider-project cache wraps ServiceConsumer informers and drops events
  for other Services (failing open while the Service is unresolved). An
  engagement failure is retried by the metal consumers' keys with
  controller-runtime's per-key exponential backoff.
- **Departure.** The manager stops reconciling a project that leaves the
  consumer set. It does not release custody, call a provider, delete records,
  or rewrite status, including for a project with active custody. Its
  deadlines and queued events are dropped, and re-engagement resumes from the
  retained allocations. Unbinding drains direct, dependency-route,
  provider-event, and staging-publisher reconciliations that already acquired
  the runtime before removing it from the registry; a retained runtime pointer
  cannot start work after that barrier.
  A blocked in-flight handler therefore delays completed departure rather than
  falsely reporting it. This fixes an inherited race where informer removal and
  registry removal could finish while a handler could still write. It does not
  roll back effects already admitted before departure. Regression tests block a
  handler explicitly and assert the barrier, in addition to the active-custody
  no-write/no-release test.
  Re-engagement also drains the previous runtime before publishing either
  registry entry, so a new lifecycle owner's independent request locks cannot
  overlap old work. The wait never holds the registry mutex. After waiting,
  engagement rechecks both the cluster pointer and project-lifetime ownership;
  a concurrent successor must itself drain, and a conflicting route is refused.
  Cancellation aborts the waiting engagement without publishing its runtime or
  engaging its controllers. An already initiated drain continues to completion;
  it is not rolled back into an active runtime. Cancellation retires the prior
  entry after its drain completes, without removing a concurrent successor.
  A handler that never returns still prevents safe replacement; cancellation is
  not evidence that its effects have stopped. Deterministic direct/routed replacement,
  cancellation, stale-pointer, registry-revalidation and concurrent engagement
  tests cover these process-local barriers, not distributed site fencing.
  A per-cluster-route engagement gate also serializes publication through the
  entire downstream controller setup call and failure cleanup. Draining alone
  was insufficient: a paused predecessor's setup could otherwise resume after
  its successor and replace the successor's controller watches. The gate is
  acquired after effect-free runtime construction; waiting is context-cancellable
  and never holds the registry mutex. Cancelling a waiter does not stop the
  current runtime. Gates are reference-counted and removed after their last
  holder or waiter leaves; unrelated routes remain independent. Project-lifetime
  conflicts across routes are still checked under the registry mutex.
  Each published runtime owns a child engagement context, cancelled when its
  drain begins. This cancels partial downstream engagements on failure and invalidates
  the old context even when replacement uses the same cluster implementation.
  Cancellation starts draining immediately, but cleanup cannot remove lifetime
  ownership or admit a successor until downstream setup returns and admitted
  handlers finish. A downstream call that ignores cancellation therefore blocks
  that route rather than allowing an unfenced successor. A setup that returns
  nil after cancellation is reported as cancelled, not successful engagement.
  Cleanup under an already-held gate uses a separate internal path, avoiding
  recursive locking; stale cleanup can only cancel and remove its own runtime.
  Downstream setup may read the registries and engage another route. Synchronous
  recursion back into a held route with the supplied context is rejected with
  `ErrProjectEngagementReentrant`, including cycles through another route.
  Nested setup also refuses to wait on any other occupied route in this registry,
  preventing two concurrent callbacks from deadlocking by requesting each
  other's routes. Ordinary independent callers still wait cancellably.
  Callbacks must propagate that context rather than create a detached context
  and synchronously wait on their own engagement. Deterministic regressions
  cover blocked setup, direct/dependency handlers, failed/cancelled setup,
  cancelled waiters, cross-route lifetime transfer, stale cleanup, unrelated
  progress, reentrant setup and same-implementation context replacement.
- **Observational discovery.** The provider declares no managed resources,
  teardowns, or suspend hooks, so it adds no ServiceConsumer finalizer. Its
  discovery clients refuse every write. The library would otherwise patch
  `Paused=True` on a suspended ServiceConsumer even with no hooks; the manager
  drops that patch, because Fleet implements no suspension.
- **Leader election and engagement.** One host-cluster lease
  (`fleet-manager.fleet.datumapis.com`); only the holder reconciles. Project
  engagement runs on every replica. As in Compute, the provider's `Start` is
  hidden from `mcmanager` (which would leader-gate it) and re-added once to the
  always-running group. Unlike Compute, this is done for every
  `ProviderRunnable`, so the consumer provider is not started twice.
- **Readiness.** `/readyz` requires discovery to have synced, every consuming
  project to be engaged, and every engaged project cache to have synced. It fails with `ErrDiscoveryMisconfigured`
  while the metal Service is missing or its producer project differs from
  `consumerScopedProjection.providerProject`. The former integration gate, which
  failed unless synthetic staging was on, is removed. Removing it enables no
  effect: without a provider every lifecycle handler stays blocked.
- **Module versions.** Fleet uses the versions Compute uses:
  `sigs.k8s.io/multicluster-runtime` v0.25.2, `go.miloapis.com/milo` v0.36.9,
  `go.miloapis.com/service-catalog` v0.14.6-0.20261023171130-8c647a6f552b,
  `sigs.k8s.io/controller-runtime` v0.25.2, and Kubernetes libraries v0.37.1.
  This raised Fleet's controller-runtime (v0.24.1), Kubernetes (v0.36.1), Milo
  (v0.32.5), and service-catalog (v0.13.1) versions. Milo v0.36.9 itself
  requires controller-runtime v0.25.2 and Kubernetes v0.37.1.

Tests run the production wiring (`projectdiscovery.NewManager`,
`manager.NewProjects`, `manager.Setup`) over a fake provider and fake project
API servers (`internal/multiclustertest`) whose writes produce watch events.
They cover:

- no provider: two projects with identical Machine names and UIDs each pin from
  their own profile, with no allocation, finalizer, lifecycle condition,
  or Installation change;
- project isolation: an event wakes only its own project, and scoped reads cannot
  cross projects;
- departure with active custody, re-engagement, restart with a replaced
  profile, and identity failures (unknown project, two clusters for one
  lifetime, project recreated while engaged);
- synthetic staging end to end: allocation only in the publication consumer,
  with another engaged project untouched.

Allocation tests cover custody and installation scoping with equal Machine UIDs
in separate project lifetimes. An envtest test runs the real consumer provider
against separate API servers that serve every watched kind, behind a Milo-shaped
project router, with a real host lease. It needs envtest binaries and is skipped
without them.

## Location authority

`internal/location` uses the existing Milo location contract shared by Compute,
NSO, and DNS. It resolves a requested project-visible `Location` only when that
projection has `Ready=True` and exactly one Fleet `ServiceAvailability` names
the location with `Available=True`. Missing, deleting, unavailable, or ambiguous
inputs fail closed. The retained MVP authority contains the project-visible
Location UID and a semantic digest of both projections.

Milo legitimately omits `observedGeneration` from mirrored Location conditions,
and mirrored ServiceAvailability status can retain its root object's generation;
neither value is compared with the project-local generation. Canonical root UID
provenance, expiring health receipts, and a platform-wide runtime availability
contract are production-hardening opportunities. They are not prerequisites for
the MVP because the existing platform contract treats ServiceAvailability as a
service rollout declaration rather than a renewable health lease.

The event-only manager indexes Machines by requested location and watches
both Location and ServiceAvailability objects. Semantic updates and deletes
therefore route every affected claim through its existing durable work key;
there is no periodic location resync. This implements resolution and event
routing, not the production claim handler that invokes it. Without those
production handlers and authorities, the manager's lifecycle handlers stay
blocked; readiness reports only discovery and cache health.

The Milo bundle declares a Draft Fleet `ServiceConfiguration` supporting the
platform `datum-managed` location class. Draft is intentional: an environment
must explicitly promote both the Service and its configuration before a
ServiceAvailability can project a Location into entitled projects.

## Standalone synthetic smoke environment

`cmd/fleet-standalone-smoke` is a test-only, phase-oriented harness around the
allocation library on Device custody. The packaged fixture uses two Kubernetes
namespaces as project stand-ins and one synthetic `us-central-1` machine with 24
cores and 128Gi of memory. A coordinator Deployment runs the custody loop, and
the simulator is the only site. The allocate phase allocates for one claim, and leaves the competing claim pending.
The install phase admits one exact digest-pinned `DeviceInstallation` through the
simulator and is idempotent across worker and simulator restart. A bounded
reinstall phase uses a distinct Installation naming the initial Installation as
its predecessor, retains the same allocation, and recovers the same successor
operation across retries and restart. An unknown result keeps readiness unknown
and the Device held. The release phase wipes the Device with a `DeviceWipe`, under
a fence above both installations, before the waiting claim is allocated.

The phases run as the Metal provider, with the custody coordinator's and the
release controller's tokens in their own clients, so each write carries its
component's identity. The harness is the designated writer for the synthetic
capacity conditions and the public fixture status, because the capacity projector
is not wired. It does not patch custody or operation status, strip finalizers, or
use public status as authority. The simulator runs under an explicit non-root
UID/GID, no volume, and a group-readable runtime-only bearer
Secret; its admin listener is off. Docker bases are digest pinned, and the smoke
script derives a source-specific local image tag and verifies the running
workloads use it with pulls disabled. That identity commits to HEAD, its tree,
the tracked diff, and untracked file contents; a CI regression test proves
distinct clean commits produce distinct IDs.

This is not the proposal acceptance environment. Namespace stand-ins do not
model Milo project APIs, caller identity, IAM, entitlement, quota, purge, or
same-named `default` namespaces. No interface is requested, so network and
address output is blank and no NSO/IPAM/Galactic behavior is claimed. See
[`docs/operations/standalone-smoke.md`](../operations/standalone-smoke.md) for the runnable scenario.

Standalone-only Kustomize roots mark every rendered object with
`fleet.datumapis.com/standalone-only: "true"`. CI discovers and builds every
Kustomization below `config/`. For every root except the explicitly designated
standalone and simulator definition roots, it resolves the complete local
resource/component graph, including deprecated bases and external generators,
and rejects any transitive reference to either protected source tree. Remote
resource-producing references and unauditable Helm generation fail closed.
References must use plain local relative-path syntax and remain inside the
audited config tree both before and after symlink resolution, preventing remote
repo grammar from being disguised by a local shadow path. It also parses
rendered objects structurally: annotations are checked by GVK and metadata,
Secret data is decoded before comparison, and effective RBAC
permission and subject sets are compared without relying on rule layout,
duplicates, or mutable object and subject names.
ConfigMap payload text is not treated as a credential. Hermetic adversarial
fixtures cover direct, nested, generated, copied, renamed, and malformed inputs,
including paths containing spaces. This is a packaging boundary, not an
authorization mechanism; production overlays must never consume these fixtures.

## Event-only manager scaffold

`internal/manager` defines project-lifetime work keys, exact reverse indexes,
semantic predicates, dependency event mappers, thin claim/installation/projector
reconciler surfaces, a replayable external-event contract, and a one-shot
freshness deadline scheduler. Queue keys include the Milo authority ID, root
Project UID, namespace, name, and object UID. Equal names or UIDs in separate
project lifetimes cannot share work.

The manager uses a controller-runtime cache with an explicitly non-nil zero
`SyncPeriod`. It is scoped by Milo's project control-plane URL and contains
public Fleet, NSO, quota, entitlement, and Namespace resources. Reverse indexes
are registered on that cache. Leader election uses the management-cluster
configuration. Dependency mappers use exact field indexes and do not perform
unqualified application Lists. Public status-only updates, including status written by an
external actor, do not feed the lifecycle coordinator; external facts that must
drive lifecycle work require an owned dependency resource and route.
Claim and Installation spec generations, labels, annotations, finalizers, and
deletion changes do feed it. Provider observations belong on dependency
resources: semantic Machine status changes use the dependency route rather than
turning public claim status into authority. Freshness expiry uses a replaceable
one-shot deadline, not a periodic resync.
Dependency events enter a typed route workqueue before reverse-index lookup, so
a cache read or List failure is retried as the same source event instead of being
mistaken for an empty target set. Every direct and routed handler also verifies
the configured Project lifetime through an injected trusted verifier.

The manager has no production lifecycle handler. Allocation, installation and
release are the `internal/allocation` library on Device custody, which the
synthetic staging handler, the standalone smoke and the multi-plane runner call.
The Machine handler and Milo lifecycle bridge of the Secret-backed design are
deleted. A production handler needs the inputs the manager cannot get from
watched objects: the create-time caller identity, protected publication
provenance, and a trusted Machine observation time and location. The manager
binary therefore instantiates no handler, and lifecycle handlers stay blocked. An
environment must provide those inputs plus the Milo admission fence and quota
custodian before enabling effects; controller credentials, annotations, public
status, and synthetic timestamps are not accepted substitutes.

Every dependency route now retains the source object's UID and exact routing
snapshot. Non-delete work checks that UID against the current named object; if a
queued name has been recreated, the old route is discarded and the replacement's
Add event owns its new lifetime. Delete/tombstone work instead resolves the
retained old-UID edges from its snapshot even if same-name recreation occurs
before reconciliation. Update events enqueue the deduplicated union of old and
new snapshots, ensuring both lost and gained selector or label relationships are
reconciled. Missing
project wiring is returned as an error so controller-runtime retains the exact
queue item under its bounded rate limiter. It is never converted into successful
pending work and silently dropped.

Claim work and Installation work each have one keyed lifecycle owner shared by
their direct, dependency-route, and deadline controllers. For an exact
ProjectRequest, that owner serializes the coordinator before the projector. The
coordinator alone may schedule or cancel a one-shot evidence deadline; expiry is
fed back through a typed controller source to the same owner. Projectors cannot
schedule work, and no separate projector controller can race the coordinator.
Both schedulers are manager-owned runnables: cancellation atomically stops and
drains timers, waits for any in-flight emission, and prevents post-stop work.
Informer initial Add processing reconstructs still-relevant deadlines after a
fresh process starts.

The setup watches the implemented Fleet resources, NSO Network,
NetworkInterfaceClaim and NetworkInterface resources, Milo quota claims, and the
reviewed ServiceEntitlement shape. External IAM, project-lifecycle, catalog, and
site sources must provide durable cursor/replay or materialize watched state;
a lossy channel is not sufficient. Business pending states wait for their next
dependency event and do not return a timed requeue. The one exception is an
Installation whose finished result waits for its site to say
[whether SSH was tested](machine-images.md#what-the-installation-reports): its
coordinator names a deadline, and the Installation's own controller handles it
again then.

External replay persists the entire returned batch before committing the
source-provided next checkpoint; event sequence identities are never treated as
cursors. Empty batches may still advance a source checkpoint. Watched deliveries
likewise carry an explicit post-event checkpoint. A crash after any persistence
but before the batch commit replays the same idempotent inbox writes. Pending
inbox work remains replayable until a consumer durably processes it and
acknowledges its receipt. This increment implements and tests those runner and
drain contracts; the production durable inbox, consumer, and live stream adapters
remain integration-owner responsibilities.

`cmd/fleet-manager` discovers every consuming project, resolves each project's
exact lifetime from Milo, derives each routed Milo REST host from an
environment-owned project kubeconfig template, keeps leader election on the
management cluster, and starts the event graph. Its
readiness reports discovery and cache health only. Its
production handlers deliberately perform no lifecycle or provider effects until trusted create-time
caller/finalizer admission and live, replayable Milo adapters are supplied. A
watch controller cannot recover the original `user.Info` or atomically capture
it after object creation, so this increment does not fabricate that authority
with annotations or controller credentials.

The [physical-only staging publisher](../operations/site-execution.md#routing-a-providers-physical-devices)
can publish classes and profiles without composing a customer allocation handler.
The opt-in `--synthetic-staging` mode is a temporary acceptance boundary. It
accepts only networkless claims whose power is unset or `Off`, places each on
capacity in the Machine's own Location,
synthesizes clearly labelled admission and provider evidence, and uses the same
allocation library on Device custody as the standalone smoke. The manager also
runs the custody coordinator loop and fixture discovery under its leader lease.
It is event-driven: claim, class, profile, Machine, namespace, and deletion
events route exact work; it adds no periodic re-sync. One synthetic Machine is
exclusively bound, competing claims remain pending, release must complete before
finalizer removal, and release wakes waiting claims for reuse. Only the manager
may remove that finalizer, and a Machine that disappears without a release is
released anyway; see
[Machine deletion and protection](device-custody.md#machine-deletion-and-protection), and
[A Machine being released](#a-machine-being-released) for what it says meanwhile. Public conditions
say `SyntheticStagingAdmission`, so this result cannot be mistaken for Milo
caller-preserving authorization.

`config/overlays/synthetic-staging` is the only packaged activation path. It
packages the simulator site as a separate single-replica Deployment and
ClusterIP Service using the same immutable Fleet release image. The manager
reaches it through Service DNS with an environment-owned site token; the provider
has no Kubernetes API credential or RBAC grants. A NetworkPolicy restricts access
to same-namespace manager pods, and the admin listener stays disabled.
The site store is the provider's memory and the overlay claims no volume. A
provider pod that restarts forgets its fences, its simulated servers and any
run in progress. A `Recreate`
rollout avoids two provider pods at once. This remains synthetic API
validation, not production provider qualification. The overlay needs imported
records and two new credentials; see the [deployment and migration
contract](../../config/README.md#moving-from-the-secret-backed-staging).
Operators also apply the [fixture cleaning
policy](../../config/overlays/synthetic-staging/provider-project/cleaning-policy.yaml)
to the provider project. No capacity is allocated until it exists.


`config/overlays/management-plane` now packages the manager Deployment so its
identity, RBAC, admission, image, and readiness boundary can be reviewed and
rolled out fail-closed. Its service account receives only leader-election access
in `fleet-system` and has no host ClusterRole. The environment must
provide the authority ID and Project name in `fleet-manager-config`, mount the
generated `milo-configuration-kubeconfig` Secret, and pin the image. The
manager resolves the immutable Project UID from Milo at startup and fails
closed when the named Project cannot be read, is being deleted, or has no UID;
operators do not copy an opaque Project UID into deployment configuration. The
default packaged deployment is intentionally inert and unready because
caller-preserving admission, the live verifier, replay integrations, and production handlers are still
absent. Installing these manifests is not evidence of functional allocation.

`config/milo` separately packages the Fleet CRDs, ProtectedResources, roles,
Fleet Service, and `metal.datumapis.com/machines` quota registration for the
Milo root control plane. The Service remains `Draft`; the manifest does not
advertise the inert manager as customer-ready. It does not include
project-specific entitlements,
grants, PolicyBindings, provider inventory, or the proposal's incomplete,
source-specific publication example. Those remain environment/provider state.
The two production roots target different API servers and must not be combined
into one Flux reconciliation.

## Allocation on Device custody

`internal/allocation` is the recovery-critical core. It allocates, installs and
releases through Device custody and creates no Secret record. The allocator takes
an admitted request: the Machine's exact project and Machine incarnation, the
class and profile, and the admission decision. It writes in a fixed order: the
quota claim, then the MachineAllocation (create only), then the custody claim (a
conditional update). A retry finds the same allocation by its name. An allocation
whose Device another holder took, and which never held it, is deleted, and the
allocator selects again. An `Active` allocation that lost custody is not repaired
(`ErrCustodyLost`).

Installation admission creates a `DeviceInstallation` named from the allocation
and the Installation UID. The Installation's predecessor must be the Machine's
current installation, and bootstrap data from a Secret goes through the sealed
store. [Public user-data](device-custody.md#public-user-data) stays in the
operation. An
Installation waits in `Pending`, with the reason on its `Accepted` and `Ready`
conditions, for a condition that clears by itself: its MachineImage does not exist
yet or is being deleted (`ImageNotFound`), the image's publication record is not
written yet (`ImageNotEntitled`), the image-use check could not complete
(`AuthorizationUnavailable`, retried with backoff), or the predecessor it names is
an Installation of the same Machine that has not finished (`PredecessorInstalling`).
A MachineImage event, a Machine event, the predecessor's status change or the
result of another installation on the server wakes it. It fails for an
outcome that cannot change: a withdrawn or incompatible image, a provider image
or publication record that is being deleted, a denial, a
[server taken back](#a-server-taken-back), or a
predecessor that is gone, failed, of another Machine, or replaced. Response-loss
recovery is an exact lookup by name, not a second effect. Release moves the
holder to `Release`, closes the gates, wipes the Device, deletes the quota claim,
and only then returns the Device to `None`. The allocation, installations and
wipes remain as the fence history. See [Cutover](device-custody.md#cutover-increment-c)
for the gates, wipe steps and recovery.

One Installation runs on a Machine at a time. While another has not ended, a
new one waits (`InstallationInProgress`, or `PredecessorInstalling` when it
follows that one).

An Installation needs its Machine first. Fleet refuses one that has not started,
for good, in these cases. The customer creates the Machine, then a new
Installation:

- `MachineNotFound`: no Machine has the name. The cache can show an Installation
  before a Machine created just ahead of it, so Fleet refuses only after a read
  past the cache finds none.
- `MachineDeleting`: the Machine is being deleted.
- `MachineReplaced`: the Machine was created after the Installation, or is not
  the one recorded for it.

Without the last rule, an Installation that Fleet first sees after its Machine
was deleted and recreated would run on the new one. It compares the two creation
times, which one consumer API server sets. Creation times of different API
servers are never compared, as for
[an adopted server](../../internal/allocation/installations.go). They have a
resolution of one second, and equal times are accepted, because one manifest can
create a Machine and then its Installation. That works only with a tool that
applies objects in the order the file lists them, such as `kubectl apply -f`.
`kustomize build`, `kubectl apply -k` and Flux put the Installation first, and it
can then be refused for good. With those, create the Machine in an earlier step,
for example in a Flux Kustomization that the Installation's `dependsOn`.
An Installation, a deletion and a new Machine that all fall in one second cannot
be told apart. If a consumer project has several API servers whose clocks
differ, an Installation created within that difference after its Machine can be
refused.

Earlier versions let an Installation be created before its Machine. When this
version starts, it refuses every one that is older than its Machine and has not
started, whatever it waits for, also when an earlier version already recorded
that Machine for it.

When Fleet first sees an Installation it records, in status:

- `machineUID`: the Machine it found under the name in `machineRef`. The
  Installation never runs on another Machine that takes the name.
- `predecessorUID`: the Installation that `expectedPredecessor` named, or
  `None`. Another one created later under that name is not the predecessor,
  and neither is one that failed under the name of the current installation.
- `lastRunUID`: the last Installation that may have changed the server, or
  `None`.

Once another Installation may have changed the server since, a waiting one is
refused, unless that other one is its predecessor. The reason is
`PredecessorMismatch` if the other succeeded, and `PredecessorUnknown` if it
failed without proof that it changed nothing. Only three failures are such
proof: custody never admitted the operation, custody withdrew it before
delivery, or no site process began it. A deadline, rejected evidence or any
refusal by the site is not. After an unknown result the customer creates a new
Installation, which may overwrite the server.

On a server that Fleet adopted with a workload, an Installation must say that it
may erase it, with `expectedPredecessor.type: ExistingWorkload`. See
[Installing over an existing workload](device-custody.md#installing-over-an-existing-workload),
also for the rollout order.

<a id="a-server-taken-back"></a>
When the provider takes a Machine's server back, by a reclaim or a staff recovery,
the Machine never gets another. An Installation on it that never ran fails as
`ServerTakenBack`, also when it was already waiting: the change to the allocation
wakes it. The message says that nothing was installed and to use another Machine.
A request that no Machine could run, for its `bootstrapConfigRef` or a bad SSH key,
fails for that reason first.

- One with a `DeviceInstallation` that has not ended waits for custody to end it.
  If custody never admitted it or withdrew it, the reason is `ServerTakenBack`
  too. If it may have run, `Stale` included, the Installation has that operation's
  own result.
- One whose `DeviceInstallation` is gone cannot be told apart from one that ran.
  Its message says that no record is left and that the disks may have been changed.
- An Installation on a Machine that has not had a server yet keeps waiting
  (`Delayed`).

Two Installations created at the same moment can both get a
`DeviceInstallation`. Each records the last one that had run, and custody,
which admits one at a time, refuses the one whose record is no longer true.
`currentInstallationRef` names the last one that succeeded, in the order
custody ran them. One made by an earlier Fleet whose Installation is gone has
no name to show there. A request created more than the clock-skew margin after
it finished may replace it.

The Installation CRD must be updated before the manager: Fleet creates no
operation until the API stores these fields, and the Installation waits
(`Delayed`).

While an installation waits, its `Ready` condition takes a reason from the
[shared waiting set](../enhancements/operation-progress/README.md#waiting-reasons)
with that reason's fixed sentence. Before the `DeviceInstallation` exists, the
manager decides it: `PredecessorInstalling` while another Installation of the
Machine has not ended, `SiteUnavailable`, `AddressUnavailable` or `ServerBusy`
when it tries again for those, and `Delayed` for anything else, a Machine not
yet bound included. Once the operation exists, the reason is the custody
coordinator's `status.waiting`, `ServerBusy` for other work without one, and
`WaitingForSite` after admission until the site's first step. The message never
carries the underlying error, which can name an internal address; the manager
logs it. Once the operation exists, the Installation reports it and keeps its
resolved image, even if the Machine is deleted.

#### How an Installation ends

*Implemented and verified against envtest.* An ended Installation has one
`status.outcome` in customer words, mapped from the install operation's
[outcome](device-custody.md#operation-outcomes): the result (`Installed`,
`Failed`, `NotAccepted`, `NotConfirmed`, `Interrupted` or `Cancelled`), the
customer step it stopped in, the cause with `custody.CustomerWords` and a side
of `NeedsYou` or `ProviderSide`, the disk effect and proof as the coordinator
decided them, the retry answer and the next request. A cause the rules mark
`Safe` reads `Unsafe` with `Reinstall` when the disk may have been written. The
answer is fixed when the Installation ends. `Accepted` and `Ready` take the
cause's reason and words, so no operation reason or message reaches the
customer. A refusal of the manager's own reads `NotAccepted` with
`NothingSent` and sets `completedAt`; one of an Installation that had an
operation, which is gone, reads `NotConfirmed` with `MayHaveChanged`. The
removed `status.disk` and the parsing of the installer's failure message are
gone. An Installation that ended under an earlier manager gets its outcome once,
from its operation where it exists, without reading the old disk field. Staff
[read the full cause on the operation](../operations/https-install.md#from-a-customers-installation-to-its-operation).

From admission, `status.progress` copies the operation's kept steps to five
customer steps by the
[one mapping](../enhancements/operation-progress/README.md#what-customers-see),
with the last report time, `reportExpected` and the deadlines while it runs.

Once a later install succeeds, the Installation it replaced, which custody's
current install no longer names, moves to the final phase `Replaced` with
`replacedBy` and `replacedAt`, and loses its login. It is marked on a pass after
the new one reports `Ready`, never at the start of the new install, and is never
a valid predecessor.

The Machine's `status.operatingSystem` has one writer, the OS projector in the
manager. It reads the Machine, its Installations, the allocation and its
installation operations, and writes the state (`NotInstalled`,
`ExistingSystem`, `Waiting`, `Installing`, `Reinstalling`, `Installed`,
`Unknown` or `Erasing`) with `current`, `attempt` and `lastFailure`, each with
the image's label and build date. Attempts are ordered by custody's fence, and a
refusal by its `completedAt`. An attempt after the current install that may have
changed the disk makes the OS `Unknown` until an install succeeds. A deleted
Machine reads `Erasing` while its allocation holds the server or its
`status.release.erase` is set. When custody's current install and
`currentInstallationRef` differ, it writes nothing. One exception: an install
made before Fleet recorded install names, whose Installation is gone, can never
be named, so the state is reported without `current`. A change of an
Installation's phase, result or resolved image wakes its Machine.

The component identities are separate: the Metal provider creates allocations
and installations, the release controller creates wipes, and the custody
coordinator is the only writer of custody and operation status. Provider health,
availability and observation timestamps supplied to the library must come from a
trusted, authenticated provider-status path; this increment does not establish
that path.

[Adopted capacity](device-custody.md#adopted-capacity) is **implemented and
verified** by tests against a real API server with the simulator site, and by
admission and CRD validation tests. A server already running a customer's
workload is marked with `MachineCapacity.spec.adoption` and bound by a
reserved-only Machine of its project, with no commissioning and no hardware
effect from the marker through the bind. After the bind the customer powers,
restarts and reinstalls it as any bound Machine, and Fleet starts nothing on
it by itself; its network is not attached until the system that manages its
switch ports hands them over. A reinstall needs an install target staff
declared for the server, checked against discovery, and an Installation created after the bind: one that existed when the Machine was bound is refused. Its release always wipes, and it returns to
the pool only through a commissioning that passes afterwards. No run at a site
or on hardware has exercised any of this, and with two adopted servers in one
project which Machine binds which server is not pinned.

The [customer restart](device-custody.md#customer-power), `spec.restartRequest`,
is **implemented and verified** by the same tests and by CRD and admission
tests, for every Machine: each new value runs one `GracefulRestart` where
discovery saw the BMC offer it, and one `ForceRestart` otherwise. The
simulator proves the restart. No physical BMC has run a `GracefulRestart` for
Fleet, and the Redfish worker treats it as it treats `ForceRestart`, which is
not proven on hardware either for a customer request.

### A Machine being released

A deleted Machine stays until its release ends. Meanwhile the manager's handler
says on its `Ready` condition, always `False`, how the release stands:

| Reason | Meaning |
| --- | --- |
| `Releasing` | The release runs. |
| `ReleaseBlocked` | The release cannot go on: a failed or deleted staff recovery holds the server, or none does and the allocation's `Cleaning` condition is `False`. The customer contacts the provider. |
| `ReleaseUnproven` | An operation was admitted on an allocation-only server, so the release is refused. Staff resolve the server. |

- A drive that cannot be cleaned blocks the release only after the cleaning
  grace. Until then the Machine says `Releasing`.
- `ReleaseBlocked` goes back to `Releasing` once the cause is gone, or while a
  staff recovery wipes the server. While a recovery holds the server, only its
  outcome counts, because the allocation can keep a condition from before it. If
  that recovery fails, or is deleted, the Machine says `ReleaseBlocked` until
  another takes over. Once the `Cleaning` gate is closed, the Machine says
  `Releasing`.
- When custody or the recovery cannot be read, the Machine keeps the reason it
  has, and Fleet tries again.
- A Machine that has no allocation, so never had a server, keeps its reason.
- `Bound` and `status.phase` keep their last value, because the server is still
  held. A Machine whose release stopped because custody was lost says
  `ReleaseBlocked`, although its allocation stays `Active`. Its `Bound` is
  `False` with reason `CustodyLost` only if the handler noticed the loss before
  the Machine was deleted. After a refused release the allocation also stays
  `Active`.
- The messages are fixed sentences. A customer can read a Machine but not its
  allocation, so why a release stopped, which names the server and its wipes, is
  only on the allocation and in
  [server status](server-status.md).
- The reasons replace `Adopted`, `AllocationOnly` and the others that described
  the bound server. A reader that needs those must check
  `metadata.deletionTimestamp` first.

## Network lifecycle adapter

Status: **implemented and inert**. The allocation library on Device custody does
not call this adapter, because no mode provisions Network or Address. Those
release gates close at once. The private asset and operation records this section
names were deleted in the cutover. The retention they describe is the contract a
future wiring must keep. Where it keeps it is **proposed**.

`internal/network` defines an NSO-independent lifecycle contract. Allocation
preflights every requested interface before hardware selection, requiring exact
namespace and location lifetime authority plus a caller-preserving network-use
decision. The accepted Network UIDs, normalized request, decisions, and request
digest must be retained by the caller before any NSO effect.
Fleet validates NSO's attachment shape before preflight and physical selection:
families are unique `IPv4`/`IPv6` values with at most two entries, and address
classes are unique with at most four entries. The Fleet CRD carries the same
cardinality constraints where OpenAPI can express them.

`internal/network/nso` implements that contract against the proposal's reviewed
NSO commit `d7fdc43f852450c447d4b7bb44b564c970582b1a`. It creates deterministic
NetworkInterfaceClaims only after binding and rejects name, UID, protected
metadata, or normalized-spec conflicts. A separate durable `ObjectGuard` must
prove Fleet reserved a claim name before an existing object can be recovered;
object annotations alone are not provenance. There is intentionally no default
authorizer or object guard.
The guard binds the created Kubernetes UID, so deleting and recreating the same
name with copied annotations or token is rejected. Cluster admission must reserve
Fleet's metadata keys and deterministic claim-name prefix against non-Fleet
writers. Guarded create/recovery and UID binding must be serialized atomically
against guard closure; a separate pre-create check is insufficient. Immediately before creation, production wiring must also verify the
retained Network UID and generation are currently Ready and every retained
address-class name still has the exact authorized lifetime UID.

The contract has the caller retain exact claim and interface UIDs plus
current-generation `Allocated`, `Prepared`, and `Programmed` observations.
Installation admission requires fresh `Allocated` and `Prepared` evidence and
copies the exact network revision and inputs into the operation's inputs. Public projection is a
pure helper that publishes only Network names, MTU, addresses, and normalized
conditions only while the observation is within the configured evidence age;
stale evidence projects `NetworkReady=Unknown`. Internal UIDs, NSO claim names,
and raw provider messages remain private.

Create intent for every interface is durably returned before any NSO create.
Release first durably admits an exact per-interface delete vector without effects,
then retries execute and verify individual deletes. Provider cleanup and finalizer release remain blocked while
network deletion, retained-interface detachment, or outcome evidence is pending
or unknown. Object absence counts only after the caller's retained record proves
deletion was admitted for the exact retained UID. `Retain` additionally requires the
same retained interface UID to report `Available` with no claim reference.
For `Retain`, an absent claim completes only when the closed guard proves the
claim was never created, or when an exact interface name and UID retained before
deletion later reports `Available` with no claim. A created claim whose binding
was never observed remains pending; a nil reference from one claim snapshot is
not durable proof that NSO could not bind it before deletion.

This package has no manager, watches, Milo integration, or deployment wiring.
Production wiring must supply a location-scoped client, caller-preserving
authorizer, and durable object guard; otherwise networked allocations fail
closed before selection.

## Milo quota claim

`internal/milo` holds Fleet's Milo service identity (`metal.datumapis.com`) and one
quota claim. The authority contracts of the Secret-backed design, which retained
project, source-use, entitlement and admission-fence evidence in private records,
are deleted. Production source-use, entitlement and admission-fence integration
is not implemented.

The quota claim is **implemented and verified** by unit tests, and **implemented
and inert** end to end: no mode in this repository has Milo quota. The Fleet
manager builds its allocator without a quota client, so no Machine it admits,
bound or waiting for planned capacity, holds a claim. Quota stays off while Milo
supplies no quota custody anchor or release acknowledgment and the claim has no
end-to-end run; see [Explicit gaps](#explicit-gaps). The allocator creates a
Milo `ResourceClaim` named `fleet-machine-` and 16 hex characters of the SHA-256
of the consumer project UID and the Machine UID, in the Machine's namespace,
before it creates the MachineAllocation. A retried create finds the claim by
name. Only a granted claim reserves quota, so a pending claim returns
`ErrQuotaPending` and the allocator retries. A claim that is not the claim Fleet
would create for that Machine is `ErrQuotaInvalid`.

Fleet holds each claim with its quota custody finalizer from the moment it
creates it, so a claim deleted by anyone else, or by namespace purge, keeps its
quota until release. Milo still counts a deleting claim while a finalizer
holds it. Release deletes the claim, removes the finalizer with a conditional
update, and reports the quota free only once the claim is gone
(`TestReleaseIsObservedNotAssumed`). Removing the finalizer is the release
acknowledgment. A finalizer removed from a live claim is restored on the next
acquire. Milo itself supplies neither a custody anchor nor an acknowledgment,
and it lets anyone who can update the claim remove the finalizer. See the
[production admission
proposal](https://github.com/datum-cloud/fleet/pull/187).

## Simulator site

`cmd/fleet-simulator` is a test-only site for exercising the custody delivery and
recovery paths before a real hardware adapter exists. It serves a site HTTP API
(`internal/site/siteapi`) with a bearer token: it takes an assignment
(`PUT /v1/assignments`), reports a Device's fences (`GET /v1/fences/{namespace}/{name}`),
lists the results it holds (`GET /v1/results`) and forgets a result the
coordinator answered (`DELETE /v1/results`). It never contacts, enrolls or
authorizes real hardware.

Its workers (`internal/site/simwork`) run on the [site
framework](device-custody.md#site-execution-increment-b). They keep a simulated
server in fenced records of the site store, so an older fence is refused, a
newer assignment stops an older worker, and a result is fenced and typed like a
real site's. With `--discover`, the process also writes fixture discovery for its
enrolled Devices, as BMC discovery would. Fixture access checks the enrollment
against the snapshot, with no BMC. The site store is the process's memory. A
simulator that restarts forgets its fences, its simulated servers and any run
in progress.

The runtime listener defaults to loopback, and the admin listener of the earlier
simulator is gone. Request bodies, identifiers, headers, and server timeouts are
bounded. The simulator refuses to start without a token and an enrollment.
Bearer authentication over plain HTTP is not a production site identity protocol.
The persisted store and the HTTP endpoints are internal alpha interfaces with no
compatibility promise.

## Physical inventory subset

`internal/api/inventory/v1alpha1` defines Manufacturer, DeviceType, Site,
Facility, Rack, PowerPanel, PowerFeed, Cable, DeviceClaim and Device records.
Each DeviceClaim is an observational installation claim with typed, immutable
placement, and Cable records are the only topology authority; no move or
replacement handover is automated. Records live in the provider project in
Milo. `config/components/inventory` holds their CRDs, ProtectedResources, and
the `fleet.datumapis.com-inventory-viewer`, `-editor`, `-manager`, `-importer`,
`-discoverer` and `-host-reporter` roles. `config/milo` and `config/milo-synthetic` include it;
`config/inventory` and `config/standalone` install the CRDs only.

Records carry no attribution fields: resource audit logs record who changed a
record and `metadata.creationTimestamp` records when it was created. CEL requires
a Device serial or system UUID, or the explicit `identity.unidentified` marker
with a reason and neither, and keeps a Device's `claimRef` and identity immutable,
rejects duplicate or ambiguous MACs, and accepts only a BMC endpoint of the
form `https://IPv4:port`, the one BMC discovery contacts, with no credentials,
path, query, or fragment. Device status has one writer, read-only
[BMC discovery](../operations/bmc-discovery.md); every other kind's status is
reserved and has no writer.

A Device's `spec.addresses` lists the server's host IP addresses as the
inventory source records them, each in canonical CIDR form with host bits, its
family, an optional source interface name and a primary mark. The importer is
its only writer. Unlike identity it is mutable, so a renumbering in the source
updates it. CEL accepts at most 32 addresses, each once, requires the family to
match the address, and allows at most one primary per family.

An address edit moves the Device's generation like any spec change, but it
does not make discovery evidence stale. Host addresses say nothing about the
server's identity, hardware or BMC. BMC discovery records in
`status.observedSpec` the generation its conditions were computed against
and a SHA-256 digest of every spec field except `addresses`. A reader takes a
Device condition as current when it is at the Device's generation, or at the
recorded generation while the current spec has the same digest. Discovery
carries such conditions to the new generation on its next pass without
reading the BMC. The adopted Machine's `Ready`, custody admission, the BMC
recovery and server status verdicts, and UUID completion evidence all use
that rule. An edit to any other field changes the digest, alone or together
with the addresses, so the evidence stays stale until the next BMC read,
which comes at the discovery interval. A later address edit does not make it
current again. A status that an earlier discovery wrote has no
`observedSpec`, and discovery records it on its next pass when the
conditions are at the Device's generation. An address edit before then is
stale as before, so roll out discovery before the importer first fills the
addresses. The Device CRD must reach the API server with discovery or before
it: an older schema prunes `observedSpec`, and address edits stay stale. The
staff portal compares generations itself and does not compute the digest.
Discovery reconciles on the Device's update event and writes the carried
conditions before any BMC read that pass would make, so the portal catches
up within seconds.
No metal role grants inventory access.

The staff portal plugin's Inventory tab pages through the nine kinds with Go
types and shows physical relationships and components. Authorized staff can
also create Facility, Rack, Device, Cable and DeviceClaim records and edit
their display names; see the [staff inventory UI](staff-inventory-ui.md). Multiple
historical bindings remain ambiguous rather than being resolved by edit time.
The primary workflow is [manual entry and review](../operations/physical-inventory.md#manually-record-a-small-installation)
through the existing Flux writer. Fleet reads no external inventory source; a
separate writer that copies records in uses the same API and validation. Unit
tests run API-server validation offline, including pruning of retired fields,
and check IAM. No deployment of this physical extension, physical verification, concurrent
reservation, deletion safety, adoption or new hardware-effect path is established.

### Inventory names

The API check from the [inventory names](../enhancements/inventory-names/README.md)
proposal is **implemented and tested against an API server**, as an opt-in
component. The rest of that proposal is not implemented.
`config/components/inventory-name-format` holds a ValidatingAdmissionPolicy
and binding named `fleet-inventory-name-format`. The policy refuses to create
a DeviceClaim, Device, Facility, Site, Rack, Cable, PowerPanel, PowerFeed,
Manufacturer or DeviceType unless its name matches
`^[a-hjkmnp-tv-z][0-9a-hjkmnp-tv-z]{9}$`: ten lowercase Crockford base32
characters, the first a letter. The refusal is `422 Invalid` and gives the
format with an example.

- **Only creates are checked.** A name cannot change, so a record created
  before the check keeps its name and can still be updated and deleted. Moving
  the inventory deletes those records and creates them again with IDs.
- **A `generateName` create is refused.** The API server generates the name
  before admission, and its suffix is not an ID.
- **Not checked:** a DeviceHostReport, which the CRD names after its Device;
  the device-operations kinds, which are not physical inventory; and every
  kind outside `fleet.datumapis.com`, such as MachineCapacity, which is named
  after its DeviceClaim, and Machine.
- **Who includes it.** No root in this repository renders it, and
  `hack/validate-overlay-isolation.sh` fails if one does. A deploying
  repository adds it to its Milo root as the last step of moving the inventory
  to IDs. Turned on earlier, it refuses the importer's creates under the old
  names.
- **Tests.** `TestInventoryNameFormat` in `internal/registration` creates
  every kind against a real API server, with Device deletion protection
  installed beside the check. `TestNameFormatPolicyOffline` compares the
  expression with the format, stated without a regular expression, for every
  printable character at three positions and every length up to 12.
  `TestNameFormatPolicyScope` fails when an inventory kind is added without a
  decision about its names.

## Activity policies

[Activity policies](activity-policies.md) are **implemented and tested
offline**: one ActivityPolicy per Fleet kind in `config/milo/activity/policies`,
so each change reads as a sentence with actor and reason. Deployments that
record only audit metadata get shorter sentences without request details.
A Machine's install results, replaced installs, proven erase and release end
are **implemented and tested against an API server** as Events in the
customer's project, each recorded once; see [result
entries](activity-policies.md#result-entries).

## Boot endpoint windows

The HTTPS boot endpoint keeps each install and burn-in window as a
`BootWindow` object in the API of the cluster it runs in, with the window's
plaintext values in a Secret beside it. This is **implemented and tested
against an API server**, and `config/boot-https` deploys it: two replicas
replaced one at a time, each serving every open window, each answering 503
when it cannot be sure. An install in flight survives a rollout of the
endpoint. The tests run the endpoint binary's own listeners as two processes
over one API server: the process that opened a window stops, before or after
the loader fetch, and the other serves the rest of the install; a process
started while the API server is away answers 503 and serves once it is back.
A replica told to stop serves a window while it is unready; a kernel
download it cuts is fetched again by the rendered script from the other
replica; an open is repeated and made across two replicas with different
installers. Each process also serves the boot files of the builds its
image carries: a window opened under the build before is served its loader,
kernel, initrd and config by a process on the next build alone, a window is
never served the kernel, initrd or config of another build, and an image no
process holds is answered 503. A window's loader address always answers
with a loader built for the window's boot root and address, and the window
records which one it sent. An install whose worker is a build ahead of a
replica still in service completes, with its requests alternating between
the two and with every request of a step sent to the older replica for
three minutes. The requests each image sends and the answers it depends
on are pinned as files; see
[compatibility between generations](https-install-contract.md#compatibility-between-generations).
The image build that carries those files is tested for the first
build, an image from before the layout, the limit and every mismatch. The
site worker sends every call the endpoint could not answer
again, and the handlers are tested with writes whose answers are lost, an
API server that does not answer and a cache that is behind.

Not established: the lab acceptance suites have not run since the change,
including their new phase that restarts the endpoint mid-install, and no
rollout has been observed on hardware or behind a real load balancer. No
published image has carried an earlier build's files yet: the carrying
build was run locally against images built here, with a stand-in loader,
and the publish run's lookup of the previous image has run only against a
stubbed registry. The rollout tests stand a connection-level balancer in
front of real endpoint processes and run the rendered script in an
interpreter of the commands it uses, with the loader's pauses read from the
shipped loader script: no firmware and no iPXE ran them. What a rollout can
still fail is listed under
[what can still fail an install](../operations/https-install.md#what-can-still-fail-an-install).
See
[redeploying the endpoint](../operations/https-install.md#redeploying-the-endpoint).

## Build, test, and run

Run the implemented checks from the repository root:

```sh
go test -race ./...
go vet ./...
```

CI runs every Go test once, with the race detector, split across parallel
jobs by package and, for the custody package, by test. A skipped test fails
its job, because each skip here means a missing tool or envtest assets.
Render, kustomize and script checks run in their own jobs. The documentation
link check needs ripgrep and fails without it.

A pull request also builds every published image without pushing it. Images
and the Kustomize bundle are published only from `main` and from release tags;
the [published artifacts](../../config/README.md#published-artifacts) section
lists their tags. A release tag publishes only when its commit is on `main`:
the publish workflows check this first and fail without publishing anything
otherwise.

`NOTICE` lists the licenses of the third-party Go modules in Fleet's binaries,
of the pinned idrac_exporter and its Go modules, and of the npm packages in the
portal plugins. A change to `go.mod`, a portal plugin's lockfile or the pinned
idrac_exporter revision needs `task notice`, which runs `hack/notice.sh` with
Go, jq and the plugins' pinned pnpm. CI fails a pull request whose `NOTICE`
differs from a fresh generation, and a release tag with a stale `NOTICE`
publishes nothing.

Run it with a standard Go install. go-licenses fails to classify the standard
library when `GOROOT` sits inside the module cache, which is where a toolchain
Go downloads by itself lives.

An npm package that ships no license file fails the script. Add its upstream
license text, with the copyright line, as
`hack/notice-licenses/<name>@<version>`, with `/` in the name written as `%`.
The script also fails when a file there names no installed package version.

The boot image carries its own notices in `/usr/share/doc/fleet-boot-https/`,
outside the `/boot` tree it serves. The Dockerfile's `licenses` stage builds
them from the image's own inputs with `hack/boot-https/collect-licenses`:
`COMPONENTS.tsv` lists iPXE and every Debian package in the installer and
burn-in images with its version, source package and licenses; `ipxe/` holds
iPXE's license files, the source tree of the pinned commit and the loader's
build inputs; `debian/` holds each package's copyright file, the license
texts they refer to and `SOURCES.tsv`, the source package versions on the
pinned Debian snapshot; `SOURCE-OFFER` is the written offer for the Debian
sources; `NOTICE` is the file above. The stage fails the build, and so the
publish, when a shipped package has no copyright file, a copyright file names
a license text the image lacks, or iPXE's license files or source are missing.
A copyright file that names a license text Debian never shipped goes in
`build/boot-https/license-reference-exceptions` as package and file name;
the stage also fails on an entry no copyright file needs.
`hack/boot-https/test-collect-licenses.sh` tests these checks.

An image also serves the boot files of earlier builds under
`/boot/previous`, and carries each one's license folder from the image
that built it under `previous/` in the same notices folder.
`BOOT-FILES.tsv` there lists every file under `/boot` with the license
folder that covers it, and `hack/boot-https/check-boot-notices` fails the
build when a served boot file has no entry or its folder lacks its notices
or source. See
[boot files of earlier builds](../operations/https-boot-diagnostic.md#boot-files-of-earlier-builds).

The manager's multi-project envtest test needs envtest binaries. CI installs
them; locally, run:

```sh
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.2 use 1.37.0 -p path)"
go test -race ./...
```

`task test:envtest` runs the same command.

A test starts its API server with `envteststart.Start(environment)`, from
`internal/envteststart`, in place of `environment.Start()`. When etcd or the
API server does not become ready, it stops both and tries again with fresh
ports and directories, up to five times. The error then shows the last lines
each server wrote. A failure after both were ready, such as a crash or a
refused CRD, is not tried again.

Without `KUBEBUILDER_ASSETS`, every test that needs an API server skips itself,
and `go test` still prints `ok` for the package. Add `-v` and look for
`--- SKIP` before you count such a run as a pass. A `-run` filter that matches
no test also prints `ok`, followed by `[no tests to run]`.

`hack/validate-activity-policies.sh` checks the ActivityPolicies match their
generator; `task activity:test` also runs their sentence tests in the pinned
activitytool image. See [changing the policies](activity-policies.md#changing-the-policies).

For an isolated local simulator site, create a synthetic token file and a
synthetic enrollment, and keep the default loopback listener:

```sh
state_dir=$(mktemp -d)
runtime_token_file=$(mktemp)
chmod 600 "$runtime_token_file"
openssl rand -hex 32 >"$runtime_token_file"
cat >"$state_dir/enrollment.json" <<'JSON'
{"default/server-example-001": {"bmcEndpoint": "https://192.0.2.31:443", "systemUUID": "00000000-0000-4000-8000-000000000031", "bootMACAddress": "02:00:00:00:00:31", "bmcPublicKeySHA256": "3131313131313131313131313131313131313131313131313131313131313131", "disks": ["disk-0"]}}
JSON
go run ./cmd/fleet-simulator \
  --runtime-token-file="$runtime_token_file" \
  --enrollment-file="$state_dir/enrollment.json"
```

Add `--discover` to write fixture discovery with the in-cluster credential. Remove
the synthetic token and enrollment files when the local run is complete.

## Explicit gaps

### Milo acceptance harness

`test/acceptance/milo` implements a non-effectful acceptance boundary. It
requires exact Project lifetimes, Fleet and Milo revisions, digest-pinned
manager and simulator images, and explicit credential paths. Its evidence
encoder allow-lists non-secret environment identity and writes restricted,
atomic JSON and JUnit artifacts through a fresh staged three-file allowlist.
The config boundary walks from a held root descriptor with component-by-component
no-follow `openat`, requires an owner-only final file, and performs a bounded read before
JSON decoding. Phase reasons
and blockers use closed reviewed code vocabularies rather than external error
text. The staged summary must validate as the closed Result schema, and the
environment and JUnit files must exactly match canonical projections from it.
Verification retains the root and safely traversed parent descriptor identities, opens the evidence
basename with no-follow `openat`, and opens every allowlisted file once with
no-follow `openat`, validates bounded reads from the held descriptor set, then
securely rewalks and rechecks the complete absolute ancestor chain, the
parent-relative directory identity, and every path against the held
inode, mode, and size.
Invalid configuration cannot copy caller fields into evidence. A central result
validator enforces a passed prefix, exactly one outcome-matching terminal phase,
and a not-run suffix; invalid configuration is exactly the configuration phase.
Workflow logs emit only reviewed failure codes, never raw execution errors.
The workflow uses an absent run-ID/run-attempt-specific output directory so a
failed fresh write cannot upload artifacts left by an earlier run.
Credential paths are canonicalized, and
the mandatory pre-access check rejects symlinks, non-regular files, lexical
aliases, and files that share operating-system identity.
The credential boundary returns already-open no-follow descriptors and rechecks
their identity and owner-only permissions; later consumers must not reopen
paths. Evidence staging rejects symlinks in every existing parent component.
This is sufficient for the current non-concurrent blocked harness; a concurrent
live writer will require held directory descriptors and no-follow `openat`
traversal.

The current live command always stops after structural validation with
`Blocked` because the production protocol probes and live scenario executor do
not exist. It does not load a kubeconfig, contact a cluster, or mutate an API.
The protected manual workflow therefore demonstrates fail-closed behavior, not
Milo acceptance. Offline validation and tests cannot satisfy the proposal's live
acceptance inventory.

- The event manager exposes claim, installation, and sole-writer projector
  surfaces, but production lifecycle handlers and public status writes remain
  unwired. Trusted create-time caller capture and protected finalizer admission
  cannot be reconstructed from informer events.
- Live Milo project/IAM/catalog/quota event adapters and asynchronous site
  completion sources are not implemented. They must support durable replay;
  polling is intentionally not a fallback.
- Cross-project class sources and bootstrap secret retention are rejected rather
  than partially executed by the production and standalone entry points. The
  explicit synthetic-staging mode can publish and allocate one configured class
  and profile across two exact Milo project lifetimes. It uses synthetic
  admission, quota-hold, and source-use evidence, labels that boundary in public
  status, refuses publication collisions or profile drift, and is not production
  authorization. The network adapter remains deliberately unwired until
  production location, authorization, and object-guard owners are available.
- Milo v0.32.5 supplies ResourceClaim evidence but no service-owned quota custody
  anchor or explicit release acknowledgment; Fleet's own finalizer stands in
  for both and is not protected. It also does not supply Fleet's
  caller-preserving source/provenance receipt, atomic invalidation-versus-bind
  fence, consumer-project deletion recovery, or provider-project purge guard.
  Production cross-project allocation therefore fails closed, and the quota claim
  has no end-to-end run.
- Image resolution uses a fixture authorizer; the Milo image-use check is not
  implemented. See [OS images and bootstrap data](machine-images.md).
- No container image or Kubernetes deployment is delivered in this increment.
- There is no mTLS workload identity, target-level authorization, or production
  site credential protocol.
- The capacity projector is unwired (O1); see
  [Device custody](device-custody.md#points-for-a-person). Bootstrap data
  delivery is described in [OS images and bootstrap data](machine-images.md).
- The site store is one site process's memory and is lost when it restarts.
  Replication and backup are not implemented.
