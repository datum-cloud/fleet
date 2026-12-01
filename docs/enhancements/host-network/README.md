---
status: provisional
stage: alpha
---

# Provider-approved host networking

[Documentation overview](../../README.md) · [Functionality guide](../../functionality/README.md)

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [Decision and ownership](#decision-and-ownership)
- [Design details](#design-details)
  - [API design](#api-design)
  - [Synthetic authoring example](#synthetic-authoring-example)
  - [Resolution and immutable records](#resolution-and-immutable-records)
  - [v1 compatibility and v2 canonical configuration](#v1-compatibility-and-v2-canonical-configuration)
  - [Conflicts, phases, and address lifetime](#conflicts-phases-and-address-lifetime)
  - [Implementation decisions](#implementation-decisions)
  - [Acceptance tests](#acceptance-tests)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Fleet will represent provider-approved physical, bond, and VLAN topology on the
Device and retain a fully resolved immutable network snapshot for installation.
Logical capacity advertisement stays separate from physical topology. IPAM and
network owners retain address and fabric authority; the installation executor
renders only the admitted host configuration.

Status: proposed design only. Target source baseline:
`origin/feat/manual-inventory-records` at `57956701`. This document adds no API,
CRD, controller, hardware enablement, or live reconciliation. The runtime
installation work in [fleet #278](https://github.com/datum-cloud/fleet/pull/278)
is an **unmerged dependency**, not behavior available on that baseline.

Read the [architecture](../../architecture/design.md), pinned
[OS configuration proposal](../../proposals/fleet-management/os-configuration.md),
[boot network design](../boot-network/README.md), and
[installation design](../pxe-installation/README.md) for surrounding contracts.
This proposal extends those contracts without editing their historical examples.

## Motivation

A single physical NIC and address cannot describe a host with a bonded uplink,
tagged private networking, and simultaneous static and dynamically learned IPv6
configuration. Firmware PXE and the installed OS also use different interface
identities. Encoding those differences only in bootstrap scripts prevents Fleet
from validating, pinning, and verifying the intended installation.

### Goals

- Represent approved host topology independently of capacity and allocation.
- Preserve physical identity separately from shared operational MAC addresses.
- Resolve direct-IPAM assignments and explicit L3 policy before effects.
- Retain exact inputs across retries and verify the resulting network graph.
- Preserve existing networking and unrelated DHCP reservations during adoption.

### Non-goals

This enhancement does not implement switch programming, NSO integration,
continuous guest configuration, automatic adoption or rollback, new topology
CRDs, or arbitrary routing/VRF support. Schema validity and documentation approval
do not qualify a physical PXE path or authorize installation.

## Proposal

Providers author Device-level topology; consumers continue requesting logical
interfaces. Allocation pins the approved revision, and installation resolves
addressing and execution policy into immutable inputs. Discovery reports drift
without rewriting intent. The same contract supports standalone and managed
consumers without requiring a guest reconciliation agent.

### Decision and ownership

`Device.spec.hostNetwork` owns provider-approved host topology independently of
allocation. A provider can record a bond, VLANs, and logical bindings before a
Device has any MachineCapacity or consumer. Writing that intent never configures
a host or switch. `Device.status` contains separately timestamped observations;
discovery cannot copy observations into approved spec or silently adopt a running
configuration. Drift is evidence requiring review, not permission to apply.

| Surface | Authoritative writer and purpose |
| --- | --- |
| `Device.spec.interfaces` | Inventory owner: stable physical-port names and approved hardware identity. |
| `Device.spec.hostNetwork` | Provider network administrator: approved topology, runtime identities, bindings, and allowed per-link configuration. |
| `Device.status` | Discovery/observation writer: observed ports, current MACs, topology and applied digest, each with source, time, and freshness. No automatic spec changes. |
| `MachineCapacity.spec.hostNetworkInterfaces` | Capacity publisher: logical names offered to allocation. No copied bonds, VLANs, MACs, routes, or address topology. |
| `MachineAllocation.spec.hostNetworkRevision` | Allocator-owned immutable pin of the Device revision and retained approved content. |
| `DeviceInstallation.spec.hostNetworkSnapshot` | Admission coordinator: immutable, fully resolved execution inputs, retained before effects. |
| Address and attachment records | IPAM/network owners: reservation authority, prefix/gateway facts and attachment preparation. Fleet consumes evidence. |
| Native OS configuration | One selected installation executor for the admitted incarnation. No competing writer or implicit managed-OS takeover. |

These field additions are proposed, including the names above. No new CRDs are
needed initially: protected immutable artifacts and existing operation records
retain revisions and execution evidence. NSO is not required; direct IPAM is a
supported resolution path. An optional NSO adapter must supply equivalent exact
reservation/attachment evidence and cannot become a second topology authority.
Switch LAG/VLAN configuration remains network-owned; host intent does not create it.

## Design details

### API design

The following notation defines one schema. `?` denotes optional; `[]` is a list.
All other fields are required. Objects are closed: unknown fields and enum values
are rejected, never dropped. Names are nonempty DNS labels, unique within their
list. Physical, bond, and VLAN names also share one collision-free namespace.
References use names when authored; the resolver retains exact local object
identity separately. A name is not authorization. Every ObjectRef includes a
trusted authority alias and project. The alias resolves through operator-managed
configuration to an authenticated API service, never a caller-supplied URL.
Resolution retains that service identity, project, namespace, type, name and UID
with the source digest. No ambient current-context or cross-project fallback is
allowed. Empty namespace is permitted only for a verified cluster-scoped kind.

```text
Device.spec.interfaces[] += permanentMAC?: MAC
HostNetwork {
  schemaVersion: "v1"
  physicalLinks: PhysicalLink[]
  bonds: Bond[]
  vlans: VLAN[]
  bindings: Binding[]
  boot: {physicalInterface: string}
}
PhysicalLink {name: string, inventoryInterface: string, mtu: uint16}
LinkRef {kind: "Physical" | "Bond" | "VLAN", name: string}
Bond {
  name: string, members: string[], stableMAC: MAC, mtu: uint16
  mode: "802.3ad", lacpRate: "slow" | "fast"
  transmitHashPolicy: "encap3+4"
}
VLAN {
  name: string, parent: LinkRef, tag: uint16, mtu: uint16
  macPolicy: "InheritParent"
}
Binding {name: string, link: LinkRef, network: LinkNetwork}
LinkNetwork {
  ipv4: {mode: "Disabled" | "DHCP" | "Static", addresses: AddressSource[]}
  ipv6: {
    mode: "Disabled" | "Enabled", dhcp: bool, slaac: bool
    addresses: AddressSource[], routerAdvertisements: "Accept" | "Ignore"
    linkLocal: "Enabled" | "Disabled"
  }
  dhcp: {useRoutes: bool, useDNS: bool, routeMetric: uint32}
  ra: {useRoutes: bool, useDNS: bool, routeMetric: uint32}
  routes: Route[]
  dns: {servers: IP[], searchDomains: string[]}
}
AddressSource {
  family: "IPv4" | "IPv6", claimRef: ObjectRef
  lifetime: "Device" | "Allocation" | "Attachment" | "LogicalIdentity"
  ownerRef: ObjectRef
}
ObjectRef {authority: string, project: string, apiVersion: string, kind: string, namespace: string, name: string}
Route {destination: CIDR, gateway?: IP, onLink: bool, metric: uint32}
```

`hostNetwork` is optional for legacy Devices; absence means no approved topology,
not an empty configuration to apply. When present, every list and policy field
above must be explicit, including empty lists and false booleans. There are no
implicit DHCP, RA, route, DNS, MAC, or MTU defaults. `permanentMAC` is optional
on old inventory records but mandatory for each referenced physical port before
v2 installation admission. Unknown hardware identity blocks admission.

`permanentMAC` means the physical port's permanent hardware address, not its
current configured MAC. Existing `macAddress` remains a legacy inventory field;
it is not automatically promoted to a proven permanent address. Discovery can
observe both permanent and current MACs; a bond may change a member's current
MAC without changing its hardware identity. Port replacement requires explicit
inventory review and new dependent revisions, not matching by OS enumeration.

MAC values use normalized lower-case colon notation, must be unicast and nonzero.
`stableMAC` is an explicitly assigned runtime identity, stable across member
order and reboot; provider validation prevents collisions in the applicable L2
domain. It must not be derived from whichever member appears first. It does not
implicitly move to replacement hardware. VLANs inherit the effective parent MAC;
no VLAN MAC override is supported initially.

Physical links reference existing inventory ports one-to-one. Bond members name
physical links, have at least two distinct entries, and cannot belong to two
bonds. Only 802.3ad with the listed hash policy is initially supported; slow LACP
is explicit in the example, not an omitted default. VLAN tags are 1–4094; parents
are Physical or Bond only (no stacked VLANs). Parent/tag pairs are unique.
MTUs are explicit IP MTUs, 1280–9216 in this initial dual-stack contract; bond
members must agree and a child cannot exceed its parent. Network-side frame
overhead and MTU support require separate qualification. Unsupported values fail
validation rather than receiving backend defaults.

Bindings give consumer-facing logical names to links. Each name and link has at
most one binding. Bond members cannot also be L3-bound; an untagged parent and
tagged VLAN may each have a binding if approved by the network owner. Unbound
links carry no L3 configuration. This initial version permits one main routing
table per host, rejects ambiguous equal-preference defaults and conflicting
routes, and does not introduce VRFs or policy routing.

IPv4 Static mode requires one or more IPv4 address sources; Disabled requires
an empty list. IPv4 DHCP requires an approved reservation for the initial profile;
that reservation is not also installed as a static address. IPv6 Enabled permits
static IPv6 address sources alongside independent `dhcp` and `slaac` switches.
Its address list contains static assignments only; DHCPv6 reservation support is
deferred and `dhcp: true` is rejected by the initial renderer profile.
Disabled IPv6 requires an empty address list, DHCP/SLAAC false, RA Ignore, and
link-local Disabled. Enabled IPv6 requires link-local Enabled. SLAAC requires
RA Accept; future DHCPv6 support can coexist with RA Accept
for routing but does not itself supply a default gateway. RA Ignore requires
both RA use flags false. With no DHCP family both DHCP use flags must be false.
DHCP/RA may supply DNS or routes only where their explicit flags permit it;
otherwise lease/RA addresses do not grant authority to change those settings.
Each DHCP/RA `routeMetric` is required and ranges from 1 through 4294967295.
When `useRoutes` is true it is the effective metric for every route accepted
from that source, including defaults; when false it is retained but inactive.
The renderer must enforce that exact metric without preference-based offsets,
or reject the combination as unsupported. Static and learned routes to the same
destination must not have ambiguous equal metrics. The example prefers the
explicit IPv6 default at metric 100 over RA defaults at metric 1024.

Static IPv6 may explicitly accept RA and enable SLAAC simultaneously. The renderer
must distinguish SLAAC address creation from RA route/DNS acceptance. Unsupported OS
combinations fail closed.

Routes are binding-local. Destinations and gateways must have matching families;
`gateway` absent denotes a directly connected route. `onLink: true` with a gateway
explicitly permits a next hop outside the configured address prefix. No gateway
is inferred from an address. Metrics are explicit. DNS servers are IP literals;
search domains are normalized DNS names. Explicit DNS plus accepted dynamic DNS
is combined in binding-name order, explicit entries first with exact duplicates
removed. Dynamic route conflicts fail the readiness check; they do not silently
override approved routes. Link-scoped resolvers and multi-table routing are future
extensions, not inferred from this schema.

### Synthetic authoring example

This is proposed YAML, not a manifest accepted by current CRDs. All names and
addresses are synthetic. IPAM objects referenced here must already be authorized
and resolved; creating a Device does not create reservations.

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: Device
metadata:
  name: example-host
  namespace: example-provider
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
    boot:
      physicalInterface: port-a
    bindings:
      - name: primary
        link:
          kind: Bond
          name: bond0
        network:
          ipv4:
            mode: DHCP
            addresses:
              - family: IPv4
                claimRef:
                  authority: provider
                  project: example-project
                  apiVersion: ipam.miloapis.com/v1alpha1
                  kind: IPClaim
                  namespace: example-provider
                  name: example-runtime-v4
                lifetime: Device
                ownerRef:
                  authority: provider
                  project: example-project
                  apiVersion: fleet.datumapis.com/v1alpha1
                  kind: Device
                  namespace: example-provider
                  name: example-host
          ipv6:
            mode: Enabled
            dhcp: false
            slaac: true
            addresses:
              - family: IPv6
                claimRef:
                  authority: provider
                  project: example-project
                  apiVersion: ipam.miloapis.com/v1alpha1
                  kind: IPClaim
                  namespace: example-provider
                  name: example-runtime-v6
                lifetime: Device
                ownerRef:
                  authority: provider
                  project: example-project
                  apiVersion: fleet.datumapis.com/v1alpha1
                  kind: Device
                  namespace: example-provider
                  name: example-host
            routerAdvertisements: Accept
            linkLocal: Enabled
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
            searchDomains:
              - example.invalid
      - name: private
        link:
          kind: VLAN
          name: private120
        network:
          ipv4:
            mode: Static
            addresses:
              - family: IPv4
                claimRef:
                  authority: provider
                  project: example-project
                  apiVersion: ipam.miloapis.com/v1alpha1
                  kind: IPClaim
                  namespace: example-provider
                  name: example-private-v4
                lifetime: Device
                ownerRef:
                  authority: provider
                  project: example-project
                  apiVersion: fleet.datumapis.com/v1alpha1
                  kind: Device
                  namespace: example-provider
                  name: example-host
          ipv6:
            mode: Enabled
            dhcp: false
            slaac: false
            addresses:
              - family: IPv6
                claimRef:
                  authority: provider
                  project: example-project
                  apiVersion: ipam.miloapis.com/v1alpha1
                  kind: IPClaim
                  namespace: example-provider
                  name: example-private-v6
                lifetime: Device
                ownerRef:
                  authority: provider
                  project: example-project
                  apiVersion: fleet.datumapis.com/v1alpha1
                  kind: Device
                  namespace: example-provider
                  name: example-host
            routerAdvertisements: Ignore
            linkLocal: Enabled
          dhcp:
            useRoutes: false
            useDNS: false
            routeMetric: 200
          ra:
            useRoutes: false
            useDNS: false
            routeMetric: 1024
          routes:
            - destination: 198.51.100.0/24
              gateway: 192.0.2.17
              onLink: false
              metric: 100
          dns:
            servers: []
            searchDomains: []
```
Proposed MachineCapacity advertisement is only:

```yaml
spec:
  hostNetworkInterfaces:
    - name: primary
    - name: private
```

Names must resolve in the associated Device's approved bindings. Consumer requirements and allocation refer
to logical bindings, not physical ports or Linux interface names. Any public capability summary
is derived and contains no duplicate topology authority. Legacy physical-name
allocation keeps its old behavior until explicitly opted into this contract.

Boot matches the physical `port-a` inventory identity; runtime DHCP matches the
bond's explicit `02:00:00:00:20:01`, never the boot port's permanent address.
Installer NIC discovery uses permanent identity, with observed OS names retained
only as evidence. If firmware uses a different DHCP identity, qualification must
pin that identity explicitly in the boot operation rather than guessing.
Runtime DHCP client identifier/DUID behavior must likewise be pinned by the
selected renderer and DHCP adapter; a MAC alone is not a universal DHCPv6 key.

### Resolution and immutable records

The allocator pins `MachineAllocation.spec.hostNetworkRevision` with required
`deviceRef` (ObjectRef), `deviceUID`, `deviceGeneration`, `digest`, and `artifactRef`.
The digest covers canonical approved HostNetwork content plus all referenced
physical identities. The protected artifact retains those bytes. Admission uses
a conditional read/commit against the Device revision; edits racing admission
cause retry, never a mixed revision. Later Device edits create candidates for new
allocations, do not mutate an existing pin, and do not reconfigure an active host.
A reinstall on that allocation uses its retained pin; moving to another topology
requires a separately admitted transition, outside the initial implementation.
Revoked safety prerequisites may block execution of an old pin without rewriting it.

Direct-IPAM resolution authorizes each typed IPClaim reference, follows its exact
IPAllocation, and retains claim/allocation UIDs, resource versions, content,
reservation owner, address family, assigned host address, source prefix, gateway
facts, readiness evidence and observation time. Reservation lifetime is validated
against its real owner; the Device reference does not make an allocation-scoped
address permanent. Device-lifetime reservations require exact Device owner UID
and network-owner authority evidence and survive allocation release, reinstall,
and boot-operation cleanup. Only explicit asset/network retirement can release
them after verified cessation of use. Boot/runtime usage grants do not change
the durable reservation owner or create competing claims. Attachment and LogicalIdentity lifetimes require an existing
authorized attachment or logical owner; missing ownership blocks admission.

For example, resolved evidence for `example-runtime-v4` may contain
`allocationCIDR: 192.0.2.10/32`, `address: 192.0.2.10`,
`subnetCIDR: 192.0.2.0/24`, and `prefixLength: 24` with the source identities that
prove each value. **An IPAM /32 reservation is not the host's subnet mask.** A /128
reservation has the same distinction for IPv6. The resolver must obtain an
authorized subnet prefix or an explicitly approved routed-host configuration;
it cannot strip the suffix and guess a mask. DHCP must provide the approved
prefix and routes; a static renderer uses the resolved prefix. A real routed
/32 needs explicit reachable/on-link gateway routes. Missing or inconsistent
prefix/gateway evidence is Unknown and blocks execution.

Proposed `DeviceInstallation.spec.hostNetworkSnapshot` has these required fields:

| Field | Type and retained meaning |
| --- | --- |
| `schemaVersion` | Literal `v2`, the resolved snapshot version, distinct from authored HostNetwork v1. |
| `allocationRef`, `deviceRef` | ObjectRef plus separately retained exact UIDs. |
| `installationIncarnation` | Exact admitted installation identity, never a name-only lookup. |
| `hostNetworkRevision` | Complete immutable allocation pin described above. |
| `resolvedNetwork` | HostNetwork structure plus physical permanent identities, effective MACs, resolved address/prefix/gateway facts and explicit DHCP client identities; no unresolved references or backend defaults. |
| `sources` | List of ObjectRef, UID, resourceVersion, content digest and protected retained-content reference for every inventory, IPAM, attachment, policy and bootstrap input. |
| `renderer` | Selected adapter name, version and immutable implementation/artifact digest. |
| `config` | Canonical format identifier, exact bytes or immutable protected byte-artifact reference, byte length and SHA-256 digest. |
| `nativeArtifacts` | List of artifact format, protected byte-artifact reference, length and SHA-256 digest for each rendered OS document. Empty only when config bytes are the native document. |
| `authority` | Operation identity/fence, allocation identity, expected predecessor, required phase and attachment evidence. |

Object identity is private evidence scoped to its API server; UID equality across
control planes is not assumed. Exact source bytes and rendered bytes survive
source modification/deletion and controller restart. A hash plus mutable URL or
ConfigMap name is insufficient. Protected storage and IAM must prevent consumer
mutation and public exposure of bootstrap secrets. Retention covers active,
uncertain, quarantined and rollback-dependent incarnations.

### v1 compatibility and v2 canonical configuration

The unmerged #278 single-interface v1 runtime path remains a separate, opt-in
contract; it must continue accepting its original bytes/digests and interpreting
its original one-NIC DHCP semantics. It cannot silently gain bonds, VLANs, extra
addresses, or new defaults. Existing records are never rewritten or rehashed.
This proposal does not claim that #278 is merged into the target baseline.

The proposed v2 installer config is a closed object with `schema:
fleet-runtime-config/v2`, `installationIncarnation`, `targetDisks`, `firmware`,
`hostNetworkRevisionDigest`, `resolvedNetwork`, `renderer`, `imageDigest`,
`access`, `bootIdentity`, and `nativeArtifactDigests`. All are required;
`access` binds management account policy and authorized public keys separately
from the restricted verifier public key. `bootIdentity` binds the physical port,
permanent MAC, firmware DHCP matching policy and exact option-61 identity (or
explicit absence), architecture and approved public boot artifact digests.
`nativeArtifactDigests` binds each rendered file path, mode, byte length and digest.
Native network/access artifacts are rendered first; the config and receipt are
not included in that list, avoiding a self-referential digest. No private keys
or bootstrap bearers appear in this public-value contract. Image bytes, access
policy, boot identity and native artifact bytes must all match the admitted v2
config on delivery, installation readback and receipt/proof verification;

disk/firmware selection follows the admitted installation contract. Use RFC 8785
canonical JSON, UTF-8, with no trailing newline for v2 config bytes. The revision artifact uses this same normalization and RFC 8785 encoding.
IP strings use dotted-decimal IPv4 without leading zeroes and RFC 5952 IPv6;
CIDRs use normalized network addresses and decimal prefixes (host bits rejected).
Named sets sort by name; bond members sort by name. Address evidence sorts by
family, address, then the RFC 8785 bytes of the entire entry. Routes sort by
destination, metric, gateway (absent sorts first), then their complete canonical
bytes. Other unordered evidence/artifact sets sort by complete canonical bytes.
Duplicate keys or identical set entries are rejected before hashing; unequal
entries with the same semantic address/route identity are conflicts, not ties.
Ordered DNS lists retain their defined order. Integers only are used for numeric
network fields; all defaults and effective dynamic-route metrics are resolved
before hashing. The approved RA/DHCP policy pins those metrics so static and
learned defaults cannot acquire ambiguous equal preference.
The SHA-256 digest is over the retained exact bytes, not a later reconstruction.
Sources and native artifacts are retained alongside that config in the snapshot.

Delivery serves the admitted bytes, verifies their digest, and never resolves live
Device/IPAM state to regenerate them. Current authorization and fencing still
gate delivery and execution. Receipt/proof formats must explicitly negotiate v2
and bind the new config digest and all required logical links; a v1 single-NIC
proof cannot attest a bond/VLAN configuration. Unsupported executors reject v2.
Any v1-to-v2 conversion is a new validated candidate and admitted operation, not
an in-place compatibility rewrite. Contract versions for config, delivery, proof,
and DHCP feeds are separate and must not be conflated.

### Conflicts, phases, and address lifetime

Composition protects inventory identities, bond membership, stable MACs, VLAN
parent/tag, provider bindings, and reserved uplink settings. OSConfigPolicy,
bootstrap inputs and native patches cannot override them. Identical compatible
contributions may share provenance; unequal overlapping values fail with source
and field diagnostics. Validation checks both normalized input and final native
output. There is no last-writer-wins priority or silent renderer fallback.

Installation, power, network handoff and release share existing custody/fencing
authority. A durable address reservation belongs to its declared Device,
allocation, attachment, or logical owner. A separate temporary provisioning
reservation, when needed, belongs to its operation. Boot and runtime usage grants
are distinct phase-specific permissions over those reservations, not transfers
of durable ownership. A single Device-owned reservation can therefore support
sequential boot and runtime use without competing claims or a release/reallocate
gap. Reusing an address or L2 identity requires explicit conflict checks and
predecessor exclusion.

1. Resolve and retain the exact candidate, reservations, and network preparation
   evidence without activating a runtime attachment or touching hardware.
2. Admit one operation against exact allocation, predecessor and fence. Only the
   required boot network is active while provisioning is authorized.
3. Verify installation and a fenced safe handoff boundary (for the #278 path,
   powered off). Remove/revoke privileged boot access and prove predecessor
   exclusion before admitting runtime network activation and power-on.
4. Verify runtime logical identities and configured topology, not only a lease or
   successful ping. Unsupported or stale evidence remains Unknown. Self-managed
   handoff ends OS writing; it does not assert ongoing guest health.
5. On cancellation/release, settle or fence affected workers and incarnations,
   revoke the ending usage grants, and verify required network cleanup. Release
   only reservations whose owning lifetime actually ends, and only after proving
   their address use has ceased. Device-owned reservations survive cancellation
   and allocation release; they end only through explicit asset/network retirement.
   Cleanup must preserve unrelated live grants and reservations. Unknown outcomes
   retain claims/custody or quarantine capacity.

Deleting intent, changing status, a DHCP lease expiry, operation timeout, or
deleting installation history does not prove address release. A LogicalIdentity
reservation can survive hardware replacement but activates on a successor only
after predecessor fencing. Rollback dependencies also keep addresses reserved.
No phase flag alone authorizes effects: exact operation authority and fresh
network evidence must hold at the transition.

### Implementation decisions

Initial delivery is documentation and schema review only. Follow-on work must
specify protected artifact storage/retention, cross-project IPAM authorization,
network evidence freshness and revocation, DHCPv4 client-id/DHCPv6 DUID encoding,
and exact OS adapters before admitting hardware operations. Those details are
unknown today and must not be supplied by implicit defaults. Initial scope has
no live topology update, automatic adoption, switch programming, NSO dependency,
new public revision CRD, or production/hardware enablement.

### Acceptance tests

These are design acceptance requirements, not tests already implemented or passed.
Before implementation is enabled, validate permanent/current MAC separation,
member reordering, bond/VLAN graph and MTU errors, duplicate identities, all
address modes and dynamic-option policies, direct-IPAM /32 and /128 resolution,
missing/stale evidence, final-native-config conflicts, revision admission races,
source deletion/recreation, exact-byte replay, unchanged v1 fixtures, rejected
version downgrade, late callbacks and uncertain handoff/release. Hardware
qualification must separately prove firmware boot identity, LACP and VLAN setup,
runtime DHCP identity, network isolation and fencing for each supported OS.

## Production readiness review questionnaire

### Feature enablement and rollback

#### How do operators enable or disable the feature?

There is no executable feature in this change. Future implementation must use
explicit admission and qualified executor capabilities; adding Device intent
alone must remain inert. Disabling admission must not discard active cleanup
obligations or revoke durable address ownership accidentally.

#### Does enabling the feature change existing behavior?

Legacy records remain on their existing contract. A v2 installation requires
explicit validated inputs; it cannot be inferred from discovered bonds or added
as an in-place rewrite of v1 records.

### Rollout, upgrade and rollback planning

#### What can fail, and have upgrade and rollback tests passed?

Incorrect interface identity, policy rendering, DHCP matching, or unsupported
firmware/LACP behavior can make a host unreachable. Tests have not been
implemented by this proposal. Isolated qualification is required before hardware
effects. An older executor must
reject unsupported v2 inputs rather than attempt a downgrade. Booting a retained
old disk requires separately admitted recovery, not automatic rollback.

### Monitoring requirements

#### How do operators and consumers determine whether the feature works?

Future status must distinguish intent revision, observed drift, admitted snapshot,
DHCP application/withdrawal, and verified installation results. Fresh evidence
must identify the exact operation and fence. Proposed operational signals include
rejected graphs, unresolved claims, stale DHCP reports, failed runtime proofs,
and age of retained cleanup obligations. Metrics and SLOs are not implemented or
established by this design.

### Dependencies

#### Which services and qualifications are required?

Trusted inventory, custody, authorized IPAM reads, the network owner's DHCP
writer, protected artifact storage, an OS renderer, and authenticated execution
and proof transports are required. Firmware PXE and LACP/fabric behavior need
independent qualification. NSO is not a prerequisite for the direct-IPAM path.

### Scalability

#### Does the feature increase calls, objects, or resource use?

Resolution adds source reads and retained configuration/evidence artifacts;
verification adds bounded network observations. No new CRD is proposed. Exact
list, artifact-size, timeout, and retention bounds must be defined and tested
before implementation is enabled. This design provides no measured throughput,
latency, or storage-capacity claim.

### Troubleshooting

#### What happens when a dependency or evidence source is unavailable?

Missing authority or freshness blocks new effects and leaves ambiguous work
retained for recovery. Operators inspect the pinned revision, source identities,
claim binding, serving-instance reports, and fenced execution evidence. An
unavailable API is not an empty desired state or permission to release an address.

## Implementation history

- December 2026: initial Device-owned host-network design, immutable snapshot
  contract, and design acceptance requirements proposed.
- Independent adversarial design review addressed reservation ownership,
  IPv6/SLAAC coexistence, execution digest coverage, reference authority, topology
  examples, and dynamic route metrics. This is not implementation qualification.

## Drawbacks

The contract adds provider-authored policy, retained revisions, and cross-service
validation. Explicit configuration is more verbose than an opaque bootstrap
script. Supporting multiple renderers requires proving equivalent semantics;
unsupported combinations must remain blocked rather than silently approximated.

## Alternatives

- **Topology on MachineCapacity:** rejected because host configuration outlives
  capacity publication and allocations; Device is the authoritative host record.
- **Topology on consumer Machine or opaque bootstrap:** rejected because it
  exposes provider details or bypasses typed validation and immutable resolution.
- **Separate Bond/VLAN/profile CRDs:** deferred until demonstrated reuse warrants
  additional reference, writer, and lifecycle complexity.
- **Immediate NSO integration:** deferred; direct IPAM and approved preconfigured
  networking satisfy the initial ownership boundary without pretending to program
  switches.

## Infrastructure needed

Merging this design requires no infrastructure changes. Implementation needs
protected immutable artifact storage, authorized project-scoped source access,
bounded DHCP composition/readback, and disposable OS/network qualification
environments. A physical pilot additionally needs trusted bootstrap delivery,
verified firmware/LACP behavior, and attributable power/network evidence. None
of these prerequisites is created or enabled by this documentation PR.
