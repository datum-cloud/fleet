# Host network implementation plan

Status: proposed; no hardware enablement or production qualification is implied.

The [host network proposal](README.md) owns the field contract and topology
examples. This companion defines implementation order and acceptance evidence,
without introducing a second schema. Read it with the
[architecture](../../architecture/design.md) and the
[pinned proposal provenance](../../proposals/fleet-management/MIGRATION.md).

The review base is `origin/feat/manual-inventory-records` at `57956701`.
[Runtime handoff PR #278](https://github.com/datum-cloud/fleet/pull/278) is an
unmerged dependency, not functionality available on that base. Its runtime
transport, evidence, and claim assumptions must be reconciled with this proposal
before implementation. This document changes no API, CRD, controller, or live
configuration.

## Contract and ownership

`Device.spec.hostNetwork` is the operator-authoritative host topology. Observed
NIC identity, link state, firmware behavior, addresses, and provider-assigned
facts belong in observation status with identity and freshness evidence. An
observation can expose drift or block admission; it cannot silently rewrite
intent. Importing topology remains observational until explicitly admitted work.

Capacity advertises usable logical interfaces and their capabilities, rather
than offering bond members as independently allocatable interfaces. Allocation
pins the selected logical interface contract and topology revision. Resolution
produces one immutable, fully resolved `DeviceInstallation`, including exact
physical identity, interface graph, address claims and results, network policy,
image and renderer versions, and retained input digests. Workers never resolve
mutable inventory, policy, or claim names again to change an admitted operation.
They still revalidate live authority, object identity, and claim bindings before
effects; immutable inputs are not permission to ignore revocation or drift.
Changed inputs require new admission under the predecessor and custody rules.

Networking retains ownership of IPAM, DHCP, switch configuration, and routing.
The initial integration consumes IPAM directly; NSO orchestration is deferred.
Direct IPAM does not authorize Fleet to become a switch or routing controller.
Adding fields, publishing capacity, or resolving an installation does not enable
hardware effects. Existing production transport refusal remains in place until
an explicitly qualified transport and its evidence gates are implemented.

## Implementation sequence

### 1. Validate and pin the operational interface graph

Implement shared graph validation before rendering or allocation integration.
Check unique interface identities, known physical members, acyclic parentage,
exclusive membership, valid VLAN parents and tags, supported bond parameters,
MTU constraints, address-family policy, and unambiguous logical-interface
selection. Reject unsupported combinations rather than approximating them.

Distinguish a permanent NIC MAC used to identify hardware from an operational
MAC used by the bond, VLAN, and DHCP client. Resolve an explicit, deterministic
operational MAC policy, including which client identifier each DHCP server
matches. Validate collisions within the applicable network scope. Firmware
addresses a physical boot NIC; the installer and installed OS form the admitted
bond and VLAN graph. These are different execution phases, not interchangeable
interface names.

Preserve the existing untagged bond plus one tagged private VLAN. Do not demand
a new provisioning VLAN or address to adopt this model. Pin explicit IPv6 RA
semantics for each logical interface: acceptance of advertisements, SLAAC,
default-route learning, DHCPv6 behavior, and DNS sources must be resolved for the
selected renderer. Do not disable RA by default, assume DHCPv6 supplies a default
route, or let an unspecified renderer default change existing IPv6 behavior.

For an LACP bond, qualify the switch and firmware boot path before enrollment:
firmware cannot generally establish the runtime LACP bond. Require demonstrated
firmware LACP support or an explicitly supported switch individual-port/fallback
mode that permits boot on the selected physical NIC and transitions safely to
the installer bond. Merely declaring an LACP bond does not make PXE reachable.
If that prerequisite is absent, stop before changing boot order or power.

### 2. Resolve direct IPAM claims and retain their lifetimes

Use the IPAM owner's typed claim APIs, with exact API type, namespace/name, UID,
allocation result, and freshness retained in the resolved installation. The
following are claim roles, not invented API kind names. Selecting the concrete
IPAM claim types and their authorization is an implementation prerequisite.

| Claim role | Owner and lifetime | Release boundary |
| --- | --- | --- |
| Physical management or underlay address | Device lifecycle, managed by its network owner | Explicit asset/network retirement; never an installer side effect |
| Provisioning address, when distinct | Admitted boot operation, retained across retries and uncertain execution | All serving DHCP instances prove withdrawal and the boot executor is fenced |
| Consumer runtime logical-interface address | MachineAllocation, including reinstall and ordinary reboot | Allocation release after execution and network cleanup are proven |
| Address reused sequentially for boot and runtime | One durable address hold under its original Device/network-owner or allocation authority, with an explicit usage transition | Neither stage may release it into the free pool during transition; the original owner's retirement or allocation-release boundary governs reuse |

Do not use a runtime address string as evidence of ownership, create competing
claims for the same address, or delete/recreate claims to transfer identity.
Require the IPAM owner to support durable retention and the required transition;
if it cannot, refuse that mode. Persist release holds before publishing any DHCP
reservation. Garbage collection, project deletion, timeout, or controller restart
must not bypass those holds. Unknown cleanup retains the claim and capacity.

The [boot network proposal](../boot-network/README.md) originally excluded shared
boot/runtime addresses. The host network proposal deliberately extends that
contract with safe sequential use; it does not claim simultaneous use is safe.
For the same-address path, retain one exclusive address hold, fence the old
executor and DHCP client, withdraw the old boot identity and boot options from
every server that served it, reconcile leases and server identity matching, then
apply and read back the runtime identity before activating the new client. A
powered-off checkpoint must be current and correlated to the exact operation,
Device incarnation, and fence. A stale lease or an unaccounted server blocks
activation. Reusing the same MAC still requires proof that boot authority ended.
Changing from physical NIC MAC to bond MAC requires explicit sequential identity
transfer; a successful reservation write alone cannot prove it.

### 3. Extend scoped DHCP reconciliation and evidence

Reconcile only the admitted subnet/scope and owned reservation entries. Preserve
neighbor reservations, pools, options, and unrelated subnets, including concurrent
network-owner changes. Detect conflicts rather than replacing a whole server
configuration from a stale snapshot. Canonical desired revisions must include
scope, operational identity, address, relevant DHCP options, and ownership.

Kea acceptance is not served-state proof. Read back the applied owned entries and
verify neighboring configuration remains intact before publishing a report.
Retain server identity, restart generation, backend revision, desired digest,
operation identity, and freshness. Reapply and read back after a server restart;
an old report cannot satisfy a new gate. Every instance that served a boot
reservation must prove its withdrawal. An unavailable instance leaves the
operation unknown until exclusion or withdrawal is demonstrated.

Boot withdrawal must preserve the allocation-owned runtime reservation, even
when its address or MAC is shared sequentially. Runtime reservations and claims
survive operation completion and reboot. Prove a real client renewal at DHCP T1
after boot cleanup: retain the request/acknowledgment and lease evidence showing
the correct address, scope, identity, options, and server. Initial DHCP success
or a forced fresh lease does not substitute for renewal evidence.

### 4. Use one graph for v2 rendering and proof

Introduce the v2 renderer and proof format together. Both consume the exact
retained operational MAC graph and installation digest; neither independently
guesses bond MACs, interface names, VLAN placement, or DHCP client identifiers.
Render the installer and installed OS consistently while preserving their
distinct physical-boot and runtime phases. Bind proof to the renderer version,
Device and allocation identities, installation UID, operation fence, and digest.
Reject an old v1 proof where it cannot express the admitted graph.

Trusted bootstrap is a separate channel with authenticated artifact delivery
and narrowly scoped authorization. DHCP, PXE URLs, kernel command lines, public
boot files, and retained proof must not carry credentials or reusable secrets.
MAC matching and possession of an installation identifier are not authentication.
Do not place bootstrap credentials in a broadly served PXE payload to work around
an unavailable trusted delivery transport.

Separate operator SSH management access from the forced-command proof key. The
proof key authorizes only the bounded proof command, with no interactive shell,
forwarding, or general administration. Management keys follow their separately
approved access policy. Retain public-key identity and revocation evidence, never
private keys. Successful SSH connectivity alone does not establish installation
or network correctness.

### 5. Qualify effects and recovery on disposable hardware

Keep production transport refusal until effect boundaries enforce current
authority and all required transports exist. Missing trusted bootstrap, IPAM,
DHCP evidence, power, disk, or proof transport must fail preflight without boot,
power, DHCP, disk, or claim mutation. Validate prerequisites before acquiring
claims; after admission, unexpected transport loss enters retained recovery,
not an alternate unfenced path.

Record target disk identity and selection authority, image digest, write and
verification results, and evidence that the subsequent disk boot used the new
installation. A receipt or a running installer in RAM cannot prove disk boot.
Retain the old disk only under an explicit disk policy and protect it from writes.
It is recovery material, not automatic rollback: old credentials, leases,
network identity, and allocation authority may no longer be valid. Booting it
requires a separately admitted recovery decision and predecessor fencing.

Advance from graph and resolver fixtures to scoped DHCP integration, then an
isolated disposable-host qualification. Keep observations and synthetic tests
distinct from actual hardware evidence. No staging or production activation is
authorized by this document.

## Acceptance matrix

All rows are future acceptance requirements, not assertions that tests exist or
have passed. Use synthetic identities and documentation address ranges in
fixtures and published evidence; keep private site data and secrets out of Git.

| Boundary | Required test and retained evidence | Failure behavior |
| --- | --- | --- |
| Intent and observations | Observation changes do not mutate topology; drift blocks eligibility; registration and field edits cause zero effects | Remain inert or report drift |
| Graph validation | Reject cycles, missing/duplicate members, invalid VLAN parents/tags, conflicting operational MACs, unsupported bond/MTU/RA combinations; accept the untagged bond plus one private VLAN | No allocation or rendering from invalid graph |
| Allocation and immutable digest | Pin logical interface and exact input revisions; mutate every material input and prove digest/admission changes; reordering canonical equivalents is stable; edits after admission cannot alter retained execution | Reject mutation or require new admission |
| Claims and retention | Exercise exact typed claim/UID ownership, retry idempotency, project deletion, release holds, and restart recovery; never free an uncertain address | Retain claims and capacity |
| Stale authority | Reject replaced-object UIDs, old fences, replayed proofs, stale Off evidence, and reports from a prior operation; restart workers and controllers at each transition | No stale effects; resume only retained authority |
| Same-address transition | Demonstrate old client/executor exclusion, all-server boot withdrawal, lease handling, and runtime identity readback without a free-pool gap or two active clients | Hold transition; do not activate runtime |
| Scoped Kea | Apply and remove owned entries while neighbors change; read back scopes/options and neighbor preservation; restart server and synchronizer; lose one serving instance | No false served/withdrawn report |
| Real DHCP lifecycle | Capture initial exchange, T1 renewal after boot cleanup, lease continuity and correct options, then disk reboot with runtime DHCP and no boot admission | Installation stays unqualified |
| Renderer and proof | v2 renderer and verifier use the same graph/digest; physical NIC, bond, and VLAN MAC/client identifiers agree; malformed, stale, and v1-inadequate proof fails | No readiness from mismatched proof |
| IPv6, routes, DNS | Verify intended RA/SLAAC/DHCPv6 behavior, IPv4 and IPv6 routes and route metrics, default gateways, DNS source/precedence and resolution before and after renewal/reboot | Report the missing network contract |
| Physical LACP and VLAN | Prove firmware boot on the selected NIC, supported switch fallback or firmware LACP, actual installer/runtime bond membership and negotiated state, tagged private traffic, and untagged traffic | No unsupported firmware workaround |
| Trusted delivery and SSH | Inspect PXE/DHCP artifacts and logs for secrets; reject unauthorized bootstrap; test forced proof key cannot shell/forward and management access is independently controlled | No delivery or proof authority leakage |
| Missing production transport | Remove each required transport in preflight and assert zero external mutations; simulate loss after admission and prove fenced recovery | Preserve production refusal or retained unknown outcome |
| Disk and recovery | Verify exact target/image, protect retained old disk, prove installed root disk boot and a later reboot; reject a RAM-only receipt and unadmitted old-disk rollback | No install success or automatic rollback |

Review each implementation increment against the matrix before enabling the next
effect boundary. Qualification must retain attributable, fresh evidence for the
exact hardware/firmware, switch behavior, OS renderer, and transport combination;
passing synthetic tests cannot qualify an untested combination.
