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
- **Shutdown.** On a termination signal the site stops every worker, waits
  for each to return, and then exits. A stopped worker stores no result.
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

A manager started with a physical site config routes every Device that no
explicit site names to the cell. The only explicit site is the simulator,
which serves the Devices in the synthetic enrollment when synthetic staging
is enabled. A registered Device is managed without a second enrollment. Mount the
hub kubeconfig privately and the three separate Milo client certificate
directories (`tls.crt`, `tls.key`). The manager's Milo project credential
identifies the provider. Keep the normal discovery and leader-lease flags.
The provider project lifetime is checked before each pass. This enables
custody and capacity projection, not customer allocation or fixture
discovery. With synthetic staging enabled, use the same provider, Device
namespace and certificate paths: one coordinator serves both transports.
Explicit synthetic fixtures never use the physical transport. Registration
and reimport do not request work or commission capacity.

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
[HTTPS OS install](https-install.md). Otherwise it serves no network boot
and installs nothing. With an [enrollment](#enrollment), it also commissions
each enrolled [running host](running-host-commissioning.md) over SSH.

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
Git. The Pod does not start until the three required objects exist.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-site-delivery` | `methods` | The delivery declaration. A hardware site offers none, `[]`, unless it runs the HTTPS install: `[{"method":"NetworkBoot"}]` |
| | `dispatch` | `true` for the site to start delivered assignments; see [dispatch](#dispatch) |
| Secret `fleet-site-bmc` | `<namespace>_<device>.username`, `<namespace>_<device>.password`, `<namespace>_<device>.tlsPublicKeySHA256` | Each Device's BMC credential and the key an operator approved; see [credential names](#credential-names) |
| ConfigMap `fleet-site-enrollment` | `site.json` | The site's [enrollment](#enrollment): the hosts it commissions over SSH and the BMCs behind a gateway of their own. A site with neither supplies `{"site":"<cell>","devices":{}}` |
| Secret `fleet-site-ssh`, optional | `id` | The site's SSH private key, for the enrolled hosts |
| ConfigMap `fleet-site-bmc-proxy`, optional | `url` | One [proxy](#reaching-bmcs) for every BMC connection |

A site that only installs and powers servers enrolls no Device and needs no
SSH key and no proxy. A new server then needs one thing at the site to be
powered: its three keys in `fleet-site-bmc`. An install also needs the
Device's `httpsInstall.source` opt-in in the enrollment. Its BMC endpoint, Redfish System and system UUID come
from the Device, and the BMC key from discovery, through the
[admitted snapshot](#servers-with-no-enrollment).

The HTTPS install adds three optional objects, which the Pod starts without:

- the ConfigMap `fleet-site-https-boot`, the install's settings only;
- the ConfigMap `fleet-site-https-boot-root`, the boot root;
- the Secret `fleet-site-https-boot-token`.

[HTTPS OS install](https-install.md#configuring-a-site) lists their keys.

The environment also patches the `--cell` argument, which the bundle ships
as `replace-with-karmada-member`, to the cell's Karmada member name. An
enrollment's `site` must equal it, or the site refuses to start.

The Secrets are mounted with mode `0400`. The Pod's `fsGroup` gives the
files to gid 65532 and adds group read, so the site process reads them and
no other user in the container can. The site reads the enrollment and the
proxy once, at start; it reads the credentials and the SSH key on every use,
so rotating a Secret, or adding a server's credential, needs no restart. A
changed enrollment or proxy needs one, and so does creating either object
after the Pod started.

The Deployment passes `--config-file`, so the enrollment ConfigMap is
required and the site refuses to start, naming the file, when it cannot read
`site.json`. A missing, misnamed or deleted enrollment therefore never
starts a site that has silently lost its gateway routes and its hosts.
Running with no enrollment is a choice: an enrollment with no Device, or a
site process started with no `--config-file`. Either way the site logs, at
warn level, that it enrolls no Device, knows no BMC gateway route and
commissions no running host.

### Servers with no enrollment

For a Device with no enrolled BMC, the site runs `DeviceInstallation` and
`DevicePowerOperation` on the target the admitted snapshot names:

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
Devices that share a name. The enrollment refuses a Device name enrolled
twice, but that covers only enrolled Devices. For a Device served from its
snapshot, what stands between one Device's credential and another Device's
BMC is the key comparison: the site refuses, before it opens a connection,
when the approved key in the credential differs from the key discovery
recorded for the Device being served. That protects only when the two BMCs
hold different TLS keys. Two BMCs that share one key, as BMCs shipped with
a common factory certificate do, are not told apart, and the username and
password of one would be sent to the other. Use the namespaced names
wherever two namespaces could hold a Device of the same name, and give each
BMC its own key.

Running-host commissioning has no snapshot target: it needs the enrolled
host and its host key.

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

An enrolled BMC with a `bmc.gateway` is dialed at its gateway and never
through the proxy. The proxy and whatever network path it uses belong to the
environment. This repository ships none. No proxy has run against a real
BMC network.

### Enrollment

Every part of a Device's entry is optional, and an enrollment may hold no
Device. Enroll a Device to commission its running host over SSH, or to reach
its BMC through a gateway of its own. The hardware Deployment requires the
file all the same; see [what the environment supplies](#what-the-environment-supplies).

Synthetic values:

```json
{
  "site": "cell-example",
  "devices": {
    "inventory/server-example-031": {
      "bmc": {
        "endpoint": "https://192.0.2.31:443",
        "gateway": "bmc-gateway-031.fleet-site.svc.cluster.local:8443",
        "systemID": "Self",
        "systemUUID": "00000000-0000-4000-8000-000000000031"
      },
      "ssh": {"endpoint": "198.51.100.31:22", "hostKey": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}
    }
  }
}
```

The BMC endpoint and system UUID must equal the Device's recorded endpoint and
identity exactly: the site compares them with each admitted snapshot. A host
key is the fingerprint `ssh-keygen -lf` prints for the host's Ed25519 key, or
for its ECDSA or RSA key if it has no Ed25519 key. An enrollment that pins
another key type on a host that also has an Ed25519 key is refused until it
pins the Ed25519 fingerprint. A Device name is enrolled once, whatever its
namespace, because its credential files may be [named](#credential-names)
for it alone.

A Device with no `ssh` is not commissioned. A Device with no `bmc` takes its
target from the [admitted snapshot](#servers-with-no-enrollment). An `ssh`
host needs its `bmc`, and a `bmc` names all three of its endpoint, System ID
and system UUID.

`bmc.gateway` is optional. It is the `host:port` of a TCP forwarder to that
one BMC, the per-Device alternative to the site's [proxy](#reaching-bmcs).
The site
opens its Redfish connections to the gateway and nowhere else: if the
gateway is down the request fails, and the site does not try the endpoint
directly. The gateway carries bytes only. TLS runs end to end with the BMC,
and the site accepts only the key an operator approved, so a gateway that
forwards to the wrong server is refused before any credential is sent.
`bmc.endpoint` stays the BMC's own recorded endpoint, which the site compares
with each admitted snapshot. A Device with no gateway is dialed through the
site's proxy, or at its endpoint when the site has none.

The site refuses an enrollment in which:

- a gateway is not a plain `host:port`;
- two different BMCs share a gateway;
- two systems of one BMC name different gateways, or only one names any;
- any field is unknown. The site has no SSH relay for BMC connections, so an
  enrollment that still carries `relay` is refused;
- an `httpsInstall.source` is not a canonical IPv4 address, is unspecified,
  loopback or multicast, or is shared by two Devices.

`httpsInstall` is optional. It is the Device's opt-in to the
[HTTPS OS install](https-install.md): it names the address the server
connects from while it installs.
The install enrolls the boot root in the server's `Boot.Certificates` and
powers the server off itself, so the enrollment names neither.

The forwarder itself, and whatever network path it uses, belong to the
environment. This repository ships none.

### How the site reaches a server

| Path | Detail |
| --- | --- |
| Host | One SSH connection as `root`, accepting only the enrolled host key. The workload arrives on that connection. |
| Result | The host's sshd forwards a loopback port back over the same connection. The workload posts its verdict there over TLS, to a certificate made for that run, with a token it received on stdin. No address of the site is reachable from the host. |
| BMC | Redfish to the BMC's own endpoint, or to the Device's `bmc.gateway` when it names one. TLS runs end to end and the client accepts only the approved BMC key. |

Before the first commissioning:

1. Authorize the site's public key for `root` on each enrolled server. The
   server needs `/usr/bin/python3` (3.8 or later) and an sshd that allows TCP
   forwarding.
2. Approve each BMC's key as [BMC discovery](bmc-discovery.md) describes, and
   put that same digest in the BMC Secret.

The SSH key is `root` on every enrolled server. Use a key made for this site,
and remove it from the hosts when the site is retired.

### The first commissioning powers the server off

A running-host commissioning ends with one Redfish `GracefulShutdown` and a
verified `Off`. The first commissioning of a server therefore leaves it
powered off, and its SSH endpoint stops answering. It stays off until a
Device power operation, or a person, turns it on. Commission only a server
that is drained and that may go down, and keep the BMC path independent of
the server: the site reads the BMC once more after the power-off.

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
  snapshot, the fence against the Device's stored fence, and, for Redfish,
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

## Restart

The site store lives in the site process's memory. A restarted site has no
fences, journal or results. If the handoff already carries the result an
earlier process reported for an assignment, the restarted site adopts that
result and does not run the assignment again. Any other assignment the
coordinator still delivers, and has not marked answered, then runs again from
its first step. Replacing
the Pod also stops every guest and discards its disk, boot evidence and
console log.

Nothing recovers work that was in flight. There is no journal to resume
from, no record of which steps reached the hardware, and no protection
against a step running twice across a restart. At an assignment's deadline
the operation ends `Failed`, and custody handles it as it does any missed
deadline.

## Secrets

The site container holds the only API token in the Pod. In local VM mode
the site reads no Secret. In Redfish mode it reads each Device's BMC
credential by name from `fleet-site-credentials`, and its own media service
identity from `fleet-site-worker-identity`. In hardware mode it reads no
Secret through the API: its BMC credentials and SSH key are mounted files. Boot tokens and seeds stay in
the site store; the lab's read-only `fleet-multiplane store` view leaves
them out.
