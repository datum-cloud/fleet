# Site execution

The [multi-plane acceptance](multiplane.md) runs each selected cell's work in
one long-lived site process, as a site of
[Device custody](../development/device-custody.md). The cell's Flux owns the
site's one Deployment. The site process reads the handoffs Karmada delivers
to its cell, runs each assignment itself, and reports what it holds on the
handoff's status.

This is an **implemented local acceptance composition**, not a production
deployment. The [PXE installation proposal](../enhancements/pxe-installation/README.md#location-execution)
still defines the target contract. The site for physical servers is
described in [hardware site](hardware-site.md).

## Versions

| Component | Pin | Why |
| --- | --- | --- |
| Kubernetes | kind node v1.35.0 (digest-pinned in `topology.sh`) | The local cell cluster |
| Site image | Built per run from `hack/local-vm/Containerfile` target `site`; the binary comes from a named build context that holds only the checksum-verified `fleet-multiplane`. Pushed to the run registry and referenced by digest in the source. | One image for the site process and the guest runtime |

See [Flux-reconciled local environment](gitops.md) for the installation path.

## Topology on the selected cell

```text
cell Flux (one source revision, scoped identity per layer)
   fleet-site-base      namespace, the site's ServiceAccount, Role and RoleBinding
   fleet-site-services  Deployment fleet-site, Service fleet-site-boot,
                        ConfigMap fleet-site-delivery

Karmada --delivers--> MachineAllocationHandoff (fleet-coordination)
                          |  read, and status written, only by the site
                          v
Pod fleet-site
   site     the site process: in-memory site store, every kind's worker,
            the boot service, fence and result reports
   libvirt  hypervisor and provisioning bridge (the only privileged container)
   guest firmware --DHCP/iPXE--> Service fleet-site-boot --> site container
```

| Resource | Owner | Privileges | Role |
| --- | --- | --- | --- |
| `fleet-site` namespace and ServiceAccount; Role and RoleBinding `fleet-site` in `fleet-coordination` | Flux `fleet-site-base` | get, list and watch handoffs; write handoff status; get a payload by name | The site is the only cell identity that reads handoffs and writes their status |
| `fleet-site` Deployment (`Recreate`, one replica) | Flux `fleet-site-services` | `site`: uid 0, all capabilities dropped, read-only root filesystem, the only container with the API token. `libvirt`: privileged | Runs every assignment for the cell |
| `fleet-site-boot` Service | Flux `fleet-site-services` | none | Fixed ClusterIP, so the boot origin survives the Service being recreated |
| `fleet-site-delivery` ConfigMap | Flux `fleet-site-services` | none | The site's boot delivery declaration, and the `dispatch` switch |

The Redfish lab overlay adds the emulated BMC and its report relay to the
same Pod, and the synced DHCP overlay adds Kea and its synchronizer. See the
[Redfish lab](redfish-lab.md) and the [boot network](boot-network.md).

### Volumes

The site claims no PersistentVolume. Every volume in the Pod is an
`emptyDir`, a ConfigMap, a Secret or the projected ServiceAccount token.
Guest disks, boot evidence, the libvirt socket and console logs live in
`emptyDir` volumes and last as long as the Pod.

### Dispatch

The site reads the mounted `dispatch` key of `fleet-site-delivery` on every
pass. While it is not `true` the site still reports fences and its delivery
declaration, but starts no assignment. The acceptance uses this to show a
handoff was delivered before any effect could start. Changing the key does
not restart the Pod; the change takes effect once the kubelet refreshes the
mounted file.

### Routing a provider's physical Devices

`fleet-manager --physical-site-config=/etc/fleet/routes/physical.yaml` attaches one
Karmada member to the provider custody coordinator. The file is read at startup;
the route is off by default. Example (invented identifiers, no credentials):

```yaml
providerProject: provider-example
deviceNamespace: inventory
cell: cell-example
hubKubeconfig: /credentials/hub/config
coordinatorCertDir: /credentials/coordinator
releaseCertDir: /credentials/release
projectorCertDir: /credentials/projector
site: site-example
```

A registered Device in this provider namespace is managed without a second enrollment.
`site` names the inventory Site whose `spec.facilityRefs` map placement to this
member. Reported placement, when present, must resolve to the same facility
as the claim; rack placement resolves through the current Rack. Missing objects, disagreeing rack/facility,
multiple Site memberships, and stale or absent member observations do not open
a route. Mount the hub kubeconfig privately and the three separate
Milo client certificate directories (`tls.crt`, `tls.key`). The manager's Milo
project credential identifies the provider. Keep the normal discovery and
leader-lease flags. The provider project lifetime is checked before each pass.
This enables custody and capacity projection, not customer allocation or
fixture discovery. With synthetic staging enabled, use the same provider,
Device namespace and certificate paths: one coordinator serves both transports.
Explicit synthetic fixtures never use the physical transport. Registration and
reimport do not request work or commission capacity. On first observing a
confirmed route, the coordinator excludes all existing operation UIDs for the
Device. Only a subsequent authorized operation can retain that route and its
new custody fence. An observed route loss, relevant inventory generation or
lifetime change, or coordinator restart closes that admission window. This includes
the claimed rack even if the Device reports just its facility or a different rack.
Old
assignments are not released; already-dispatched work is not cancelled and
unproven outcomes follow normal custody deadlines and recovery.

Every physical fence read, including admission and delivery rechecks, closes
the current window on missing, unreadable, invalid or regressing evidence.
After a power deadline, a newly authorized `DeviceRecovery` with `Settle`
must name the power hold and cite a settled state from fresh discovery.
It sends only a higher fence; custody waits for the member to confirm older
workers have stopped. Settlement records the observed state, not success of
the original power request, and never repeats its hardware action.

Physical results must carry the originating worker's digest of the full
assignment, including the custody UID, operation UID and route token. The
member may not relabel a stored result for another handoff. Custody checks
the digest against the active admission on each conditional write attempt;
a reused name and fence, or an older result without the digest, cannot count.

The coordinator must be the only writer of the member's handoffs and
payloads in `fleet-coordination`. Install the
[coordination CRDs](../../config/multiplane/coordination) on the hub and
member, the [management role and status interpreter](../../config/multiplane/karmada-api)
on the hub, and a [member placement policy](../../config/multiplane/karmada-members/members.yaml)
selecting only `cell`. The lab overlays under `config/site` and their
emulator targets are not a physical deployment. The site needs no hub
access. This path has not been qualified on physical hardware.

## Authority and failure contract

- **Exact assignment before effect.** The site takes only assignments for
  its own cell whose name is derived from the assignment. The site framework
  checks the inputs against the admitted digest, the enrollment against the
  snapshot, the fence against the Device's stored fence, and, for Redfish,
  the Device's credential and TLS pin. Any failed check sends nothing.
- **One worker per Device.** The site holds a run lock per Device. A newer
  assignment raises the fence and the older worker stops at its next step. A
  handoff that is redelivered while its assignment runs starts nothing.
- **The site reports only what it holds.** Each pass it publishes the
  Device's fences, its delivery declaration and the stored result of the
  assignment. The coordinator accepts only this cell's observation of exactly
  the assignment the handoff carries, by digest and fence, and then labels
  the handoff answered. The site forgets a result once its handoff is
  answered.
- **A finished process is not readiness.** During the acceptance's hub
  partition the site has finished the install while the public Machine stays
  not Ready, until the result is reflected and custody accepts it.
- **Rejected deliveries have no effect.** The acceptance delivers an
  assignment naming another cell and one below the Device's stored fence.
  The site starts neither, leaves its store unchanged and writes no result.

## Restart

The site store lives in the site process's memory. A restarted site has no
fences, journal or results. An assignment the coordinator still delivers,
and has not marked answered, then runs again from its first step. Replacing
the Pod also stops every guest and discards its disk, boot evidence and
console log.

Nothing recovers work that was in flight. There is no journal to resume
from, no record of which steps reached the hardware, and no protection
against a step running twice across a restart. At an assignment's deadline
the site stores an unknown or failed result, and custody handles it as it
does any missed deadline.

## Secrets

The site container holds the only API token in the Pod. In local VM mode
the site reads no Secret. In Redfish mode it reads each Device's BMC
credential by name from `fleet-site-credentials`, and its own media service
identity from `fleet-site-worker-identity`. Boot tokens and seeds stay in
the site store; the lab's read-only `fleet-multiplane store` view leaves
them out.
