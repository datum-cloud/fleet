---
status: provisional
stage: alpha
---

# Machine allocation and installation

> Superseded for now: Fleet does not yet track unknown operation outcomes. An
> operation that cannot be proven ends as failed, and the caller submits a
> new one. The unknown-outcome behavior described below is the later design.

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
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
`Installation`; providers expose supply through `MachineCapacity`. Fleet keeps immutable
allocation and operation records in the provider project. These internal records retain
ownership, execution authority, exact inputs, and cleanup obligations.

The current implementation encodes the renamed allocation surface in Go types,
CRDs, IAM resources, controller watches, the synthetic fixtures, and tests:
customer `Machine`, provider `MachineCapacity`, protected `MachineAllocation`,
and `Installation.machineRef`. API-authored references are names; exact object
incarnations remain in service-owned records. The existing lifecycle library
still stores its protected allocation and operation encoding in private Secrets,
and the simulator's binding and epoch fields are private executor-fencing details,
not fields in the proposed API contract. Fleet has no production allocation
controller or real provider effects yet. The implemented subset and gaps are recorded in
[`docs/development/README.md`](../../development/README.md).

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

This enhancement excludes procurement, full physical inventory, real BMC and
console access, network implementation, OS policy composition, managed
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
blocked, including unavailable capacity or missing permissions, entitlement, or
quota. Consumers can attach interfaces to existing project networks through
Galactic VPC. Attachments follow network policy and do not automatically grant
Internet access.

Installation is optional. Consumers choose between two handoffs:

- **Allocate only:** Receive a prepared, powered-off machine and install an OS
  later. Fleet does not promise a bootable OS at handoff.
- **Allocate and install:** Request an approved OS with optional bootstrap
  configuration. Fleet reports the Machine ready after installation and the other
  handoff requirements succeed.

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

Provider retirement remains blocked while allocations, operations, or cleanup
obligations remain. A retirement request does not authorize wiping active machines.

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
  preserve recovery through consumer deletion and block premature provider removal.
- **Repeated destructive work:** [Execution recovery](#provider-execution-and-recovery)
  resolves uncertain outcomes before retrying.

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

Provider operators own `MachineOffering` in `provider.metal.datumapis.com`;
MachineClass is a publisher-owned one-hop consumer view, never a provider policy
definition. MachineOfferingAssignment controls acquisition access. These proposed
contracts replace earlier draft shapes without migration or compatibility rules;
they do not describe the current alpha CRD implementation.

```yaml
apiVersion: provider.metal.datumapis.com/v1alpha1
kind: MachineOffering
metadata:
  name: standard-metal
spec:
  profilePolicy:
    allowedProfiles:
      - name: accelerated-16c-64g
    customProfiles:
      enabled: false
  capabilities:
    installation:
      sourceModes: [ManagedImage, DelegatedPXE]
      executionDrivers: [ProviderAutomatic, CustomerRedfish]
      completionContracts:
        - {mode: VerifiedImage, assurance: QualifiedImage}
        - {mode: CustomerCallback, assurance: DelegatedContract}
    management:
      profiles: [ReadOnly, Provisioning]
      provisioningSteps: [OneTimePXE, Reset, LocalDisk]
      powerControl: true
status:
  evaluatedRevision: offering-revision-example
  conditions:
    - type: Accepted
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-11-14T12:00:00Z"
      reason: OfferingValid
      message: "Profile and capability contracts accepted; no capacity reserved."
```

The offering is a portable service promise. Fleet inventory selectors, executor
configuration, and BMC enrollment belong to private provider implementation state,
not MachineOffering. The permitted source/driver/completion combinations and
management steps follow the [PXE contract](../pxe-installation/README.md).

An offering must allow named profiles, custom profiles, or both. Enabling custom
profiles still requires provider validation of the complete configuration at the
requested location.

Approval applies to a profile's lifetime. A missing or recreated profile blocks
its entry. The provider must select a new name or remove and re-add the entry in
separate accepted offering revisions to approve a replacement.

Publication, quota, image, and network policy remain separate from the definition.
The publication service creates the consumer reference:

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineClass
# Project-wide references give every namespace a local name for an offering.
metadata:
  name: standard
# The immutable source keeps the provider definition authoritative.
# Fleet resolves the provider project and definition internally; a reference
# cannot become a definition or override its policy.
spec:
  source:
    apiGroup: provider.metal.datumapis.com
    kind: MachineOffering
    project: provider
    name: standard-metal

# The projector exposes only the authorized public offering. Private source
# mappings, selectors, provider configuration, and other consumers stay private.
status:
  # The revision identifies the evaluated offering independently of this
  # reference object's generation. It does not grant source-use permission.
  evaluatedRevision: offering-revision-example
  resolvedOffering:
    # Publication maps allowed provider profiles to protected local copies.
    # These local names do not expose provider inventory or grant use.
    profilePolicy:
      allowedProfiles:
        - name: accelerated-16c-64g
      customProfiles:
        enabled: false
    capabilities:
      installation:
        sourceModes: [ManagedImage, DelegatedPXE]
        executionDrivers: [ProviderAutomatic, CustomerRedfish]
      management:
        profiles: [ReadOnly, Provisioning]
        powerControl: true
  conditions:
    - {type: SourceResolved, status: "True"}
```

Resolution follows one hop to MachineOffering and rejects cycles, chains, and
consumer-authored policy overrides. Fleet checks current offering policy and authorization at Machine admission;
accepted Machines retain the source identities, revision, and requirements through
later edits. [Publication and access rules](#authorization-and-publication)
control who receives and may use an offering.

#### MachineProfile

Providers publish named profiles into consumer projects. Consumers can create
custom profiles with the same schema; Fleet retains publication provenance
internally to distinguish the two paths.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineProfile
metadata:
  name: accelerated-16c-64g
# Immutable requirements can serve several offerings without coupling hardware
# choices to capacity ownership, price, location, or provisioning credentials.
spec:
  # CPU and memory are exact requests, not ranges. Cores count physical cores
  # across sockets. Memory describes installed RAM, not memory left available
  # after the OS starts.
  cpu:
    architecture: amd64
    cores: 16
  memory:
    capacity: "64Gi"

  # GPU memory applies to each matching device, not their combined memory.
  gpus:
    count: {min: 1}
    vendor: Example
    models:
      - example-gpu
    memoryPerDevice: {min: "24Gi"}

  # Each group requires distinct devices. Capacity is per disk; the group name
  # describes a hardware role without prescribing RAID or filesystem layout.
  disks:
    - name: boot
      count: {min: 2}
      capacity: {min: "480Gi"}
      media: SSD
      interface: NVMe

  # Interfaces describe physical ports. Network attachments and IP addresses
  # remain separate inputs owned by the networking APIs.
  interfaces:
    - name: primary
      type: Ethernet
      speed: {min: "10G"}
status:
  conditions:
    - {type: Accepted, status: "True"}
```

A profile requests **exact** CPU and memory (implemented). `cpu.architecture`,
`cpu.cores`, and `memory.capacity` are required. Cores is a positive integer.
Memory is a positive integer byte quantity with an optional binary (`Ki`
through `Ei`) or decimal (`k`, `M` through `E`) suffix, such as `32Gi`.
Minimums, maximums, ranges, and fractional, milli, signed, or exponent forms
are rejected by CRD validation, and Fleet revalidates stored objects before
use. The allocator matches only capacity whose observed cores and installed
memory equal the request; quantities compare by value, so `128Gi` equals
`131072Mi`. A larger machine is never silently substituted.

This is a breaking `v1alpha1` change made without conversion, deprecated
fields, or migration logic. A stored profile with the former
`cores: {min: ...}` or `capacity: {min: ...}` shape no longer decodes and must
be deleted and recreated with exact values before upgrading the manager.

Private asset, claim custody, and Milo authority records embed the accepted
requirements as the exact `MachineProfileSpec` (implemented). Fleet keeps no
decoder for an earlier record shape. A private record whose requirements do
not decode as the exact shape is undecodable. It never produces
`requestedHardware`, `allocatedHardware`, or readiness, and it is never
rewritten. It blocks only the claim it belongs to (implemented):

- The coordinator attributes an undecodable record by its
  `fleet.datumapis.com/claim-uid` label, never by its body. Scans across
  claims skip a record labeled for another claim. A record with no claim label
  could belong to any claim, so it fails every claim-scoped scan closed: one
  hand-edited Secret with no label halts allocation, installation, and release
  for every claim until it is removed.
- A claim released while it only proposes an asset whose undecodable record
  is labeled for another claim never held that asset, so it is released and
  the record is left in place to keep fencing the asset.
- Allocation, installation admission, network refresh, Milo authority recovery,
  and release fail closed for the attributed claim. Synthetic staging reports
  the Machine as `Bound=False` and `Ready=False`, reason
  `UnreadablePrivateRecord`, without a retry loop. Release never removes the
  finalizer through such a record.
- Allocation never proposes an asset whose record, or whose previous claim's
  custody record, cannot be decoded. Without the record there is no proof the
  asset was released or of its epoch. A `Released` record kept for epoch
  fencing that cannot be decoded therefore keeps its asset out of allocation
  rather than restarting its epoch below a stale operation.
- Each such record is logged and counted in
  `fleet_private_lifecycle_record_undecodable_total`, labeled by record type.

Fleet has no automated recovery. An operator disables allocation on the
affected capacity, deletes the Machine, removes its finalizer by hand, then
deletes that claim's private record Secrets. Where admission guards the
finalizer, removing it by hand means removing the guard first. The
[implementation status](../../development/device-custody.md)
lists the steps.

GPU, disk, and interface requirements keep numeric constraints with inclusive
`min` and optional `max`, or `exact` alone. Counts are integers, capacities are
byte quantities, and speeds are bits per second (`10G` means 10 billion bits per
second). Negative values, empty constraints, inverted bounds, duplicate group
names, and unknown units or required capabilities are invalid. An omitted
constraint imposes no requirement; GPU count `exact: 0` excludes GPUs.

Counts apply to matching devices. Each interface entry requires one port; disk
groups and interface entries cannot share a device. Missing observations cannot
satisfy a requirement. The provider must validate the complete combination at
the requested location. A profile does not resize an existing machine.

Changing requirements requires a new profile, including for published copies.
Deleting a profile blocks new admissions while preserving retained allocation
and release contracts.

#### MachineCapacity

Provider operators own MachineCapacity policy. The location backend owns BMC
enrollment, credentials, and adapter routing as private state.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineCapacity
# MachineCapacity identity is independent of consumer allocations. Replacement hardware
# gets a new resource lifetime; labels only group capacity for selection.
metadata:
  name: lab-server-01
  namespace: fleet-ops
  labels:
    fleet.datumapis.com/capacity-pool: general-metal
spec:
  # Qualified owned hardware has one immutable physical inventory identity.
  deviceRef: {name: server-example-001}

  # Disabled is the default so registration cannot expose occupied capacity.
  # Eligible still depends on preparation, health, readiness, and placement.
  allocationPolicy: Disabled

  # Each allocation pins this required cleanup policy, preserving its
  # release obligations even if the operator later weakens the policy.
  cleaningPolicyRef: {name: tenant-reuse-v1}
  # Retain separates consumer release from asset disposal; it is the only
  # supported value in the first implementation.
  reclaimPolicy: Retain

# The projector derives these observations from executor evidence and private
# allocations. Operators cannot make capacity available by editing status.
status:
  # Fleet normalizes discovery observations and checks their evidence internally.
  # Logical device names keep serial numbers and management IDs private.
  hardware:
    cpu:
      architecture: amd64
      model: example-cpu
      sockets: 2
      cores: 24
      threads: 48
    memory:
      capacity: "128Gi"
    gpus:
      - name: accelerator-0
        vendor: Example
        model: example-gpu
        memory: "32Gi"
    disks:
      - name: disk-0
        capacity: "960Gi"
        media: SSD
        interface: NVMe
      - name: disk-1
        capacity: "960Gi"
        media: SSD
        interface: NVMe
    interfaces:
      - name: primary
        type: Ethernet
        speed: "25G"
  conditions:
    - {type: Prepared, status: "True"}
    - {type: Healthy, status: "True"}
    - {type: Available, status: "False"}
```

References resolve within the provider project and namespace. Enrollment enforces
one canonical asset identity across all MachineCapacity resources and provider projects. Importing
records grants no provisioning authority or allocation eligibility.

Discovery owns hardware observations. Fleet retains their sources, revisions,
and verification results internally, distinguishing simulation from qualified
hardware verification. Unknown values remain absent; an unknown device list is
different from a verified empty list. Hardware changes require new evidence and
compatibility evaluation without weakening an active Machine's requirements.

Allocations determine occupancy. MachineCapacity deletion must settle enrollment,
allocation, and operation obligations through the [release
protocol](#release-and-project-lifecycle).

#### Machine

The consumer creates and lists Machines in its own project. The Machine remains the
management handle after allocation; its status describes the allocated machine.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Machine
# Machine identity belongs to the consumer project, separately from MachineCapacity.
# A new name creates a distinct request rather than retrying an existing one.
metadata:
  name: example
  namespace: default
# Only powerState and restartRequest can change after creation, preserving the placement contract.
# The local class, profile, and permitted location are required. Fleet retains
# their identities and exact contracts for allocation and recovery.
spec:
  machineClassRef: {name: standard}
  machineProfileRef: {name: accelerated-16c-64g}
  locationRef: {name: lab}

  # This optional gate delays activation until the initial installation succeeds.
  # A reciprocal Machine reference in the same project and namespace ties the
  # Installation to this allocation.
  initialInstallationRef: {name: example-os-1}

  # Immutable entries connect profile slots to project Networks. Omission
  # requests no attachment; a Network namespace defaults to the Machine namespace.
  networkInterfaces:
    - name: primary
      network:
        namespace: default
        name: production
      # IPv6 is the default; the first family is primary. Every requested family
      # must be supported. The current Network API admits new networks as IPv6-only.
      ipFamilies:
        - IPv6
      # Extra addresses select NSO classes; every requested class must be satisfied.
      # Omission requests none. Delete is the default and requires verified release.
      addresses: []
      reclaimPolicy: Delete
  # Unset leaves power unmanaged, so creating a Machine requests no power change.
  # On expresses intent; authorization and activation gates still control effects.
  powerState: "On"
  # A one-shot request: each new value asks for one restart of the server. A
  # value present when the Machine is bound, a repeated value, or clearing it
  # asks for nothing.
  restartRequest: restart-1

# The projector reports allocation progress without exposing the provider
# Machine identity. These fields describe the allocation; they cannot authorize it.
status:
  # Admission retains the selected local profile through source deletion.
  acceptedProfileRef:
    name: accelerated-16c-64g
  # The exact request resolved from the profile, pinned when first resolved.
  # It needs no allocation and never changes after acceptance.
  requestedHardware:
    cpu:
      architecture: amd64
      cores: 16
    memory:
      capacity: "64Gi"
    source:
      machineGeneration: 1
      profileRef: {name: accelerated-16c-64g}
      profileGeneration: 1
      profileDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  # Allocation captures this hardware snapshot and its observation time.
  # Later observations can change readiness without rewriting the snapshot.
  allocatedHardware:
    observedAt: "2026-10-27T12:00:00Z"
    # Selected fields from the same hardware shape shown on Machine.
    # The complete response includes GPUs, disks, and interfaces.
    hardware:
      cpu:
        architecture: amd64
        cores: 24
      memory:
        capacity: "128Gi"
  # A successor Installation names this request as its expected predecessor.
  # Fleet resolves and pins the exact local incarnation privately.
  currentInstallationRef:
    name: example-os-1
  placement:
    locationRef: {name: lab}
  # Networking supplies the assignment view and interface conditions.
  # The revision identifies exact configuration inputs; it does not prove guest setup.
  network:
    revision: network-revision-example
    interfaces:
      - name: primary
        # Status shows the accepted Network by name. Fleet pins its lifetime
        # internally; name reuse cannot redirect this allocation.
        network:
          apiGroup: networking.datumapis.com
          kind: Network
          namespace: default
          name: production
        macAddress: "02:00:00:00:00:10"
        mtu: 1440
        # Addresses retain networking's CIDR and primary-address semantics.
        # For external addresses, [] means verified none; absence means unknown.
        addresses:
          - family: IPv6
            address: "2001:db8::10/64"
            gateway: "2001:db8::1"
            primary: true
        externalAddresses: []
        routes:
          - destination: "::/0"
            gateway: "2001:db8::1"
        dns:
          servers:
            - "2001:db8::53"
          searchDomains: []
        # NSO separates address allocation, preparation, and programming.
        # The Machine aggregates these facts without asserting guest health.
        conditions:
          - {type: Allocated, status: "True"}
          - {type: Prepared, status: "True"}
          - {type: Programmed, status: "True"}
  # Observed power is On, Off, or Unknown, independently of spec.powerState intent.
  # Fleet reports Unknown when it cannot verify the state from current evidence.
  power:
    state: "On"
  conditions:
    - {type: RequestResolved, status: "True", reason: Resolved}
    - {type: Accepted, status: "True"}
    - {type: Bound, status: "True"}
    - {type: Ready, status: "True"}
    - {type: NetworkReady, status: "True"}
    - {type: PowerRequestFulfilled, status: "True", reason: Fulfilled}
    - {type: Releasing, status: "False"}
```

The example requests 16 cores and 64Gi but shows a larger allocated snapshot to
illustrate that the fields are distinct. With exact matching implemented, a
bound Machine's allocated CPU and memory equal its request.

Machine creation captures caller identity without reserving capacity. Missing
dependencies leave the Machine pending. Superseded power intent generations cannot
dispatch new work.

A named profile must be the provider-approved profile or its protected published
copy. Matching names or requirements do not establish that relationship. Other
profiles take the custom path, including profiles from another provider. The
offering must permit custom profiles, the adapter must accept the complete
configuration, and published sources still require use permission.

A MachineAllocation retains the accepted offering identity and contract, immutable
profile requirements, installation/management capabilities, and hardware snapshot
through source changes or deletion. Offering/assignment withdrawal blocks new
allocations, not retained runtime rights; reinstall still checks current action,
image, secret and endpoint permissions and explicit safety/suspension controls.
Cleanup remains authorized by retained obligations, even after withdrawal. Later observations can change readiness, but a bound Machine
never moves to another Machine. Owner references cannot replace Fleet's release
protocol.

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

An allocation-only Machine can accept a later first Installation without changing
its initial handoff gate. [Allocation ordering](#allocation-and-quota-integration)
keeps network preparation and installation from waiting on each other's results.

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
The first request uses the following precondition:

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
# Installation shares its Machine's project and namespace. The Machine's
# initialInstallationRef identifies the request that satisfies its initial gate.
metadata:
  name: example-os-1
  namespace: default
# The entire spec is immutable so recovery uses the same authorized inputs.
spec:
  machineRef: {name: example}
  # This required precondition prevents competing installs from replacing
  # an unexpected OS. None identifies a blank allocation with no admitted install.
  expectedPredecessor:
    type: None
  source:
    managedImage:
      imageRef: {name: qualified-linux}
      bootstrapConfigRef: {name: example-bootstrap}
  execution:
    driver: ProviderAutomatic
  completion:
    mode: VerifiedImage
    requiredAssurance: QualifiedImage
    postCompletionBoot: LocalDisk

# The projector reports the retained installation outcome, not guest health.
status:
  sourceMode: ManagedImage
  completionMode: VerifiedImage
  assurance: QualifiedImage
  completedAt: "2026-10-27T12:00:00Z"
  conditions:
    - {type: Accepted, status: "True"}
    - {type: Executing, status: "False"}
    - {type: Ready, status: "True"}
```

Exactly one non-null `source.managedImage` or `source.delegatedPXE` is required;
both, neither, and mixed member fields are invalid. The entire spec, including
predecessor, driver, and explicit completion mode/required assurance, is immutable.
The [delegated example](api-examples.md#delegated-pxe-installation) uses the same
allocation and predecessor rules. ManagedImage requires VerifiedImage /
QualifiedImage; delegated PXE initially supports CustomerCallback /
DelegatedContract only, with LocalDisk completion for both. Pending or unknown
work has no achieved assurance. Ready describes completion of this explicit
contract, not guest health. Managed consumers must require QualifiedImage at
admission and activation/join (including initial-installation gates); delegated
Ready cannot satisfy them.

A provisioning-profile management session must bind an already admitted
Installation and its exact operation. ProviderAutomatic and CustomerRedfish are
mutually exclusive drivers, not independent boot authorities. CustomerRedfish is
initially permitted only for delegated PXE. Sessions, automatic PXE, runtime power,
and release share per-allocation serialization and provider fencing. Session
closure and callbacks do not prove a running installer stopped. Independent
executor fencing, PXE/network revocation, and local boot evidence are mandatory;
unknown work holds the allocation. See the [shared BMC execution contract](../pxe-installation/README.md#shared-bmc-and-installation-execution).

A reinstall names the Machine's current `status.currentInstallationRef` in
`spec.expectedPredecessor`:

```yaml
# Fleet resolves the readable predecessor name to the exact local incarnation.
# The name is a precondition, not bearer authority.
expectedPredecessor:
  type: Installation
  name: example-os-1
```

The required precondition is `None` with no additional fields, or `Installation`
with one nonempty name. `None` is valid only for a verified blank allocation that
has never admitted an installation. Fleet resolves the named predecessor in the
same project and namespace and privately pins its exact incarnation and allocation;
name reuse cannot replace it. A predecessor reference does not replace install or
the current permissions required by the selected installation source.

Admission atomically consumes the precondition and retains the operation before
effects. Only one request can win. A retry of that request recovers its retained
operation; another request with a stale, foreign, or consumed predecessor reports
`Accepted=False` with `InstallationPredecessorConflict` and causes no effects.
Retained records decide admission even when public status lags.

Disruptive work makes the Machine unready while preserving its allocation. Active
or uncertain work withholds a usable predecessor. Verified success atomically
records the current installation and initial-gate completion when applicable.
The completed Installation retains its historical result; only the Machine reports
the current Installation. An Installation grants
Fleet no continuing authority over a standalone OS.

After a failure or cancellation, Fleet can admit another successor only after
fencing the operation and verifying that no effects occurred and the prior state
is intact. Partial or uncertain effects require recovery of the retained operation
or release, and an unknown incarnation has no current Installation reference.

When a Machine requires an initial installation, only that retained request can run
until the gate succeeds. An allocation-only Machine has no initial installation
gate. Later installations leave this choice unchanged.

Deleting an unfinished request asks Fleet to cancel at a safe boundary. Deleting
a completed request leaves the OS, allocation, and initial gate intact. Provider
records preserve identities and revision history through deletion and name reuse.

#### Status contract

Every condition uses this structure; resource examples abbreviate it:

```yaml
conditions:
  - type: Ready
    status: "Unknown"
    # Generation ties the observation to desired state; transition time records
    # a change in value. Neither proves that external evidence remains fresh.
    observedGeneration: 1
    lastTransitionTime: "2026-10-27T12:00:00Z"
    reason: OutcomeUnknown
    message: "Fleet cannot yet verify the operation outcome."
```

Conditions report `True`, `False`, or `Unknown`. Empty status or an absent
condition means `Unknown`; reconciliation must not infer success from absence.

Conditions report Fleet's last assessment. For facts that require current
evidence, Fleet retains observation times and freshness limits internally and
schedules reevaluation when evidence expires, even if the spec does not change.
Missing, stale, or unverifiable evidence yields `Unknown`; stale evidence uses
reason `EvidenceStale`. A known blocking fact still yields `False`.

If the projector stops, public conditions can remain stale. Clients cannot infer
freshness from a transition time or matching generation. Fleet independently
checks the required internal evidence before allocation, installation, power
changes, and release.

Each resource defines its conditions:

- **MachineProfile:** `Accepted` validates structure without promising class
  compatibility, authorization, or supply.
- **MachineOffering:** `Accepted` validates provider profile and capability policy;
  it neither reserves capacity nor grants acquisition access.
- **MachineClass:** `SourceResolved` requires an authorized, resolved one-hop
  offering. It promises neither capacity nor source-use permission to every reader.
- **Machine:** `Prepared` requires preparation evidence; `Healthy` requires health
  evidence. `Available` also requires eligible policy and no live allocation or
  cleanup obligation.
- **Machine:** `RequestResolved` reports only whether the exact requested CPU
  and memory were resolved and pinned (see [requested hardware](#requested-hardware)).
- **Machine:** `PowerRequestFulfilled` reports whether the latest `powerState` or
  `restartRequest` was carried out, and why it waits, was refused or failed. It
  is absent when the Machine asks for nothing (see
  [the reasons](../../development/device-custody.md#why-a-power-request-waits)).
- **Machine:** `Accepted` requires retained identity and validated inputs;
  `Bound` requires a committed allocation. `Ready` requires network and power
  handoff, plus verified installation when required. An allocation-only Machine
  can become ready powered off without promising a bootable OS. `Releasing`
  remains true until cleanup and quota release finish.
- **Installation:** `Accepted` requires an admitted operation with exact inputs.
  `Executing=False` alone cannot establish success. `Ready=True` and `completedAt`
  require the explicit completion contract, achieved assurance, executor fencing,
  and platform handoff, not guest health. Managed consumers require QualifiedImage
  even when a delegated Installation is Ready. Verified
  failure or cancellation yields `Ready=False`; an uncertain outcome yields
  `Unknown`.

Status omits unresolved results: a Machine has no requested-hardware snapshot
before profile resolution, no placement or allocated-hardware snapshot before
allocation, no accepted profile before admission, and no current Installation
before verified success. The Machine omits `currentInstallationRef` before its
first successful installation or while work or recovery makes the current result
unknown.

Power intent cannot establish observed power state. Missing or stale power
evidence yields `Unknown` and blocks readiness when required. Network status
appears after the resolver evaluates the allocation; unassigned addresses remain
absent. Stale required network evidence yields `NetworkReady=Unknown` unless a
known block establishes `False`. Retained addresses do not prove current
assignment. An empty interface list yields `NetworkReady=True` with
`NoAttachmentsRequired`, without implying guest connectivity.

Allocation and completed installation results remain durable while runtime
health, power, and Machine readiness change. Later work cannot rewrite a completed
Installation's result.

The projector publishes `DependenciesPending`, `AuthorizationUnavailable`,
`SourceUnavailable`, `ProfileUnsupported`, `ProviderUnavailable`, `QuotaPending`,
`QuotaDenied`, `InsufficientCapacity`, `InstallationPredecessorConflict`,
`OutcomeUnknown`, `EvidenceStale`, `NetworkPending`,
`NetworkConfigurationChanged`, or `CleanupBlocked` where applicable.
A status write, absent condition, or stale `Ready=True` cannot authorize effects
or free capacity. Recovery reads private records, never a reconstructed public
allocation. Consumer-visible status excludes allocation and operation IDs, inventory
mappings, BMC endpoints, credentials, bootstrap bytes, and bearer capabilities.

### Milo project integration

Fleet accepts project context only through Milo's authenticated API-server path.
It rejects missing, conflicting, or organization-only context and exposes no
unscoped global list. Client headers, annotations, and request fields cannot
select a tenant. The [source review](source-review.md#milo-integration-evidence)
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
release evidence. Private records are service-controlled and excluded from the
consumer API. Storage and internal encoding remain implementation decisions.
Records must survive consumer deletion and Machine garbage collection; unsettled
obligations cannot depend on cross-project owner references or cascading deletion.
The [retirement guard](#provider-project-retirement) protects their provider.

Map public resource lifetimes to these records for recovery and diagnostics.
Missing records block effects and quarantine uncertain capacity. Recovery uses
retained authority and inputs rather than reconstructing them from public status.

#### MachineAllocation record

Retain the following information:

- **Identity:** immutable `metadata.name`, state, consumer and provider project
  context, customer Machine and provider MachineCapacity names, their private
  object-incarnation evidence, request digest, and canonical asset identity.
- **Accepted contract:** offering identity, accepted contract revision and
  installation/management capabilities, class publication provenance, and
  local/source profile names with private incarnation evidence and digests, exact
  requirements, dependency identities/content, provider configuration/catalog
  revision, hardware snapshot, and logical-to-physical device mapping.
- **Authority:** authenticated principal, authorization decision,
  entitlement/admission evidence, quota hold, and release authority.
- **Lifecycle:** current incarnation, predecessor Installation, initial gate,
  active operation name, network object names with private incarnation evidence, interface and
  assignment identities, network revision, cleaning policy, remaining obligations,
  evidence, and retired identities.

The backend must enforce one live allocation per customer Machine, one live
allocation per MachineCapacity, and one
allocatable enrollment per canonical asset. Commit occupancy, Machine uniqueness,
and dispatch intent atomically; lists and process-local locks cannot enforce
this across workers. Every effect and callback is bound to the immutable
MachineAllocation name and a private executor fencing token; a released allocation
is terminal and reuse creates a newly named MachineAllocation.

#### Operation record

Retain authority, inputs, and dispatch intent before effects. Add progress and
verified results as execution proceeds:

- **Authority:** immutable operation resource name/idempotency key,
  MachineAllocation name, Installation name plus private incarnation evidence or
  power generation, predecessor identity,
  permitted effects and targets, cancellation boundary, and executor/fencing token.
- **Inputs:** exact image, bootstrap, disk/interface, and network inputs,
  including the resolved image digest and network configuration revision.
- **Recovery:** dispatch correlation, outcome evidence, resulting Installation
  name, and remaining obligations.

Retries and recovery use the retained inputs. Later source changes cannot
rewrite an admitted plan.

### Allocation and quota integration

Resolve dependencies and the class/profile/location combination before requesting
quota. Initial installation requirements and network feasibility must resolve
before hardware selection. After allocation, materialize machine-specific inputs
from assigned addresses and prepared network configuration. Attachment completion
gates handoff, so installation can perform work needed to establish attachment.

![Allocation sequence from validation through durable allocation and operation dispatch](diagrams/allocation-sequence.svg)

Preparation records use the customer Machine name plus private incarnation evidence
for recovery and authorize no effects. Resolve
the provider from the accepted class and establish its retirement guard before
recording preparation or acquiring quota. Preparation, allocation, and operation
admission must participate in the [retirement ordering](#provider-project-retirement).

Recover the same hold after a lost quota response. No eligible supply reports
`InsufficientCapacity`; settle the hold before another attempt. `Aborted` requires
confirmed release or proof that no hold exists. A losing allocation contender
retries selection or remains pending.

#### Quota custody

Milo owns quota. Initially request one unit of machine-count quota per allocation.
Its [ResourceClaim][milo-quota-claim] and [references][milo-quota-refs] identify
consumers and resources by name. Fleet must also retain ProjectKey and the exact
quota claim incarnation as private evidence to distinguish lifetimes.

The adapter needs a service-owned anchor or protected transfer that preserves the
hold through consumer garbage collection. Define its claiming resource,
authorization, and release acknowledgment; the existing schema supplies no custody
guarantee. Lost or revoked quota blocks new work even if cached status says
`Granted=True`.

#### Admission ordering

An authorization check followed by a database commit cannot order concurrent
revocation. Define an admission fence covering IAM, entitlement, project/namespace
lifecycle, quota, class/profile policy, eligibility, and provider retirement.

If invalidation wins, the Machine cannot bind. If allocation wins, subsequent changes
follow the active-allocation contract. Participating authorities may acknowledge
invalidation only when older admission authority can no longer commit. Separate
API resource versions and cached reads cannot establish this order.

This requires a new Milo integration protocol. Owners must specify and test its
participants and ordering; simulator-only policy tests are insufficient.
[Production allocation admission](../production-admission/README.md#admission-fence)
proposes that protocol. It checks quota, class and profile policy, and
eligibility at commit instead of fencing them, so invalidation does not
always win for those inputs.

### Provider configuration resolution

The adapter resolves a class, profile, and location into a supported configuration
as a whole. Independent hardware minimum checks cannot establish that combination.
It reports:

- `Accepted=False` with `ProfileUnsupported` for an incompatible requirement,
  without disclosing private catalog details.
- `Accepted=Unknown` with `ProviderUnavailable` when compatibility is unverified.
- Accepted inputs when supported; absent supply leaves the Machine unbound with
  `InsufficientCapacity`.

Persist the selected configuration, catalog revision, observations, and device
mapping in the [allocation](#machineallocation-record). Catalog changes require
revalidation before allocation. Admitted work uses its retained inputs; an adapter
that cannot honor them must stop or recover rather than substitute a configuration.

The installation resolver supplies RAID, partition, and filesystem layout.
If a backend combines hardware selection and OS deployment in one request, Fleet
must retain separate allocation and installation authority before sending it.
The initial adapter matches existing simulated supply without purchasing. Release
retains the asset and does not cancel supplier subscriptions. The [provider
comparison](source-review.md#provider-comparison) informs adapter qualification.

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
programming may finish before installation. Missing location
support reports `NetworkNotAvailableInLocation`; unsupported families report
`AddressFamilyNotCarried`. Assignment drift reports `NetworkConfigurationChanged`
and cannot rewrite admitted installation inputs.

Release preserves the shared Network and VPC. `Delete` returns assignments after
verified release; `Retain` preserves interfaces and addresses after verified
detachment. Future adoption requires exact identity and current permission;
Machine-name reuse grants neither. This contract exposes no `networkInterfaceName`
adoption selector.

NSO's current attachment modes cover containers and hypervisors. Fleet must map
profile slots to OS interfaces in installation inputs. Physical attachment
mechanics remain outside this enhancement; persistent fixtures exercise the API
contract first.

### Provider execution and recovery

Typed resolvers supply image inputs, network evidence, and provider access;
missing required evidence blocks dispatch. The [published image
catalog](../machine-images/README.md) supplies image inputs and bootstrap
behavior without accepting arbitrary URLs. Private fixtures resolve provider
and cleaning records without adding public provider APIs.

Persist dispatch intent before sending commands. Retries reuse the operation ID
and exact plan; a changed plan with the same key conflicts. After a lost response,
query the backend using the retained operation identity before retrying.

Operations move through `Admitted`, `Dispatched`, and `Verifying` to `Succeeded`
or a verified `Failed`/`Cancelled` boundary. `OutcomeUnknown` remains nonterminal;
command acceptance cannot establish completion.

Permit one active effectful operation per allocation. Providers must reject stale
executor fencing tokens and callbacks, including after restart. A Kubernetes
controller lease cannot by itself fence a remote worker.

### Release and project lifecycle

Failed activation retains its allocation. Release uses retained credential, network,
address, and cleaning obligations even after public inputs disappear. Keep
cleanup access available until the gates complete:

![Release gates with quarantine on any unverified obligation](diagrams/release-gates.svg)

Unknown outcomes quarantine capacity and retain unsettled quota custody. Adapters
must account for every issued capability; the simulator issues no real console
sessions. Lifecycle integration must handle these triggers:

- **Machine or namespace deletion:** Atomically capture caller provenance and add
  a protected finalizer at Machine creation. Deletion closes admission; finalization
  waits for release.
- **Consumer project termination:** Close admission for its Project UID and
  release every allocation, continuing cleanup after forced consumer API loss.
- **Provider retirement:** Apply the [retirement guard](#provider-project-retirement).
- **Project or entitlement suspension:** Deny new allocations, installations, and
  consumer power actions. Bring committed work to a safe boundary and allow
  authorized release without automatically wiping active machines.
- **Offering/assignment/profile withdrawal or capacity disablement:** Block future
  allocations, preserve active contracts and retained runtime capabilities, and
  admit reclaim separately. Runtime safety/suspension is an explicit control, not
  an inference from catalog withdrawal; cleanup remains authorized.

Milo's [project controller][milo-cleanup] waits for cleanup before reclaiming the
control plane, while [suspension admission][milo-suspension] permits deletes and
updates to terminating objects. Fleet must participate in purge and enforce
these effect rules even when its service principal bypasses ordinary admission.

#### Provider-project retirement

Establish the guard before the provider holds preparation, quota, allocations,
or admitted operations. Retirement closes new admission for that exact Project
UID and orders the transition against preparation, allocation, and operation
admission. Work either loses admission or remains recorded as an obligation.
Already admitted work must reach a safe boundary; recovery and cleanup remain
available. Public Machine or Machine listings cannot establish that obligations
are settled.

![Provider-project retirement retains the project until all obligations settle](diagrams/provider-retirement.svg)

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
require authorized release. Unknown outcomes, quarantine, and unavailable
evidence keep deletion blocked. Report blockers to authorized provider operators.
These gates also apply when provider and consumer are the same project.

Forced destruction of the provider API or storage bypasses the contract and is
not a release path. Backups and recovery must restore records and authority under
the same Project UID. Missing records cannot establish free capacity. Before
replaying work, reconcile executor fences, predecessor admission, and quota state.
Unresolved divergence blocks effects; restored status cannot make an obsolete
predecessor current again. Retain records while operations, cleanup,
predecessor checks, or replay risks still need them.

### Implementation decisions

Before this enhancement becomes implementable, Fleet and integration owners must
record these decisions in the repository:

- **Coordination backend:** Choose storage and commit primitives for caller
  capture, uniqueness, lifecycle guards, and dispatch persistence. An orphaned
  public request must gain no authority.
- **Milo admission:** Specify the [ordering protocol](#admission-ordering) and
  current-principal reevaluation, including failure recovery.
- **Quota adapter:** Choose the [custody anchor](#quota-custody), UID correlation,
  and grant/release recovery protocol.
- **Project lifecycle:** Define and verify routing, status/finalizer protection,
  and the provider purge hook, including protected service access and races with
  preparation, allocation, and operation admission. Existing Milo cleanup does not
  establish the required purge ordering.

[Production allocation admission](../production-admission/README.md) proposes
the Milo admission, quota adapter, and project lifecycle decisions, and the
changes they need in Milo.

Packaging and internal encoding remain open. The contracts must also support a
future managed-node consumer.

### Acceptance tests

Run the [acceptance inventory](acceptance-tests.md) through real Milo tenancy,
IAM, entitlement, and quota integrations with a persistent simulator. It covers
competing consumers, restart and response loss, delayed workers, revocation,
network handoff, and cleanup before reuse. These tests are required and have not
been implemented.

The [source review](source-review.md) records pinned integration evidence and
provider comparisons; it does not establish deployed versions or qualified Fleet
behavior.

## Production readiness review questionnaire

These controls and tests are proposed, not implemented or qualified. Reviewers
must approve this questionnaire before the enhancement becomes implementable.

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
Investigate rising unknown outcomes, cleanup age, quota mismatches, and
reconciliation failures before choosing rollback.

#### Have upgrade, rollback, and upgrade-downgrade-upgrade tests passed?

No. Test compatibility before the first change to persisted state or executor
behavior.

#### Does rollout deprecate or remove any features, APIs, fields, or flags?

No. This enhancement introduces a new service contract.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count live allocations, active operations, quota holds, and quarantined machines
from private records. Public object counts omit obligations retained after
deletion.

#### How can a consumer tell whether the feature works for its instance?

Read Machine and Installation status using the [status contract](#status-contract).

#### What service-level objectives are reasonable?

No measured baseline exists. Set latency and availability targets after simulator
load tests and before production. Exclusive allocation and verified release are
correctness requirements with no error-budget allowance.

#### Which service-level indicators show service health?

Measure admission and operation completion latency, reconciliation success, unknown
outcomes, cleanup age, quota failures, and dependency availability. Separate capacity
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
- **Executors:** Execution and verification. Unavailability leaves outcomes
  unknown; query the same operation after recovery.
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

- **Unknown outcome:** Check `OutcomeUnknown` and operation age; query the
  backend operation and fence the old worker before takeover.
- **Incomplete cleanup:** Check `CleanupBlocked` and quarantine; restore access
  or evidence before resuming release.
- **Quota divergence:** Recover the exact hold and acknowledgment; keep capacity
  unavailable.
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
- 2026-11-18: Retained private records written before exact CPU and memory
  decode again for release only. Live Machines report `LegacyCustodyRecord`
  instead of looping, and deletion releases them through verified cleanup.
- 2026-11-23: Removed the decoder and release path for private records written
  before exact CPU and memory, the `LegacyCustodyRecord` reason, and the
  installation-record v1 upgrader. Records in older shapes or schema versions
  are invalid.
- 2026-11-23: An undecodable private record blocks only the claim its
  `claim-uid` label names, plus the asset it fences, instead of every claim on
  the coordinator. It is reported as `UnreadablePrivateRecord` and counted in
  `fleet_private_lifecycle_record_undecodable_total`.
- 2026-11-24: Release from a selection skips an undecodable proposed asset
  record labeled for another claim. Every lifecycle decode reports through one
  decoder.
- 2026-12-04: Added the provider offering and access APIs as alpha. A
  MachineOffering is the provider's only class definition; a MachineClass is
  only the published consumer view. Assignments grant an offering, or some of
  its profiles, to every entitled consumer or to one named project, and can be
  suspended. Synthetic staging publishes each consumer's catalog from the
  assignments and checks current access before a new allocation; withdrawing
  access never affects an existing allocation. This differs from the proposal
  in three ways. The offering carries the capacity selector Fleet allocates
  from, which the proposal keeps in private provider state; it is never
  published. Assignments name no service. Installation and management
  capability policy is not on the offering yet, and the access check is the
  synthetic service's own decision, not caller-preserving admission.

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
Milo IAM, service catalog, quota, durable provider-project storage,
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
