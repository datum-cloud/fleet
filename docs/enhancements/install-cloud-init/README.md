---
status: provisional
stage: alpha
---

# cloud-init configuration for OS installations

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals and deferred work](#non-goals-and-deferred-work)
- [What exists today](#what-exists-today)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [What Fleet accepts](#what-fleet-accepts)
  - [The API a user sees](#the-api-a-user-sees)
  - [Validation errors](#validation-errors)
  - [Per-device values and templating](#per-device-values-and-templating)
- [Design details](#design-details)
  - [Authorization and audit](#authorization-and-audit)
  - [The data path](#the-data-path)
  - [Failures and retry](#failures-and-retry)
  - [The seed on the installed disk](#the-seed-on-the-installed-disk)
  - [Keeping the first-boot report working](#keeping-the-first-boot-report-working)
  - [cloud-init warnings](#cloud-init-warnings)
  - [Where the bytes exist](#where-the-bytes-exist)
  - [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Decisions](#decisions)
- [Accepted trade-offs](#accepted-trade-offs)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
- [Related ergonomics](#related-ergonomics)
- [Existing coupling to Metal](#existing-coupling-to-metal)
- [Open design questions](#open-design-questions)
- [Implementation plan](#implementation-plan)
- [Infrastructure needed](#infrastructure-needed)

## Summary

Today a server Fleet installs comes up as a stock image: no users, no SSH
keys, a default hostname. Someone then has to reach it another way to make it
useful.

This proposal lets the person who requests an installation attach standard
cloud-init user-data to it. The server's first boot creates their users,
installs their keys and packages, writes their files and runs their scripts.
The target is that the installation reaches `Succeeded` only when cloud-init
finished without error. Once cloud-init is done, Fleet removes the user-data
from the disk.

- The user puts their user-data in a Secret of a Fleet-owned type, edits it
  in place like any Secret, and names it on each `DeviceInstallation`. No
  digest is needed.
- At admission Fleet resolves the name to exact content, pins everything
  after that to its digest, and shows the digest in the installation's
  status.
- Fleet carries the bytes unchanged from the API to the installed disk and
  proves, by digest, that the installer wrote exactly what was admitted.
- Fleet keeps its own boot NIC networking and first-boot report outside the
  user's configuration, so a broken configuration is reported as a failure
  and never read as success.

All behaviour below is proposed. Nothing here is implemented.

## Motivation

A staff member can install a pinned OS image on a free server with one
`DeviceInstallation`. The result cannot be logged in to without a second,
manual step, because the installer seeds an empty cloud-init configuration.
Each consumer of an installed server would otherwise need its own image or
its own post-install tooling.

### Goals

- Carry standard cloud-init user-data, in any text format cloud-init reads,
  with no Fleet-specific schema over it.
- Everything flows through the control plane API. Nothing is configured per
  device or per site.
- One Secret serves many installations, and can be edited in place.
- A request needs only the Secret's name. The status shows exactly what was
  installed.
- Fleet owns the contract. It depends on no kind, type string or field of a
  higher-level service. A service such as Metal creates or translates into
  Fleet's contract, never the reverse.
- Treat the configuration as a secret from the API to the disk.
- A broken or hostile configuration cannot turn a failed install into a
  `Succeeded` one, and cannot reach another operation's data.

### Non-goals and deferred work

Out of scope for the first version, and deferred:

- **Network configuration from the user.** This is a decision, not a
  deferral: networking is platform-managed. Host network layout belongs to
  the [host networking enhancement](../host-network/README.md).
- **User-supplied `vendor-data` and `meta-data`.** Fleet owns both files.
- **Moving the customer path onto this contract.** See
  [Existing coupling to Metal](#existing-coupling-to-metal).
- **Binary user-data** such as gzip. User-data is UTF-8 text. A multipart
  document can carry base64 parts.
- **Checking the content before an installation is requested.** A Secret has
  no status, so a bad one is found at admission.
- **Linting user-data.**
- **Images that are not Debian with cloud-init.** The installer already
  refuses a root with no `/etc/debian_version`.
- **Checking for cloud-init before the disk is written**, a config drive,
  Ignition, and envelope encryption to a site key.
- **Encryption at rest for the sealed copies.** Not required for the first
  version; see [Decisions](#decisions).
- **Fleet-side templating**, a per-installation hostname override, and extra
  `meta-data` keys.

## What exists today

Each statement was read in the named file at `2fed188e`.

- **The installer seeds an empty configuration.**
  `internal/osinstall/seed.go` writes a NoCloud seed under
  `var/lib/cloud/seed/nocloud`: `meta-data` with
  `instance-id: fleet-<window key>`, `user-data` of `#cloud-config\n{}\n`,
  and a `network-config` that runs DHCP on the boot NIC, matched by MAC. All
  three are mode `0644`. It refuses a root with no `etc/debian_version` with
  `seed-failed`, and mounts the root as ext4.
- **The first-boot report does not use cloud-init.** The same file writes a
  systemd unit, a Python script and `/etc/fleet/report.json` (mode `0600`,
  holding the report token). The unit in
  `internal/osinstall/firstboot/fleet-first-boot-report.service` starts
  after `network-online.target`. The script posts once, retries every 15
  seconds for 30 minutes, then deletes `report.json`.
- **The staff install refuses bootstrap data twice.**
  `internal/custody/install_service.go` refuses `spec.bootstrap` with
  `ServiceInstallInputs`, and `internal/site/redfishwork/httpsinstall.go`
  refuses it with `BootstrapUnsupported`. Both say "a staff installation
  carries no bootstrap data".
- **`spec.bootstrap` is the customer path's sealed reference.**
  `internal/api/operations/v1alpha1/types.go` defines it as `SealedInput`:
  the name and digest of a `SealedPayload`. `internal/allocation/allocator.go`
  writes it when a Metal `Installation` names a `bootstrapConfigRef`.
- **`SealedPayload` is a per-operation copy of customer bootstrap data.**
  `internal/sealed/sealed.go`: the Fleet provider reads a customer Secret of
  type `metal.datumapis.com/bootstrap` (keys `userData` and
  `sshAuthorizedKeys`, UTF-8, at most 64 KiB), and seals it with a random
  32-byte salt. The digest covers the salt and the data, "so a staff member
  who can read the operation cannot confirm a guessed SSH key against it".
  The payload's name derives from the operation name and the digest. A sweep
  deletes it when its operation ends.
- **Only the coordinator reads the sealed store.**
  `config/components/device-operations/roles/coordinator.yaml` grants get,
  list, watch and delete; `installation-requester.yaml` grants create only.
  `crds/sealedpayloads.yaml` says why it is not a Secret: Milo grants
  permissions "per kind or per object, never per namespace".
- **A delivery path to the site exists and is switched off.**
  `internal/delivery/delivery.go` reads the payload and hands it to the site
  beside the assignment. `internal/coordination/transport.go` and `cell.go`
  carry it as a `MachineAllocationPayload`, behind `fixtureSeeds`, which the
  code marks "Enabled only by in-package tests; never configurable by a
  deployment". The hardware site already sets `Runner.Payloads`
  (`cmd/fleet-multiplane/site.go`).
- **The installer's config is small and served once.**
  `internal/httpsboot/install_contract.go` bounds `config.json` at 8 KiB and
  the window open request at 16 KiB. `internal/httpsboot/window.go` serves
  the config once and drops it; the endpoint holds windows in memory.
- **Nothing is encrypted at rest yet.** `docs/development/machine-images.md`
  lists encryption at rest for `SealedPayload` and
  `MachineAllocationPayload`, and an audit policy that omits their bodies,
  under "Not implemented yet".
- **Hardware.** The product owner reports full installs on two MSI
  CX171-S4056 servers in the Dallas staging lab on 2026-12-08, with the
  Debian 12 generic image. This tree does not record them: the status table
  in `docs/operations/https-install.md` still reads "Real hardware: The
  install has not run".

Three of these make `SealedPayload` the right carrier between the control
plane and the site, and the wrong object for a user to write:

- A staff installation's name is generated by the API server
  (`apiServerGeneratedName` in `install_service.go`), and a payload's name
  needs that name, so a user cannot create the payload first.
- The CRD requires `allocationName`, and a staff installation has no
  allocation. The sweep deletes a payload with no operation and no Active
  allocation.
- It serves one operation and is deleted with it, so it cannot be reused.

## Proposal

### User stories

- A staff member installs twenty servers from one Secret that creates an
  admin user, installs an SSH key and joins each server to a cluster.
- They rotate the SSH key by editing the Secret. Servers installed
  afterwards get the new key, and an install already running is unaffected.
- Automation installs only the content a person reviewed, and is refused if
  the Secret changed since.
- A staff member reads one installation and sees whether the OS booted and
  whether their configuration applied.
- A viewer of operations sees which Secret an installation used and learns
  nothing about its contents.

### What Fleet accepts

- **`user-data`: accepted, any text format.** Cloud-config, shell scripts,
  multipart MIME, `#include`, cloud-boothook and Jinja templates. Fleet does
  not parse it. It must be UTF-8, at most 64 KiB (the existing
  `sealed.MaxBytes`). Fleet writes the bytes to disk unchanged, which is what
  lets the installer prove them by digest.
- **`network-config`: never from the user.** Networking is managed by the
  platform. Fleet writes the only `network-config`, and the Secret has no
  key for one. See [Networking is not the user's](#networking-is-not-the-users).
- **`meta-data`: Fleet-owned.** Fleet sets `instance-id` and
  `local-hostname`. A user-set `instance-id` would break run-once handling.
- **`vendor-data`: not written.** Fleet needs nothing from it, because the
  report and the scrub are a systemd unit and not cloud-init modules.
  User-data can switch vendor-data off, so nothing Fleet depends on may live
  there.

### The API a user sees

The user stores their user-data in a Secret in the project where they create
installations. It is an ordinary Secret: they edit it in place, and the next
installation picks up the new content.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: edge-worker-cloud-init
  namespace: default
type: fleet.datumapis.com/cloud-init
stringData:
  user-data: |
    #cloud-config
    users:
      - name: ops
        groups:
          - sudo
        shell: /bin/bash
        sudo: ALL=(ALL) NOPASSWD:ALL
        ssh_authorized_keys:
          - ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExampleOnly ops@example
    packages:
      - chrony
    write_files:
      - path: /etc/motd
        content: |
          Installed by Fleet.
    runcmd:
      - systemctl enable --now chrony
```

The Secret's contract is Fleet's:

- **Type `fleet.datumapis.com/cloud-init`.** The type is the author's
  opt-in. The coordinator reads Secrets with its own identity, so it consumes
  only Secrets of this type. A requester cannot point an installation at
  some other Secret and have its contents written to a server.
- **The type names the format.** Another format would be another type, with
  its own keys, and no format field is needed.
- **One key, `user-data`,** named as cloud-init names the file. Any other
  key is refused, so a key Fleet does not act on is never silently ignored.
  In particular there is no `network-config` key.
- **No SSH key field.** cloud-init installs keys from user-data. A separate
  field would be a Fleet invention beside the standard one.
- **Limits.** UTF-8 text, at most 64 KiB, and at most 96 KiB once encoded,
  which are the sealed store's existing bounds (`internal/sealed/sealed.go`).
- **Why not `Opaque` with a documented key.** Any Opaque Secret that happens
  to hold a `user-data` key would then be installable by anyone who can
  create an installation.

They name the Secret on an installation. A name is all the reference needs.
Every other field is the staff install's existing shape:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  generateName: server-example-install-
  namespace: default
  labels:
    fleet.datumapis.com/device-uid: 0b1f6c0e-2c56-4f5e-9d53-6a0c4d1e7a11
spec:
  creator:
    username: staff@example.com
  deviceRef:
    name: server-example
  authority:
    serviceRequest:
      reason: bring up edge worker
  image:
    name: fleet-installer
    digest: sha256:<installer SHA256SUMS digest>
    firmwareModes:
      - UEFI
    downloads:
      - name: os
        reference: https://cloud.debian.org/images/cloud/bookworm/<build>/debian-12-generic-amd64-<build>.raw@sha256:<hex>
  bootstrapSecretRef:
    name: edge-worker-cloud-init
  bootInterface: eno1
  targetDisks:
    - serial:S5XXNA0R123456
  delivery:
    method: NetworkBoot
```

The installation's status says exactly what was installed. Fleet resolves
the name once, at admission, and writes what it found:

```yaml
status:
  phase: Succeeded
  resolvedBootstrap:
    secretName: edge-worker-cloud-init
    secretUID: 6f1d2c3b-4a59-4e68-9f70-8192a3b4c5d6
    secretResourceVersion: "48213377"
    digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
    digestKey: 3fa9c2e1
    resolvedAt: "2026-12-09T15:04:10Z"
  evidence:
    installerVerifiedBootstrap: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
    firstBoot:
      systemUUID: f4ae43d8-9887-01df-d311-debf4ad6466b
      rootDiskSerial: S5XXNA0R123456
      imageDigest: sha256:<hex>
      bootMode: UEFI
      reportedAt: "2026-12-09T15:09:07Z"
      from: 192.0.2.22
    bootstrap:
      result: done
      errors: 0
      warnings: 0
      scrubbed: true
      reportedAt: "2026-12-09T15:11:40Z"
```

`resolvedBootstrap` appears as soon as the installation is admitted, before
anything is sent to the server.

One whose configuration failed reads:

```yaml
status:
  phase: Failed
  reason: BootstrapFailed
  message: the OS is installed and reported its first boot; cloud-init ended with 2 errors; read /var/log/cloud-init.log on the server
```

If the first version ships without cloud-init result reporting (see
[Decisions](#decisions)), an installation with a Secret succeeds on the
first-boot report and says that the result is not known:

```yaml
status:
  phase: Succeeded
  message: the OS is installed and reported its first boot; this build does not report cloud-init's result
  evidence:
    bootstrap:
      result: unknown
```

#### Pinning exact content

A caller that wants "this exact content or refuse", such as automation that
promotes a reviewed configuration, adds the optional digest:

```yaml
  bootstrapSecretRef:
    name: edge-worker-cloud-init
    digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
```

If the Secret's content at admission has another digest, the installation
ends `Failed` with `BootstrapDigestMismatch` and nothing is sent.

How a caller gets the digest:

- **From an earlier installation's `status.resolvedBootstrap.digest`.**
  Anyone who can read installations can read it. This is the promotion
  flow: install one server by name, check it, then pin the digest it used
  for the rest.
- **Not from the Secret.** A Secret has no status, and the digest is keyed
  (see [The digest and its key](#the-digest-and-its-key)), so nobody but the
  coordinator can compute it.
- **Not from a dry run.** `--dry-run=server` runs the API server's admission
  webhooks. Custody's admission is a later pass of the coordinator, so a dry
  run never reaches it. A resolve-only request is possible later and is not
  in the first version.
- **From a refusal, if nothing else has been installed yet.** The
  `BootstrapDigestMismatch` message names the current digest, and nothing is
  sent to the server.

#### The digest and its key

The digest in the status is visible to every viewer of operations. It must
not let them test guesses of a low-entropy secret in the user-data, which is
why the sealed store salts its digests today. A Secret has nowhere for Fleet
to keep a salt without write access to it, so the salt is derived:

- The coordinator holds one 32-byte digest key.
- The salt for a Secret is `HMAC-SHA256(key, Secret UID)`.
- The digest is `sha256(salt || encoded data)`, in the encoding
  `internal/sealed` uses, exactly as the sealed store computes it today.

What follows:

- The same Secret with the same content always has the same digest, so an
  edit changes it and reverting the edit restores it.
- A Secret deleted and created again has a new UID and a new digest. An old
  pin never matches it.
- Two Secrets with equal content have different digests.
- Only the coordinator can compute a digest. The salt travels with the
  sealed copy as today; the key never leaves the coordinator.

The key's lifecycle:

- **Where it lives.** In the environment's secret manager, one per
  environment, mounted into the coordinator as a file. It is never in Git,
  an API object, a log or a status. The coordinator refuses to admit an
  installation that names a Secret when it has no key.
- **Its ID.** `status.resolvedBootstrap.digestKey` is the first 8 hex
  characters of the key's SHA-256. Two digests compare only when their key
  IDs are equal.
- **Rotation.** Replace the key and restart the coordinator. There is one
  key at a time and no re-keying. Rotate only when the key may have leaked.
- **Digests already recorded** stay as written, under the old key ID. They
  remain a record of what was installed, and can no longer be matched
  against new installations.
- **Callers who pinned** are refused `BootstrapDigestMismatch` until they
  pin a digest from an installation made under the new key. That is safe and
  noisy, so a rotation is announced to them first.
- **Installations in flight** are unaffected. Their digest is in custody and
  their salt travels with the sealed copy; no later check needs the key.
- **If the key leaks,** its holder can test guesses of user-data against
  digests they can read. They cannot read user-data with it.

#### Rules

- **Reference, not inline.** The installation carries a name. The bytes
  never enter an operation, its status, custody or a journal.
- **Resolved once, at admission.** The content, its digest, and the Secret's
  UID and resourceVersion are fixed in one step. Everything after admission
  is pinned to that digest.
- **Mutable.** An edit changes what the next admitted installation gets. An
  installation already admitted is unaffected: it holds its own sealed copy.
- **Deleting the Secret** does not affect an admitted installation. A later
  installation that names it is refused `BootstrapNotFound`.
- **Same namespace.** The reference is a local name in the installation's
  namespace. There is no cross-project reference.
- **Reusable.** Any number of installations may name one Secret, at whatever
  content it holds when each is admitted.

#### The field, and `spec.bootstrap`

`DeviceInstallation` gains `spec.bootstrapSecretRef`, with a required `name`
and an optional `digest`. It is Fleet's own field and mirrors no other
service's.

- **`spec.bootstrap` stays as it is:** a `SealedInput`, the name and digest
  of a `SealedPayload` that the requester sealed itself. It is for a service
  that reads the user's data under its own authority and hands Fleet the
  sealed result.
- **`spec.bootstrapSecretRef` asks the coordinator to do the sealing.** It
  is for a requester that cannot seal: a person, whose operation name is
  generated and so cannot name a payload in advance.
- **An installation sets at most one.**
- **The two refusals that exist today change differently.** Custody's
  (`ServiceInstallInputs` in `internal/custody/install_service.go`) stays
  for `spec.bootstrap`: a staff installation still never carries a sealed
  reference. The worker's (`BootstrapUnsupported` in
  `internal/site/redfishwork/httpsinstall.go`) is removed for an assignment
  whose snapshot records a resolved digest, and stays for `spec.bootstrap`.

### Validation errors

The create is rejected by the API server, with HTTP 403, when the requester
may not read the Secret they name:

- `the creator needs get on Secret "edge-worker-cloud-init" in namespace
  "default" to name it on an installation`
- `the creator's permission on Secret "edge-worker-cloud-init" could not be
  checked; try again`

No `DeviceInstallation` is stored in either case. The check does not say
whether the Secret exists.

A Secret has no status and Fleet does not validate it when it is written. A
missing or unusable Secret is found only when an installation that names it
is admitted. Each refusal below ends the installation `Failed` with nothing
sent to the server, and says what to change. No message quotes the Secret's
content, or names another Secret's type or keys.

| Reason | Raised by | Message |
| --- | --- | --- |
| `ServiceInstallInputs` | coordinator | `a staff installation names a bootstrap Secret, never a sealed payload` |
| `ServiceInstallInputs` | coordinator | `an installation names a bootstrap Secret or a sealed payload, not both` |
| `BootstrapUnsupported` | coordinator | `only a staff installation names a bootstrap Secret` |
| `BootstrapNotFound` | coordinator | `no Secret "edge-worker-cloud-init" in namespace "default"; create it with type fleet.datumapis.com/cloud-init and a user-data key` |
| `BootstrapUnavailable` | coordinator | `the coordinator is not permitted to read Secret "edge-worker-cloud-init" in namespace "default"` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init" is not of type fleet.datumapis.com/cloud-init; a Secret's type cannot be changed, so create a new one` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init" has no user-data key` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init" holds a key other than user-data` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init": user-data is empty` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init": user-data is not UTF-8 text` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init": user-data is <n> bytes; the limit is 65536` |
| `BootstrapInvalid` | coordinator | `Secret "edge-worker-cloud-init": user-data holds too many characters that need escaping` |
| `BootstrapDigestMismatch` | coordinator | `Secret "edge-worker-cloud-init" is at sha256:<current>, not the pinned sha256:<pinned>` |
| `BootstrapUnavailable` | coordinator | `the sealed bootstrap payload cannot be read` |
| `BootstrapUnsupported` | coordinator | `a site serving the Device cannot receive bootstrap data` |
| `BootstrapUnsupported` | worker | `this site's installer build takes no bootstrap data` |
| `InputMismatch` | site | `the bootstrap payload was not delivered` |
| `InputMismatch` | site | `the bootstrap payload does not match the admitted digest` |

A Secret the coordinator cannot read for a passing reason refuses nothing:
the installation stays `Pending` and is checked again, as a staff
installation already does when its allocations cannot be read, until the
five-minute staff expiry cancels it.

The reasons `BootstrapUnavailable`, `BootstrapUnsupported` and
`InputMismatch` exist today, with two of the coordinator's messages in
`internal/custody/kinds.go` and both `InputMismatch` messages in
`internal/site/payload.go`. `BootstrapNotFound` and `BootstrapInvalid` exist
as names in `internal/sealed/sealed.go`. `BootstrapDigestMismatch` and every
other message are new. Failures after the server boots are in
[Failures and retry](#failures-and-retry).

### Per-device values and templating

Fleet does no templating. The bytes the user stored are the bytes on disk.

- **Hostname.** Fleet writes `local-hostname` in `meta-data`, set to the
  Device's name from `spec.deviceRef.name`. cloud-init applies it unless
  user-data sets `hostname` or `fqdn`.
- **Anything else per device.** The user starts user-data with
  `## template: jinja` and reads cloud-init's own instance data, such as
  `{{ v1.local_hostname }}` and `{{ v1.instance_id }}`. This is standard
  cloud-init and needs nothing from Fleet.

One Secret therefore serves many servers with no name in it.

## Design details

### Authorization and audit

Who can do what:

- **Write user-data:** anyone who may create or edit Secrets in the project.
  Fleet adds no author role. In Milo `v0.36.9`, the version `go.mod` pins,
  the shipped `core-editor` role holds
  `core.miloapis.com/secrets.create`, `update` and `patch`
  (`config/roles/core-editor.yaml` in that module).
- **Read user-data:** anyone who may read Secrets in the project, and the
  coordinator.
- **Request an installation:** a new role,
  `fleet.datumapis.com-device-installation-operator`, which creates
  `DeviceInstallation` and inherits the operations viewer. No shipped role
  lets a person create one: of the roles in
  `config/components/device-operations/roles`, only
  `device-installation-requester`, the Fleet provider's, holds
  `deviceinstallations.create`.
- **Name a Secret on an installation:** the requester must also be able to
  `get` that Secret. The new role does not grant it; a requester who uses
  Secrets holds Secret read from another role, such as Milo's `core-reader`.
  See [Who holds the roles](#who-holds-the-roles).
- **See what was installed:** the operations viewer reads installations, so
  it sees the Secret's name, UID, resourceVersion and keyed digest, and
  nothing else.

Mutability moves authority to whoever may edit the Secret. They decide what
runs as root on every server later installed by that name. A caller that
must not be affected by another person's edit pins the digest.

#### Who holds the roles

The design creates two powers, so there are two staff groups. The group
names below are proposals. Neither group exists today.

- **Install operators** (proposed `fleet-install-operators`). The staff who
  run servers day to day, the same people who would hold the power and
  commissioning operator roles. They hold:
  - `fleet.datumapis.com-device-installation-operator`
  - Milo's `core-reader`, for Secret read in the install project
- **Config authors** (proposed `fleet-install-config-authors`). They hold
  Milo's `core-editor`, which writes Secrets and inherits `core-reader`.
  They hold no install role. This is the stronger power: they decide what
  runs as root on every server later installed from a Secret.

How the groups are used:

- **Staging.** Both groups may have the same members.
- **Production.** The groups are kept separate, so no one person can both
  change what runs as root and install it. Operators pin the digest of a
  config that was reviewed.
- **First members.** Each group starts with one member, Scot Wells, in every
  environment. With the same single member in both groups, the production
  separation is not in effect. It takes effect when a second person joins
  either group and the two groups stop sharing a member. Splitting the
  groups is a named follow-up, not a blocker.
- **A dedicated install project.** The install project is the provider
  project: a `bootstrapSecretRef` names a Secret beside the installation.
  It holds no Secret other than cloud-init ones, and no workload of another
  team. Secret access is per kind, so anything else kept there is readable
  by both groups and by the coordinator. The review before rollout checks
  this.
- **Groups, not people, and in Git.** Roles are bound to the groups, never
  to an individual, and the bindings are checked in.
- **Not in this repository.** Fleet defines the roles. The groups, their
  members and the `PolicyBinding`s are deployment wiring. They belong to
  the repository of the environment that deploys Fleet; for Datum that is
  the infra repository.

An example of the three bindings. Names in angle brackets are placeholders:

```yaml
apiVersion: iam.miloapis.com/v1alpha1
kind: PolicyBinding
metadata:
  name: fleet-install-operators-install
  namespace: <binding namespace>
spec:
  roleRef:
    name: fleet.datumapis.com-device-installation-operator
    namespace: <namespace Fleet's roles are installed in>
  subjects:
    - kind: Group
      name: fleet-install-operators
      namespace: <group namespace>
      uid: <UID of the Group>
  resourceSelector:
    resourceRef:
      apiGroup: resourcemanager.miloapis.com
      kind: Project
      name: <install project>
      uid: <UID of the Project>
---
apiVersion: iam.miloapis.com/v1alpha1
kind: PolicyBinding
metadata:
  name: fleet-install-operators-secret-read
  namespace: <binding namespace>
spec:
  roleRef:
    name: core-reader
    namespace: <namespace Milo's roles are installed in>
  subjects:
    - kind: Group
      name: fleet-install-operators
      namespace: <group namespace>
      uid: <UID of the Group>
  resourceSelector:
    resourceRef:
      apiGroup: resourcemanager.miloapis.com
      kind: Project
      name: <install project>
      uid: <UID of the Project>
---
apiVersion: iam.miloapis.com/v1alpha1
kind: PolicyBinding
metadata:
  name: fleet-install-config-authors-secret-write
  namespace: <binding namespace>
spec:
  roleRef:
    name: core-editor
    namespace: <namespace Milo's roles are installed in>
  subjects:
    - kind: Group
      name: fleet-install-config-authors
      namespace: <group namespace>
      uid: <UID of the Group>
  resourceSelector:
    resourceRef:
      apiGroup: resourcemanager.miloapis.com
      kind: Project
      name: <install project>
      uid: <UID of the Project>
```

What was checked, in Milo `v0.36.9`:

- **Verified.** A subject of kind `Group` that is not a `system:` group
  must carry `name`, `namespace` and `uid`; a validation rule on `Subject`
  refuses it otherwise (`pkg/apis/iam/v1alpha1/policybinding_types.go`).
  `Group` and `GroupMembership` are Milo kinds. `core-reader` holds
  `secrets.get`, `list` and `watch`; `core-editor` inherits it and adds
  `secrets.create`, `update`, `patch` and `delete` (`config/roles`).
- **A consequence.** The binding carries the Group's UID, so the Group must
  exist before its bindings are written, and a Group that is deleted and
  made again needs its bindings updated.
- **Wider than Secrets.** Milo ships no role that holds only Secret
  permissions. Both core roles also cover the other core kinds, such as
  ConfigMaps. A narrower role would be a new role in the deploying
  repository.
- **Not verified.** That a binding on the Project reaches the Secrets and
  installations under it; this is the same inference as for the
  coordinator, below. Which namespaces hold the bindings, the groups and
  the roles in a Datum environment. Whether either group or any binding
  exists in a live environment. Milo's own sample for a group binding uses
  a `targetRef` field that the pinned type does not have, so the sample was
  not used for the selector.

#### The requester must be able to read the Secret

- **Where it is enforced.** In the creator webhook, which the API server
  already calls on every `DeviceInstallation` create
  (`config/components/device-operations/webhook.yaml`). For a create that
  sets `bootstrapSecretRef`, it runs a SubjectAccessReview for the caller:
  `get` on that Secret, by name, in the installation's namespace.
- **Why there and not in the coordinator.** `spec.creator` carries a
  username and a UID, and no groups
  (`internal/api/operations/v1alpha1/types.go`). A review made later from
  those two would deny everyone whose access comes from a group. The webhook
  has the caller's whole identity, and the registration service that hosts
  it already runs reviews with username, UID, groups and extras
  (`Authorize` in `internal/registration/runtime.go`).
- **Fail closed.** A review that cannot be made rejects the create.
- **What it does not cover.** Access removed between the create and the
  admission, which is at most the five-minute staff expiry.
- **The type check stays.** The coordinator still acts only on Secrets of
  Fleet's type, so a requester who can read some other Secret still cannot
  have it written to a server.

Existing admission still applies, in order:

1. The creator webhook rejects a `spec.creator` that is not the caller, and
   now a caller who may not read the named Secret.
2. Custody classifies the creator as staff and requires `serviceRequest`.
3. `checkServiceInstallation` requires the one staff shape. It now accepts
   `bootstrapSecretRef` and still refuses `bootstrap`.
4. The new bootstrap checks run, then the existing delivery and network
   checks.

#### The coordinator reads Secrets

The coordinator resolves the reference, because it admits the operation and
is the only identity that may read the sealed store. A staff installation
has no service in between to read the Secret for it. That the coordinator
can read every Secret in the provider project is accepted.

- **Role change.** `fleet.datumapis.com-device-coordinator` gains
  `core.miloapis.com/secrets.get`,
  `fleet.datumapis.com/sealedpayloads.create` and, for warning events,
  `core.miloapis.com/events.create`. On Secrets it gets `get` only: it reads
  one Secret by name, through to the API server, and keeps no cache of
  Secrets. It gets no `list`, `watch` or write.
- **A tested rule changes on purpose.**
  `docs/development/device-custody.md` says "no role reads a Secret or a
  bootstrap payload", and
  `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`
  (`internal/api/operations/v1alpha1/config_test.go`) fails on any
  permission Fleet's own protected resources do not declare, and pins each
  role's exact permission list. The new rule: the coordinator, and no other
  Fleet role, holds `secrets.get`; no Fleet role holds any other verb on
  Secrets; only the coordinator reads `SealedPayload`. The test and the
  document are updated to say so.
- **Blast radius.** The coordinator can read every Secret in the provider
  project, not only the ones of Fleet's type. The type check limits what it
  acts on, not what it can read.
- **The other direction.** Every person and identity that can read Secrets
  in that project can read every installation's user-data. Requesters who
  use Secrets are now among them.

What was checked about narrower grants:

- **Verified, from Milo `v0.36.9` in the module cache.** A `PolicyBinding`'s
  `resourceSelector` is exactly one of `resourceRef`, one named instance
  pinned by UID, or `resourceKind`, every instance of a kind
  (`pkg/apis/iam/v1alpha1/policybinding_types.go`). There is no selector by
  namespace, label or Secret type. Secrets are a protected resource,
  `core-secret`, parented to the Project
  (`config/protected-resources/core/secret.yaml`).
- **Read in this repository.** `crds/sealedpayloads.yaml` says Milo grants
  "per kind or per object, never per namespace".
- **Inferred, not verified.** That a binding whose `resourceRef` names one
  Secret is enforced by the authorizer for a `get` of that Secret. That a
  binding on the Project reaches the Secrets under it. Neither was run.
- **Not on disk.** This repository holds no `PolicyBinding`, so how the
  coordinator's role is bound in any environment, and the provider
  project's real name, are not shown here. The synthetic staging overlay
  takes the name from `FLEET_PROVIDER_PROJECT_NAME`.

A rollout step, done by a person in each environment's provider project
before the coordinator's new permission is bound there:

- list the Secrets that exist, and move out any the coordinator should not
  be able to read;
- list who holds Secret read, since they will read user-data;
- confirm the project holds no Secret other than install Secrets, since
  both staff groups read every Secret in it.

#### Audit

- **The request.** The installation's immutable spec: creator,
  `serviceRequest.reason`, the Secret's name, and the pinned digest if the
  caller set one.
- **What was resolved.** Custody's active operation records the Secret's
  UID, resourceVersion, keyed digest and key ID in its admission snapshot,
  with the admission time. The coordinator copies them to
  `status.resolvedBootstrap`. Custody's record is the authority; the status
  is its copy.
- **What reached the disk.** Evidence holds the digest the installer
  verified on disk, cloud-init's result with an error count and warning
  counts, and whether the seed was scrubbed. Never error or warning text.
- **Who wrote the content.** The platform's API audit log for the Secret.
  The write that produced `secretResourceVersion` is the one that set the
  installed content.

The audit trail identifies the content by digest. It does not keep the
content: see [Accepted trade-offs](#accepted-trade-offs).

### The data path

1. **Write.** The user creates or edits the Secret. Fleet is not involved.
2. **Request.** A staff member creates the `DeviceInstallation` with the
   Secret's name, and a digest only if they want to pin. The creator
   webhook rejects the create unless the caller may `get` that Secret.
3. **Admit.** One step fixes the content:
   1. The coordinator reads the Secret once, through to the API server.
      That one object, with its data, UID and resourceVersion, is the
      snapshot. The coordinator does not read it again for this admission.
   2. It checks the type, the key, UTF-8 and the size.
   3. It derives the salt from its key and the UID, and computes
      `sha256(salt || encoded data)`. If the reference pins a digest, the
      two must be equal, or the installation is refused
      `BootstrapDigestMismatch`.
   4. It creates the operation's `SealedPayload` from the snapshot, named
      `sealed.Name(operation, digest)`.
   5. It updates custody. That one write admits the operation and records
      the digest, UID and resourceVersion in the admission snapshot. It is
      the commit point.
4. **Deliver.** The courier reads the `SealedPayload` and recomputes its
   digest. **Check 1** (`internal/delivery/delivery.go`). It hands the
   payload to the site beside the assignment, never inside it. The
   assignment carries custody's snapshot, and the site takes the payload's
   name and digest from that, not from the transport.
5. **Receive.** The site runner reads the payload and recomputes its digest.
   **Check 2** (`Payload.Matches` in `internal/site/payload.go`), before
   anything is sent.
6. **Open the window.** The worker adds `bootstrap` (digest, salt, data) to
   the installer config in the window open request. The window record it
   keeps in the site store holds the digest only. The endpoint recomputes
   the digest, **check 3**, and refuses the open with 400 on a mismatch.
7. **Fetch.** The server boots the installer, which fetches `config.json`
   once over HTTPS with the pinned boot root. The endpoint drops its copy as
   it serves it.
8. **Verify.** The installer recomputes the digest from the salt and data.
   **Check 4**, before the image is downloaded or any disk is opened for
   writing.
9. **Write.** The installer writes the image as today, mounts the root,
   confirms cloud-init is present, and writes the seed.
10. **Read back.** The installer unmounts the root, mounts it read-only and
    compares `user-data` on disk with what it holds. **Check 5.** It posts
    `written` with the digest, and powers off. The worker powers the disk on
    only if that status carries exactly the admitted digest.
11. **First boot.** cloud-init reads the seed. The Fleet unit posts the
    first-boot report as today.
12. **Result and scrub.** The Fleet unit waits for cloud-init to finish,
    scrubs the user-data from the disk, and posts the bootstrap result.
13. **Finish.** The worker returns evidence and closes the window. Custody
    accepts `Succeeded` only if `installerVerifiedBootstrap` equals the
    digest in its own admission snapshot and the result is `done`.
    **Check 6.**
14. **Clean up.** The site deletes its payload when the result is stored
    (`dropPayload` in `internal/site/payload.go`). The coordinator's sweep
    deletes the `SealedPayload`, and the hub its transport copy. No copy of
    the installed content remains in Fleet.

#### An edit that races an admission

- **The admitted content is the object read in step 3.1.** An edit stored
  before that read is included. An edit stored after it is not, and waits
  for the next installation.
- **Nothing is read twice,** so the digest, the sealed copy and the recorded
  resourceVersion always describe the same bytes.
- **The custody write decides.** If it fails, nothing was admitted. The next
  pass starts again from a fresh read and may resolve newer content, under a
  new payload name. The earlier copy is named by no admitted operation and
  is swept.
- **The user can always tell which side of the edit they got:**
  `status.resolvedBootstrap.secretResourceVersion` and `digest` say so. A
  caller that cannot accept either answer pins the digest.
- **A resourceVersion also moves when only metadata changes.** Two
  installations with different resourceVersions and the same digest got the
  same content.

#### Why the pin is in custody and not the spec

An operation's spec is immutable and written by the requester, who does not
know the digest. Today the site trusts a sealed reference because it comes
from the admitted inputs (`Assignment.Sealed` in `internal/site/payload.go`).
The resolved digest is instead recorded where the coordinator records what
admission saw: the Device snapshot's bounded `extra` fields
(`SnapshotExtra` in `internal/custody/registry.go`), which the assignment
already carries to the site (`Assignment.Snapshot` in
`internal/site/runner.go`). Custody's input digest still covers the spec,
which holds the name and any pinned digest.

#### Changes this needs

In the frozen contract, `internal/httpsboot/install_contract.go`:

- `InstallConfig.bootstrap`, with the limits for a config that carries one
  raised from 8 KiB to 192 KiB and for the open request from 16 KiB to
  208 KiB.
- `InstallerStatus.bootstrap`, the digest verified on disk.
- A bootstrap result route beside the report route, carrying the result,
  `scrubbed` and the bounded warning counts, and its record in
  `WindowStatus`.
- `bootstrap` printed as `[redacted]` under every `fmt` verb and `slog`, as
  the report token is.

The decoders are strict, so an older installer, endpoint or worker refuses a
newer peer before any BMC write, as with earlier contract changes.

In the control plane:

- A Fleet-owned reader for Secrets of type `fleet.datumapis.com/cloud-init`,
  and the coordinator's digest key.
- `SealedPayload.spec.allocationName` becomes optional.
- The installation kind's `SnapshotExtra` records the resolved digest, UID
  and resourceVersion, and `OperationStatus` gains `resolvedBootstrap`.
- `Assignment.Sealed()` derives the sealed reference from the snapshot's
  digest and the operation name when the inputs name a Secret.
- The sweep (`unneeded` in `internal/sealed/sealed.go`) keeps a payload
  whose operation is not yet admitted, or whose admitted digest derives the
  payload's name. Today it compares only `spec.bootstrap.ref` and would
  delete the copy.
- The evidence check in `internal/custody/kinds.go` compares
  `installerVerifiedBootstrap` with the snapshot's digest. Today it reads
  only `spec.bootstrap.digest`.
- `fixtureSeeds` on the hub and the cell becomes a deployment setting. See
  [Infrastructure needed](#infrastructure-needed).

### Failures and retry

Installer codes, in the style of `internal/osinstall/refusal.go`:

| Code | When | Disk may be written |
| --- | --- | --- |
| `bootstrap-digest-mismatch` | The salt and data do not hash to the config's digest | no |
| `bootstrap-undecodable` | The data is not exactly a bootstrap payload | no |
| `bootstrap-no-cloud-init` | The installed root has no cloud-init | yes |
| `seed-failed` (existing) | A seed file could not be written | yes |
| `bootstrap-readback-mismatch` | `user-data` on disk differs from the admitted bytes | yes |

A failure after the write disarms the disk as today, which removes the
report token. The disk holds the image with no usable seed.

What the installation ends as:

| What happened | Phase | Reason and message |
| --- | --- | --- |
| Any admission refusal above | `Failed` | As listed in [Validation errors](#validation-errors) |
| The installer posted a failure code | `Failed` | Existing message, with the code |
| `written` carried no digest, or another digest | `Failed` | `BootstrapUnverified`: `the installer did not verify the admitted bootstrap data on disk` |
| No first-boot report by the deadline | `Failed` | Existing: `the report window closed with no first-boot report` |
| First-boot report, then result `done` | `Succeeded` | |
| First-boot report, then result `error` | `Failed` | `BootstrapFailed`: `the OS is installed and reported its first boot; cloud-init ended with <n> errors; read /var/log/cloud-init.log on the server` |
| First-boot report, then no result by the deadline | `Failed` | `BootstrapUnconfirmed`: `the OS is installed and reported its first boot; cloud-init reported no result before the deadline` |
| First-boot report, on a build without result reporting | `Succeeded` | Message: `the OS is installed and reported its first boot; this build does not report cloud-init's result`; evidence `bootstrap.result: unknown` |

In the two `Failed` cases after a first-boot report the server is
installed, powered on and running. The
evidence keeps `firstBoot`, so the reader can tell a configuration problem
from an install problem. An installation without a configuration is
unchanged: it succeeds on the first-boot report.

Retry:

- **A finished installation is never retried in place.** The user creates a
  new one. It gets a new name, a new sealed copy and a new `instance-id`,
  and may name the same Secret.
- **Admission commits once.** A coordinator that crashed after creating the
  sealed copy and before the custody write starts again from a fresh read of
  the Secret. If the content is unchanged it finds the same copy
  under the same derived name and verifies it. If it changed, it writes a
  new copy and the old one is swept.
- **Delivery repeats safely.** The courier sends the same payload under the
  same derived name on every pass.
- **The config is single use.** The installer retries the fetch only when no
  response arrived, as today. A window the endpoint lost fails the install
  with its outcome unknown, as today.
- **A worker that resumes** reads the payload again from the site, and never
  from the site store.

### The seed on the installed disk

- **Datasource.** NoCloud, from the seed directory on the root filesystem,
  as today. The installer also writes
  `/etc/cloud/cloud.cfg.d/90-fleet-datasource.cfg` with `datasource_list`
  set to NoCloud only, so nothing on the boot network can supply user-data
  through a network datasource.
- **Files.** `meta-data` and `network-config` from Fleet; `user-data` from
  the user, mode `0600` in a `0700` directory. Without a Secret, `user-data`
  stays `#cloud-config\n{}\n`.
- **Precedence.** There is nothing to merge. The user controls `user-data`
  and no other seed file. Fleet controls the other seed files, the report
  and the scrub, and reads nothing from `user-data`.
- **Run once.** `instance-id` stays `fleet-<window key>`. The window key
  hashes the operation and its fence, so each installation is a new
  instance and a reboot is not.
- **Hostname.** `meta-data` carries `local-hostname`, the Device's name.
  This changes today's behaviour for every installation, with or without a
  Secret: today Fleet sets none and the image's default applies. A user
  overrides it with `hostname` or `fqdn` in user-data.
- **An image with no cloud-init.** The installer checks the mounted root for
  cloud-init before it seeds. With a Secret it fails
  `bootstrap-no-cloud-init`, and never installs a server that silently
  ignores the user's keys. Without one, it behaves as today. The disk is
  already written by then; checking before the write is deferred.

#### Networking is not the user's

Networking is platform-managed. Fleet writes the only `network-config`.

- **What Fleet prevents.** The Secret has no `network-config` key, and any
  key other than `user-data` is refused. cloud-init takes network
  configuration from the datasource and the system, not from user-data, so a
  `network:` section in user-data has no effect.
- **What Fleet cannot prevent.** User-data runs as root. `write_files`,
  `bootcmd`, `runcmd` and packages can rewrite the rendered network files or
  bring an interface down.
- **It is unsupported.** A server whose user-data changes networking is
  outside what Fleet supports. If the change lands before the first-boot
  report, the installation fails with no report. If it lands after, Fleet
  does not detect it.

#### Scrubbing the user-data after first boot

The user-data does not stay on the installed disk. Fleet's first-boot unit
removes it once cloud-init has finished with it.

- **By what.** The same systemd unit and script that send the first-boot
  report. Not vendor-data, which user-data can switch off.
- **When.** After cloud-init's final stage has ended, which the unit detects
  from `/run/cloud-init/result.json`, and before it posts the bootstrap
  result. It scrubs whether cloud-init ended with errors or not.
- **What is removed.**
  - The seed's `user-data`, replaced with `#cloud-config\n{}\n`. The file
    stays so the seed remains complete.
  - cloud-init's copies for this instance under `/var/lib/cloud/instance`:
    the raw and processed user-data, the merged cloud-config, the scripts it
    extracted, and its cached datasource object.
  - `/run/cloud-init/instance-data-sensitive.json`.
  - `/etc/fleet/report.json`, which holds the report token, after the last
    post.
- **What stays.** `meta-data`, `network-config`, the datasource file,
  cloud-init's run-once markers and its logs.
- **Later boots.** cloud-init finds the same seed with the same
  `instance-id`, so it sees the same instance, runs no per-instance module
  again, and does not fail for a missing seed. It reads an empty user-data.
  Anything the user marked to run on every boot does not run again; that is
  the cost of removing it.
- **Integrity checks.** Unaffected. The installer's read back and custody's
  proof both happen before the first boot. After the scrub nothing on the
  disk can be compared with the admitted digest, and nothing needs to be.
- **What is reported.** The result post carries `scrubbed`. The evidence
  records it.
- **What cannot be scrubbed.**
  - Anything the user's configuration wrote: files, accounts, keys, package
    configuration.
  - Anything a user script printed, in `/var/log/cloud-init-output.log` or
    the journal. Fleet leaves the logs because they are how a failed run is
    diagnosed.
  - Blocks the filesystem has freed and not overwritten. This is a delete,
    not a secure erase.
- **If cloud-init never finishes,** the unit scrubs nothing, since scripts
  may still be running from those files. It gives up at its time limit and
  the user-data stays on disk.
- **If user-data disables the unit,** nothing is scrubbed. Root can always
  do that.

The fallback, if validation shows that cloud-init re-runs or fails with the
copies gone: the unit also writes `/etc/cloud/cloud-init.disabled`, so
cloud-init does not run at all on later boots.

### Keeping the first-boot report working

This section describes the target, with cloud-init result reporting. The
first version may ship without the second post and the ordering; see
[Decisions](#decisions).

Fleet's parts do not depend on the user's parts being valid:

- **The report is not a cloud-init module.** It is a systemd unit and
  script the installer writes to disk. User-data that cloud-init cannot
  parse does not stop it.
- **Networking is a separate file.** `network-config` is read before
  user-data and is not affected by it.
- **The first report goes first.** The unit is ordered after
  `network-online.target` and before `cloud-config.service`. It makes its
  first attempt, for at most 90 seconds, before cloud-init's config and
  final stages run packages, `runcmd`, user scripts and `power_state`. It
  then keeps retrying in the background as today.
- **The result is a second post.** The unit waits for
  `/run/cloud-init/result.json`, scrubs the user-data, posts `done` or
  `error` with an error count, and deletes the report token. It sends no
  error text.

What Fleet cannot prevent, and how it ends:

- User-data runs as root. Early modules such as `bootcmd` and `write_files`
  run before the first report and can hang the boot, break the network or
  remove Fleet's unit. The installation then ends `Failed` with no
  first-boot report.
- A configuration that powers the server off or breaks the network after the
  first report ends `BootstrapUnconfirmed`.
- Root can read the report token and post a false `done`. That only marks
  the user's own installation `Succeeded`. The token works for one window,
  from the pinned source address, and reaches nothing else.

### cloud-init warnings

A warning from cloud-init does not fail the installation. It is shown as an
event on the installation and counted in its status.

#### What is a failure and what is a warning

Fleet draws the line where cloud-init draws it.

- **Failure.** cloud-init's own `errors`: `v1.errors` in
  `/run/cloud-init/result.json`, or any stage's `errors` in
  `/run/cloud-init/status.json`. One or more gives the result `error`, and
  the installation ends `BootstrapFailed`.
- **Warning.** Everything cloud-init files under a stage's
  `recoverable_errors` in `status.json`, whatever its level. cloud-init
  itself still reports the run as done, in a degraded state. That covers
  warnings, deprecations and schema problems, including a cloud-config it
  could not parse and skipped.
- **Severity.** The level cloud-init filed the entry under, lowercased:
  `warning`, `deprecated`, `error` or `critical`. A level Fleet does not
  know counts as `warning`.
- **Older cloud-init, with no `recoverable_errors`.** The unit counts the
  `WARNING` and `DEPRECATED` lines of this boot in
  `/var/log/cloud-init.log`, by the stage whose start line precedes them.
  It reads levels and stage names only.
- **Not measured.** If neither source can be read, the report carries no
  warnings field and the status omits `warnings`. An omitted count means
  unknown, never zero.

Which of these the image's cloud-init provides is version dependent and is
on the hardware validation list.

#### What travels

Warnings ride the bootstrap result post: installed OS to boot endpoint, to
the site worker in the window status, to the control plane in the result's
evidence.

Only three things are sent for each entry: a severity, a stage and a count.
No message text, no module name, no key name.

- **Why nothing more.** cloud-init's warning messages quote configuration:
  a schema warning names the offending key and may show its value. No
  filter can reliably remove a secret from free text, so no free text is
  sent.
- **How it is ensured.** Not by trusting the server. The endpoint and
  custody accept a severity from the four above, a stage from cloud-init's
  four (`init-local`, `init`, `modules-config`, `modules-final`) and an
  integer. Every field is from a closed set, so there is nowhere for
  content to ride, even from a server whose root posts its own report.
- **Bounds.** At most 16 entries, one for each severity and stage. Each
  count stops at 999, which then reads as "999 or more". The post is at
  most 1 KiB. All 16 entries fit in custody's 4 KiB evidence limit
  (`evidenceLimit` in `internal/custody/kinds.go`).
- **What is dropped.** The text of every warning, and counts above 999. A
  post whose warnings do not validate is refused with 400; the unit then
  posts the result once more without them, so a bad warnings list never
  costs the installation its result.

The user reads the text where it is safe to keep it: in
`/var/log/cloud-init.log` on the server.

#### What the user sees

The status keeps the counts, so they outlive the events:

```yaml
status:
  phase: Succeeded
  evidence:
    bootstrap:
      result: done
      errors: 0
      warnings: 3
      warningCounts:
        - severity: warning
          stage: modules-config
          count: 2
        - severity: deprecated
          stage: init
          count: 1
      scrubbed: true
      reportedAt: "2026-12-09T15:11:40Z"
```

The coordinator also writes one Event for each severity present, so at most
four for an installation:

- `type`: `Warning`
- `reason`: `CloudInitWarning`
- `involvedObject`: the `DeviceInstallation`, by name and UID
- `reportingComponent`: `fleet-coordinator`
- `message`: built by the coordinator from the counts, in a fixed form

```text
$ datumctl describe deviceinstallation server-example-install-x7k2p
...
Events:
  Type     Reason            Age   From               Message
  ----     ------            ----  ----               -------
  Warning  CloudInitWarning  2m    fleet-coordinator  cloud-init reported 2 warnings on first boot (modules-config: 2); the installation is not affected; read /var/log/cloud-init.log on the server
  Warning  CloudInitWarning  2m    fleet-coordinator  cloud-init reported 1 deprecation on first boot (init: 1); the installation is not affected; read /var/log/cloud-init.log on the server
```

- **No duplicates.** Each Event has a fixed name: the installation's name
  and the severity. A coordinator that repeats the write finds the Event
  there and leaves it. The number of warnings is in the message; the
  Event's own `count` stays 1.
- **A failed run too.** An installation that ends `BootstrapFailed` gets
  the same events for its warnings.
- **Without result reporting.** If the first version ships with
  `bootstrap.result: unknown`, nothing reports warnings: there are no
  events and no `warnings` field.

#### Who emits the events

- **Nothing in Fleet emits a control plane event today.** No Go code under
  `cmd` or `internal` uses an event recorder. The only event permission in
  `config` is the site's, for its leader-election Lease
  (`config/site/identity/site.yaml`).
- **The coordinator emits these.** It accepts the result, and it is the one
  writer of operation status. It writes them when it copies the evidence to
  the status.
- **A direct create, not a recorder.** A recorder folds repeats together in
  memory, which a coordinator restart would lose. A fixed name does it in
  the API.
- **Permission.** `fleet.datumapis.com-device-coordinator` gains
  `core.miloapis.com/events.create`. Milo `v0.36.9` declares events as the
  protected resource `core-event`
  (`config/protected-resources/core/event.yaml` in that module).
- **Reading them** needs event read in the project, which Milo's
  `core-reader` holds and Fleet's operations viewer does not. A viewer
  without it still sees the counts in the status.
- **Activity conventions.** This repository defines no activity policy and
  no event conventions to follow; its documents mention the platform's
  Activity service only as an audit of API requests. Describing these
  events to that service is a follow-up.

### Where the bytes exist

| Place | Form | Who can read | Until |
| --- | --- | --- | --- |
| The user's Secret | Plain, in the platform's Secret storage | Everyone with Secret read in the project, and the coordinator | The user edits or deletes it; no earlier content is kept |
| `SealedPayload` in the provider project | Plain, with its salt | Coordinator only | The operation ends and the sweep runs |
| `MachineAllocationPayload` on the hub, and the Karmada Work that wraps it | Plain | Hub and Karmada identities | The coordinator answers the result |
| `MachineAllocationPayload` on the cell | Plain | The site, by name only | The hub's copy is deleted |
| Site process memory | Plain | The site process | The result is stored |
| Worker to endpoint | HTTPS, behind the evidence bearer token | | In transit |
| Boot endpoint memory | Plain, inside the window's config | The endpoint process | Served once, or the window closes |
| Endpoint to installer | HTTPS, pinned boot root, capability URL, pinned source, single use | | In transit |
| Installer RAM | Plain; salt and raw payload stay in RAM | Root in the installer | Power off |
| Installed disk | `user-data` `0600`, plus cloud-init's own copies under `/var/lib/cloud/instance` | Root on the server | Fleet scrubs it when cloud-init finishes |

What the platform gives, and what Fleet must still do:

- **The Secret gets whatever the platform gives Secrets:** its storage
  encryption, its audit handling and its access model. Fleet builds none of
  that. Whether Milo encrypts Secrets at rest was not verifiable from this
  repository or the Milo module.
- **The sealed copies get nothing from that.** `SealedPayload` and
  `MachineAllocationPayload` are custom resources. A Secret-only encryption
  or audit rule does not cover them, and they sit on three API servers: the
  provider project's, the hub's and the cell's.
  `docs/development/machine-images.md` lists their encryption at rest and an
  audit policy that omits their bodies as not implemented. The first
  version ships without it; the exposure is spelled out under
  [Decisions](#decisions).
- **The digest key** is one more secret the coordinator holds, from the
  environment's secret manager.

Rules that hold everywhere:

- **Encrypted today:** every hop in transit.
- **Never stored outside the table:** the bytes, the salt, the digest key,
  or an unkeyed hash. Not in an operation, custody, an assignment, a
  handoff, the site store or journal, a window status, an event, a delivery
  record or evidence.
- **Never logged:** the bytes, the salt, and cloud-init's error text. The
  installer prints codes only. The endpoint's events name a route and a
  source, as today.
- **Readable on the installed disk:** the user-data and cloud-init's copies
  until the scrub, and after it only what the user's own configuration and
  scripts wrote or printed.
- **Trust that remains:** the boot endpoint holds the plain bytes and relays
  the installer's status, as it already does for the image digest and the
  report token. The admitted digest protects every hop before it.

### cloud-init behaviour this design relies on

These are cloud-init's behaviours, not this repository's, and must be
confirmed on the Debian 12 image in the staging lab before the feature is
enabled:

- A NoCloud seed directory on the root filesystem is found with
  `datasource_list` set to NoCloud only.
- `local-hostname` in `meta-data` sets the hostname when user-data sets none.
- `## template: jinja` user-data renders `v1.local_hostname`.
- User-data is consumed before `network-online.target`, and `runcmd`,
  package installs and `power_state` run in `cloud-config.service` and
  `cloud-final.service`.
- `/run/cloud-init/result.json` appears when the final stage ends and lists
  errors.
- A cloud-config that is not valid YAML is skipped with a warning and may
  still end with no error. `done` therefore means cloud-init finished with
  no recorded error, not that every key was applied. Fleet reports such a
  skip as a warning, where this cloud-init version records one.
- `hostname` or `fqdn` in user-data overrides `local-hostname`.
- A `network:` section in user-data changes nothing.
- After the scrub, with the seed's `user-data` emptied and the instance's
  cached copies removed, a reboot does not run per-instance modules again,
  does not regenerate SSH host keys or reset the hostname, and reports no
  error.
- The list of files under `/var/lib/cloud/instance` that hold user-data on
  this cloud-init version, including a rendered Jinja template.
- Whether this cloud-init version writes `recoverable_errors` in
  `status.json`, under which level names, and for which problems. If it does
  not, that its log has a stable level field and a start line for each
  stage.
- That a cloud-config it cannot parse is recorded as a warning by one of
  those two sources.

## Production readiness review questionnaire

### How is the feature enabled or disabled?

- Per environment, by the hub and cell setting that carries bootstrap
  payloads. With it off, admission refuses `BootstrapUnsupported` and
  nothing is sent.
- An installation with no `bootstrapSecretRef` behaves as today, apart from
  the hostname and the datasource file.

### What must operators monitor?

- Installations ending `BootstrapNotFound`, `BootstrapInvalid`,
  `BootstrapFailed`, `BootstrapUnconfirmed` or `BootstrapUnverified`.
- `SealedPayload` and `MachineAllocationPayload` counts returning to zero
  when no installation runs.

### How are failures recovered?

- Fix the Secret and create a new installation.
- A server left running after `BootstrapFailed` can be repaired by hand or
  reinstalled.

### What must upgrades preserve?

- The endpoint, the site and the installer move together, as today.
- The digest key, and the sealed encoding. A change to either changes every
  digest and breaks every pin.
- An installation admitted before an upgrade keeps the digest custody
  recorded for it.

## Decisions

Settled by the product owner. Each is reflected in the sections above.

1. **The sealed copies are not encrypted at rest in the first version.** It
   is a known limitation and a follow-up, not a rollout gate. The exposure,
   for as long as an installation runs and in any backup taken meanwhile:
   - `SealedPayload` in the provider project: the coordinator, and anyone
     with access to that API server's storage or its backups.
   - `MachineAllocationPayload` and its Karmada Work on the hub: the hub and
     Karmada identities, and anyone with access to the hub's storage or
     backups.
   - `MachineAllocationPayload` on the cell: the site, the cell's
     administrators, and anyone with access to the cell's storage or
     backups.
   - Audit logs on all three, if they record request bodies for these kinds.
2. **A failed cloud-init run should end the installation `Failed`.** This is
   the target, and not a hard requirement. If result reporting proves
   difficult, the first version ships without it: an installation with a
   Secret succeeds on the first-boot report, with
   `evidence.bootstrap.result: unknown` and a message that says so. What
   could make it difficult is the unverified behaviour in
   [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on):
   whether `result.json` reliably marks the end and the errors, whether the
   first report can be ordered ahead of the config stage, and whether a long
   run fits the 60-minute deadline. The scrub needs the same end-of-run
   signal and none of the rest, so it ships either way.
3. **The coordinator may read every Secret in the provider project.** A
   person reviews what each provider project holds before the permission is
   bound there.
4. **The coordinator holds a digest key.** Its lifecycle is in
   [The digest and its key](#the-digest-and-its-key).
5. **The requester must be able to read the Secret they name.** Enforced by
   a SubjectAccessReview in the creator webhook, which has the caller's
   groups. A requester who uses Secrets therefore holds Secret read in the
   project.
6. **Users do not configure networking.** Fleet owns `network-config`, and
   changing networking from user-data is unsupported.
7. **The hostname defaults to the Device's name,** for every installation.
8. **The user-data is scrubbed from the disk after first boot,** by Fleet's
   own unit, once cloud-init has finished.
9. **cloud-init warnings do not fail the installation.** They are shown as
   `CloudInitWarning` events on the installation and counted in its status,
   as counts by severity and stage and never as text. See
   [cloud-init warnings](#cloud-init-warnings).
10. **The per-installation sealed copy stays for staff installations.**
    Reading the user's Secret again at delivery was considered and refused.
    It would remove one of three at-rest copies; the hub and cell copies
    remain. The courier reads the payload on every pass
    (`Courier.Deliver` in `internal/delivery/delivery.go`), so an edit at
    any point in an installation would fail it, and "an installation in
    flight is unaffected by an edit" would no longer hold. Encrypting the
    sealed copies addresses the exposure on all three.
11. **Two staff groups hold the roles: install operators and config
    authors.** Separate in production, bound as groups, with bindings kept
    in the deploying environment's repository. Both start with one member,
    so the production separation is not yet in effect. See
    [Who holds the roles](#who-holds-the-roles).

## Accepted trade-offs

These follow from decisions already made and are not open.

- **Fleet does not keep what it installed.** The per-installation sealed
  copy is deleted when the installation ends. After a Secret is edited or
  deleted, an older installation's status still shows the digest, UID and
  resourceVersion it used, and those bytes can no longer be retrieved from
  Fleet. Someone who needs the old content keeps it in their own version
  control.
- **Nothing checks a Secret before an installation uses it.** There is no
  status and no `Ready` condition. A wrong type, a wrong key or an oversized
  value is found at admission, as a refused installation.
- **A user cannot compute or look up a digest.** It appears only on an
  installation's status.
- **The same name can install different content on different days.** That is
  what editing in place means. The status records which content each
  installation got, and a caller who needs one exact content pins the
  digest.
- **An edit reaches other people's later installations.** Whoever may edit
  the Secret carries that authority.
- **Everyone with Secret read in the project can read user-data,** and the
  coordinator can read every Secret there.
- **A requester who names a Secret can read every Secret in the project,**
  unless Milo enforces a narrower grant.
- **User-data marked to run on every boot runs once.** The scrub removes it.
- **A digest cannot be compared across Secrets.** Each has its own salt, and
  one created again under an old name gets a new one.

## Drawbacks

- User-data up to 64 KiB travels through the hub, Karmada and the cell as an
  API object, and sits in the endpoint's memory for each open window.
- `Succeeded` now waits for cloud-init, so a long package install can use
  up the 60-minute deadline.
- `done` does not prove every key applied. A cloud-config that cloud-init
  skipped shows as a warning event, not a failure.
- The content pin lives in custody's snapshot, not in the operation's spec,
  so the site reads the sealed reference from a second place.
- The coordinator holds a digest key, and losing it breaks every pin.

## Alternatives

- **A dedicated `BootstrapConfig` kind.** This design's earlier drafts.
  Dropped by the product owner for one model across staff and customer
  paths, less to build (no kind, no status controller, no author role), and
  the platform's own handling of Secrets. What it gave up: validation and a
  `Ready` condition before any installation, a digest the author could read
  from the object, a salt kept in the object's status with no key to manage,
  and a grant that reached one kind and no other Secret.
- **An `Opaque` Secret with a documented key.** Rejected. The type is the
  author's opt-in; without it any Secret with a `user-data` key could be
  written to a server by someone who cannot read it.
- **The `metal.datumapis.com/bootstrap` type the customer path reads
  today.** Rejected. Fleet must not depend on a higher-level service's
  contract. See [Existing coupling to Metal](#existing-coupling-to-metal).
- **Bake configuration into images.** Rejected. Every configuration needs
  its own image build and digest, secrets would sit in an image the
  installer fetches from a mirror, and one image could not serve many
  servers with different names.
- **An inline field on `DeviceInstallation`.** Rejected. The viewer role
  reads installations, the spec is immutable and kept, and the spec is
  copied into custody's inputs, the assignment, the handoff and the worker's
  inputs. Secrets would be in all of them, and could not be reused.
- **A config drive partition.** Rejected for now. The installer writes a
  fixed, digest-pinned raw image and checks the partition table for
  collisions; adding a partition changes what was verified and needs a
  filesystem tool in the installer. The seed directory is already what the
  installer writes. A config drive becomes useful for images whose root is
  not writable ext4.
- **Serve a network datasource from the boot endpoint after first boot.**
  Rejected. The endpoint would hold the bytes across the reboot instead of
  until the config is served, a restart would boot the server unconfigured,
  and the installed OS would depend on the endpoint and on working network
  before it has any configuration.
- **A required digest on the reference.** Rejected by the product owner:
  every request needed a lookup, for a guarantee most callers do not need.
  The optional digest keeps it for those who do.
- **Keep the per-installation copy, or a history of revisions, for audit.**
  Rejected. It would keep secrets at rest for as long as the installation
  record lives.
- **Read the Secret at delivery instead of copying it at admission.**
  Rejected. The site could receive content newer than what was admitted,
  and deleting the Secret would break an installation in flight.
- **Keep the salt on the Secret, in an annotation.** Rejected. The
  coordinator would need write access to every Secret in the project.
- **Derive the salt from the Secret's UID alone.** Rejected. The UID is in
  the installation's status, so every viewer could compute the salt.
- **A fresh salt for every installation,** as the customer path does today.
  Rejected. Equal content would never show as equal, and a pinned digest
  could never match.
- **Pin by resourceVersion instead of a digest.** Rejected as the only pin:
  it needs no key, but it refuses after a metadata-only change and cannot
  show that two installations got the same content. The coordinator-held
  key was accepted instead.
- **Put the resolved digest in the operation's spec.** Rejected. The spec is
  the requester's immutable request; a webhook that rewrote it would need to
  read Secrets too.
- **Let the user create the `SealedPayload`.** Rejected. Its name needs the
  operation's generated name, it requires an allocation, and it is swept
  with its operation.
- **An unkeyed `sha256` of the user-data.** Rejected. The digest is visible
  to every viewer and would let them test guesses of a low-entropy secret
  offline.
- **Fleet-side templating.** Rejected. Rendered bytes would differ per
  device, so no admitted digest could prove what reached the disk.
  cloud-init already templates.
- **One report, sent after cloud-init finishes.** Rejected. A configuration
  that powers off or breaks the network would look the same as an OS that
  never booted.
- **Deliver Fleet's report through vendor-data.** Rejected. User-data can
  disable vendor-data.

## Related ergonomics

This design does not change `spec.image.digest`. The same question applies
to it, and the recommendation is a follow-up.

- **What it is today.** The digest of the installer's `SHA256SUMS`. The
  worker accepts exactly one value, its own build's, and refuses any other
  with "the installation names installer ... and this site's build boots
  ..." (`internal/site/redfishwork/httpsinstall.go`). The requester looks it
  up for every build.
- **Recommendation: resolve it at admission too, and keep it as an optional
  pin.** The requester is not choosing anything: only one value can succeed.
  Requiring it is a lookup per build, and it fails good requests whenever a
  site rolls between the lookup and the install. A caller who wants "the
  build I tested or refuse" keeps the pin.
- **What the follow-up needs.** The coordinator does not know a site's
  build today; only the site and the endpoint do. Each site would publish
  its installer digest, admission would snapshot it as it will the bootstrap
  digest, and the status would show the resolved value.
- **Not the OS image.** The `os` download's `@sha256` digest stays required.
  It names content on a public mirror, and the digest is the only thing the
  installer trusts about it.

## Existing coupling to Metal

Fleet's device operations should not know Metal. Today they do. This design
adds no new reference and does not redesign the customer path.

There is no separate Metal module: `go.mod` requires none. The
`metal.datumapis.com` API group is defined inside this repository, in
`internal/api/v1alpha1/types.go` (and `provider.metal.datumapis.com` in
`internal/api/provider/v1alpha1/types.go`), with its CRDs in
`config/base/crd`. Packages in 24 directories under `cmd` and `internal`
import those types.

The references that touch bootstrap data and device operations:

- **`internal/sealed/sealed.go`.** The Secret type
  `metal.datumapis.com/bootstrap` and its keys `userData` and
  `sshAuthorizedKeys`. The sweep also reads a Metal `MachineAllocation` to
  decide whether a payload is still needed.
- **`internal/api/operations/v1alpha1/types.go`.** `SealedPayload` requires
  `allocationName`, and the kind's comments name the Fleet provider for
  Metal and its `Installation`.
- **`internal/allocation/allocator.go`.** Reads the Metal `Installation`'s
  bootstrap reference and seals what the caller read.
- **`internal/standalone/runner.go`.** Calls `sealed.Read` for that Secret.
- **`internal/custody`.** Two files import the Metal types, to read
  allocations when deciding who holds a Device.
- **`internal/site/seed.go` and `hack/local-vm/init`.** The seed archive
  decodes `userData` and `sshAuthorizedKeys`, and the lab installer writes
  the keys to root's `authorized_keys`.
- **`config/components/device-operations/roles`.** `coordinator.yaml` and
  `capacity-projector.yaml` grant `metal.datumapis.com` permissions.
- **`internal/milo/types.go` and `internal/projectdiscovery/config.go`.**
  The service name `metal.datumapis.com` and its quota resource.

Recommended follow-up, in its own change:

- The service that fulfils a customer's request translates the customer's
  input into Fleet's contract, a `fleet.datumapis.com/cloud-init` Secret or
  a sealed payload of the same encoding, so one type serves both paths.
- The Metal Secret type, its `sshAuthorizedKeys` key and the reader for them
  move out of `internal/sealed` into that service. A customer's SSH keys
  become cloud-init user-data there.
- `SealedPayload` stops naming an allocation.

## Open design questions

None. Each question raised during review is recorded under
[Decisions](#decisions).

## Implementation plan

Each step is one reviewable change. Steps 1 to 6 ship dark: the worker and
custody keep refusing until step 7. Step 9 is the target behaviour and may
follow the first version.

1. **Contract.** The `bootstrap` config field, the installer status field,
   limits and redaction, as types and validators only, with the contract
   document. *Staging:* none; unit tests.
2. **Installer.** Digest check, cloud-init check, `0600` seed, datasource
   file, read back, new codes, `local-hostname`. *Staging:* the simulated
   `https-install` acceptance with a synthetic config, plus negatives for
   each new code.
3. **First-boot unit: scrub.** Detect the end of cloud-init's final stage,
   scrub, then remove the token. The first-boot report is unchanged.
   *Staging:* the simulated acceptance; the user-data and cloud-init's
   copies are gone from the disk, and a reboot runs nothing again.
4. **Boot endpoint.** Accept and serve the larger config and recompute the
   digest. *Staging:* deploy the endpoint; an install with no Secret still
   succeeds.
5. **Site worker.** Accept `bootstrapSecretRef`, read the sealed reference
   from the snapshot, attach the payload at the open, gate the disk boot on
   the installer's digest, return evidence with `bootstrap.result: unknown`,
   declare the new reasons. *Staging:* the simulated acceptance end to end
   with a fixture payload.
6. **Custody, webhook, roles and the sealed store.** The spec field with its
   optional digest; the access review in the creator webhook; the Fleet
   Secret type's reader; the digest key and its ID; resolution at admission;
   the snapshot fields and `status.resolvedBootstrap`; the sealed copy; the
   sweep rule; optional `allocationName`; the evidence proof. The
   coordinator's two new permissions, the staff installation role, and the
   role test and custody document rewritten for the new Secret rule. Tests
   cover each refusal, a requester with and without Secret read, access held
   only through a group, an edit between the read and the custody write, a
   failed custody write followed by an edit, and a delete after admission.
   *Staging:* an installation by name shows `resolvedBootstrap` and is
   refused `BootstrapUnsupported`; a requester without Secret read is
   rejected at create; a wrong type, a missing Secret and a wrong pin are
   each refused with their message; no `SealedPayload` remains after any of
   them.
7. **Rollout: review, groups, then carry payloads to the hardware cell.** In
   the deploying environment's repository, not this one. A person reviews
   the Secrets and Secret readers in the staging provider project, and
   confirms it holds no Secret other than install Secrets. Then create the two
   groups, each with its one first member, and check in their bindings.
   Production gets the same steps before its first installation by name.
   Then bind the coordinator's permission, provision the digest key, and
   replace `fixtureSeeds` with a hub and cell setting, on in staging only.
   *Staging:* a synthetic Secret's content reaches the site; the payload
   objects are gone once the installation ends.
8. **Hardware validation in the Dallas staging lab,** on the two MSI
   CX171-S4056 servers with the Debian 12 generic image:
   - Positive, by name only: a user, a key, a package, a file and a
     `runcmd`; SSH in with the key; the hostname is the Device's name; the
     status shows the resolved digest.
   - `hostname` in user-data overrides the Device's name.
   - One Secret on both servers, with a Jinja hostname line.
   - After the first boot, the user-data is in none of the scrubbed places,
     including the rendered template. Reboot twice: nothing runs again, the
     SSH host keys and hostname are unchanged, cloud-init reports no error.
   - A `network:` section in user-data changes nothing.
   - Edit the Secret, install again, and see a new digest on the new
     installation and the old one unchanged on the first.
   - Edit the Secret while an installation is in flight: the server gets
     the content its status names.
   - Pin the first installation's digest after the edit:
     `BootstrapDigestMismatch`, nothing sent.
   - Delete the Secret after admission: the install completes.
   - `bootcmd` that takes the boot NIC down: no first-boot report.
   - Each item under
     [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on).
   The outcome decides whether step 9 is in the first version.
9. **cloud-init result reporting and warnings (target).** The result route,
   with warning counts, and its record in the window status; the
   coordinator's `CloudInitWarning` events and its event permission; the unit's ordering before `cloud-config.service`,
   bounded first attempt and result post with `scrubbed`; the worker's wait
   and the `BootstrapFailed` and `BootstrapUnconfirmed` outcomes; custody's
   proof that the result is `done`. *Staging, on hardware:* invalid YAML,
   and record what cloud-init reports; `runcmd` that exits non-zero ends
   `BootstrapFailed`; a deprecated key and an unparseable cloud-config each
   end `Succeeded` with a warning count and one event, and the event and
   status hold no text from the user-data; `power_state` power off ends
   `BootstrapUnconfirmed` with `firstBoot`; a run that powers off in `runcmd` still yields a
   first-boot report.
10. **Documents.** Update the HTTPS install operations guide, the install
    contract and the images and bootstrap status page.

Follow-ups after the first version:

- Encryption at rest, and audit without bodies, for `SealedPayload` and
  `MachineAllocationPayload` on the provider project, the hub and the cell.
- Moving the customer path onto the Fleet contract.
- Resolving `spec.image.digest` at admission.
- Split the groups: once a second person joins either group in production,
  remove the shared member from one of them, so the separation between
  writing a config and installing it takes effect.

## Infrastructure needed

- A 32-byte digest key for the coordinator in each environment, from that
  environment's secret manager.
- The coordinator's Secret read, bound in each provider project after its
  review.
- The two staff groups, their members and their bindings, in each
  environment's own repository.
- The hub and cell setting that carries bootstrap payloads, enabled per
  environment.
