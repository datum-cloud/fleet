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
  - [Where the bytes exist](#where-the-bytes-exist)
  - [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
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
The installation reaches `Succeeded` only when cloud-init finished without
error.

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

- **User-supplied `network-config`.** Fleet keeps writing the boot NIC's
  network configuration. Host network layout belongs to the
  [host networking enhancement](../host-network/README.md).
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
  Ignition, envelope encryption to a site key, and removing the seed after
  first boot.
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
- **`network-config`: Fleet-owned.** In NoCloud it is a separate file that
  replaces, never merges with, another. A user file could remove the boot
  NIC that the first-boot report needs. Users can still change networking
  from user-data (`write_files` and `runcmd`), at their own risk.
- **`meta-data`: Fleet-owned.** Fleet sets `instance-id` and
  `local-hostname`. A user-set `instance-id` would break run-once handling.
- **`vendor-data`: not written.** Fleet needs nothing from it, because the
  report is a systemd unit and not a cloud-init module. User-data can switch
  vendor-data off, so nothing Fleet depends on may live there.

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
  `network-config` and `vendor-data` can be added later under the names
  cloud-init already uses.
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

- The coordinator holds one 32-byte digest key per provider project, from
  the environment's secret manager.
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
- Rotating or losing the key changes every digest. Existing pins then
  refuse, which is safe, and old statuses can no longer be matched to new
  ones.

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
  `deviceinstallations.create`. The new role reads no Secret; its holder is
  told the name.
- **See what was installed:** the operations viewer reads installations, so
  it sees the Secret's name, UID, resourceVersion and keyed digest, and
  nothing else.

Who may attach a Secret: anyone who may create a staff installation in the
project, for any Secret of the Fleet type in that project, by name.

Mutability moves authority to whoever may edit the Secret. They decide what
runs as root on every server later installed by that name. A caller that
must not be affected by another person's edit pins the digest.

Existing admission still applies, in order:

1. The creator webhook (`config/components/device-operations/webhook.yaml`)
   rejects a `spec.creator` that is not the caller.
2. Custody classifies the creator as staff and requires `serviceRequest`.
3. `checkServiceInstallation` requires the one staff shape. It now accepts
   `bootstrapSecretRef` and still refuses `bootstrap`.
4. The new bootstrap checks run, then the existing delivery and network
   checks.

#### The coordinator reads Secrets

The coordinator resolves the reference, because it admits the operation and
is the only identity that may read the sealed store. A staff installation
has no service in between to read the Secret for it.

- **Role change.** `fleet.datumapis.com-device-coordinator` gains
  `core.miloapis.com/secrets.get` and
  `fleet.datumapis.com/sealedpayloads.create`. It gets `get` only: it reads
  one Secret by name, through to the API server, and keeps no cache of
  Secrets. It gets no `list`, `watch` or write.
- **This reverses a tested rule.** `docs/development/device-custody.md` says
  "no role reads a Secret or a bootstrap payload", and
  `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`
  (`internal/api/operations/v1alpha1/config_test.go`) fails on any
  permission Fleet's own protected resources do not declare, and pins each
  role's exact permission list. Both change with this design.
- **Blast radius.** With a grant on the kind, or on the project, the
  coordinator can read every Secret in the provider project, not only the
  ones of Fleet's type. The type check limits what it acts on, not what it
  can read.
- **The other direction.** Every person and identity that can read Secrets
  in that project can read every installation's user-data.

Whether Milo can scope the grant more narrowly:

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

A person must check before rollout, in each environment's provider project:

- which Secrets exist there today, and whether the coordinator may read all
  of them;
- who holds Secret read there, since they will read user-data;
- whether Milo encrypts Secrets at rest and audits them without bodies.

A per-Secret binding, if it is enforced, would narrow the grant, at the cost
of one UID-pinned binding per Secret that breaks when the Secret is created
again. See [open question 3](#open-design-questions).

#### Audit

- **The request.** The installation's immutable spec: creator,
  `serviceRequest.reason`, the Secret's name, and the pinned digest if the
  caller set one.
- **What was resolved.** Custody's active operation records the Secret's
  UID, resourceVersion and keyed digest in its admission snapshot, with the
  admission time. The coordinator copies them to
  `status.resolvedBootstrap`. Custody's record is the authority; the status
  is its copy.
- **What reached the disk.** Evidence holds the digest the installer
  verified on disk, and cloud-init's result with an error count. Never error
  text.
- **Who wrote the content.** The platform's API audit log for the Secret.
  The write that produced `secretResourceVersion` is the one that set the
  installed content.

The audit trail identifies the content by digest. It does not keep the
content: see [Accepted trade-offs](#accepted-trade-offs).

### The data path

1. **Write.** The user creates or edits the Secret. Fleet is not involved.
2. **Request.** A staff member creates the `DeviceInstallation` with the
   Secret's name, and a digest only if they want to pin.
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
12. **Result.** The Fleet unit waits for cloud-init to finish and posts the
    bootstrap result.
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
- A bootstrap result route beside the report route, and its record in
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

In the last two cases the server is installed, powered on and running. The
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
  the user, mode `0600` in a `0700` directory. Without a configuration,
  `user-data` stays `#cloud-config\n{}\n`.
- **Precedence.** There is nothing to merge. The user controls `user-data`
  and no other seed file. Fleet controls the other seed files and the
  report, and reads nothing from `user-data`.
- **Run once.** `instance-id` stays `fleet-<window key>`. The window key
  hashes the operation and its fence, so each installation is a new
  instance and a reboot is not. The seed stays on disk, so later boots find
  the same instance and run nothing again.
- **An image with no cloud-init.** The installer checks the mounted root for
  cloud-init before it seeds. With a configuration it fails
  `bootstrap-no-cloud-init`, and never installs a server that silently
  ignores the user's keys. Without one, it behaves as today. The disk is
  already written by then; checking before the write is deferred.

### Keeping the first-boot report working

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
  `/run/cloud-init/result.json`, posts `done` or `error` with an error
  count, and deletes the report token. It sends no error text.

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
| Installed disk | `user-data` `0600`, plus cloud-init's own copies under `/var/lib/cloud/instance` | Root on the server | The user removes it |

What the platform gives, and what Fleet must still do:

- **The Secret gets whatever the platform gives Secrets:** its storage
  encryption, its audit handling and its access model. Fleet builds none of
  that. Whether Milo encrypts Secrets at rest was not verifiable from this
  repository or the Milo module; it is on the pre-rollout check list.
- **The sealed copies get nothing from that.** `SealedPayload` and
  `MachineAllocationPayload` are custom resources. A Secret-only encryption
  or audit rule does not cover them, and they sit on three API servers: the
  provider project's, the hub's and the cell's.
  `docs/development/machine-images.md` lists their encryption at rest and an
  audit policy that omits their bodies as not implemented. That stays a gate
  for real secrets. See [open question 1](#open-design-questions).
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
- **Readable on the installed disk:** the user-data, cloud-init's copies and
  its logs, including anything a user script prints. Fleet does not remove
  them. A user who wants them gone deletes them from `runcmd`.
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
  no recorded error, not that every key was applied.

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
- **A digest cannot be compared across Secrets.** Each has its own salt, and
  one created again under an old name gets a new one.

## Drawbacks

- User-data up to 64 KiB travels through the hub, Karmada and the cell as an
  API object, and sits in the endpoint's memory for each open window.
- `Succeeded` now waits for cloud-init, so a long package install can use
  up the 60-minute deadline.
- `done` does not prove every key applied on older cloud-init.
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
  show that two installations got the same content. It is the fallback if a
  coordinator-held key is not acceptable; see
  [open question 4](#open-design-questions).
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

Each needs a product or security decision. The recommendation follows.

1. **Is encryption at rest required before real secrets are used?**
   Recommend yes, for the sealed copies on the provider project, the hub and
   the cell, with their bodies kept out of audit logs. Confirm what the
   platform does for Secrets. Staging validation with synthetic user-data
   may run before it.
2. **Should a failed or unconfirmed cloud-init run end the installation
   `Failed`?** Recommend yes. The repository's rule is that an uncertain
   result is not readiness, and the evidence still shows the OS booted.
3. **Is it acceptable for the coordinator to read every Secret in the
   provider project?** Recommend yes for the first version, with `get` only
   and the type check, after a person reviews what that project holds. If it
   is not, test whether Milo enforces a per-Secret binding, or keep
   bootstrap Secrets in a project that holds nothing else.
4. **Is a coordinator-held digest key acceptable?** Recommend yes. The
   fallback is to pin by resourceVersion and show no comparable digest.
5. **Must the requester be able to read the Secret they name?** Recommend
   no. It would give every installation operator Secret read. The Secret's
   type is the opt-in.
6. **Should users supply `network-config`?** Recommend no. Route network
   intent through the host networking enhancement, and leave scripts in
   user-data as the escape hatch.
7. **Should every installation get `local-hostname` from the Device name?**
   Recommend yes, including installations with no Secret. It changes today's
   default hostname.
8. **Should Fleet remove the seed's user-data after cloud-init finishes?**
   Recommend no for the first version. Document what stays on disk.
9. **Should a warning from cloud-init fail the installation?** Recommend no.
10. **Who holds the staff installation role in staging and production?**
    Recommend naming the groups before the role ships.

## Implementation plan

Each step is one reviewable change. Steps 1 to 6 ship dark: the worker and
custody keep refusing until step 7.

1. **Contract.** The `bootstrap` config field, the installer status field,
   the result route, limits and redaction, as types and validators only,
   with the contract document. *Staging:* none; unit tests.
2. **Installer.** Digest check, cloud-init check, `0600` seed, datasource
   file, read back, new codes, `local-hostname`. *Staging:* the simulated
   `https-install` acceptance with a synthetic config, plus negatives for
   each new code.
3. **First-boot unit.** Ordering before `cloud-config.service`, the bounded
   first attempt, the result post. *Staging:* the simulated acceptance; a
   user-data that powers off in `runcmd` still yields a first-boot report.
4. **Boot endpoint.** Accept and serve the larger config, recompute the
   digest, take the result, show it in the window status. *Staging:* deploy
   the endpoint; an install with no Secret still succeeds.
5. **Site worker.** Accept `bootstrapSecretRef`, read the sealed reference
   from the snapshot, attach the payload at the open, gate the disk boot on
   the installer's digest, wait for the result, return evidence, declare the
   new reasons. *Staging:* the simulated acceptance end to end with a
   fixture payload.
6. **Custody, roles and the sealed store.** The spec field with its optional
   digest; the Fleet Secret type's reader; the digest key; resolution at
   admission; the snapshot fields and `status.resolvedBootstrap`; the sealed
   copy; the sweep rule; optional `allocationName`; the evidence proof. The
   coordinator's two new permissions, the staff installation role, and the
   role test and custody document that say no role reads a Secret. Tests
   cover each refusal, an edit between the read and the custody write, a
   failed custody write followed by an edit, and a delete after admission.
   *Staging:* after the pre-rollout Secret review, an installation by name
   shows `resolvedBootstrap` and is refused `BootstrapUnsupported`; a wrong
   type, a missing Secret and a wrong pin are each refused with their
   message; no `SealedPayload` remains after any of them.
7. **Carry payloads to the hardware cell.** Replace `fixtureSeeds` with a
   hub and cell setting, on in staging only. *Staging:* a synthetic Secret's
   content reaches the site; the payload objects are gone once the
   installation ends.
8. **Hardware validation in the Dallas staging lab,** on the two MSI
   CX171-S4056 servers with the Debian 12 generic image:
   - Positive, by name only: a user, a key, a package, a file and a
     `runcmd`; SSH in with the key; the hostname is the Device's name; the
     result is `done`; the status shows the resolved digest.
   - One Secret on both servers, with a Jinja hostname line.
   - Edit the Secret, install again, and see a new digest on the new
     installation and the old one unchanged on the first.
   - Edit the Secret while an installation is in flight: the server gets
     the content its status names.
   - Pin the first installation's digest after the edit:
     `BootstrapDigestMismatch`, nothing sent.
   - Delete the Secret after admission: the install completes.
   - Invalid YAML, and record what cloud-init reports.
   - `runcmd` that exits non-zero: `BootstrapFailed`.
   - `power_state` power off: `BootstrapUnconfirmed`, with `firstBoot`.
   - `bootcmd` that takes the boot NIC down: no first-boot report.
   - Each item under
     [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on).
9. **Documents.** Update the HTTPS install operations guide, the install
   contract and the images and bootstrap status page.

## Infrastructure needed

- A 32-byte digest key for the coordinator in each environment, from that
  environment's secret manager.
- Encryption at rest for `SealedPayload` and `MachineAllocationPayload` on
  the provider project, the federation hub and its Work objects, and the
  cell, and an audit policy that omits their bodies.
- Confirmation of how the platform stores and audits Secrets.
- The hub and cell setting that carries bootstrap payloads, enabled per
  environment.
- A review, by a person, of the Secrets and Secret readers in each provider
  project.
