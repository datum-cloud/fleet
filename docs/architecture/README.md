# Metal and Fleet architecture guide

[Product overview](../README.md) · [Functionality](../functionality/README.md) ·
[Operations](../operations/README.md) · [Troubleshooting](../troubleshooting/README.md)

Fleet groups related infrastructure capabilities without making one controller
the owner of every resource. Physical inventory, allocation, installation, and
managed node identity remain separate. Standalone and managed consumers use the
same allocation and installation contracts.

## Start with the boundaries

Read the [design context](design.md) for the subsystem map, authority contracts,
and unresolved questions. Then read the
[detailed service architecture proposal](../proposals/fleet-management/architecture.md)
and [architecture diagrams](../proposals/fleet-management/diagrams/README.md).
These describe the intended service, not the deployed topology.

Key principles to carry into the detailed design:

- Each configuration surface has one authoritative writer. Networking/IPAM,
  Galactic routing, DNS, and consumer service policy stay with their owners.
- Publication and discovery are not authorization. Allocation needs retained
  consumer authority and exact source identity before effects.
- Hardware, allocation, installation, and logical node lifetimes are distinct.
  Replacement must not silently reuse an old incarnation's authority.
- Execution and cleanup can be uncertain. Unknown outcomes do not establish
  readiness or permit capacity reuse.

## Choose a deeper view

| Design question | Reference |
| --- | --- |
| Which API groups own which resources? | [API boundaries](#api-boundaries) |
| Where do controllers run and who writes each surface? | [Control-plane placement and writers](#control-plane-placement-and-writers) |
| How is Bare Metal registered and renamed safely? | [Service registration and rollout](#service-registration-and-rollout) |
| What are the machine resources and project boundaries? | [Machine lifecycle API design](../enhancements/machine-lifecycle/README.md#api-design) |
| How are reservations and concurrent operations coordinated? | [Durable coordination](../enhancements/machine-lifecycle/README.md#durable-coordination) |
| How does a physical server boot and join customer networks? | [Server networking](../enhancements/server-networking/README.md) |
| How are provider effects recovered safely? | [Provider execution and recovery](../enhancements/machine-lifecycle/README.md#provider-execution-and-recovery) |
| What happens on release or project deletion? | [Release and project lifecycle](../enhancements/machine-lifecycle/README.md#release-and-project-lifecycle) |
| Which internal interfaces and guarantees exist? | [Implementation status](../development/README.md) |
| Which milestones must precede rollout? | [Implementation roadmap](../development/roadmap.md) |
| Where did the design originate? | [Pinned source proposals](design.md#source-proposals), [migration record](../proposals/fleet-management/MIGRATION.md) |

For subsystem-specific contracts, use the [functionality map](../functionality/README.md).
For manifests and environment responsibilities rather than proposed topology,
use the [operations guide](../operations/README.md).

## Service and API model

The customer-facing **Bare Metal** service uses `metal.datumapis.com`. Fleet
manages physical infrastructure beneath it. The coordination API,
`coordination.fleet.datumapis.com`, carries admitted work between management
and locations. API groups separate contracts and permissions, not necessarily
processes or service-catalog entries.

## API boundaries

The repository packages 40 kinds in five API groups as alpha CRDs at
`v1alpha1`. The table lists each group's kinds and the CRD file that defines
them. `config.fleet.datumapis.com/v1alpha1` is not a served API: it is the
`FleetManager` configuration file the manager reads at startup
(`internal/projectdiscovery/config.go`).

| Group | Resources and responsibility | Status |
| --- | --- | --- |
| `metal.datumapis.com` | Nine kinds in `config/base/crd/metal.datumapis.com.yaml`. Cluster-scoped: `MachineClass`, the publisher-managed consumer view of a provider offering, and `MachineProfile`, hardware requirements. Namespaced: `MachineCapacity`, provider supply for one Device; `Machine`, customer allocation and runtime intent; `MachineAllocation`, protected allocation identity; `Installation`, an immutable OS installation or reinstall request; `MachineImage`, one digest-pinned OS image release; `MachineImagePublication`, the protected record that a consumer image was published from a provider image; and `MachineManagementSession`, a customer's short-lived BMC session on a Machine. | Nine alpha CRDs, installed by `config/milo`, `config/milo-synthetic`, `config/standalone` and the management-plane overlay. See [OS images and bootstrap data](../development/machine-images.md) for the image kinds and [BMC management sessions](../development/bmc-management-sessions.md) for sessions, which fleet-manager serves behind `--management-sessions`. Production admission and real providers remain incomplete. |
| `provider.metal.datumapis.com` | Two cluster-scoped kinds in `config/base/crd/provider.metal.datumapis.com.yaml`. `MachineOffering` owns the provider's class definition; `MachineOfferingAssignment` controls acquisition access, and for a reserved-only offering a capacity reservation also grants it. MachineClass is only a one-hop published consumer view; MachineProfile remains immutable requirements in Metal. | Two alpha CRDs, read by the staging publisher and by synthetic staging's acquisition check; see [Provider offerings and consumer access](../development/provider-offerings.md). An offering's access policy lists the BMC session profiles its Machines allow; other installation and management capability policy remains proposed. |
| `fleet.datumapis.com` (physical inventory) | Eleven namespaced kinds in `config/components/inventory/crds/fleet.datumapis.com.yaml`: `Manufacturer` and `DeviceType` (hardware models), `Site`, `Facility`, `Rack`, `PowerPanel`, `PowerFeed`, `Cable`, `DeviceClaim` (a planned installation), `Device` (one piece of hardware) and `DeviceHostReport` (what a server's own operating system last reported about its hardware). Physical preparation and provider execution remain operator responsibilities. | Operator-written records in the provider project. `config/milo` registers the CRDs, ProtectedResources and inventory roles in Milo through `config/components/inventory`; see [physical inventory](../operations/physical-inventory.md). `config/inventory` and `config/standalone` install the CRDs only. Device status has one writer, read-only [BMC discovery](../operations/bmc-discovery.md); every other kind's status has no writer. A DeviceClaim names its hardware model as a DeviceType, whose class says what the slot is for. In `config/milo` the registration webhook refuses a claim whose DeviceType is missing, whose rack height differs from the model's, or whose zero-U placement names a model taller than 0U. A `DeviceHostReport` is written only through the [host reporter role](../operations/physical-inventory.md#host-hardware-reports), and nothing writes one yet. Registering a Device causes no hardware effect; [inventory-backed capacity registration](../development/inventory-capacity-registration.md) reads Devices. |
| `fleet.datumapis.com` (device operations) | Sixteen namespaced kinds in `config/components/device-operations/crds/`: `DeviceCustody`, who holds a Device and the one operation running on it; the operations `DevicePowerOperation`, `DeviceInstallation`, `DeviceWipe`, `DeviceCommissioning`, `DeviceDiskWipe`, `DeviceBMCReset`, a restart of a server's BMC, and `DeviceManagementSession`, a customer's bounded, stoppable session with their server's BMC; `DeviceCommissioningPlan` and `DeviceCommissioningPlanApproval`; `CleaningPolicy`; `SealedPayload`, one operation's bootstrap data; `ServerStatus`, the read-only summary of one server; `DeviceReleaseRecovery`, a staff request to wipe and release a stranded server, which custody never admits as an operation; `DeviceWipeRequest`, a staff request to give a free server a verified wipe, which the release controller turns into ordinary `DeviceWipe`s; and `AssetNote`, an immutable note about a physical record (`assetnotes.yaml`). Served only in provider project control planes. | Implemented; the custody coordinator is the only writer of custody and of operation status, the capacity projector's identity is the only writer of `ServerStatus` ([server status](../development/server-status.md)), the release controller is the only writer of a recovery's and a wipe request's status ([recovering a stranded server](../operations/site-execution.md#recovering-a-stranded-server), [wiping a free server](../operations/site-execution.md#wiping-a-free-server)), and admission sets a note's author. `config/milo` installs the component with its creator and note author webhooks, `config/milo-synthetic` without the webhook, and `config/standalone` installs the CRDs only. Commissioning is implemented and inert, the allocator creates power operations for a Machine's power setting and restart requests, the Fleet provider for Metal creates management sessions behind a flag, and a Redfish, hardware or simulator site runs the session worker once its relay flags are set. The standalone smoke serves a session through the simulator site; no physical site has run one yet. See [Device custody and operations](../development/device-custody.md#status). |
| `coordination.fleet.datumapis.com` | Management-to-location execution handoff, retaining exact allocation identity, location, admitted inputs, release intent, and execution evidence. Two namespaced kinds in `config/multiplane/coordination/crd.yaml`: `MachineAllocationHandoff`, one admitted operation for one cell, and `MachineAllocationPayload`, its bootstrap payload, a dedicated kind so RBAC never needs Secrets. | Alpha CRDs installed in the `fleet-coordination` namespace on the Karmada API and every participating cell, never in Milo project control planes. The coordinator creates handoffs, and the cell's [site process](../operations/site-execution.md) writes their status. Exercised by the opt-in [multi-plane acceptance harness](../operations/multiplane.md); no production overlay installs it. Replaces the earlier prototype name `internal.fleet.datumapis.com`. |
| `boot.fleet.datumapis.com` | One namespaced kind in `config/components/boot-windows/crd.yaml`: `BootWindow`, one window of the HTTPS boot endpoint. It lives in the cluster the endpoint runs in, in a namespace kept for windows and their Secrets, and is named by the window key. Spec is written once when the window opens; status holds what changes afterwards. It holds no secret, only the SHA-256 of the window's boot secret, capability and report token; their plaintext is in a Secret the window owns. | Alpha CRD, installed by `config/boot-https` through the component. The endpoint keeps its windows in it through a window store (`internal/httpsboot/apistore`), so every replica serves every open window and a rollout does not end an install. A window names its loader and its boot image by digest, and each replica serves them from its own build's files or from the earlier builds' files its image carries. Tested against an API server with two running endpoint processes; the lab acceptance has not run since, and nothing has run on hardware. See [boot windows in the API](../operations/https-install.md#boot-windows-in-the-api). |

MachineCapacity and MachineAllocation belong to the Metal allocation contract
but remain provider- or service-owned. Membership in the customer service's API
group does not make every resource customer-accessible. Protected allocation
custody lives on `DeviceCustody`, one per Device, and an allocation's private
facts live on its MachineAllocation. The earlier Secret-backed custody records
are deleted; see
[Device custody and operations](../development/device-custody.md).

Device identifies hardware, MachineCapacity offers its capacity, Machine is the
customer's durable handle, MachineAllocation identifies the exclusive binding,
and Installation identifies an OS incarnation. Managed NodeClaim identity stays
above allocation. These identities and lifetimes remain separate. Standalone
and managed consumers use the same allocator and installation contract.

A server's host IP addresses are inventory facts: the importer writes them on
the Device's `spec.addresses`, and the Machine status writers copy them to
`status.addresses` of the Machine bound to it, for as long as it holds the
server. `status.network` is separate and reports attachments a network owner
made; nothing fills it from inventory.

An address edit moves the Device's generation but leaves BMC discovery's
evidence current: discovery records a digest of every other spec field with
the generation it read, and readers of that evidence accept it while only the
addresses changed. Any other spec edit still needs a new BMC read.

Metal is the common public contract, independent of provider implementation.
Fleet is optional for fulfillment. Allocations retain accepted offering identity,
contract/profile and installation/management capabilities. Catalog or assignment
withdrawal blocks new allocations, not retained runtime rights. Current action,
image, secret and endpoint permissions and explicit safety/suspension controls
still apply; cleanup uses retained obligations rather than acquisition grants.
The [PXE design](../enhancements/pxe-installation/README.md) defines the proposed
immutable managedImage/delegatedPXE union, exclusive execution drivers, and
completion assurance. Managed consumers require qualified assurance, not merely
an Installation Ready condition. These changes specify the target design without
compatibility or migration machinery for earlier drafts.

The broader proposals describe managed clusters, node services, image catalogs,
and OS policy. Their implementation and final group placement remain separate
design work. Vendor and OS adapters may retain typed groups; this document does
not create additional service registrations for them.

## Control-plane placement and writers

| Surface | Control plane | Authoritative writer |
| --- | --- | --- |
| Metal provider definitions and capacity | Provider Milo project control plane | Authorized providers define offerings and capacity policy; the shared allocator owns allocation transitions. |
| Metal customer Machines and Installations | Consumer Milo project control plane | Authorized customers write requests; lifecycle controllers publish status. Published offering references retain publisher ownership. |
| Protected allocation custody and device operations | Provider Milo project control plane | The custody coordinator is the only writer of `DeviceCustody` and of operation status. It retains exact identities, authority, and cleanup obligations before effects. |
| Fleet physical inventory | Provider Milo project control plane | Operators write records through the Flux writer or the staff portal; read-only BMC discovery writes Device status. |
| Coordination intent | Karmada federation hub | Management writes admitted handoff intent. |
| Coordination replicas and execution | Selected location/cell | Federation delivers intent; the cell executes location work and writes cell-local results only. |
| Reflected execution results | Karmada federation hub | Karmada reflects results from the selected cell; management validates them before public projection. |

The coordination design requires its CRD on the federation hub and participating
cells, not in customer Milo project control planes. Management owns handoff
intent; the selected cell owns local execution results, and Karmada alone reflects
them to the hub. Cells receive no hub or consumer-project API credentials. The
management process's deployment cluster is not implicitly the authoritative handoff store.

Management retains admission and reservation authority before creating a
handoff. Federation targets the selected location, and the cell asks networking
to prepare the admitted interfaces. The status path is cell-local result ->
Karmada reflection -> management validation -> public projection. Validation checks
selected cell, allocation, operation identity/revision, executor fence, and evidence
freshness. Wrong-cell, stale, conflicting, or partition-delayed results cannot
advance readiness; reflected status itself is not authority. Release requires
verified location cleanup before provider cleanup and quota settlement complete. Missing, stale, or uncertain
execution evidence remains unknown.

Networking/IPAM and Galactic retain authority over attachments, addresses,
switch configuration, and routing. A coordination reference is neither a
customer source-use grant nor independent provider execution authority.

The coordination CRDs, the coordinator's handoff writer and the cell site
process run in the opt-in
[multi-plane acceptance harness](../operations/multiplane.md), with actual
Karmada delivery. No production overlay installs this federation
topology. Standalone namespaces are project stand-ins; synthetic staging is a
test mode. Neither establishes production federation or hardware readiness. See
the [implementation status](../development/README.md).

## Service registration and rollout

Only Bare Metal is registered with Milo's service catalog:

- Service and ServiceConfiguration object name: `metal`.
- Service identity and IAM permission prefix: `metal.datumapis.com`.
- Display name: `Bare Metal`.
- Allocation quota resource type: `metal.datumapis.com/machines`.

The Service and ServiceConfiguration remain Draft until environment-specific
readiness gates pass. Entitlement and location-availability readers use the same
`metal` reference. Fleet and coordination receive no separate Service,
ServiceConfiguration, or customer entitlement. The [deployment guide](../../config/README.md)
describes bundle installation and environment-owned configuration.

This is a breaking alpha rename, not a Kubernetes storage migration. Old CRs,
IAM grants, service enablement, quota registrations, and location availability
do not automatically move to the new names. The physical Device group also
participates in canonical asset keys. Keep the old stack responsible for active
allocations until verified release and cleanup; do not recreate occupied supply
under new identities or delete old authority records to bypass cleanup.
Environment-owned overlays must update service references and publication rules
before enabling the renamed service. No live environment is changed by this PR.

Repository, Go module, binaries, and release finalizers retain Fleet names. They are implementation identities.
The [design context](design.md) and [source proposals](../proposals/fleet-management/README.md)
provide the lifecycle rationale; this document supersedes their provisional
API naming where broader resource placement remains unresolved.
