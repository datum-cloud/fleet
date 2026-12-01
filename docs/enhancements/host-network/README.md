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
Providers specify IPAM selection and host settings; Fleet requests the address
rather than requiring an IPAM claim to exist before the Device can be created.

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

A provider binding specifies where to request an address and how the host uses
it. The normal case does not require an existing IPAM claim:

```yaml
name: primary
scope: ProviderHost
link:
  kind: Bond
  name: bond0
network:
  ipv4:
    mode: DHCP
    ipam:
      className: example-host-ipv4
      scope:
        location:
          apiGroup: networking.datumapis.com
          kind: Location
          name: example-location
    subnet: "192.0.2.0/24"
    gateway: "192.0.2.1"
  dns:
    servers:
      - "192.0.2.53"
    searchDomains: []
```

`ipam` selects an authorized address class and scope, not a VPC or network
attachment. Fleet requests a single IPv4 address (/32) without specifying the
address itself. `subnet`, `gateway`, and `dns` describe the host's settings;
they do not create a subnet, configure a switch, or establish network authority.
The provider must approve them for the existing attachment, and the allocated
address must fall within that subnet. No Network resource or NSO adapter is
required. VPC attachment references are deferred to future integration.

In DHCP mode Fleet publishes these settings through the scoped DHCP service.
In Static mode it writes them into the installed OS. Omitted DHCP controls default
to accepting routes and DNS with route metric 200; omitted IPv6 is disabled.
The renderer saves these defaults explicitly in the installation snapshot.

When explicitly preparing an installation, Fleet creates or reuses a durable
IPAM claim for this Device and binding. It waits for a Bound claim and matching
Ready allocation before saving installation inputs or publishing a reservation.
Creating or importing a Device alone does not allocate addresses, change DHCP,
or start provisioning. Retries reuse the same claim; they do not request another
address. Exhausted capacity or unapproved settings block preparation.

`DHCP` describes how the installed OS receives the address, not whether it is
stable. IPAM selects and holds the address; DHCP delivers it through a reservation.
Firmware PXE still uses the separately selected physical boot interface, not the
installed OS's bond identity.

#### Keep an existing address

An optional `claimRef` selects an existing IPClaim instead of asking Fleet to
create one. It replaces `ipam`; specifying both is invalid. This fragment replaces
the earlier `ipv4` section when preserving an existing host address:

```yaml
ipv4:
  mode: DHCP
  claimRef:
    name: example-host-v4
  subnet: "192.0.2.0/24"
  gateway: "192.0.2.1"
```

The referenced claim need not be Bound when the Device is created. Preparation
must verify its binding, network eligibility, and permission to use it. A missing
or unauthorized explicit claim blocks preparation; Fleet must not silently
replace it. Referencing a claim does not transfer its ownership or reclaim policy.

Short references resolve in the owning provider's configured API authority,
project, and resource namespace, never the controller's ambient context. The
claim type is fixed to IPClaim. Cross-project references are outside this initial
syntax. Fleet retains the resolved authority, project, namespace, UID, allocation,
and owner evidence privately and checks them again before effects.

Provider-visible Device status reports the resulting assignment for both paths:

```yaml
status:
  hostNetwork:
    assignments:
      - binding: primary
        family: IPv4
        claimRef:
          name: example-host-v4
        address: "192.0.2.10"
        phase: Bound
```

This reports address allocation, not successful DHCP delivery or installation.
Tenant-owned assignments are reported only within their authorized allocation
scope, not exposed through shared Device status.

#### Add IPv6 and advanced settings when needed

Advanced settings preserve existing IPv6 behavior or routing requirements. This
fragment adds static IPv6 alongside SLAAC to the earlier `network` section and
replaces its DNS settings:

```yaml
network:
  ipv6:
    mode: Enabled
    dhcp: false
    slaac: true
    routerAdvertisements: Accept
    linkLocal: Enabled
    addresses:
      - mode: Static
        claimRef:
          name: example-host-v6
        subnet: "2001:db8:100::/64"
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

Each IPAM-backed assignment requires exactly one of `ipam` or `claimRef`.
Static IPv6 entries can use `ipam` with an IPv6 class/scope to request a single
address (/128), using the same preparation and ownership rules as DHCPv4.
RA route learning, RA DNS, and SLAAC remain separate settings. Enabling IPv6
requires explicit choices for the IPv6 settings shown above; accepting RAs also
requires explicit `ra` controls. Metrics are never left to incidental OS defaults.
A metric has no effect when its `useRoutes` is false. Unsupported renderer
behavior is rejected.

The private binding uses the same structure with its own IPAM selection and host
settings and IPv4 `mode: Static`. Bond members have no addresses of their own.
DHCPv6 support is deferred initially. Omit `gateway` for a link that should not
provide a default route. Fleet rejects conflicting default routes, including
conflicts between gateway settings and explicit routes. Advanced settings cannot
bypass network-owner restrictions.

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
Automatically requested provider-host claims have Device lifetime and retained
address holds. Changing IPAM selection or host settings does not release the old
assignment; retirement requires explicit cleanup after address use stops. Existing claims
keep their verified owner and retention rules, and cannot be adopted if those
rules conflict with the intended lifetime. Allocation bindings create claims only
for their authorized consumer and lifetime, never as shared Device assignments.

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
- Resolve complete DHCP, RA, DNS, and route policy from approved host settings
  and versioned API defaults before snapshotting. Retain source revisions and
  resolved values; retries never recompute settings from changed Device intent.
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
Test creation without a claim, retry-safe automatic claims, pending/exhausted
IPAM, explicit-claim authorization failures, reference scope, subnet mismatches,
conflicting address sources, default expansion, and preservation of adopted
claims during cancellation and release.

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
installation snapshot, assigned addresses and claim references, and verified
results. Missing or stale evidence is reported as unknown or blocked, not
successful installation.

### What dependencies and limits remain?

IPAM, scoped DHCP updates, protected input storage, and trusted bootstrap delivery
are required. The selected firmware must PXE boot through the existing LACP
configuration. Size limits, retention bounds, metrics, and SLOs still need
implementation validation; this proposal makes no production-readiness claim.

## Implementation history

- December 2026: proposed Device-owned topology and immutable installation inputs.
- Review clarified Device address retention, IPv6 coexistence, digest coverage,
  admission-time storage, boot selection, and per-tenant usage grants.
- Follow-up proposes explicit IPAM selection and host settings, automatic address
  claims during preparation, and optional existing-claim references. VPC
  integration remains deferred.

The design builds on the [OS configuration proposal](../../proposals/fleet-management/os-configuration.md)
and [boot network design](../boot-network/README.md).
[Runtime handoff PR #278](https://github.com/datum-cloud/fleet/pull/278) is separate
work, not functionality introduced by this document.

## Drawbacks

Providers must maintain approved host settings, and Fleet must manage claim
requests and retain resolved installation evidence. Some firmware and network
layouts will remain unsupported until qualified.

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
