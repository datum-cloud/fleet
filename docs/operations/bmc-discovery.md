# BMC discovery

The reachability probe reads the service root anonymously. A `403` there is not evidence that the device credential is invalid. The pinned inventory client authenticates its first service-root GET, after verifying the TLS public key. It does not retry a rejected credential or create a Redfish session.

[Operations guide](README.md) · [Physical devices](physical-inventory.md) ·
[Redfish client](redfish-lab.md#bmc-client-library)

`fleet-bmc-discovery` reads what each Device's BMC reports and writes it into
the Device's `status`. It is read-only towards the hardware: it issues Redfish
`GET` requests only, never changes power, boot or any BMC setting, and never
writes a Device's `spec`.

## Implementation status

| Aspect | State |
| --- | --- |
| Code | `cmd/fleet-bmc-discovery`, `internal/bmcdiscovery`, pinning and the read-only inventory in `internal/redfish` (`pin.go`, `inventory.go`). |
| API | `Device.status` schema in `config/components/inventory/crds`, Go types in `internal/api/inventory/v1alpha1`. |
| IAM | `fleet.datumapis.com-inventory-discoverer` role; `updateStatus` and the `status` subresource on the Device ProtectedResource. |
| Packaging | `config/base/bmc-discovery`, published in the `fleet-kustomize` bundle. The binary is in the `fleet` image. |
| Tests | Unit tests and an end-to-end test against an `httptest` TLS Redfish service (see [Tests](#tests)). |
| Hardware qualification | **None.** Not run against a vendor BMC. See [Not yet qualified](#not-yet-qualified). |

## Who writes what

| Surface | Writer | Content |
| --- | --- | --- |
| `Device.spec` | The inventory source (an operator or an importer) | Expected facts: identity, components, `bmc.endpoint`. |
| `Device.status` | BMC discovery only, through the status subresource | What the BMC reported, and how it compares with spec. |

Observed values in status are evidence. `spec.identity` stays the
authoritative, immutable record. A mismatch is reported as a condition and is
never corrected in either direction. Discovery does not fill in MACs or a
system UUID that spec lacks; an importer that wants them reads status and
decides for itself. The optional
[UUID completer](../development/imported-device-uuid.md#complete-automatically)
does that for the system UUID alone, under its own identity.

## Deployment

Discovery runs where the BMC network is reachable, as **one replica with no
leader election**. Two replicas would contact every BMC twice and race on
status. The base uses `replicas: 1` and the `Recreate` strategy, so a rollout
never runs two.

It needs:

- a kubeconfig for **one Milo project**, mounted from a Secret;
- list and watch on Secrets in the namespace where it runs, which must hold
  credential Secrets only (see [Credential namespace](#credential-namespace));
- network reachability to each `spec.bmc.endpoint`. It needs no privilege,
  capability or host networking of its own.

### Standalone Deployment

`config/base/bmc-discovery` contains a ServiceAccount, a namespaced Role and
RoleBinding for Secrets, a ConfigMap generated from `config.yaml`, and the
Deployment. The container runs as UID 65532, non-root, with a read-only root
filesystem, no privilege escalation, all capabilities dropped and the
`RuntimeDefault` seccomp profile. The deploying repository supplies:

| Input | Where |
| --- | --- |
| Namespace | Kustomize `namespace:`. Credential Secrets live here. |
| Image digest | Kustomize `images:`, for `ghcr.io/datum-cloud/fleet`. |
| Milo kubeconfig | Secret `fleet-bmc-discovery-milo-kubeconfig`, key `kubeconfig`. |
| Configuration | A patch of `config.yaml` or the generated ConfigMap. |

The ServiceAccount token is mounted because discovery reads Secrets through
the Kubernetes API. To avoid the token, set `localKubeconfig` and mount a
kubeconfig instead.

### Credential namespace

The Role grants `list` and `watch` on Secrets in discovery's namespace, and no
`get`: discovery reads Secrets only through a label-selected watch and, for
`--once`, a label-selected list. RBAC cannot filter by label, so the Role
still lets discovery read every Secret in that namespace. The namespace must
therefore hold credential Secrets only, plus discovery's own Milo kubeconfig
Secret. A pod mounts Secrets from its own namespace only, so that Secret sits
beside discovery and the Role can read it. That exposes nothing discovery
does not already mount.

`hack/validate-bmc-credential-namespace.sh` runs in CI. It renders every
Kustomize entry point under `config/` and fails when a Secret without the
credential label and the three Device annotations lands in a credential
namespace. A credential namespace is one that holds discovery's
ServiceAccount or Role, holds a labelled credential Secret, or is a Namespace
labelled `fleet.datumapis.com/bmc-credential-namespace: "true"`. The site's
Redfish credential namespace carries that label. A namespace found in any
root is checked in every root, because Flux may apply a namespace and the
objects in it from different Kustomizations. For a render that leaves the
namespace unset, such as `config/base/bmc-discovery`, every unnamespaced
Secret in that render counts. The only other Secret admitted is
`fleet-bmc-discovery-milo-kubeconfig`, and only in a namespace that runs
discovery. The check covers this repository's roots only. A deploying
repository that adds Secrets to discovery's namespace must keep the same rule.

The Role stays namespace-wide for these reasons:

- `resourceNames` does not apply to an unfiltered `list` or `watch`. A Role
  limited by name would need discovery to `get` each Device's Secret by a
  derived name, as the Redfish site workers do. Today a discovery Secret may
  have any name; requiring the derived name changes the credential contract
  for every deploying repository.
- The names would have to be rendered from the Devices enrolled in Milo,
  which change at run time. No root in this repository deploys discovery, so
  the deploying repository would need to re-render the Role on every
  enrollment. A Device added before the Role updates gets no credential.
- Polling by name loses the watch. Today an approved pin takes effect at once.
  Keeping that would need one name-filtered watch per Device.

### Sidecar in another pod

When only one pod can reach the BMC network, for example a VPN gateway pod
that owns the tunnel device, run discovery as an extra container in that pod.
It shares the pod's network namespace and depends on no other container.
`config/base/bmc-discovery/examples/sidecar-container.yaml` is the container
and volume snippet to merge into that pod's template. In that case:

- create the ConfigMap and Milo kubeconfig Secret yourself; the snippet uses
  fixed names;
- bind the Role in `rbac.yaml` to that pod's ServiceAccount, or set
  `localKubeconfig`. Either identity reads every Secret in the credential
  namespace. When the pod's own namespace holds other Secrets, create the
  Role and its binding in a namespace that holds credential Secrets only, and
  set `credentialNamespace` to it;
- set `healthProbeAddress: ""` if port 8081 is already in use in the pod.
  The snippet defines no probes.

### Configuration

`config.yaml`, read with strict decoding:

| Field | Default | Meaning |
| --- | --- | --- |
| `project` | required | The Milo project the kubeconfig addresses. Secrets must name it. |
| `miloKubeconfig` | required | Path of the Milo project kubeconfig. |
| `deviceNamespaces` | required | Project namespaces whose Devices are read. |
| `credentialNamespace` | `$POD_NAMESPACE` | Local namespace of the credential Secrets. |
| `bmcNetworks` | any address | The [BMC management networks](#bmc-management-networks), as a list of IPv4 CIDRs. Discovery connects to no BMC outside them. |
| `localKubeconfig` | in-cluster | Kubeconfig for the local cluster. |
| `interval` | `1h` | Re-discovery period after a completed attempt. At least `1m`. |
| `retryBase` | `30s` | First retry after an uncertain attempt; doubles up to `interval`. |
| `minContactInterval` | `1m` | Least time between two attempts on one BMC endpoint. |
| `requestTimeout` | `20s` | Timeout of each HTTP request to a BMC. |
| `concurrency` | `4` | BMCs contacted at once (1–64). |
| `healthProbeAddress` | off | Serves `/healthz` and `/readyz`; the base sets `:8081`. |
| `refreshForInstallations` | `false` | Reads a Device's BMC at once when an installation for it waits for current discovery. See [Scheduling](#scheduling). Needs the role in [Milo access](#milo-access). |
| `refreshAfterPowerOperations` | `false` | Reads a Device's BMC once after any operation that ended without proving the server's power state, not only a power operation. It also turns on [the power read](#the-power-read), so it is a prerequisite for applying a Machine's `spec.powerState` within minutes. See [After an operation](#after-an-operation). Needs the role in [Milo access](#milo-access). |
| `powerReadInterval` | `5m` | Period of [the power read](#the-power-read) of a server whose custody names an allocation. Between `minContactInterval` and `interval`, and at least `1m`. Only with `refreshAfterPowerOperations`, which watches custody. |

### BMC management networks

Discovery connects to the address a Device's `spec.bmc.endpoint` names, so a
wrong or altered record can point it at any host its network reaches. Set
`bmcNetworks` to the networks that hold BMCs:

```yaml
bmcNetworks: [192.0.2.0/24, 198.51.100.0/25]
```

Discovery then refuses an endpoint outside them before it opens a connection
or uses the credential, for scheduled reads, `--once` and `--capture` alike.
The Device reports why: `Reachable` and `Discovered` are False with reason
`OutsideManagementNetworks`, and earlier observations are kept. `--capture`
exits with an error. After the record is corrected, discovery reads the new
endpoint at once.

The endpoint is always an IPv4 address, never a name, and discovery follows no
redirect and no link to another host, so the address it checks is the one it
connects to. Discovery has no proxy setting and ignores the proxy environment
variables.

| `bmcNetworks` | What discovery does |
| --- | --- |
| Left out | Connects to any BMC address, as before the setting existed, and logs at start that it is unrestricted. |
| One or more networks | Connects only to addresses inside them. |
| An empty list, or a value that is not an IPv4 network with its host bits zero, or `0.0.0.0/0` | Does not start. |

**Update the image before you set it.** Discovery reads its configuration
strictly, so an image older than this setting does not start when the key is
present. Roll out an image that knows the setting, then add the key. To go
back to an older image, remove the key first. Discovery reads its
configuration at start only, so a change takes effect when the pod restarts.

The networks use the same form as a hardware site's
[own list](site-execution.md#bmc-management-networks), which is a separate
setting. Keep the two in step: a network missing here leaves its Devices
without current discovery, and a network missing there stops the site's BMC work.

### Milo access

Bind the kubeconfig's identity to `fleet.datumapis.com-inventory-discoverer`
in the project. It grants exactly:

| Permission | Used for |
| --- | --- |
| `fleet.datumapis.com/devices.get`, `.list`, `.watch` | Reading Devices. |
| `fleet.datumapis.com/devices.updateStatus` | Status writes when the authorizer maps status to this verb, as Fleet's metal roles assume. |
| `fleet.datumapis.com/devices/status.update`, `/status.patch` | Status writes when Milo's subresource authorization is enabled. |

With `refreshForInstallations`, also bind
`fleet.datumapis.com-discovery-refresh-reader`, which grants only
`fleet.datumapis.com/deviceinstallations.get`, `.list` and `.watch`. Without
the binding, discovery cannot sync its cache and does not start.

With `refreshAfterPowerOperations`, also bind
`fleet.datumapis.com-discovery-power-refresh-reader`, which grants only
`fleet.datumapis.com/devicecustodies.get`, `.list` and `.watch`. That is read
access to every `DeviceCustody` in the project, so bind it only to discovery's
identity. Discovery watches them all, and gets one by name only when the watch
shows an operation that left power unproven and that no BMC read has followed.
Without the binding, discovery runs and keeps its schedule, but no operation
gets a read. It logs one error that names the setting and the role, and the client
library logs each refused list as it retries. Once the role is bound, the
refresh starts working without a restart.

The discoverer role grants no `devices.update`, `devices.patch` or any other kind, and inherits
no role. Discovery writes with a JSON merge patch on `devices/status` and an
optimistic lock. If an authorizer were to check `devices.patch` for a status
patch, the write would be denied, so a misconfiguration fails closed.

### Client certificate rotation

Discovery loads the Milo kubeconfig once, at start. It picks up a renewed
client certificate without a restart only when the kubeconfig names the
certificate and key by path:

```yaml
users:
  - name: discovery
    user:
      client-certificate: /var/run/fleet/milo/tls.crt
      client-key: /var/run/fleet/milo/tls.key
```

client-go then rereads both files every five minutes and, when they change,
closes its connections so the next request presents the new certificate.
Renew well before expiry to cover that delay. A kubeconfig that
embeds `client-certificate-data` keeps the certificate it started with, and
discovery fails once that certificate expires, even if the Secret behind it
was renewed.

To rotate in place, mount one projected volume at `/var/run/fleet/milo` that
combines the kubeconfig and the certificate Secret's `ca.crt`, `tls.crt` and
`tls.key`. Mount the whole volume, not individual files with `subPath`,
because Kubernetes does not update `subPath` mounts. Set `miloKubeconfig` to
the kubeconfig's path in that volume.

### First run with `--once`

`--once` contacts each eligible BMC once, prints the statuses it would write
as JSON on stdout, and exits. It reads Devices and Secrets and writes nothing
to Milo. Against the running Deployment:

```sh
kubectl -n <namespace> exec deploy/fleet-bmc-discovery -- \
  /fleet-bmc-discovery --config=/etc/fleet/bmc-discovery/config.yaml --once
```

### Capture a faulty BMC with `--capture`

Run this before you reset a faulty BMC, because a reset clears the evidence:

```sh
kubectl -n <namespace> exec deploy/fleet-bmc-discovery -- \
  /fleet-bmc-discovery --config=/etc/fleet/bmc-discovery/config.yaml \
  --capture=<device namespace>/<device name> > bmc.json
```

It reads the BMC of one Device over the pinned connection and prints each
answer as JSON, with its status and any error text. It sends `GET` requests
only and writes nothing to Milo. The command is part of discovery because
discovery already runs where the BMC network is reachable, holds the
credential and checks the approved key. It does not wait for
`minContactInterval`.

> [!WARNING]
> Each run reads every System page once. MSI CX171-S4056 controllers on
> firmware 1.46.20260616 stop serving that page after about 780 reads since
> they last restarted
> ([issue 562](https://github.com/datum-cloud/fleet/issues/562)). Do not run
> it in a loop, or on a server whose reads are being counted.

**What it reads.** The service root, first without the credential and then with
it, then the Systems, Managers, Chassis, update and task pages and the pages
under them that hold boot, BIOS, network, storage, virtual media, firmware
version and reset details. It skips logs, accounts, sessions and certificates.
It reads no page twice and stops after 150 requests, 16 MiB, 10 minutes or 3
requests in a row with no reply. After a `401` or `423`, or a `403` for the
service root, it stops and does not send the credential again, so a capture
cannot lock the account.

**What it keeps.** Redaction is an allow-list, so anything it does not know is
replaced:

- Property names, path parts and values stay only when they are in a list of
  Redfish terms. Error text keeps only listed words.
- Serial numbers, asset tags, UUIDs, hostnames, user names and addresses are
  always replaced, whatever they hold.
- Numbers become `0` unless the property is a known count, size or reading.
- Maker, model and version text stays, unless it holds an address, a UUID, a
  serial number found elsewhere in the capture, or a value from the Device
  record or its credential.

The same original value gets the same replacement everywhere, so links still
lead to the right page. MAC addresses, IPv4 addresses and UUIDs get synthetic
ones of the same form.

Read the file before you publish it. The one place a new identifier could
remain is a maker, model or version field that holds one nothing else reports.
Then follow [Add a fault](../troubleshooting/bmc-faults.md#add-a-fault).

## Credential Secrets

One Secret per Device, in the credential namespace, never in Git, Milo or the
Device. `examples/credential-secret.yaml` is a synthetic example.

| Field | Value |
| --- | --- |
| Label `fleet.datumapis.com/bmc-credential` | `"true"`; only labelled Secrets are cached or read. |
| Annotation `fleet.datumapis.com/device-project` | Must equal `project` in the config. |
| Annotation `fleet.datumapis.com/device-namespace` | The Device's namespace in the project. |
| Annotation `fleet.datumapis.com/device-name` | The Device's name. |
| `data.username`, `data.password` | Single-line BMC credential. |
| `data.tlsPublicKeySHA256` | Optional. The approved pin, 64 hex digits, colons and case ignored. |

A Device is discovered only when it has `spec.bmc` and exactly one Secret
names it. A Device with neither is skipped and its status is not written. Two
Secrets naming one Device report `CredentialConflict` and send nothing.

## TLS pinning

BMC certificates are commonly self-signed and share one subject across a
fleet, so chain and hostname verification cannot identify a BMC. Discovery
identifies it by the SHA-256 of its leaf certificate's SubjectPublicKeyInfo
instead. TLS 1.2 or later is required.

Each attempt runs in this order:

1. **Anonymous probe.** A TLS handshake that accepts any certificate, then one
   `GET /redfish/v1/` without a credential. The certificate's key hash,
   `notAfter` and whether it is self-signed are recorded in
   `status.discovery.tls`. The probe client holds no credential, so it cannot
   send one.
2. **Pin check.** Discovery stops here without sending the credential when no
   pin is approved (`PinNotApproved`) or the observed key differs from the
   approved pin (`PinMismatch`). It never accepts a new key by itself.
3. **Authenticated read.** Only when the observed key equals the approved pin.
   This client's handshake fails unless the key matches the pin, and it opens
   a new connection for every request. A BMC that changes keys after the probe
   gets no request at all and is reported as `PinMismatch`.

All requests go through the shared Redfish transport guard: the enrolled
`https://IPv4:port` only, paths under `/redfish/v1`, no redirects, no
environment proxy, and a 1 MiB bound on each response.
The Redfish site workers use `redfish.NewPinnedClient` and
`redfish.PinnedTLSConfig` too, with the same per-Device credential Secret and
approved pin. A pin the workers cannot match sends nothing.

### Approving a pin

1. Create the credential Secret without `tlsPublicKeySHA256`.
2. Read the observed key:

   ```sh
   kubectl get device <name> -n <namespace> \
     -o jsonpath='{.status.discovery.tls.publicKeySHA256}'
   ```

3. Verify it out of band, from a host you trust on the BMC network or from
   the BMC's own console or certificate page:

   ```sh
   openssl s_client -connect <bmc-ip>:443 </dev/null 2>/dev/null \
     | openssl x509 -pubkey -noout \
     | openssl pkey -pubin -outform der | sha256sum
   ```

4. Check that `PublicKeyUnique` is `True`. If it is `False`, see
   [Shared keys](#shared-keys) before approving.
5. Where the [UUID completer](../development/imported-device-uuid.md#complete-automatically)
   runs, know what else this approval permits. The first accepted read after it
   records the system UUID this BMC reports in the Device, permanently and with
   no further review. A wrong UUID is corrected only by deleting and recreating
   the Device. Check that the endpoint belongs to this Device's server before
   you approve.
6. Set `tlsPublicKeySHA256` in the Secret. The Secret change triggers a new
   attempt at once, still subject to `minContactInterval`.

A BMC that regenerates its key, for example after a firmware reset, reports
`PinMismatch` until an operator verifies and approves the new key.

### Shared keys

Some firmware ships one default key on every unit. Then the pin cannot tell
those BMCs apart. Discovery compares the observed key of every Device it sees
and sets `PublicKeyUnique=False` with reason `SharedPublicKey` on each Device
that shares it, naming up to three of the others. This does not block the
credential: identity comparison still runs after the read. Replace the key
on those BMCs where the firmware allows it.

## Status

```yaml
status:
  observedGeneration: 3
  observedSpec:
    generation: 3
    sha256: <64 hex digits>
  discovery:
    lastAttemptAt: "2026-01-02T03:04:05Z"
    lastAttemptEndpoint: https://192.0.2.10:443
    lastCredential:
      sentAt: "2026-01-02T03:04:05Z"
      endpoint: https://192.0.2.10:443
      secretVersionSHA256: <64 hex digits>
      accepted: true
    tls:
      observedAt: "2026-01-02T03:04:05Z"
      endpoint: https://192.0.2.10:443
      publicKeySHA256: <64 hex digits>
      notAfter: "2036-01-01T00:00:00Z"
      selfSigned: true
    serviceRoot:
      observedAt: "2026-01-02T03:04:05Z"
      endpoint: https://192.0.2.10:443
      redfishVersion: 1.15.0
      uuid: <service UUID>
      vendor: Example
      product: Example BMC
    inventory:
      observedAt: "2026-01-02T03:04:05Z"
      endpoint: https://192.0.2.10:443
      managers:
        - id: BMC
          model: Example BMC
          firmwareVersion: 1.2.3
          networkInterfaces:
            - {id: "1", macAddress: "00:00:5e:00:53:10", linkStatus: LinkUp, speedMbps: 1000}
      systems:
        - id: "1"
          uuid: 00000000-0000-4000-8000-000000000001
          manufacturer: Example Vendor
          model: Example 1U
          serialNumber: SYNTHETIC-0001
          sku: TAG0001
          powerState: "On"
          resetTypes: ["On", ForceOff, ForceRestart]
          resetTypesObserved: true
          networkInterfaces:
            - {id: NIC.1, macAddress: "00:00:5e:00:53:01", linkStatus: LinkUp, speedMbps: 25000}
          storage:
            drives:
              - {id: Storage/1/Drives/0, serialNumber: EXAMPLE-SN-0001, model: EXAMPLE-NVME-3840, firmware: EX1.3,
                 protocol: NVMe, mediaType: SSD, capacityBytes: 3840755982336, encryptionStatus: Unencrypted}
              - {id: Storage/1/Drives/1, serialNumber: EXAMPLE-SN-0002, protocol: SATA, mediaType: HDD,
                 capacityBytes: 8001563222016, inVolume: true}
          processors: {model: Example CPU 32-Core, sockets: 1, cores: 32, threads: 64}
          memoryMiB: 524288
  conditions: [...]
```

Each observation (`tls`, `serviceRoot`, `inventory`) carries its own time and
endpoint and is replaced only by a newer observation of the same kind. A
failed or refused attempt updates `lastAttemptAt` and the conditions and
keeps every earlier observation. MACs are lowercase colon form and UUIDs
lowercase canonical. Power state is an observation; discovery never changes it.

`observedSpec` names the Device generation the conditions at that generation
were computed against, with a SHA-256 digest of every spec field except
`addresses`. When the spec has changed since only in `addresses`, the
conditions stay current: discovery moves them to the new generation on the
Device's update event without contacting the BMC, and readers accept them
before it does. When a BMC read is due on that pass, discovery writes the
moved conditions first and reads on the pass right after.
Host addresses are the inventory source's bookkeeping and say nothing about
the server or its BMC. Any other spec edit, alone or with the addresses,
leaves the conditions a read set at their generation until the next attempt.
`IdentityMatched` and `PublicKeyUnique` are recomputed from spec on every pass.

`storage` lists every Drive under each System's Storage collection, read once
even when two Storage resources link it. A drive's `id` is its path under the
System, because controllers reuse document IDs.

Some BMCs, Supermicro's among them, link a Storage's drives under a Chassis
the Storage names in `Links.Enclosures`, such as
`Chassis/NVMeSSD.0.Group.0.StorageBackplane/Drives/Disk.Bay.0`. Discovery
reads each such enclosure and accepts it only when its
`Links.ComputerSystems` names the System, so a shared enclosure or another
node's adds no drive. Such a drive's `id` is its path under the service root.
A Storage drive under neither the System nor one of its Storage's enclosures
fails the read.

`inVolume` marks a drive that a Volume with a RAID type links, under any
Storage, so the host does not address it directly. Some BMCs link Storage
resources that list no drives and list the drives only under the Chassis
`Drives` collection. When a System's Storage yields no drive, discovery reads
the `Drives` collection of each Chassis the System links in `Links.Chassis` or,
when it links none, of each Chassis whose `Links.ComputerSystems` names it.
Such a drive's `id` is its path under the service root, such as
`Chassis/1/Drives/M.2-1`, and a bay reported `Absent` is skipped. A Storage
drive whose `Status.State` is `Absent` is recorded with `absent: true`. A
System whose Storage lists any drive is recorded from Storage alone, so no
drive is recorded twice. Storage is never truncated: a System with more than 8
Storage resources or linked Chassis, 32 drives or 32 volumes fails the whole
inventory. A System whose storage cannot be read is recorded with no `storage`,
as [One unreadable document](#one-unreadable-document) describes. A System that
links no Storage collection has no `storage` at all, which means unknown, not a
verified empty list. A capacity that is not a positive integer is omitted,
which means unknown. The serial number is an identity claim to match, not
proof, and `encryptionStatus` cannot tell always-on encryption from encryption
a customer enabled. Nothing allocates on drives yet; the [cleaning
proposal](https://github.com/datum-cloud/fleet/pull/183) uses them for the
drive manifest.

`processors` and `memoryMiB` come from the System document's
`ProcessorSummary` and `MemorySummary`, so they cost no extra request.
`processors` holds the CPU model and the socket, core and thread counts;
`memoryMiB` is `TotalSystemMemoryGiB` in MiB. A summary the BMC omits, or
reports off-schema, is left out, and so is a count or size outside its bound
(64 sockets, 8192 cores, 16384 threads, 64 TiB). An absent field means
unknown, not zero.

### Conditions

| Type | Reasons |
| --- | --- |
| `Reachable` | `ServiceRootRead`; `ServiceRootUnreadable` (handshake completed, anonymous read failed); False `ConnectFailed`, `EndpointInvalid`, `OutsideManagementNetworks` (no connection was made) |
| `Authenticated` | `CredentialAccepted`; False `PinNotApproved`, `PinMismatch`, `CredentialRejected`, `CredentialConflict`, `CredentialInvalid`; Unknown `NotAttempted`, `ReadFailed`, `InventoryAccessDenied`, `BMCRedfishStuck` |
| `Discovered` | `InventoryRead`; False for a definite refusal, including `InventoryAccessDenied` on a required read and `BMCRedfishStuck`; Unknown `Unreachable`, `ReadFailed`, `BMCSystemUnanswered` |
| `IdentityMatched` | `Matched`; False `SystemUUIDMismatch`, `SerialMismatch`, `ModelMismatch`; Unknown `NotObserved`, `StaleObservation`, `AmbiguousSystem` |
| `PublicKeyUnique` | `Unique`; False `SharedPublicKey`; Unknown `NotObserved` |
| `ResetTypesRead` | `ResetTypesRead`; False `ResetActionMalformed`, `ActionInfoNotFound`, `ActionInfoUnreadable`, `ActionInfoMalformed`, `TooManyResetTypes`. Set with each recorded inventory; see [What is read](#what-is-read) |
| `DocumentsRead` | `DocumentsRead`; False `StorageUnread`, `DocumentUnreadable`, `DocumentMalformed`. Set with each recorded inventory; see [One unreadable document](#one-unreadable-document) |

A BMC that refuses the anonymous service root with HTTP 401 or 403 and then
refuses the credentialed service root too is reported as `BMCRedfishStuck`,
not `CredentialRejected`: the Redfish standard serves the service root to
anyone, so a service that refuses both refuses everyone and the credential was
never judged. The usual cause is a BMC whose Redfish service stopped while the
rest of the controller kept working. Fleet cannot reset a BMC through a Redfish
service that refuses it and does not drive IPMI, so the condition asks for an
out-of-band reset, such as an IPMI cold reset. Discovery keeps the normal
interval, so the credential is not resent sooner than for a rejection, and an
install waiting on stale discovery names the stuck service instead of the age
of the last read.

Messages never carry a URL, credential, header or response body.

Identity comparison selects the System by `spec.identity.systemUUID` when set,
else by serial, else the only System. The serial matches the System's
`SerialNumber` or `SKU`, because some vendors report the service tag as the
SKU. The model matches when the normalized values are equal or one ends with
the other as whole words, so `Example 1U` matches `Family Example 1U`.
Manufacturer is recorded but not compared, since vendor names vary in form.
An inventory read from an endpoint other than the current `spec.bmc.endpoint`
is `StaleObservation`.

### Scheduling

- A completed attempt, including a definite refusal, is repeated after
  `interval`. A rejected credential is not retried sooner, so discovery cannot
  lock out the BMC account.
- A credential the BMC has not accepted is not sent again within `interval`
  of the last time it was sent. That covers a `401` or `403`, and also any
  other answer to the first credentialed request: another status such as
  `423`, `429` or `5xx`, a dropped connection or a timeout. Some BMCs answer a
  bad login or a locked account that way, and count it as a failed login.
- An uncertain attempt (no handshake, an interrupted read) is retried after
  `retryBase`, doubling to `interval`. After the credential was sent, this
  applies only once the BMC accepted that credential at that endpoint, and
  then only for one retry: a second failure of the first credentialed request
  marks the credential not accepted and holds it for `interval`. A `423`
  there is a refusal at once, like a `401` or `403`. A stuck Redfish service
  (`BMCRedfishStuck`) waits `interval` but leaves the credential's accepted
  state as it was.
- A Secret change or an endpoint change triggers an attempt at once.
  Another spec change does not; the next attempt follows the schedule.
- With `refreshForInstallations`, a `DeviceInstallation` for the Device that
  waits in `Pending` with `DiscoveryNotCurrent` triggers an attempt at once,
  if none was made since the installation was created, and restarts the
  backoff at `retryBase`. It does not resend a credential the BMC has not
  accepted, or one whose first credentialed request has just failed after
  an earlier acceptance. Without it, a server whose last complete read is
  older than the coordinator's two-hour limit waits up to `interval` for the
  next attempt, and a staff installation expires first. Each installation
  asks once; later attempts follow the schedule above.
- No endpoint is contacted twice within `minContactInterval`, whatever the
  trigger.
- Other events, such as another Device's key changing, re-derive conditions
  from retained status without contacting the BMC.
- The schedule is in memory, except `status.discovery.lastCredential`: when
  and to which endpoint the credential was last sent, a SHA-256 of the
  Secret's UID and resourceVersion, and whether the BMC accepted it. After a
  restart a credential the BMC did not accept still waits out `interval`,
  unless the Secret or endpoint changed. Otherwise a restart contacts each
  BMC once, within the `concurrency` bound.
- A failed status write keeps the attempt in memory and writes it on the next
  reconcile, without contacting the BMC again before its schedule.

### After an operation

An installation, a wipe, a management session, or a failed or interrupted power
operation may have changed the server's power. Until discovery reads the BMC
again, the Machine's power is `Unknown`, for up to `interval`. With
`refreshAfterPowerOperations`, discovery reads the BMC once when that happens.
The setting keeps the name it had when it covered power operations only.

**Which endings get a read.** Every result recorded in `DeviceCustody`
`spec.lastResult`, except a power operation that succeeded. That includes an
operation of any other kind that succeeded, and one of any kind that failed,
ran past its deadline, was withdrawn, was refused by the site, or was never
started there. A successful installation is not taken as proof that the server
is on: only the read says so. These need none:

| Ending | Why |
| --- | --- |
| A power operation that succeeded | Custody accepts a success only with the power state the site read afterward. |
| Refused, superseded or expired before admission | Nothing was sent, and custody records no result, so the Machine's power stays known. |
| A BMC reset | Its result is in `spec.lastBMCResult` and does not make power `Unknown`. |

**How many reads.** At most one for each operation, across restarts. Any
attempt recorded in `status.discovery.lastAttemptAt` after the operation's
`finishedAt` answers it, a failed attempt included. One read is one normal
discovery pass, so it gets each System page once. The next scheduled read then
comes `interval` after it.

**What still applies.** The read waits out `minContactInterval`. It does not
resend a credential the BMC has not accepted. When the last attempt read no
inventory, the operation adds no read: the next scheduled attempt answers it.
A read that fails changes neither the backoff nor the next scheduled attempt.

**Clocks.** The custody coordinator stamps `finishedAt` when it records the
result, and discovery stamps its attempts with its own clock.

- If the coordinator's clock is ahead, discovery waits until its own clock has
  passed `finishedAt`, then reads once. The read is late by the difference, and
  scheduled reads continue meanwhile.
- If discovery's clock is ahead, a read made shortly before the operation ended
  can look later than it. The operation then gets no read of its own, and the
  Machine shows what that earlier read found until the next scheduled read.
- Both times have one-second precision. A read in the same second as
  `finishedAt` does not count as later, so one more follows.

### The power read

With `refreshAfterPowerOperations`, discovery also reads the power of every
server whose `DeviceCustody` names an allocation, every `powerReadInterval`.
Free servers keep the hourly pass. The read gets the Systems collection and
each System, with GETs only, and records `status.discovery.power` with the
state, the read time, the endpoint, the recorded system UUID and the System's
boot override. The Machine's power projector reads it beside the full read.

- It follows every rule of a full pass: the connection is pinned to the
  approved key, the credential is one the BMC accepted at this endpoint on the
  last full pass, `minContactInterval` holds across both kinds of read, and
  only the System with the recorded UUID is read. Two Systems with that UUID,
  or none, fail the read.
- The schedule counts from the newest of the last power read, the last full
  read and the last power attempt. A full pass in between moves it.
- A failed read records nothing and changes no condition; the next waits
  `powerReadInterval`. A refused credential stops power reads until the next
  full pass judges it, so they cannot lock the account out.
- A server that an allocation starts to hold gets its first read at once.

Turn it on wherever Machines are served. A Machine counts a reading older
than ten minutes as no reading, and the hourly pass alone leaves most of each
hour without one, so a power setting would then wait for a reading for most
of the hour. Each power read writes Device status, which wakes the power
projector for every Machine of the consumer project, so the manager's work
grows with allocated servers times Machines every `powerReadInterval`.

## What is read

Service root, then every Manager and every ComputerSystem (up to 16 of each),
with each one's EthernetInterfaces (up to 32), and each System's Storage
drives, or its Chassis drives when Storage lists none (see above). For each
System it records the `ComputerSystem.Reset` types the BMC advertises, inline
or from the System's own ActionInfo, as `resetTypes`. It reads the action's
description and never invokes it.

| `resetTypesObserved` | `resetTypes` | Meaning |
| --- | --- | --- |
| `true` | `["On", ForceOff]` | The BMC advertised these types. Any type not listed is not offered. |
| `true` | omitted | The BMC advertised an empty list. It offers no reset type. |
| omitted | omitted | Unknown. The System advertises no list (no reset action, or one without allowable values), or the list could not be read. |

Readers use `resetTypesObserved`, never whether `resetTypes` is empty: an
empty list is not serialized, so it is indistinguishable from an omitted one.
`resetTypesObserved` is per System and true only when this read succeeded.

`ResetTypesRead` explains, for operators, why a System's types are unknown.
It is False when the reset action is malformed or not on the System, or the
list holds only blank values (`ResetActionMalformed`), the ActionInfo is
missing (`ActionInfoNotFound`), a server error or timeout stops the read
(`ActionInfoUnreadable`), the response is not an ActionInfo
(`ActionInfoMalformed`), or the BMC advertises more than 16 distinct types
(`TooManyResetTypes`), since a partial list would refuse a type the BMC
offers. The message names each affected System. True means no read failed,
not that a list was observed. The rest of the inventory is kept and
`Discovered` stays True. An optional ActionInfo HTTP 403 is `ActionInfoUnreadable`,
not an observed empty list. HTTP 401, a pin mismatch or an identity failure
during the ActionInfo request still fails the whole inventory read.

To diagnose a denial, check the HTTP code and the stage or document in the
condition message. A document is named by its kind and the last segment of
its Redfish path, such as `ComputerSystem 1`, `Drive 0` or
`Systems collection`. `authenticated-root` means the pinned request carrying
Basic credentials was refused, not that the anonymous reachability probe failed. A later 401/403 at
a collection, a document or `reset-action-info` does not establish that the
password is wrong or that a login succeeded: earlier documents may be public.
`Authenticated` is Unknown in that case, even when only optional reset metadata
was forbidden. Required-read denials retain earlier inventory without marking
it current. Denials use the normal discovery interval, not transient-failure
backoff. These labels contain no resource URL or response text.

A separate condition, rather than a reason on `Discovered` or an event, keeps
`Discovered` meaning the inventory was read, and keeps the explanation in
status after events expire. It is per Device, so the per-System field carries
the signal. It changes only when a new inventory is recorded.

Nothing reads these fields yet. Planned Device power operations will refuse
an action with `ResetTypeNotOffered` when `resetTypesObserved` is true and
`resetTypes` lacks it. When `resetTypesObserved` is omitted they will admit
it, and the worker's live BMC check decides.

Collections follow `Members@odata.nextLink` for up to 8 pages. Every member
must sit under its collection. Documents are decoded leniently: only the
named properties are read, so an off-schema vendor property elsewhere in a
document does not fail the read.

### One unreadable document

Some BMCs answer HTTP 5xx, or return a document that is not valid JSON of
its type, for one resource while the rest of the service answers. A read
that fails on a document Fleet needs to act on a server still fails the whole
inventory, and earlier observations are kept:

- the service root and the `Managers` and `Systems` collections;
- each `ComputerSystem`, which carries the identity and power state that
  power operations act on. When a System answers 5xx, `Discovered` is Unknown
  with reason `BMCSystemUnanswered`, the reason the site uses for the same
  fault (see [site execution](site-execution.md#a-management-controller-that-stops-answering)).
  Power operations wait for a read of the System, because admission needs a
  current identity.

A failure on any other document leaves that part out, records the rest, and
sets `DocumentsRead` False with each document and its outcome:

- a Manager, which is left out of `managers`;
- a Manager's or System's EthernetInterfaces, which are recorded as none;
- a System's Storage, Volume, Chassis or Drive, which records the System with
  no `storage`, and `DocumentsRead` then has reason `StorageUnread`. Storage
  is never partial, so nothing that checks drives goes ahead until a read
  lists every one. Installs, disk wipes and release wipes wait in `Pending`
  and name the document that failed. An allocation
  that has not claimed its server yet waits too, and is not withdrawn. The
  reason does not name the System, so on a BMC that serves several, unread
  storage on one also holds an install on another that reports none. A System
  whose BMC reports no Storage at all is different: no document failed, so a
  staff install is admitted and the installer's match on the host is the
  guard.

The inventory's `observedAt` then moves forward, so power operations are not
held back by a fault in a document they do not use. HTTP 401 or 403, a pin
mismatch, a link outside its owner, a list beyond a bound and the read's own
deadline still fail the whole read. A read that leaves a part out is retried on the transient-failure
backoff. An example message:

```text
the inventory was recorded without what these documents hold: System 1 storage left out, Drive 0: redfish: HTTP 500
```

A provider operation that waits with `DiscoveryNotCurrent` because the last
complete read is too old quotes the reason and message of the read that
failed, so the operation names the document as well.

Not read outside a [capture](#capture-a-faulty-bmc-with---capture): `Chassis`
and firmware inventory. Never read: `NetworkAdapters` and their ports, sessions. Basic authentication is used; no Redfish session is created.

## Tests

`go test -race ./internal/redfish/ ./internal/bmcdiscovery/
./internal/api/inventory/...` covers:

- pinning at the HTTP layer: the probe is one anonymous `GET`; a matching pin
  reads the inventory with `GET`s only; a mismatched pin fails the handshake
  and the server receives no request;
- the decision table: no credential is sent without an approved pin, on a
  mismatch, or with a conflicting or malformed Secret;
- that an endpoint outside `bmcNetworks` gets no connection from a scheduled
  read, `--once` or `--capture`, and that a redirect from a BMC inside them is
  not followed;
- that a failed attempt keeps earlier observations and reports Unknown;
- identity comparison, including SKU, model prefixes, UUID selection and
  stale endpoints, and that it never changes spec;
- that the reconciler writes only `devices/status` and never spec, skips
  Devices without `spec.bmc` or a Secret, honors the interval, backoff and
  per-endpoint gap, and contacts at once after a pin is approved;
- shared-key detection on both Devices, without a second contact;
- `--once` writing nothing and bounding concurrency;
- end to end against an `httptest` TLS service: first contact records the pin
  with no credential sent, then approval yields inventory and
  `IdentityMatched=True`;
- each reset type outcome as stored through the status patch: observed with a
  list, observed with an empty list, or unobserved with the `ResetTypesRead`
  reason, and a status round trip of `resetTypesObserved` through a disposable
  API server;
- the Device status schema, the discoverer role, and the shipped Deployment's
  single unprivileged replica;
- with envtest assets, that the shipped Role serves the credential cache and
  `--once`, refuses `get` and any other namespace.

`./hack/test-bmc-credential-namespace.sh` proves the render check passes the
real roots and fails on a stray Secret in each kind of credential namespace.

## Not yet qualified

- **Vendor BMCs.** Not run against any vendor Redfish service. Check
  property names and types, the service tag in `SerialNumber` or `SKU`,
  EthernetInterfaces under Managers, and rate limits.
- **Milo status authorization.** Which permission Milo checks for a
  `devices/status` patch has not been observed; the role carries both forms.
- **Anonymous service root.** Some BMCs may require authentication on
  `/redfish/v1/`. That is reported as `ServiceRootUnreadable` and does not
  block the pinned read. If such a BMC also refuses the credential, discovery
  reports `BMCRedfishStuck` rather than `CredentialRejected`.
- **Key rotation.** There is no workflow beyond re-approving a new pin.
- **NetworkAdapters.** MACs from `Chassis/NetworkAdapters` are not read.
- **Credential lifecycle.** Secrets are long-lived; rotation and a broker are
  out of scope.
