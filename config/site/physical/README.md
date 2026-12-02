# Physical site foundation — held, not an installation deployment

This standalone Kustomize root prepares the non-lab portion of a physical site.
It is **not ready to activate SRV3 at DFW3**. Nothing here enrolls a Device,
enables a manager route, advertises boot delivery, dispatches work, exposes a
boot endpoint outside the cluster, or supplies production authority. Both
Deployments have zero replicas. No live deployment is part of this change.

Do not include `../base`, `../services`, `../graph` or `../redfish`: those roots
include or depend on the local hypervisor, BMC emulator, synthetic enrollment,
console captures or report relay. Do not attach this root to the existing lab
Flux source. It reuses the established resource names and therefore requires a
dedicated, inspected member with no conflicting lab resources or ownership.

## Offline checks and exact output

### DFW3 observations, December 1, 2026

A read-only provider Device GET before 20:42:20 UTC returned SRV3 UID
`b52b4095-101c-4453-81e8-b7a08727220c`, generation 4, lifecycle Active, with
`spec.interfaces` absent. Observed BMC NICs therefore do not yet satisfy the v2
authority check against approved Device interface identity. The inventory owner
must approve and retain the boot interface; discovery must not copy observations
into spec merely to make admission pass.

The local infra checkout at `0c9e661bea3dcf93f5c6912610aa61b228791fc9` declares
`datum-fleet-boot-dfw3-ipv4` as `192.0.2.0/27` in
`apps/fleet-system/staging/boot-ipam/pool.yaml`, scoped to `us-central-1`.
Its Fleet reconciliation selects the synthetic-staging overlay. These are
configuration-file observations, not a live IPAM allocation or DHCP reachability
check. A DFW3 name does not establish the physical provisioning subnet, gateway,
DHCP owner, relay path or boot-server reachability. Do not reuse that pool for
SRV3 without network-owner approval and observed physical delivery evidence.

Neither initial inspection changed provider objects, infrastructure or hardware.
Subsequently, the operator explicitly authorized updating SRV3's Device spec.
Generation 5 contains the four retained host NIC observations under their Redfish
names, owned by `fleet-operator-srv3-interfaces`. A server-side dry-run rejected a
conflicting non-forcing NetBox write. This does not select the firmware PXE port,
establish the physical ETH-port mapping, approve a runtime network profile, or
qualify the boot subnet described above. No hardware effects accompanied that
inventory update.

### Render checks

From the repository root:

```sh
kustomize build config/site/physical
go test ./config/site/physical
git diff --check -- config/site/physical
```

These commands render or test only; none contacts Kubernetes. The image remains
the deliberately unresolved `${FLEET_SITE_IMAGE}` until a reviewed composition
provides a real `repository@sha256:<64 hex digits>` pin. A successful render is
**not** deployment validation or physical qualification. Do not substitute a
fabricated digest, the lab image, or a mutable tag to make the template runnable.

Delivery methods likewise remain the unresolved `${FLEET_SITE_DELIVERY_METHODS}`
environment substitution, matching the repository-wide inactive-boot contract.
A future reviewed dormant composition must supply `[]`; this root declares no
offers itself. Do not enable a method or scale replicas to satisfy rendering.

The root renders exactly 12 resources:

| Kind | Namespace | Name |
| --- | --- | --- |
| Namespace | — | `fleet-site` |
| Namespace | — | `fleet-coordination` |
| PersistentVolumeClaim | fleet-site | `fleet-site-state` |
| ServiceAccount | fleet-site | `fleet-site-boot` |
| ServiceAccount | fleet-site | `fleet-site-observer` |
| Role | fleet-coordination | `fleet-site-observer` |
| RoleBinding | fleet-coordination | `fleet-site-observer` |
| ConfigMap | fleet-site | `fleet-site-delivery` (environment-owned placeholder) |
| NetworkPolicy | fleet-site | `fleet-site-default-deny` |
| Service | fleet-site | `fleet-site-boot` (ClusterIP only) |
| Deployment | fleet-site | `fleet-site-boot` (stopped) |
| Deployment | fleet-site | `fleet-site-observer` (stopped) |

There is deliberately no RGD, HandoffDispatcher, worker Job, worker identity,
credential Secret, enrollment, DHCP server/feed, runtime enrollment server,
manager config, federation policy, StorageClass, or PV. Missing dispatch is a
hard hold, not a `dispatch: false` toggle that could accidentally be flipped.

## Ownership and durable storage

The eventual member infrastructure owner owns the namespaces, claim, service
identities and default-deny policy. Its services owner owns boot and observer.
Neither may be owned by a per-operation graph. Preserve the existing separation:
boot has no API token and mounts journal state read-only; observer alone reads
handoffs and writes their status, with no Secret or handoff-spec permissions.
The observer needs writable state to retain observations and acknowledge results.
Boot writes only its delivery-evidence subdirectory. TCP readiness would prove
only a listening boot process, not reachability or installation success.

The claim uses `storageClassName: ""` and binds only the externally provisioned
`fleet-site-state-physical` PV. It cannot silently pick the cluster's default
storage or the lab's local-path provisioner. Before activation the storage owner
must supply a correctly prebound filesystem PV with `Retain` reclaim policy,
at least 8 GiB, compatible RWO access, and node affinity/placement allowing all
services and future workers to share the same filesystem. RWO is not a mutex:
qualify filesystem flock, atomic rename and fsync behavior, including crash
recovery; preserve per-Device run locks. Do not use independent per-Pod copies.

Provision `journal/site` and `boot-evidence` privately on that filesystem with
UID/GID 65532, mode 0700, before any Pod starts. `site.OpenStore` rejects a
group/world-accessible root. Do not add `fsGroup`, a privileged initialization
container, an emptyDir journal, or recursive ownership changes over retained
evidence. Existing journal migration requires a separately reviewed recovery
procedure. The claim and namespaces are non-prunable; claim creation is
`IfNotPresent`. These annotations do not prevent manual deletion and cannot
enforce the external PV's reclaim policy. Verify backups, recovery, exclusive
site identity and no existing runnable Jobs/handoffs before routing. Never seed
fences, observations or results to make a newly empty journal look authoritative.

## Runtime incompatibilities and required patch boundary

The inspected binaries do not justify wiring a runnable physical dispatcher:

- `cmd/fleet-multiplane/site.go:redfishConfig` requires an absolute
  `FLEET_REDFISH_CONSOLE`; `internal/redfish/enrollment.go:ParseEnrollment`
  requires a console filename on every target. Legacy
  `internal/site/redfishwork/kinds.go:checkTarget`, `receipts` and
  `verifyBootstrap` rely on lab-style disk/console receipts. A dummy path or
  empty capture is not a physical adapter.
- `config/site/graph/rgd.yaml` derives image and readiness from a hypervisor;
  the Redfish overlay retains that reference and adds the emulator, console
  capture, static provider/enrollment and lab report route. Removing the emulator
  Deployment alone is insufficient.
- The [physical routing contract](../../../docs/operations/site-execution.md#routing-a-providers-physical-devices)
  requires observer `providerProject` and `deviceUID` from retained custody
  evidence, never copied from requests. It explicitly identifies the name-only
  lab observer as insufficient. Keep the observer stopped until that physical
  identity path and its bootstrap/recovery procedure are implemented and tested.
- Runtime-v2 libraries being developed elsewhere in this checkout are not
  evidence of command wiring or deployable authority. The existing
  `cmd/fleet-multiplane/runtime.go` policy is a separately validated contract;
  do not invent flags, policy fields, or a callback that always approves sources.
  The runtime owner confirms that no fully authenticated v2 transport is
  registered in this increment. Its v2 receipt/proof adapter is console-independent,
  but console removal is only valid for a future fully preflighted versioned
  executor; retain console requirements for legacy kinds. Reciprocal exclusive
  Manager/System media discovery does not qualify BMC TLS or enable RMedia.

The runtime owner must connect authenticated runtime installation and private
media delivery to current custody and real source checks, without requiring or
fabricating console receipts. Unsupported legacy installation/commissioning/
wipe paths must remain refused. The physical observer must retain and validate
provider/Device lifetime and assignment digest across restart, stale handoffs
and conflicting identities. Tests must prove refusal when any authority is
missing, changed or expired. These changes belong outside this directory and
are not supplied by these manifests.

After those patches, add a separate reviewed physical graph, reusing the
existing one-Job-per-assignment contract, not the lab overlay. It must reference
the external claim, physical boot/observer and independently pinned worker
policy, with no hypervisor/BMC-emulator dependency. Default dispatch off. Each
Job gets its own ServiceAccount and `get` only for its exact handoff/payload;
credential access is `get` only for the Device-derived Secret name. No wildcard
or list/watch Secret access. Preserve assignment revalidation, deadline,
`podReplacementPolicy: Failed`, exit-65 refusal, per-Device locking and the
observer as sole status writer. Add scoped kro permissions and admission
policies for this actual physical shape before any dispatcher instance. Do not
copy lab reconcilers/RBAC wholesale or give workers hub credentials.

## Activation evidence required (all remain external prerequisites)

1. **Explicit enrollment and authority:** identify the exact provider project,
   Device namespace/name/UID for SRV3, real BMC endpoint and TLS public-key pin,
   System ID/UUID, permanent boot NIC MAC, disk identity/capacity and firmware.
   Approve only that target, never infer targets from every registered machine.
   Establish real placement through Rack/Facility/Site membership. The manager's
   placement route covers registered Devices in its configured namespace, not
   this directory's allowlist; constrain that authority separately before
   enabling it. No operation or capacity publication follows from enrollment.
2. **Member identity and control planes:** identify the actual selected Karmada
   cell, member-cluster identity and provider authority; do not use `DFW3` as a
   guessed API name. Supply `fleet-site-physical-settings` with `cell` and
   `bootOrigin` only after verification. Install the existing coordination APIs
   on hub/member, exclusive coordinator ownership, status interpreter and exact
   member placement policy. Configure the manager physical route and its three
   separate Milo client identities through its existing contract, not synthetic
   staging. Observe a real reflected fence report carrying retained identity
   before admitting a new operation; no manual status writes.
3. **Images and credentials:** approve a digest-pinned physical-capable site
   image for all roles, with the exact manifest-verified boot artifacts at
   `/opt/fleet-local/artifacts`. Verify UID 65532/read-only-root execution and
   registry pulls, providing a scoped pull Secret if needed. Provision per-Device
   BMC credentials privately, bound to the provider/Device and verified TLS pin;
   credentials and private keys never belong in Git or a rendered attachment.
   Use separate identities for source reads, media, DHCP and proof verification.
4. **Real boot/DHCP reachability:** `bootOrigin` must satisfy the implemented
   literal `http://IPv4:port` parser and be reachable from SRV3's actual firmware
   network. The ClusterIP here does not establish that path. Network owners must
   approve routing, delivery, DHCP/IPAM reservations, synchronizer instance
   identity, withdrawal evidence and default-deny exceptions. This root runs no
   DHCP server, opens no host network, and changes no switch, relay or routing
   state. Do not reuse lab bridge addresses. CNI policy enforcement is required;
   narrowly permit real boot clients and observer-to-member API egress only
   after the paths and source addresses are known.
5. **Private media and source authority:** real managed-image/rootfs provenance,
   digests, permitted source use, current provider custody, Device generation,
   operation UID/fence, installation incarnation and owned runtime network
   evidence must be checked by the runtime adapter at every relevant boundary.
   Supply authorized read-only provider/network clients and private signer,
   receipt persistence and HTTPS enrollment/media trust under the actual wired
   contract. Authenticate/expire installer delivery and proof; prove rootfs and
   installer reachability without a lab relay. A public kernel/initrd endpoint
   must not bypass protected runtime media. Virtual media, if later chosen,
   additionally needs the separate worker media identity and pinned service
   trust; no virtual-media offer is made here.
6. **Review and qualification:** complete the pending runtime/observer/graph
   work, missing API/storage setup and per-role network policy; validate rendered
   manifests against the target cluster schema and admission policies without
   effects. Prove enrollment denial for another Device, wrong member, stale
   custody/source input, foreign credentials, expired delivery, restart and
   uncertain outcomes. A fresh explicit authorization is needed for the actual
   SRV3 installation. Only then can a separately reviewed change publish a real
   delivery offer, scale services or enable dispatch. Zero replicas and no
   dispatcher remain the checked-in state.

See also the [design](../../../docs/architecture/design.md),
[site execution](../../../docs/operations/site-execution.md), and
[runtime handoff](../../../docs/development/runtime-handoff.md) contracts.
