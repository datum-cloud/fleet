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
    - [Erase progress during release](#erase-progress-during-release)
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

Each Machine reports its power with the time it was read, and keeps its
power setting. Each Machine reports one OS status. Each ended Installation
says how it ended, whose side the problem is on, what it did to the disk, and
whether trying again is safe. The cloud portal reads these answers and keeps
no rules of its own. Still proposed: the Machine's drive bays and health, and
the staff portal and `datumctl metal` reading these answers the same way.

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

The following is proposed and not implemented:

- **One OS status.** Each Machine says what its disk holds: Not installed,
  Existing system, Waiting, Installing, Reinstalling, Installed, OS unknown, or
  Erasing during a release. It names the image by its label and build, such as
  "Debian 12 · 15 Dec build", says when it was installed, and marks the last
  attempt that ended without success. A reinstall shows the image change. Once
  it succeeds, the install it replaced reads Replaced. The status reports what
  Fleet's records prove about the disk, not a report from the running OS.
- **How an install ended.** Each attempt ends as Installed, Install failed,
  Install not accepted, Install not confirmed, Install interrupted, or Install
  cancelled. Install not accepted means nothing was sent. Install not confirmed
  and Install interrupted are grey, never red, and leave the OS unknown.
  Neither holds the server: the customer can reinstall right away. Beside
  the result the customer reads the cause in one sentence, marked Needs you
  when the customer must act and Provider-side otherwise. The disk reads Nothing
  sent, Disk unchanged, May have changed, or Disk written, and the step the
  install stopped at is marked. Disk unchanged appears only when Fleet can prove
  that nothing wrote to the disk.
- **Try again.** Try again is offered only when the same request is safe and
  can help. Otherwise it is disabled, its tooltip says why, and the request that
  helps instead is offered: Reinstall, choose another image, fix the SSH keys,
  replace the workload, use another machine, or contact support.
- **Power.** Power reads On, Off or Unknown with the time it was read, such as
  "On · read 2m ago". A reading older than 10 minutes is stale: it keeps its
  value and age and is never shown as current. Off and On are lasting settings.
  Fleet keeps applying them, retries a setting that did not take, and returns
  the server to its setting after an install. While a setting waits, the Machine
  says since when and why. A restart is refused while power is set to Off.
- **Drives.** The Machine lists each drive by bay, size and type, never by serial
  number, and marks the drive an install writes as the boot disk. During a
  release each drive shows its own erase progress. A drive the server reports as
  failing or degraded carries that reading with a plain reason and the time it
  was read. Nothing ever claims a drive is healthy.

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
  # On and Off are lasting settings. Fleet applies one until a current
  # reading shows it, and again whenever the server leaves it. Authorization
  # and activation gates still control effects.
  powerState: "On"
  # A one-shot request: each new value asks for one restart of the server. A
  # value present when the Machine is bound, a repeated value, or clearing it
  # asks for nothing. Refused while powerState is Off.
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
    # The complete response includes GPUs and interfaces. Disks are in
    # status.storage; the snapshot does not carry them.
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
  # The OS projector is the only writer. Readers take the OS from
  # here and never rebuild it from Installations.
  operatingSystem:
    # NotInstalled | ExistingSystem | Waiting | Installing | Reinstalling |
    # Installed | Unknown | Erasing
    state: Installed
    # The last OS an install proved on the disk, while it is still there.
    current:
      # Always the name currentInstallationRef holds; never computed apart.
      installationRef: {name: example-os-1}
      # The label and build come from the image catalog at admission.
      image: {name: qualified-linux-20261015, displayName: Qualified Linux, buildDate: "2026-10-15"}
      installedAt: "2026-10-27T12:00:00Z"
  # One row per drive of the allocation's drive manifest. Bays and
  # healthReadAt are proposed.
  storage:
    healthReadAt: "2026-10-27T12:00:00Z"
    drives:
      - name: disk-0
        bay: 0
        sizeBytes: 960197124096
        type: NVMe
        # The drive an install writes. Unset on every other drive.
        boot: true
      - name: disk-1
        bay: 1
        sizeBytes: 960197124096
        type: NVMe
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
  # state is the newest reading that counts, whatever its age, and Unknown
  # only when no reading counts. Clients mark it stale from observedAt.
  power:
    state: "On"
    # When the reading behind state was taken, to the second.
    observedAt: "2026-10-27T12:00:00Z"
    # The server's boot override, from the same discovery read.
    bootOverride: {enabled: Disabled, target: None}
    # pendingSince is absent because a current reading meets the setting.
    # See power readings and settings.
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

##### OS status

Implemented. `status.operatingSystem` is the one OS status every reader uses.
The cloud portal's Machine page and list read it and derive nothing from
Installations. Proposed: `datumctl metal` and the staff portal do the same. The
block holds no IDs, digests, sites or provider names, and every time in it is a
whole second.

- `current` is the last OS an install proved on the disk. It is set in
  `Installed`, and in `Waiting`, `Installing` and `Reinstalling` while the old
  OS is still on the disk. `current.installationRef` always copies
  `currentInstallationRef`; the projector computes no current install of its own.
  `current` is absent when the Installation of the last success is gone before
  the Machine named it. The next Installation asked for makes the Machine name
  it, if Fleet recorded its name.
- `attempt` is the install that waits or runs, set only in `Waiting`,
  `Installing` and `Reinstalling`. Only the oldest waiting install is shown.
- `lastFailure` is the newest attempt after `current`, or since handover when
  there is none, that ended without success and was not cancelled. It is a
  marker, never a state. Its `outcome` copies the Installation's
  `outcome.result`. A later success clears it; `Erasing` drops it.
- Each image carries its `name` and, from the image catalog, the
  `displayName` and `buildDate` recorded when the install was admitted. The
  [OS images enhancement](../machine-images/README.md) defines those catalog
  fields. An image released without them shows its name.
- The block is absent while the Machine holds no server: before it is bound,
  after it was refused, after the provider took the server back, while Fleet
  cannot confirm it holds the server, and on an allocation-only Machine.

The OS projector takes the first rule that holds:

| Order | Condition | State |
| --- | --- | --- |
| 1 | The Machine is being deleted, and its allocation still holds the server or its release reports an erase (`status.release.erase`). `current`, `attempt` and `lastFailure` are dropped. | `Erasing` |
| 2 | The Machine holds no server, or is allocation-only. | No block |
| 3 | Custody has an admitted installation for the allocation that has not ended. | `Installing`, or `Reinstalling` when its `expectedPredecessor` type is `Installation` or `ExistingWorkload` |
| 4 | An Installation for this Machine is not final and has no admitted operation. `attempt` is the oldest. | `Waiting` |
| 5 | An attempt after the current install, or since handover when there is none, may have changed the disk. | `Unknown` |
| 6 | Custody has a succeeded installation for the allocation, and `currentInstallationRef` names its Installation, or that Installation is gone. | `Installed` |
| 7 | The allocation adopted the server with a workload. | `ExistingSystem` |
| 8 | Otherwise. | `NotInstalled` |

"After the current install" means admitted at a higher fence. Custody raises
the fence at each admission, so the fence is the order the installs ran in,
whatever order they were created or reported in. A refused attempt has no
fence; it counts when its `completedAt` is after the current install's. An
attempt deleted while it waited is cancelled: it sets no marker and leaves the
state as it was. Only Installations whose `status.machineUID` names this
Machine count.

A first install that fails with the disk unchanged reads `NotInstalled` with
`lastFailure`. A failed reinstall with the disk unchanged reads `Installed`,
with the old image, and `lastFailure`.

The OS becomes `Unknown` when an attempt ended and its
`status.outcome.diskEffect` is anything but `NothingSent` or `Unchanged`. That
covers an install interrupted after the site began, an unconfirmed first boot,
a failure after the installer may have written, an attempt whose operation
record is gone, and a failed install on an adopted server. An attempt with no
outcome counts as one that may have changed the disk. A progress report never
counts as proof either way. `Unknown` clears only through an install that
succeeds. A later attempt that fails with the disk unchanged leaves it
`Unknown`, a release moves it to `Erasing`, and a power cycle, a restart of
Fleet, or deleting the failed Installation changes nothing.

While the OS is unknown, `current` is dropped and `currentInstallationRef`
still names the last success. A new install names it as its predecessor, so the
[predecessor rule](#installation) does not change, and the portal reads that
install as Reinstalling with no image to change from. The sequence below shows
a reinstall interrupted while it writes the disk, and the later install that
makes the OS known again:

![An interrupted reinstall: the Machine reads OS unknown, the old Installation stays Ready, and only a later successful install makes the OS known and marks the old one Replaced](diagrams/reinstall-unknown.svg)

The OS projector is a Machine projector beside the power projector. It reads
the Machine, the Machine's Installations, the customer's MachineImage for an
attempt not yet admitted, and, past the cache, the provider's
`MachineAllocation` and its installation operations. Every input already wakes
the Machine, so it adds no list loop or timer. It writes only a change, with the
Machine's resource version, and reads again on a conflict.

When custody's current install and `currentInstallationRef` differ, the
projector writes nothing and waits for the Installation controller's write. It
never writes `Installed` from one of the two alone, so a stale cache cannot show
uncertain work as installed. The block may read `Reinstalling` for a moment
after an install ended; it never reads `Installed` with the old image after the
disk was rewritten. An Installation deleted after it succeeded leaves no image
to read, so the projector keeps the image it last wrote for the same
`installationRef`. A Machine whose current Installation was deleted before the
first write shows the state with no image.

The projector records no Events. It logs each state change at info level with
the Machine, the old and new state, and the Installation the new state names.
[Machine activity](../machine-activity/README.md) owns History sentences,
including "· Replaced" on an earlier install.

##### Power readings and settings

Implemented, except where noted below. The [implementation
status](../../development/device-custody.md#customer-power) records what
exists. Until every operation result carries its final reading, only a
succeeded power operation has one; every other operation is read again by the
full discovery pass. The staff portal still applies the earlier rule to the
full read only.

`status.power.state` is the newest reading that counts, whatever its age, and
`Unknown` only when no reading counts. `observedAt` is when that reading was
taken, to the second, and is absent with `Unknown`. A reading older than 10
minutes is stale: clients compare `observedAt` with the limit, mute the value
and show its age, and never show it as current. A reading time in the future by
a client's clock counts as current. The projector writes `status.power` only
when `state`, `observedAt` or `pendingSince` changes.

The projector takes the newest of three readings:

| Reading | When it is taken |
| --- | --- |
| BMC discovery's power read | Every 5 minutes for each server whose custody names an allocation |
| The full discovery pass | Hourly, as today, and once after an operation that ended with no final reading |
| The final reading of the last operation | Once, after the last effect of every operation kind. The [device operations enhancement](../device-operations/README.md) defines it. |

A reading counts only if it is `On` or `Off`, came from the Device's current BMC
endpoint and, for the two discovery readings, names the recorded system. A tie
goes to the operation's final reading, then to the power read. The newest
reading is discarded, and `state` is `Unknown`, when an operation that may change
power finished at or after it with no final reading. A running operation
discards nothing. Five minutes is half the stale limit: one missed read leaves
the reading current, and two make it stale. Each Device gets its own schedule
through the reconciler's requeue, with no loop over Devices. The power read
follows every rule of a full discovery pass: the pinned TLS key, the
credential rules, the minimum contact interval and the recorded system UUID. A
failed read writes no reading. Free servers keep the hourly pass, and the staff
portal's server power follows the same rule, so both portals show one power.

![BMC discovery reads power every 5 minutes, writes it on the Device, and the manager copies the newest reading with its time to the Machine, which the portal marks stale after 10 minutes](diagrams/power-reads.svg)

Every decision needs a current reading. The allocator treats a stale reading as
none: it never decides a setting is met on one and never starts a power
operation on one. The projector requeues the Machine for the moment its reading
turns stale, so the condition turns `WaitingForPowerReading` then.

| Power | Another operation holds the server | The allocator |
| --- | --- | --- |
| Current, matches the setting | Any | Creates nothing. The condition reads `Fulfilled`. |
| Current, differs | No | Creates a power operation, unless one is pending or running or the retry wait has not passed. |
| Current, differs | Yes | Creates nothing until that operation ends. |
| Stale or `Unknown` | Any | Creates nothing until a current reading. |

A power operation that applies a setting is named
`<allocation>-power-<generation>-<reading time in Unix seconds>`, from the
reading that showed the difference. A retry or a second pass derives the same
name and finds the same operation, so one reading never sends two commands. A
restart keeps the name `<allocation>-power-<generation>` and its token rules. A
newer setting replaces a pending operation through the power kind's existing
supersede rule.

After an attempt ends without the setting shown, the next attempt waits for a
current reading that still differs and a wait that doubles from 1 minute to at
most 60. Failed attempts are counted from the allocation's power operations for
the current generation; no counter is stored, and deleted operations restart the
wait at 1 minute.

| How the last attempt ended | Retried |
| --- | --- |
| Not seen in time, server not responding, result unknown | Yes, after the wait |
| Expired, superseded or withdrawn before it ran | Yes, at once |
| Refused because of the provider's setup | Yes, after the wait |
| The server does not offer the action | No, until the setting changes |

A setting travels from the customer to the server and back as a reading, here
with one retry:

![A customer sets Off, the first power operation fails at the server, and a second operation after the wait turns the server off](diagrams/power-setting.svg)

`pendingSince` is set on the first current reading that differs from the
setting while no other operation holds the server. It is kept through retries,
waits and `Unknown`, and cleared on a matching current reading, a cleared
setting or a changed one. An install holds custody while it runs; its final
reading then gives a current reading, and the table above applies: `On` and
unset create nothing, and `Off` powers the server off again. A management
session holds custody the same way, as [secure BMC
access](../secure-bmc-access/README.md) states.

![An install powers the server on and reports its final reading, then the manager powers the server off again to match the Off setting](diagrams/power-after-install.svg)

`Off` is a forced power-off; the OS gets no shutdown. A shutdown made from inside
the OS of a server set to `On` is undone within about 5 minutes. A customer who
manages power with their own Redfish tools leaves the setting unset. The CRD
refuses an update that sets a new non-empty `restartRequest` while `powerState`
is `Off`, with the message "Power is set to Off. Power on first." The rule that
refuses a restart and a power change in one update stays. A restart while the
setting is unset and the server is off still reaches the site, which refuses it.
`datumctl metal power` sets the same setting and reads the same status; the
[OS installation CLI design](../metal-cli-os-installation/README.md) describes
its output.

`PowerRequestFulfilled` keeps its one writer and its fixed customer messages,
which name nothing of the provider's. The messages say "Datum".

| Status | Reason | Meaning | Change from today |
| --- | --- | --- | --- |
| `True` | `Fulfilled` | A current reading shows the setting, or the latest restart was carried out. | Needs a current reading |
| `False` | `InProgress` | Fleet is carrying out the request. | |
| `False` | `Retrying` | The last attempt ended without the setting shown; Fleet tries again. The message says why. | New |
| `False` | `WaitingForOtherWork` | An install, wipe or session comes first. | |
| `Unknown` | `WaitingForPowerReading` | No current reading. | Also for a stale reading |
| `Unknown` | `ServerNotResponding` | No current reading because the server does not answer. | |
| `False` | `WaitingForProvider` | The provider must fix the server's setup; Fleet tries again. | Retried |
| `False` | `NotSupported` | Fleet cannot make this change on the server. | |
| `False` | `Refused` | The request was refused; Fleet tries again. | Retried |
| `False` | `Failed` | A restart ended without restarting the server. | Restart only |
| `Unknown` | `ResultUnknown` | A restart ended and nothing proves what it did. | Restart only |

`PowerChangedSince` is removed: a change after a fulfilled request is applied
again and reads `InProgress` or `Retrying`.

The projector records best-effort Events on the Machine with fixed text. Each
name and UID derive from the Machine, the setting's generation and the reading
time. The projector reads each name before it creates the Event, because Milo's
Events API does not refuse a second Event of one name, so a repeated pass or a
restarted projector records none twice. No Event holds back a status write, and
an Event whose read fails is skipped. `PowerApplied` follows a current reading
that shows the setting after Fleet acted. `PowerPending` is a warning once per
`pendingSince` when it passes 10 minutes. `PowerReapplied` follows an operation
that returns the server to its setting after a change Fleet did not ask for.
[Machine activity](../machine-activity/README.md) decides which become History
lines.

##### Drives

Implemented: `status.storage.drives[]` with `name`, `sizeBytes`, `type` and
`boot`, each drive's erase during a release, and the removal of the disks from
`status.allocatedHardware`. Proposed: `bay`, health and `healthReadAt`. Until
bays are checked on a server model, no drive has one, and drives are listed boot
disk first, then in manifest order.

`status.storage` is the one drive summary. The cloud portal, the
install dialog and the command line read it. It replaces
`status.allocatedHardware.hardware.disks`, which the Machine stops carrying;
MachineCapacity keeps its disk list. The Machine status reconciler is its only
writer. Drive health for each drive is tracked in
[datum-cloud/fleet#1047](https://github.com/datum-cloud/fleet/issues/1047).

- `status.storage` exists only when the Machine's allocation pins a drive
  manifest, and lists every manifest drive and no other. A drive added after
  allocation is not on the Machine. An allocation-only Machine pins no manifest
  and has no drive list in this slice.
- Each drive's `name` is the manifest name, `disk-0`, `disk-1` and so on,
  stable for the Machine's life and naming nothing physical. Portals do not
  show it. `type` is `NVMe` when the protocol is NVMe, and otherwise `SSD` or
  `HDD` from the media.
- No field holds a serial number, model, firmware, server location label or
  the server's own text.

The allocation's pinned drive manifest is the one table that joins the two
sides. The reconciler uses the manifest's serial numbers internally to join a
Machine drive to the Device's discovered drive for its bay and health, and the
manifest name to join it to the release wipe's progress.

**Bays.** `bay` is the drive's reported Redfish location ordinal, set only when
every drive reports type `Bay` or `Slot` and no two share an ordinal. Two
backplanes that each count from zero give no bays. Drives are ordered by bay
when set. Otherwise the boot disk comes first, then manifest order, and the
portal labels them "Drive 1", "Drive 2" by position. Bays show for a server
model only once they are checked on that model.

**The boot disk.** At most one drive has `boot: true`. The reconciler resolves
the allocation's one install target. A target by serial resolves to the manifest
drive with that serial; the allocator checked at allocation that exactly one
covered drive has it. A plain name agrees with the site's enrolled disk by name
only, so it marks no drive until that path is checked by serial, as decided
below. No target, or no single match, marks no drive. Size and order never
choose it. Other drives carry no label, because Fleet cannot see what the OS
does with them.

An install writes the target disk and the server's firmware boot entries, and
erases no other drive; this backs the install dialog's "Other drives are left as
they are". The site refuses an install that names other disks before it sends
anything, and the installer finds the target by serial and writes nothing when
the target shares a mirror or volume with another disk. An Installation names
no disk; the allocation pins the target. The customer's OS may format other
drives after first boot, and a release erases every manifest drive.

**Health.** Only a `Warning` or `Failing` reading reaches the Machine. The API
has no healthy value: no entry means OK or unknown. `healthReadAt` is the last
complete drive read that reported health for at least one drive, so a reader
can tell "no drive reported a problem" from "not read yet". Health is read on
BMC discovery's existing per-Device schedule, once an hour by default and never
more than once a minute per BMC, in the GETs discovery already makes for each
drive. The pre-handout health check does not change.

![Discovery reads drive health from the BMC on its hourly schedule and records it on the Device; the manager joins it to the manifest by serial and writes only failing or degraded drives to the Machine by manifest name](diagrams/drive-health-read.svg)

| Reason | `state` | Message | Set when |
| --- | --- | --- | --- |
| `Failed` | `Failing` | The server reports this drive as failed. | The drive's health is `Critical`. |
| `FailurePredicted` | `Warning` | The server predicts this drive will fail soon. | The drive reports a predicted failure and its health is not `Critical`. |
| `Degraded` | `Warning` | The server reports a problem with this drive. | The drive's health is `Warning` and no failure is predicted. |
| `NotListed` | `Failing` | The server no longer lists this drive. | A complete read lists no present drive with the manifest drive's serial. |

An entry clears only on a later read that reports `OK` for that drive. An
omitted health, a failed read or no read keeps the last entry with its old
`readAt`, and a partial read clears nothing. An entry is stale when `readAt` is
more than three discovery intervals old; the portal mutes it and still shows it.
Health is a reading, not a condition: it changes no phase, no `Ready` condition
and no permitted action. Discovery records a warning Event on the Device when a
drive turns failing or degraded and a normal one when it returns to `OK`. Customer
Activity for a failing drive belongs to [Machine
activity](../machine-activity/README.md).

During a release each drive also gains `erase`, as [erase
progress](#erase-progress-during-release) describes.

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
  phase: Ready
  sourceMode: ManagedImage
  completionMode: VerifiedImage
  assurance: QualifiedImage
  completedAt: "2026-10-27T12:00:00Z"
  # How the install ended, in customer words. Written once, in the
  # write that holds the result and the login; see how an Installation ended.
  outcome:
    result: Installed
    stoppedAt: FirstBoot
    diskEffect: Written
    diskProof: InstallerWritten
    retry: {safety: Safe}
    next: None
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
work withholds a usable predecessor. Verified success atomically
records the current installation and initial-gate completion when applicable.
The completed Installation retains its historical result; only the Machine reports
the current Installation. An Installation grants
Fleet no continuing authority over a standalone OS.

After a failure or cancellation, Fleet admits another successor only after
fencing the operation. When the evidence proves the disk unchanged, the prior
state is intact: the Machine keeps its current Installation and OS, and a
successor names the same predecessor. When an attempt may have
changed the disk, the Machine's [OS status](#os-status) reads `Unknown`, and
`currentInstallationRef` keeps naming the last success. The next install names
that predecessor and replaces whatever is on the disk; only its success makes
the OS known again.

When a Machine requires an initial installation, only that retained request can run
until the gate succeeds. An allocation-only Machine has no initial installation
gate. Later installations leave this choice unchanged.

Deleting an unfinished request asks Fleet to cancel at a safe boundary. Deleting
a completed request leaves the OS, allocation, and initial gate intact. Provider
records preserve identities and revision history through deletion and name reuse.

##### How an Installation ended

Implemented, except that the command line still keeps its own list of reasons
and advice. Before, unrelated install failures shared one reason and message,
and the disk read unchanged only when the install was never sent, was withdrawn,
or the installer failed before writing. This design gives an ended Installation
one `outcome` block in customer words and removes `status.disk`, with its
`Installed` value. The cloud portal shows the outcome as written and keeps no
list of its own. Proposed: `datumctl metal` does the same. The [device
operations enhancement](../device-operations/README.md) defines the operation's
outcome that this one is mapped from, with its causes, sides, disk proofs and
technical reasons.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: web-1-7c2e91d4
  namespace: project-a
status:
  phase: Failed
  completedAt: "2026-12-20T10:14:00Z"
  # The Installation controller writes the outcome in the one write that holds
  # the result and the login. Nothing changes it after.
  outcome:
    result: Failed
    # A customer step, mapped from the operation's last step.
    stoppedAt: StartingInstaller
    cause:
      reason: InstallerNotStarted
      # NeedsYou for a customer cause, ProviderSide for every other side.
      side: ProviderSide
      message: The server didn't start the installer.
    diskEffect: Unchanged
    diskProof: InstallerConfigNeverTaken
    retry:
      safety: Safe
    next: TryAgain
  conditions:
    # An ended Installation's conditions carry the cause, so no provider
    # reason reaches the customer.
    - {type: Accepted, status: "True", reason: InstallerNotStarted, message: "The server didn't start the installer."}
    - {type: Ready, status: "False", reason: InstallerNotStarted, message: "The server didn't start the installer."}
```

- `result` is `Installed`, `Failed`, `NotAccepted`, `NotConfirmed`,
  `Interrupted` or `Cancelled`, mapped as the table below says.
- `stoppedAt` is `WaitingForSite`, `PreparingServer`, `StartingInstaller`,
  `WritingDisk` or `FirstBoot`, the customer steps the [operation progress
  enhancement](../operation-progress/README.md) maps from the operation's steps.
  It is unset on `NotAccepted` and `Cancelled`. It chooses the words; it never
  proves the disk effect.
- `cause.reason` is one cause from the table below, unset on `Installed`.
  `cause.side` is `NeedsYou` for a cause on the customer's side and
  `ProviderSide` for every other side, and is unset when the side needs no
  explaining, such as a customer who cancelled their own waiting install.
  `cause.message` holds the cause's customer words.
- `diskEffect` is `NothingSent`, `Unchanged`, `MayHaveChanged` or `Written`;
  `Installed` reads `Written`. `diskProof` is copied from the operation.
- `retry.safety` is `Safe` to offer Try again, and `AfterFix` or `Unsafe`
  otherwise, with `retry.reason` saying why in customer words.
- `next` is `TryAgain`, `Reinstall`, `ChooseImage`, `FixKeys`,
  `InstallWithoutKeys`, `ReplaceWorkload`, `NewMachine`, `ContactSupport` or
  `None`.
- On an ended Installation, `Ready` and `Accepted` take `cause.reason` as their
  reason and `cause.message` as their message. While it waits or runs, the
  conditions keep the waiting and step reasons the operation progress
  enhancement defines.
- The same write sets `completedAt` on every final result, a refusal included,
  so the [OS status](#os-status) can order a refused attempt against the
  current install.
- An Installation has no technical reason of its own. Staff open the operation.

| Operation result | Installation `result` | Customer label |
| --- | --- | --- |
| `Succeeded` | `Installed` | Installed |
| `Failed` | `Failed` | Install failed |
| `Refused` | `NotAccepted` | Install not accepted |
| `Unknown` | `NotConfirmed` | Install not confirmed |
| `Interrupted` | `Interrupted` | Install interrupted |
| `Stopped` | `Interrupted`, or `Cancelled` when the requester asked for the stop | Install interrupted, or Install cancelled |
| `Cancelled` | `Cancelled` | Install cancelled |

The Installation controller also ends an Installation itself, before any
operation exists: a withdrawn image, invalid keys, a Machine that is gone, an
expected predecessor that does not match, a workload not acknowledged, or an
allocation that installs nothing. Those read `NotAccepted` with `NothingSent`.
`NotAccepted` always means nothing was sent for this request. Where that cannot
be shown, the result is `NotConfirmed` with `MayHaveChanged`: an Installation
whose operation existed and is gone reads cause `Unknown`, and one refused as
`NameTaken` that found an operation under its name it did not make reads cause
`NameTaken`. A customer cannot cancel an Installation yet; Install cancelled
comes from a stop or a withdrawal today.

Disk unchanged is a promise. Only evidence of the run that the custody
coordinator accepted proves it; the step reached and progress reports never do.
When Fleet cannot tell, the disk reads May have changed and Try again gives way
to Reinstall.

| `diskEffect` | Customer words | When |
| --- | --- | --- |
| `NothingSent` | Nothing sent | Never admitted, or withdrawn before delivery. |
| `Unchanged` | Disk unchanged | Delivered, and the evidence proves no installer wrote. |
| `Written` | Disk written | The installer reported the disk written. |
| `MayHaveChanged` | May have changed | Everything else. |

Each cause has customer words, a side, a retry rule and a next request. Customer
words name no site, server, BMC or controller. A cause marked `Safe` reads
`Unsafe` with `Reinstall`, and a reason that says the disk may have changed,
when the disk effect is `MayHaveChanged` or `Written`.

| Cause | Side | Customer words | `retry.safety` | `next` |
| --- | --- | --- | --- | --- |
| `ImageUnavailable` | `NeedsYou` | This image isn't available any more. | `AfterFix` | `ChooseImage` |
| `ImageIncompatible` | `NeedsYou` | This image can't start on this server. | `AfterFix` | `ChooseImage` |
| `ImageTooLarge` | `NeedsYou` | This image is too large for this server's disk. | `AfterFix` | `ChooseImage` |
| `NotEnoughMemory` | `NeedsYou` | This server doesn't have enough memory to install this image. | `AfterFix` | `ChooseImage` |
| `ImageDefective` | `ProviderSide` | This image couldn't be installed. | `AfterFix` | `ChooseImage` |
| `KeysInvalid` | `NeedsYou` | One of the SSH keys can't be used. | `AfterFix` | `FixKeys` |
| `KeysNotSupported` | `ProviderSide` | SSH keys can't be delivered to this server yet. | `AfterFix` | `InstallWithoutKeys` |
| `KeysNotApplied` | `ProviderSide` | The SSH keys couldn't be written or checked. | `Safe` | `TryAgain` |
| `MachineGone` | `NeedsYou` | The machine this install was for no longer exists. | `Unsafe` | `NewMachine` |
| `ServerTakenBack` | `ProviderSide` | Datum took the server back before the install started. | `Unsafe` | `NewMachine` |
| `OvertakenByInstall` | `NeedsYou` | Another install on this machine came first. | `AfterFix` | `Reinstall` |
| `NameTaken` | `NeedsYou` | Another install already uses this name. | `AfterFix` | `TryAgain` under a new name |
| `WorkloadNotAcknowledged` | `NeedsYou` | This server runs a workload, and the request didn't say to replace it. | `AfterFix` | `ReplaceWorkload` |
| `ServerNotSetUp`, `BootNetworkNotReady`, `BMCNotTrusted` | `ProviderSide` | This server isn't set up for installs right now. | `AfterFix` | `ContactSupport` |
| `WrongServer` | `ProviderSide` | Datum couldn't confirm this is the right server. | `AfterFix` | `ContactSupport` |
| `DiskNotReady` | `ProviderSide` | The server's disk wasn't ready for an install. | `AfterFix` | `ContactSupport` |
| `FirmwareNotReady` | `ProviderSide` | The server's firmware isn't set up for this install. | `AfterFix` | `ContactSupport` |
| `ServerBusy` | `ProviderSide` | Other work on the server was still running. | `Safe` | `TryAgain` |
| `SiteUnavailable` | `ProviderSide` | The server's site wasn't ready. | `Safe` | `TryAgain` |
| `NotStartedInTime` | `ProviderSide` | The install didn't start in time. | `Safe` | `TryAgain` |
| `ServerUnreachable` | `ProviderSide` | Datum couldn't reach the server. | `Safe` | `TryAgain` |
| `DownloadFailed` | `ProviderSide` | The server couldn't download the image. | `Safe` | `TryAgain` |
| `InstallerNotStarted` | `ProviderSide` | The server didn't start the installer. | `Safe` | `TryAgain` |
| `ConnectionLost` | `ProviderSide` | The server lost its connection during the install. | `Safe` | `TryAgain` |
| `ServerPoweredOff` | `ProviderSide` | The server turned off before the install finished. | `Safe` | `TryAgain` |
| `DiskWriteFailed` | `ProviderSide` | Writing the disk failed. | `Unsafe` | `Reinstall` |
| `FirstBootNotConfirmed` | `ProviderSide` | The installed system didn't report from its first boot. | `Safe` | `TryAgain` |
| `TimedOut` | `ProviderSide` | The install didn't finish in the time allowed. | `Safe` | `TryAgain` |
| `Interrupted` | `ProviderSide` | The install was interrupted on Datum's side. | `Safe` | `TryAgain` |
| `Stopped` | `NeedsYou` when the customer asked, otherwise `ProviderSide` | The install was stopped. | `Safe` | `TryAgain` |
| `Unknown` | `ProviderSide` | The install didn't complete. | `Safe` | `TryAgain` |

`TryAgain` is a new Installation with the same image, keys and expected
predecessor. `Reinstall` is a new Installation whose expected predecessor is
whatever the Machine runs when the request is made. `next` names the kind of
request; clients fill in the Machine's current state when they build it. `None`
follows success.

The answer is fixed when the Installation ends and says what would help at that
moment. A new request is checked again when it is made, and that check wins: an
image withdrawn after a failure refuses the retry then. Clients offer Try again
only on the Machine's latest attempt.

![The cloud portal and datumctl read one outcome from the Installation and offer a retry only when it is safe; a new request is checked again when it is made](diagrams/retry-answer.svg)

The cloud portal shows the label from `result`, `cause.message`, the side, the
disk words, the step in `stoppedAt` marked red, and Try again only when
`retry.safety` is `Safe`. A disabled Try again carries `retry.reason` in its
tooltip. Install not confirmed and Install interrupted are grey. The portal keeps
words only for the six result labels and the four disk effects. `datumctl metal`
prints the same label, cause, side, disk and next request, and keeps only the
work of building a command; the [OS installation CLI
design](../metal-cli-os-installation/README.md) describes its output. An
Installation without an outcome shows its `Ready` condition and suggests no
request.

The Installation controller is the only writer of the outcome, `Ready` and
`Accepted`, from the operation's outcome or its own refusal. After that write only
the login check runs, so the outcome does not change, and a restarted controller
writes nothing new. The manager writes an outcome once on each Installation that
ended before this change, from its operation where it still exists. Where the
operation is gone, a `Ready` Installation reads `Installed` and `Written`, and a
`Failed` one reads `NotConfirmed`, cause `Unknown`, `MayHaveChanged` and
`Reinstall`. It never reads the removed `status.disk`. [Machine
activity](../machine-activity/README.md) reads `result` for the History suffix;
this design records no customer-facing Event of its own.

##### Replaced installations

Implemented. Before, nothing marked a replaced install, so a Machine showed two
Ready installs after a reinstall. Once a later install succeeds, the Installation
controller moves the one it replaced to the final phase `Replaced`:

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: web-1-os-1
  namespace: default
status:
  phase: Replaced
  completedAt: "2026-12-02T09:14:05Z"
  # The install that replaced this one, and its completedAt.
  replacedBy: {name: web-1-os-2}
  replacedAt: "2026-12-24T14:43:10Z"
  conditions:
    - {type: Ready, status: "False", reason: Replaced, message: "A later installation replaced this one."}
```

The controller marks an Installation `Replaced` when it is `Ready` and its
operation is no longer custody's current installation for the allocation,
because a later-fenced one succeeded. Admission uses the same record, so the two
cannot disagree. It marks on success, never at the start: until the new install
writes the disk the old OS is intact, and a reinstall that fails with the disk
unchanged leaves it running. The same write removes `login`, because the OS it
logged in to is gone. `completedAt`, `outcome` and `resolvedImage` never change.
A `Replaced` Installation is never a valid predecessor.

![A reinstall: the Machine shows the old OS while the new install waits and writes, and the old Installation reads Replaced only after the new one succeeds](diagrams/reinstall-replaced.svg)

| Reinstall result | Machine OS status | Old Installation |
| --- | --- | --- |
| Succeeded | `Installed`, new image in `current` | `Replaced` |
| Failed, disk unchanged | `Installed`, old image, `lastFailure` set | `Ready` |
| Failed, disk may have changed | `Unknown`, `lastFailure` set | `Ready` until a later success |

Every provider event wakes each of the consumer's Installations, so the old one
is reconciled when the new operation succeeds. The pass that rechecks a final
Installation's login also checks for replacement. If several succeeded installs
are unmarked, such as after an outage, each is marked against the one current
install, and `replacedBy` names that one. The controller names the new current
install, then reports it Ready; the replaced one is marked on a later pass. It
logs each `Replaced` mark with both Installations.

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
  [the reasons](../../development/device-custody.md#why-a-power-request-waits)
  today, and the proposed [reasons](#power-readings-and-settings)).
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
  `Unknown`. An ended Installation's `Ready` and `Accepted` carry its
  [cause](#how-an-installation-ended) as reason and message, and a
  [`Replaced`](#replaced-installations) one reports `Ready=False` with reason
  `Replaced`.

Status omits unresolved results: a Machine has no requested-hardware snapshot
before profile resolution, no placement or allocated-hardware snapshot before
allocation, no accepted profile before admission, and no current Installation
before verified success. The Machine omits `currentInstallationRef` before its
first successful installation. While an attempt makes the OS unknown,
`currentInstallationRef` keeps naming the last success and
`status.operatingSystem.state` reads `Unknown`. The OS status is absent while
the Machine holds no server, and the drive summary is absent without a pinned
drive manifest.

Power intent cannot establish observed power state. Missing power evidence
yields `Unknown` and blocks readiness when required. Proposed: a stale reading
keeps its value and `observedAt` instead of turning `Unknown`, and every
decision, readiness included, treats it as no reading. Network status
appears after the resolver evaluates the allocation; unassigned addresses remain
absent. Stale required network evidence yields `NetworkReady=Unknown` unless a
known block establishes `False`. Retained addresses do not prove current
assignment. An empty interface list yields `NetworkReady=True` with
`NoAttachmentsRequired`, without implying guest connectivity.

Allocation and completed installation results remain durable while runtime
health, power, and Machine readiness change. Later work cannot rewrite a completed
Installation's result. A later install that succeeds moves it to
`Replaced`. Its result fields stay; only the phase and `Ready` say the OS is no
longer on the disk.

Each proposed status field has one writer. Every other Machine status writer
carries these fields forward unchanged, as it does `power` today.

| Field | Only writer |
| --- | --- |
| Machine `status.operatingSystem` | The OS projector |
| Device custody `spec.operatingSystem`, the boot disk for staff | The custody coordinator; see [what is on the boot disk](../../development/device-custody.md#what-is-on-the-boot-disk) |
| Machine `status.currentInstallationRef` | The Installation controller, unchanged |
| Machine `status.power`, `PowerRequestFulfilled` | The power projector, guarded by the Machine power webhook |
| Machine `status.storage`, `status.release.erase` | The Machine status reconciler |
| Installation `status`, including `outcome` and `Replaced` | The Installation controller |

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

#### Erase progress during release

Implemented, except the drive state `Failed`, as the notes after the tables
say. While a release erases the server, the Machine's [OS
status](#os-status) reads `Erasing`, the Machine gains
`status.release.erase.step`, and each [drive](#drives) gains `erase`:

```yaml
status:
  release:
    erase:
      # Preparing | StartingEraser | Erasing | Verifying. Removed when the erase ends.
      step: Erasing
  storage:
    drives:
      - name: disk-3
        erase:
          # Pending | Erasing | Erased | Failed
          state: Erasing
          # Whole percent erased. Unset while the drive verifies or reports none.
          percent: 42
          startedAt: "2026-12-28T15:02:11Z"
          # Set once the drive reads Erased.
          erasedAt: null
```

The portal shows each drive as "Waiting", "Erasing · 1h 12m so far" with its
percentage, "Erased in 2h 3m", or "Erase failed". Both fields are shared with
the staff portal design and must stay identical there. The Machine status
reconciler copies them from the release wipe's per-drive progress, which the
[operation progress enhancement](../operation-progress/README.md) defines, by
the manifest name and only for the fence custody names. No serial number
crosses to the Machine.

![Per-drive erase progress travels from the installer through the site, the federation hub and the custody coordinator to the Machine, keyed by drive name](diagrams/erase-progress.svg)

| Wipe drive state | Machine `erase.state` |
| --- | --- |
| `Waiting` | `Pending` |
| `Erasing`, `Verifying` | `Erasing` |
| `Complete` | `Erased` |

| `status.release.erase.step` | Customer step | Wipe steps |
| --- | --- | --- |
| `Preparing` | Preparing the server | `Resuming`, `PoweringOff`, `ArmingBoot`, `PoweringOn` |
| `StartingEraser` | Starting the eraser | `AwaitingInstaller`, `InstallerRunning` |
| `Erasing` | Erasing disks | `BMCErasing`, `Erasing` |
| `Verifying` | Verifying | `Verifying`, `CheckingEvidence` |

A resumed step stays in its customer step, and `Undoing` shows as stopping under
the failed step. Per-drive state is progress, never proof. Only the wipe's
checked result proves erasure and closes the cleaning gate, so the release reads
"Disks erased", and the Activity entry appears, only then, not when the last
drive reports done. `Failed` is set only on the drive whose own erase the wipe's
result names as failed, and keeps its entry after the failed erase. On a failed
wipe every other drive's `erase` is removed; on a cancelled wipe every drive's
is. A new fence clears the drive entries, and the Machine shows `Pending` until
that fence's first report. A new site process loses its entries with its report,
so the Machine keeps the last copied entries until the new process reports.

As implemented:

- No wipe result names the drive whose erase failed yet, so no drive reads
  `Failed`: a failed or cancelled wipe removes every drive's `erase`. The
  value is in the API for when a result names the drive.
- The custody coordinator already keeps, within one fence, each drive entry
  a new site process leaves out, so the Machine copies the wipe's current
  entries and keeps none of its own. A wipe whose fence custody has ended
  keeps what the Machine shows until its result is copied.
- Until a fence's first report every planned drive reads `Pending` and
  `status.release.erase` is absent. A run resumed before any other step reads
  `Preparing`.
- When custody closes the Cleaning gate on a succeeded wipe, every planned
  drive reads `Erased`. Each keeps the times it showed, and one that never read
  `Erased` takes the wipe's finish time. A succeeded wipe whose evidence the
  release refuses removes every drive's `erase`.
- The release controller's watch of DeviceWipes wakes a deleted Machine, so a
  report reaches it without waiting for the release's retry.
- A staff recovery's own wipes are not shown, so they never set
  `status.release.erase`. The [OS status](#os-status) reads `Erasing` while a
  deleted Machine's allocation holds the server or this erase is reported.
- The release gates and the Machine's finalizer do not wait for any of it.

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

These questions about the proposed OS status, outcome, power and drive fields
were decided on 2026-12-28:

- **Words in the API or in the clients:** The API could write only cause codes
  and let each client hold the words, which brings back a list per client.
  Decided: the API writes the customer sentences and clients show them as
  written. Translation can key on the cause code later.
- **Whether the retry answer follows later changes:** The controller could watch
  images and rewrite `retry`, but the outcome would then change after the end.
  Decided: fix the answer at the end, let a new request's own check
  refuse a retry that no longer fits, and offer Try again only on the Machine's
  latest attempt.
- **Several waiting installs:** Only the oldest is `attempt`. A second is refused
  once the first runs, and then shows through `lastFailure`. Decided: keep
  one `attempt` and add no count.
- **An old install whose OS may be gone:** After a reinstall ends with the disk
  possibly changed, the old Installation stays `Ready`. Decided: leave it
  `Ready`; the Machine carries the uncertainty, and a later success marks it
  `Replaced`.
- **The last proven OS while unknown:** `current` is dropped in `Unknown`, though
  some customers may want "was Debian 12". Decided: drop it, because
  showing it invites the belief that it still runs.
- **Undoing a shutdown from inside the OS:** With the setting `On`, a shutdown on
  the server is undone within about 5 minutes. Decided: yes. One meaning
  of the setting is easier to explain than an exception, the portal tells
  customers to set Off to keep a server off, and `PowerReapplied` makes the change
  visible.
- **A forced restart:** A graceful restart of a hung OS fails, and the command
  line's one-shot power cycle goes. Decided: add a forced choice to the
  restart request later; until then customers use a raw Redfish session.
- **Power reads for free servers:** Staff would see fresher power.
  Decided: not now; the hourly pass suffices and keeps the write rate
  bound to held servers.
- **Clearing the power setting from the portal:** Decided: no portal
  control. Customers who manage power with their own Redfish tools clear it
  through the API.
- **Bay numbering:** Redfish ordinals usually count from zero, and chassis labels
  differ by vendor. Decided: show the ordinal as reported, and confirm it
  against the chassis label on each server model in the lab before the portal
  shows bays for that model. Until then, label by position.
- **The enrolled-disk install path:** The configured target name and the site's
  one enrolled disk agree by name only. Decided: mark the boot disk only
  for a target by serial until the enrolled-disk path is checked the same way.
- **Drives on allocation-only Machines:** They pin no manifest, so they get no
  summary. Decided: show no drive rows in this slice, and decide later
  whether to pin a drive list without cleaning rules.
- **The boot override:** The command line's `power status` stops opening a
  BMC session, so it no longer reads the boot override. Decided: the Machine
  reports the server's boot override in its status, read with the power
  reading, so the portal and the command line show the same value. Implemented
  as `status.power.bootOverride`, with `enabled` and `target` as the BMC
  reports them, from the newest discovery read that counts.
- **Drive health interval while in use:** One hour may be slow for a drive about
  to fail. Decided: keep the one-hour default, show `readAt`, and revisit
  with Redfish event subscriptions. Leave wear out until a threshold is agreed;
  a worn drive the BMC marks `Warning` already shows.

### Acceptance tests

Run the [acceptance inventory](acceptance-tests.md) through real Milo tenancy,
IAM, entitlement, and quota integrations with a persistent simulator. It covers
competing consumers, restart and response loss, delayed workers, revocation,
network handoff, and cleanup before reuse. It also covers the proposed OS
status, Installation outcome, power readings and settings, and drive summary.
These tests are required and have not been implemented.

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

The proposed power design does change one behavior: a Machine whose
`powerState` is set has it applied again after drift and after a failed
attempt, and a setting of `Off` powers the server off after an install.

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

The service contract is new. The proposed status additions remove
`Installation.status.disk` and its `Installed` value, the Machine's
`status.allocatedHardware.hardware.disks`, and the `PowerChangedSince` reason,
with nothing kept for compatibility. The cloud portal's own OS, retry and reason
rules are deleted with them, and the command line's are to follow, so clients
roll out with the manager. A Machine status writer that does not carry the new
fields forward would erase them, so the CRDs and the manager roll out together.

### Monitoring requirements

#### How can an operator determine whether workloads use the feature?

Count live allocations, active operations, quota holds, and quarantined machines
from private records. Public object counts omit obligations retained after
deletion.

#### How can a consumer tell whether the feature works for its instance?

Read Machine and Installation status using the [status contract](#status-contract).
`status.operatingSystem` says what the disk holds, `status.power`
carries its reading time, `status.storage.healthReadAt` shows when drives were
last read, and an ended Installation's `status.outcome` says what happened and
what to do next.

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
- **OS status stuck after an install ended:** Check whether
  `currentInstallationRef` and custody's current install agree; the OS projector
  waits for them to. An `Unknown` OS clears only through a successful install;
  check the `outcome.diskEffect` of each attempt after the current install.
- **An Installation without an outcome:** The one-time outcome write for older
  Installations has not run, or its operation is gone and it reads
  `NotConfirmed`.
- **Stale power on a held server:** Check the Device's BMC fault conditions and
  discovery's failed power reads. A setting retried for hours with
  `WaitingForProvider` or `Refused` needs the server's setup fixed.
- **No bays, boot disk or drive health:** Check each drive's reported location
  on the Device, that the allocation's install target resolves to one manifest
  drive, and whether the BMC reports drive health.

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
- 2026-12-28: Added the proposed Machine OS status, the Installation outcome
  and `Replaced` phase, power readings with their time and lasting power
  settings, and the Machine's drive summary with erase progress and drive
  health.
- 2026-12-29: Implemented the drive summary's names, sizes, types and boot
  disk, and removed the disks from the Machine's allocated hardware. Bays,
  health and erase progress remain proposed.
- 2026-12-29: Implemented erase progress during release: the customer erase
  step and each drive's erase, copied from the release wipe at the fence
  custody names. `Failed` is not set until a wipe result names the drive.
- 2026-12-29: Implemented power readings with their time, the 5-minute power
  read for held servers, the lasting power setting with retries and
  `pendingSince`, the power Events, the boot override, and the refusal of a
  restart while power is set to Off. `PowerChangedSince` is removed.
- 2026-12-29: Implemented the Machine OS status, the Installation outcome,
  `completedAt` on every final result, the customer install steps, waiting
  reasons on `Ready`, and the `Replaced` phase. `Installation.status.disk` is
  removed. The portals and the command line keeping no rules of their own
  remain proposed.
- 2026-12-30: The cloud portal reads the OS status, the outcome, the power
  reading and setting, each drive's name, size, type, boot disk and erase
  progress, and keeps no rules of its own. The staff portal and the command line
  doing the same remain proposed.

## Drawbacks

Durable coordination adds storage, recovery, and operational work before Fleet
can provision hardware. The admission-ordering requirement also needs changes or
explicit contracts across several services. Profile publication adds provenance
and permission checks to discovery. Strict cleanup can leave capacity unavailable
for an extended period when evidence or management access fails.

The proposed status fields add writers to the Machine, so each writer must carry
the others' fields forward. The cause table must grow with every new failure
reason, and a reason left out reads `Unknown` until it is added. Writing customer
words in the API ties them to a manager release. Frequent power reads add BMC
traffic and status writes for every held server, and enforcing a power setting
sometimes undoes a change the customer made on purpose. Bays need checking per
server model before they show.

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
- **Keep deriving the OS, retry advice and reasons in each client:** The
  portal and command line already disagree in edge cases, and every client would
  need the provider's fence order to be right.
- **Mark the old install Replaced when a reinstall starts:** A reinstall that
  fails with the disk unchanged leaves the old OS running, so the mark would be
  false.
- **Derive the disk effect from the step reached:** Steps are progress and can be
  lost on a restart, so they could promise an unchanged disk that was written.
- **Mark a stale power reading Unknown:** It hides a value the customer can
  still use, such as "Off · read 3h ago".
- **Report an OK drive health:** A server that omits health would read as
  healthy.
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
