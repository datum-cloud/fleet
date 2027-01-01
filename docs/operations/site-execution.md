# Site execution

The [multi-plane acceptance](multiplane.md) runs each selected cell's work in
one long-lived site process, as a site of
[Device custody](../development/device-custody.md). The cell's Flux owns the
site's one Deployment. The site process watches the handoffs Karmada
delivers to its cell, runs each assignment itself, and writes its reports
to the handoff's status.

This is an **implemented local acceptance composition**, not a production
deployment. The [PXE installation proposal](../enhancements/pxe-installation/README.md#location-execution)
still defines the target contract. A cell of physical servers runs the same
site process in hardware mode; see
[hardware cell deployment](#hardware-cell-deployment).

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
| Role and RoleBinding `fleet-site-leader-election` in `fleet-site` | Flux `fleet-site-base` | create a Lease; get and update only the Lease `fleet-site.fleet.datumapis.com`; create and patch Events | One site process at a time runs the cell's assignments |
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

### The site process

The site process (`fleet-multiplane site`) is a controller manager with one
controller, for the cell's handoffs.

- **Watch, not poll.** An informer watches the handoffs in
  `fleet-coordination` that carry this cell's label. The site caches no
  other cell's handoffs and no payloads.
- **What starts a reconcile.** A handoff is reconciled when it is delivered,
  when its labels change (the coordinator answered it), when it starts being
  deleted, when its worker stores its fence and when it stops, and when
  another writer changes or clears the observation the site wrote. Every
  handoff is reconciled when the
  mounted `fleet-site-delivery` files change. A status write changes none of
  these, so the site's own reports do not wake it.
- **What a reconcile does.** It reads the handoff from the cache. For a
  delivered assignment with no worker and no stored result it starts the
  worker, in the site process. It then writes the Device's fence and the
  stored result to the handoff's status, only if they differ from what the
  status already holds. The write carries the resourceVersion it read. On a
  conflict the site reads the handoff from the API server and decides again.
  A result that the status already holds for the assignment stands, as
  custody keeps the first. A second site process does not write its own
  result over it.
- **Holds.** A worker that stops trying an effect until something changes,
  as when a firmware setting did not apply, writes a hold to the Device's
  report handoff status, `status.observation.holds`, read back from the API
  server, so it outlives the site process. A report reconcile keeps it. See
  [Preparing the firmware](https-install.md#preparing-the-firmware).
- **Reports have no age limit.** The site writes a fence report or a result
  when its contents change and never on a timer. The coordinator reads the
  last report written, however old, and does not compare its time with its
  own clock. It does not detect a site that stopped.
- **Waiting.** An assignment whose worker stopped without a result (for
  example its payload has not arrived) is reconciled again after 10
  seconds. So is one held by the dispatch switch, as a backstop to the file
  watch.
- **One active site.** The process holds the Lease
  `fleet-site.fleet.datumapis.com` in its own namespace before its
  controller runs, and releases it when it stops.
- **Shutdown.** On a termination signal the site drains. It starts no new
  worker except a stop, lets the workers that run finish, and writes each
  result to its handoff. It keeps its Lease and its listeners meanwhile. Once no worker is
  left it exits. After `--drain-timeout`, 30 minutes unless set, it cancels
  the workers still running, waits up to 150 seconds for each to return,
  and exits. A cancelled worker stores no result. See
  [Rollouts and restarts](#rollouts-and-restarts).
- **Probes and metrics.** `/healthz` and `/readyz` are served on port 8083
  and controller metrics on port 8082. The site is ready once its handoff
  cache has synced.

### Dispatch

The site watches the mounted `dispatch` key of `fleet-site-delivery`. While
it is not `true` the site still reports fences and its delivery declaration,
but starts no assignment. When the file changes the site reconciles every
handoff, so a held assignment starts. The acceptance uses this to
show a handoff was delivered before any effect could start. Changing the key
does not restart the Pod; the change takes effect once the kubelet refreshes
the mounted file.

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
```

A second physical site is a further cell, listed under `facilitySites`. It
serves the Devices whose DeviceClaim installs them in one of its facilities,
directly or through a rack in that facility. The first cell still serves every
other Device. Each facility site needs its own hub kubeconfig.

```yaml
facilitySites:
- cell: cell-b
  hubKubeconfig: /credentials/hub-b/config
  facilities: [facility-b]
```

With `facilitySites` set, the coordinator places every Device again on each
pass, so a Device registered later, or whose DeviceClaim is recreated with
another placement, reaches its site without a restart. It reads the
DeviceClaim's placement, its Rack and its Facility on every pass, and never the
Device's reported placement, which a manager may correct. A Device serves no
site until the first pass that places it. A Device whose DeviceClaim, Rack or
Facility does not exist, or that the routing would give to two sites, is
served by no site, and the pass reports an error naming it. A Device whose
placement cannot be read in a pass keeps the site it had, and the pass reports
the error. A cell or a facility named twice stops the manager at startup. BMC
recovery policies apply to the Devices of every cell.

A Device that cannot be placed does not stop payload cleanup. Each pass keeps
the payload of every active operation it delivered, including one for a
Device no site serves, and deletes the rest at every cell. While custody names
an operation active, its payload is kept even if the operation's object was
deleted, because the cell may still be running it. A pass that cannot
reconcile or deliver a Device deletes no payload. These gauges let operators
alert on these states:

| Metric | Meaning |
| --- | --- |
| `fleet_delivery_devices_unplaced{reason="Unroutable"}` | Devices whose DeviceClaim, Rack or Facility is missing, or that two sites claim. They stay unserved until the inventory is fixed. |
| `fleet_delivery_devices_unplaced{reason="Unreadable"}` | Devices whose placement could not be read in the last pass. |
| `fleet_delivery_payload_sweep_held` | 1 when the last pass deleted no payload, because it could not reconcile or deliver a Device. |
| `fleet_delivery_operations_waiting_for_site` | Operations that are `Pending` with reason `DeviceUnplaced`: installs, wipes, power changes and other work that starts once a cell serves the Device. An operation queued behind one of them on the same Device is not counted. |
| `fleet_delivery_step_reports_dropped_total` | Step reports the coordinator refused, by kind: for an operation no longer active, an older fence, another site, an unknown step, or older than the report it holds. A steady rise while an operation runs means its progress is not shown. See [wipe progress](../development/device-custody.md#wipe-progress). |
| `fleet_custody_step_entries_merged_total` | Entries the coordinator added to an operation's kept step record, by kind. See [install and burn-in progress](../development/device-custody.md#install-and-burn-in-progress). |
| `fleet_custody_drive_entries_dropped_total` | Drive erase entries the coordinator dropped from a wipe's report, by kind. A rise means some drive's erase is not shown. |
| `fleet_delivery_oldest_waiting_for_site_timestamp_seconds` | Unix time since which the oldest of those could have been admitted, or 0 when none waits: its creation, or the end of the last operation on its Device if that is later. |

Both waiting gauges read 0 once the Devices are placed or the operations end,
when no `facilitySites` are set, and on a manager that does not lead. A manager
that restarts reports the same time again, because it comes from the API
objects. The time can include an earlier wait for something else, such as
discovery. If a Device cannot be reconciled in a pass, its last count stays. A
time is exported instead of an age, so the age still grows if passes fail. To
get the age in seconds across replicas:

```promql
time() - (max(fleet_delivery_oldest_waiting_for_site_timestamp_seconds) > 0)
```

A placed Device's operation stops waiting within a pass or two, so any wait that
lasts minutes needs attention. A staff operation ends `Expired` 5 minutes
after its creation, so alert sooner than that. When the count or the age grows:

1. Read `fleet_delivery_devices_unplaced`. `Unroutable` means the inventory or
   the routing is wrong. `Unreadable` means the manager cannot read
   DeviceClaims, Racks or Facilities: check its access to the provider
   project's API.
2. Read the manager's log. Each pass names every Device it could not place, and
   the DeviceClaim, Rack or Facility at fault.
3. For `Unroutable`, check that the Device's DeviceClaim exists and names a
   Facility, or a Rack that names one, and that the Facility exists. Then check
   that the Device and its facility are not routed to two cells in
   `facilitySites`.
4. If both reasons read 0 and the count does not fall, passes are failing
   before they place Devices. The manager's log has the error.

The operations start by themselves once the cause is fixed.

A cell can still hold results for a Device it no longer serves: the Device was
deleted, or its facility moved to another cell. The coordinator never records
such a result, unless the cell is the one that admitted the Device's active
operation. Once custody shows it is stale, the coordinator answers it at
the hub, so the cell stops reporting it, whether it is a final result or the
progress of a run. Until then it reports the result as outside the cell's
enrollment.

#### Moving a Device to another cell

A Device moves when its DeviceClaim names another facility, or when a facility
is listed under another cell. Nothing needs to be cleaned up on a hub, whether
the two cells share one or not, and a Device can move back.

- **An operation stays at the cell that admitted it.** Custody records that
  cell with the active operation. The coordinator delivers the operation and
  its stop only there, and accepts its result only from there. A management
  session keeps that cell's relay endpoint. The new cell
  gets its first operation once this one ended, at a higher fence. If the
  recorded cell is removed from the file, the operation is delivered nowhere
  and ends at its deadline.
- **An operation waits for a cell.** With `facilitySites` set, while no cell serves the Device, a new
  operation stays `Pending` with reason `DeviceUnplaced`. It is admitted once a
  cell serves the Device, or ends `Expired` as any other waiting operation.
- **Each cell has its own fence report.** The first cell of a hub to serve the
  Device keeps the report name that earlier versions use. A later cell of the
  same hub gets a report under a name of its own. A site process of an earlier
  version refuses that name, so upgrade the site before a Device moves to it.
  Until then it reports no delivery method for the Device.
- **The old cell's unfinished work is retired.** An assignment whose operation
  ended with no result from the cell is marked answered, so a restarted site
  process does not recover it on a server that another cell serves.

Two limits remain. The mark reaches the old cell only through its hub. A cell
that is cut off from its hub, or that already started a recovery, can still
finish that recovery, which takes minutes. Before you move a Device away from a
cell that is down, make sure that its site process cannot come back with access
to the BMC. A firmware setting held back at the old cell is not held back at
the new one.

Apply the DeviceCustody definition before the manager. An older definition drops
the recorded cell, and with `facilitySites` set the coordinator then delivers no
new operation. Each one ends at its deadline, and the pass reports an error that
names the Device.

The same applies to an operation that an earlier manager admitted, because the
Device may have moved since. One that a cell already received goes on there. Its
stop goes to every cell that holds it, but if the Device has moved, the result
is not recorded and the operation ends at its deadline. To avoid this, let every
running operation end before you move a Device or list a new facility site.

A manager rollback has the same cost. An earlier manager drops the recorded
cell from custody it writes, and records none for what it admits. After you
roll forward with `facilitySites` set, an operation admitted in between ends at
its deadline unless its cell already received it. Let running operations end
before you roll forward.

The file takes exactly these keys, and an unknown key stops the manager at
startup. The `site` and `commissioning` keys of earlier versions are removed,
so a deployed file that still carries either must drop it before the manager
is upgraded.

A manager started with a physical site config routes its Devices to the cell.
It refuses `--synthetic-staging` even when the provider and all credentials
match. Simulator enrollment belongs to a separate, synthetic-only manager.
A registered Device is managed without a second enrollment. Mount the
hub kubeconfig privately and the three separate Milo client certificate
directories (`tls.crt`, `tls.key`). The manager's Milo project credential
identifies the provider. Keep the normal discovery and leader-lease flags.
The provider project lifetime is checked before each pass. This enables
custody and capacity projection, not customer allocation or fixture
discovery. Synthetic fixtures never use the physical transport. Registration
and reimport do not request work or commission capacity.

For physical-only staging, add `--physical-catalog-publication` to the
manager's normal flags alongside `--physical-site-config`. The catalog source
is the provider project in that file. No simulator, token or enrollment is
needed. Do not set `--synthetic-staging`: the manager rejects that combination.
The publisher reconciles granted classes and profiles in engaged consumer
projects and reports delivery in provider offering/assignment status. Alone,
it does not install customer lifecycle handlers or the reservation reclaim
controller. Existing ownership markers are unchanged so switching modes does
not orphan published copies. A published class is **not** an admission or
readiness signal.

Add `--physical-customer-lifecycle` to serve consumer projects' Machines and
Installations on the physical site, and to run the reclaim controller. A
Machine binds only to capacity its project is granted. Capacity that sets
`spec.httpsInstall` (the boot interface name and the target disk serial) is
bound for installation; capacity without it is bound allocation-only. An
Installation for a bound Machine creates one `DeviceInstallation` on the
allocation's server through the [HTTPS install path](https-install.md), with
the image its publication record entitles the project to. The Installation
reports `Ready` only when that operation succeeded, which needs the installed
OS's first-boot report and the closed install window. Bootstrap data, network
interfaces and quota are not served on this path.

On this path the manager also serves a bound Machine's `spec.powerState`.
After each power projection it asks the allocator for the power the Machine
states, and the allocator creates a `DevicePowerOperation` only when one is
due, as [customer power](../development/device-custody.md#device-power-operations)
describes. An unset `powerState` leaves power unmanaged. The Machine's
`PowerRequestFulfilled` condition says whether its request is met, and if not,
[why](../development/device-custody.md#why-a-power-request-waits).

**Prerequisite:** set `refreshAfterPowerOperations: true` in BMC discovery's
[configuration](bmc-discovery.md#configuration) and bind its
[role](bmc-discovery.md#milo-access) before you serve `spec.powerState`. It is
off by default. Fleet applies a power setting only on a reading at most ten
minutes old, and with it off the scheduled reading comes from the hourly full
read. A changed setting can then wait up to an hour. With it on, discovery reads
the power of each allocated server every five minutes, or at the
`powerReadInterval` you set.

A Machine that sets
`spec.initialInstallationRef` is refused with `InitialInstallationUnsupported`:
create the Machine without it, then an Installation that names the Machine.
The simulator overlay does not serve power and still refuses `powerState: On`.

A server is bound only with a verified wipe, which its last release made. A
new server has none. `--physical-unverified-handoff` binds a server that nobody
has held yet without one and admits its installations; without the flag such a
bind is refused. A server with an earlier holder needs the wipe either way. The
refusal covers customers only: staff can still install on such a server once no
holder and no live allocation has it, with the flag on or off, because a staff
installation puts no customer on it. The staff installation is no wipe. Binding
the server to a customer for installation afterwards still needs a verified
one, made after the staff installation, and only a release makes one.
Only a listed lab root may turn the flag on, and a render check fails any other
root that does; see [unverified handoff](../../config/README.md#unverified-handoff).

The release of an installed server erases its drives only at a site that turns
[release wipes](#release-wipes) on. Elsewhere it stops at its cleaning gate and
the server stays held until staff resolve it.

An allocation bound without the flag records the wipe that cleaned its server
and the fence that wipe was admitted at. The allocator checks that record when
it binds, and custody does not take its word for it: before it admits an
installation, and again before it sends one to the site, the coordinator reads
the wipe the allocation names. The installation is refused unless that wipe
exists, succeeded for this Device incarnation at the recorded fence, has not
changed since it was admitted, ran under the allocation's cleaning policy with
the plan for the server's current drives, and left evidence for every one of
them. It is also refused when a later wipe of the same Device was admitted,
because someone held the server after the wipe the allocation names. While the
wipes cannot be read the installation waits and is not admitted.

For a single-server customer trial, the offering selector need not identify
one server: use a **reserved-only** offering and reserve only the intended
capacity for the trial project. The allocator checks both the selector and
the project reservation. Do not use an ordinary offering or change a shared
pool label to isolate the trial. Before granting anything, run the read-only
scope check against an empty trial project:

```sh
hack/check-install-trial-scope.sh "$PROVIDER_PROJECT" "$TRIAL_PROJECT" "$NAMESPACE" "$OFFERING" "$CAPACITY"
```

The script checks same-namespace `matchLabels` offerings and refuses selector
expressions it cannot evaluate. It prints the target capacity UID and resource
version; it does not reserve capacity or establish authority to write a disk.
Re-read scope and custody before allocation. Use UID/resource-version guards
on any reservation change. If the release policy is `Reclaim`, removing the
reservation is not harmless cleanup: it can release a bound machine.

Local regression check (no cluster credentials):
`go test ./cmd/fleet-manager ./internal/staging -run 'TestPhysical|TestCatalogPublicationStops'`.

An operation whose result does not arrive ends `Failed` at its custody
deadline, and custody raises the fence. The caller submits a new operation.

The coordinator must be the only writer of the member's handoffs and
payloads in `fleet-coordination`. Install the
[coordination CRDs](../../config/multiplane/coordination) on the hub and
member, the [management role and status interpreter](../../config/multiplane/karmada-api)
on the hub, and a [member placement policy](../../config/multiplane/karmada-members/members.yaml)
selecting only `cell`. On the member, deploy the
[hardware cell site](#hardware-cell-deployment). The other overlays under
`config/site` are the lab's and their emulator targets are not a physical
deployment. The site needs no hub access. This path has not been qualified
on physical hardware.

## Hardware cell deployment

`config/site/hardware` is the site of a physical cell: the namespace,
ServiceAccount and RBAC of [`config/site/identity`](../../config/site/identity),
and one Deployment `fleet-site` that runs `fleet-multiplane site` with
`FLEET_SITE_PROVIDER=hardware`. It reads each server's BMC over Redfish
and runs Device power operations there, on the target each admitted
snapshot names. When it is configured for it, it also runs a staff
[HTTPS OS install](https-install.md) on any such Device, and a staff
[HTTPS burn-in commissioning](https-burnin.md) over the same settings.
Otherwise it serves no network boot, installs nothing and commissions
nothing. It holds no per-Device configuration: no enrollment file, no SSH
key and no per-BMC route. See
[commissioning](#commissioning-at-a-hardware-cell).

The published kustomize bundle carries it at `./site/hardware`, with the site
image pinned to the bundle's own revision. Apply `./multiplane/coordination`
to the cell first: the site's Role lives in the `fleet-coordination`
namespace and its controller watches the handoff CRD.

The Deployment is one replica with strategy `Recreate`. The Pod runs as uid
and gid 65532, the user the image is built for, with a read-only root
filesystem, no capabilities, no privilege escalation and the runtime's
default seccomp profile. It claims no PersistentVolume and has no scratch
volume: the site process writes no file. Probes are on port 8083 and metrics
on port 8082, as [the site process](#the-site-process) describes.

### What the environment supplies

The bundle holds nothing that names hardware or holds a secret. The
environment creates these in `fleet-site` and keeps their contents out of
Git. The Pod does not start until the two required objects exist.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-site-delivery` | `methods` | The delivery declaration. A hardware site offers none, `[]`, unless it runs the HTTPS install: `[{"method":"NetworkBoot"}]` |
| | `dispatch` | `true` for the site to start delivered assignments; see [dispatch](#dispatch) |
| Secret `fleet-site-bmc` | `<namespace>_<device>.username`, `<namespace>_<device>.password`, `<namespace>_<device>.tlsPublicKeySHA256` | Each Device's BMC credential and the key an operator approved; see [credential names](#credential-names) |
| ConfigMap `fleet-site-bmc-proxy`, optional | `url` | One [proxy](#reaching-bmcs) for every BMC connection |
| ConfigMap `fleet-site-bmc-networks` | `networks` | The [BMC management networks](#bmc-management-networks). The Pod starts without it, but refuses every BMC assignment |

A new server needs one thing at the site, to be powered or installed: its
three keys in `fleet-site-bmc`. Its BMC endpoint, Redfish System and system
UUID come from the Device, and the BMC key from discovery, through the
[admitted snapshot](#the-snapshot-target).

The HTTPS install adds three optional objects, which the Pod starts without:

- the ConfigMap `fleet-site-https-boot`, the install's settings only;
- the ConfigMap `fleet-site-https-boot-root`, the boot root and, optionally,
  the roots of earlier builds;
- the Secret `fleet-site-https-boot-token`.

[HTTPS OS install](https-install.md#configuring-a-site) lists their keys.

The environment also patches the `--cell` argument, which the bundle ships
as `replace-with-karmada-member`, to the cell's Karmada member name. It is
also the site's name.

The Secrets are mounted with mode `0400`. The Pod's `fsGroup` gives the
files to gid 65532 and adds group read, so the site process reads them and
no other user in the container can. The site reads the proxy once, at
start; it reads the credentials on every use, so rotating the Secret, or
adding a server's credential, needs no restart. A changed proxy needs one,
and so does creating its ConfigMap after the Pod started.

### Removed configuration

Earlier builds took a per-Device enrollment file and an SSH key. Both are
gone, and a site started with either flag stops at startup and names the
flag, so a Deployment that was not updated cannot run unnoticed. When you
move a cell to this release, remove:

- the `--config-file` and `--ssh-key-file` arguments, and their volumes and
  mounts, from any Deployment the environment maintains itself;
- the ConfigMap `fleet-site-enrollment`;
- the Secret `fleet-site-ssh`, and the site's public key from every server's
  `root` account.

Upgrade an environment-maintained Deployment in this order:

1. Wait until no `RunningHostSSH` commissioning is in flight at the cell.
   One caught mid-run by the upgrade ends `Failed` with reason
   `BurnInMethodRemoved`, and the server then needs a new passing
   commissioning before it is `Prepared` again.
2. Remove the two arguments, their volumes and their mounts from the
   manifest. An earlier build of this integration branch starts without
   them and serves every Device on its snapshot target. It loses the
   enrolled gateway routes and commissions no running host.
3. Move the image to this release.

The other order does not work: the new image started from the old manifest
exits and names the flag. These steps concern only builds of this
integration branch from before this change. `main` never had the enrollment
or the flags.

A BMC that was reached through an enrolled `bmc.gateway` is now reached
through the site's one [proxy](#reaching-bmcs), or directly. Check that
route reaches every such BMC before you upgrade.

### The snapshot target

The site runs every operation on the target the admitted snapshot names:

| Target fact | Where the snapshot takes it from |
| --- | --- |
| BMC endpoint | `spec.bmc.endpoint` of the Device |
| System UUID | `spec.identity.systemUUID` of the Device |
| Redfish System ID | The system discovery read with that UUID, `status.discovery.inventory.systems[].id` |
| BMC TLS key | `status.discovery.tls.publicKeySHA256` |

The site refuses the operation, before it reads a credential or opens a
connection, when the snapshot lacks any of the four. It names the missing
one. It never connects to a BMC whose key discovery did not record. The
operator-approved key in `fleet-site-bmc` must still equal the recorded
key, and the BMC must present it.

A credential is sent only over a connection to the BMC that holds the
approved key.

### Credential names

The site looks for a Device's three files as
`<namespace>_<device>.<key>` first. That name belongs to one Device: a
namespace and a Device name hold no underscore. If none of the three exists
it reads `<device>.<key>`, the older name. If any namespaced file exists the
older name is not read, so an incomplete namespaced entry is a missing
credential.

**The older name is deprecated, and a later release stops reading it.** Move
every site to the namespaced names before that release. Until then the site
logs a warning when it uses the older name for a Device: `BMC credential files
are named without the Device's namespace`, with the Device and the prefix its
files need. It logs this once for each Device until the site restarts, and
never logs a value.

**Hazard: the older name is shared by every Device of that name.** The site
cannot see the Devices of other namespaces, so it does not detect two
Devices that share a name. What stands between one Device's credential and
another Device's BMC is the key comparison: the site refuses, before it opens a connection,
when the approved key in the credential differs from the key discovery
recorded for the Device being served. That protects only when the two BMCs
hold different TLS keys. Two BMCs that share one key, as BMCs shipped with
a common factory certificate do, are not told apart, and the username and
password of one would be sent to the other. Use the namespaced names
wherever two namespaces could hold a Device of the same name, and give each
BMC its own key.

**Move a site to the namespaced names** in these steps. **The site uses the
new keys as soon as they reach its Pod**, not when you remove the old ones. A missing
key, a mistyped suffix or a wrong value then cuts the site off from that BMC,
although the old keys are still there. So move one Device at a time, while no
operation runs on it, and run step 3 right after step 2. **To undo step 2,
delete all of the Device's new keys.** The site then reads the older name
again.

1. List the keys without a prefix. This prints key names and no values:

   ```sh
   kubectl --context "<cell-context>" -n fleet-site get secret fleet-site-bmc -o json |
     jq -r '.data | keys[] | select(contains("_") | not)'
   ```

2. For each `<device>` listed, add its three values again as
   `<namespace>_<device>.username`, `.password` and `.tlsPublicKeySHA256`,
   where the environment keeps the Secret's source. Add the three in one
   change: once one of them exists, the site no longer reads the older name.
   If Devices in two namespaces have that name, find out which BMC the
   credential belongs to first, and give each Device its own three keys.
3. Before you remove any key, check that each Device whose name is listed has
   all three keys under its own namespace. This compares the Secret with the
   Devices themselves, so it finds a mistyped namespace:

   ```sh
   kubectl --context "<provider-project-context>" get devices.fleet.datumapis.com -A -o json |
     jq '[.items[].metadata | {namespace, name}]' > devices.json
   kubectl --context "<cell-context>" -n fleet-site get secret fleet-site-bmc -o json |
     jq -r --slurpfile devices devices.json '
       ["username", "password", "tlsPublicKeySHA256"] as $wanted
       | (.data | keys) as $keys
       | ([$keys[] | select(contains("_") | not) | sub("\\.[^.]*$"; "")] | unique[]) as $name
       | [$devices[0][] | select(.name == $name) | "\(.namespace)_\(.name)"] as $prefixes
       | if $prefixes == [] then "\($name): no Device has this name"
         else $prefixes[] as $prefix | $wanted[] | "\($prefix).\(.)"
           | select(. as $key | $keys | index($key) | not) | "missing: \(.)" end'
   ```

   It prints nothing when every key is there. It also prints nothing on
   standard output when `kubectl` fails, so an error means that the check did
   not run. It checks the names of the keys and not their values. Until you
   have moved every Device, it also lists the ones that are left. Correct each
   `missing` line of a Device you moved, or undo step 2 for it, unless another
   cell serves that Device. A name that no Device has is a leftover, or a
   mistyped Device name: find out which before you remove it.

   Then check that the site still reaches the BMC. The kubelet updates the
   mounted files a minute or two after the Secret changes, and until then the
   site still uses the old ones. Wait for that before you check, or the check
   proves nothing about the new keys.
4. Remove the keys without a prefix, and run step 1 again. It must print
   nothing. The site reads the keys on every use, so it needs no restart.

### Reaching BMCs

A cell with no route of its own to the BMC network sets one proxy for every
BMC connection: key `url` of the ConfigMap `fleet-site-bmc-proxy`, which the
Deployment passes as `FLEET_BMC_PROXY`. It is `http://host:port`, a proxy the
site asks to `CONNECT`, or `socks5://host:port`. It names no Device. The site
gives the proxy no credential and sends it only the BMC's `IPv4:port`. The
proxy carries bytes: TLS runs end to end with the BMC, and the site accepts
only the key an operator approved, so a proxy that connects to the wrong
server is refused before any credential is sent. If the proxy is down or
refuses the tunnel the request fails, and the site does not dial the BMC
directly. A value in any other form stops the site at start. A proxy that
needs authentication is not supported: a URL with a username is refused at
start, and a proxy that answers `407` is treated as unavailable. A request
that is cancelled or runs out of time while the proxy is still answering the
`CONNECT` is abandoned at once.

The proxy and whatever network path it uses belong to the environment. This repository ships none. No proxy has run against a real
BMC network.

### BMC management networks

A hardware site connects only to a BMC endpoint inside the management
networks configured for it: key `networks` of the ConfigMap
`fleet-site-bmc-networks`, which the Deployment passes as
`FLEET_BMC_NETWORKS`. It is a comma-separated list of IPv4 networks in CIDR
form with their host bits zero, such as `192.0.2.0/24,198.51.100.0/25`. A
network that spans every address, `0.0.0.0/0`, or a value in any other form
stops the site at start.

The site checks the endpoint the admitted snapshot names before it reads the
Device's credential or opens any connection, and checks it whether or not a
[proxy](#reaching-bmcs) carries the connection. An endpoint outside the
networks is refused with `NotEnrolled`: `the BMC endpoint is outside this
site's management networks`. Without the ConfigMap the site still starts and
runs no BMC work: it refuses every assignment with `NotEnrolled`, `this site
has no BMC management networks configured, so it connects to no BMC`.

The check covers every operation that reaches a BMC, management sessions and
BMC resets included, and both protocols: Redfish and the
[IPMI reset](#ipmi-resets). A refused reset sends nothing over either.

The check keeps an inventory record from turning the site into a connection
source towards any host it can reach. List only the networks that hold BMCs.
Over Redfish, the site's credentials go only to the BMC whose key an operator
approved. IPMI has no such key, so for an IPMI reset the networks are what
limits which hosts the site logs in to.

[BMC discovery](bmc-discovery.md#bmc-management-networks) is a separate process
and does not read this setting. It has its own, `bmcNetworks`.

A Redfish lab site reads the same variable and applies it when set. Unset,
it reaches any endpoint, as the lab's emulated BMC needs no list.

### A management controller that stops answering

Some BMCs stop answering for the System after a host boot while the rest of
the Redfish service keeps working: the System answers HTTP 5xx for hours, and
the service root and the `Managers` collection still answer. A reset of the
BMC's manager recovers it within minutes and leaves the host running.

**Detection.** When the site cannot read the System because it answers 5xx,
it reads the service root and the one Manager. If they answer, the operation
fails with reason `BMCSystemUnanswered` and says so, instead of
`BMCUnavailable`. When a running operation fails and the System then answers
5xx while the Manager answers, the result's message says the same, beside the
operation's own reason. When the Manager answers but the site cannot show that
it serves this server alone, or the Manager describes no reset the site can
send, the reason is still `BMCSystemUnanswered` and the message says which. The
site's log line for the failed operation carries the error of each read.

**Recovery.** It is off by default. A site sets `FLEET_BMC_CONTROLLER_RESET`
to `Enabled`, from key `mode` of the optional ConfigMap
`fleet-site-bmc-controller-reset`; any value other than `Enabled` or
`Disabled` stops the site at start. With it enabled, the site resets the
manager before an operation starts, then runs the operation once the System
answers. An operator recovers a controller by submitting the operation again.
The site sends one `Manager.Reset`, `GracefulRestart` if the Manager
advertises it and `ForceRestart` otherwise, only when all of these hold:

- no site process began the operation: a resumed, recovered or stopping
  operation never resets the BMC;
- the service has exactly one Manager, of type `BMC`, serving the enrolled
  System alone, and it advertises one of the two reset types. Some BMCs leave
  `ManagerForServers` out of the Manager; the site then requires the enrolled
  System to be the only member of the `Systems` collection;
- the Manager's virtual media shows nothing inserted, and the update service
  and task service, where the service root lists them, show nothing running.
  One that cannot be read counts as busy;
- the operation's deadline leaves twice the recovery wait;
- the site has reset this Device's BMC fewer than 2 times in the last 24
  hours, and not in the last hour.

The site then waits up to 5 minutes for the System to answer. A recovered
operation succeeds or fails on its own, and its result's message says the
site reset the BMC, with which reset type and how long the System took to
answer. A BMC that refuses the reset, or whose System still does not answer,
fails the operation with `BMCSystemUnanswered` and a message that names what
a person must do. Once the limit is reached, the message says the site gives
up and the BMC needs a reset out of band. The site logs every reset it sends.

The count of resets lives in the site process's memory, so a restarted site
may reset a BMC again sooner. Fleet does not reset a BMC whose service root
or Manager does not answer, nor one that answers 401: those faults need a
person or an [IPMI reset](#ipmi-resets).

**A reset staff order.** Staff restart a BMC with a `DeviceBMCReset`, whether
it is hung or answers. It needs no site setting, and the limits above do not
count it. It is refused while another operation runs on the server. A release
wipe that a restarted site took over ends
[about two hours](../development/device-custody.md#a-silent-bmc-after-a-restart)
after its BMC stopped answering the site, and staff can order the reset then.
Fleet can also order one by itself for a hung BMC. See [BMC resets](../development/device-custody.md#bmc-resets).

### How often Fleet reads the System

One AMI MegaRAC build stops serving the System page after about 780 reads
since the BMC last restarted, and then [stops answering](#a-management-controller-that-stops-answering)
for it. Reads that ask for fewer fields count in full. Each operation
therefore has a budget of System reads, and a test that runs it against a fake
BMC at the production intervals, on a simulated clock, fails when it reads
more. These are the counts those tests measure. They have not been counted on
hardware.

| Operation | System reads | Share of 780 | Budget |
| --- | --- | --- | --- |
| Install of 21 minutes | 71 | 9% | 78 |
| First install, which also turns on the firmware's HTTP boot setting, of 25 minutes | 95 | 12% | 105 |
| First install whose setting never applies | 46 | 6% | 50 |
| First install whose BIOS or boot certificate page always fails while the setting applies | 46 | 6% | 50 |
| First install whose System page always fails while the setting applies | 44 | 6% | 50 |
| Wipe of 16 minutes | 68 | 9% | 78 |
| Release wipe of 16 TiB, 94 hours in all | 43 | 6% | 48 |
| Release wipe whose System page always fails after the erase | 69 | 9% | 78 |
| Burn-in of 30 minutes, 35 in all | 107 | 14% | 117 |
| `On`, `ForceOff` or `ForceRestart` that takes about 5 seconds | 6 | 1% | 8 |
| `PowerCycle` that takes 11 seconds | 9 | 1% | 11 |
| `GracefulRestart` that takes 25 seconds | 16 | 2% | 18 |
| `On` or `ForceOff` that never shows, or a restart that stays off | 34 | 4% | 36 |
| `ForceRestart` or `PowerCycle` that never shows | 94 | 12% | 96 |
| `GracefulRestart` that never shows | 304 | 39% | 306 |
| BMC reset that restarts the BMC, counted in all | 2 | Under 1% | 3 |
| BMC reset that the BMC ignores | 61 | 8% | 65 |
| BMC session: opening it and one read | 2 | Under 1% | 2 |
| BMC session: opening it and one boot or power command | 4 to 6 | 1% | 5 or 6 |
| BMC session: opening it and an `On` or `ForceOff` that never shows | 25 | 3% | 28 |
| BMC session: opening it and a restart that never shows | 49 | 6% | 52 |

A longer image or burn-in adds 2 reads a minute. A release wipe adds 2 a minute
only while the server boots, at most 20 minutes, and none while it erases
drives. A server that is slow to shut
down before an install adds 12 a minute, for at most 2 minutes. A BMC reset
that works starts the BMC's own count again.

While the firmware applies its HTTP boot setting, Fleet reads the BIOS, boot
option and certificate pages every 5 seconds and the System every 30, even
when one of those pages fails. A System read that fails is tried again after
5, 10 and 20 seconds, then every 30. So when the BMC restarts during that
wait, Fleet reads its new links within 30 seconds of its return, and the
server may run that much longer before Fleet powers it off.

How soon Fleet notices a change on the server:

| While Fleet waits for | The server powers off or on | The BMC reports another system |
| --- | --- | --- |
| An install, wipe or burn-in image | A power off fails the operation within 65 seconds: a read every 30, a 30-second grace and a poll | 30 seconds |
| The firmware to apply its HTTP boot setting | Not checked until the wait ends, at most 10 minutes. The power off that follows reads the power and the identity first | The same |
| `On` or `ForceOff`, or a restart already seen off | 2 seconds in the first 30 seconds, then 10 | The same |
| A restart not yet seen off | 2 seconds throughout | 2 seconds |
| The BMC to restart | Not checked | 10 seconds |

Between those waits, each step that changes the server reads it first.

Some reads stay frequent on purpose. A BMC that reports no reset time proves a
restart only by showing the server off for a moment, so that wait never slows
down, even in a `GracefulRestart` the operating system ignores. The wait after
a BMC reset proves an outage by three missed reads in a row, so it stays at 10
seconds.

Nothing limits what a customer's BMC session reads: each `GET` of the System
in the session reads the BMC once. The virtual media and network boot
installs of the [Redfish lab](redfish-lab.md) read the System every 2 seconds
throughout. Hardware sites do not run them.

### IPMI resets

Some BMC faults leave Redfish unable to take a reset. IPMI runs beside Redfish
on the BMC and can often still restart it. A site sends IPMI for one purpose,
the cold reset of a `DeviceBMCReset`.

It is off by default. A site sets `FLEET_BMC_IPMI_RESET` to `Enabled`, from key
`mode` of the optional ConfigMap `fleet-site-bmc-ipmi-reset`. Any value other
than `Enabled` or `Disabled` stops the site at start. Automatic IPMI resets
also need `ipmi: true` for the model: see
[BMC resets](../development/device-custody.md#bmc-resets).

**What it costs.** Read this before you enable it.

- IPMI has no certificate, so the site cannot check the BMC's approved key.
  The BMC must prove that it knows the Device's BMC password before the site
  sends the reset. Where several BMCs share one password, that does not prove
  which BMC answered.
- The IPMI login hands anyone who starts one a hash of the password, which they
  can try to crack offline. This is true of every BMC with IPMI on, whether or
  not Fleet uses it. Give each BMC its own long random password.
- IPMI takes a password of at most 20 bytes and a username of at most 16. The
  site refuses a longer one with `IPMIResetNotSent`.
- When Redfish answers nothing, or refuses every request, the site cannot see
  whether media, an update or a task is in use, and it sends the IPMI reset
  anyway. Fleet orders no automatic IPMI reset while the BMC [may still run an erase
  that Fleet started](../development/device-custody.md#resets-and-bmc-erases),
  but it does not know of anything else. A reset during a firmware update can
  break the BMC, so turn off automatic IPMI resets for a model before you
  update its firmware outside Fleet.

If the BMC answers nothing over Redfish, it has not shown its approved key
either. The site then sends an IPMI reset only when staff order one with
`method: IPMI`. Any other reset fails with `BMCUnavailable`.

The site never turns to IPMI when the BMC shows a key other than the approved
one or reports another system. It sends nothing, and the reset fails.

Enable it only where the BMCs sit on a management network that nothing but the
site and its operators can reach.

**Network path.** IPMI uses UDP port 623. A hardware site sends it only to an
address inside its [BMC management networks](#bmc-management-networks), and
checks that before it reads the credential. A site with no proxy sends it to the
BMC directly, so there those networks are Fleet's only limit on where it goes. A
site with a `FLEET_BMC_PROXY` sends it through that proxy, which must be
`http://host:port` and accept `CONNECT-UDP`
([RFC 9298](https://www.rfc-editor.org/rfc/rfc9298)) over HTTP/1.1. A site with
a `socks5://` proxy, which Redfish accepts, stops at start if IPMI resets are
enabled, so leave them off there.

With Envoy as the proxy:

- add the `CONNECT-UDP` upgrade type to the connection manager and to the
  route, beside `CONNECT`;
- allow port 623 of the BMC addresses in a policy of its own. Envoy sees the
  request's method as `GET`, so a policy that requires `CONNECT` refuses it.

The site's client, Envoy 1.39.6 and an emulated BMC have run this path
together. No IPMI reset has run against a real BMC.

IPMI may not answer a reset it acts on, so the site records one as sent once the
login succeeds. If no answer came, the site's log says so.

### Release wipes

When a customer releases a server, the site can erase its drives and return it
to the pool with no manual step. This destroys everything on every drive the
allocation recorded. It is off by default. A site sets `FLEET_DEVICE_WIPE` to
`Enabled`, from key `mode` of the optional ConfigMap `fleet-site-device-wipe`.
Any value other than `Enabled` or `Disabled` stops the site at start. Off, the
site refuses each release wipe as `UnsupportedKind` and sends nothing.

It also needs the site's [HTTPS boot settings](https-install.md#configuring-a-site).
How it works and what it checks is in
[the release wipe worker](../development/device-custody.md#the-release-wipe-worker).

While a wipe runs, `kubectl get devicewipes` shows its step, and
`status.progress` says when the step began and when the server last reported.
The wipe and its Device get an Event at each step and at the end, and the site
logs each step as `site operation step`. Progress shows where a wipe is; it
proves nothing. See [wipe progress](../development/device-custody.md#wipe-progress).

**Off, the site's servers are not given out.** The site reports to the manager
what its release wipe erases: NVMe drives, by overwrite or block erase read
back in full, or by block erase checked by Canary samples, up to 16 in one
wipe, all erased at once. It reports this only with the setting on and its HTTPS boot
settings in place, and reports nothing otherwise. Every release wipes its
server, unless nothing could have run on it: capacity bound allocation-only.
So the manager gives no Machine a server whose release would wipe it at a site
that reports nothing. That is every adopted server and every server with an
install target. Its capacity reads `Available=False` with `NoReleaseWipe`, and
a Machine that would get it waits and says why. A server bound before keeps
its Machine.

**A server whose drives the site would refuse is not given out either.** The
manager plans each server's drives as its release would, and checks them
against what the site reports, by the same check the site's wipe makes. A
server with a SATA or SAS drive, a drive whose cleaning policy plans no
method the site runs with the check its rule names, a full read-back or
Canary samples of a block erase, a drive with no serial number or size, more than 16 drives, two drives that share a serial number, or a serial
number the installer cannot take, such as one with a space, reads
`Available=False` with `DrivesNotErasable`.
The message names the drive and why. Replace the drive, or change the cleaning
policy, and the server is given out again. The check runs at the bind, so a
drive found later, or firmware that changes what a drive offers, can still
make the site refuse the release's wipe. The release then stops with
`WipeFailed`; fix the drive or the policy, then
[recover the server](#recovering-a-stranded-server).

**Roll out the sites and the manager together.** A site of an earlier build
reports only whether it wipes, not what it erases, and the manager of this
build reads that as a site that erases nothing. A manager of an earlier build
asks a site of this build the old question and gets no answer. Whichever side
goes first, every server whose release would wipe it is withheld, with
`NoReleaseWipe`, until both run this build. Nothing is given out that should
not be, so roll the sites and the manager out in one change.

**Before you turn it on:**

1. Roll out the `BootWindow` and `DeviceCustody` CRDs, the boot endpoint and
   the manager of this build, the CRDs first. An older endpoint refuses the erase window, and the site refuses a
   wipe that an older manager admitted. Both fail with nothing erased.
2. Check the cleaning policy's `timePerTiB` against the slowest drive. A drive
   is written once and read once. A wipe that runs out of time fails, and its
   next step starts from the beginning.
3. Check which drives your servers have. Only NVMe drives can be wiped.
4. Roll out every site serving the servers with the manager of this build,
   and turn the setting on, or the manager stops giving out those servers.
5. List the held releases and read what they wait for:

```sh
kubectl get machineallocations -o wide
kubectl get devicewipes
```

**What changes with the setting off.** These come with the manager of this build,
whatever the setting:

- Every server a customer holds, or held, is marked as used for good.
- Custody with that mark stays when its Device is deleted. A person removes its
  finalizer to delete it.
- With unverified handoff on, a server that does not show which one it is, by
  system UUID, serial number and the serial number of each drive, is refused.
- A physical server is bound on a wipe only when the wipe's evidence names each
  drive by serial number, and discovery has not since read one of those drives
  in a server that a customer holds. See
  [a wipe's proof follows its drives](../development/device-custody.md#a-wipes-proof-follows-its-drives).
- The time limit of every wipe follows the size of its drives.

See [a used server is remembered](../development/device-custody.md#a-used-server-is-remembered).

**What the first start with it on does to what is already there:**

| What is there | What happens |
| --- | --- |
| A release whose three wipes failed, such as every release at a site that had no worker | Nothing. It stays held for a person |
| A wipe that ended, whatever its result | Nothing. A finished wipe never runs again |
| A release that has not used its three steps | It creates its next wipe, which erases the server at once |
| A wipe that waits to be admitted or sent | It runs and erases the server at once |
| A wipe an earlier manager admitted | It fails with nothing sent. The release creates its next step, which erases the server |
| A Machine deleted from then on | Its server is erased |

So a release that has not given up is erased as soon as the setting is on. To
keep such a server's data, do not turn the setting on before that release is
settled.

**While a wipe runs.** It takes hours to days: 16 TiB at 6 hours per TiB may
take up to 96 hours and 40 minutes. The server is on and answers nobody. A
rollout or restart of the site does not end a running erase. But a restart while
the server still boots the installer fails that wipe with nothing erased, which
uses one of the release's three tries. The endpoint may be away for up to 30
minutes; the server starts no new write after five and goes on when the endpoint
is back.

**To stop a wipe,** set `FLEET_DEVICE_WIPE` to `Disabled` and restart the site.
The new process closes the erase window, and the server starts no new write
after at most five minutes. Data it wrote just before that can still reach the
drive. Drives that were already overwritten stay so. The server is left powered
on: power it off by hand once the window is closed.

**Before you roll back the `DeviceCustody` CRD,** roll back the manager. The
earlier definition drops the marks of used servers and the record of the wipe
each was claimed on, and the manager of this build needs both.

**What a manager rollback costs.** An earlier manager drops both from custody it
writes. The next manager of this build makes the marks again from the other
records, but it cannot restore the record of a wipe. So it refuses new
installations on each server that was already claimed on a wipe, until that
server's next release wipes it again. What is installed keeps running, and power
still works. The same holds for a server an earlier manager claimed on a wipe
before or during the upgrade. See
[a used server is remembered](../development/device-custody.md#a-used-server-is-remembered).

**Before you roll back the `BootWindow` CRD or the endpoint,** delete every
erase window. The earlier CRD does not know the purpose `Erase`, so the API
server refuses the next write to such a window, even one that only closes it.

1. Stop running wipes as above. A server whose wipe was stopped stays held.
2. List the erase windows, in the endpoint's cluster, and wait until each reads
   `true` under `CLOSED`:

```sh
kubectl -n fleet-boot-windows get bootwindows | grep -E '^NAME| Erase '
```

3. Delete each one by name. Its Secret goes with it:

```sh
kubectl -n fleet-boot-windows delete bootwindow <name>
```

4. Roll back the sites, then the endpoint, then the CRD.

If the CRD was rolled back first, put the new one back and start again. If it
cannot go back, delete the windows all the same: a delete is not checked against
the schema. The installer then loses its window and starts no new write after at
most five minutes.

**When a wipe fails,** the server stays held, and the `DeviceWipe` message names
each drive that was not finished by serial number, or says that this is
unknown. The site powers the server
off, and the message says whether it could. It leaves the power alone in four
cases: the erase window was requested and never shown open, the setting was
turned off, the BMC no longer passes the site's checks after a restart, or a
newer operation has the server.
The release tries three times in all. Then a person decides. A drive that is
missing, was swapped, or does not read back needs a replacement before the
server can be cleaned. The server status then says that taking the server back
has stopped, with the last wipe's reason, and so does the allocation's
`Cleaning` condition.

See [a server that stays out of use](#a-server-that-stays-out-of-use) for each
reason a release can stop for.

**When a capacity says `WipeProofEnded`,** discovery read one of the server's
drives in a server that a customer holds, after the last wipe began. Custody's
last result then says `DriveMoved`, unless a later operation replaced it. The
capacity's message names the drive and the other server. The wipe counts for nothing any
more, also once the drive is back.

- If a customer holds the server whose proof ended, its capacity reads `Held`,
  and its next installation is refused. The customer reads only that a drive was
  used elsewhere. Custody's `spec.wipeProof.ended` and the manager's log say
  which drive and where, so do not pass those on. Deleting the Machine wipes the
  server again.
- If nobody holds it, [wipe it](#wiping-a-free-server). Its new proof replaces
  the one that ended. Do not edit custody to offer it again.
- If other hardware was registered under the name of such a server, it reads
  `WipeProofEnded` too, because the record follows the Device's name. Delete that
  Device and register the hardware under a new name. Always give different
  hardware a new name.

See [a wipe's proof follows its drives](../development/device-custody.md#a-wipes-proof-follows-its-drives).

**What it does not do.** It erases NVMe drives only. A server with a SATA or SAS
drive in its plan is refused before anything is sent, and stays held. An
overwrite reaches only the one namespace each drive exposes, not the blocks the
drive has retired or keeps in reserve. A block erase reaches those too, and is
used for a drive whose cleaning plan lists `BlockErase` first. A block erase
is read back in full, unless the drive's rule names `Canary` verification:
then the installer marks sampled 1 MiB ranges before the erase and reads only
those back, which takes minutes where a full read of a large drive takes
hours. The drives of a server are erased at once. Neither has run on hardware
yet; see
[the release wipe worker](../development/device-custody.md#the-release-wipe-worker).
A drive with capacity outside that
namespace, or with another namespace, is refused before anything is written,
because a namespace a customer deleted or detached can still hold their data.
Each such try fails at once, so the release uses its three tries and the server
stays held, as for any failed wipe. The size the BMC reports for a drive must
equal the size the server sees to the byte, or the wipe is refused.

### SSH from the internet

A customer can give SSH public keys with an Installation only at a site where
staff have tested SSH from the internet. Otherwise the customer could erase a
server and be given a login that does not work. A site says so with
`FLEET_INTERNET_SSH`, from key `mode` of the optional ConfigMap
`fleet-site-internet-ssh`. Absent or empty, it is off. `Tested` turns it on. Any
other value stops the site at start.

The site reports the setting to the manager. Where it is off, an Installation
with keys fails with "SSH login isn't available at this location yet. Nothing
was installed." No server job is created. An Installation without keys is not
affected.

The setting also decides whether a customer sees the server's address. Fleet knows
only where the first-boot report came from. If the site's servers share a public
address, that can be another server, and the customer would accept its host key.
This test is what rules that out.

**The first test.** Customers cannot install with keys here until the setting is
on, so staff test with an install of their own:

1. Check how the site gives out addresses. A server must keep its address for as
   long as a customer holds it. One test server is enough if every server has its
   own reserved public address and no NAT is in front of them. Otherwise do steps
   4 to 8 on at least two servers, installed at the same time.
2. Choose a free server at the site that no customer holds, or two. The install
   erases the target disk.
3. Check that the site can carry a bootstrap Secret: both `fleet-manager` and the
   site run with `--bootstrap-payloads`, and the manager has a
   [digest key](../development/device-custody.md#resolving-a-bootstrap-secret).
   The coordinator's identity must also hold
   `fleet.datumapis.com-device-bootstrap-reader`.
4. In the provider project, create a Secret of type
   `fleet.datumapis.com/cloud-init` with the one key `user-data`: a
   `#cloud-config` file whose `ssh_authorized_keys` lists your public key.
5. Create a [staff DeviceInstallation](../development/https-install-contract.md#the-request)
   for the server that names the Secret in `spec.bootstrapSecretRef`. Use an
   image that reads cloud-init.
6. When it has succeeded, read the address in
   `status.evidence.firstBoot.from`.
7. From a network outside the site, and not over a VPN into it, log in with SSH
   at that address as the image's default user.
8. Check that this is the same server: compare the serial number that
   `sudo dmidecode -s system-serial-number` prints with the Device's. Two
   servers must also have different addresses and different host keys.
9. Set `mode: Tested` in the ConfigMap and restart the site. The site reads the
   setting only at start.
10. Delete the Secret, and [wipe each server](#wiping-a-free-server) before you
    give it out: your key is on its disk.

**What it does not prove.** The setting is a statement by staff, true on the day
of the test. Nothing checks it again. It does not show that every server at the
site can be reached, or that a later firewall, routing or address change left
SSH working. Record the date of the test with the environment. When the site's
network changes, remove the setting, restart the site, and test again. An
installation that has already started is not stopped. Fleet then
[removes the addresses](../development/machine-images.md#what-the-installation-reports)
that it shows for the site's servers, and does not show them again after the new
test.

### A server that stays out of use

The server status says why a server is stuck, and the gauge
`fleet_stranded_servers` counts such servers. These commands only read. Use the
namespace that holds the servers:

1. The reason, the summary and the next step:

   ```sh
   kubectl get serverstatuses -o custom-columns='NAME:.metadata.name,STAGE:.status.stage,REASON:.status.reasons[*].reason,SUMMARY:.status.summary'
   ```

2. Why a release stopped, for each allocation:

   ```sh
   kubectl get machineallocations -o custom-columns='NAME:.metadata.name,SERVER:.spec.deviceRef.name,PHASE:.status.phase,WHY:.status.conditions[?(@.type=="Cleaning")].message'
   ```

3. Who custody says holds the server, and its fence:

   ```sh
   kubectl get devicecustody <server> -o jsonpath='{.spec.holder}{" fence "}{.spec.fence}{"\n"}'
   ```

Each needs a role in the provider project:

| To read | Role |
| --- | --- |
| `serverstatuses` | `fleet.datumapis.com-server-status-viewer` |
| `machineallocations` | `metal.datumapis.com-provider`. It can also change capacities and offerings; no staff role only reads allocations |
| `devicecustodies`, `devicewipes`, `devicereleaserecoveries` | `fleet.datumapis.com-device-operations-viewer` |
| `devices` | `fleet.datumapis.com-inventory-viewer` |

Never edit custody or an allocation's status to free a server. That can hand
one customer's disks to another. Where the table says to recover the server,
create a [recovery](#recovering-a-stranded-server) instead.

| Reason | Meaning | Command | What staff can do today |
| --- | --- | --- | --- |
| `WipeFailed` | The last wipe failed | 2, then `kubectl get devicewipe <wipe> -o yaml` | Fix what made the wipes fail, then [recover it](#recovering-a-stranded-server). If the message says that the cleaning policy has no method for a drive behind a RAID controller, keep the server out of use until that drive is in a bay that the host reaches directly, or its capacity names a [policy that covers it](#using-the-capacitys-cleaning-policy), then recover it |
| `WipeUnproven` | A wipe succeeded without full evidence | 2, then `kubectl get devicewipe <wipe> -o yaml` | Fix what kept the evidence short, then [recover it](#recovering-a-stranded-server) |
| `NoWipeMethod` | The site offers no network boot | 2 | [Configure the site](https-install.md#configuring-a-site). The release then goes on |
| `WaitingForDrive` | A drive is missing, or no method covers it, and the release waits up to ten minutes for it | 2, then `kubectl get device <server> -o yaml` | Put the same drive back within the ten minutes, or correct what discovery reads from it |
| `DriveMissing` | The ten minutes are over and the drive is still missing. Fleet now makes wipes, which fail | 2, then `kubectl get device <server> -o yaml` | Put the same drive back before the third wipe fails. After that the reason is `WipeFailed` |
| `DriveUncovered` | The same, for a drive that no method covers | 2 | Correct the drive, or what discovery reads from it, in the same time. Move a drive behind a RAID controller that the policy has no method for to a bay that the host reaches directly |
| `NoDriveToWipe` | The plan covers no drive | 2 | Check the drives. The release goes on once discovery reports one |
| `CustodyLost` | Custody does not name the allocation of a live Machine, or of one being deleted | 1 and 3 | In use: leave it, Fleet normally corrects this. Machine being deleted, or its project departed: [recover it](#recovering-a-stranded-server) |
| `DeviceRecreated` | The Device was recorded again during the release | 2 | Keep it out of use. Do not delete a Device that is held |
| `HolderEnded` | Custody names an allocation that is over, so no release is running | 3 | When the next step is empty, wait: nothing ran since the claim, and Fleet gives the server back by itself. Otherwise [recover it](#recovering-a-stranded-server) |
| `StillAllocated` | Custody has no holder, and an allocation that has not ended names the server | 2 and 3 | Wait, because this normally passes. If it lasts, keep the server out of use |
| `CleaningStopped` | A release stopped for a reason that this version of the status does not know | 2 | Read the message. Keep the server held |
| `NotACustomer` | The project is gone or is no longer a customer, so nothing releases the server | 1 | Make the project a customer again. If the next step says so, you can remove the reservation instead: Fleet then takes the server from its Machine for good, and wipes it unless nothing ran on it. Or [recover it](#recovering-a-stranded-server): its allocation is then Released and its quota returned |
| `WipeProofEnded` | A drive was used elsewhere since the wipe | 1 | See [above](#erasing-drives-from-the-site). If nobody holds it, [wipe it](#wiping-a-free-server) |
| `WipeRequired` | The server was used and has no current wipe | 1 | [Wipe it](#wiping-a-free-server) |
| `NoReleaseWipe` | Its release would wipe it, and its site does not report that it runs release wipes | 1 | Turn on [release wipes](#release-wipes) at its site |
| `DrivesNotErasable` | Its release would wipe it, and its site would refuse one of its drives. The message names the drive | 1 | Replace the drive, or change the cleaning policy; see [release wipes](#release-wipes) |
| `Recovering` | A staff recovery is deciding, wiping or releasing the server | 1, then the recovery | Watch the recovery |
| `RecoveryFailed` | The last staff recovery of the server failed, or the one that holds the server was deleted before the server was clean | 1, then the recovery | Read its reason and message when it still exists, fix the cause, and create a new recovery |

#### Recovering a stranded server

A `DeviceReleaseRecovery` asks the release controller to wipe a stranded
server and finish its release. It is a staff request with a reason; custody
never admits it as an operation. The release controller decides it from live
reads, records what it accepted in the recovery's status before it changes
anything, and then:

1. moves custody to a release of the allocation that the recovery holds;
2. lets the allocation's release close its other gates, so the server leaves
   the customer's networks first;
3. wipes the server with up to three wipes of its own, named
   `<recovery>-wipe-<step>`, each planned from the cleaning policy and drives
   it accepted. While the recovery holds the server, only its own proven wipe
   closes the Cleaning gate;
4. lets the release finish: the allocation becomes Released, its quota is
   returned, and custody returns the server to no holder.

It recovers a server whose release stopped with `WipeFailed` or
`WipeUnproven`, one held for an allocation that is over (`HolderEnded`), one
whose custody was lost while its Machine was being deleted or its project
departed (`CustodyLost`), and one whose project is gone or is no longer a
customer (`NotACustomer`). For lost custody the release controller reads the
Machine from the project itself; while it cannot, the recovery waits. A project departed when it is gone, or when two
reads of the customers at least 30 seconds apart did not name it. A recovery
also takes over a server that an earlier, failed recovery still holds.

It refuses, and changes nothing, when:

| Reason | Why |
| --- | --- |
| `HolderChanged` | Custody's holder, fence or allocation is not what the recovery expects. Read custody again and create a new recovery |
| `SystemUUIDMismatch`, `DeviceIdentityMismatch`, `AllocationMismatch` | The recovery names another server or allocation than custody does |
| `CreatorNotPermitted` | The creator is a Fleet identity. Only staff recover a server |
| `HeldByCustomer`, `ReleaseNotRequested` | A customer's live Machine still uses the server |
| `NotStranded`, `RecoversItself` | The release goes on, or will go on by itself |
| `ExternalWorkload` | The Device records a running workload that Fleet did not install. [Clear the mark](physical-inventory.md#servers-that-already-run-a-workload) first |
| `NotRecoverable` | A wipe cannot resolve the cause, such as a missing drive or a Device recorded again |
| `NothingCanWipe`, `NoCleaningPolicy` | The server is bound allocation-only, has no boot interface, or no cleaning policy covers it. For a drive behind a RAID controller, see [below](#using-the-capacitys-cleaning-policy) |
| `NoReleaseWipe`, `DrivesNotErasable` | Its site does not report that it runs [release wipes](#release-wipes), or would refuse one of its drives, so every wipe would fail. The message names the drive |
| `OperationInProgress`, `RecoveryInProgress` | An operation, or another recovery that has not failed, holds the server |
| `Expired` | The release controller did not accept it within five minutes |

##### Using the capacity's cleaning policy

A recovery wipes with the cleaning policy saved with the allocation, with one
exception. A policy from before Fleet erased
[drives behind a RAID controller](https-install.md#drives-behind-a-raid-controller)
has no rule for them. To recover a server that has such a drive:

1. Create a cleaning policy with the saved policy's rules, unchanged, and a
   rule for the drives behind the controller. The saved policy is in the
   allocation's `spec.cleaningPolicy`.
2. Set the capacity's `allocationPolicy` to `Disabled`, then name the new policy
   in its `cleaningPolicyRef`.
3. Create the recovery. Its message names both policies when it accepts the new
   one. Otherwise it is refused with `NoCleaningPolicy`, and says why.

Do not change the capacity's policy again until the recovery ends. Fleet
compares the policies again before each wipe, and refuses the wipe if the
capacity's policy changed.

A recovery does not cover a server bound allocation-only: no wipe can clean
it. Nor does it remove the finalizer of a Machine in a project that is still a
customer.

In the staff portal, **Recover** on the server's page and in its row menu on
the Servers page fills in everything but the reason. It shows only while the
server's release has stopped and its next step is a recovery; see
[Server page: Recover](../development/staff-inventory-ui.md#server-page-recover).

To recover a server without the portal, read custody with step 3 and the allocation with step 2,
then create the recovery in the provider project's device namespace. The
`expectedHolder` and `expectedFence` are custody's as you read them; the fence
only rises, so a server that changed hands since is refused. The
`fleet.datumapis.com/device-uid` label is the Device's UID. The example uses
synthetic values:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceReleaseRecovery
metadata:
  name: node7-recovery-1
  namespace: fleet-provider
  labels:
    fleet.datumapis.com/device-uid: 00000000-0000-4000-8000-000000000007
spec:
  creator:
    username: alice@example.com
  deviceRef:
    name: node7
  authority:
    serviceRequest:
      reason: Every release wipe failed on a drive that was replaced
  expectedSystemUUID: 00000000-0000-4000-8000-0000000000a7
  allocationRef:
    name: alloc-0123456789abcdef
  expectedHolder: Release
  expectedFence: 12
```

Then watch it:

```sh
kubectl get devicereleaserecovery node7-recovery-1 -o custom-columns='PHASE:.status.phase,REASON:.status.reason,MESSAGE:.status.message,WIPES:.status.wipes[*].name'
```

It goes `Pending`, `Accepted`, `Wiping`, `Releasing` and ends `Succeeded`,
`Failed` or `Cancelled`. A `Pending` recovery with the reason `Undecided` waits
for a read, such as a second read of the customers or what the server's site
can erase; its message says which. A failed recovery that still holds the
server keeps it out of use; create a new one once its cause is fixed.

Creating a recovery needs the `fleet.datumapis.com-device-release-recovery-operator`
role, which also reads custody and operations. The creator webhook requires
`spec.creator` to be the caller, and the spec cannot change once created.

**Claims made before this version.** A claim that lands after its allocation's
release ended is now undone by itself, once the allocation is Released or
deleted, when custody shows nothing ran since the claim. A claim made before
this version records no claim fence, so custody cannot show that. Such a
server stays `HolderEnded`, and needs a recovery.

#### Wiping a free server

A `DeviceWipeRequest` asks the release controller to give a server that nobody
holds a verified wipe. Use it for a server that reads `WipeRequired` or
`WipeProofEnded`, or one you installed by hand. The release controller checks
the server is free, records what it accepted, and then makes up to three
ordinary wipes, named `<request>-wipe-<step>`. They run like a release's wipe,
and the first that proves every drive by serial number frees the server. The
server's next customer then gets it as after a release. See
[a verified wipe of a free server](../development/device-custody.md#a-verified-wipe-of-a-free-server).

The staff portal's server page offers **Wipe**. Or create the request in the
provider project's device namespace. The `fleet.datumapis.com/device-uid` label
is the Device's UID. The example uses synthetic values:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceWipeRequest
metadata:
  name: node7-wipe-request-1
  namespace: fleet-provider
  labels:
    fleet.datumapis.com/device-uid: 00000000-0000-4000-8000-000000000007
spec:
  creator:
    username: alice@example.com
  deviceRef:
    name: node7
  authority:
    serviceRequest:
      reason: Staff installed the server by hand during an SSH test
  expectedSystemUUID: 00000000-0000-4000-8000-0000000000a7
```

Then watch it:

```sh
kubectl get devicewiperequest node7-wipe-request-1 -o custom-columns='PHASE:.status.phase,REASON:.status.reason,MESSAGE:.status.message,WIPES:.status.wipes[*].name'
```

It goes `Pending`, `Wiping` and ends `Succeeded`, `Failed` or `Cancelled`.
While it is `Wiping` with `WaitingForBMC`, its next wipe waits for the server's
BMC: a BMC reset is pending or runs, or discovery has not read the server since.
The message says which, and until when it waits, four hours at most. The
request goes on by itself once discovery reads the server. If the message names
a wipe that may still be working on the server, do not reset the BMC before the
time it gives.

`WaitingForEarlierRun` means that an operation admitted for an earlier record of
the server may still run there. The message names it and gives the time it is
waited for, its deadline and a margin. That can be longer than four hours, and
the request goes on by itself then. If the BMC is not ready at that time, the four
hours for it start then.

It refuses, and sends nothing, when:

| Reason | Why |
| --- | --- |
| `NotFree` | A holder, or a record of a customer, has the server. A release wipes a customer's server; a [recovery](#recovering-a-stranded-server) wipes a stranded one |
| `AdoptedDevice` | The capacity adopts a server that may run a workload |
| `ExternalWorkload` | The Device records a running workload that Fleet did not install. [Clear the mark](physical-inventory.md#servers-that-already-run-a-workload) once the server has left it |
| `AlreadyWiped` | The server's current result already proves it clean. A request made while a BMC reset runs can end this way after the reset |
| `OperationInProgress` | An operation other than a BMC reset runs on the server |
| `DeviceNotActive`, `SystemUUIDMismatch`, `DeviceIdentityMismatch` | The Device is retiring or being deleted, also when that began after the request was accepted and before its wipe was admitted; or the request names another server, or its Device was deleted, even if a finalizer still holds it, or recorded again before the wipe was admitted, or deleted after Fleet lost its custody record of a running wipe. The disks of that server are then not shown to be clean, and its site may still be working on it until the wipe's `status.deadline`: wait for that before you use the server again. Create a new request for the Device as it is recorded now |
| `CreatorNotPermitted` | The creator is a Fleet identity. Only staff ask for it |
| `NothingCanWipe`, `NoCleaningPolicy` | The server is bound allocation-only, has no boot interface, has no cleaning policy, or more than one capacity names it |
| `NoReleaseWipe`, `DrivesNotErasable` | Its site does not report that it runs [release wipes](#release-wipes), or would refuse one of its drives, so every wipe would fail. The message names the drive |
| `BootAddressClaims` | The manager gives out boot addresses from claims, which only a release's wipe has |
| `NameTaken`, `NameTooLong` | A wipe with the request's wipe name exists, or the name is too long for its wipes' names. Use another name |
| `WipeRequestInProgress` | Another request for the same Device has not ended. A request for an earlier Device of that name does not count |
| `BMCNotReady` | The server's BMC was not ready for a wipe within four hours. The message says what discovery reports. Correct that: it can be a rejected credential or a wrong endpoint as well as a BMC that does not answer. Reset the BMC only when it does not answer. If the message names a wipe that may still be working on the server, do not reset the BMC before the time it gives, which can be later than the four hours. Create a new request once discovery reads the server |
| `ServerChanged` | An operation other than a BMC reset ran, or the capacity's policy, boot interface or drives changed, since the request looked |
| `WipeUnproven` | A wipe succeeded and does not prove the server clean, for example its evidence names no drive by serial, its Device was deleted since, or the records that show it could not be read for five minutes |
| `HolderMismatch`, `WipeRequestMismatch` | An allocation took the server, or the fence moved, before the coordinator admitted the wipe |
| `UnsupportedKind` | The site's build does not run this wipe. Roll out the site first |
| `TargetUnsupported` | The site does not support this wipe, and the message says why. `a release wipe names the allocation it cleans up after` comes from a site older than v0.1.13: roll out the site first |
| `Expired` | It was not accepted within five minutes, or its wipe was not admitted in that time |

A failed request leaves the server as it was. Fix the cause and create a new
request. Creating one needs the
`fleet.datumapis.com-device-wipe-request-operator` role, which also reads
custody and operations. The creator webhook requires `spec.creator` to be the
caller, and the spec cannot change once created.

### Commissioning at a hardware cell

A hardware cell runs a `DeviceCommissioning` whose plan names the
`HTTPSBootBurnIn` method: the [HTTPS burn-in](https-burnin.md), which boots
the server from the network and needs no address or key of the host. It runs
on the [HTTPS boot settings](https-install.md#configuring-a-site) the install
takes and has no setting of its own.

- A site without those settings refuses the burn-in with `TargetUnsupported`
  before it reads a credential: `this site has no HTTPS boot settings, so it
  runs no burn-in`. Like any admitted failure but `UnsupportedKind`, that
  refusal becomes the Device's latest commissioning, so a server that was
  `Prepared` is not until a commissioning passes.
- A commissioning under any other method is refused with `UnsupportedKind`,
  also before a credential is read.

The `RunningHostSSH` burn-in method, which ran a workload on an
already-running host over SSH, was removed with the site's SSH key:

- A new `DeviceCommissioningPlan` or `DeviceCommissioning` that names
  `RunningHostSSH` is refused by the API server: `the RunningHostSSH burn-in
  method was removed and no replacement burn-in method is available yet`.
- A `DeviceCommissioning` that was stored before the removal and not yet
  admitted ends `Failed` with reason `BurnInMethodRemoved` and the same
  message. Nothing is delivered and custody does not change.
- A hardware site that is still delivered a commissioning under a method
  other than `HTTPSBootBurnIn` refuses it with `UnsupportedKind` before it
  reads a credential.
- A commissioning a hardware site ends as `UnsupportedKind`, with no
  evidence, releases custody and does not become the Device's latest
  commissioning, so a server that was `Prepared` stays `Prepared`. The rule
  rests on the site's own report that no worker ran.
- A `RunningHostSSH` commissioning that was already admitted when the site
  moved to this release ends `Failed` with reason `BurnInMethodRemoved`. An
  earlier build may have started it, so it does become the latest
  commissioning and the server leaves the pool until a commissioning
  passes.
- A plan stored under `RunningHostSSH` stays stored, and stays the current
  plan of the Device it targets. A Device whose latest commissioning passed
  under it keeps that evidence, and its `MachineCapacity` stays `Prepared`
  for as long as that plan is its current plan. Nothing can commission the
  Device again under that plan, so once the evidence stops counting, for
  example because the plan is replaced or the Device's identity changes,
  the Device stays out of the pool until the new burn-in method exists.

Offline checks:

- `./hack/validate-hardware-site-render.sh`;
- `go test -race ./internal/site/hardware ./internal/redfish`;
- `go test -race ./internal/site/redfishwork -run HTTPSInstall`.

They render the manifests and use synthetic BMC peers and a fake boot
endpoint. They do not qualify a server or a cluster.

## Authority and failure contract

- **Exact assignment before effect.** The site takes only assignments for
  its own cell whose name is derived from the assignment. The site framework
  checks the inputs against the admitted digest, an enrolled BMC against the
  snapshot, a snapshot target for a missing field, the fence against the Device's stored fence, and, for Redfish,
  the Device's credential and TLS pin. Any failed check sends nothing.
- **One worker per Device.** The site holds a run lock per Device. A newer
  assignment raises the fence and the older worker stops at its next step. A
  handoff that is redelivered while its assignment runs starts nothing.
- **The site records that it began.** Before a worker's first effect on a
  server or on the boot endpoint, the site writes a begun record to the
  assignment's handoff status and waits for the API server to confirm it. A
  worker whose record is not confirmed sends nothing and is started again.
  See [The begun record](#the-begun-record).
- **The site reports the result that stands.** It publishes the Device's
  fence, its delivery declaration and the result of the assignment. A result
  that the handoff's status already carries for the assignment stands. The
  site publishes it, also when its own stored result differs, and keeps its
  own copy. Otherwise the site publishes its stored result. The coordinator
  accepts only this cell's observation of exactly the assignment the handoff
  carries, at its fence, and then labels the handoff answered. The site
  forgets a result once its handoff is answered.
- **A finished process is not readiness.** During the acceptance's hub
  partition the site has finished the install while the public Machine stays
  not Ready, until the result is reflected and custody accepts it.
- **Rejected deliveries have no effect.** The acceptance delivers an
  assignment naming another cell and one below the Device's stored fence.
  The site starts neither, leaves its store unchanged and writes no result.

## Checking power settings before an upgrade

From v0.1.21 a Machine's `spec.powerState` is a lasting setting. Earlier
releases applied each change to it once. A value stored on such a release
becomes lasting when the manager is upgraded, so an old `Off` on a server that
an install has since turned on forces that server off at its first current
reading. An old `On` powers a stopped server on in the same way.

Before you upgrade a manager from v0.1.20 or earlier, list the Machines whose
setting differs from their server's power. Run this against every project that
has Machines:

```sh
kubectl get machines.metal.datumapis.com -A -o json | jq -r '
  .items[] | select((.spec.powerState // "") != "" and .spec.powerState != .status.power.state) |
  [.metadata.namespace, .metadata.name, .spec.powerState, .status.power.state // "Unknown"] | @tsv'
```

No output means that no setting differs from the last reading. A reading can be
old, and `Unknown` means that there is none, so confirm those servers' power
another way.

For each Machine listed, ask its owner which state they want, and have them do
one of these before the upgrade:

- To keep the server as it is, clear `spec.powerState`. Fleet then leaves its
  power alone.
- To have Fleet hold a state, set `spec.powerState` to it. The older release
  may act on that change at once.

An [adopted Machine](../development/device-custody.md#device-power-operations)
whose owner has not changed the value since the bind can appear in the list.
Fleet does not act on that value.

## Checking the coordinator after an upgrade

After you upgrade the manager, check that its custody coordinator works. It
makes a pass about every second and logs only a pass that fails, so a quiet log
does not show that it runs. This does:

```promql
time() - max(fleet_delivery_last_pass_timestamp_seconds)
```

`fleet_delivery_last_pass_timestamp_seconds` is the Unix time the coordinator
last completed a pass. The result must be small and stay small. A pass that
reports any error does not count, even if it settled every other Device.

A replica that does not lead reports 0, as does a new leader until its first
completed pass, and a manager that stops leading returns to 0. The maximum is
therefore the leader's time. If no replica completed a pass, the result is the
whole Unix time, so an age alert fires then too:

```yaml
- alert: FleetCoordinatorStale
  expr: time() - max(fleet_delivery_last_pass_timestamp_seconds) > 300
  for: 5m
- alert: FleetCoordinatorMissing
  expr: absent(fleet_delivery_last_pass_timestamp_seconds)
  for: 5m
```

The `for` gives a new leader time for its first pass. The second alert covers a
manager that is down or not scraped. Set these alerts only where the manager
runs the coordinator, with `--physical-site-config` or synthetic staging.
Elsewhere the series stays 0.

When the age grows, read the manager's log:

- `coordinator pass incomplete` means that passes run and fail. The error names
  each Device or cell at fault. One Device that fails on every pass, such as one
  that [cannot be placed](#routing-a-providers-physical-devices), keeps the
  series still while work for the others goes on.
- No such line means that no replica leads, or that a pass does not end. Check
  the manager's Pods and its leader Lease.

## Rollouts and restarts

A rollout of the site waits for the operations that run. The site
Deployment uses `Recreate` with one replica, so the old Pod is gone before
the new one starts, and the old process holds the site Lease until it
exits: no two site processes run the same operation. The old process is
sent a termination signal and drains:

- An operation that runs when the signal arrives goes on to its end, and
  its result is written to the handoff before the process exits. An OS
  install that finishes inside the drain succeeds as if nothing rolled.
- An assignment delivered during the drain is not started and gets no
  begun record. The next site process finds it with no record, so it knows
  that nothing ran, and runs it, however long the drain took, as long as
  the clocks agree and the operation's deadline has not passed. An install, a burn-in or a power
  operation created during a rollout therefore runs once the rollout is
  done. Its deadline still counts from its admission, so it has only the
  time that is left to finish in. A staff install has 60 minutes and needs
  about 36 of them when it starts, so one that waited longer than about 24
  minutes is refused before anything is sent. A power operation has 8
  minutes. One whose deadline passed before any site process began it ends
  `Stale`, with nothing sent, or `DeadlineExceeded` if the coordinator
  ended it first. Both are safe: create the operation again. A rollout
  that waits for nothing takes seconds; one waits this long only while an
  install or a burn-in is running.
- A [release wipe](#release-wipes) that is erasing drives is left running, and
  the drain does not wait for it. The next site process follows it to its end.
  Once the drives are erased, the drain does wait. That takes a minute or two,
  and as long as the drain limit when the
  [BMC stops answering](../development/device-custody.md#a-bmc-that-stops-answering-after-a-wipe).
  A disk wipe's wait for such a BMC holds the drain as long.
- A stop assignment delivered during the drain is started. It sends
  nothing, and it ends a worker that could serve until its deadline, such
  as a management session, which can last up to an hour.
- The drain lasts at most `--drain-timeout`, 30 minutes unless set. At the
  limit the site cancels what still runs. A cancelled burn-in undoes its
  run before it returns. A cancelled install does not: the next site
  process finds its begun record and no journal, recovers it as a restart
  does below, and it ends with its outcome unknown.

Check the clocks before you roll the site. Compare the UTC time of the
manager's host, the cell's API server and the site's node. They must agree
within a minute. If they do not, correct them first: operations that wait
during the rollout run only while the clocks agree. See
[An operation whose record may be lost](#an-operation-whose-record-may-be-lost).

The Pod's `terminationGracePeriodSeconds` must cover the drain limit, the
150 seconds the site gives cancelled workers, and a margin. The bundles set
1980 seconds for the 30-minute limit. Raise both together. A kubelet that
kills the process first turns the drain into a crash. A rollout can
therefore stay in progress for up to 33 minutes. The bundles set
`progressDeadlineSeconds` to 2400 so the Deployment does not report such a
rollout as failed, with 7 minutes left for the new pod to start. A deploy
tool that waits less, such as a Flux Kustomization with a `timeout` under
41 minutes, reports a timeout while
the site is still draining correctly.

A drain covers a rollout, a scale-down and a node drain. It does not cover
a crash, a kill, or a lost node: those are restarts.

### The begun record

The site store lives in the site process's memory, so a new site process
cannot tell from its store whether an earlier one started an operation. The
begun record is what tells it.

- **Where it is.** The record is the `began` field of the status of the
  assignment's own `MachineAllocationHandoff`, beside the fence and the
  result. It names the operation and the fence the site ran it under, and
  when it was written. It also names its writer, the site process that
  wrote it, by its host name and a UUID. A handoff is one admission of one
  operation, so a record can never be taken for another attempt: one that
  names another operation, another fence, another assignment digest or
  another cell is ignored. Two site processes that overlap can write
  records in the same second. A process therefore knows a record as its
  own only by its writer.
- **Who writes it.** Only the site, through the status subresource it
  already writes the result through. It needs no new permission and no new
  kind. Karmada reflects it to the hub with the rest of the observation;
  the coordinator does not read it.
- **When.** After the site's own checks and the kind's read-only checks
  pass, and before the kind runs. The worker waits for the API server to
  accept the write. If the write fails, the worker sends nothing, stores no
  result, and is started again after the retry interval.
- **Reading it.** A worker that has no journal reads the handoff from the
  API server, not from the site's cache, before it decides anything. If the
  record cannot be read the worker sends nothing and is started again.
- **Draining and the Lease.** A draining process keeps its Lease and its
  API connection until the drain ends, so its workers still write records
  and results. A process that lost its Lease stops its workers and writes
  no record: a worker that had not begun sends nothing.

The record is one field on an object that already exists. It is not a
journal: it says that the site began the operation, not how far it got.

### Restart

A restarted site has no fences, journal or results. If the handoff already
carries the result an earlier process reported for an assignment, the
restarted site adopts that result and does not run the assignment again.
For any other assignment the coordinator still delivers, the new process
reads the begun record:

| What the new process finds | Before the deadline | After the deadline |
| --- | --- | --- |
| No begun record | It runs the operation from its first step, however old it is | `Stale`: nothing ran, nothing sent |
| No begun record, but [one may have been lost](#an-operation-whose-record-may-be-lost) | It sends the server nothing. `StepFailed`, outcome unknown | It sends the server nothing. `DeadlineExceeded`, outcome unknown |
| A begun record, and the kind is an install, a burn-in or a power operation | It recovers the operation and never runs it again. `StepFailed`, outcome unknown | The same recovery. `DeadlineExceeded`, outcome unknown |
| A begun record, and the kind is written to run again (virtual media installs, wipes, the other commissioning methods, the local VM kinds) | It runs the operation again from its first step, as before | `DeadlineExceeded` |

Nothing resumes work that was in flight: the record does not say which
steps reached the hardware. An install, a burn-in or a power operation that
was in flight when the process died ends `Failed`, and stays failed: Fleet
does not retry it. Create it again. Running an operation that no site
process began is not a retry.

An install or a burn-in arms a one-time boot in the server's firmware and
opens a window at the boot endpoint, and both outlive the site process. The
recovery looks for them:

| What the recovery finds | What it does | Outcome |
| --- | --- | --- |
| The boot endpoint still holds the operation's window | Clears a boot override that is still the operation's and closes the window, also for a customer install. Powers a burn-in's server off | Unknown |
| The boot endpoint or the BMC cannot be reached | Sends the server nothing, and asks the endpoint to close the operation's window. The message names what it could not check and whether the window was shown closed | Unknown |
| No window, and a boot override or HTTP boot URI is pending | Sends nothing and leaves the override in place | Unknown |
| No window, no override pending, and the server is powered on | Sends nothing: the server may be running what the earlier process booted | Unknown |
| No window, no override pending, and the power state cannot be read | Sends nothing | Unknown |
| No window, no override pending, and the server is powered off | Sends nothing. Nothing is left to undo, but the earlier process may have written the disk before it restored the boot settings | Unknown |

Unknown is `StepFailed` before the operation's deadline and
`DeadlineExceeded` after it. A recovery never reports `Stale`: with a begun
record, nothing the server shows afterwards proves that nothing ran. An
earlier process may have closed its window after the installer wrote, so a
server that is off with clear boot settings and no open window may hold a
newly written disk.

The recovery of a power operation sends and reads nothing. The earlier
process may have sent its one command, so the command is never sent a
second time, and the operation ends with its outcome unknown.

Fleet treats `StepFailed` and `DeadlineExceeded` as unknown and `Stale` as
proof that nothing ran. A release frees a server's boot address and network
claims only after proof. `Stale` now comes only from an operation that no
site process began before its deadline, so a server left armed, running or
written is never released as untouched.

Limits that remain:

- An install or a burn-in interrupted while it prepares the server's
  firmware, before its window opens, ends unknown like any other. The
  recovery does not undo a firmware setting the earlier process wrote. The
  operation's message says what the server shows.
- The record lives on the cell's copy of the handoff. If that copy is
  deleted and created again while its operation is in flight, the record is
  lost with it. The same holds for a result that was not yet answered. The
  site refuses an operation whose copy looks created again, as
  [below](#an-operation-whose-record-may-be-lost). The check does not catch
  every case, so let a cell's operations end before you work on its API or its
  handoffs.
- The coordinator fails an operation `DeadlineExceeded` on its own once the
  deadline and its skew margin pass with no result. An operation no site
  process began can therefore end `DeadlineExceeded` and not `Stale` when
  no site process was running to report it in that time.

### An operation whose record may be lost

The site refuses an operation that has no begun record when it was admitted
before the site process took the Lease and its handoff was created at the
cell long after the admission. An earlier process may have run it, so the
site sends the server nothing and reports the outcome unknown. For an
install, a burn-in, a disk wipe or a release wipe it also closes the
operation's own window at the boot endpoint. An erase that still runs then
stops at its next report. The server keeps its power state and any boot
override.

**These refusals come together, not one by one.** The site cannot tell a
lost record from a handoff that arrived late:

- After a cell outage in which the site also restarted, every operation
  admitted for the cell meanwhile is refused, although none of them ran.
- With a cell clock a few minutes ahead of the coordinator's, every
  operation that waits during a rollout of the site is refused, at every
  rollout.

| Refused | What happens next |
| --- | --- |
| A release wipe, a release recovery's wipe, a wipe request's wipe | The next wipe is made automatically. The refused one counts as one of the tries. After the last try the server stays held until a person acts |
| An automatic BMC reset | BMC recovery orders another within its limits |
| An install, a power operation, a commissioning, a staff disk wipe, a management session or any other staff operation | **A person must create it again** |

Before a person creates one again, read the operation's message, and check
what the server runs and that its boot override is clear. If the message
says that a window could not be shown closed, check the boot endpoint first:
until that window closes or expires, the endpoint may refuse the server
another one, and an earlier installer may still run.

### Rolling out the begun record

This is a one-time requirement for the first rollout of a site build that
writes the begun record. A site build from before it wrote no record. An
operation such a process began and did not finish therefore has no record,
and the first new process would take it for one that nobody began and run
it again.

The same holds past the deadline, and for every kind: an operation the
old build began and did not finish is then reported as one nothing ran for,
which lets a release free the server's boot address and network claims
although the server may have been changed.

Roll that build while no operation is in flight at the site:

1. Check that the site's assignment handoffs all carry a result, or wait
   for the ones that run.
2. Roll the site. The old process drains, so operations it runs still
   finish. Do not let the drain reach its limit, and do not force the Pod
   to stop: an operation cancelled or killed by the old build is the case
   to avoid.
3. If an operation was cancelled or killed by the old build anyway, do not
   let the new site run it. Turn the site's dispatch off until the
   operation has reached its deadline and ended `Failed`. Deleting the
   operation's object does not stop it and does not free the server. Then
   check the server's boot override and power before creating the operation
   again.

An install the old build left with its window still open at the boot
endpoint is caught regardless: the new run finds the window, undoes it and
ends unknown. After the first rollout every site process writes the record,
and this section no longer applies.

The build that adds the record's writer needs none of these steps. An
older build records no writer. It knows a record as its own by the
operation, the fence and the second alone. If it overlaps a newer
process, it can take the newer process's record for its own and run the
operation again. A rollout does not overlap them: see
[Rollouts and restarts](#rollouts-and-restarts). While an older build can
still run, do not force-delete a site Pod or delete its Node. Its process
can go on running beside the new one.

## Secrets

The site container holds the only API token in the Pod. In local VM mode
the site reads no Secret. In Redfish mode it reads each Device's BMC
credential by name from `fleet-site-credentials`, and its own media service
identity from `fleet-site-worker-identity`. In hardware mode it reads no
Secret through the API: its BMC credentials are mounted files. Boot tokens and seeds stay in
the site store; the lab's read-only `fleet-multiplane store` view leaves
them out.
