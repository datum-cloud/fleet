# Complete API examples

These responses accompany the [machine lifecycle enhancement](README.md#api-design).
They show different lifecycle points, not one simultaneous observation. Names,
identifiers, and timestamps are synthetic. Each example matches the shipped
CRDs; the enhancement owns field semantics and lifecycle rules.

- [Provider MachineOffering](#provider-machineoffering)
- [MachineOfferingAssignment](#machineofferingassignment)
- [Consumer MachineClass](#consumer-machineclass)
- [MachineProfile](#machineprofile)
- [MachineCapacity](#machinecapacity)
- [Machine](#machine)
- [Installation](#installation)
- [Reinstallation predecessor](#reinstallation-predecessor)
- [Failed Installation](#failed-installation)

Delegated PXE installation, customer-driven Redfish, and completion contracts are
proposals in the [PXE installation enhancement](../pxe-installation/README.md).
The Installation kind has no such fields.

## Provider MachineOffering

The offering is cluster-scoped and exists only in the provider project. Its
status lists the projects a reserved-only offering reaches through
reservations; it carries no conditions.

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
  # Console modes and power control describe management access consumers get.
  access:
    consoleModes: []
    powerControl: true
  # The capacity selector is never published to consumers.
  capacity:
    machineCapacities:
      namespace: fleet-ops
      selector:
        matchLabels:
          fleet.datumapis.com/capacity-pool: general-metal
    reservedOnly: false
status:
  observedGeneration: 1
  reservations: []
```

## MachineOfferingAssignment

An assignment grants one offering, or some of its profiles, to an audience. The
offering and audience are immutable.

```yaml
apiVersion: provider.metal.datumapis.com/v1alpha1
kind: MachineOfferingAssignment
metadata:
  name: standard-metal-entitled
spec:
  machineOfferingRef:
    name: standard-metal
  profiles:
    mode: AllSupported
  audience:
    entitledProjects:
      enabled: true
  state: Active
status:
  observedGeneration: 1
  delivery:
    eligibleProjects: 2
    publishedProjects: 2
```

## Consumer MachineClass

The publisher writes the class into each consumer project. A class is only a
view of an offering; it cannot carry or override provider policy.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineClass
metadata:
  name: standard-metal
spec:
  # The source is immutable. The publisher is a Milo Project or a standalone
  # Namespace, named by a typed reference.
  source:
    publisherRef:
      apiGroup: resourcemanager.miloapis.com
      kind: Project
      name: provider-project
    machineOfferingRef:
      name: standard-metal
status:
  # The revision identifies the evaluated offering and this project's grants.
  evaluatedRevision: offering-revision-example
  # The permitted summary: granted profiles by local name and management
  # access. Capacity selection is never published.
  resolvedClass:
    profilePolicy:
      allowedProfiles:
        - name: accelerated-16c-64g
      customProfiles:
        enabled: false
    access:
      consoleModes: []
      powerControl: true
  conditions:
    - type: SourceResolved
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: AuthorizedSource
      message: "The publisher resolved the exact provider offering lifetime and this project's grants."
```

## MachineProfile

A profile is cluster-scoped and immutable. CPU cores and memory capacity are
exact values; a larger machine never satisfies them.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineProfile
metadata:
  name: accelerated-16c-64g
spec:
  # Cores count physical cores across sockets. Memory is installed RAM.
  cpu:
    architecture: amd64
    cores: 16
  memory:
    capacity: "64Gi"

  # GPU memory applies to each matching device, not their combined memory.
  gpus:
    count:
      min: 1
    vendor: Example
    models:
      - example-gpu
    memoryPerDevice:
      min: "24Gi"

  # Each group requires distinct devices. Capacity is per disk.
  disks:
    - name: boot
      count:
        min: 2
      capacity:
        min: "480Gi"
      media: SSD
      interface: NVMe

  # Interfaces describe physical ports. Attachments and addresses are separate
  # inputs on the Machine.
  interfaces:
    - name: primary
      type: Ethernet
      speed:
        min: "10G"
# Only a profile the publisher copied into a consumer project carries a
# condition. A custom profile has no status.
status:
  conditions:
    - type: Published
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: SourceCopied
      message: "Requirements are an exact publisher-owned copy of the provider profile."
```

## MachineCapacity

Capacity is namespaced in the provider project. `deviceClaimRef` names the
rack-slot DeviceClaim and the capacity takes its name; `deviceRef` names the
Device once one is attached to the slot.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: MachineCapacity
metadata:
  name: ex1-r12-u20-server
  namespace: fleet-ops
  labels:
    fleet.datumapis.com/capacity-pool: general-metal
spec:
  deviceClaimRef:
    name: ex1-r12-u20-server
  deviceRef:
    name: server-example-001
  # Disabled is the default so registration cannot expose occupied capacity.
  allocationPolicy: Disabled
  # Each allocation pins this cleaning policy.
  cleaningPolicyRef:
    name: tenant-reuse-v1
  # Retain is the only supported value.
  reclaimPolicy: Retain
# The capacity projector derives these observations from commissioning and
# discovery evidence. Editing status cannot make capacity available.
status:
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
    - type: Prepared
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: Commissioned
      message: "the server passed commissioning under the current plan"
    - type: Healthy
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: EvidenceCurrent
      message: "commissioning and discovery evidence are current"
    - type: Available
      status: "False"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: AllocationDisabled
      message: "the allocation policy is not enabled"
```

## Machine

The Machine is the consumer's handle. A Machine that names `initialInstallationRef`
is refused with `InitialInstallationUnsupported`; install by creating an
Installation after the Machine exists.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Machine
metadata:
  name: example
  namespace: default
# Only powerState can change after creation.
spec:
  machineClassRef:
    name: standard-metal
  machineProfileRef:
    name: accelerated-16c-64g
  locationRef:
    name: lab
  # Immutable entries connect profile slots to project Networks. Omission
  # requests no attachment; a Network namespace defaults to the Machine namespace.
  networkInterfaces:
    - name: primary
      network:
        namespace: default
        name: production
      ipFamilies:
        - IPv6
      addresses: []
      reclaimPolicy: Delete
  # Unset leaves power unmanaged.
  powerState: "On"
status:
  phase: Ready
  acceptedProfileRef:
    name: accelerated-16c-64g
  # The exact request pinned from the profile when first resolved.
  requestedHardware:
    cpu:
      architecture: amd64
      cores: 16
    memory:
      capacity: "64Gi"
    source:
      machineGeneration: 1
      profileRef:
        name: accelerated-16c-64g
      profileGeneration: 1
      profileDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  # Allocation captures this hardware snapshot and its observation time.
  allocatedHardware:
    observedAt: "2026-10-27T12:00:00Z"
    hardware:
      cpu:
        architecture: amd64
        model: example-cpu
        sockets: 2
        cores: 16
        threads: 32
      memory:
        capacity: "64Gi"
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
  # Set only after an Installation succeeds.
  currentInstallationRef:
    name: example-os-1
  placement:
    locationRef:
      name: lab
  network:
    revision: network-revision-example
    interfaces:
      - name: primary
        network:
          apiGroup: networking.datumapis.com
          kind: Network
          namespace: default
          name: production
        macAddress: "02:00:00:00:00:10"
        mtu: 1440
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
        conditions:
          - type: Allocated
            status: "True"
            observedGeneration: 1
            lastTransitionTime: "2026-10-27T12:00:00Z"
            reason: AddressesAllocated
            message: "The network owner holds every requested address family and class."
          - type: Prepared
            status: "True"
            observedGeneration: 1
            lastTransitionTime: "2026-10-27T12:00:00Z"
            reason: ConfigurationPrepared
            message: "The network owner supplied the configuration for the interface."
          - type: Programmed
            status: "True"
            observedGeneration: 1
            lastTransitionTime: "2026-10-27T12:00:00Z"
            reason: AttachmentVerified
            message: "The network owner programmed this interface on the selected network."
  # Observed power is On, Off, or Unknown, independently of spec.powerState.
  power:
    state: "On"
  conditions:
    - type: RequestResolved
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: Resolved
      message: "Requested hardware is pinned from MachineProfile \"accelerated-16c-64g\" generation 1 at Machine generation 1."
    - type: Accepted
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: Admitted
      message: "Fleet admitted this Machine's request."
    - type: Bound
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: MachineAllocationActive
      message: "Device custody names this Machine's allocation."
    - type: NetworkReady
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: Programmed
      message: "Every interface is allocated, prepared and programmed."
    - type: Ready
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: ServerHandedOver
      message: "The server is bound to this Machine and handed over."
```

## Installation

An Installation shares its Machine's project and namespace. The whole spec is
immutable. The first Installation for a Machine names predecessor `None`. It
sets no `bootstrapConfigRef`: the manager refuses an Installation that sets one
with `UnsupportedInstallation`.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: example-os-1
  namespace: default
spec:
  machineRef:
    name: example
  expectedPredecessor:
    type: None
  imageRef:
    name: qualified-linux
# The projector reports the installation's result, not guest health.
status:
  phase: Ready
  resolvedImage:
    name: qualified-linux-1
    digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  completedAt: "2026-10-27T12:00:00Z"
  conditions:
    - type: Accepted
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: InstallationAdmitted
      message: "Fleet created the installation for the Machine's server."
    - type: Ready
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: FirstBootVerified
      message: "The installed OS reported its first boot from the target disk."
```

## Reinstallation predecessor

A reinstall is a new Installation named `example-os-2` for the same Machine. Its
predecessor is the Machine's `status.currentInstallationRef`. The earlier
Installation is not modified. See the [predecessor
rule](README.md#installation) for refusals and failures.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: example-os-2
  namespace: default
spec:
  machineRef:
    name: example
  expectedPredecessor:
    type: Installation
    name: example-os-1
  imageRef:
    name: qualified-linux
```

## Failed Installation

An installation that ends `Failed` is final; the caller creates a new
Installation. The condition reason is the operation's reason. The Machine's
`currentInstallationRef` keeps naming the previous Installation, so a successor
that names it is admitted, even when the effect on the disk is not proven. That
is a known gap, not implemented: the design withholds a usable predecessor after
uncertain work.

```yaml
apiVersion: metal.datumapis.com/v1alpha1
kind: Installation
metadata:
  name: example-os-2
  namespace: default
spec:
  machineRef:
    name: example
  expectedPredecessor:
    type: Installation
    name: example-os-1
  imageRef:
    name: qualified-linux
status:
  phase: Failed
  resolvedImage:
    name: qualified-linux-1
    digest: "sha256:0000000000000000000000000000000000000000000000000000000000000000"
  completedAt: "2026-10-27T12:30:00Z"
  conditions:
    - type: Accepted
      status: "True"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:00:00Z"
      reason: InstallationAdmitted
      message: "Fleet created the installation for the Machine's server."
    - type: Ready
      status: "False"
      observedGeneration: 1
      lastTransitionTime: "2026-10-27T12:30:00Z"
      reason: DeadlineExceeded
      message: "The installation ended Failed."
```
