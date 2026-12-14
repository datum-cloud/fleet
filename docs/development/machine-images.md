# OS images and bootstrap data

[Documentation overview](../README.md) · [Implementation status](README.md)

This page records how Fleet implements the [OS images and bootstrap data
proposal](https://github.com/datum-cloud/fleet/pull/184) (#184). The
proposal's API names are provisional. Each piece below is marked
**implemented and verified**, **implemented in lab compositions only**, or
**proposed**.

## Status

| Increment | What it covers | Status |
| --- | --- | --- |
| 1: image catalog | `MachineImage` and `MachineImagePublication` kinds, publication, admission-time resolution to a pinned digest, architecture and firmware mode checks, the worker's firmware mode check, and IAM | **Implemented and verified.** The CRD rules are checked with the API server's own schema validator, resolution and publication with a fake API server, and installs of a resolved image against a real API server and in the standalone smoke. The multi-plane runs are not yet verified. |
| 2: sealed bootstrap store | `SealedPayload`, the coordinator's check and sweep, delivery to the operation's worker, deletion at the site, IAM | **Implemented and verified** through the simulator site, by unit tests, tests against a real API server, and the standalone smoke. Admission refuses bootstrap data for a Device served through federation, which the local VM and Redfish labs use, unless `--bootstrap-payloads` is set on the manager and the site. Only the standalone run seals a customer Installation's `bootstrapConfigRef`; the manager refuses an Installation that sets it with `UnsupportedInstallation`. |
| 3: federation and network-boot seed prototype | Per-operation payload transport, worker authorization, installer readback and scrubbing | **Partly implemented.** `--bootstrap-payloads` on `fleet-manager` and on `fleet-multiplane site` (both must set it) enables payload delivery through the hub to a physical cell and admits installations that name a `bootstrapSecretRef`; the manager also needs `--bootstrap-digest-key-file`. Staff HTTPS installations on a physical site use it; the installer writes the seed and the worker gates the disk boot on the installer-verified digest. Customer network-boot seed transport is not implemented. |

## What increment 1 adds

- **Kinds.** `MachineImage` holds either a provider `definition` or a published
  `source`: a `publisherRef` and the image's name there. CEL makes the
  definition and the source immutable and lets the provider change only
  `availability`. `MachineImagePublication` is the immutable record, in the
  provider project, of one consumer copy published from one provider image
  incarnation and digest. Its `consumerRef` names the consumer tenant. Its
  name derives from the tenant reference and UID, the copy's namespace, name
  and UID, and the provider image's name and UID. Its spec holds only names
  and the digest, never a UID.
- **Tenant references.** `publisherRef` and `consumerRef` are typed
  `{apiGroup, kind, name}` references with names only. A Milo `Project` is
  the tenant in multi-plane mode, and a `Namespace` in standalone mode, where
  the provider namespace is the publisher. The CRD rules and the catalog
  refuse every other kind, and the catalog writes nothing for one. The
  catalog takes its consumer from the shared tenancy resolver, with the
  reference, incarnation and API client together, and uses the same typed
  reference and source shape as MachineClass.
- **Publication.** The publisher writes the consumer copy, then the record.
  Until the record exists the copy entitles nothing, so a crash between the
  writes fails closed and a retry completes it.
- **Resolution.** Admission reads the consumer copy and the provider image,
  derives the record's name from their incarnations and the consumer
  tenant's, and refuses unless that record exists and matches the names and
  the provider image's digest. A recreated tenant, copy or provider image
  finds no record and is refused. The digest comes from the record, never from
  the copy's status. The provider definition is immutable, so the digest pins
  its content; `availability` is read live. A Fleet deployment serves one
  publisher, which also holds every allocation, so a copy must name that
  publisher.
- **Republishing.** A record never changes. If a copy or its source is
  recreated, publishing it again writes a new record under its own name. The
  old record entitles nothing, and the publisher may delete it.
- **Compatibility.** Commissioning records the observed firmware mode (Redfish discovery
  or synthetic site enrollment). The capacity projector carries that evidence into
  the allocator’s hardware snapshot. Catalog publication never writes capacity
  status. Admission refuses an image whose architecture differs, whose
  firmware modes do not include the server's, or which takes no bootstrap data
  when the Installation has some. An unknown firmware mode installs nothing.
- **Retention.** The DeviceInstallation keeps the image name, digest and
  firmware modes, so later catalog changes never change an admitted install.
  The Installation reports `status.resolvedImage`.
- **Worker check.** The Redfish worker reads the system's
  `BootSourceOverrideMode` and refuses with `ImageIncompatible` before sending
  anything if the image does not list it. Redfish defines that property as the
  mode of the next override boot, which is the boot the installer uses. On
  the non-staff install path a BMC that does not report it installs nothing,
  because that path arms its one-time boot without sending a mode. The staff
  HTTPS install sends `BootSourceOverrideMode: UEFI` in its arm, so it reads
  the property as the override's: a reported `Legacy` refuses, a reported
  `UEFI` passes, and an unreported mode passes only when the BMC lists `UEFI`
  in `BootSourceOverrideMode@Redfish.AllowableValues`. Some BMCs report no
  mode while no override is set. The Redfish lab reports `Legacy`.
  Physical BMCs are not qualified. The local VM worker refuses any image that
  does not list BIOS, which its guests boot.
- **IAM.** Customer roles may only read and use images. Only the provider and
  publisher roles write images, only the publisher writes records, and only
  the publisher and the Fleet provider read records.

## What an HTTPS install image names

A provider definition that a physical site can install sets
`spec.definition.httpsInstall.osReference`, the `https` URL of the raw OS
image with its `@sha256:<hex>` digest. With `spec.definition.digest`, the
release digest, that is all an image says about what is installed.

An image names no installer. A site installs every image with the installer
of its own build, and nothing compares an image or an installation with that
installer. A site that rolls to a build with another installer keeps
installing the images already published, and no image has to be republished.
The site still checks its own installer: it names its installer digest when
it opens a boot window, and the endpoint refuses a window for an installer it
does not serve. See [Following a build](../operations/https-install.md#following-a-build).

Nothing checks beforehand that a site's installer can install an image. An
image whose OS reference the installer cannot handle is not refused early.
Its install fails after the server has booted the installer, with an
[installer failure code](../operations/https-install.md#installer-failure-codes).

The release digest never covered the installer. It identifies the image's
artifact manifest and is chosen by the release owner; an operation carries it
as `spec.image.digest` and the Installation reports it as
`status.resolvedImage.digest`.

## Publish an approved release to one Milo project

From the repository root, a provider operator can publish an **existing** release.
Obtain the approved image UID and SHA-256 digest, and the approved provider and
customer Project names and UIDs, independently of this invocation. Use a trusted
publisher kubeconfig pointing at the HTTPS Milo **root**, not a project route.
The operator needs root Project reads, provider MachineImage reads and publication
create/get, and customer MachineImage create/get and status update. Both catalog
namespaces and the image CRDs must already exist. Milo authorizes the consumer
status write as `metal.datumapis.com/machineimages/status.update`; the legacy
`machineimages.updateStatus` permission alone does not authorize this request.

```sh
go run ./cmd/fleet-publish-image --kubeconfig "$ROOT_KUBECONFIG" \
  --provider-project "$PROVIDER_PROJECT" --provider-uid "$PROVIDER_UID" \
  --consumer-project "$CUSTOMER_PROJECT" --consumer-uid "$CUSTOMER_UID" \
  --provider-namespace "$CATALOG_NAMESPACE" --consumer-namespace "$CUSTOMER_NAMESPACE" \
  --image "$IMAGE_NAME" --image-uid "$IMAGE_UID" --digest "$APPROVED_DIGEST"
```

Both project routes derive from the same root after a live Project UID check.
Only a non-deleting provider definition explicitly marked `Available` with the
approved UID and digest is eligible. The command neither creates a provider
release nor marks one available. If no approved release exists, stop; do not
seed a lab image. Publication uses the normal copy/record/status sequence and
can be retried with the same inputs after a partial write. This is not an
artifact upload, signature verification, or proof of installation: the release
owner must independently qualify the artifact and its delivery path. `--digest`
is `spec.definition.digest`, the digest of the approved **artifact manifest**,
not the OS blob or installer blob digest. Neither those checksums nor a local
Redfish lab manifest constitute provider approval. Admission
still checks live availability, entitlement and hardware compatibility.

## What increment 2 adds

- **Bootstrap Secret.** A Secret of type `metal.datumapis.com/bootstrap` with
  `userData`, `sshAuthorizedKeys`, or both, as UTF-8 text, at most 64 KiB and
  at most 96 KiB once encoded, so a site always receives it whole. Admission
  refuses anything else with `BootstrapInvalid`, and a missing or unreadable
  Secret with `BootstrapNotFound`.
- **Sealed store.** `SealedPayload` in `fleet.datumapis.com`, in the provider
  project. Its spec never changes. It holds a random 32-byte salt and the data,
  and its digest covers both. Its name derives from the operation name and the
  digest.
- **Admission.** If the DeviceInstallation already exists, admission returns
  it and reads nothing. Otherwise the Fleet provider seals the data, creates
  the payload, then creates the operation, which carries only the payload's
  name and digest. Of two concurrent admissions, one operation wins and the
  other's payload is swept.
- **Coordinator check.** At the custody update, every site serving the Device
  must be able to receive payloads, or the operation fails with
  `BootstrapUnsupported`. The payload must exist under the derived name, name
  the operation, and match a digest recomputed from its salt and data, or the
  operation fails with `BootstrapUnavailable`. Either way nothing is sent. The
  coordinator reads through to the API server, and a failed read refuses, as
  in every kind check.
- **Sweep.** Each coordinator pass deletes, with a UID precondition, every
  payload whose operation ended, whose operation names another payload, or
  that has no operation and an allocation that is not `Active`.
- **Delivery.** The courier reads the payload, checks it again, and sends it to
  the site beside the assignment. The site takes the payload reference from
  the admitted inputs, not from the transport, stores the payload only if it
  matches, and the runner checks it again before anything is sent.
- **Site deletion.** The site deletes the payload when the result is stored,
  when the coordinator answers the result, and whenever it raises the Device's
  fence, for a newer operation or a recovery, which removes every payload
  below it, including one whose worker never ran. A worker stopped from
  outside keeps it for its replacement.
- **Evidence.** A successful install's evidence records, as installer-verified,
  the salted digest of the bootstrap data on the target disk: the simulator
  recomputes it from what it wrote, and a lab installer from what it read
  back. Custody accepts a success only if it equals the admitted digest, and
  only if it is empty when there was no bootstrap data.
- **IAM.** Only the coordinator role reads `SealedPayload`; the installation
  requester may only create it. A test walks every Milo role the repository
  ships, resolves inheritance, and fails if any other role can read it or holds
  a wildcard.

## What increment 3 adds

Payload federation and the installer readback run only when
`--bootstrap-payloads` is set on both `fleet-manager` and `fleet-multiplane
site`. Without it, hubs refuse before writing a payload or handoff, and cells
refuse an assignment that carries one. With it, the hub carries payloads to a
physical cell and admits installations that name a bootstrap Secret. The
HTTPS install path sends the payload in the window config. The network-boot
seed served as a second initrd by the boot service is exercised only in
package tests.

- **Federation.** The hub writes each payload as a `MachineAllocationPayload`
  beside its handoff, before the handoff that names it. It is its own kind,
  not a Secret, because Karmada's member identity watches every kind it
  propagates across the whole cell, and the lab BMC's credentials are
  Secrets. An assignment that runs before the payload arrives sends nothing,
  stores no result, and is tried again on a later pass; a payload it cannot read is an error,
  and one that does not decode refuses the handoff.
- **Deletion.** The hub deletes a payload when the coordinator answers its
  result, and after every complete coordinator pass it deletes each payload
  whose operation is no longer delivered: ended, cancelled, superseded, or
  never given a handoff. Deleting the hub's copy deletes the cell's.
- **Site RBAC.** The site process may get a payload by name, and cannot
  list or watch payloads.
- **Guest.** The worker renders the verified payload as a NoCloud seed archive
  and attaches it to the operation's boot admission. The boot service serves
  it as a second initrd only while the admission is open. The site drops the
  seed when the admission closes, when the operation's result is stored
  however it ended, and when a newer fence for the Device is raised, so no
  failed, expired or superseded install leaves it behind. The installer copies
  the seed to the target disk, puts the user data where NoCloud reads it and
  the keys in the default user's `authorized_keys`, reads it all back from the
  disk past the page cache, and reports the salted digest. The worker requires
  exactly that digest before it lets the disk boot run; a wrong, truncated or
  missing report fails the install. This installer readback is a test assertion, not production installation success. A direct kernel boot,
  which has one initrd, refuses bootstrap data.
- **Transport and success.** The #227 virtual-media path requires certificate-verified HTTPS and an authenticated first-boot report from the installed OS. Installer readback or console output is not that proof. Customer bootstrap via virtual media is refused. Only the installed NoCloud files and authorized keys belong on the disk; the network installer keeps its raw JSON and salt in the initramfs.

## Not implemented yet

- The validating webhook that rejects image writes from anyone but the
  publisher, and definitions outside provider projects. IAM alone keeps
  customers from writing images today.
- A Milo IAM image-use check. The manager's physical path and the standalone
  and multi-plane runs allow every image their publication grants.
- Artifact mirroring by digest from a provider registry. Each lab site holds
  one pinned image and serves only that one.
- Firmware mode from BMC discovery. Lab fixtures write it on the capacity.
- The Milo check that the Installation's creator can read the bootstrap
  Secret. The lab compositions read it with their own identity.
- Encryption at rest for `SealedPayload` and `MachineAllocationPayload`, on
  the provider project, the federation hub and its Work objects, and the
  cell, and an audit policy that omits their bodies.
- Verified transport for a customer network-boot seed. Seed serving as a second initrd stays disabled outside package tests.
