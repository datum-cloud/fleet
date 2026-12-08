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
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)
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

- The user writes one reusable `BootstrapConfig` and names it, with its
  digest, on each `DeviceInstallation`.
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
- One configuration serves many installations.
- Treat the configuration as a secret from the API to the disk.
- A broken or hostile configuration cannot turn a failed install into a
  `Succeeded` one, and cannot reach another operation's data.

### Non-goals and deferred work

Out of scope for the first version, and deferred:

- **User-supplied `network-config`.** Fleet keeps writing the boot NIC's
  network configuration. Host network layout belongs to the
  [host networking enhancement](../host-network/README.md).
- **User-supplied `vendor-data` and `meta-data`.** Fleet owns both files.
- **Customer installations.** Only the staff HTTPS install runs on hardware
  today. The customer path keeps its existing contract and joins this data
  path later; see [open question 8](#open-design-questions).
- **Binary user-data** such as gzip. User-data is UTF-8 text. A multipart
  document can carry base64 parts.
- **A per-configuration `use` permission.** See
  [open question 4](#open-design-questions).
- **Linting user-data** at create time.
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
  permissions per kind, never per namespace.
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

- A staff member installs twenty servers from one configuration that creates
  an admin user, installs an SSH key and joins each server to a cluster.
- A staff member reads one installation and sees whether the OS booted and
  whether their configuration applied.
- A viewer of operations sees which configuration an installation used and
  learns nothing about its contents.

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

The user creates a `BootstrapConfig` in the provider project:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: BootstrapConfig
metadata:
  name: edge-worker-v1
  namespace: default
spec:
  cloudInit:
    userData: |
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

They read back its digest:

```yaml
status:
  digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
  salt: 3q2+7wAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
  userDataBytes: 412
  conditions:
    - type: Ready
      status: "True"
      reason: Sealed
      message: the configuration is sealed and can be named by an installation
      lastTransitionTime: "2026-12-09T15:00:00Z"
```

They name it on each installation. Every other field is the staff install's
existing shape:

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
  bootstrapConfigRef:
    name: edge-worker-v1
    digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
  bootInterface: eno1
  targetDisks:
    - serial:S5XXNA0R123456
  delivery:
    method: NetworkBoot
```

A successful installation reads:

```yaml
status:
  phase: Succeeded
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

One whose configuration failed reads:

```yaml
status:
  phase: Failed
  reason: BootstrapFailed
  message: the OS is installed and reported its first boot; cloud-init ended with 2 errors; read /var/log/cloud-init.log on the server
```

Rules:

- **Reference, not inline.** The installation carries a name and a digest.
  The bytes never enter an operation, its status, custody or a journal.
- **The digest is required.** It pins the content, so deleting a
  configuration and creating another under the same name cannot change an
  installation. It is the same salted digest the sealed store uses.
- **The digest is computed by the coordinator**, with a salt it generates,
  over the same encoding `internal/sealed` uses. A user never computes it.
- **Immutable.** A `BootstrapConfig` spec never changes. A change is a new
  object under a new name, as with images.
- **Same namespace.** The reference is a local name in the installation's
  namespace, the provider project. There is no cross-project reference.
- **Reusable.** Any number of installations may name one configuration.
  Deleting it does not affect an admitted installation, which holds its own
  sealed copy.
- **`spec.cloudInit` is a union with one member** today, so another format
  can be added without changing this one.
- **`spec.bootstrap` is unchanged.** It stays the sealed reference only the
  Fleet provider writes. An installation sets at most one of the two.

### Validation errors

Refused by the API server at create or update of a `BootstrapConfig`:

- `spec.cloudInit.userData` missing or empty: the schema's required and
  minimum-length errors.
- `spec.cloudInit.userData` longer than 65536 characters: the schema's
  maximum-length error.
- Any change to `spec`: `a bootstrap config never changes`.

Reported on the `BootstrapConfig` as `Ready=False`:

| Reason | Message |
| --- | --- |
| `BootstrapInvalid` | `userData is <n> bytes; the limit is 65536` |
| `BootstrapInvalid` | `userData holds too many characters that need escaping` |

An installation that cannot use its configuration ends `Failed` with nothing
sent to the server:

| Reason | Raised by | Message |
| --- | --- | --- |
| `ServiceInstallInputs` | coordinator | `a staff installation names a BootstrapConfig, never a sealed payload` |
| `ServiceInstallInputs` | coordinator | `an installation names a BootstrapConfig or a sealed payload, not both` |
| `BootstrapUnsupported` | coordinator | `only a staff installation names a BootstrapConfig` |
| `BootstrapNotFound` | coordinator | `no BootstrapConfig "edge-worker-v1" in this namespace` |
| `BootstrapInvalid` | coordinator | `BootstrapConfig "edge-worker-v1" is not Ready: <condition message>` |
| `BootstrapUnavailable` | coordinator | `BootstrapConfig "edge-worker-v1" does not have the pinned digest` |
| `BootstrapUnsupported` | coordinator | `a site serving the Device cannot receive bootstrap data` |
| `BootstrapUnsupported` | worker | `this site's installer build takes no bootstrap data` |
| `InputMismatch` | site | `the bootstrap payload was not delivered` |
| `InputMismatch` | site | `the bootstrap payload does not match the admitted digest` |

The reasons `BootstrapUnavailable`, `BootstrapUnsupported` and
`InputMismatch` exist today, with the coordinator's site message in
`internal/custody/kinds.go` and both `InputMismatch` messages in
`internal/site/payload.go`. `BootstrapNotFound` and `BootstrapInvalid` exist
in `internal/sealed/sealed.go` for the customer path. Every other message is
new. Failures after the server boots are in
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

One configuration therefore serves many servers with no name in it.

## Design details

### Authorization and audit

No shipped role lets a person create a `DeviceInstallation`: of the roles in
`config/components/device-operations/roles`, only
`device-installation-requester`, the Fleet provider's, holds
`deviceinstallations.create`. This design adds the staff role it needs.

New `ProtectedResource` `fleet.datumapis.com-bootstrapconfig`, parented to
the Project, with `list`, `get`, `watch`, `create` and `delete`, and no
`update` or `patch`.

Roles:

- **`fleet.datumapis.com-bootstrap-config-author`** (new): create, get,
  list, watch and delete `BootstrapConfig`. Holders can read stored
  user-data. See [open question 1](#open-design-questions).
- **`fleet.datumapis.com-device-installation-operator`** (new): create
  `DeviceInstallation`, and inherit the operations viewer. It cannot read a
  `BootstrapConfig`. Its holder gets a name and digest from an author.
- **`fleet.datumapis.com-device-coordinator`** (changed): get, list and
  watch `BootstrapConfig`, write its status, and create `SealedPayload`.
- **`fleet.datumapis.com-device-operations-viewer`** (unchanged): reads
  installations, so it sees the name and the salted digest, and nothing
  else.

Who may attach a configuration: anyone who may create a staff installation in
the project, for any `BootstrapConfig` in that project whose digest they
hold. The project is one trust domain in the first version.

Existing admission still applies, in order:

1. The creator webhook (`config/components/device-operations/webhook.yaml`)
   rejects a `spec.creator` that is not the caller.
2. Custody classifies the creator as staff and requires `serviceRequest`.
3. `checkServiceInstallation` requires the one staff shape. It now accepts
   `bootstrapConfigRef` and still refuses `bootstrap`.
4. The new bootstrap checks run, then the existing delivery and network
   checks.

The role test that walks every shipped role
(`TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`) is extended: only
the author and coordinator roles read `BootstrapConfig`, and no new role
reads `SealedPayload`.

Recorded for audit:

- The installation's immutable spec: creator, `serviceRequest.reason`, and
  the configuration's name and salted digest.
- Custody's active operation: creator and input digest, which covers the
  reference.
- Evidence: the digest the installer verified on disk, and cloud-init's
  result with an error count. Never error text.
- API audit logs for `BootstrapConfig`, `SealedPayload` and
  `MachineAllocationPayload` at metadata level, never request bodies.

### The data path

1. **Create.** The author creates a `BootstrapConfig`. The API server
   applies the schema and stores it.
2. **Seal.** The coordinator generates a 32-byte salt, encodes the user-data
   as `internal/sealed` does, and writes `status.salt`, `status.digest` and
   `Ready`. The digest is `sha256(salt || encoded data)`.
3. **Request.** A staff member creates the `DeviceInstallation` with the
   name and digest.
4. **Admit.** The coordinator reads the configuration through to the API
   server and recomputes the digest from the stored salt and spec.
   **Digest check 1:** it must equal the pinned digest. It then creates a
   `SealedPayload` for the operation with the same salt, data and digest,
   named `sealed.Name(operation, digest)`, and only then updates custody.
   Custody's input digest covers the reference.
5. **Deliver.** The courier reads the `SealedPayload`. **Digest check 2**
   (`internal/delivery/delivery.go`). It hands the payload to the site
   beside the assignment, never inside it. The site derives the payload's
   name and digest from the admitted inputs, not from the transport.
6. **Receive.** The site runner reads the payload. **Digest check 3**
   (`Payload.Matches` in `internal/site/payload.go`), before anything is
   sent.
7. **Open the window.** The worker adds `bootstrap` (digest, salt, data) to
   the installer config in the window open request. The window record it
   keeps in the site store holds the digest only. The endpoint recomputes
   the digest, **digest check 4**, and refuses the open with 400 on a
   mismatch.
8. **Fetch.** The server boots the installer, which fetches `config.json`
   once over HTTPS with the pinned boot root. The endpoint drops its copy as
   it serves it.
9. **Verify.** The installer recomputes the digest from the salt and data.
   **Digest check 5**, before the image is downloaded or any disk is
   opened for writing.
10. **Write.** The installer writes the image as today, mounts the root,
    confirms cloud-init is present, and writes the seed.
11. **Read back.** The installer unmounts the root, mounts it read-only and
    compares `user-data` on disk with what it holds. **Digest check 6.** It
    posts `written` with the salted digest, and powers off.
12. **Gate the disk boot.** The worker powers the disk on only if the
    installer's status carries exactly the admitted digest.
13. **First boot.** cloud-init reads the seed. The Fleet unit posts the
    first-boot report as today.
14. **Result.** The Fleet unit waits for cloud-init to finish and posts the
    bootstrap result.
15. **Finish.** The worker returns evidence and closes the window. Custody
    accepts `Succeeded` only if `installerVerifiedBootstrap` equals the
    pinned digest and the result is `done`. **Digest check 7.**
16. **Clean up.** The site deletes its payload when the result is stored
    (`dropPayload` in `internal/site/payload.go`). The coordinator's sweep
    deletes the `SealedPayload`, and the hub its transport copy.

Contract changes this needs, all in `internal/httpsboot/install_contract.go`:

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

Control-plane changes:

- `SealedPayload.spec.allocationName` becomes optional.
- The sweep (`unneeded` in `internal/sealed/sealed.go`) treats an operation
  whose `bootstrapConfigRef` derives the payload's name as naming it. Today
  it compares only `spec.bootstrap.ref` and would delete the copy.
- `Assignment.Sealed()` derives the sealed reference from
  `bootstrapConfigRef` and the operation name.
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
  and may name the same `BootstrapConfig`.
- **Admission is idempotent.** A coordinator that crashed after creating the
  sealed copy finds it under the derived name and verifies it. A copy whose
  operation was never admitted is swept.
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
| `BootstrapConfig` in the provider project | Plain, in the API store | Author role, coordinator | The author deletes it |
| `SealedPayload` in the provider project | Plain, with its salt | Coordinator only | The operation ends and the sweep runs |
| `MachineAllocationPayload` on the hub, and the Karmada Work that wraps it | Plain | Hub and Karmada identities | The coordinator answers the result |
| `MachineAllocationPayload` on the cell | Plain | The site, by name only | The hub's copy is deleted |
| Site process memory | Plain | The site process | The result is stored |
| Worker to endpoint | HTTPS, behind the evidence bearer token | | In transit |
| Boot endpoint memory | Plain, inside the window's config | The endpoint process | Served once, or the window closes |
| Endpoint to installer | HTTPS, pinned boot root, capability URL, pinned source, single use | | In transit |
| Installer RAM | Plain; salt and raw payload stay in RAM | Root in the installer | Power off |
| Installed disk | `user-data` `0600`, plus cloud-init's own copies under `/var/lib/cloud/instance` | Root on the server | The user removes it |

- **Encrypted today:** every hop in transit. Nothing at rest; that is listed
  as not implemented in `docs/development/machine-images.md` and is a gate
  for real secrets. See [open question 2](#open-design-questions).
- **Never stored outside the table:** the bytes, the salt, or an unsalted
  hash. Not in an operation, custody, an assignment, a handoff, the site
  store or journal, a window status, an event, a delivery record or
  evidence.
- **Never logged:** the bytes, the salt, and cloud-init's error text. The
  installer prints codes only. The endpoint's events name a route and a
  source, as today.
- **Readable on the installed disk:** the user-data, cloud-init's copies and
  its logs, including anything a user script prints. Fleet does not remove
  them. A user who wants them gone deletes them from `runcmd`.
- **Trust that remains:** the boot endpoint holds the plain bytes and relays
  the installer's status, as it already does for the image digest and the
  report token. The pinned digest protects every hop before it.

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
- An installation with no `bootstrapConfigRef` behaves as today, apart from
  the hostname and the datasource file.

### What must operators monitor?

- Installations ending `BootstrapFailed`, `BootstrapUnconfirmed` or
  `BootstrapUnverified`.
- `SealedPayload` and `MachineAllocationPayload` counts returning to zero
  when no installation runs.
- `BootstrapConfig` objects that are not `Ready`.

### How are failures recovered?

- Fix the configuration under a new name and create a new installation.
- A server left running after `BootstrapFailed` can be repaired by hand or
  reinstalled.

### What must upgrades preserve?

- The endpoint, the site and the installer move together, as today.
- A `BootstrapConfig` digest never changes once written. A change to the
  sealed encoding needs a new digest scheme, not a recomputation.

## Drawbacks

- User-data up to 64 KiB travels through the hub, Karmada and the cell as an
  API object, and sits in the endpoint's memory for each open window.
- `Succeeded` now waits for cloud-init, so a long package install can use
  up the 60-minute deadline.
- `done` does not prove every key applied on older cloud-init.
- Config authors can read every configuration in the project.

## Alternatives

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
  filesystem tool in the installer. The seed directory already works on the
  proven path. It becomes useful for images whose root is not writable ext4.
- **Serve a network datasource from the boot endpoint after first boot.**
  Rejected. The endpoint would hold the bytes across the reboot instead of
  until the config is served, a restart would boot the server unconfigured,
  and the installed OS would depend on the endpoint and on working network
  before it has any configuration.
- **A Kubernetes Secret as the user's object,** as the customer path uses.
  Rejected for staff. Milo grants per kind, never per namespace, so a role
  that reads this Secret in the provider project reads every Secret there.
- **Let the user create the `SealedPayload`.** Rejected. Its name needs the
  operation's generated name, it requires an allocation, and it is swept
  with its operation.
- **A write-only configuration with a client-computed digest.** Rejected for
  the first version. The author could not read status, list what exists or
  get the digest without reproducing the server's encoding.
- **Pin by UID instead of digest.** Rejected. The site could not verify the
  bytes it receives against the admitted inputs.
- **An unsalted `sha256` of the user-data.** Rejected. The digest is visible
  to every viewer and would let them test guesses of a low-entropy secret
  offline.
- **Fleet-side templating.** Rejected. Rendered bytes would differ per
  device, so no stored digest could prove what reached the disk. cloud-init
  already templates.
- **One report, sent after cloud-init finishes.** Rejected. A configuration
  that powers off or breaks the network would look the same as an OS that
  never booted.
- **Deliver Fleet's report through vendor-data.** Rejected. User-data can
  disable vendor-data.

## Open design questions

Each needs a product or security decision. The recommendation follows.

1. **May config authors read back stored user-data?** Recommend yes for the
   first version, with authoring a separate role from installing. If
   security requires write-only, add a readable receipt kind that carries
   only the digest and conditions.
2. **Is encryption at rest required before real secrets are used?**
   Recommend yes, on the provider project, the hub and the cell, with audit
   logging at metadata level. Staging validation with synthetic user-data
   may run before it.
3. **Should a failed or unconfirmed cloud-init run end the installation
   `Failed`?** Recommend yes. The repository's rule is that an uncertain
   result is not readiness, and the evidence still shows the OS booted.
4. **Is a per-configuration `use` permission needed?** Recommend no for the
   first version: one provider project is one trust domain. Add it together
   with the image-use check, which is also not implemented.
5. **Should users supply `network-config`?** Recommend no. Route network
   intent through the host networking enhancement, and leave scripts in
   user-data as the escape hatch.
6. **Should every installation get `local-hostname` from the Device name?**
   Recommend yes, including installations with no configuration. It changes
   today's default hostname.
7. **Should Fleet remove the seed's user-data after cloud-init finishes?**
   Recommend no for the first version. Document what stays on disk.
8. **Should the customer path keep its bootstrap Secret or move to
   `BootstrapConfig`?** Recommend keeping the Secret. A customer already
   controls Secrets in their own project, and both paths meet at the sealed
   store.
9. **Should a warning from cloud-init fail the installation?** Recommend no.
   Add a create-time lint for cloud-config later.
10. **Who holds the new staff installation role in staging and production?**
    Recommend naming the groups before the role ships.

## Implementation plan

Each step is one reviewable change. Steps 1 to 8 ship dark: the worker and
custody keep refusing until step 9.

1. **`BootstrapConfig` kind, protected resource and roles.** CRD, the two
   new roles, the coordinator's new permissions, the extended role test.
   *Staging:* an author creates one; an update is refused; a viewer token
   and an installation operator token get 403 on read.
2. **Coordinator seals configurations.** Salt, digest, `Ready`, the size
   conditions. *Staging:* create a valid and an oversized configuration and
   read both statuses.
3. **Contract.** The `bootstrap` config field, the installer status field,
   the result route, limits and redaction, as types and validators only,
   with the contract document. *Staging:* none; unit tests.
4. **Installer.** Digest check, cloud-init check, `0600` seed, datasource
   file, read back, new codes, `local-hostname`. *Staging:* the simulated
   `https-install` acceptance with a synthetic config, plus negatives for
   each new code.
5. **First-boot unit.** Ordering before `cloud-config.service`, the bounded
   first attempt, the result post. *Staging:* the simulated acceptance; a
   user-data that powers off in `runcmd` still yields a first-boot report.
6. **Boot endpoint.** Accept and serve the larger config, recompute the
   digest, take the result, show it in the window status. *Staging:* deploy
   the endpoint; an install with no configuration still succeeds.
7. **Site worker.** Accept `bootstrapConfigRef`, attach the payload at the
   open, gate the disk boot on the installer's digest, wait for the result,
   return evidence, declare the new reasons. *Staging:* the simulated
   acceptance end to end with a fixture payload.
8. **Custody and the sealed store.** The spec field, the admission checks,
   the sealed copy, the sweep rule, optional `allocationName`, the evidence
   proof. *Staging:* an installation with a configuration is refused
   `BootstrapUnsupported`, and no `SealedPayload` remains afterwards.
9. **Carry payloads to the hardware cell.** Replace `fixtureSeeds` with a
   hub and cell setting, on in staging only. *Staging:* a synthetic
   configuration reaches the site; the payload objects are gone once the
   installation ends.
10. **Hardware validation in the Dallas staging lab,** on the two MSI
    CX171-S4056 servers with the Debian 12 generic image:
    - Positive: a user, a key, a package, a file and a `runcmd`; SSH in with
      the key; the hostname is the Device's name; the result is `done`.
    - One configuration on both servers, with a Jinja hostname line.
    - Invalid YAML, and record what cloud-init reports.
    - `runcmd` that exits non-zero: `BootstrapFailed`.
    - `power_state` power off: `BootstrapUnconfirmed`, with `firstBoot`.
    - `bootcmd` that takes the boot NIC down: no first-boot report.
    - The configuration deleted after admission: the install completes.
    - A wrong pinned digest: `BootstrapUnavailable`, nothing sent.
    - Each item under
      [cloud-init behaviour this design relies on](#cloud-init-behaviour-this-design-relies-on).
11. **Documents.** Update the HTTPS install operations guide, the install
    contract and the images and bootstrap status page.

## Infrastructure needed

- Encryption at rest for `BootstrapConfig`, `SealedPayload` and
  `MachineAllocationPayload` on the provider project, the federation hub
  and its Work objects, and the cell.
- An API audit policy that records those kinds at metadata level.
- The hub and cell setting that carries bootstrap payloads, enabled per
  environment.
