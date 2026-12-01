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
Providers define shared subnet, gateway, DNS, and IPAM settings in a
`PhysicalNetwork`. Devices reference it; Fleet requests addresses rather than
requiring IPAM claims to exist before Devices can be created.

This is a proposed API, not implemented behavior. Saving configuration does not
change a running host. PhysicalNetwork is separate from NSO's Network and VPC
APIs; it describes existing physical infrastructure, not a virtual network.

## Motivation

A server may PXE boot through one physical port, then run its installed OS on a
bond with several ports and tagged networks. Fleet needs to represent both
without asking operators to maintain custom installation scripts.

### Goals

- Preserve the host's approved network layout during installation.
- Keep provider networks separate from customer networks.
- Allocate the primary IPv4 address through IPAM, independently of how the OS receives it.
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

#### Describe an existing physical network

The provider defines shared settings once. A physical network can use public or
private addresses; that does not determine who may attach to it.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: PhysicalNetwork
metadata:
  name: example-public
  namespace: default
spec:
  siteRef:
    name: example-site
  ipv4:
    subnet: "192.0.2.0/24"
    gateway: "192.0.2.1"
    ipam:
      className: example-host-ipv4
      scope:
        location:
          apiGroup: networking.datumapis.com
          kind: Location
          name: example-location
  dns:
    servers:
      - "192.0.2.53"
    searchDomains: []
  dhcp:
    serviceRef:
      name: example-site-kea
    subnetID: 50
```

PhysicalNetwork is provider-owned and namespaced, initially representing one
existing L2 segment at one Site, with at most one subnet per address family.
`siteRef` limits where it may be used. The provider verifies that each Device's
cabling, bond, and VLAN actually reach that segment; a reference is not proof of
connectivity or permission. Public addressing does not grant tenant access.

`dhcp.serviceRef` names a trusted DHCP adapter configuration in the provider's
execution environment, not an NSO object, arbitrary URL, or new DHCP service
resource. `subnetID` identifies the existing managed subnet in that service.
Credentials remain in protected configuration. The adapter must verify matching
subnet/gateway settings and its reservation-write scope before use; mismatches
block preparation rather than rewriting a shared DHCP subnet. A network needs
`dhcp` when used for PXE boot or installed-OS DHCP. It may omit it when used only
for static runtime addressing; a separate PXE network still needs its own DHCP
association. Static runtime mode does not remove the boot DHCP requirement.

Creating this resource does not allocate address space, create a router, advertise
public routes, program VLANs, or start DHCP. The network owner must already
authorize its subnet, gateway, IPAM pool, and service association. IPv4 and IPv6
are supported independently of NSO's virtual-network restrictions. VPC attachment
and translation to NSO resources are outside this proposal.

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

A provider binding references the shared settings and chooses how the installed
OS receives its address. The normal case needs no existing IPAM claim:

```yaml
name: primary
scope: ProviderHost
link:
  kind: Bond
  name: bond0
network:
  physicalNetworkRef:
    name: example-public
  ipv4:
    mode: Static
```

`physicalNetworkRef` refers only to Fleet's PhysicalNetwork in the same provider
project and namespace. Fleet uses its IPAM class/scope to request a single IPv4
address (/32), without specifying the address itself. The resulting address must
belong to the approved subnet. Devices cannot override the shared subnet,
gateway, IPAM selection, or DHCP service association.

The initial site profile uses DHCP/PXE to start the installer and `Static` for
the installed OS, consistent with YUL3's automated static host configuration.
Fleet renders the IPAM address, subnet, gateway, and DNS onto the intended
bond/VLAN. This is automated static configuration, not a manually chosen address.
The mode remains explicit; PXE never implies a runtime addressing mode.

Installed-OS DHCP remains an option:

```yaml
# Replace the binding's ipv4 section to use DHCP in the installed OS.
ipv4:
  mode: DHCP
```

In that mode Fleet publishes settings through the scoped DHCP service. Omitted
runtime DHCP controls default to accepting routes and DNS with route metric 200;
they do not apply to static mode or firmware PXE. Omitted IPv6 is disabled.
The renderer saves effective settings explicitly in the installation snapshot.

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
Boot and runtime networks may be the same approved physical segment or separate
ones. Preparation resolves each independently; it must not infer firmware
reachability from a runtime bond/VLAN reference. The boot operation retains its
own interface, address-use grant, DHCP reservation, and boot options.
Boot delivery follows the existing boot-network contract; DHCP boot-file options
require a separately approved extension.

#### Keep an existing address

An optional `claimRef` selects an existing IPClaim instead of asking Fleet to
create one from PhysicalNetwork's IPAM settings. This fragment replaces the
earlier `ipv4` section; the physical network reference stays unchanged:

```yaml
ipv4:
  mode: Static
  claimRef:
    name: example-host-v4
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

First add IPv6 address policy to the same PhysicalNetwork. Its gateway and DNS
remain shared settings, not repeated on every Device:

```yaml
# PhysicalNetwork fragment
spec:
  ipv6:
    subnet: "2001:db8:100::/64"
    gateway: "2001:db8:100::1"
    ipam:
      className: example-host-ipv6
      scope:
        location:
          apiGroup: networking.datumapis.com
          kind: Location
          name: example-location
  dns:
    servers:
      - "2001:db8::53"
    searchDomains: []
```

Then add static IPv6 alongside SLAAC on the Device. The fragment extends its
earlier `network` section. These controls select how the host uses the network;
they do not configure the router's advertisements:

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
  ra:
    useRoutes: true
    useDNS: false
    routeMetric: 1024
```

Fleet reads the actual IPAM allocation; it does not treat a requested address as
proof of ownership. The DHCP address is served as a reservation, not written as a
static guest address. Static assignments use the resolved address and approved
subnet prefix. An IPAM /32 allocation does not imply a /32 host subnet.

Static IPv6 entries without `claimRef` request a single address (/128) from the
PhysicalNetwork's IPv6 IPAM settings, using the same preparation and ownership
rules as IPv4. An explicit claim must satisfy the referenced network's address
class, scope, subnet, and ownership requirements; it is not an escape hatch.
RA route learning, RA DNS, and SLAAC remain separate settings. Enabling IPv6
requires explicit choices for the IPv6 settings shown above; accepting RAs also
requires explicit `ra` controls. Metrics are never left to incidental OS defaults.
A metric has no effect when its `useRoutes` is false. Unsupported renderer
behavior is rejected.

The private binding references a separate PhysicalNetwork with its approved
private subnet and can use IPv4 `mode: Static`. Bond members have no addresses.
DHCPv6 support is deferred initially. A PhysicalNetwork without `gateway`
supplies no default route. Configured gateways produce default routes with
metric 200 for DHCPv4 or 100 for static addressing. RA metrics follow the explicit
Device policy. Fleet rejects conflicting routes and unsupported combinations;
lower metrics prefer equivalent routes within the same address family.
DNS comes from PhysicalNetwork: via DHCP when accepted, otherwise rendered into
the OS. Advanced controls cannot bypass network-owner restrictions.

#### Preserve the YUL3 build layout

YUL3's build scripts render static IPv4 and IPv6 on a two-port 802.3ad bond,
with slow LACP and `layer3+4` hashing. The public network is untagged on the
host. Datum-owned hosts also have VLAN 51 with private IPv4/IPv6 and a route to
the BMC subnet. Hosting servers use a different public network and do not receive
that private attachment. BMC management interfaces themselves are not OS links.

Model these as separate public-hosting, public-provider, and private-provider
PhysicalNetworks. The two public records use the earlier dual-stack subnet,
gateway, IPAM, and DNS fields. The private record has no default gateway; it
supplies a specific route instead. This synthetic example uses documentation
prefixes rather than YUL3's assigned addresses:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: PhysicalNetwork
metadata:
  name: example-provider-private
  namespace: default
spec:
  siteRef:
    name: example-site
  ipv4:
    subnet: "198.51.100.16/28"
    ipam:
      className: example-private-ipv4
  ipv6:
    subnet: "2001:db8:51::/64"
    ipam:
      className: example-private-ipv6
  routes:
    - destination: "203.0.113.0/24"
      gateway: "198.51.100.17"
      onLink: false
      metric: 100
```

`PhysicalNetwork.spec.routes` is an optional list of shared static routes for
the attached OS link. Destination and gateway must have the same address family;
the gateway must be reachable within that family's subnet. The initial profile
rejects `onLink: true`, duplicate/conflicting routes, and conflicts with generated
default routes. These routes are retained and rendered for static mode. Runtime
DHCP mode needs a qualified adapter/client path for delivering them, otherwise
preparation fails rather than silently omitting a route. Missing IPAM scope means
an explicitly empty scope, not an inferred location; class eligibility and subnet
membership still require validation.

The following Device fragment replaces the earlier four-member bond and VLAN
example. Its two physical links refer to the two verified inventory ports. Each
static IPv6 entry requests an address from its PhysicalNetwork; an optional
`claimRef` can preserve an existing assignment instead.

```yaml
spec:
  hostNetwork:
    schemaVersion: v1
    physicalLinks:
      - name: uplink-a
        inventoryInterface: port-a
        mtu: 1500
      - name: uplink-b
        inventoryInterface: port-b
        mtu: 1500
    bonds:
      - name: bond0
        members:
          - uplink-a
          - uplink-b
        stableMAC: "02:00:00:00:20:01"
        mtu: 1500
        mode: 802.3ad
        lacpRate: slow
        transmitHashPolicy: layer3+4
    vlans:
      - name: bond0.51
        parent:
          kind: Bond
          name: bond0
        tag: 51
        mtu: 1500
        macPolicy: InheritParent
    bindings:
      - name: primary
        scope: ProviderHost
        link:
          kind: Bond
          name: bond0
        network:
          physicalNetworkRef:
            name: example-public
          ipv4:
            mode: Static
          ipv6:
            mode: Enabled
            dhcp: false
            slaac: false
            routerAdvertisements: Ignore
            linkLocal: Enabled
            addresses:
              - mode: Static
      - name: private
        scope: ProviderHost
        link:
          kind: VLAN
          name: bond0.51
        network:
          physicalNetworkRef:
            name: example-provider-private
          ipv4:
            mode: Static
          ipv6:
            mode: Enabled
            dhcp: false
            slaac: false
            routerAdvertisements: Ignore
            linkLocal: Enabled
            addresses:
              - mode: Static
```

Public DNS remains effective when the private record omits `dns`; absence adds
no DNS settings and does not clear another link's configuration. Retain ordered
DNS settings and reject incompatible contributions. The explicit RA/SLAAC-off
policy above illustrates static-only operation, not a claim about every live
YUL3 host: the existing renderer leaves those controls implicit. Verify and
approve their effective behavior before migration; static IPv6 plus SLAAC remains
available through the earlier example. Public native VLAN selection stays on the
switch, not a tagged public interface in the OS.

This example is for provider-owned hosts. Customer allocations still require
allocation-scoped grants and isolation; the hosting network's name alone cannot
authorize access. Preserve existing NetBox assignments through verified IPAM
import and optional claim references, not fresh allocation of occupied addresses.
YUL3's documented installation path uses virtual-media ISOs. Supporting its OS
layout does not establish PXE support or require DHCP for its static runtime;
using PXE additionally needs the separate boot-network qualification.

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
configuration from changing Device, PhysicalNetwork, or IPAM records. The saved
input includes the PhysicalNetwork UID, revision, resolved settings, and trusted
DHCP adapter identity. Replacing a same-named object cannot substitute new inputs.

The allocation likewise pins an artifact name and digest at creation. Exact
Device UIDs, source revisions, and reservation evidence stay in protected records,
not authored spec. Changes to Device intent do not rewrite existing allocations.

### Ownership and safe reuse

PhysicalNetwork edits apply only to newly prepared installations, not running
hosts or retained retries. They do not automatically rewrite active DHCP
reservations. Deletion is blocked while assignments or admitted operations still
depend on the network; retirement requires verified withdrawal and cleanup.
Revocation still blocks new effects even when an old snapshot is retained.

Device-owned addresses survive reinstall and allocation release. Customer
addresses belong to their allocation or other explicitly approved network owner.
Temporary provisioning claims end only after boot access and address use stop.
Withdrawing a boot DHCP reservation does not release an address still used by
the installed OS. If both phases use the same address, they share one durable
IPAM allocation with separate phase-use grants, never competing claims. Reuse
requires verified installer shutdown and withdrawal before runtime activation.
If they use different addresses, only the temporary boot allocation is eligible
for release after its cleanup. Static runtime addresses stay held without leases.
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
- Resolve complete DHCP, RA, DNS, and route policy from PhysicalNetwork, host settings,
  and versioned API defaults before snapshotting. Retain source revisions and
  resolved values; retries never recompute settings from changed resource intent.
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
Also render the YUL-style two-member bond with static dual-stack public addresses
and defaults, VLAN 51 dual-stack private addresses, and the private BMC route.
Verify no private default route, preserved public DNS, no DHCP clients in the
static-only profile, and no private attachment for the hosting variant. Confirm
the approved RA/SLAAC policy and test address-preserving adoption from NetBox.
Test creation without a claim, retry-safe automatic claims, pending/exhausted
IPAM, explicit-claim authorization failures, reference scope, subnet mismatches,
default expansion, and preservation of adopted claims during cancellation and
release. Test wrong-Site references, unauthorized attachment, PhysicalNetwork
replacement/deletion, DHCP subnet mismatches, and preservation of neighboring
reservations. Referencing a public subnet must not grant tenant access.

Acceptance must cover DHCP/PXE followed by static runtime addressing, plus the
optional runtime DHCP path. Static-mode tests check rendered bond/VLAN settings,
exact addresses, routes, DNS, and connectivity after disk boot and reboot, without
depending on a runtime DHCP lease. Runtime-DHCP tests additionally require actual
lease renewal. Both paths require stable identity, verified boot-reservation
withdrawal, retained runtime IPAM ownership, and protection of neighboring DHCP
reservations. A successful VM test is not physical qualification.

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

IPAM, protected input storage, and trusted bootstrap delivery are required.
For the PXE installation path, scoped DHCP updates and firmware capable of
PXE boot through the existing LACP configuration are also required.
Size limits, retention bounds, metrics, and SLOs still need
implementation validation; this proposal makes no production-readiness claim.

## Implementation history

- December 2026: proposed Device-owned topology and immutable installation inputs.
- Review clarified Device address retention, IPv6 coexistence, digest coverage,
  admission-time storage, boot selection, and per-tenant usage grants.
- Follow-up proposes provider-owned PhysicalNetwork settings separate from NSO,
  automatic address claims during preparation, and optional existing-claim
  references. VPC integration remains deferred.
- Site-build comparison separates DHCP/PXE boot from static runtime addressing;
  installed-OS DHCP remains optional.

The design builds on the [OS configuration proposal](../../proposals/fleet-management/os-configuration.md)
and [boot network design](../boot-network/README.md).
[Runtime handoff PR #278](https://github.com/datum-cloud/fleet/pull/278) is separate
work, not functionality introduced by this document.

## Drawbacks

Providers must maintain approved PhysicalNetwork records, and Fleet must manage claim
requests and retain resolved installation evidence. Some firmware and network
layouts will remain unsupported until qualified.

## Alternatives

Putting topology on MachineCapacity ties host configuration to capacity
publication. Putting it in customer requests exposes provider details. Opaque
bootstrap scripts avoid new fields but prevent reliable validation. Separate
Bond/VLAN CRDs can wait until reuse justifies them.
Repeating subnet/gateway/DNS on Devices creates drift. Reusing NSO Network would
couple physical provisioning to virtual-network semantics and missing physical
attachment support; PhysicalNetwork deliberately has no implicit NSO mapping.

## Infrastructure needed

None to merge this design. Running it requires authorized IPAM access, a DHCP
writer that preserves neighboring configuration, protected artifact storage,
and qualified boot/network execution. Switch programming and NSO remain outside
the initial scope.
