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
reported no error. That is not proof the configuration did what its author
intended: cloud-init can skip a configuration it cannot parse and still
report no error, which Fleet shows as a warning. Once cloud-init is done,
Fleet removes the user-data from the disk and switches cloud-init off.

- The user puts their user-data in a Secret of a Fleet-owned type, edits it
  in place like any Secret, and names it on each `DeviceInstallation`. No
  digest is needed.
- At admission Fleet resolves the name to exact content, pins everything
  after that to its digest, and shows the digest in the installation's
  status.
- Fleet carries the bytes unchanged from the API to the installed disk and
  proves, by digest, that the installer wrote exactly what was admitted.
- Fleet keeps its own boot NIC networking and first-boot report outside the
  user's configuration, so a configuration that breaks the boot, or that
  cloud-init reports an error for, is reported as a failure.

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
- A configuration cannot make an OS that did not install or did not boot
  read as `Succeeded`, and cannot reach another operation's data.
- `Succeeded` means cloud-init reported no error. It does not mean the
  configuration did what its author intended.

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

Each statement was read in the named file.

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
- **The installer's config is small and served to one holder.**
  `internal/httpsboot/install_contract.go` bounds `config.json` at 8 KiB and
  the window open request at 16 KiB. `internal/httpsboot/window.go` serves
  the config to the capability's holder at the pinned address until the
  installer's first status and then drops it; the endpoint keeps a window's
  plaintext in a Secret in its cluster until then.
- **Nothing is encrypted at rest yet.** `docs/development/machine-images.md`
  lists encryption at rest for `SealedPayload` and
  `MachineAllocationPayload`, and an audit policy that omits their bodies,
  under "Not implemented yet".
- **Hardware.** This repository records no install on real hardware: the
  status table in `docs/operations/https-install.md` reads "Real hardware:
  The install has not run".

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
- Automation installs only content that an earlier installation already
  used, and is refused if the Secret changed since. A pin cannot name
  content that was only read: see
  [Pinning exact content](#pinning-exact-content).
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

What to avoid in user-data, in this version:

- **Do not restart the server before cloud-init ends.** A `reboot` or
  `shutdown` in a script, and `package_reboot_if_required: true`, end the
  installation `Failed` with `BootstrapUnconfirmed` on a server that is
  installed and working. `package_upgrade: true` on a fresh image often
  brings a new kernel, so the pair is an easy way to get there.
- **Restart as cloud-init's own last step.** `power_state` acts after
  cloud-init has ended, and Fleet reports the result it recorded before
  the restart, so the installation ends `Succeeded`:

  ```yaml
  package_upgrade: true
  power_state:
    mode: reboot
    condition: test -f /var/run/reboot-required
  ```

  This follows from the design of the two units, under
  [If the server reboots during the run](#if-the-server-reboots-during-the-run).
  It rests on cloud-init writing its result before `power_state` acts,
  which is on the hardware validation list. No other restart during the
  first boot succeeds in this version.
- **`power_state` with `mode: poweroff` may end `BootstrapUnconfirmed`,**
  if the last report does not get out before the server is off.
- **Nothing runs on a later boot.** cloud-init is switched off after its
  first run.
- **For automation:** `BootstrapUnconfirmed` means the OS is installed and
  the configuration's result is not known. Check the server. It is not a
  reason to install again.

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
    name: <image name>
    digest: sha256:<image digest>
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
      systemUUID: 0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021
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

A caller that wants "the same content as that earlier installation, or
refuse", such as automation that promotes a tested configuration, adds the
optional digest:

```yaml
  bootstrapSecretRef:
    name: edge-worker-cloud-init
    digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
```

If the Secret's content at admission has another digest, the installation
ends `Failed` with `BootstrapDigestMismatch` and nothing is sent.

What a pin proves, and what it does not:

- **It proves sameness with an earlier installation.** The digest is keyed,
  so nobody can compute it from the text they read. A digest exists only
  once an installation has resolved the Secret.
- **It does not prove what a reviewer read.** A reviewer who reads the
  Secret and approves it has no digest to hand on. An edit between their
  read and the first installation is not caught by any pin.
- **So the review that counts is of content that has been installed once,**
  for example in staging: install by name, check the server, review the
  content then, and pin the digest that installation recorded.
- A resolve-only request, which would give a digest without installing, is
  a follow-up.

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
may not read Secrets across the project:

- `the creator needs get on every Secret in namespace "default" to name one
  on an installation; a grant on one Secret is not enough; ask for Secret
  read across the project`
- `the creator's permission to read Secrets in namespace "default" could not
  be checked; try again`

No `DeviceInstallation` is stored in either case. The check does not read
the Secret or say whether it exists.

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
| `BootstrapUnavailable` | coordinator | `waiting: the coordinator is not permitted to read Secret "edge-worker-cloud-init" in namespace "default"; bind the role fleet.datumapis.com-device-bootstrap-reader to its identity in this project`. The installation is `Pending`, not `Failed`: see below |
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

A read of the Secret fails in two ways, and neither refuses:

- **The API server answered forbidden.** The installation waits with
  `BootstrapUnavailable`, as in the table, because the role can be bound
  after the installation is created. The message names the missing role.
- **A timeout, a server error or throttling.** The installation waits with
  the same reason, and the message names the error.

In both cases the installation stays `Pending` and is checked again, as a
staff installation already does when its allocations cannot be read,
until the five-minute staff expiry cancels it. The expiry's message repeats
what it waited for.

A Secret that does not exist is `BootstrapNotFound`, not either of these.

The reasons `BootstrapUnavailable`, `BootstrapUnsupported` and
`InputMismatch` exist today, with two of the coordinator's messages in
`internal/custody/kinds.go` and both `InputMismatch` messages in
`internal/site/payload.go`. `BootstrapNotFound` and `BootstrapInvalid` exist
as names in `internal/sealed/sealed.go`. `BootstrapDigestMismatch` and every
other message are new. Failures after the server boots are in
[Failures and retry](#failures-and-retry).

### Per-device values and templating

Fleet does no templating. The bytes the user stored are the bytes on disk.

- **Hostname.** Fleet writes `local-hostname` in `meta-data`: the Machine's
  name, or the Device's name for a staff installation. The rule is under
  [The seed on the installed disk](#the-seed-on-the-installed-disk).
  cloud-init applies it unless user-data sets `hostname` or `fqdn`.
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
  `get` every Secret in the project. A grant on one Secret is not enough.
  The new role does not grant it; a requester who uses Secrets holds
  project-wide Secret read from another role, such as Milo's `core-reader`.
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
  - Milo's `core-reader`, for Secret read across the install project,
    which is what the create check asks for
- **Config authors** (proposed `fleet-install-config-authors`). They hold
  Milo's `core-editor`, which writes Secrets and inherits `core-reader`.
  They hold no install role. This is the stronger power: they decide what
  runs as root on every server later installed from a Secret.

How the groups are used:

- **Staging.** Both groups may have the same members.
- **Production.** The groups are kept separate, so no one person can both
  change what runs as root and install it. Operators pin the digest that
  an earlier installation of the config recorded, for example the one in
  staging. A pin means "the same content that installation used", so the
  review is of content that has already been installed once.
- **Shared members.** While the two groups share their only member, the
  separation is not in effect. It takes effect when the groups stop sharing
  a member. Splitting them is a named follow-up, not a blocker.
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
  the repository of the environment that deploys Fleet.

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

#### The requester must be able to read Secrets in the project

- **Where it is enforced.** In the creator webhook, which the API server
  already calls on every `DeviceInstallation` create
  (`config/components/device-operations/webhook.yaml`). For a create that
  sets `bootstrapSecretRef`, it runs a SubjectAccessReview for the caller:
  `get` on Secrets in the installation's namespace, with no resource name.
- **Why no name.** A grant on one Secret is pinned to that Secret's UID
  (`resourceRef` in Milo's `PolicyBinding`), and the review and the
  coordinator's later read are both by name. A review by name could pass
  for one object and the coordinator then read another: delete the Secret
  between the two, create one under the same name, and a requester gets the
  contents of a Secret they could never read. A review with no name passes
  only for a caller who may read every Secret in the project, so whichever
  object carries the name at admission, the caller could have read it.
- **What it costs.** A grant on a single Secret is not enough to name it.
  Only project-wide Secret readers can install from a Secret. The install
  operators group holds exactly that.
- **Why there and not in the coordinator.** `spec.creator` carries a
  username and a UID, and no groups
  (`internal/api/operations/v1alpha1/types.go`). The webhook has the
  caller's whole identity. What a review made later from those two would
  answer depends on the authorizer:
  - Kubernetes RBAC takes the caller's groups from the review, so it would
    deny everyone whose access comes from a group.
  - Milo's OpenFGA authorizer ignores the groups in the review. It checks the
    caller's UID against relationships stored in OpenFGA, and group
    memberships are stored there by UID. So it would still find access that
    comes from a group. It takes the project from the review's extra fields,
    which `spec.creator` does not carry either. Read in
    `milo-os/openfga-provider` `v0.7.25`
    (`internal/webhook/subjectaccessreview_authorizer.go` and
    `internal/openfga/group_member_reconciler.go`), not run.
- **What the webhook needs, and lacks today.** Its package comment says it
  "reads nothing, keeps no state and holds no credentials"
  (`internal/custody/creatorwebhook/handler.go`). The registration service
  that hosts it (`cmd/fleet-registration/main.go`) does run reviews, through
  `Authorize` in `internal/registration/runtime.go`, but that function
  fixes the API version to `v1alpha1` and the namespace to the inventory
  namespace, so it cannot ask about a Secret. The handler gains a reviewer
  backed by the service's project client, and `Authorize` takes the version
  and the namespace from its caller.
- **Not yet verified against Milo.** A review with no resource name is how
  the Kubernetes API asks about every object of a kind. That Milo's
  authorizer answers it that way was not run. If it allowed the holder of
  a single-Secret grant, the swap above would be open again; the plan's
  test against a running Milo settles it.
- **Fail closed.** A review that cannot be made rejects the create.
- **Checked once, at create.** The coordinator does not check the caller
  again when it reads the Secret at admission, at most five minutes after
  the create. A caller who loses access in between still gets that one
  installation. This is accepted. A second check would need a permission to
  ask what any user may do, and Milo cannot limit that permission to one
  project today, which is a wider exposure than the gap it would close.
- **The type check stays.** The coordinator still acts only on Secrets of
  Fleet's type.
- **What the recorded UID is for.** `status.resolvedBootstrap.secretUID` and
  `secretResourceVersion` are an audit record of which object was read. They
  protect nothing. The protection is the project-wide review.

Existing admission still applies, in order:

1. The creator webhook rejects a `spec.creator` that is not the caller, and
   now a caller who names a Secret without project-wide Secret read.
2. Custody classifies the creator as staff and requires `serviceRequest`.
3. `checkServiceInstallation` requires the one staff shape. It now accepts
   `bootstrapSecretRef` and still refuses `bootstrap`.
4. The new bootstrap checks run, then the existing delivery and network
   checks.

#### The coordinator reads Secrets

The coordinator resolves the reference, because it admits the operation and
is the only identity that may read the sealed store. A staff installation
has no service in between to read the Secret for it. That the coordinator
can read every Secret in the provider project, where bootstrap payloads are
on, is accepted.

- **A role of its own.** `fleet.datumapis.com-device-bootstrap-reader` holds
  `core.miloapis.com/secrets.get` and nothing else. An environment binds it to
  the coordinator's identity only where bootstrap payloads are on. The
  coordinator reads one Secret by name, through to the API server, and keeps
  no cache of Secrets. It gets no `list`, `watch` or write.
- **Role change.** `fleet.datumapis.com-device-coordinator` gains
  `fleet.datumapis.com/sealedpayloads.create` and, for warning events,
  `core.miloapis.com/events.create`. It holds nothing on Secrets.
- **A tested rule changes on purpose.**
  `docs/development/device-custody.md` says "no role reads a Secret or a
  bootstrap payload", and
  `TestRolesKeepOneWriterAndKeepStaffFromCustomerSecrets`
  (`internal/api/operations/v1alpha1/config_test.go`) fails on any
  permission Fleet's own protected resources do not declare, and pins each
  role's exact permission list. The new rule: the bootstrap reader, and no
  other Fleet role, holds `secrets.get`; no Fleet role holds any other verb on
  Secrets; only the coordinator reads `SealedPayload`. The test and the
  document are updated to say so.
- **Blast radius.** With the bootstrap reader role, the coordinator can read
  every Secret in the provider project, not only the ones of Fleet's type. The type check limits what it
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
  binding on the Project reaches the Secrets under it. That Milo answers a
  review with an empty resource name as "every Secret in the project",
  allowing a project-wide reader and denying the holder of a grant on one
  Secret. None was run. The last is what the create check rests on, and
  the plan tests it against a running Milo before the check is relied on.
- **Read in the source of Milo's authorizer, not run.** The public
  `milo-os/openfga-provider` repository agrees with the last two. It also
  ignores the request's namespace inside a project, so a namespace kept for
  install Secrets would not narrow the coordinator's grant.
- **Not on disk.** This repository holds no `PolicyBinding`, so how the
  coordinator's role is bound in any environment, and the provider
  project's real name, are not shown here. The synthetic staging overlay
  takes the name from `FLEET_PROVIDER_PROJECT_NAME`.

A rollout step, done by a person in each environment's provider project
before the bootstrap reader role is bound there. Binding it is what grants
the permission:

- list the Secrets that exist, and move out any the coordinator should not
  be able to read;
- list who holds project-wide Secret read, since they will read user-data
  and are the only people who can name a Secret on an installation;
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
   webhook rejects the create unless the caller may `get` every Secret in
   the project.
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
11. **First boot.** cloud-init reads the seed. Fleet's first unit posts the
    first-boot report before cloud-init's config stage.
12. **Result and scrub.** Fleet's second unit waits for cloud-init to
    finish, disables cloud-init, scrubs the user-data from the disk, and
    posts the bootstrap result, bound to the first report's boot.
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
  new payload name. That pass deletes the earlier copy before it writes its
  own.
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
  the two boot IDs, `scrubbed` and the bounded warning counts, and its
  record in `WindowStatus`.
- `bootstrap` printed as `[redacted]` under every `fmt` verb and `slog`, as
  the report token is.

The decoders are strict, so an older installer, endpoint or worker refuses a
newer peer before any BMC write, as with earlier contract changes.

In the control plane:

- A Fleet-owned reader for Secrets of type `fleet.datumapis.com/cloud-init`,
  and the coordinator's digest key.
- `SealedPayload.spec.allocationName` becomes optional: the CRD drops it
  from `required` and keeps `minLength: 1` for when it is set.
- The installation kind's `SnapshotExtra` records the resolved digest, UID
  and resourceVersion, and `OperationStatus` gains `resolvedBootstrap`.
- `Assignment.Sealed()` derives the sealed reference from the snapshot's
  digest and the operation name when the inputs name a Secret.
- The sweep changes. Today `unneeded` in `internal/sealed/sealed.go` keeps
  a payload only when `spec.bootstrap.ref` names it, so it would delete
  every copy made for a Secret; and for a payload whose operation is gone
  it reads the allocation by name, which with an empty name returns an
  error that is not "not found", so the copy would never be swept. The
  rules for a payload whose operation names a Secret:
  - **The operation has ended:** delete.
  - **The operation is admitted,** and its snapshot's digest derives this
    payload's name: keep.
  - **The operation is admitted under another digest:** delete. This is a
    copy left by a failed custody write.
  - **The operation is not yet admitted:** keep. It ends within the
    five-minute staff expiry if it is never admitted.
  - **The operation is gone and `allocationName` is empty:** delete, with
    no allocation read.
  - **The operation is gone and `allocationName` is set:** today's
    allocation rule.
- **A copy from a failed custody write is removed at once, not at the
  operation's end.** Each admission pass, before it writes its copy,
  deletes every `SealedPayload` whose `operationName` is this operation and
  whose name is not the one it is about to write. The sweep rule above is
  the backstop.
- The proof that the installer verified the admitted content goes in
  `proveInstallation` (`internal/custody/install_service.go`), which runs
  for a success only and is handed custody's snapshot. It requires
  `installerVerifiedBootstrap` to equal the snapshot's digest. It does not
  go in the kind's evidence validator in `internal/custody/kinds.go`: that
  runs for a result of any phase (`internal/custody/results.go`), and a
  failure that happened before the installer's check rightly carries no
  digest. For an operation that names a Secret the validator checks only
  the digest's form.
- `InstallConfig.report.expires`, the report window's end, described under
  [What the units keep](#what-the-units-keep).
- `InstallConfig.hostname`, described under
  [The seed on the installed disk](#the-seed-on-the-installed-disk).
- The creator webhook's handler gains a reviewer, and `Authorize` takes an
  API version and a namespace.
- The coordinator runs inside `fleet-manager`
  (`cmd/fleet-manager/synthetic.go`). It reads the digest key from a file,
  and the Deployment that runs it mounts that file.
- `fixtureSeeds` on the hub, the cell and the site worker becomes a
  configured setting, off by default. This is a code change in this
  repository. Turning it on is the deploying environment's.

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
report token (`disarmDisk` in `internal/osinstall/seed.go`). Today's disarm
knows nothing of user-data, so it gains a step:

- **Any installer failure after the seed is written removes the
  user-data.** The disarm replaces the seed's `user-data` with
  `#cloud-config\n{}\n` before the installer posts its failure. This
  covers `bootstrap-readback-mismatch` and a failed boot entry.
- **If the root cannot be mounted,** the disarm already wipes the start of
  the root partition. The filesystem is then unreadable, but the user-data
  blocks are not erased.
- **A test** fails each installer step after the seed is written and
  asserts the seed holds no user-data afterwards.
- **What this cannot reach.** A failure the worker decides after the
  installer has powered off, such as `BootstrapUnverified`, or a disk that
  never boots. The disk is off and holds the user-data, readable only by
  someone who boots or removes that disk, until the next installation or
  wipe overwrites it.

What the installation ends as:

| What happened | Phase | Reason and message |
| --- | --- | --- |
| Any admission refusal above | `Failed` | As listed in [Validation errors](#validation-errors) |
| The installer posted a failure code | `Failed` | Existing message, with the code |
| `written` carried no digest, or another digest | `Failed` | `BootstrapUnverified`: `the installer did not verify the admitted bootstrap data on disk` |
| No first-boot report by the deadline | `Failed` | Existing: `the report window closed with no first-boot report` |
| First-boot report, then result `done` | `Succeeded` | |
| First-boot report, then result `error` | `Failed` | `BootstrapFailed`: `the OS is installed and reported its first boot; cloud-init ended with <n> errors; read /var/log/cloud-init.log on the server` |
| First-boot report, then no result post at all by the deadline: the server is down, unreachable, or its unit was removed | `Failed` | `BootstrapUnconfirmed`: `the OS is installed and reported its first boot; cloud-init reported no result before the deadline` |
| First-boot report, then result `interrupted` | `Failed` | `BootstrapUnconfirmed`: `the OS is installed and reported its first boot; the server restarted before cloud-init finished; errors before the restart are not counted, so the result is not known` |
| First-boot report, then result `unfinished` | `Failed` | `BootstrapUnconfirmed`: `the OS is installed and reported its first boot; cloud-init had not finished before the installation's deadline, and its configuration was removed from the disk` |
| First-boot report, on a build without result reporting | `Succeeded` | Message: `the OS is installed and reported its first boot; this build does not report cloud-init's result`; evidence `bootstrap.result: unknown` |

Which of the two rows applies: the unit's limit is set 3 minutes before
the window closes, so a run that is still going at the deadline posts
`unfinished` into an open window and gets that row. The "no result post"
row is left for a server that could not post at all. In the `unfinished`
case nothing of the user-data is left on the disk. In the "no result post"
case the unit still scrubs at its limit if the server is up; if it is
down, the user-data stays on the disk until it next boots.

In the four `Failed` cases after a first-boot report the server is
installed, and unless it was powered off, running. The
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
  under the same derived name and verifies it. If it changed, it deletes
  the old copy and writes a new one in the same pass.
- **Delivery repeats safely.** The courier sends the same payload under the
  same derived name on every pass.
- **The config has one holder.** It is served to the capability's holder at
  the pinned address and to nobody else, again until the installer posts
  its first status and never after. The installer retries the fetch when no
  response arrived or the response was cut. A window the endpoint lost
  fails the install with its outcome unknown, as today.
- **A worker that resumes** reads the payload again from the site, and never
  from the site store.

### The seed on the installed disk

- **Datasource.** NoCloud, from the seed directory on the root filesystem,
  as today. The installer also writes
  `/etc/cloud/cloud.cfg.d/99-fleet-datasource.cfg` with `datasource_list`
  set to NoCloud only, so nothing on the boot network can supply user-data
  through a network datasource. cloud-init reads that directory in name
  order and a later file wins. Debian's own `90_dpkg.cfg` sets
  `datasource_list`, and a file named `90-fleet...` would sort before it
  and lose. The image's files are checked on hardware.
- **Files.** `meta-data` and `network-config` from Fleet; `user-data` from
  the user, mode `0600` in a `0700` directory. Without a Secret, `user-data`
  stays `#cloud-config\n{}\n`.
- **Precedence.** There is nothing to merge. The user controls `user-data`
  and no other seed file. Fleet controls the other seed files, the report
  and the scrub, and reads nothing from `user-data`.
- **Run once.** `instance-id` stays `fleet-<window key>`. The window key
  hashes the operation and its fence, so each installation is a new
  instance and a reboot is not.
- **Hostname.** `meta-data` carries `local-hostname`: the Machine's name for
  a customer's installation, and the Device's name for a staff one. This
  changes today's behaviour for every installation, with or without a
  Secret: today Fleet sets none and the image's default applies. A user overrides it with `hostname` or `fqdn` in user-data.
  - Either name is an API object name: up to 253 characters, and it may
    hold dots. A hostname label is at most 63 characters.
  - **If every dot-separated label of the name is 63 characters or fewer,**
    `local-hostname` is the whole name. For a name with dots, cloud-init
    is expected to set the short hostname to the first label and the FQDN
    to the whole name; this is on the hardware validation list.
  - **If any label is longer,** Fleet writes no `local-hostname` and the
    image's default applies, as today. The installation is not refused for
    it.
  - The worker derives the value and sends it as `InstallConfig.hostname`,
    a new field. `InstallConfig` carries no Device name today
    (`internal/httpsboot/install_contract.go`). The contract validates it
    as lowercase labels of letters, digits and hyphens, and the installer
    writes it as a quoted YAML string.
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

The user-data does not stay on the installed disk. Fleet removes it once
cloud-init has finished with it, and then switches cloud-init off.

- **By what.** `fleet-bootstrap-result.service`, described under
  [Keeping the first-boot report working](#keeping-the-first-boot-report-working).
  Not vendor-data, which user-data can switch off.
- **When.** After cloud-init's final stage has ended, which the unit detects
  from `/run/cloud-init/result.json`, and before it posts the bootstrap
  result. It scrubs whether cloud-init ended with errors or not.
- **Only with a Secret.** An installation without one has nothing to scrub,
  and cloud-init stays enabled on it as today.
- **In this order.**
  1. Write `/etc/cloud/cloud-init.disabled`.
  2. Replace the seed's `user-data` with `#cloud-config\n{}\n`.
  3. Remove cloud-init's copies for this instance under
     `/var/lib/cloud/instance`: the raw and processed user-data, the merged
     cloud-config, the scripts it extracted, and its cached datasource
     object.
  4. Remove `/run/cloud-init/instance-data-sensitive.json`.
  5. Record `scrubbed` in the unit's state file.
  A crash part way leaves cloud-init disabled, never enabled with half its
  files gone.
- **What stays.** `meta-data`, `network-config`, the datasource file, the
  network files cloud-init rendered, and its logs.

cloud-init is disabled after the scrub. This is the default, not a
fallback. Its hostname module runs on every boot against the value it last
set, so with the user-data emptied a hostname the user set could revert to
the Device's name. With cloud-init off, nothing reverts.

What the user must know:

- **cloud-init runs for one instance run, then never again on this
  installation.** Nothing in user-data runs on a later boot. That includes
  `bootcmd`, modules set to run `always`, and scripts in the per-boot
  directory.
- **Anything needed on every boot must be installed as the server's own
  unit or cron entry** by the first run.
- **To run cloud-init again, install again.**

What the result records: the result post carries `scrubbed`, and the
evidence keeps it.

Integrity checks are unaffected. The installer's read back happens before
the first boot. After the scrub nothing on the disk can be compared with
the admitted digest, and nothing needs to be.

What cannot be scrubbed:

- Anything the user's configuration wrote: files, accounts, keys, package
  configuration.
- Anything a user script printed, in `/var/log/cloud-init-output.log` or
  the journal. Fleet leaves the logs because they are how a failed run is
  diagnosed.
- Blocks the filesystem has freed and not overwritten. This is a delete,
  not a secure erase.
- **A server that reboots or powers off before cloud-init finishes.** The
  user-data stays on the disk while it is down. If it boots again, the unit
  waits for cloud-init to finish what is left and then scrubs. If it never
  boots again, the user-data stays. If the unit's time limit comes first on
  a running server, it scrubs then; see below.
- **A server that powers off the moment cloud-init ends.** The unit scrubs
  as it is stopped; see the reboot cases in the next section. A power cut
  gives it no chance.
- **A disk that was written and never booted,** because the installation
  failed after the installer powered off. See
  [Failures and retry](#failures-and-retry).
- **While cloud-init has not finished,** before the time limit, the unit
  scrubs nothing, since cloud-init is still using those files.
- **If user-data disables the unit,** nothing is scrubbed. Root can always
  do that.

In each case the user-data is readable only by root on that server, and is
overwritten by the next installation or wipe of the disk.

The time limit always ends it. Two cases would otherwise leave the
user-data on the disk with cloud-init still enabled, so the unit does not
leave them that way:

- **cloud-init never ends.** At its limit, 3 minutes before the report
  window closes, the unit disables cloud-init and scrubs anyway, then posts
  `unfinished` with `scrubbed`, then removes `report.json`. Until then the
  seed's `user-data` and cloud-init's copies are on the disk, which is
  never longer than the installation's own deadline. It scrubs whether or
  not the post gets out. A
  script still running keeps running; one cloud-init had not yet started
  may fail, on a run that had already overrun the installation's deadline.
- **The server went down before cloud-init ended, and stays down past the
  limit.** While it is off, the seed's `user-data` and cloud-init's copies
  stay on the disk, for as long as it is off. On its next boot the unit
  sees the limit has passed, disables cloud-init and scrubs at once, then
  removes `report.json`. The stages cloud-init had left may be cut short.
- **The server went down after cloud-init ended.** The unit scrubbed as it
  was stopped, before its last post, so nothing is left to scrub whether or
  not the post got out.

The unit never removes `report.json` with user-data still on the disk.

### Keeping the first-boot report working

This section describes the target, with cloud-init result reporting. The
first version may ship without the result post; see
[Decisions](#decisions). The scrub ships either way, so the unit changes
below do too.

What exists cannot do this, as read in `internal/osinstall/firstboot`:

- The script posts once and then removes `/etc/fleet/report.json`. A second
  post would have no URL, token or CA.
- The unit is `Type=simple` and ordered only after `network-online.target`.
  systemd counts a simple unit as started when its process is forked, so
  ordering it before `cloud-config.service` would not hold cloud-init back.
- A single unit cannot be made to. One that held `cloud-config.service`
  back while it waited for cloud-init's final stage would wait forever.
- Nothing survives a reboot. The unit would not run again, or it would see
  a later boot's clean `result.json` and report a false `done`.

#### Two units

- **`fleet-first-boot-report.service`** sends the first-boot report.
  - `Type=oneshot`, `After=network-online.target`,
    `Before=cloud-config.service`, `TimeoutStartSec=120`.
  - It makes attempts for at most 90 seconds and then exits, delivered or
    not. A oneshot is started only when it exits, so cloud-init's config
    and final stages wait for it, for at most that long.
  - It never waits for cloud-init, so it cannot deadlock the boot.
  - It records in the state file whether the report was delivered, and this
    boot's ID.
- **`fleet-bootstrap-result.service`** does the rest.
  - `Type=simple`, `After=network-online.target` and after the first unit.
    It has no ordering against cloud-init.
  - If the first report is not yet delivered, it keeps retrying it every 15
    seconds, as the script does today.
  - With a Secret, it waits for cloud-init to end, records what it saw,
    scrubs, and posts the result.
  - At its time limit, with a Secret, it disables cloud-init and scrubs
    even if cloud-init has not ended, and posts `unfinished`.
  - Last of all, it removes `report.json` and the state file.
- Both carry `ConditionPathExists=/etc/fleet/report.json`, so both run on
  every boot until the work is finished, and never after.
- An installation without a Secret gets the same two units. The second only
  retries the first report and cleans up, which is today's behaviour.

#### What the units keep

- **`/etc/fleet/report.json` stays until the result is posted** or the time
  limit passes. Today it is removed after the first post. It gains the
  result URL, the window's `expires` time and whether the installation
  carries user-data. The token
  still works for one window, from the pinned source address.
- **`/var/lib/fleet/first-boot/state.json`,** mode `0600`, written by
  rename after a sync. `/run` is cleared by a reboot, so the state cannot
  live there. It holds:
  - the seconds left until the time limit, and the endpoint `Date` they
    were computed from;
  - the wall-clock time the first unit first started, used only when
    `expires` is absent;
  - the boot ID of the first-boot report, and whether it was delivered;
  - the boot ID in which cloud-init's end was seen, if it was;
  - the error count and the warning counts taken at that moment;
  - whether the scrub is done.
  It holds counts and IDs only, never text from cloud-init.
- **The time limit is the report window's real end, less a margin.** The
  worker closes the window at the earlier of 60 minutes after it opened it
  and the work's deadline (`ReportExpires` in the open request,
  `internal/site/redfishwork/httpsinstall.go`). That clock starts before
  the install and the boot, so a limit counted from the unit's own start
  would end after the window had closed.
  - **What is carried today.** The worker sends `reportExpires` to the
    endpoint in the open request. The installer's config and `report.json`
    do not carry it (`ReportConfig` in
    `internal/httpsboot/install_contract.go` holds a URL and a token), so
    the installed OS does not know when its window ends.
  - **What is added.** `InstallConfig.report.expires`, an RFC 3339 time,
    set by the worker to the same value. The installer copies it into
    `report.json` as `expires`.
  - **The unit's limit is `expires` less 3 minutes,** which leaves time to
    scrub and post.
  - **The server's clock is not trusted for it.** A fresh server's clock
    can step when it first syncs, and can differ after a reboot. The unit
    takes the endpoint's time from the `Date` header of an answer, works
    out the seconds left until the limit, and counts them down on the
    kernel's monotonic clock, which does not step.
  - **It keeps no absolute local time.** The state file holds the seconds
    left together with the endpoint `Date` they were computed from.
  - **Each boot reads `Date` again,** from the first answer it gets. The
    endpoint answers a repeated first-boot report with 409, and that answer
    carries a `Date` too.
  - **The fallback is the server's own clock,** compared with `expires`,
    only in a boot where no answer from the endpoint has arrived.
  - **If `expires` is absent,** from a worker older than the installer
    build, the limit is 40 minutes from the recorded start.
  - The limit holds across reboots.

#### The result is bound to the first boot

The first-boot report already carries the kernel's boot ID, and the
endpoint records it with the report (`internal/httpsboot/window.go`).

- The result post carries `firstBootID`, the boot ID the first report sent,
  and `finishedBootID`, the boot in which the unit saw cloud-init end.
- The endpoint refuses a result whose `firstBootID` is not the one it
  recorded.
- `done` and `error` are accepted only when `finishedBootID` equals
  `firstBootID`: cloud-init ran from start to end in the boot Fleet saw.
  Any other result must be `interrupted`, or `unfinished` when cloud-init
  never ended.
- This guards against Fleet's own unit reporting a later boot's clean run
  as the first run's result. It does not guard against root, who holds the
  token and can post anything about their own installation.

#### If the server reboots during the run

- **cloud-init ended, then the server restarts or powers off**
  (`power_state`). The unit is stopped with the rest of the system. When it
  is stopped it checks once more for `result.json`, records the counts,
  scrubs, and makes one result post of at most 10 seconds.
  - If the post got out, the installation ends on that result.
  - If it did not and the server boots again, the unit posts the recorded
    result from the next boot. `finishedBootID` still equals `firstBootID`,
    so it is `done` or `error`.
  - If it did not and the server stays off, no result arrives:
    `BootstrapUnconfirmed`.
- **The server restarts before cloud-init ended**
  (`package_reboot_if_required`, a `reboot` in a script, a power cut). The
  state file shows a first report with no end seen. On the next boot the
  unit waits for cloud-init to finish what is left, scrubs, and posts
  `interrupted` with the counts of that boot only. It never posts `done`:
  what cloud-init recorded in the first boot is not known to survive the
  reboot. The installation ends `BootstrapUnconfirmed`, and its message
  says that errors before the restart are not counted.
- **A first report that was never delivered** is retried from the next
  boot, with that boot's ID. The result is then bound to that boot.

Fleet's parts do not depend on the user's parts being valid:

- **Neither unit is a cloud-init module.** The installer writes them to
  disk. User-data that cloud-init cannot parse does not stop them.
- **Networking is a separate file.** `network-config` is read before
  user-data and is not affected by it.
- **The first report goes first,** before cloud-init's config and final
  stages run packages, `runcmd`, user scripts and `power_state`.
- **The result post sends no text.** It carries the result, the two boot
  IDs, an error count, the warning counts and `scrubbed`.

What Fleet cannot prevent, and how it ends:

- User-data runs as root. Early modules such as `bootcmd` and `write_files`
  run before the first report and can hang the boot, break the network or
  remove Fleet's units. The installation then ends `Failed` with no
  first-boot report.
- A configuration that powers the server off or breaks the network after the
  first report, before the result is posted, ends `BootstrapUnconfirmed`.
- Root can read the report token and post a false `done`. That only marks
  the user's own installation `Succeeded`. The token works for one window,
  from the pinned source address, and reaches nothing else.

### cloud-init warnings

A warning from cloud-init does not fail the installation. It is shown as an
event on the installation and counted in its status.

#### What is a failure and what is a warning

Fleet draws the line where cloud-init draws it. The Debian 12 image ships
cloud-init 22.4.2, so that version is the primary path. `recoverable_errors`
is believed to have arrived in a 23.x release and is the path for newer
images. Both statements about versions are from memory of cloud-init, not
from this repository, and are the first item on the hardware validation
list.

- **Failure, on every version.** cloud-init's own `errors`: `v1.errors` in
  `/run/cloud-init/result.json`, or any stage's `errors` in
  `/run/cloud-init/status.json`. One or more gives the result `error`, and
  the installation ends `BootstrapFailed`.
- **Warning on cloud-init 22.4.2: from the log.** `status.json` there holds
  a start time, an end time and `errors` for each stage, and nothing else
  to count. The unit reads `/var/log/cloud-init.log`:
  - a line's level is the bracketed field cloud-init writes after the
    logger name, such as `[WARNING]`;
  - a line belongs to the stage whose start line most recently preceded it;
  - `WARNING`, `ERROR` and `CRITICAL` lines are counted, as severities
    `warning`, `error` and `critical`. A logged `ERROR` that cloud-init did
    not also put in `errors` is a warning to Fleet, because cloud-init did
    not fail the run for it;
  - this version logs deprecations as warnings, so `deprecated` does not
    occur.
  The disk is freshly installed, so the whole log belongs to this
  installation. The unit reads levels and stage names and nothing else from
  a line.
- **Warning on newer cloud-init: from `recoverable_errors`.** Every entry a
  stage files under `recoverable_errors` in `status.json` counts, under the
  level it was filed at, lowercased: `warning`, `deprecated`, `error` or
  `critical`. A level Fleet does not know counts as `warning`.
- **Which path.** `recoverable_errors` when any stage in `status.json` has
  that key, and the log otherwise. Never both, so nothing is counted twice.
- **A cloud-config that cannot be parsed** is skipped by cloud-init and is a
  warning on both paths, not a failure.
- **Not measured.** If neither source can be read, the report carries no
  warnings field and the status omits `warnings`. An omitted count means
  unknown, never zero.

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
  most 2 KiB.
- **The evidence fits, by count.** Custody's limit is 4096 bytes
  (`evidenceLimit` in `internal/custody/kinds.go`). The largest evidence
  this design can produce, as compact JSON, is 2813 bytes: 10 steps with
  63-character names, the most `validateSteps` allows (1131 bytes); the
  installer's digest; a first-boot record with a 64-character disk serial
  and an IPv6 source (328 bytes); and a `bootstrap` record with all 16
  counts at 999 and both boot IDs (1225 bytes). That leaves 1283 bytes. The
  disk serial's length is the one figure assumed, not read from a bound in
  the contract.
- **What is dropped.** The text of every warning, and counts above 999. A
  post whose warnings do not validate is refused with 400; the unit then
  posts the result once more without them, so a bad warnings list never
  costs the installation its result.

The user reads the text where it is safe to keep it: in
`/var/log/cloud-init.log` on the server.

#### What the user sees

The status keeps the counts, so they outlive the events. `warningSource`
says which path counted them, `log` or `recoverable-errors`:

```yaml
status:
  phase: Succeeded
  evidence:
    bootstrap:
      result: done
      errors: 0
      warnings: 3
      warningSource: log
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
| Boot endpoint memory | Plain, inside the window's config | The endpoint process | The installer's first status, or the window closes |
| Endpoint to installer | HTTPS, pinned boot root, capability URL, pinned source, until the installer's first status | | In transit |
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
confirmed on the Debian 12 image on test hardware before the feature is
enabled:

- **First: the cloud-init version on the pinned image,** believed to be
  22.4.2, and on that version: the keys in `status.json` and `result.json`,
  whether `recoverable_errors` exists, the log line format with its level
  field, and the start line of each stage.
- The files under `/etc/cloud/cloud.cfg.d` on the image, that
  `99-fleet-datasource.cfg` sorts after every one that sets
  `datasource_list`, and that it wins.
- A NoCloud seed directory on the root filesystem is found with
  `datasource_list` set to NoCloud only.
- A `local-hostname` that holds dots sets the short hostname to its first
  label.
- `fleet-first-boot-report.service` as a oneshot ordered before
  `cloud-config.service` is started without an ordering cycle on the
  image's units, and holds the config stage for its 90 seconds at most.
- A unit ordered after `network-online.target` is stopped at shutdown while
  the network is still up, so the last result post can leave.
- `power_state` acts only after `result.json` is written.
- What `status.json` holds on the boot after a reboot that interrupted
  cloud-init, and that the remaining modules run on that boot.
- With `/etc/cloud/cloud-init.disabled` written, a reboot brings the boot
  NIC up from the network files cloud-init rendered on the first boot.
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
- After the scrub, with cloud-init disabled, a reboot runs no cloud-init
  stage, does not regenerate SSH host keys and leaves a user-set hostname
  as it was.
- The list of files under `/var/lib/cloud/instance` that hold user-data on
  this cloud-init version, including a rendered Jinja template.
- On a newer cloud-init, the level names used in `recoverable_errors` and
  the problems filed there.
- That a cloud-config it cannot parse is logged at `WARNING` on 22.4.2, and
  filed in `recoverable_errors` on a newer version.

## Production readiness review questionnaire

### How is the feature enabled or disabled?

- Per environment, by the hub and cell setting that carries bootstrap
  payloads. With it off, custody refuses a staff `DeviceInstallation` that
  names a `bootstrapSecretRef` with `BootstrapUnsupported`, and nothing is
  sent.
- The setting does not cover a customer's `Installation`. One that sets
  `bootstrapConfigRef` is refused either way: at create by the customer
  admission webhook, and by the manager where that webhook does not run.
- An installation with no `bootstrapSecretRef` behaves as today, apart from
  the hostname, the datasource file and the two first-boot units.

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
3. **The coordinator may read every Secret in the provider project where
   bootstrap payloads are on.** A
   person reviews what each provider project holds before the permission is
   bound there.
4. **The coordinator holds a digest key.** Its lifecycle is in
   [The digest and its key](#the-digest-and-its-key).
5. **The requester must be able to read the Secret they name.** Enforced by
   a SubjectAccessReview in the creator webhook, which has the caller's
   groups. The review asks for `get` on every Secret in the project, so
   that a Secret deleted and created again under the same name cannot hand
   a requester content they could not read.
6. **Users do not configure networking.** Fleet owns `network-config`, and
   changing networking from user-data is unsupported.
7. **The hostname defaults to the Device's name,** for every installation.
8. **The user-data is scrubbed from the disk after first boot,** by Fleet's
   own unit, once cloud-init has finished. cloud-init is then disabled, so
   nothing in user-data runs on a later boot.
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
    in the deploying environment's repository. The separation takes effect
    only when the groups share no sole member. See
    [Who holds the roles](#who-holds-the-roles).
12. **A configuration that reboots before cloud-init ends is reported
    `BootstrapUnconfirmed`.** `package_reboot_if_required` and a `reboot`
    in a script restart the server part way through. Fleet reports that as
    `interrupted`, with errors before the restart not counted, and will
    not report `done` for a run it did not see whole. The server is
    installed and running either way. Adding up counts
    across boots was considered and refused: it still misses a module
    running at the moment of the reboot. A reboot as the last step, with
    `power_state`, is supported and succeeds.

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
  coordinator can read every Secret there where bootstrap payloads are on.
- **A requester who names a Secret can read every Secret in the project.**
  The create check requires it.
- **cloud-init runs once and is then switched off.** Nothing in user-data
  runs on a later boot.
- **A configuration that reboots before cloud-init ends cannot succeed.** It
  ends `BootstrapUnconfirmed`; see [Decisions](#decisions).
- **A digest cannot be compared across Secrets.** Each has its own salt, and
  one created again under an old name gets a new one.

## Drawbacks

- User-data up to 64 KiB travels through the hub, Karmada and the cell as an
  API object, and sits in the endpoint's memory for each open window.
- `Succeeded` now waits for cloud-init, so a long package install can use
  up the 60-minute deadline.
- `done` does not prove every key applied. A cloud-config that cloud-init
  skipped shows as a warning event, not a failure.
- The first-boot report's unit is rebuilt as two units with state on disk,
  for every installation.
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

`spec.image.digest` once had to be the digest of the installer's
`SHA256SUMS`, and the worker refused any value but its own build's. That pin
is removed.

- **What it is now.** `spec.image.name` and `spec.image.digest` identify the
  image being installed, and the Installation reports them. An installation
  names no installer. The site boots the installer of its own build, so a
  site that rolls to a new build keeps installing the same images.
- **What still protects the installer.** The site names its own installer
  digest when it opens a window, and the endpoint refuses a window for an
  installer it does not serve.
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
  Data that is not secret can go in the installation's `publicUserData`
  instead. It takes any cloud-init text, and anyone who can read the
  installation can read it.
- The Metal Secret type, its `sshAuthorizedKeys` key and the reader for them
  move out of `internal/sealed` into that service. A customer's SSH keys
  become cloud-init user-data there.
- `SealedPayload` stops naming an allocation.

## Open design questions

None. Each question raised during review is recorded under
[Decisions](#decisions).

## Implementation plan

Each step is one reviewable change. What each does to installations that
name no Secret:

- **Changes every installation:** steps 2 and 4.
- **Changes the installer's digest,** so every request must name the new
  build, as with any installer change: steps 1, 2, 3, 4 and 13. Step 13
  changes the result unit the installer writes to every disk.
- **Gated,** with no effect until an installation names a Secret and the
  environment carries payloads: steps 3, 5, 6, 7, 8, 9, 10 and 13.

Nothing is admitted with a Secret until step 11 turns the setting on. Step
13 is the target behaviour and may follow the first version.

1. **Contract, accepted everywhere and used nowhere.** `InstallConfig`'s
   `hostname`, `bootstrap` and `report.expires`, the installer status
   field, the raised limits and the redaction, with the contract document.
   `report.expires` is an optional RFC 3339 time, the report window's end.
   Every strict
   decoder learns the new fields in this step: the boot endpoint, the
   installer and the site worker. Nothing sends them yet. *Staging:* deploy
   the endpoint, the site and the installer build; an install with no
   Secret still succeeds. **This must be live at a site before step 2's
   worker is,** or the endpoint refuses the open for the field it does not
   know.
2. **Hostname and datasource file, for every installation.** The worker
   derives the hostname from the Device's name and sends it; the installer
   writes `local-hostname`, the `99-fleet-datasource.cfg` file and the
   `0600` seed. The installer also copies `report.expires` into
   `report.json` when the config carries it (`internal/osinstall/seed.go`).
   No worker sends it until step 4, so until then the file has none.
   *Staging:* the simulated acceptance, then one hardware
   install with no Secret: the hostname is the Device's name, and the
   first-boot report still arrives.
3. **Installer: bootstrap data.** Digest check, cloud-init check, read back,
   new codes, and removal of the user-data on every failure after the seed
   is written. A test fails each step after the seed and asserts the seed
   holds no user-data. *Staging:* the simulated acceptance with a synthetic
   config, plus negatives for each new code.
4. **First-boot units, for every installation.** Split the unit in two, keep
   `report.json` until the work is done, add the state file and the time
   limit across reboots. With user-data: detect the end of cloud-init,
   disable cloud-init, scrub, and do both at the time limit if cloud-init
   has not ended. The worker starts sending `report.expires` in this step,
   and the unit takes its limit from it. It posts
   no cloud-init result in this step, because the result route does not
   exist until step 13: at the end of cloud-init it disables cloud-init,
   scrubs, and removes `report.json`. This changes the first-boot report's
   unit, so an
   installation with no Secret is tested again. *Staging:* the simulated
   acceptance; an install with no Secret still reports; with one, the
   user-data and cloud-init's copies are gone, a reboot runs nothing, a
   reboot in the middle of the run scrubs on the next boot, and a run that
   never ends is scrubbed at the limit.
5. **Boot endpoint: digest check.** Recompute the digest of a config that
   carries bootstrap data and refuse a mismatch. *Staging:* deploy the
   endpoint; an install with no Secret still succeeds.
6. **The spec field and the create check.** `spec.bootstrapSecretRef` with
   its optional digest, refused by custody for now. The creator webhook's
   reviewer, `Authorize` taking a version and a namespace, and the
   project-wide review. The field is in this step and not the next because
   the webhook reads it. Tests cover a requester with project-wide Secret
   read, one with read on a single Secret only, one with none, access held
   only through a group, and a review that cannot be made. One test runs
   against a running Milo API server and not a fake client: a review with
   an empty resource name is allowed only for a project-wide reader.
   *Staging:* a requester without project-wide Secret read is rejected at
   create with the message; one with it is stored and then refused.
7. **Custody: resolve and seal.** The Fleet Secret type's reader. The digest
   key, read from a mounted file, and the mount in the Deployment that runs
   the coordinator (`cmd/fleet-manager`). Resolution at admission, the
   snapshot fields and `status.resolvedBootstrap`. The sealed copy, the
   sweep rules and optional `allocationName`. The proof in
   `proveInstallation`. Tests cover each refusal, a Secret deleted and
   created again under the same name, an edit between the read and the
   custody write, a failed custody write followed by an edit, a delete after
   admission, and the sweep of a copy with no allocation. *Staging:* the
   setting that carries payloads is off, so an installation by name is
   refused `BootstrapUnsupported` before the Secret is read, and no
   `SealedPayload` remains.
8. **Roles.** The coordinator's new permissions, the staff installation
   role, and the role test and custody document rewritten for the new
   Secret rule. This is its own step, and after custody, because the role
   test pins every role's exact permissions. Binding the bootstrap reader
   role to the coordinator's identity is what grants Secret read in an
   environment. **The review in step 11 comes before that binding.**
   *Staging, after its review:* a
   staff `DeviceInstallation` that names a Secret is still refused
   `BootstrapUnsupported` before the Secret is read. Once the setting is on, a
   wrong type, a missing Secret and a wrong pin are each refused with their
   message; no `SealedPayload` remains after any of them.
9. **Site worker.** Depends on steps 6 and 7 for the spec field and the
   snapshot. Accept `bootstrapSecretRef`, read the sealed reference from the
   snapshot, attach the payload at the open, gate the disk boot on the
   installer's digest, return evidence with `bootstrap.result: unknown`,
   declare the new reasons. *Staging:* the simulated acceptance end to end
   with a fixture payload.
10. **A setting that carries payloads.** Code in this repository: replace
    `fixtureSeeds` on the hub, the cell and the site worker with a
    configured setting, off by default. *Staging:* with it off, nothing
    changes.
11. **Rollout, in the deploying environment's repository.** In this order.
    A person reviews the Secrets and the project-wide Secret readers in the
    test environment's provider project, and confirms it holds no Secret
    other than install Secrets. Then step 8's roles are applied there, and the
    bootstrap reader role is bound to the coordinator's identity. Then
    create the two groups and check in their bindings. Provision the digest
    key, and turn the setting on in the test environment only. Production gets the same steps before its first installation by
    name. *Staging:* a synthetic Secret's content reaches the site; the
    payload objects are gone once the installation ends.
12. **Hardware validation on test servers,** with the Debian 12 generic
    image:
    - First: the cloud-init version on the pinned image, what its
      `status.json` and `result.json` hold, and the files under
      `/etc/cloud/cloud.cfg.d`.
    - Positive, by name only: a user, a key, a package, a file and a
      `runcmd`; SSH in with the key; the hostname is the Device's name; the
      status shows the resolved digest.
    - `hostname` in user-data overrides the Device's name, and survives two
      reboots.
    - One Secret on both servers, with a Jinja hostname line.
    - After the first boot, the user-data is in none of the scrubbed places,
      including the rendered template. Reboot twice: cloud-init does not
      run, the boot NIC comes up, the SSH host keys and hostname are
      unchanged.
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
    The outcome decides whether step 13 is in the first version.
13. **cloud-init result reporting and warnings (target).** The result route,
    with boot IDs and warning counts, and its record in the window status;
    the coordinator's `CloudInitWarning` events and its event permission;
    the result unit's post; the worker's wait and the `BootstrapFailed` and
    `BootstrapUnconfirmed` outcomes; custody's proof that the result is
    `done`. *Staging, on hardware:* invalid YAML, and record what cloud-init
    reports; `runcmd` that exits non-zero ends `BootstrapFailed`; a
    deprecated key and an unparseable cloud-config each end `Succeeded` with
    a warning count and one event, and the event and status hold no text
    from the user-data; `package_upgrade` with a kernel update and a
    conditional `power_state` reboot ends `Succeeded`; `power_state` power
    off ends on the result if the last post got out and
    `BootstrapUnconfirmed` with `firstBoot` if not;
    `package_reboot_if_required` ends `BootstrapUnconfirmed` with the
    user-data scrubbed; a run that powers off in `runcmd` still yields a
    first-boot report.
14. **Documents.** Update the HTTPS install operations guide, the install
    contract and the images and bootstrap status page.

Follow-ups after the first version:

- Encryption at rest, and audit without bodies, for `SealedPayload` and
  `MachineAllocationPayload` on the provider project, the hub and the cell.
- Moving the customer path onto the Fleet contract.
- Resolving `spec.image.digest` at admission.
- A resolve-only request, so a digest can be had for a configuration that
  has not been installed.
- Split the groups so no member is the only one in both, and the separation
  between writing a config and installing it takes effect.

## Infrastructure needed

- A 32-byte digest key for the coordinator in each environment, from that
  environment's secret manager.
- The coordinator's changed role in each environment and, where bootstrap
  payloads are on, a binding of the bootstrap reader role to the
  coordinator's identity, made after the review of its provider project.
- The two staff groups, their members and their bindings, in each
  environment's own repository.
- The hub and cell setting that carries bootstrap payloads, enabled per
  environment.
