---
status: provisional
stage: alpha
---

# Machine allocation and installation

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
  - [Implementation status](#implementation-status)
- [Motivation](#motivation)
- [Proposal](#proposal)
  - [Managing allocated machines](#managing-allocated-machines)
  - [Resource relationships across projects](#resource-relationships-across-projects)
- [Design details](#design-details)
  - [API design](#api-design)
    - [MachineClass](#machineclass)
    - [MachineProfile](#machineprofile)
    - [MachineCapacity](#machinecapacity)
    - [Machine](#machine)
    - [Installation](#installation)
    - [Status contract](#status-contract)
  - [Milo project integration](#milo-project-integration)
  - [Authorization and publication](#authorization-and-publication)
  - [Durable coordination](#durable-coordination)
  - [Allocation and quota integration](#allocation-and-quota-integration)
  - [Provider configuration resolution](#provider-configuration-resolution)
  - [Galactic VPC API integration](#galactic-vpc-api-integration)
  - [Provider execution and recovery](#provider-execution-and-recovery)
  - [Release and project lifecycle](#release-and-project-lifecycle)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Metal defines the common public contract; Fleet is an optional provider
implementation. Consumers use `MachineClass`, `MachineProfile`, `Machine`, and
`Installation`; providers expose supply through `MachineCapacity`, and publish
it with `MachineOffering` and `MachineOfferingAssignment`. Fleet keeps one
immutable `MachineAllocation` for each Machine in the provider project and
records who holds each server in one `DeviceCustody` object. Device
operations, such as an installation or a wipe, act on a server only through
that custody. The [device custody and operations
enhancement](../device-operations/README.md) owns that contract.

API-authored references are names. Exact object incarnations live in the
allocation's name and labels, never in a spec. The allocator, the installation
path and release are the same in every mode: synthetic staging, the standalone
smoke run and the multi-plane runs. Only the manager writes Machine and
Installation status as the [status contract](#status-contract) describes; the
standalone and multi-plane runners write their own phases and reasons. The
implemented subset and its gaps are recorded in the [implementation
status](../../development/README.md).

### Implementation status

| Area | State |
| --- | --- |
| The public kinds, exact CPU and memory matching, and the pinned requested-hardware snapshot | Implemented |
| Offerings, assignments, and publication of classes and profiles into consumer projects | Implemented |
| Allocation on custody, with one winner per server and recovery after a lost response | Implemented |
| Installation of a managed image, as one `DeviceInstallation` | Implemented |
| A consumer bootstrap payload, `spec.bootstrapConfigRef` | Partial: the manager refuses an Installation that sets it with `UnsupportedInstallation`; only the standalone smoke run reads it |
| Release through the access, network, address, operations, cleaning and quota gates | Implemented |
| Machine `Ready`: bound, with the network ready | Implemented |
| Milo quota claim | Implemented, and unused: no packaged mode configures a quota client |
| `spec.initialInstallationRef` | Not implemented; a Machine that sets it is refused with `InitialInstallationUnsupported` |
| `Releasing` condition and readiness that follows observed power or installation | Not implemented |
| Cancelling an unfinished Installation when it is deleted | Not implemented; deletion does nothing |
| Delegated PXE installation, customer-driven Redfish, and console access | Not implemented; see the [PXE installation enhancement](../pxe-installation/README.md) |
| Caller-preserving production admission, the admission fence, and the provider-project retirement guard | Not implemented |

## Motivation

The [Fleet proposal][fleet-proposal] describes a broad infrastructure platform.
Implementation needs a smaller contract that standalone customers and managed
platforms can share. That contract must keep one consumer's actions within its
project and prevent Fleet from assigning occupied or unclean capacity to another
consumer.

### Goals

- Separate reusable hardware requirements from provider offerings and observed
  hardware.
- Allocate each `MachineCapacity` to at most one customer `Machine` through one
  shared allocator.
- Preserve distinct asset, allocation, installation, and managed-node identities.
- Retain authorized inputs before execution and recover work after failures.
- Complete release even when a consumer deletes its namespace or project.
- Block provider-project deletion while allocations or cleanup obligations remain.
- Verify these guarantees through real Milo integrations and a durable simulator.

### Non-goals

This enhancement excludes procurement, full physical inventory, console
access, BMC execution (the [device custody and operations](../device-operations/README.md)
enhancement owns it), network implementation, OS policy composition, managed
clusters, `NodeClaim`, rollouts, and node services. The [OS images
enhancement](../machine-images/README.md) proposes the image catalog.

The later bare-metal release must qualify real hardware, network handoff,
cleaning, and a supported non-Talos OS. Simulated results do not satisfy that gate.

## Proposal

Fleet will let authorized projects discover provider capacity, allocate machines,
optionally install an OS, control power, and release capacity. Providers retain
ownership of the physical machines; consumers manage their allocations within
their own projects.

### User stories

- A provider publishes offerings and controls which machines consumers can use.
- A consumer chooses an offering and hardware profile, defines custom requirements
  when permitted, and operates the machine without creating a managed cluster.
- A service operator diagnoses blocked requests and recovers interrupted
  provisioning or cleanup without disrupting other allocations.

### Managing allocated machines

Consumers list Machines to see pending requests and allocated machines.
Each Machine remains the management handle for its allocation and shows hardware,
location, IP assignments, power, and readiness. Fleet reports why allocation is
blocked, including unavailable capacity, an ungranted offering or profile, or a
network that is not ready. Consumers can attach interfaces to existing project networks through
Galactic VPC. Attachments follow network policy and do not automatically grant
Internet access.

Installation is optional. Consumers choose between two handoffs:

- **Allocate only:** Receive a prepared, powered-off machine and install an OS
  later. Fleet does not promise a bootable OS at handoff.
- **Allocate and install:** Create the Machine, then request an approved OS with
  optional bootstrap configuration in an Installation. A Machine is ready once it is bound and its network is ready; an
  installation is a separate request with its own status.

A reinstall creates a new Installation and preserves the same Machine and capacity.
Consumers follow progress on that request. Installation history records outcomes;
Fleet does not continuously manage the running OS.

Deleting a Machine starts release and cleanup before another consumer can use the
machine. Deleting a completed Installation leaves the OS and allocation in place.

### Resource relationships across projects

MachineOffering owns provider policy; MachineClass publishes its consumer view.
MachineOfferingAssignment controls acquisition access; profiles contain immutable
hardware requirements, not installation or management policy.
An offering can support several profiles, and a profile can serve several
offerings. Consumers can define custom profiles where the offering permits them.

The diagram shows resource references with solid arrows and profile publication
with a dashed arrow:

![Public resource relationships across provider and consumer projects](diagrams/public-resources.svg)

Projects can share an offering's capacity without sharing networks or provider
inventory access. MachineCapacity resources stay in the provider project;
networks stay in the consumer project.

Fleet retains allocation and cleanup state in the provider project when a
consumer project is deleted:

![Provider-project allocations and operations retain the consumer allocation](diagrams/private-records.svg)

Provider retirement should stay blocked while allocations, operations, or cleanup
obligations remain, and a retirement request does not authorize wiping active
machines. The retirement guard is not implemented.

### Notes, constraints, and caveats

This proposal narrows the existing [allocation][allocation],
[publication][publication], and [installation][installation] contracts. APIs remain
provisional. Initial validation uses simulated capacity; production hardware
support requires the [qualification work](#non-goals).

### Risks and mitigations

- **Unauthorized access:** [Authorization checks](#request-authority) restrict
  consumers to permitted offerings and actions.
- **Double allocation:** [Coordination guarantees](#durable-coordination) keep
  capacity exclusive until release completes.
- **Lost cleanup obligations:** [Project lifecycle controls](#release-and-project-lifecycle)
  preserve recovery through consumer deletion. The guard against premature
  provider removal is not implemented.
- **Repeated destructive work:** [Execution recovery](#provider-execution-and-recovery)
  never retries an operation; one that cannot be proven ends `Failed`.

Fleet, Milo, provider, and consumer API maintainers must review authorization,
lifecycle, recovery, and cleanup before implementation. Review assignments remain
open.


## Design details

### API design

The server applies defaults before capturing the request digest and rejects
unknown behavioral fields or unsupported required capabilities. The projector
alone writes status.

Examples show selected fields; [complete responses](api-examples.md) include all
condition fields and hardware details. Identifiers and timestamps are synthetic.

Public references use scoped names. Fleet resolves them under current permissions
and retains API-server-local object-incarnation evidence privately. Deleting and
recreating a name cannot replace an accepted dependency. Standard Kubernetes
metadata remains available, but no Fleet reference requires a caller-supplied UID
and no UID crosses a project or location control-plane boundary.

Immutable Installation names guard replacement of an allocation's installation
state. Fleet retains the resolved predecessor incarnation privately; customers do
not copy an opaque revision, UID, or epoch between requests.


#### MachineClass

Provider operators own `MachineOffering` and `MachineOfferingAssignment` in
`provider.metal.datumapis.com`, in the provider project only. A `MachineClass`
in `metal.datumapis.com` is the publisher-owned consumer view of one offering,
never a provider policy definition. Consumer roles hold no permission on the
provider group. The [complete examples](api-examples.md#provider-machineoffering)
show each kind in full.

| Kind | Spec | Status |
| --- | --- | --- |
| `MachineOffering` | `profilePolicy` (allowed profile names and whether custom profiles are permitted); `access` (`consoleModes`, `powerControl`); `capacity.machineCapacities` (a namespace and label selector Fleet allocates from) and `capacity.reservedOnly` | `observedGeneration` and `reservations`, one entry per project a reserved-only offering reaches, with `published` and a reason |
| `MachineOfferingAssignment` | `machineOfferingRef`, `audience` (every entitled project, or one named project), `profiles` (`AllSupported` or a `Selected` list) and `state` (`Active` or `Suspended`) | `observedGeneration`, delivery counts and conditions |
| `MachineClass` | `source`: a typed `publisherRef` (a Milo Project or a standalone Namespace) and a `machineOfferingRef`. Immutable | `evaluatedRevision`, `resolvedClass` (the permitted `profilePolicy` and `access`) and a `SourceResolved` condition |

The offering is a portable service promise plus the selector Fleet allocates
from. The selector, the executor configuration, and BMC enrollment stay in the
provider project; the class carries none of them. An assignment's offering and
audience are immutable. Grants are additive: a project's grant for an offering
is the union of every Active assignment that reaches it, and a reservation
grants a reserved-only offering to the project it names.

Resolution follows one hop from the class to its offering and rejects consumer-authored
policy overrides. Fleet checks current offering policy and grants when it
accepts a new Machine. An accepted Machine keeps the accepted class, offering
and profile through later edits. Withdrawing an offering or assignment blocks
new allocations; it never affects an existing allocation. See [provider offerings
and consumer access](../../development/provider-offerings.md) for the
publication and acquisition rules.

An offering must allow named profiles, custom profiles, or both. Approval
applies to a profile's lifetime: the publisher copies a provider profile into a
consumer project, and a Machine can use the copy only while its name and contents
match the source. A recreated or edited source blocks the entry until the
provider publishes a new name.

#### MachineProfile

Providers publish named profiles into consumer projects. Consumers can create
custom profiles with the same schema where the offering permits them. A
profile is immutable and cluster-scoped, and its `status.conditions` holds a
`Published` condition only on a copy the publisher wrote.

| Requirement | Shape |
| --- | --- |
| `cpu` | `architecture` and `cores`, both required. Cores is a positive integer of physical cores across sockets |
| `memory` | `capacity`, required: a positive integer byte quantity with an optional binary (`Ki` to `Ei`) or decimal (`k`, `M` to `E`) suffix |
| `gpus` | `count`, `vendor`, `models`, `memoryPerDevice` |
| `disks` | Named groups with `count`, per-disk `capacity`, `media` and `interface` |
| `interfaces` | Named physical ports with `type` and `speed` |

CPU and memory are **exact** requests. Minimums, maximums, ranges, and
fractional, milli, signed, or exponent forms are rejected by CRD validation, and
Fleet revalidates stored objects before use. The allocator matches only
capacity whose observed cores and installed memory equal the request; quantities
compare by value, so `128Gi` equals `131072Mi`. A larger machine is never
silently substituted.

GPU, disk, and interface requirements keep numeric constraints with inclusive
`min` and optional `max`, or `exact` alone. Counts are integers, capacities are
byte quantities, and speeds are bits per second (`10G` means 10 billion bits per
second). Negative values, empty constraints, inverted bounds, duplicate group
names, and unknown units or required capabilities are invalid. An omitted
constraint imposes no requirement; GPU count `exact: 0` excludes GPUs.

Counts apply to matching devices. Each interface entry requires one port; disk
groups and interface entries cannot share a device. Missing observations cannot
satisfy a requirement. A profile does not resize an existing machine.

Changing requirements requires a new profile, including for published copies.
Deleting a profile blocks new admissions while preserving retained allocation
and release contracts. A MachineAllocation records the accepted class, offering
and profile with their generations and digests, and the exact CPU and memory it
allocated against. A record that does not decode in the current shape is not
read.

#### MachineCapacity

Provider operators own MachineCapacity policy. The location backend owns BMC
enrollment, credentials, and adapter routing. A capacity is namespaced in the
provider project, belongs to one rack slot, and is named for the slot's
DeviceClaim.

| Field | Meaning |
| --- | --- |
| `deviceClaimRef` | Required and immutable: the DeviceClaim for the slot. The capacity takes its name, so a slot has at most one capacity |
| `deviceRef` | The Device attached to the slot. Optional: a capacity without one is planned, is never available supply, and stays `Disabled`. Set once, then never changed or cleared |
| `expectedMachineProfileRef` | The profile a planned slot is expected to satisfy; required while no Device is attached |
| `expectedDelivery` | Optional date a planned slot's server is expected; staff information, never shown to a consumer |
| `allocationPolicy` | `Enabled` or `Disabled`. Registration creates `Disabled` capacity so importing a record cannot expose occupied hardware |
| `cleaningPolicyRef`, `reclaimPolicy` | The cleaning policy each allocation pins, and `Retain`, the only reclaim policy |
| `locationRef`, `reservedFor`, `reservationReleasePolicy` | Placement and an optional reservation for one project |
| `httpsInstall` | The boot interface and target disk of a server Fleet installs |

The capacity projector derives `status.hardware` and the `Prepared`, `Healthy`
and `Available` conditions from commissioning and discovery evidence and from
custody. Operators cannot make capacity available by editing status, and the
allocator reads live inputs rather than these conditions. `Prepared` is `True`
with reason `Commissioned` after a passing commissioning under the current plan.
`Healthy` is `True` with reason `EvidenceCurrent` while discovery is current and
the Device's identity matches what commissioning recorded; discovery that is
missing or old gives `Healthy=False` with reason `DiscoveryNotCurrent`.
`Available` also requires custody holder `None`, an enabled policy and a
resolvable cleaning policy.

References resolve within the provider project and namespace. Enrollment
enforces one canonical asset identity across all MachineCapacity resources.
Importing records grants no provisioning authority or allocation eligibility.
Allocations determine occupancy. MachineCapacity deletion must settle
allocation and operation obligations through the [release
protocol](#release-and-project-lifecycle).

#### Machine

The consumer creates and lists Machines in its own project. The Machine remains the
management handle after allocation; its status describes the allocated machine.
The [complete example](api-examples.md#machine) shows every field.

| Field | Meaning |
| --- | --- |
| `spec.machineClassRef`, `machineProfileRef`, `locationRef` | Required, immutable local names for the class, the profile and the permitted location |
| `spec.networkInterfaces` | Optional, immutable. Each entry names a profile interface slot and a project Network, with `ipFamilies` (IPv6 by default), extra `addresses` by class and a `reclaimPolicy` (`Delete` or `Retain`) |
| `spec.powerState` | `On` or `Off`. Unset leaves power unmanaged; it is the only field that changes after creation |
| `spec.creator` | The authenticated caller, recorded by the admission webhooks and immutable |
| `spec.initialInstallationRef` | Not implemented. A Machine that sets it is refused with `Accepted=False`, reason `InitialInstallationUnsupported`. Create the Machine, then create an Installation that names it |
| `status.requestedHardware`, `acceptedProfileRef` | The pinned request and the accepted profile |
| `status.allocatedHardware`, `placement` | The hardware snapshot and location captured at allocation |
| `status.network` | Per-interface assignments and conditions from the network owner |
| `status.power` | Observed power, `On`, `Off` or `Unknown`, independent of `spec.powerState` |
| `status.currentInstallationRef` | The Installation that last succeeded. Absent before the first success. A failed installation leaves it naming the previous Installation |
| `status.phase`, `conditions` | `Ready` or `Pending`, and the conditions in the [status contract](#status-contract). The multi-plane runner also writes `Bound` and `Released` |

Machine creation captures the caller without reserving capacity. Missing
dependencies leave the Machine pending with a reason such as
`MachineClassPending`. A new Machine is checked against the catalog and the
project's current grants before anything is reserved; an unmet grant gives
`AccessNotGranted`.

A named profile must be the provider-approved profile or its protected published
copy. Matching names or requirements do not establish that relationship. Other
profiles take the custom path, which the offering must permit.

A MachineAllocation retains the accepted offering and profile, the hardware
snapshot, and the cleaning policy through source changes or deletion. Offering
or assignment withdrawal blocks new allocations, not an existing one. Later
observations can change readiness, but a bound Machine never moves to another
server. Owner references cannot replace Fleet's release protocol.

##### Requested hardware

Implemented. `status.requestedHardware` lets listings show what a Machine asked
for without resolving its MachineProfile client-side. It differs from
`status.allocatedHardware`, which remains the snapshot of hardware actually
assigned and stays absent until allocation.

- **Resolution.** A controller copies `cpu` and `memory` exactly from the
  referenced MachineProfile in the Machine's project. It records provenance in
  `source`: `machineGeneration` is the Machine generation at resolution,
  `profileRef` and `profileGeneration` identify the profile, and `profileDigest`
  is `sha256:` over the complete resolved profile spec. Status exposes names,
  generations, and a digest, not object UIDs. A same-name recreation with equal
  contents yields an equal digest and an equal request.
- **Pinning.** The first successful resolution accepts the request and pins the
  snapshot. The resolver never resolves a pinned snapshot again, and a CRD
  transition rule rejects any status write that changes or removes it. Profile
  specs are already immutable, so the remaining hazards are deletion and
  same-name recreation; neither changes the snapshot. The Machine's
  `machineProfileRef` is immutable, so the snapshot cannot describe another
  profile. Later Machine generations, such as power-intent changes, keep the
  original `machineGeneration`. Synthetic staging rejects allocation with
  `Accepted=False`, reason `RequestedHardwareConflict`, when the current
  profile no longer requests the pinned values.
- **Unresolved is explicit.** Until resolution succeeds, the snapshot is absent
  and `RequestResolved=False` carries one of `ProfileNotFound`,
  `ProfileDeleting`, or `ProfileInvalid` (the stored profile is not an exact
  request). Fleet never defaults, infers, or chooses a value. An unknown
  profile read result is retried and written as neither success nor failure.
  `RequestResolved=True` uses reason `Resolved`. The condition reports request
  resolution only: it does not imply admission, authorization, capacity, or
  readiness.
- **Writer.** `fleet-manager`'s requested-hardware projector is the only
  controller writer of `requestedHardware` and `RequestResolved`, in every
  environment. The manager builds one projector per engaged project (every
  project with an Active `metal` ServiceConsumer, or the one named project in
  single mode), bound to that project's identity and client. Other Machine
  status writers carry both fields forward unchanged. The standalone smoke
  runner applies the same resolve-once function to its fixture Machines.
- **Enablement.** Resolution needs only read access to Machines and
  MachineProfiles and `machines.updateStatus` in the project; the controller
  role already grants these, and it must apply in every consuming project. It
  runs in every configuration, including production, where no provider is
  configured and every lifecycle handler stays blocked. It needs no
  `--synthetic-staging`, provider, allocation, or quota. The code, roles, and
  manifests are implemented and tested; production configuration,
  credentials, and role bindings are environment-owned and not yet wired.
  Until they are, production Machines stay unresolved.
- **Listings.** The Machine printer columns show `Requested CPU` and
  `Requested Memory` from `status.requestedHardware`. `Profile`,
  `Allocated CPU`, and `Allocated Memory` are wide columns (priority 1), shown
  with `-o wide`. They keep the assigned hardware visible without placing two
  similarly named CPU and memory pairs in the default listing. MachineProfile
  listings show `Architecture`, `CPU`, and `Memory`.

[Allocation ordering](#allocation-and-quota-integration) keeps network
preparation and installation from waiting on each other's results.

##### Network interfaces

Interface names map to MachineProfile slots, not OS devices. Fleet rejects
unknown slots and duplicate names.

Network references stay within the consumer project. Fleet checks network-use
permission in the selected namespace. Machine read permission exposes the network
summary; following the [Network reference][nso-network] requires permission on
the Network itself.

Fleet requires every requested interface to satisfy `Allocated`, `Prepared`, and
`Programmed` before reporting `NetworkReady`. These conditions observe the Machine's
generation and follow the [status contract](#status-contract). Networking owns
assignments, attachment, and release; the [Galactic integration
contract](#galactic-vpc-api-integration) defines how Fleet uses those results.



#### Installation

Consumers change an OS by creating a new Installation against the same Machine.
An Installation shares its Machine's project and namespace. The whole spec is
immutable, so recovery uses the same authorized inputs. The [complete
examples](api-examples.md#installation) show a first install, a reinstall and a
failure.

| Field | Meaning |
| --- | --- |
| `spec.machineRef` | The Machine to install |
| `spec.expectedPredecessor` | Required. `type: None` for a Machine with no current installation, or `type: Installation` with the name of the Machine's `status.currentInstallationRef` |
| `spec.imageRef` | A `MachineImage` in the consumer project. Fleet resolves it through its publication record, checks it against the server's architecture and firmware mode, and retains its digest |
| `spec.bootstrapConfigRef` | Optional bootstrap data. The manager refuses an Installation that sets it with `UnsupportedInstallation`. Only the standalone smoke run reads the Secret, under its own identity, and seals it for the operation |
| `spec.creator` | The authenticated caller, recorded by the admission webhooks |
| `status.phase` | `Pending`, `Installing`, `Ready` or `Failed` |
| `status.resolvedImage`, `completedAt` | The admitted image and digest, and when the operation ended |
| `status.conditions` | `Accepted` and `Ready` |

Fleet creates one `DeviceInstallation` operation for an Installation on the
server its Machine's allocation holds. The operation is named from the
allocation and the Installation, so a retry after a lost response finds the same
operation and never creates a second. `Ready=True` with reason `FirstBootVerified`
means the installed OS reported its first boot from the target disk. It does not
describe guest health, and a completed Installation grants Fleet no continuing
authority over the OS.

A phase of `Ready` or `Failed` is final. An Installation that Fleet will not
perform is `Failed` with `Accepted=False` and a reason: `MachineConflict`,
`PredecessorMismatch`, `InstallationConflict`, `AllocationOnly`,
`UnsupportedInstallation`, or an image refusal. An Installation whose Machine is
missing or not yet bound stays `Pending` with `Accepted=Unknown` and the reason
`MachineNotFound` or `MachineNotBound`, and a Machine event wakes it.

##### Predecessor rule

The precondition prevents competing installs from replacing an unexpected OS.
Fleet reads the Machine's `status.currentInstallationRef` when it admits an
Installation:

- With no current installation, only `None` is admitted.
- With a current installation, only `Installation` naming exactly that
  installation is admitted.
- Any other request is refused with `PredecessorMismatch` and causes no effects.

Fleet sets `status.currentInstallationRef` when an Installation succeeds.
Several paths write it, one for each way an Installation can run: the manager,
the standalone runner, and the multi-plane runner and its media path. They do
not share one writer. The manager writes the reference before the Installation
reports `Ready`, so a retry after either write failed repeats both; the runners
write the Installation first. The multi-plane runner also clears the reference
when it releases the Machine.

An installation that fails, including one that ends with its effect on the disk
unproven, leaves the reference naming the previous Installation. A later
Installation that names that previous Installation is admitted. The check
compares names only; it does not ask whether the failed work changed the disk.

**Known gap, not implemented.** The design rule is that uncertain work
withholds a usable predecessor: after an unproven failure the next Installation
should name no predecessor. Fleet does not apply it. Until it does, an operator
who sees an unproven failure must treat the Machine's disk as unknown whatever
`currentInstallationRef` says.

The predecessor check is not atomic with operation creation. Custody admits one
operation at a time on a server and queues a `DeviceInstallation` behind a
running one: the later operation stays `Pending` with the reason
`OperationInProgress` until the first ends. Two Installations created together
that name the same predecessor can therefore both be admitted, and the second
runs after the first ends.

##### Deletion

Deleting an Installation does nothing to a running operation: cancelling an
unfinished Installation at a safe boundary is not implemented. Deleting a
completed Installation leaves the OS and the allocation in place. The operation
and its fence history remain in the provider project.

#### Status contract

The manager writes Machine and Installation status to this contract. The
standalone and multi-plane runners write their own phases and reasons. Every
condition uses this structure; resource examples abbreviate it:

```yaml
conditions:
  - type: Ready
    status: "False"
    # Generation ties the observation to desired state; transition time records
    # a change in value. Neither proves that external evidence remains fresh.
    observedGeneration: 1
    lastTransitionTime: "2026-10-27T12:00:00Z"
    reason: NetworkPending
    message: "The network owner has not programmed every interface."
```

Conditions report `True`, `False`, or `Unknown`. Empty status or an absent
condition means `Unknown`; reconciliation must not infer success from absence.
Conditions report Fleet's last assessment. If a projector stops, public
conditions can remain stale, so a client cannot infer freshness from a
transition time or matching generation. Fleet decides allocation, installation
and release from custody and the retained records, never from a public
condition.

Fleet has no `Unknown` operation phase. An operation whose result Fleet cannot
prove, such as one whose deadline passed, whose evidence is missing, or whose
site cannot say what the server did, ends `Failed` and is marked unproven. The
requester creates a new operation. See [operations that do not prove their
result](../device-operations/README.md#operations-that-do-not-prove-their-result).

Each resource defines its conditions:

- **MachineProfile:** `Published` is `True` with reason `SourceCopied` on a copy
  the publisher wrote. A custom profile has no status.
- **MachineOffering:** no conditions. Its status lists reservation grants.
- **MachineClass:** `SourceResolved` is `True` when the publisher resolved the
  exact provider offering and this project's grants. It promises neither capacity
  nor use permission to every reader.
- **MachineCapacity:** `Prepared`, `Healthy` and `Available`, derived from
  commissioning, discovery and custody as the [MachineCapacity](#machinecapacity)
  section describes. When discovery is not current, `Healthy` is `False` with
  reason `DiscoveryNotCurrent`, and `Available` follows it to `False`. No
  `EvidenceStale` reason exists, and no separate projector check guards
  allocation against a stopped projector: the allocator evaluates live inputs
  itself.
- **Machine:**
  - `RequestResolved` reports only whether the exact requested CPU and memory
    were resolved and pinned (see [requested hardware](#requested-hardware)).
  - `Accepted` is `True` with reason `Admitted`, or `False` with the reason a
    request was refused, such as `InitialInstallationUnsupported`,
    `AccessNotGranted` or `RequestedHardwareConflict`.
  - `Bound` is `True` with reason `MachineAllocationActive` while custody names
    the Machine's allocation. While it waits it is `False` with a reason such as
    `InsufficientCapacity`, `AwaitingDelivery`, `MachineClassPending`,
    `PublicationPending` or `CustodyLost`.
  - `NetworkReady` requires every requested interface to be allocated, prepared
    and programmed. An empty interface list gives `True` with
    `NoAttachmentsRequired`. A known block gives `False` with a reason such as
    `NetworkPending`, `NetworkNotReady` or `NetworkUseNotAuthorized`, and an
    unreadable network owner gives `Unknown`.
  - `Ready` is `True` once the Machine is bound and its network is ready. Observed
    power and the outcome of an installation do not affect it. A server bound
    without an install target is `Ready=False` with reason `AllocationOnly`. A
    server whose release cannot be proven stays bound with `Ready=False` and
    reason `ReleaseUnproven`.
  - No `Releasing` condition is written. A Machine being released is deleting.
- **Installation:** `Accepted` is `True` once Fleet created the operation, and
  `Ready` follows the operation's result as the [Installation](#installation)
  section describes.

Status omits unresolved results: a Machine has no requested-hardware snapshot
before profile resolution, no placement or allocated hardware before allocation,
no accepted profile before admission, and no current installation before a
successful installation. Power intent cannot establish observed power. Network status
appears after the network owner is read; unassigned addresses remain absent.
Consumer-visible status excludes allocation and operation identifiers,
inventory mappings, BMC endpoints, credentials, bootstrap bytes, and bearer
capabilities.

### Milo project integration

This section and the next two state requirements. The manager routes by the
authenticated project and keeps per-project caches, and the creator webhooks
record the caller, but production source-use checks, entitlement checks and the
admission fence are not implemented. The [implementation
status](../../development/README.md) lists what exists.

Fleet accepts project context only through Milo's authenticated API-server path.
It rejects missing, conflicting, or organization-only context and exposes no
unscoped global list. Client headers, annotations, and request fields cannot
select a tenant. The [source review](../../proposals/fleet-management/machine-lifecycle-source-review.md#milo-integration-evidence)
records the routing fields.

The project name selects a route; the root ResourceManager Project UID identifies
its lifetime. `user.Info.UID` identifies the caller. Following the [IPAM tenancy
implementation][ipam-tenancy], Fleet uses these internal keys:

```text
ProjectKey = (Milo authority ID, root Project UID)
ObjectKey  = (ProjectKey, API group/resource, namespace, name)
ObjectID   = (ProjectKey, resource UID)
```

The initial deployment uses one operator-configured Milo authority. Every query,
cache key, list/watch filter, continuation token, and work item includes
`ProjectKey`; namespaced records also retain the Namespace UID. Classes and
profiles span a project; MachineCapacity resources, Machines, and Installations are namespaced. An
Installation shares its Machine's project and namespace. These rules also apply
when provider and consumer are the same project.

Before admission or status writes, Fleet verifies the root UID and control-plane
lifetime. A changed lifetime invalidates cached clients and work. API loss does
not prove deletion; unavailable identity, authority, or required records block
the operations that depend on them. Resource versions from separate project APIs
cannot order cross-project transactions.

### Authorization and publication

Register separate Milo IAM permissions for CRUD, source `use`, Machine `install`,
status, and private coordination. [ProtectedResource][milo-protected] requires
the authorization provider to enable subresource permissions. Admission must
enforce the [API writer boundaries](#api-design) and protect immutable fields,
reserved metadata, published profiles, and service finalizers. Labels and field
managers cannot establish ownership or permission.

Separate service roles enforce one writer per configuration surface:

- The publisher writes consumer class references, protected profile copies, and
  provenance mappings.
- The coordinator writes accepted inputs, allocations, operation authority, and
  release progress in the provider project.
- Executors submit authenticated observations and completion evidence for
  admitted operations; the projector alone writes public status.

Ordinary provider operators cannot edit or delete coordination records, bypass
lifecycle guards, or read consumer bootstrap secrets. Scoped IAM and admission
must enforce these restrictions even when one process implements several roles.
The initial deployment accepts enrollment only from operator-controlled providers.

#### Request authority

Machine admission checks the initiating principal's local create permission,
provider-project `machineofferings.use` and effective acquisition access through
MachineOfferingAssignment, and local `machineprofiles.use`. Published
profiles also require `machineprofiles.use` on their canonical provider source;
custom profiles require no provider-profile grant. Cross-project checks preserve
the caller and change only the target scope, as the [IPClass checker][ipam-class-use]
does. Controller credentials cannot substitute for caller authority.

Reads, lists, and watches of published profiles and class summaries enforce
current source-use permission, including revocation. Source-use grants confer no
inventory access or purchasing authority. Milo's [PolicyBinding
schema][milo-policybinding] supports User, Group, and ServiceAccount subjects,
not Project subjects, so grants target request principals.

Retain the initiating User or ServiceAccount UID without storing bearer tokens.
Asynchronous admission resolves current identity and group membership; unavailable
checks leave the request pending with `AuthorizationUnavailable`. Loss of access
before allocation requires a new request after access returns. After allocation, actions
use current Machine permissions and the retained contract; the creator's departure
does not reclaim the machine.

Each action needs separate admission. Installations require Machine `install`,
image-use permission for managed images, and current secret/endpoint permissions
for their selected source. They use retained capabilities rather than reacquiring
a withdrawn offering or assignment; explicit safety/suspension still applies.
Power changes retain their own caller and generation. Network resolution checks the caller's network-use
permission in each selected namespace and the required address authority. These
checks are Fleet integration requirements, not permissions granted by references.

#### Entitlement and publication

Admission requires an Active consumer service entitlement and no applicable
suspension. [ServiceEntitlement][catalog-entitlement] tracks suspension separately
from phase. The [provisioner][catalog-provisioner] checks existing-object ownership
before applying references; Fleet must separately enforce source-use permission.

Retain publication provenance independently of copied fields, labels, and status.
The following are protected service records, not fields a customer authors:

```text
(consumer project, local class name + private incarnation evidence)
  -> (provider project, MachineOffering name + private incarnation evidence, contract digest)
(consumer project, local profile name + private incarnation evidence)
  -> (provider project, source profile name + private incarnation evidence, requirements)
```

Publication must copy profile requirements exactly, reject name collisions and
unauthorized sources without exposing foreign inventory, and keep unresolved
publication pending. Same-project use skips publication but still requires
authorization. The [Machine rules](#machine) determine whether a resolved
profile follows the named or custom path.


### Durable coordination

The provider project owns allocation and operation records, retained inputs, and
release evidence. They are service-controlled and excluded from the consumer API.
Records survive consumer deletion and Machine garbage collection; unsettled
obligations do not depend on cross-project owner references or cascading
deletion. Fleet stores them as Kubernetes objects and orders writes with
conditional updates; it keeps no separate ledger. The [device custody
guide](../../development/device-custody.md) describes the write order and crash
recovery.

Missing records block effects. Recovery uses retained authority and inputs
rather than reconstructing them from public status.

#### MachineAllocation record

A `MachineAllocation` is immutable except for its status. It is named from the
Machine's project and Machine incarnations, so a retry finds the same allocation
and a same-name Machine never inherits it. It retains:

- **Identity:** the consumer (a typed Milo Project or standalone Namespace), the
  Machine, the MachineCapacity and the Device.
- **Accepted contract:** the class, offering and profile, each with its name,
  generation and digest, plus the exact CPU and memory and the hardware snapshot.
- **Authority:** the authenticated principal and the admission decision.
- **Quota:** the Milo quota claim, when one was reserved.
- **Cleaning:** the pinned cleaning policy and the drives it covers.
- **Install target:** the boot interface and target disks, or the allocation-only
  marker for a server Fleet does no work on.
- **Status:** the phase (`Pending`, `Active`, `Releasing`, `Released`), the current
  wipe step, the boot address claims to release, and network claims.

The backend enforces one live allocation per Machine and one holder per server.
Custody is the single conditional update that decides which Machine wins a
Device; capacity conditions only pick candidates. A released allocation is
terminal, and reuse creates a newly named allocation.

#### Operation record

Device operations (`DeviceInstallation`, `DeviceWipe`, `DevicePowerOperation`)
retain authority, inputs and dispatch intent before effects. An operation names
its allocation, the exact image digest and bootstrap reference, the boot
network and the delivery method, and the fence that a worker's results must
match. Retries use the retained inputs, and a changed plan under the same name
conflicts. See [device custody and operations](../device-operations/README.md).

### Allocation and quota integration

Resolve the class, profile and location, and check network feasibility, before
selecting hardware. The allocator then writes in a fixed order: the quota claim,
then the MachineAllocation, then the custody claim. A retry after a lost response
finds each by name.

![Allocation sequence from validation through allocation and operation dispatch](diagrams/allocation-sequence.svg)

The allocator acquires quota before it selects capacity and holds it while the
Machine waits. A Machine that finds no eligible supply stays pending with
`InsufficientCapacity`, or `AwaitingDelivery` when its project's reserved server
has not arrived, and keeps its claim. Planned capacity relies on this. The claim
is named from the Machine, so deleting the Machine releases it even though no
allocation exists. A losing allocation contender selects again or stays pending.

An allocation that never held its Device is withdrawn when another holder took
it, and the allocator selects again. An `Active` allocation that lost custody is
not repaired: the Machine reports `CustodyLost` until an operator resolves it.
After allocation, the machine-specific inputs are materialized from assigned
addresses and prepared network configuration. Attachment completion does not
gate installation.

#### Quota custody

Milo owns quota. Fleet requests one unit of machine-count quota for each Machine
through a Milo `ResourceClaim` named from the consumer project and Machine. Only a
granted claim reserves quota; a pending claim makes the allocator retry. Fleet
holds each claim with its own finalizer so that deleting the claim or its
namespace cannot free the quota early. Release deletes the claim and removes the
finalizer, and reports the quota free only when the claim is gone.

The quota path is implemented and verified by unit tests, but it is inert: Fleet
claims quota only where a Milo quota client is configured, and no packaged mode
configures one. The allocator then reserves nothing and the quota gate of a
release has nothing to do. Milo supplies neither a protected custody anchor nor a
release acknowledgment, so Fleet's finalizer stands in for both and anyone who can
update the claim can remove it.

#### Admission ordering

An authorization check followed by a commit cannot order concurrent revocation.
The design calls for an admission fence covering IAM, entitlement,
project and namespace lifecycle, quota, class and profile policy, eligibility,
and provider retirement. If invalidation wins, the Machine cannot bind; if
allocation wins, later changes follow the active-allocation contract.

This fence is not implemented. It needs a Milo integration protocol that Milo
does not provide, and separate API resource versions and cached reads cannot
establish the order. Production cross-project allocation fails closed until it
exists.

### Provider configuration resolution

The allocator resolves a class, a profile and a location into a candidate server
as a whole, from live inputs: capacity that is enabled, in the offering's
selector and namespace, in the requested location, not reserved for another
project, and whose commissioning, discovery and cleaning policy qualify it. The
[capacity projector](#machinecapacity) supplies the evaluation; the allocator
never reads capacity conditions. Hardware requirements match against the
discovered hardware: exact CPU and memory, and the GPU, disk and interface
constraints of the profile.

A request that no capacity satisfies stays unbound with `InsufficientCapacity`.
A capacity with no usable cleaning policy, or without the physical inputs its
install needs, is skipped, and the Machine reports why if none remains. The
selected configuration and a hardware snapshot are retained on the
[MachineAllocation](#machineallocation-record). Admitted work uses its retained
inputs; Fleet does not substitute a configuration.

The installation resolver supplies the image and its bootstrap data; Fleet does
not compose partition or filesystem layout. Release retains the asset and
cancels no supplier subscription.

### Galactic VPC API integration

Fleet submits requirements through [NSO's NetworkInterfaceClaim][nso-interface-Machine].
NSO binds a [NetworkInterface][nso-interface] and assigns addresses; the network
realization owner reports Galactic programming. NSO places backing Machines and
interfaces in [location control planes][nso-interface-design]. Fleet retains
those identities and the selected Network and namespace lifetimes internally.
It never substitutes another Network, including after deletion or name reuse.

NSO supplies MTU and address facts. MAC addresses, routes, and DNS require optional
normalization from verified configuration; the reviewed schema does not expose
them all. Missing values remain unknown. Networking owns policy, routing, public
exposure, and evidence of membership for the selected Network and allocation.
A provider-assigned IP alone cannot establish that membership. Provider management
addresses, provisioning networks, and credentials remain private.

![Network preparation supports optional installation; verified programming gates handoff](diagrams/network-sequence.svg)

The diagram shows dependencies, not mandatory execution order: Galactic
programming may finish before installation. The `NetworkReady` condition
reports `NetworkAttachmentUnsupported` where the location has no physical
attachment, `NetworkNotReady` for a Network that is missing, not ready or does
not carry a requested address family, `NetworkUseNotAuthorized` for a caller
who may not use a Network, and `AttachmentPointUnknown` where inventory does not
say where an interface is cabled. Assignment drift reports
`NetworkConfigurationChanged` and cannot rewrite admitted installation inputs.

Release preserves the shared Network and VPC. `Delete` returns assignments after
verified release; `Retain` preserves interfaces and addresses after verified
detachment. Future adoption requires exact identity and current permission;
Machine-name reuse grants neither. This contract exposes no `networkInterfaceName`
adoption selector.

NSO's current attachment modes cover containers and hypervisors. Physical
attachment mechanics remain outside this enhancement, and the [implementation
status](../../development/manager.md#network) records what the
adapter does today.



### Provider execution and recovery

Typed resolvers supply image inputs, network evidence, and provider access;
missing required evidence blocks dispatch. The [published image
catalog](../machine-images/README.md) supplies image inputs and bootstrap
behavior without accepting arbitrary URLs.

Fleet persists dispatch intent before sending commands. Retries reuse the
operation's name and exact plan; a changed plan under the same name conflicts.
After a lost response, Fleet finds the operation by name rather than creating a
second.

An operation moves through `Pending`, `Admitted`, `Dispatched` and `Verifying`
to `Succeeded`, `Failed` or `Cancelled`. There is no `Unknown` phase, and no
nonterminal state for an outcome Fleet cannot prove. An operation that cannot be
proven ends `Failed`, is marked unproven, and its worker's fence is raised so
the site stops the old worker and refuses its late result. Command acceptance
never establishes completion. Nothing retries an operation; the requester
creates a new one, and admission treats it like any other.

An unproven failure holds what it touched:

- A failed installation leaves the Machine's current installation naming the
  previous Installation, even when its effect on the disk is not proven. This is
  a known gap (see the [predecessor rule](#predecessor-rule)).
- A failed wipe leaves the release's cleaning gate open, so the server stays held
  and is not offered again.
- A boot address reservation that an unproven operation made stays claimed until
  a later operation on the server succeeds.
- A server whose last commissioning failed stays out of the offered pool.

Fleet permits one active effectful operation per server. Sites reject stale
fencing tokens and late results, including after a restart. A Kubernetes
controller lease cannot by itself fence a remote worker.

### Release and project lifecycle

Release uses retained credential, network, address, and cleaning obligations
even after public inputs disappear. It proceeds through custody gates in a fixed
order, and each gate closes only with evidence:

1. **Access:** nothing to release in any mode today.
2. **Network and address:** the network owner detaches each interface and returns
   or retains its addresses; absence of the interface claim closes both gates.
3. **Operations:** an unfinished installation ends first.
4. **Cleaning:** the wipe runs under the pinned cleaning policy and verifies each
   drive.
5. **Quota:** the Milo claim is released last, and reported free only once it is
   gone.

Then custody returns the server to `None` and the allocation becomes `Released`.

![Release gates; an unproven obligation keeps the server held](diagrams/release-gates.svg)

An unproven effect keeps the server and its quota held:

- A server whose release cannot be shown to have found it untouched is refused
  before anything changes. A Machine bound to a server Fleet does no work on
  stays allocated with `Ready=False` and reason `ReleaseUnproven` until staff
  resolve it, and keeps its finalizer.
- A wipe that fails, or a drive discovery no longer reports, leaves the
  cleaning gate open. The server stays held and the quota stays claimed; a brief
  gap in discovery spends no wipe step. After the last wipe step fails, the
  gate stays open until staff act.
- A server whose custody was lost while its allocation was `Active` cannot be shown
  cleaned, and its release reports that instead of completing.

Fleet reports no capacity free until every gate has closed with evidence. The
simulator issues no real console sessions. Lifecycle triggers:

- **Machine or namespace deletion:** The Machine carries a protected finalizer
  from its first reconcile. Deletion closes admission; finalization waits for
  release. A Machine removed without release is released afterwards from its
  retained allocation.
- **Consumer project termination:** The same release continues after the
  consumer API is gone, because the allocation lives in the provider project.
- **Provider retirement:** The [retirement guard](#provider-project-retirement)
  is not implemented.
- **Project or entitlement suspension:** Not implemented as a distinct control.
- **Offering, assignment, or profile withdrawal, or capacity disablement:** Block
  future allocations and preserve existing allocations. Cleanup remains
  authorized.
- **Provider reclaim:** Removing a project's reservation of capacity whose
  reservation release policy is `Reclaim` releases its server through the same
  gates. The Machine reports `ReclaimedByProvider` and is not bound again.

Milo's [project controller][milo-cleanup] waits for cleanup before reclaiming the
control plane, while [suspension admission][milo-suspension] permits deletes and
updates to terminating objects. Fleet must participate in purge and enforce
these effect rules even when its service principal bypasses ordinary admission.

#### Provider-project retirement

This guard is a requirement and is not implemented. No Milo hook or Fleet
control blocks provider-project deletion today.

Establish the guard before the provider holds preparation, quota, allocations,
or admitted operations. Retirement closes new admission for that exact Project
UID and orders the transition against preparation, allocation, and operation
admission. Work either loses admission or remains recorded as an obligation.
Already admitted work must reach a safe boundary; recovery and cleanup remain
available. Public Machine or Machine listings cannot establish that obligations
are settled.

![Proposed provider-project retirement retains the project until all obligations settle](diagrams/provider-retirement.svg)

Milo must consult the guard before purging provider resources, deleting required
namespaces, revoking cleanup access, or removing the project control plane.
A root Project finalizer alone cannot protect dependencies removed earlier.
Protect individual records, artifacts, execution credentials, and quota anchors
from deletion while work needs them. Ordinary provider administrators must not
bypass these guards or remove service finalizers.

Acknowledge retirement only after preparations and quota holds settle, every
allocation completes release, and every executor is settled or fenced with its
permitted effects verified or cleaned up. Retire enrollment and execution
authority and satisfy history and replay retention before allowing purge.
Retirement itself grants no destructive authority; active allocations still
require authorized release. Unproven operations, held servers, and unavailable
evidence keep deletion blocked. Report blockers to authorized provider operators.
These gates also apply when provider and consumer are the same project.

Forced destruction of the provider API or storage bypasses the contract and is
not a release path. Backups and recovery must restore records and authority under
the same Project UID. Missing records cannot establish free capacity. Before
replaying work, reconcile executor fences, predecessor admission, and quota state.
Unresolved divergence blocks effects. Retain records while operations, cleanup,
predecessor checks, or replay risks still need them.



### Implementation decisions

The repository records these decisions:

- **Coordination backend:** Kubernetes objects with conditional updates. Custody,
  allocations and operations are ordinary objects in the provider project; there
  is no separate ledger.
- **Quota adapter:** A Milo `ResourceClaim` named from the Machine, held by a Fleet
  finalizer, as [quota custody](#quota-custody) describes.
- **Unproven outcomes:** An operation that cannot be proven ends `Failed`; there is
  no `Unknown` phase and no automatic retry.

These decisions remain open:

- **Milo admission:** Specify the [ordering protocol](#admission-ordering) and
  current-principal reevaluation, including failure recovery.
- **Project lifecycle:** Define and verify routing, status and finalizer protection,
  and the provider purge hook, including protected service access and races with
  allocation and operation admission. Existing Milo cleanup does not establish
  the required purge ordering.
- **Quota custody:** A protected anchor and release acknowledgment from Milo.

The contracts must also support a future managed-node consumer.

### Acceptance tests

The [acceptance inventory](acceptance-tests.md) lists each required scenario and
the existing test that covers it, or says there is none. Envtest, the standalone
smoke run and both multi-plane runs cover allocation, installation, release and
failure recovery on a persistent simulator. Real Milo tenancy, IAM, entitlement
and quota integrations are not covered; the [Milo acceptance
harness](../../development/test-harnesses.md#milo-acceptance-harness) stops at a blocked
result.

The [source review](../../proposals/fleet-management/machine-lifecycle-source-review.md)
records pinned integration evidence and provider comparisons; it does not
establish deployed versions or qualified Fleet behavior.

## Production readiness review questionnaire

The answers below are targets, not qualified results. Reviewers must approve
this questionnaire before the enhancement moves past alpha.

### Feature enablement and rollback

#### How do operators enable or disable the feature in a live cluster?

Deploy Fleet, register its APIs and IAM resources, and enable consumer
entitlements. Define and test an admission pause that preserves recovery and
release without Milo downtime or machine reprovisioning.

#### Does enabling the feature change any default behavior?

No. MachineCapacity resources default to `Disabled`, and a Machine without `powerState` leaves its power unmanaged.
Creating or importing records cannot trigger provisioning.

#### Can operators disable the feature after enabling it?

Yes, by pausing admission. Keep APIs, provider records, artifacts, and recovery
workers available until obligations end; service removal is unsupported while
allocations remain.

#### What happens if operators reenable the feature after rollback?

Fleet reconciles retained operations, quota, and executor fences before admitting
work. Public status cannot reconstruct an allocation.

#### Are there tests for feature enablement and disablement?

Not yet. Test pause, restart, and resume during preparation, installation, and
release without duplicate effects or lost obligations.

### Rollout, upgrade and rollback planning

#### How can a rollout or rollback fail? Can it impact running workloads?

Incompatible records or fencing protocols can strand work or admit stale workers.
Version both, and block downgrades that cannot recover retained work. An admission
pause must not power off active machines.

#### What specific metrics should inform a rollback?

Pause admission on any duplicate allocation, unauthorized effect, or accepted stale
worker.
Investigate rising unproven failures, cleanup age, quota mismatches, and
reconciliation failures before choosing rollback.

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No. Test compatibility before the first change to persisted state or executor
behavior.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

No. This enhancement introduces a new service contract.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count live allocations, active operations, quota holds, and held servers
from the provider project's records. Public object counts omit obligations retained after
deletion.

#### How can a consumer tell whether the feature works for its instance?

Read Machine and Installation status using the [status contract](#status-contract).

#### What service-level objectives are reasonable?

No measured baseline exists. Set latency and availability targets after simulator
load tests and before production. Exclusive allocation and verified release are
correctness requirements with no error-budget allowance.

#### Which service-level indicators show service health?

Measure admission and operation completion latency, reconciliation success, unproven
failures, cleanup age, quota failures, and dependency availability. Separate capacity
waits from controller failures. Define metric names and aggregation without object
UID labels.

#### Which useful metrics are missing?

All proposed metrics await implementation. Real-adapter provisioning, boot, and
cleaning timings require hardware qualification.

### Dependencies

#### Does the feature depend on specific services?

- **Project APIs and IAM:** Identity, lifecycle, and permission checks. Outages
  block dependent admissions, effects, and status writes; retained authority
  supports recovery where dependencies permit.
- **Service catalog and quota:** Entitlement and quota custody. Unverified
  authority blocks admission; unknown quota release retains the allocation.
- **Provider records and artifact storage:** Authority and exact inputs. Outages
  block new effects; admitted executors follow retained plans and cancellation
  boundaries.
- **Executors:** Execution and verification. An unavailable executor lets an
  operation pass its deadline and end `Failed`; the requester creates a new one.
- **Location, image, and network resolvers:** Placement and execution inputs.
  Missing evidence delays work without substituting defaults. Initial image
  and network fixtures model these interfaces.

Retries use backoff and preserve operation identity.

### Scalability

#### Does the feature add API calls?

Yes: watches, input resolution, authorization, entitlement, quota, and status
updates. Measure throughput and per-project watch cost before setting limits.

#### Does the feature introduce API types?

Yes: the five kinds in [API design](#api-design). Load tests must establish
project and namespace limits; none are claimed yet.

#### Does the feature add cloud-provider calls?

Initially, only simulator calls. Document each real adapter's operations, rate
limits, and retry costs during qualification.

#### Does the feature increase existing object sizes or counts?

Yes: one quota hold per preparation or live allocation, IAM registrations, and
publication references. Measure object sizes and bound status payloads.

#### Does the feature increase latency for operations with existing objectives?

Authorization, quota, and purge traffic can affect Milo; project deletion also
waits for cleanup. Measure both with Milo maintainers before production.

#### Does the feature significantly increase component resource usage?

Records, artifacts, watches, and queues consume storage, memory, and connections.
Use load tests to set retention and per-project concurrency limits without
discarding active obligations.

#### Can the feature exhaust node resources?

Yes. Bound watches, queues, retries, transfer concurrency, and artifact sizes.
Test overload and dependency outages before setting limits.

### Troubleshooting

#### How does the feature react when an API server becomes unavailable?

Fleet pauses dependent admissions and status writes. Recovery continues where
retained authority and available dependencies allow; [dependency
boundaries](#dependencies) also govern effects.

#### What other failure modes should operators investigate?

- **Unproven failure:** Check the operation's `Failed` reason and the Machine's
  `currentInstallationRef`. A failed installation leaves that reference
  naming the previous Installation, so a successor that names it is admitted even
  when the disk is unproven (a known gap). Fleet does not retry.
- **Incomplete cleanup:** Check the allocation's `Cleaning` condition and the
  latest wipe; restore access or evidence. The server and its quota stay held
  until a wipe passes.
- **Unproven release:** A Machine with `Ready=False` and reason `ReleaseUnproven`
  keeps its server until staff resolve it.
- **Quota divergence:** Find the claim by the Machine's name; keep capacity
  unavailable until it is gone.
- **Restore conflicts:** Reconcile executor fencing tokens before resuming
  effects.

Audit logs must retain principals, project identities, allocation/operation names, decisions,
transitions, and evidence references without secrets. Define log levels and verify
these paths through [acceptance tests](#acceptance-tests).

#### How should operators investigate missed service-level objectives?

Find the blocked phase and dependency in conditions and metrics. Follow the
Machine or Installation identity to provider records and operation audit logs.
Check quota and executor state before retrying; pause admission on suspected
correctness violations.



## Implementation history

- 2026-10-27: Drafted the machine lifecycle contract and reviewed pinned Milo,
  IPAM, and service-catalog source.
- 2026-10-27: Adopted the [Datum enhancement template][template]. The proposal
  remains provisional.
- 2026-11-03: Added the first alpha Go types and CRDs. This encodes the public
  contract for review; it does not implement allocation or authorize effects.
- 2026-11-03: Added the standalone persistent provider simulator with retained
  operation inputs, executor fencing, cleanup authority retirement, and
  deterministic lost-response recovery. It has no real hardware authority.
- 2026-11-17: Made MachineProfile CPU and memory exact requests and added the
  pinned `Machine.status.requestedHardware` snapshot, the `RequestResolved`
  condition, its resolver, and requested-hardware printer columns.
- 2026-12-04: Added the provider offering and access APIs as alpha. A
  MachineOffering is the provider's only class definition; a MachineClass is
  only the published consumer view. Assignments grant an offering, or some of
  its profiles, to every entitled consumer or to one named project, and can be
  suspended. Publication builds each consumer's catalog from the assignments
  and checks current access before a new allocation; withdrawing access never
  affects an existing allocation. The offering carries the capacity selector
  Fleet allocates from, and never publishes it. Installation capability policy
  is not on the offering, and the access check is the service's own decision,
  not caller-preserving admission.
- 2026-12-10: Rewrote the contract to the implemented model: allocation and
  installation on device custody, no `Unknown` operation phase, Machine `Ready`
  as bound with the network ready, and the predecessor rule after an unproven
  failure. Initial installation, the `Releasing` condition and Installation
  cancellation are recorded as not implemented.

## Drawbacks

Durable coordination adds storage, recovery, and operational work before Fleet
can provision hardware. The admission-ordering requirement also needs changes or
explicit contracts across several services. Profile publication adds provenance
and permission checks to discovery. Strict cleanup can leave capacity unavailable
for an extended period when evidence or management access fails.

## Alternatives

- **Embed hardware requirements in each class:** This couples a reusable hardware
  contract to an offering's policy and duplicates it across providers. Separate
  profiles let Machines select both responsibilities explicitly.
- **Let profiles select provider configuration IDs:** Provider IDs vary by catalog
  and location. Private resolution keeps profiles portable while retaining exact
  execution inputs.
- **Store allocation authority only in public status:** Project deletion and
  delayed status writes cannot preserve exclusive ownership or cleanup
  authority.
- **Allocate separately for standalone and managed consumers:** Separate
  allocators could assign the same supply and diverge on release rules.
- **Start with a real provisioning backend:** Hardware integration would obscure
  control-plane recovery failures; qualify it after the shared contract works.
- **Add the full inventory, image, and cluster APIs now:** Those APIs do not
  establish the allocation boundary and expand the first implementation.
- **Treat publication as project-wide source-use delegation:** Milo has no
  Project IAM subject. A future delegated principal needs a protected Project
  UID mapping and revocation contract.

## Infrastructure needed

The integration environment needs one provider project, two consumer projects,
Milo IAM, service catalog, quota, provider-project storage,
protected artifact storage, and an independently restartable simulator. Test
tooling must inject lost responses, stale workers, API outages, and restore events.

Fleet owns implementation and design records in this repository. The deploying
repository owns environment-specific deployment configuration. Implementation decisions will
select the storage backend and deployment layout.

[fleet-proposal]: https://github.com/datum-cloud/fleet/blob/24568e13bdc23b4eb360c8f1f38a16d8c59f9a86/docs/proposals/fleet-management/README.md
[allocation]: https://github.com/datum-cloud/fleet/blob/24568e13bdc23b4eb360c8f1f38a16d8c59f9a86/docs/proposals/fleet-management/bare-metal-hardware.md
[publication]: https://github.com/datum-cloud/fleet/blob/24568e13bdc23b4eb360c8f1f38a16d8c59f9a86/docs/proposals/fleet-management/capacity-publication.md
[installation]: https://github.com/datum-cloud/fleet/blob/24568e13bdc23b4eb360c8f1f38a16d8c59f9a86/docs/proposals/fleet-management/os-configuration.md
[milo-policybinding]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/apis/iam/v1alpha1/policybinding_types.go
[milo-protected]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/apis/iam/v1alpha1/protectedresource_types.go
[milo-cleanup]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/internal/controllers/resourcemanager/project_controller.go
[milo-suspension]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/internal/apiserver/admission/plugin/projectsuspension/admission.go
[milo-quota-claim]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/apis/quota/v1alpha1/resourceclaim_types.go
[milo-quota-refs]: https://github.com/milo-os/milo/blob/cd469ff4235c0847d9863a132bdb58f3ff8d3845/pkg/apis/quota/v1alpha1/shared_types.go
[ipam-tenancy]: https://github.com/milo-os/ipam/blob/ed3f54151a3f0a08014caec150567ed1012007f2/internal/tenant/tenant.go
[ipam-class-use]: https://github.com/milo-os/ipam/blob/ed3f54151a3f0a08014caec150567ed1012007f2/internal/access/class.go
[catalog-provisioner]: https://github.com/milo-os/service-catalog/blob/de3cc40518254f832ad4db4aa104e37bf4ddfe2c/internal/controller/provisioning_controller.go
[catalog-entitlement]: https://github.com/milo-os/service-catalog/blob/de3cc40518254f832ad4db4aa104e37bf4ddfe2c/api/v1alpha1/serviceentitlement_types.go
[template]: https://github.com/datum-cloud/enhancements/blob/370f8eb8a6b09890d829505ad6e5b7b6c5fa8356/enhancements/template/README.md

[nso-network]: https://github.com/datum-cloud/network-services-operator/blob/d7fdc43f852450c447d4b7bb44b564c970582b1a/api/v1alpha/network_types.go
[nso-interface]: https://github.com/datum-cloud/network-services-operator/blob/d7fdc43f852450c447d4b7bb44b564c970582b1a/api/v1alpha/networkinterface_types.go
[nso-interface-Machine]: https://github.com/datum-cloud/network-services-operator/blob/d7fdc43f852450c447d4b7bb44b564c970582b1a/api/v1alpha/networkinterfaceclaim_types.go
[nso-interface-design]: https://github.com/datum-cloud/network-services-operator/blob/d7fdc43f852450c447d4b7bb44b564c970582b1a/docs/enhancements/network-interfaces.md
