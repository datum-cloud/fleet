# Redfish-mode acceptance with the DMTF Redfish Interface Emulator

This opt-in mode of the [multi-plane acceptance](multiplane.md) replaces the
site's libvirt path with the Redfish workers
(`internal/site/redfishwork`). The site process reaches two lab VMs only through
the DMTF Redfish Interface Emulator and a small lab-only adapter. Everything else
is the same pipeline:

- native Milo project APIs;
- the allocator and [Device custody](../development/device-custody.md),
  with the coordinator running on the workstation;
- Karmada delivery and reflection;
- one Flux-owned [site process](site-execution.md).

Status: the Redfish workers are **implemented and verified** by unit tests,
including against TLS BMC stubs. The multi-plane Redfish run on the single
site process is **implemented and not yet run end to end**.

It is a **local MVP proof**, not hardware qualification. No physical server, BMC,
vendor Redfish implementation, UEFI firmware or production secret store was
involved. The lab BMC serves TLS with a key generated for each run, but that key
is not a vendor certificate. See [what remains
unqualified](#limitations-and-physical-hardware-readiness).

```sh
task multiplane:redfish-acceptance
# equivalent:
FLEET_MULTIPLANE_INOTIFY=1024 hack/multiplane/run.sh --redfish
```

Prerequisites, exit codes, the state and evidence layout, `--keep`,
`--leave-running`, `stop.sh` and `teardown.sh` are those of the
[multi-plane harness](multiplane.md#run). Redfish mode also needs network access
to GitHub release archives, Docker Hub and PyPI to build the lab BMC image.

Redfish mode also runs in [CI mode](multiplane.md#ci-mode), as the `redfish`
job of the `multiplane-acceptance` workflow, with the lab targets under KVM.
Status: implemented, not yet verified under KVM.
The lab adapter defines and starts a target only while the site runtime
publishes the accelerator the adapter was given, and evidence requires every
QEMU command line of target A to show it. KVM on a cloud runner is its own
qualification target, separate from the Colima runs below and from physical
hardware.

## Upstream emulator and provenance

| Item | Pin |
| --- | --- |
| Project | [DMTF Redfish-Interface-Emulator](https://github.com/DMTF/Redfish-Interface-Emulator), BSD-3-Clause |
| Version | Release `1.2.2` (2025-09-12), commit `5f51d8ac48e46665a2a85242434f125aa7b25172` |
| Source archive | `https://github.com/DMTF/Redfish-Interface-Emulator/archive/refs/tags/1.2.2.tar.gz`, SHA-256 `acee609abaedaf123b56e7ca5b2534da94bdee6fc1183dde72699c30d63de79f`, verified by `hack/redfish-lab/upstream.sh` before extraction |
| Python | `python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c` |
| Python packages | Exact versions with every PyPI file hash in `hack/redfish-lab/requirements.lock`, installed with `pip --require-hashes --no-deps` (Flask 2.3.3, Werkzeug 2.3.8, Flask-RESTful 0.3.10 and their dependencies). Upstream's `requirements.txt` lists names only. |
| libvirt client | Debian `libvirt-clients` from apt, used only by the adapter. This apt resolution is not reproducible, the same caveat as the site image. |

The 1.2.2 release was 14 months old at integration and is the newest release.
The emulator tree is copied into the image **unmodified**. Configuration comes
from Fleet files: `emulator-config.json`, an infragen `populate-config.json`
with one chassis and two Systems, `targets.json` and `firmware.json`. The image ID, its registry
digest and the archive provenance are recorded in `evidence/image-id` and
`evidence/redfish-upstream.json`.

**No OpenStack component is used.** The image contains no Sushy, sushy-tools,
Ironic or VirtualBMC. Fleet's Redfish client is built on gofish
([BMC client library](#bmc-client-library)). `hack/multiplane/test-redfish.py`
fails if any of these names appears in the lock file, adapter or image
definition.

### What upstream provides and what the adapter adds

Inspection of the 1.2.2 source found these limits:

- `ComputerSystem.Reset` only rewrites an in-memory `PowerState`.
- A System PATCH accepts only `Name`, `HostName`, `AssetTag`, `SerialNumber`
  and `UUID`, so it rejects `Boot`.
- `flask_httpauth` is listed but never used, and `AccountService` hard-codes
  accounts. **No request is authenticated.**
- `DELETE /redfish/v1/reset` resets the whole emulator.

The adapter is `hack/redfish-lab/fleet_lab_adapter.py`. It imports the upstream
`emulator` module into the same Flask process and registers request hooks; it
does not fork or patch upstream files.

| Concern | Served by |
| --- | --- |
| Service root, Systems collection and members, Chassis, Managers, ActionInfo, routing and JSON serialization | Upstream, unmodified |
| TLS on port 8443 with a certificate and key from a mounted Secret, generated for each run | Adapter |
| HTTP Basic authentication against a mounted credential (the service root stays anonymous, per the Redfish specification) | Adapter |
| `ComputerSystem.Reset` with `On`, `ForceOff` and `ForceRestart` applied to one exact persistent libvirt domain per System | Adapter (replaces upstream's in-memory handler for the two lab Systems) |
| `PowerState` read from libvirt on every System read | Adapter |
| `Boot` source override (`Pxe` or `Hdd`, `Once`), kept in NVRAM state in the Pod's scratch volume and consumed at power-on | Adapter |
| `LastResetTime`, set for each System when the adapter first starts, kept in the Pod's scratch volume, and moved forward each time a reset starts the domain or, for a power-on that waits for media, when the reset is accepted | Adapter |
| `ResetType` and boot `AllowableValues` narrowed to what the adapter implements; System `UUID` and `SerialNumber` set from the lab target | Adapter |
| A `Storage` collection with one Drive per System: the target's 2 GiB emulated NVMe drive with its fixed lab serial number. Upstream's `SimpleStorage` reports only a capacity. | Adapter |
| A read-only `UpdateService` and `FirmwareInventory` from `firmware.json`, synthetic versions upstream does not serve, so a commissioning plan's firmware baseline can be checked | Adapter |
| Definition of the lab domains and the provisioning network, re-created with the same identity if the runtime loses them | Adapter |
| Append-only request audit: method, path, status, principal class, client User-Agent, ResetType, boot override, effect and fault. It never records bodies or credentials. | Adapter |
| `DELETE /redfish/v1/reset` and non-Redfish paths | Refused by the adapter |
| Bounded lab faults from a fault file: one-shot `reject-auth`, `drop-response` (any applied reset, response withheld) and `drop-request` (response withheld, reset never applied); and, until cleared, `hide-reset` (a reset type), `hide-reset-time`, `swap-identity` (the System reports another UUID) and, in UEFI mode, `require-owner-guid` (a boot certificate POST without `Oem.Ami.OwnerGuid` answers 400 with the exact `PropertyMissing` body one AMI MegaRAC BMC was seen to send, and a certificate enrolled with an owner echoes it) | Adapter, lab only |

`hack/redfish-lab/test_adapter.py` runs inside the built image, with the real
upstream emulator and a fake `virsh`, in the `bmc-self-test` phase.

## Topology on the selected cell

```text
        Pod fleet-site (Redfish overlay of config/site/services)
 libvirt (privileged)                  bmc (unprivileged, all caps dropped)
   libvirtd + QEMU      <-- libvirt socket -- DMTF emulator 1.2.2 + lab adapter
   lab-target-a  lab-target-b                 ^  Redfish over TLS (pinned key), Basic auth
   (scratch disks, serial capture)            |  Service 10.96.0.81:8443
        | firmware DHCP/iPXE (static)         |
        v                                     |
 site: boot service, per-MAC chain, artifacts, and the Redfish workers
       in-memory site store, console capture read-only, per-Device credentials
 report-relay: forwards installed servers' first-boot reports
```

| Component | Owner | Holds |
| --- | --- | --- |
| `libvirt` container | Flux `fleet-site-services` (Redfish overlay) | libvirtd and QEMU; creates the two 2 GiB target disks in a scratch volume (`lab-disks`) and the console capture directory (`lab-console`) |
| `bmc` container and `fleet-site-bmc` Service (fixed ClusterIP `10.96.0.81`, port 8443) | Flux `fleet-site-services` | The emulator and adapter; the libvirt socket, NVRAM and audit (`bmc-state`), the credential Secret and the TLS Secret. No API token |
| `fleet-site-bmc-credentials` and `fleet-site-bmc-tls` Secrets | Created by the harness in the `redfish-enroll` phase; in no source revision or Flux inventory | A synthetic username, a random 256-bit password and a TLS key and certificate generated per run |
| One credential Secret per Device in the `fleet-site-credentials` namespace, named `bmc-` and 20 hex digits of the Device's SHA-256, labelled `fleet.datumapis.com/bmc-credential` | The harness, in `redfish-enroll` | The same username and password, and `tlsPublicKeySHA256`, the digest of the run's BMC key: each Device's approved pin. This follows the [BMC discovery](bmc-discovery.md) contract. The site process gets the Secret of the Device an assignment names |
| `site` container | Flux `fleet-site-services` | The site process: the Redfish workers and the boot service. **No libvirt socket**, no lab disks |

Every volume in the Pod is an `emptyDir`, a ConfigMap, a Secret or the
projected token. Replacing the Pod discards the target disks, the NVRAM, the
BMC audit and the console capture along with the site store.

Flux selects the overlays with the same source revision: in Redfish mode the
staged cell environment points `fleet-site-base` and
`fleet-site-services` at `config/site/redfish/*`. The
ownership audit covers the BMC Service.

### Lab targets: identity before allocation

| Target | Redfish System | UUID | NIC MAC / lease | Device | Role |
| --- | --- | --- | --- | --- | --- |
| A | `System-1` | `7f3d0c2e-…-0a1b2c3d4e0a` | `52:54:00:77:01:0a` / `.10` | `fleet-provider/synthetic-device-central-01` | The only published capacity |
| B | `System-2` | `7f3d0c2e-…-0a1b2c3d4e0b` | `52:54:00:77:01:0b` / `.11` | `fleet-provider/synthetic-device-central-02` | Enrolled at the site only, never a Device: it shares the lab BMC's key; proves target isolation |

The disks, domain UUIDs and MACs exist before any allocation. Each installation
or cleanup reuses target A's single persistent disk. The site enrollment is an
explicit Device-to-System mapping in the worker template, with each target's BMC
endpoint, System Id, UUID, disk size and console capture name. Target A's boot
NIC MAC is a Device inventory fact, seeded from the lab's VM definitions. The
lab sets `"dhcp": "static"` because its dnsmasq leases are fixed; see
[Boot network](boot-network.md) for synchronized DHCP. Before any request, the
worker checks the enrollment against the admitted snapshot.

## Redfish worker contract

The Redfish workers (`internal/site/redfishwork`) run on the [site framework for
Device custody](../development/device-custody.md#site-execution-increment-b).
The framework owns the per-Device fence, the journal, the credential lookup, the
TLS pin and identity checks, the deadline and result delivery. A worker has no
libvirt client or lab dependency. A Redfish site refuses a libvirt URI and a
mounted libvirt socket, so a Redfish worker has no hypervisor fallback.

**Credential, pin and identity (GETs only).** Before any effect, the framework
reads the Device's own credential Secret and connects only to the key its
approved pin names. It walks the service root to the Systems collection and
reads every member. Exactly one member must carry the enrolled UUID, and it must
have the enrolled Id. A member with the enrolled Id and another UUID is a
renumbered or swapped target and is refused. The reset target and ActionInfo must
belong to that System. `On`, `ForceOff`, `Pxe` and `Hdd` must be advertised, and
`Once` too when the System advertises its enabled values. It never follows
redirects or `@odata.id` paths outside `/redfish/v1`. A rejected credential, a
missing capability or an identity mismatch sends nothing.

**BMC client library.** See [BMC client library](#bmc-client-library) for
which requests go through gofish and which helpers are deliberately not used.

**Exact inputs before effects.** The assignment carries the operation's inputs
exactly as admitted, with their digest, the fence and the snapshot. The framework
checks the digest, the fence and the enrollment, and journals each step before it
sends it. The worker records a boot admission with a random receipt and
capability and a 20-minute window, at the operation's fence.

**Phases.** An install is a network-boot installer phase (`Pxe`) followed by a
disk-boot phase (`Hdd`). A wipe is one network-boot phase. Each phase proceeds in
order:

1. Power off if needed. This is safe to repeat, because nothing of the phase has
   booted.
2. Arm a one-time override. This is safe to repeat.
3. In synchronized DHCP mode, wait until DHCP applied the reservation. See [Boot
   network](boot-network.md).
4. Journal `<phase>-power-on`, then `POST Reset On`.
5. Wait for exactly one console receipt, and for a network boot, the boot
   server's delivery evidence, and power off.

**Lost responses and recovery.** HTTP success is never evidence. Power-on is the
only step that is not sent again: after a lost response, a worker that takes
the assignment up again in the same site process observes whether the boot
began. A restarted site has no journal and runs the assignment from its
first step. Any sign of a boot counts: power not
`Off`, a consumed one-time override, a boot delivery for the operation, or a
receipt. With no sign, the operation ends `Failed` and nothing is sent again. The old
executor sent `On` again, up to a small budget, when the server was still off and
armed after a settle window; the workers do not.

**Completion.** A phase completes only with exactly one console line
`FLEET-INSTALLED:<receipt>`, `FLEET-DISK-BOOT:<receipt>` or
`FLEET-WIPED:<receipt>:<disk bytes>`, and power `Off`. A second identical receipt
means a duplicate execution and fails rather than succeeding. The installer
phase also requires completed boot deliveries of the script, kernel and initrd;
boot admission then closes. A finished assignment is not readiness; see the
[authority and failure contract](site-execution.md#authority-and-failure-contract).

**Lab drives are emulated NVMe.** Each Redfish lab target has one QEMU NVMe
drive with a fixed serial number, attached with QEMU arguments because the lab's
libvirt has no NVMe disk bus. libvirt therefore neither labels nor chowns the
disk file, which works because the lab's libvirt runs QEMU as root with no
security driver. libvirt 9.0 starts QEMU with `-boot strict=on` and gives the
network interface boot index 1 for a network boot. The drive has boot index 2,
so a network boot still goes first and a disk boot finds the drive. The installer and wipe
environment use the NVMe drive when one exists and the virtio disk otherwise,
which is what local VM targets have.

**Cleanup uses a booted environment.** The wipe environment is the same pinned
kernel and initrd with `fleet.mode=wipe`. It zeroes the whole disk with `dd`,
drops caches, compares every byte with `/dev/zero` and only then prints its
receipt. The harness independently hashes target A's disk file as all zeroes
after the final cleanup. This is **logical test cleanup of a virtual disk, not
media sanitization**: it does not address SSD remapping, over-provisioning, HPA
or DCO areas, firmware caches or crypto-erase.

## BMC client library

`internal/redfish/client.go` uses
[gofish](https://github.com/stmcginnis/gofish) **v0.27.0** (2026-10-05, the
newest release at adoption, BSD-3-Clause, no transitive module dependencies). It
replaced the handwritten `net/http` request helper and the `map[string]any`
decoding of the service root, Systems collection and ComputerSystem. The
Redfish workers call its `Discover`, `Identify`, `Observe`, `SetBootOnce` and
`Reset` methods. The site framework owns validation, the journal, sequencing,
recovery and results.

**What gofish provides here:**

- the HTTP client: basic authentication, JSON requests and Redfish error
  decoding (`schemas.Error` status codes);
- typed `ComputerSystem` decoding: `Id`, `UUID`, `@odata.id`, `PowerState`,
  the boot override and its target `AllowableValues`, and the ETag;
- Systems collection walking, including `Members@odata.nextLink` pages. The
  previous client read only the first page, so a duplicate UUID on a later
  page went unseen; discovery now reads every page, and a partially read
  collection fails discovery.

**What Fleet still does itself, and why:**

- **Transport guard.** Every request passes a Fleet `RoundTripper`: the
  configured scheme and host only, paths under `/redfish/v1` without `..`, no
  query on a mutation, `OData-Version: 4.0`, and a 1 MiB response bound. A
  link returned by the BMC cannot send the credential elsewhere. Redirects are
  never followed. The environment proxy is not used, so the credential goes
  only to the enrolled endpoint. `NewPinnedClient` verifies a BMC by the SHA-256 of
  its leaf public key instead of the system trust store, through the same guard.
  [BMC discovery](bmc-discovery.md) and the site workers both use it, with the
  Device's approved pin. The endpoint must still be a literal `http(s)://IPv4:port`.
- **Identity and capability checks.** These are unchanged: one UUID match
  across all members with the enrolled Id, a reset target and ActionInfo on
  that System, and `On`, `ForceOff`, `Pxe`, `Hdd` and `Once` checked against
  advertised values.
- **ActionInfo and Reset annotations.** gofish keeps the reset target, the
  ActionInfo link and the `BootSourceOverrideEnabled` allowable values in
  unexported fields, so Fleet reads them from the System's raw JSON.
  ActionInfo is decoded leniently: gofish's typed `ActionInfo` rejects the
  DMTF emulator 1.2.2 document, whose `"Required": "true"` is a string.
- **Error classification.** Errors collapse to credential rejected,
  unsupported, identity, precondition failed, HTTP status, or
  transport/unreadable response. They never carry a URL, header or response
  body.
- **Mutations.** Each is exactly one request, issued through gofish's raw
  `PatchWithHeaders` and `PostWithHeaders`. Audited gofish helpers that are
  **not** used:
  - `ComputerSystem.SetBoot` sends a second PATCH to the `@Redfish.Settings`
    resource when the first fails, which could be a lost response.
  - `ComputerSystem.Reset` (via `PostWithTask`) resends without `If-Match`
    after a 412.
  - Sessions (`CreateSession`) would be a BMC mutation with its own lifetime
    and cleanup. Basic authentication is used instead, as before.

  The boot override PATCH now carries `If-Match` with the ETag observed
  immediately before it, when the BMC returns one. A 412 is reported as
  `ErrPrecondition` and not retried. The operation stays Unknown before the
  boot is requested, and the next attempt re-observes and re-arms; this is
  pre-boot and idempotent, as before. Reset POSTs carry no `If-Match`. A 202
  task monitor is not followed: power and boot state are observed, as before.

**bmclib was evaluated and not adopted.** bmclib v2.3.5 (2026-03-22, the
newest release) was rejected for these reasons:

- It pins gofish v0.20.0, whose API is incompatible with v0.27.0, so both
  libraries cannot be used together.
- Its Redfish provider selects a System by index or name, not by UUID.
- Its `SystemBootDeviceSet` retries a failed PATCH with fewer fields.
- `SystemPowerOn` skips the request when the System already reports `On`.
  This is incompatible with Fleet's recorded-request recovery.
- Its `bmc` power facade tries the next provider after an error.

Its vendor providers (Dell, Supermicro, ASRockRack, OpenBMC, IPMI) target BIOS,
firmware and virtual-media work that the workers do not perform. **No
vendor-specific compatibility is added by this change.** It reuses a
maintained Redfish client and schema model. It also fixes collection paging
and adds `If-Match` on the boot override.

**Known compatibility risks to qualify:**

- **Strict decoding.** gofish decodes the whole ComputerSystem strictly. A
  vendor property with an off-schema type fails discovery and observation as
  "unreadable response", with no effect issued. The emulator's System decodes
  cleanly.
- **`If-Match` rejection.** gofish documents that some BMCs reject `If-Match`
  on some endpoints, for example Dell iDRAC10. On such a BMC arming fails
  visibly as Unknown instead of sending an unconditional PATCH. Changing that
  is a per-vendor decision for qualification.

## Synthetic credentials and networking

These are documented lab seams, not production designs:

- **Credential and transport.** HTTP Basic over TLS. The harness generates one
  synthetic username, password and TLS key for the run. The adapter serves that
  key. Each Device has its own credential Secret, which holds the shared username
  and password and the key's digest as its approved pin. A worker connects only to
  that key, so a different key aborts the handshake before any credential is sent.
  The lab seam is that one key and one account serve both targets. There is no
  rotation, vault or per-BMC account. The Secrets are never in Git, a source
  revision or evidence. The harness keeps the password in a `.token` file so the
  evidence secret scan covers it. Worker and harness logs print outcome classes
  only.
- **Provisioning network.** The adapter defines one static libvirt network.
  dnsmasq gives each enrolled MAC a fixed address and the same boot file. That
  iPXE script chains to `/pxe/${net0/mac:hexhyp}/boot.ipxe`. The boot service
  serves a script only to the MAC of a retained operation with open admission.
  The MAC is routing information, not authentication: a peer on this network
  could impersonate it during the window, and the capability URLs travel in
  clear.
- **Receipts.** The worker reads the target's serial-console capture read-only,
  as a stand-in for serial-over-LAN or an installer callback. It is observation,
  not control.
- **Isolation.** The site container has no libvirt socket, lab-disk mount or
  `FLEET_LIBVIRT_URI`, and runs with `FLEET_SITE_PROVIDER=redfish`. Evidence
  checks the deployed container.

## Synchronized DHCP mode

`hack/multiplane/run.sh --redfish --synced-dhcp` runs the same Redfish
acceptance with the site's synchronized DHCP instead of the static leases. It
exercises boot addresses, reservations and Kea end to end in the lab:

- **No lab DHCP.** The lab BMC defines the provisioning network with
  `FLEET_LAB_DHCP=synced`: the same bridge and NAT, with no `<dhcp>` element, so
  libvirt starts no dnsmasq.
- **Kea on the bridge.** The bridge lives in the runtime Pod's network
  namespace, so Kea and `fleet-dhcp-sync` run as two more containers in that
  Pod (`config/site/redfish/synced/services`). Kea is Debian's
  `kea-dhcp4-server` from the site image, which is native to the arm64 lab;
  ISC's image is amd64 only. Kea is not privileged: it adds only `NET_RAW` and
  `NET_BIND_SERVICE`. It listens on `fleetpxe0` with a raw socket, has no pool,
  and keeps its leases in a scratch volume. The production component differs:
  its Kea answers relayed requests on a UDP socket and adds only
  `NET_BIND_SERVICE`. The synchronizer reports as the one
  fixed instance `lab-kea`. In production Kea runs in a central cluster behind the site's
  relays; the lab has no WAN link or relay, so its Kea sits on the emulated
  site's bridge instead. The feed, the reports and the gates are the same.
- **Feed.** The `dhcp-feed` container from `config/site/dhcp/feed` runs beside
  the boot service over TLS. Redfish enrollment generates the synchronizer
  token and a self-signed feed key per run, as Secrets in `fleet-site`, never
  in Git or evidence.
- **Worker mode.** `config/site/redfish/synced/graph` sets the worker
  enrollment's `dhcp` to `synced`, with `lab-kea` as its one expected DHCP
  instance, so every network boot needs a boot address and waits for Kea to
  apply and withdraw its reservation. The feed reads the same enrollment from
  a ConfigMap in `config/site/redfish/synced/services`.
- **IPAM.** Boot addresses come from the real IPAM service, described below.
  Fleet's own code claims, checks at admission and releases the addresses.
  The static leases (.10 and .11) are outside the range IPAM allocates.

### IPAM in the lab

Synced mode runs IPAM (`milo-os/ipam` v0.6.0) on the platform cluster, beside
the provider project's Milo API. It is set up the way the platform runs it:

- **Published manifests.** The `ipam-apiserver` Flux layer reconciles IPAM's
  published Kustomize bundle (`oci://ghcr.io/milo-os/ipam-kustomize`, its
  `base`). The bundle and the IPAM image are pinned by digest. The lab changes
  only four things: the serving key is a Secret instead of a cert-manager CSI
  volume, authentication and authorization go to the provider Milo API, quota
  is off, and it runs one smaller replica.
- **Its own PostgreSQL.** The `ipam-system` layer runs a single PostgreSQL
  17.10 StatefulSet, pinned by digest, in IPAM's namespace. IPAM owns this
  storage. Fleet adds no database and never connects to it. IPAM's own
  PostgreSQL component is not used because its chart version and image float.
- **Aggregated through Milo.** The provider Milo API runs its aggregation layer
  with a front-proxy client key and a CA that bootstrap generates per run.
  Bootstrap registers the `v1alpha1.ipam.miloapis.com` APIService in that API.
  Milo proxies project requests
  (`/apis/resourcemanager.miloapis.com/v1alpha1/projects/provider/control-plane/apis/ipam.miloapis.com/...`)
  to IPAM, forwarding the caller and the project extras
  (`iam.miloapis.com/parent-{api-group,type,name}`) as `X-Remote-*` headers.
  IPAM trusts that CA for the headers. It sends TokenReview and
  SubjectAccessReview to the same Milo API with its own static token, which is
  in `system:masters` like the platform's IPAM client identity. The static-token
  RBAC that bootstrap writes therefore decides what each Fleet identity may do
  in IPAM.
- **Availability seam.** On the platform, Milo's controller-manager marks a
  remote APIService `Available`. The lab runs no controller-manager, so
  bootstrap sets the condition once Flux reports IPAM's apiserver Ready.
- **Quota off.** The lab Milo API serves no quota API, so IPAM runs with
  `ENABLE_QUOTA=false`. Claims are not counted against any quota, which the
  platform does count.
- **Fixtures.** In the provider project, bootstrap creates the `lab-provisioning`
  IPClass (IPv4, Private, /32 only, reclaim Delete). It also creates an IPPool
  for 192.168.77.0/24 scoped to the lab Location, which reserves the first 100
  and last 56 addresses, so IPAM allocates only .100–.199. Kea's base subnet is
  the same /24 with the bridge at .1.
- **Credentials.** Bootstrap generates IPAM's Milo token, serving key, database
  password and kubeconfig per run and enrolls them as Secrets in `ipam-system`.
  None is in the source or the evidence. `evidence/ipam.json` records the
  running image digest, the APIService condition, the class and the pool.

The `redfish-dhcp-synced` phase runs after `boot-denials` and writes
`evidence/redfish-dhcp.json`. For the whole acceptance run, a background
sampler (`redfish_steps.py ipam-watch`) reads every IPClaim and IPAllocation in
`fleet-provider` every two seconds. Those records outlive the claims, which
are gone by the time the phase runs. A failed read is recorded as such, never
fatal, and the phase requires the sampler's last state to be under a minute
old. The phase fails unless:

1. every installation and wipe carried a boot address from its own claim
   (`<operation>-boot`), within .100–.199;
2. for each operation that ran at the site, while its boot was open, IPAM
   recorded that claim Bound to the operation's address and naming an
   IPAllocation, and that allocation names the claim back and holds exactly
   the address as a /32. If IPAM could not be read for the whole window,
   samples just before and just after it must show the same allocation, with
   only failed reads between;
3. each operation that ran at the site published the snapshot's boot MAC at its
   address, and Kea reported serving it after that boot opened and reported it
   withdrawn later;
4. for every operation that powered on for a network boot, Kea leased the boot
   MAC that operation's address during that operation's own boot window, and
   at least two installations and two wipes did. Every lease Kea granted falls
   in the boot window of an operation whose claim IPAM held that address for,
   and no lease is a static or out-of-range address;
5. after both releases, no IPClaim and no IPAllocation remain in
   `fleet-provider`, and the pool reports 156 of 256 addresses allocated: its
   reservations and nothing else;
6. the lab network has no `<dhcp>` element and no dnsmasq runs; and
7. Kea's last report serves nothing.

The second installation is consumer B's, on the same server after consumer
A's release. It gets its own claim and reservation, and its firmware leases
that address from Kea, but the failure scenarios withhold its boot script and
hold it at its deadline, so it never installs. Both release wipes boot and
complete. IPAM's first-fit allocation hands a released address out again, so
freshness is judged by claim, allocation, lease and report times, not by
address.

What the lab proves: Fleet's requesters, admission check and release
verification work against the real IPAM API through Milo's project routing and
aggregation, and Kea serves only addresses IPAM allocated to each operation's
own claim. What it does not prove: quota, Milo's OpenFGA-backed IAM (the lab
uses static-token RBAC), IPAM's high-availability deployment, pool exhaustion
through IPAM (unit tests cover how Fleet handles a 507 `Exhausted`), and
anything about a physical site's IPAM pools.

The mode is implemented and its offline checks pass. No synced run has passed
yet.

## Acceptance phases

`hack/multiplane/acceptance-redfish.sh` runs every scenario of the
[libvirt-mode sequence](multiplane.md#acceptance-phases) through the same
federation path, with these differences.

**Before topology:**

- `bmc-upstream` fetches and verifies the pinned archive;
- `bmc-image` builds the lab BMC image;
- `bmc-self-test` runs the adapter self-test with no network.

**Before Flux installs the site:** `redfish-enroll` creates the
synthetic credential and TLS Secrets, one credential Secret per Device, and the
fixture enrollment. The coordinator runs on the workstation
(`hack/multiplane/coordinator.sh`), and a separate discovery identity writes
fixture discovery for the lab Devices. Real BMC discovery is not part of this run.

**Redfish phases:**

| Phase | What it proves |
| --- | --- |
| `redfish-baseline` | Both target disks exist and neither target was ever started; records target B's disk digest |
| `redfish-discovery-faults` | Uses the real emulator through `fleet-multiplane redfish-probe` and the production discovery code. Each enrolled System is discovered exactly. A wrong credential exits 10. Target A's Id with target B's UUID, or an unknown UUID, exits 12. An injected unadvertised `On` exits 11. A TLS key other than the pin exits 13 and reaches no request. Every probe carries one run-scoped User-Agent, and the checks read only audit entries with it, so discovery or a worker reading the same BMC with the same credential cannot change the result. Those entries are GETs only. |
| `redfish-commission-mark` | The commissioning's burn-in is target A's one effective `On`, with one passed receipt and no effect on target B |
| `complete` | The site publishes the install's `Succeeded` result |
| `release-wiped` | Right after consumer A's ordinary release: the release's own first wipe, not a recovery's, `Succeeded`, target A's disk hashes as all zeroes, custody is free, no recovery exists, and target B is unchanged |
| `deadline-admit`, `machine-delete`, `deadline-failed`, `deadline-released` | After the wipe and reuse, consumer B's installation runs under the lab installation deadline with the lab boot hook armed. Its `On` is sent and its installer is never served. The Machine is deleted mid-install, the installation ends `Failed` at its deadline, and custody keeps the Device for the release. The release wipe powers the target off and frees the Device. |
| `boot-denials` | Closed per-MAC scripts and capabilities of all four operations, target B's MAC and unknown identities are denied over the live boot Service |
| `recycle-machine`, `reallocate-b`, `install-b` | A later cycle of the same server. Consumer B's customer creates a new Machine, which is allocated and installed, so target A's disk holds data again. |
| `release-strand` | The new Machine's release runs with the lab BMC hiding `On`. The site refuses each release wipe before any effect or journal step, and the release stops `WipeFailed` after three steps. Custody keeps the Device for the release, and ServerStatus reports the server stranded. The fault is then lifted. |
| `release-recovery-stale` | The recovery operator creates a DeviceReleaseRecovery with a stale expected fence. It ends `Failed` with `HolderChanged`, and no wipe or BMC request follows. |
| `release-recovery` | The recovery operator creates a DeviceReleaseRecovery from custody's holder and fence. The release controller runs at most three wipes marked with the recovery. The recovery ends `Succeeded`, target A's disk hashes as all zeroes, custody is free, the allocation is `Released` with the `Recovered` condition, and ServerStatus no longer reports the server stranded. Target B's disk, QEMU starts and BMC requests are unchanged. |
| `release-recovered` | The release publishes the new Machine `Released` |
| `redfish-isolation` | Target B: unchanged disk digest, no QEMU start, no console line, no mutating Redfish request. Target A: disk hashes as all zeroes, and no domain is running, Exports the BMC audit. |

The final `evidence` phase adds these independent checks in Redfish mode:

- **Console.** Target A's console holds exactly one receipt line per boot, in
  operation order: install, disk boot, wipe, wipe, install, disk boot, wipe.
  The first two wipes are consumer A's and B's release wipes, and the last is
  the recovery's; the stranded release's refused wipes sent nothing. B's
  failed installation prints none.
- **QEMU.** libvirt's append-only log shows exactly eight starts of target A
  after the commissioning's, in the boot order network, disk, network,
  network, network, network, disk, network (read from `bootindex`), and none
  of target B.
- **BMC audit.** Exactly eight effective `On` requests after the
  commissioning, all to System-1, and one journaled power-on step for each.
- **Kubernetes.** The site container selects the Redfish provider with no
  hypervisor mount or URI, the site Pod never restarted, and no volume claim
  exists.

Redfish-specific evidence files are `redfish-upstream.json`,
`redfish-enrollment.json` (no password), `redfish-discovery-faults.json`,
`redfish-isolation.json`, `redfish-audit.jsonl`, `release-wiped.json`,
`release-strand.json`, `release-recovery-stale.json` and
`release-recovery.json`. `summary.json` records the
`physicalHardware`, `physicalBMC`, `vendorRedfishQualified`, `bmcTLS` and
`mediaSanitization` flags as `false`.

## Virtual media suite (prototype)

A prototype of virtual media, the second boot delivery method proposed in
[#227](https://github.com/datum-cloud/fleet/pull/227), built to the
product owner's revision of that contract. It runs as its own Redfish-mode
suite:

```sh
task multiplane:media-acceptance
# equivalent:
FLEET_MULTIPLANE_INOTIFY=1024 hack/multiplane/run.sh --redfish --virtual-media
```

Status: **implemented and verified by unit tests**. The end-to-end record is
in the pull request that adds it. Network boot is unchanged behind the same
seam; the regular Redfish suite above covers it.

### How an install works

1. The Metal provider selects the first method in the site's order the
   server is qualified for. The installation records the method, the central
   media service, the address mode and the two phase windows. Admission
   checks them again under the custody update.
2. The worker renders a config medium with a fresh report token and salt,
   and opens the operation's window at the central media service. The
   service opens it only while custody names that operation active at that
   fence.
3. The worker ejects any leftover media, inserts the boot and config media,
   reads both URLs back by digest, sets a one-time boot from CD and powers
   the server on. The BMC accepts each insert, then fetches the medium over
   HTTPS it verifies.
4. The installer installs the image, reads the bootstrap payload back from
   disk, and powers off. It reports nothing.
5. The worker boots the installed disk once. At first boot the installed OS
   brings up its data network and posts its report over HTTPS, verifying the
   media service: the report token, the boot medium's content digest and the
   salted bootstrap digest.
6. The worker takes exactly one report with the token and the expected
   digests before the report deadline. It then closes every window of the
   Device, ejects every device, and proves release from the BMC (every
   device empty, no override) and the media service (no open window, no
   transfer in progress, no reused token).

Any step that was sent and cannot be proven ends the operation `Failed`,
after an attempt to undo delivery that is never proof. A window the
media service refuses outright also ends the operation `Failed`.

A site may stop offering a method at any time: new operations no longer
select it, and a running one finishes with it. The serial
console is diagnostics only and never carries a token.

The deadline is the sum of the fetch window, 15 minutes by default, and the
report window, 30 minutes by default. A site may set shorter ones; the lab
uses 5 and 10 minutes. `FLEET_MULTIPLANE_MEDIA_FETCH` and
`FLEET_MULTIPLANE_MEDIA_REPORT` shorten them for a faster runtime, such as
a CI runner's KVM guests. Each failed installation in the suite waits out both windows.

### What is real and what is stubbed

| Part | In the prototype |
| --- | --- |
| Delivery inputs | Real. Each installation records its method and the method's inputs before admission; the input digest pins them. |
| Site declaration | Real. The site enrollment's `fleet-site-delivery` ConfigMap declares the site's methods in preference order. The site process publishes it on each report handoff, and the coordinator and the Metal provider read it there. A change is a source revision, with no coordinator restart. |
| Admission | Real for the site and qualification checks, the settling-hold rule, input consistency and digest-pinned downloads. A machine class cannot restrict methods yet. |
| Qualification | Stubbed. Staff set the `fleet.datumapis.com/qualified-delivery-methods` annotation on the Device. A Device without it is qualified for network boot only. Commissioning will replace it. |
| Central media service | Real windows, fences from custody, media, report endpoint, transfer records and a background sweep that drops config media no window can serve. The sweep skips and counts a window file it cannot read, and goes on. In the lab it runs on the workstation beside the coordinator, on loopback, which lab Pods reach through the runtime's host gateway. Guests reach it through the report relay. |
| Worker authentication | Real. The site presents a client certificate from the site workers' CA. The certificate is its own Secret, `fleet-site-worker-media`, in the `fleet-site-worker-identity` namespace. The site's identity can get exactly that Secret by name, and BMC credential Secrets hold only BMC credentials. Only virtual media reads it: network boot installs and wipes neither read nor need it. The service refuses every window operation from a client with no certificate, or one that is not the site for that Device. |
| BMC | Real Redfish VirtualMedia on the lab emulator: two CD devices, insert over verified HTTPS, eject, readback, one-time boot from CD. As a BMC does, the lab BMC accepts an insert at once and then fetches the medium, so a slow fetch never outlasts the worker's request. A power-on during a fetch answers at once and starts the target once its media are fetched. A medium the BMC cannot fetch stays inserted but is never attached, so the target boots without it and sends no report. |
| First-boot report | Real. The installed lab OS posts it over HTTPS. The customer bootstrap field is refused for virtual media; the sealed simulator store does not change this transport or success criterion. |
| Installer downloads | Admission refuses any download that is not pinned by digest. The config medium lists the pinned downloads, and the first-boot report names each download by the digest the installer fetched. The worker refuses a report whose downloads are not exactly the recorded ones. The lab installer fetches nothing; it reports what its config medium lists. |
| Report source | Real. Each virtual media installation records the Machine's address, which IPAM bound to the operation's own claim. The media service takes the report only from that address, and only inside the site's report ranges; a report from another address in the ranges is refused and recorded, token or not. The path from lab guests to the workstation rewrites their addresses, so guests post to a relay on the lab bridge, which names each guest's address to the service's relay listener in a PROXY protocol header. The service trusts that header only from its configured relays. The installed OS adds its IPAM address beside its DHCP lease and reports from it. The lab proves the service's check, not the network's binding: its relay set is all of loopback, because every lab Pod arrives there, so any lab Pod could name any source and only the report token stops it. Guests cannot reach the relay listener, but on the shared lab bridge a guest can take any lab address, as the stray-source fault does. A real site network, where only the relay or load balancer reaches the relay listener and the data network serves only the Machine its address, still needs verifying. |
| BMCs that do not verify HTTPS | Stubbed. Staff record `fleet.datumapis.com/virtual-media-tls: Unverified`, and admission refuses virtual media for that server. The fallback that mounts only the public medium and fetches bootstrap data with a single-use token is not implemented. |
| Lab data network | The lab provisioning network stands in for the customer's data network. Its firewall lets guests reach the boot Service and the central media service's report endpoint, and nothing else. |
| Addresses | `DataNetwork` only: the config medium carries no address and Fleet assigns none. `Static` needs NSO interface claims, which are not on this branch. |
| Media service client scoping | Weaker than proposed. In the lab every request reaches it from loopback, so it cannot tell the Device's BMC from any other client. |

Talos installs from its ISO by pulling the installer container image that
`machine.install.image` names from a registry, so a Talos image offered on
virtual media must list that image, pinned by digest, as a download. Talos
v1.9.5 installs from a digest-only reference: booted from its metal ISO under
QEMU with `machine.install.image` set to
`ghcr.io/siderolabs/installer@sha256:9e6c6564b870813b0f88032dabf1140fd1157f9ecf8736dfbf8d3df25cb891dd`,
it pulled that reference, installed, and booted the installed disk.

### Suite phases

| Phase | What it proves |
| --- | --- |
| `commission-dispatch` to `commission-settle` | As in the Redfish suite, target A passes a commissioning, whose burn-in boots it once over the network, so the projector offers its capacity. |
| `media-not-offered` | While the cell declares network boot only, a virtual media installation is refused with `DeliveryMethodNotOffered`. The fence does not change and nothing is delivered. |
| `media-central`, `media-offer`, `media-offered` | The central media service starts with the image's pinned artifacts. A source revision adds virtual media after network boot to the site enrollment, and the coordinator reads it from the cell's report without a restart. Staff record target A as qualified for virtual media only. |
| `media-unpinned` | An installation whose installer downloads an image by tag is refused with `InstallDownloadUnpinned`. |
| `media-arm-corrupt-token`, `media-install-unreported`, `media-failed-report` | The lab BMC's config medium carries another report token. The installed OS's report, from its IPAM address, is refused for its token. Reports posted straight to the service, over IPv4 and IPv6 loopback, come from outside the site's report ranges and are refused for their source. No report is taken, and the installation ends `Failed` at its report deadline. |
| `media-arm-add-download`, `media-install-download`, `media-failed-download` | The lab BMC adds a download the operation never pinned to its config medium; the first-boot report names it, so the report is never verified and the installation ends `Failed`. |
| `media-arm-lost-eject`, `media-install-lost`, `media-failed-eject` | The next installation's report is taken, then the BMC withholds an eject response past the client timeout: `Failed`, release never journaled. |
| `media-arm-stray-source`, `media-install`, `media-stray-address` | A fourth installation succeeds. Its config medium makes the installed OS post its report, with the right token, from another address in the site's ranges first. The media service refuses and records that report, then takes the one from the address IPAM bound to the installation's claim. |
| `media-release-proof` | The BMC reads back both devices empty and no override. The media service reports four windows, none open, no transfer in progress and no reused token, and denies each one live. No config medium is kept anywhere. |
| `media-stale-fence` | For each of the four operations, the media service refuses a window open with no client certificate (401), with another site's worker certificate (403), and as the cell's worker once custody no longer names the operation (409). The site store refuses a media window and step below the stored fence. |
| `media-evidence` | Each taken report carries its operation's digests; target A booted media then disk four times; the console carries no token; target B was never touched. Writes `virtual-media.json`. |

## Offline checks

```sh
go test -race -count=1 ./internal/redfish ./internal/site/... ./cmd/fleet-multiplane ./internal/multiplane
task multiplane:test-harness       # includes hack/multiplane/test-redfish.py
```

The Go tests in `internal/site/redfishwork` use a fake BMC whose fake guest
fetches its script and artifacts from the real boot handler and writes console
receipts. The site framework's tests in `internal/site` run against TLS stubs.
Together they cover:

- an install with both phases and one power-on each, a wipe that checks the
  enrolled disk, bootstrap data the installer must verify on the target disk
  by its salted digest before the disk boot, and bootstrap data refused when
  the site holds no payload
  (`TestInstallationRunsBothPhasesWithOneOnEach`, `TestWipeChecksTheEnrolledDisk`,
  `TestTheInstallerVerifiesBootstrapDataOverRedfish`,
  `TestBootstrapWithoutAPayloadSendsNothing`);
- a worker interrupted in either phase that resumes without a second power-on
  (`TestAnInterruptedWorkerResumesWithoutASecondOn`,
  `TestAWorkerInterruptedInTheDiskPhaseResumes`);
- a server that never powers off ending the step
  (`TestAServerThatNeverPowersOffEndsTheStep`);
- a boot admission open only at the current fence
  (`TestOnlyTheCurrentFenceHasAnOpenBootAdmission`);
- a pin mismatch and an identity mismatch sending nothing
  (`TestPinMismatchSendsNothing`, `TestIdentityMismatchSendsNothing`), and a
  rejected credential, unsupported reset and renumbered or swapped UUIDs, each
  with no effect.

`client_test.go` covers the gofish-backed client against a recording stub:

- discovery across a paged Systems collection;
- a duplicate UUID on a later page refused;
- an unreadable, rejected, foreign or cross-host member refused, with no
  mutation;
- a reset target or ActionInfo off the System, or no `Once`, refused;
- an oversized response refused;
- the boot override sent as one PATCH with the observed `If-Match`;
- a 412 or 500 not retried and never redirected to the Settings resource;
- a Reset that gets 412, 503 or no response before the timeout sent exactly
  once, without `If-Match` or a session;
- an untrusted TLS certificate refused;
- no environment proxy;
- no credential, response body or endpoint in any error.

The workers' fake BMC serves the emulator's string `"Required"` in
ActionInfo.

`test-redfish.py` renders the overlays and a staged Redfish revision with
kustomize and checks the following:

- worker mounts and environment;
- privilege and socket holders;
- enrollment matching `targets.json`;
- variable substitution;
- phase coverage;
- that no fault hook appears in `internal/redfish`;
- source pins, and no OpenStack dependency;
- in synced mode, the IPAM layer's exact inventory, the IPAM bundle and image
  digests, the provider Milo API's aggregation flags, and the IPAM evidence
  matching (a claim's record inside the boot window, an allocation naming it
  back at exactly /32, and each Kea lease belonging to one boot window).

The `ipam-apiserver` layer renders from IPAM's remote bundle, so CI does not
render it. Its inventory in `flux.py` was taken from the v0.6.0 bundle
rendered with the layer's patches. `flux-verify` checks the inventory, the
pinned source and the running image on every live run.

## Limitations and physical-hardware readiness

These differences from physical hardware are known and **not** addressed by this
MVP. They are listed as an explicit qualification checklist:

1. **Real BMC.** Qualify the Redfish workers against at least one vendor Redfish
   implementation. Check ActionInfo and inline `AllowableValues`, the actual
   reset semantics (some BMCs reject `On` while on, or report `PoweringOn`), and
   whether `Once` overrides are consumed at POST. Check ETag/`If-Match`
   behavior on the boot override PATCH (a 412 is never retried
   unconditionally), strict gofish decoding of the vendor's ComputerSystem,
   session (`X-Auth-Token`) authentication and rate limits.
2. **UEFI.** Only legacy BIOS (SeaBIOS) PXE is exercised. Verify
   `BootSourceOverrideMode`, UEFI PXE or HTTP boot, Secure Boot policy and boot
   order persistence.
3. **Receipts.** Replace the read-only console capture with serial-over-LAN or
   an authenticated installer callback, and decide its trust model.
4. **Credentials and transport.** Workers read a per-Device credential Secret
   and connect only to the approved pin, but the lab uses one account and one key
   for both targets. Still open: per-BMC accounts, a credential broker so
   workers never hold a long-lived password, and rotation and revocation of both
   the credential and the pinned key.
5. **Provisioning network.** Synchronized DHCP reservations with served and
   withdrawn evidence are implemented and unit tested
   ([Boot network](boot-network.md)) but not exercised at a site. Still open:
   attachments allocated by Networking/IPAM, a dedicated provisioning VLAN,
   and authentication beyond MAC.
6. **Cleanup assurance.** Use vendor or NIST SP 800-88 sanitization (secure
   erase, crypto-erase, sanitize commands) with verifiable device evidence.
   Distinguish it from this logical overwrite.
7. **Power semantics.** Physical power transitions take longer, may fail and may
   report intermediate states. Revisit the settle window, the outage tolerance
   and the five-minute power-off bound. A worker never sends `On` a second time;
   it observes. Revisit installer and disk-boot power-off as the completion
   signal; a real OS reboots and keeps running.
8. **Fencing and the site store.** Each Device has its own fence and journal in
   the site process's memory. A restart loses them, and recovery from that
   and HA are not designed
   ([known limitations](multiplane.md#known-limitations-of-the-local-mvp)).
9. **Enrollment.** The Device-to-System mapping is a static source value.
   Enrollment trust and attestation of the System identity (beyond Id and
   UUID) are open. Read-only [BMC discovery](bmc-discovery.md) reports
   observed identity into Device status but does not enroll.
10. **Failed operations.** An operation that cannot be proven, for example a
    power-on with no sign that the boot began, ends `Failed` and frees the
    Device. Nothing retries it automatically. The caller submits a new one.

The existing local-MVP limitations also apply: single node, trusted graph and
service authors, and no image upgrade lifecycle.
