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
| 2: sealed bootstrap store | `SealedPayload`, the coordinator's check and sweep, delivery to the operation's worker, deletion at the site, IAM | **Implemented and verified** through the simulator site, by unit tests, tests against a real API server, and the standalone smoke. Admission refuses bootstrap data for a Device served through federation, which the local VM and Redfish labs use. |
| 3: federation and network-boot seed prototype | Per-operation payload transport, worker authorization, installer readback and scrubbing | **Test-only.** No runtime flag, deployment or acceptance fixture enables customer seed delivery. |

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
  when the Installation has some. One with SSH keys also needs the image's
  [login user](#ssh-public-keys). An unknown firmware mode installs nothing.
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

## Image labels

**Implemented and verified** against a real API server.

- **On the definition.** `spec.definition.displayName` is the plain-text label
  customers see, 1 to 63 characters with no control, format, line or
  paragraph characters, and no space of any kind at either end.
  `spec.definition.buildDate` is the day the provider built the release, as
  `YYYY-MM-DD`. Both are part of the immutable definition.
- **Required on new definitions only.** The schema keeps both optional, and a
  CEL rule on `spec` with `optionalOldSelf` refuses a create whose definition
  lacks either. A definition stored before the rule can still be withdrawn and
  restored, but never gains a label: the provider publishes a new release.
  There is no backfill, and no label is built from family and version.
- **On the consumer copy.** Publication copies the whole definition to the
  copy's `status.resolved`, so the label is there too.
- **On the Installation.** When the allocator creates a DeviceInstallation it
  records the admitted definition's label and build date as the
  `fleet.datumapis.com/image-display-name` and
  `fleet.datumapis.com/image-build-date` annotations, as it records the login
  user. They are not operation inputs: the site does not read them and they are
  not compared when the operation exists. Every status write of the
  Installation's `status.resolvedImage` takes `displayName` and `buildDate`
  from there, so they outlive the image. A recorded value the Installation's
  schema would refuse is left out. An operation created before this, or for an
  image without a label, gives neither, and the portals show the image's name.
- **Rollout.** Apply the CRD before anything creates new definitions. After it,
  a script or fixture that creates a definition without both fields is refused.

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

## SSH public keys

Status: **implemented, and not offered in the customer portal yet**. No install
with keys has run on hardware.

An Installation's `spec.sshAuthorizedKeys` lists at most five OpenSSH public
keys. It needs a fixed name beside it:

```yaml
spec:
  bootstrapConfigRef: {name: ssh-authorized-keys}
  sshAuthorizedKeys: ["ssh-ed25519 AAAA..."]
```

- **Why the fixed name.** It names no Secret. An older manager could ignore the
  keys, but every release that can install refuses any `bootstrapConfigRef` before
  it creates a DeviceInstallation. The name therefore travels with the request,
  and also stops one that was accepted before a rollback. A new required field
  would not, because an older manager ignores every field it does not know. The
  cost is a constant in each request, and an older manager's message that speaks
  of a Secret.
- **Only together.** The CRD refuses keys without the name, and the name without
  keys. The manager and the customer preflight refuse both too, as
  `SSHKeyInvalid` in the manager. An API server without the key field drops the
  keys and leaves the name, so the manager must check. Any other name is refused
  `BootstrapUnsupported`.
- **The keys.** `internal/sshkeys` checks them. Each entry is one Ed25519, ECDSA,
  security-key or RSA public key on one line. Line breaks, options, a second key,
  certificates, DSA keys and RSA keys under 2048 or over 16384 bits are refused.
  The key is written again from what was parsed, so the comment is dropped. The
  API server refuses most of these on create. What only the manager can see, such
  as a short RSA key or a malformed blob, it refuses as `SSHKeyInvalid`. Both name
  the entry by its position and never quote it. An entry has at most 4096
  characters with its comment, in the CRD and in Go. The largest key accepted
  takes under 2800.
- **Private keys are not stored.** The API server refuses an entry that contains
  `PRIVATE KEY`, or is not one line that starts with an accepted key type and
  its base64 blob. The manager's check comes too late for this: the key would
  already be in an Installation that nobody can edit. The error gives the entry's
  position and not its text. The rules set `reason: FieldValueForbidden` for
  that, because a `pattern` or a rule with another reason repeats the text.
  **What remains:** an audit policy that records request bodies also records a
  refused one, so the customer must replace the key. Both messages say so, but
  an entry over the length limit or a sixth entry gets only the API server's own
  message. A base64 body pasted into a public key's comment, without its header,
  is not recognized.
- **What is installed.** The keys become a cloud-config file with only
  `ssh_authorized_keys`, in the operation's
  [`spec.publicUserData`](https-install-contract.md#public-user-data). It is at
  most 8192 characters. The same keys always give the same file.
- **The image.** `spec.definition.loginUser` names the image's default cloud-init
  user, such as `debian`: a Linux user name of at most 32 characters. It is
  optional, and existing images stay valid. An image without it, or without
  `bootstrapFormats`, is refused `ImageIncompatible` when the Installation has
  keys. A definition cannot change, so such an image needs a new MachineImage.
  Resolution reads the definition from the provider image itself, so the field
  needs no change to publication records.
- **The site.** Every site serving the server must report that it carries public
  user-data, or the refusal is `BootstrapUnsupported`, and that
  [SSH from the internet was tested](../operations/site-execution.md#ssh-from-the-internet),
  or it is `SSHLoginUnavailable`. A site that cannot be asked, or has not
  reported, makes the Installation wait.
- **Nothing is left behind.** All of this is checked before a boot address is
  claimed or a DeviceInstallation is created. An operation that exists is
  reported even if a site's report has changed since.

### What the Installation reports

`status.login` and `status.outcome` are written in the same update as the result.
After that Fleet only removes from the login, and marks the Installation
`Replaced` once a later install succeeds.

- **`login`** has `user` and `address`. Only an Installation that succeeded and
  had keys has it. The user is recorded on the DeviceInstallation when it is
  created, as the annotation `fleet.datumapis.com/login-user`, so an image that
  is withdrawn or deleted during the install changes nothing. An annotation needs
  no change to what a site receives. The address is the source of the verified
  first-boot report. It is shown only if it is public and every site serving the
  server says that
  [SSH from the internet was tested](../operations/site-execution.md#ssh-from-the-internet).
  Otherwise the login has the user alone, and the `Ready` message says to ask the
  provider for the address. An address is not public if it is in a private,
  shared, link-local, documentation or other special-purpose range, of IPv4 or
  IPv6.
- **A site that does not answer.** The Installation stays `Installing` for up to
  ten minutes after the install finished, and Fleet keeps asking. Then it
  becomes `Ready` with the user alone. The answer is missing when Fleet cannot
  read it, when the site has not yet reported on this server, or when Fleet
  cannot tell which site serves it. A site that only stopped has left its last
  answer with Fleet, unless the manager asks the site directly. A site reports
  within seconds, so the ten minutes are for a read that keeps failing. A longer
  outage costs only the address. The time runs from the operation's
  `status.finishedAt`, so a manager restart does not start it again. A manager
  that starts late still asks for one minute, because it finds out which site
  serves a server only in its first pass. The manager handles the Installation
  again when the time runs out, without another event. An answer that comes
  later adds no address: Fleet cannot tell that login from one whose address it
  removed.
- **`outcome`** is how the Installation ended, with what it did to the install
  disk in `diskEffect`: `NothingSent`, `Unchanged`, `MayHaveChanged` or
  `Written`. Every final result has it, with or without keys. See
  [how an Installation ends](README.md#how-an-installation-ends). Whatever Fleet
  cannot prove is `MayHaveChanged`.

**When the login is removed.** The server's next customer may get the same
address, so the login must not outlive the Machine's hold on the server:

- **Release.** Fleet removes the login from every Installation of the Machine
  before it starts to release the server. If a write fails, the release waits and
  is tried again.
- **A server taken back by the provider.** Fleet removes the login when it handles
  the Machine for the take-back, before the Machine says that its server is gone.
  If a write fails, that is tried again. Unlike a release, the server's own
  release does not wait for it.
- **A site that is no longer `Tested`.** Fleet removes the address and keeps the
  user. The change of the setting does not itself wake the manager. It happens at
  the next change to a server record, such as a new BMC reading, that comes five
  minutes or more after the site was last asked, or when the manager starts. The
  address does not come back when the site is tested again, because it may be
  another server's by then. The first-boot evidence still has it, for staff.

**What the address does not prove.** The installed OS does not report its own
address, so Fleet knows only where the report came from. At a site whose servers
share one public address, that address passes both checks and can be the wrong
server. The staff test of the site is what guards against this. The address is
also not updated later, so the site must keep each server's address reserved. A
report that carries the server's own address, for Fleet to compare with the
source, is planned and is needed before customers outside the provider use this.

### Rollout order

1. The CRDs: `status.login`, `status.outcome` and the image's `loginUser`, and
   [`publicUserData`](device-custody.md#public-user-data) on the
   DeviceInstallation. An API server without them drops them with no error, and a
   login missing from a final status is lost. One whose `status.login` still
   requires `address` refuses a login without one, and the Installation does not
   become `Ready` until the CRD is updated.
2. The sites and the manager. SSH keys need no order between them: each site
   reports what it can do, and one that does not say gets no installation with
   keys. [Release wipes](../operations/site-execution.md#release-wipes) have their
   own rule for an upgrade from a build older than their report.
3. The first SSH test at each site that will offer keys. Staff install with a
   bootstrap Secret, so this needs `--bootstrap-payloads` on both the manager and
   the site, and a
   [digest key](device-custody.md#resolving-a-bootstrap-secret) on the manager.
   Bind `fleet.datumapis.com-device-bootstrap-reader` to the coordinator's
   identity too.
   Follow [the steps](../operations/site-execution.md#ssh-from-the-internet), then
   set the site to `Tested`. Until then an Installation with keys fails there and
   nothing is installed.
4. `sshAuthorizedKeys` in the Installation CRD, and the manager that takes the
   fixed name. They can come together, in either order. Offer keys in the portal
   only after both. No deployment root has the customer preflight webhook today.
   Where it runs, upgrade `fleet-registration` too before you offer keys: an
   older one refuses every create with a `bootstrapConfigRef`, so nothing is
   stored. Rolling it back blocks new Installations with keys in the same way.

A bundle that applies the CRDs before the manager serves the field while the
earlier manager still runs. An Installation with keys created in between is
safe, but it does not wait for the new manager:

| CRD | Manager | An Installation with keys |
| --- | --- | --- |
| New | Earlier | Fails as `BootstrapUnsupported`, or `UnsupportedInstallation` before v0.0.21. No DeviceInstallation exists and nothing was installed. That is final, so create a new one after the rollout |
| Earlier | New | A strict create is refused. Otherwise the API server drops the keys, and the manager fails it as `SSHKeyInvalid` |
| New | New | Runs |

To roll the manager back, first let every Installation with keys that has a
DeviceInstallation end, as
[device custody](device-custody.md#public-user-data) explains. The fixed name
does not stop an operation that exists. The older manager refuses the
Installations that have none, so the CRD can keep the field.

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

These contracts are exercised with synthetic fixtures in package tests only. Ordinary hubs refuse before writing a payload or handoff; cells and HTTP boot services independently refuse a seed. Neither the lab harness nor staging enables this path.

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

- Bootstrap data from a Secret on a customer's Installation. The customer
  admission webhook refuses to create an Installation whose
  `spec.bootstrapConfigRef` has any name but `ssh-authorized-keys`.
  Where that webhook does not run, the manager fails it with
  `BootstrapUnsupported`. Neither reads the Secret, whatever
  `--bootstrap-payloads` is set to. That flag covers staff installations. The
  sealed store above is reached only through the standalone smoke. SSH public
  keys take [another way](#ssh-public-keys) and need no Secret.
- The validating webhook that rejects image writes from anyone but the
  publisher, and definitions outside provider projects. IAM alone keeps
  customers from writing images today.
- A check that the person who installs may use the image. Everyone who may
  create Installations in a project can install every image published to it.
  Fleet's claimant and consumer roles allow both, so a check would refuse nobody
  who holds one of them. A custom role that allows installing without
  `machineimages.use` does not keep its holder from an image. Until Fleet has
  the check, publish an image that only some people may install to a project of
  its own. The standalone and multi-plane compositions use a fixture authorizer
  that allows every creator.
- Artifact mirroring by digest from a provider registry. Each lab site holds
  one pinned image and serves only that one.
- Firmware mode from BMC discovery. Lab fixtures write it on the capacity.
- The Milo check that the Installation's creator can read the bootstrap
  Secret. The lab compositions read it with their own identity.
- Encryption at rest for `SealedPayload` and `MachineAllocationPayload`, on
  the provider project, the federation hub and its Work objects, and the
  cell, and an audit policy that omits their bodies.
- Verified transport for a customer network-boot seed. HTTP seed serving stays disabled outside package tests.
