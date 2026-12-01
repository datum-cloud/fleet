---
status: provisional
stage: alpha
---

# Host networking for bare-metal installations

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
- [Proposal](#proposal)
- [Design details](#design-details)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Providers describe a host's bonds and VLANs on its Device. Fleet uses that
configuration when installing an OS, while IPAM remains responsible for addresses.

This is a proposed API, not implemented behavior. Saving configuration does not
change a running host. NSO integration is not required for the initial version.

## Motivation

A server may PXE boot through one physical port, then run its installed OS on a
bond with several ports and tagged networks. Fleet needs to represent both
without asking operators to maintain custom installation scripts.

### Goals

- Preserve the host's approved network layout during installation.
- Keep provider networks separate from customer networks.
- Assign the primary IPv4 address through IPAM-backed DHCP.
- Show operators which configuration was installed and whether it was verified.

### Non-goals

Switch programming, continuous guest configuration, automatic network adoption,
and automatic rollback are outside this proposal.

## Proposal

The provider configures the Device once. Capacity advertises only the logical
networks available to customers. An allocation pins the selected configuration,
and each installation uses a saved copy of its resolved settings.

Customers continue choosing logical networks. They do not choose physical ports,
bond MACs, or switch VLANs. Provider management addresses are never inherited by
a customer simply because the same server is allocated again.

## Design details

### API design

All YAML below is illustrative proposed syntax. Names, addresses, and MACs are
synthetic. Examples are resource fragments, not complete deployable manifests.

#### Describe the host

Physical ports retain their inventory names. A permanent MAC identifies the
hardware; the bond has its own stable MAC. The example keeps primary traffic on
the untagged bond and private provider traffic on a VLAN.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: Device
metadata:
  name: example-host
spec:
  interfaces:
    - name: port-a
      permanentMAC: "02:00:00:00:10:01"
    - name: port-b
      permanentMAC: "02:00:00:00:10:02"
    - name: port-c
      permanentMAC: "02:00:00:00:10:03"
    - name: port-d
      permanentMAC: "02:00:00:00:10:04"
  hostNetwork:
    schemaVersion: v1
    physicalLinks:
      - name: uplink-a
        inventoryInterface: port-a
        mtu: 1500
      - name: uplink-b
        inventoryInterface: port-b
        mtu: 1500
      - name: uplink-c
        inventoryInterface: port-c
        mtu: 1500
      - name: uplink-d
        inventoryInterface: port-d
        mtu: 1500
    bonds:
      - name: bond0
        members:
          - uplink-a
          - uplink-b
          - uplink-c
          - uplink-d
        stableMAC: "02:00:00:00:20:01"
        mtu: 1500
        mode: 802.3ad
        lacpRate: slow
        transmitHashPolicy: encap3+4
    vlans:
      - name: private120
        parent:
          kind: Bond
          name: bond0
        tag: 120
        mtu: 1500
        macPolicy: InheritParent
    bindings:
      - name: primary
        scope: ProviderHost
        link:
          kind: Bond
          name: bond0
      - name: private
        scope: ProviderHost
        link:
          kind: VLAN
          name: private120
```

A binding gives a link a logical name and an owner scope. `ProviderHost` means
provider-only networking. `Allocation` means customer networking whose addresses
and access are resolved separately for each allocation.

The existing allocation boot-interface selection remains authoritative. Fleet
copies it into the installation's existing `bootInterface` field and rejects a
mismatch. There is no additional boot selector on Device.

#### Set addressing policy

A provider binding's `network` section describes addressing and routing.
This fragment shows DHCPv4 alongside static IPv6 and SLAAC. RA route learning,
RA DNS, and SLAAC are separate choices; enabling one does not silently enable
the others.

```yaml
name: primary
scope: ProviderHost
link:
  kind: Bond
  name: bond0
network:
  ipv4:
    mode: DHCP
    addresses:
      - family: IPv4
        lifetime: Device
        claimRef:
          authority: provider
          project: example-project
          apiVersion: ipam.miloapis.com/v1alpha1
          kind: IPClaim
          namespace: default
          name: example-host-v4
        ownerRef:
          authority: provider
          project: example-project
          apiVersion: fleet.datumapis.com/v1alpha1
          kind: Device
          namespace: default
          name: example-host
  ipv6:
    mode: Enabled
    dhcp: false
    slaac: true
    routerAdvertisements: Accept
    linkLocal: Enabled
    addresses:
      - family: IPv6
        lifetime: Device
        claimRef:
          authority: provider
          project: example-project
          apiVersion: ipam.miloapis.com/v1alpha1
          kind: IPClaim
          namespace: default
          name: example-host-v6
        ownerRef:
          authority: provider
          project: example-project
          apiVersion: fleet.datumapis.com/v1alpha1
          kind: Device
          namespace: default
          name: example-host
  dhcp:
    useRoutes: true
    useDNS: false
    routeMetric: 200
  ra:
    useRoutes: true
    useDNS: false
    routeMetric: 1024
  routes:
    - destination: "::/0"
      gateway: "2001:db8:100::1"
      onLink: false
      metric: 100
  dns:
    servers:
      - "2001:db8::53"
    searchDomains: []
```

Fleet reads the actual IPAM allocation; it does not treat a requested address as
proof of ownership. The DHCP address is served as a reservation, not written as a
static guest address. Static assignments use the resolved address and approved
subnet prefix. An IPAM /32 allocation does not imply a /32 host subnet.

The private binding uses the same policy structure with IPv4 `mode: Static`,
its own approved claims and routes, and explicit IPv6 settings. Bond members
have no addresses of their own. DHCPv6 support is deferred initially.

References include the project and a trusted API-service alias (`authority`).
They cannot point to an arbitrary URL or silently use the controller's current
project. Fleet saves the exact source identities privately.

#### Offer customer networks separately

Provider-only bindings are not advertised to customers. To offer a customer
network, add an `Allocation` binding on an independently approved, isolated link
and advertise its name:

```yaml
# MachineCapacity fragment
spec:
  hostNetworkInterfaces:
    - name: customer
```

An Allocation binding has no Device-level `network` section. Fleet resolves its
settings from that customer's network request and allocation. The provider-only
example above therefore advertises no customer interfaces until a separate
customer binding and isolation are configured.

For a bond, the saved allocation must describe all physical attachment points,
not select one arbitrary switch port. The proposed `attachments` list replaces
the legacy single `attachment` only for topology-aware allocations. Using both
forms, or an adapter that understands only one member, is rejected.

#### Install the approved configuration

The operation creator saves the resolved configuration before creating the
installation operation. The operation spec contains only its name and digest:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
spec:
  bootInterface: port-a
  hostNetworkInput:
    ref: example-install-network
    digest: sha256:<resolved-input-digest>
```

Operation specs remain immutable. Admission does not write a snapshot into spec
or add UIDs to it. Instead, it saves the admitted snapshot in the existing custody
record and exposes a reference through status:

```yaml
status:
  hostNetworkSnapshot:
    ref: example-admitted-network
    digest: sha256:<admitted-snapshot-digest>
```

The authoritative custody record ties the snapshot to the operation's existing
`inputDigest`, identity, and fence. Status reports that decision; editing status
cannot authorize work. Retries use the saved bytes rather than rebuilding
configuration from changing Device or IPAM records.

The allocation likewise pins an artifact name and digest at creation. Exact
Device UIDs, source revisions, and reservation evidence stay in protected records,
not authored spec. Changes to Device intent do not rewrite existing allocations.

### Ownership and safe reuse

Device-owned addresses survive reinstall and allocation release. Customer
addresses belong to their allocation or other explicitly approved network owner.
Temporary provisioning claims end only after boot access and address use stop.

Each use has a protected, revocable grant recording the consumer project (or
provider scope), allocation/Device identities, binding, claims, network segment,
allowed phase, and generation. DHCP and execution check that grant before acting.
Revocation blocks new actions; withdrawal and isolation evidence must establish
that old clients can no longer use the network.

A subsequent tenant gets a new grant and independently resolved network settings.
Reusing a VLAN number does not reuse the previous tenant's permissions or addresses.
Provider networks must remain inaccessible to tenants. If the network cannot
prove that separation and predecessor cleanup, allocation remains blocked.

### Validation and compatibility

- Reject missing ports, duplicate members, cycles, conflicting addresses, and
  unsupported bond/VLAN settings. Do not identify bond members by their shared
  current MAC.
- Require explicit DHCP, RA, DNS, and route policy. Dynamic route metrics apply
  exactly as configured; unsupported renderer behavior is rejected.
- Preserve legacy single-NIC behavior. Topology-aware installs use a versioned v2
  configuration and proof contract; old executors must reject it.
- Bind the image, physical boot identity, runtime topology, management/proof public
  keys, renderer version, and rendered-file digests into the saved configuration.
  Private credentials never appear in DHCP options or public PXE artifacts.
- Use a defined canonical encoding for digests: RFC 8785 JSON after IP/CIDR
  normalization and deterministic ordering of unordered entries. Preserve ordered
  DNS preferences; reject duplicates and conflicting entries. Native files are
  hashed before the enclosing configuration to avoid a circular digest.
- Recheck current authority before effects. Saved configuration does not override
  revoked access or replaced source identities.

### Acceptance tests

Verify four-member bonds and VLANs despite reordered NIC discovery or shared
operational MACs. Test static IPv6 plus SLAAC, routes/DNS, IPAM binding changes,
immutable retries, revoked grants, and consecutive-tenant isolation.

Physical acceptance additionally requires firmware PXE, installed-disk boot,
actual DHCP renewal, reboot with stable identity, and protection of neighboring
DHCP reservations. A successful VM test is not physical qualification.

## Production readiness review questionnaire

### How is the feature enabled?

This change is documentation only. Future use requires explicit configuration,
admission, and a qualified executor. Device edits alone remain inert.

### What happens on failure or rollback?

Uncertain execution retains custody and address holds. Disabling new installs
must not discard cleanup obligations. An older executor cannot reinterpret v2
inputs; booting a retained old disk requires an explicit recovery decision.

### What will operators see?

Desired Device configuration, separate observed topology/drift, the admitted
installation snapshot, and verified results. Missing or stale evidence is reported
as unknown or blocked, not successful installation.

### What dependencies and limits remain?

IPAM, scoped DHCP updates, protected input storage, and trusted bootstrap delivery
are required. The selected firmware must PXE boot through the existing LACP
configuration. Size limits, retention bounds, metrics, and SLOs still need
implementation validation; this proposal makes no production-readiness claim.

## Implementation history

- December 2026: proposed Device-owned topology and immutable installation inputs.
- Review clarified Device address retention, IPv6 coexistence, digest coverage,
  admission-time storage, boot selection, and per-tenant usage grants.

The design builds on the [OS configuration proposal](../../proposals/fleet-management/os-configuration.md)
and [boot network design](../boot-network/README.md).
[Runtime handoff PR #278](https://github.com/datum-cloud/fleet/pull/278) is separate
work, not functionality introduced by this document.

## Drawbacks

Operators must maintain explicit network policy, and Fleet must retain and
validate more installation evidence. Some firmware and network layouts will
remain unsupported until qualified.

## Alternatives

Putting topology on MachineCapacity ties host configuration to capacity
publication. Putting it in customer requests exposes provider details. Opaque
bootstrap scripts avoid new fields but prevent reliable validation. Separate
Bond/VLAN CRDs can wait until reuse justifies them.

## Infrastructure needed

None to merge this design. Running it requires authorized IPAM access, a DHCP
writer that preserves neighboring configuration, protected artifact storage,
and qualified boot/network execution. Switch programming and NSO remain outside
the initial scope.
