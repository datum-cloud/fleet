# Site execution

The [multi-plane acceptance](multiplane.md) runs each selected cell's work in
one long-lived site process, as a site of
[Device custody](../development/device-custody.md). The cell's Flux owns the
site's one Deployment. The site process watches the handoffs Karmada
delivers to its cell, runs each assignment itself, and reports what it holds
on the handoff's status.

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
  status already holds.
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
  worker, lets the workers that run finish, and writes each result to its
  handoff. It keeps its Lease and its listeners meanwhile. Once no worker is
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
describes. An unset `powerState` leaves power unmanaged. A Machine that sets
`spec.initialInstallationRef` is refused with `InitialInstallationUnsupported`:
create the Machine without it, then an Installation that names the Machine.
The simulator overlay does not serve power and still refuses `powerState: On`.

The cell has no worker that wipes physical drives, so no server can show a
verified wipe. `--physical-unverified-handoff` binds a server without one and
admits its installations; without the flag such a bind is refused. For the same
reason the release of an installed server stops at its cleaning gate and the
server stays held until staff resolve it.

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

A new server needs one thing at the site, to be powered or installed: its
three keys in `fleet-site-bmc`. Its BMC endpoint, Redfish System and system
UUID come from the Device, and the BMC key from discovery, through the
[admitted snapshot](#the-snapshot-target).

The HTTPS install adds three optional objects, which the Pod starts without:

- the ConfigMap `fleet-site-https-boot`, the install's settings only;
- the ConfigMap `fleet-site-https-boot-root`, the boot root;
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

Earlier releases took a per-Device enrollment file and an SSH key. Both are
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
- **The site reports only what it holds.** It publishes the Device's fence,
  its delivery declaration and the stored result of the assignment. The coordinator accepts only this cell's observation of exactly
  the assignment the handoff carries, at its fence, and then labels
  the handoff answered. The site forgets a result once its handoff is
  answered.
- **A finished process is not readiness.** During the acceptance's hub
  partition the site has finished the install while the public Machine stays
  not Ready, until the result is reflected and custody accepts it.
- **Rejected deliveries have no effect.** The acceptance delivers an
  assignment naming another cell and one below the Device's stored fence.
  The site starts neither, leaves its store unchanged and writes no result.

## Rollouts and restarts

A rollout of the site waits for the operations that run. The site
Deployment uses `Recreate` with one replica, so the old Pod is gone before
the new one starts, and the old process holds the site Lease until it
exits: no two site processes run the same operation. The old process is
sent a termination signal and drains:

- An operation that runs when the signal arrives goes on to its end, and
  its result is written to the handoff before the process exits. An OS
  install that finishes inside the drain succeeds as if nothing rolled.
- An assignment delivered during the drain is not started. The next site
  process starts it. A kind with a start window, which is 2 minutes for
  power, install and burn-in, then ends `Failed` if more than that has
  passed since admission, with nothing sent. A power operation ends
  `Stale`. An install or a burn-in ends `Stale` only when the new process
  can show that nothing ran, as [Restart](#restart) describes: the server
  must be powered off. An install created during a drain for a server that
  is powered on, such as a reinstall of a running server, therefore ends
  `StepFailed` with the outcome unknown, because the new process cannot
  tell that the earlier one never started it. Create the operation again.
  Avoid creating operations while a site rollout waits for an install.
- The drain lasts at most `--drain-timeout`, 30 minutes unless set. At the
  limit the site cancels what still runs. A cancelled burn-in undoes its
  run before it returns. A cancelled install does not: the next site
  process finds it late, as a restart does below, and it ends unknown
  unless that process can show that nothing ran.

The Pod's `terminationGracePeriodSeconds` must cover the drain limit, the
150 seconds the site gives cancelled workers, and a margin. The bundles set
1980 seconds for the 30-minute limit. Raise both together. A kubelet that
kills the process first turns the drain into a crash. A rollout can
therefore stay in progress for up to 33 minutes, and a deploy tool that
waits less reports a timeout while the site is still draining correctly.

A drain covers a rollout, a scale-down and a node drain. It does not cover
a crash, a kill, or a lost node: those are restarts.

### Restart

The site store lives in the site process's memory. A restarted site has no
fences, journal or results. If the handoff already carries the result an
earlier process reported for an assignment, the restarted site adopts that
result and does not run the assignment again. Any other assignment the
coordinator still delivers, and has not marked answered, then runs again from
its first step. Replacing
the Pod also stops every guest and discards its disk, boot evidence and
console log.

Nothing resumes work that was in flight. There is no journal to resume
from and no record of which steps reached the hardware. An operation that
was in flight when the process died ends `Failed`, and stays failed: Fleet
does not retry it. Create it again.

An install or a burn-in arms a one-time boot in the server's firmware and
opens a window at the boot endpoint, and both outlive the site process. So
a new site process that finds one of these operations with no journal, more
than 2 minutes after its admission or after its deadline, does not run it
and does not refuse it unseen. It recovers it:

- It asks the boot endpoint for the operation's window. If the window is
  there, an earlier process began the operation. The new process clears a
  boot override that is still the operation's, closes the window, and for a
  burn-in powers the server off. The operation ends `Failed` with
  `StepFailed`, or `DeadlineExceeded` after the deadline, and a message
  that says the outcome is unknown.
- If it cannot reach the endpoint or the BMC, it sends nothing and ends the
  operation the same way, naming what it could not check.
- If the endpoint answers that it holds no window, the new process reads
  the server. The operation ends `Stale`, which says nothing ran, only when
  the server is powered off with no boot override or HTTP boot URI pending,
  and only before the operation's deadline. A server that is powered on, a
  pending override, or a power state or boot settings that cannot be read
  end it `StepFailed` with the outcome unknown: the endpoint forgets its
  windows when it restarts, so a running server may be running what an
  earlier process booted. After the deadline it ends `DeadlineExceeded`
  whatever the server shows. Nothing is sent in any of these cases.

Fleet treats `StepFailed` and `DeadlineExceeded` as unknown and `Stale` as
proof that nothing ran. A release frees a server's boot address and network
claims only after proof, so a server left armed or running is never
released as untouched.

Two limits remain, both from keeping no journal that outlives the process:

- A site process that restarts inside the 2-minute start window runs the
  operation again from its first step. A restart or power-cycle request
  sent just before the restart can therefore reach the server a second
  time.
- The boot endpoint forgets its windows when it restarts. If the site and
  the endpoint both restart while the server is off with its boot settings
  restored, nothing is left to find, and an install found before its
  deadline ends `Stale` although the disk may have been written.

## Secrets

The site container holds the only API token in the Pod. In local VM mode
the site reads no Secret. In Redfish mode it reads each Device's BMC
credential by name from `fleet-site-credentials`, and its own media service
identity from `fleet-site-worker-identity`. In hardware mode it reads no
Secret through the API: its BMC credentials are mounted files. Boot tokens and seeds stay in
the site store; the lab's read-only `fleet-multiplane store` view leaves
them out.
