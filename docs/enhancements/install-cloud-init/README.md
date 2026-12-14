---
status: provisional
stage: alpha
---

# cloud-init configuration for OS installations

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Proposal](#proposal)
  - [User stories](#user-stories)
  - [What Fleet accepts](#what-fleet-accepts)
  - [The API a user sees](#the-api-a-user-sees)
  - [Pinning exact content](#pinning-exact-content)
  - [What a user sees when it fails](#what-a-user-sees-when-it-fails)
  - [Per-device values](#per-device-values)
- [Design details](#design-details)
  - [Authorization and audit](#authorization-and-audit)
  - [The digest and its key](#the-digest-and-its-key)
  - [The data path](#the-data-path)
  - [Failures and retry](#failures-and-retry)
  - [The seed on the installed disk](#the-seed-on-the-installed-disk)
  - [The first-boot report and the result](#the-first-boot-report-and-the-result)
  - [Removing the user-data after first boot](#removing-the-user-data-after-first-boot)
  - [cloud-init warnings](#cloud-init-warnings)
  - [Where the bytes exist](#where-the-bytes-exist)
  - [What the design relies on from cloud-init](#what-the-design-relies-on-from-cloud-init)
- [Production readiness review questionnaire](#production-readiness-review-questionnaire)
- [Implementation history](#implementation-history)
- [Drawbacks](#drawbacks)
- [Alternatives](#alternatives)

## Summary

A server Fleet installs comes up as a stock image: no users, no SSH keys, a
default hostname. Someone then has to reach it another way to make it useful.

This proposal lets the person who requests an installation attach standard
cloud-init user-data to it. The server's first boot creates their users,
installs their keys and packages, writes their files and runs their scripts.
The target is that the installation reaches `Succeeded` only when cloud-init
reported no error. That is not proof that the configuration did what its
author intended: cloud-init can skip a configuration it cannot parse and still
report no error, which Fleet shows as a warning. Once cloud-init is done,
Fleet removes the user-data from the disk and switches cloud-init off.

- The user puts their user-data in a Secret of a Fleet-owned type, edits it in
  place like any Secret, and names it on each `DeviceInstallation`. No digest
  is needed.
- At admission Fleet resolves the name to exact content, pins everything after
  that to its digest, and shows the digest in the installation's status.
- Fleet carries the bytes unchanged from the API to the installed disk and
  proves, by digest, that the installer wrote exactly what was admitted.
- Fleet keeps its own boot NIC networking and first-boot report outside the
  user's configuration, so a configuration that breaks the boot, or that
  cloud-init reports an error for, is reported as a failure.

**Status.** Implemented: the Secret type and its admission checks, resolution
to a keyed digest recorded on the installation, delivery of the payload to a
physical site, the installer's write and read-back of the user-data, the
disk-boot gate on the installer-verified digest, and the hostname from the
Device's name. A staff installation that names a Secret works when the manager
runs with `--bootstrap-digest-key-file` and the manager and the site both run
with `--bootstrap-payloads`. The
[HTTPS install contract](../../development/https-install-contract.md#fields-for-cloud-init-configuration)
documents the implemented part. Not implemented: the split of the first-boot
report into two units, the cloud-init result report and the failure and
warning outcomes that depend on it, removing the user-data after first boot,
and the role bindings below. Until the result report exists, an installation
with a Secret succeeds on the first-boot report and does not say whether
cloud-init succeeded.

## Motivation

A staff member can install a pinned OS image on a free server with one
`DeviceInstallation`. The result cannot be logged in to without a second,
manual step, because the installer seeds an empty cloud-init configuration.
Each consumer of an installed server would otherwise need its own image or its
own post-install tooling.

### Goals

- Carry standard cloud-init user-data, in any text format cloud-init reads,
  with no Fleet-specific schema over it.
- Everything flows through the control plane API. Nothing is configured per
  device or per site.
- One Secret serves many installations, and can be edited in place.
- A request needs only the Secret's name. The status shows exactly what was
  installed.
- Fleet owns the contract. It depends on no kind, type string or field of a
  higher-level service. A service such as Metal translates into Fleet's
  contract, never the reverse.
- Treat the configuration as a secret from the API to the disk.
- A configuration cannot make an OS that did not install or did not boot read
  as `Succeeded`, and cannot reach another operation's data.
- `Succeeded` means cloud-init reported no error. It does not mean the
  configuration did what its author intended.

### Non-goals

- **Network configuration from the user.** Networking is platform-managed.
  Host network layout belongs to the [host networking
  enhancement](../host-network/README.md).
- **User-supplied `vendor-data` and `meta-data`.** Fleet owns both files.
- **Binary user-data** such as gzip. User-data is UTF-8 text. A multipart
  document can carry base64 parts.
- **Checking the content before an installation is requested.** A Secret has
  no status, so a bad one is found at admission.
- **Linting user-data.**
- **Images that are not Debian with cloud-init.**
- **A config drive, Ignition, and envelope encryption to a site key.**
- **Encryption at rest for the sealed copies.** A known limitation and a
  follow-up, not a rollout gate; see [Where the bytes
  exist](#where-the-bytes-exist).
- **Fleet-side templating**, a per-installation hostname override, and extra
  `meta-data` keys.
- **Moving the customer path onto this contract.** The service that fulfils a
  customer's request should translate the customer's input into this
  contract, as a Secret of this type or a sealed payload of the same encoding,
  so that one type serves both paths. That is a separate change.

## Proposal

### User stories

- A staff member installs twenty servers from one Secret that creates an admin
  user, installs an SSH key and joins each server to a cluster.
- They rotate the SSH key by editing the Secret. Servers installed afterwards
  get the new key, and an install already running is unaffected.
- Automation installs only content that an earlier installation already used,
  and is refused if the Secret changed since.
- A staff member reads one installation and sees whether the OS booted and
  whether their configuration applied.
- A viewer of operations sees which Secret an installation used and learns
  nothing about its contents.

### What Fleet accepts

- **`user-data`: any text format.** Cloud-config, shell scripts, multipart
  MIME, `#include`, cloud-boothook and Jinja templates. Fleet does not parse
  it. It must be UTF-8 and at most 64 KiB. Fleet writes the bytes to disk
  unchanged, which is what lets the installer prove them by digest.
- **`network-config`: never from the user.** Fleet writes the only one.
- **`meta-data`: Fleet-owned.** Fleet sets `instance-id` and `local-hostname`.
  A user-set `instance-id` would break run-once handling.
- **`vendor-data`: not written.** Fleet needs nothing from it. User-data can
  switch vendor-data off, so nothing Fleet depends on may live there.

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
    runcmd:
      - systemctl enable --now chrony
```

The Secret's contract is Fleet's:

- **Type `fleet.datumapis.com/cloud-init`.** The type is the author's opt-in.
  The coordinator reads Secrets with its own identity, so it consumes only
  Secrets of this type. A requester cannot point an installation at some other
  Secret and have its contents written to a server. An `Opaque` Secret with a
  documented key would let anyone who can create an installation install any
  Secret that happens to hold that key.
- **One key, `user-data`,** named as cloud-init names the file. Any other key
  is refused, so a key Fleet does not act on is never silently ignored. There
  is no `network-config` key and no SSH key field: cloud-init installs keys
  from user-data.
- **Limits.** UTF-8 text, at most 64 KiB.

They name the Secret on an installation. A name is all the reference needs.
Every other field is the staff install's existing shape:

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceInstallation
metadata:
  generateName: server-example-install-
  namespace: default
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

The installation's status says exactly what was installed. Fleet resolves the
name once, at admission, before anything is sent to the server:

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
    bootstrap:
      result: done
      errors: 0
      warnings: 0
      scrubbed: true
```

Rules:

- **Reference, not inline.** The installation carries a name. The bytes never
  enter an operation, its status or a journal.
- **Resolved once, at admission.** The content, its digest, and the Secret's
  UID and resourceVersion are fixed in one step.
- **Mutable.** An edit changes what the next admitted installation gets. An
  installation already admitted holds its own copy and is unaffected.
- **Deleting the Secret** does not affect an admitted installation. A later
  installation that names it is refused `BootstrapNotFound`.
- **Same namespace.** There is no cross-project reference.
- **Reusable.** Any number of installations may name one Secret.
- **`spec.bootstrap` is the other path.** It is a sealed reference that a
  service writes after reading the user's data under its own authority. An
  installation sets at most one of the two, and a staff installation never
  carries `spec.bootstrap`.

What to avoid in user-data. The outcomes named here depend on the cloud-init
result report, which is not implemented; today the installation ends
`Succeeded` on the first-boot report.

- **Do not restart the server before cloud-init ends.** A `reboot` or
  `shutdown` in a script, and `package_reboot_if_required: true`, end the
  installation `Failed` with `BootstrapUnconfirmed` on a server that is
  installed and working. `package_upgrade: true` on a fresh image often brings
  a new kernel, so the pair is an easy way to get there.
- **Restart as cloud-init's own last step.** `power_state` acts after
  cloud-init has ended, so the installation ends `Succeeded`:

  ```yaml
  package_upgrade: true
  power_state:
    mode: reboot
    condition: test -f /var/run/reboot-required
  ```

  `power_state` with `mode: poweroff` may end `BootstrapUnconfirmed` if the
  last report does not get out before the server is off.
- **Nothing runs on a later boot.** cloud-init is switched off after its first
  run. Anything needed on every boot is installed by the first run as the
  server's own unit or cron entry.
- **Automation:** `BootstrapUnconfirmed` means the OS is installed and the
  configuration's result is not known. Check the server. It is not a reason to
  install again.

### Pinning exact content

A caller that wants "the same content as that earlier installation, or
refuse", such as automation that promotes a tested configuration, adds the
optional digest:

```yaml
  bootstrapSecretRef:
    name: edge-worker-cloud-init
    digest: sha256:9f2c1d0e8b7a6f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6
```

If the Secret's content at admission has another digest, the installation ends
`Failed` with `BootstrapDigestMismatch` and nothing is sent.

- **A pin proves sameness with an earlier installation.** The digest is keyed,
  so nobody can compute it from the text they read.
- **It does not prove what a reviewer read.** A reviewer who reads the Secret
  has no digest to hand on. The review that counts is of content that has been
  installed once, for example in staging: install by name, check the server,
  review the content, and pin the digest that installation recorded.
- **Where to get the digest.** From an earlier installation's
  `status.resolvedBootstrap.digest`, which anyone who can read installations
  can read. Not from the Secret, and not from a dry run, which never reaches
  custody's admission. A refusal names the current digest when nothing else has
  been installed yet.

### What a user sees when it fails

| What happened | Phase | Reason |
| --- | --- | --- |
| The Secret is missing, the wrong type, has a key other than `user-data`, is empty, is not UTF-8 or is over the limit | `Failed`, nothing sent | `BootstrapNotFound`, `BootstrapInvalid` |
| The coordinator may not read the Secret | `Failed`, nothing sent | `BootstrapUnavailable` |
| The pinned digest differs from the Secret's | `Failed`, nothing sent | `BootstrapDigestMismatch` |
| The site cannot receive bootstrap data, or was not delivered the payload | `Failed`, nothing sent | `BootstrapUnsupported`, `InputMismatch` |
| The installer posted a failure code | `Failed` | The installer's code, such as `bootstrap-readback-mismatch` |
| The installer did not verify the admitted bytes on disk | `Failed` | `BootstrapUnverified` |
| First-boot report | `Succeeded` | Today, whatever cloud-init does next |
| Not implemented: first-boot report, then cloud-init result `done` | `Succeeded` | |
| Not implemented: first-boot report, then result `error` | `Failed` | `BootstrapFailed`: the OS is installed and reported its first boot; cloud-init ended with errors |
| Not implemented: first-boot report, then the server restarted before cloud-init finished, or cloud-init reported nothing before the deadline | `Failed` | `BootstrapUnconfirmed` |

Every message says what to change and quotes no content of the Secret. A
refusal after the server boots keeps the first-boot evidence, so the reader can
tell a configuration problem from an install problem. An installation without
a Secret is unchanged: it succeeds on the first-boot report. When the Secret's
read fails transiently, the installation stays `Pending` and is checked again;
only a permanent `forbidden` refuses.

The create is also rejected by the API server, before anything is stored, when
the requester may not read Secrets across the project. The check does not read
the Secret or say whether it exists.

### Per-device values

Fleet does no templating. The bytes the user stored are the bytes on disk.
Fleet writes `local-hostname` in `meta-data` from the Device's name, which
cloud-init applies unless user-data sets `hostname` or `fqdn`. For anything
else per device the user starts user-data with `## template: jinja` and reads
cloud-init's own instance data. One Secret therefore serves many servers with
no name in it.

## Design details

### Authorization and audit

- **Write user-data:** anyone who may create or edit Secrets in the project.
  Fleet adds no author role.
- **Read user-data:** anyone who may read Secrets in the project, and the
  coordinator.
- **Request an installation:** a new role that creates `DeviceInstallation` and
  inherits the operations viewer. No shipped role lets a person create one.
- **Name a Secret on an installation:** the requester must also be able to
  `get` every Secret in the project. A grant on one Secret is not enough,
  because a Secret deleted and created again under the same name must not hand
  a requester content they could not read. The creator webhook enforces it
  with an access review.
- **See what was installed:** the operations viewer sees the Secret's name,
  UID, resourceVersion and keyed digest, and nothing else.

Mutability moves authority to whoever may edit the Secret: they decide what
runs as root on every server later installed by that name. A caller that must
not be affected by another person's edit pins the digest.

Two staff groups hold the roles, kept separate in production: install
operators, who request installations, and config authors, who edit Secrets. The
separation holds only while the groups share no sole member. The group
bindings live in the deploying environment's repository.

The coordinator may read every Secret in the provider project. A person
reviews what each provider project holds before the permission is bound there.

### The digest and its key

The digest in the status is visible to every viewer of operations. It must not
let them test guesses of a low-entropy secret in the user-data. A Secret has
nowhere to keep a salt without write access to it, so the salt is derived: the
coordinator holds one 32-byte digest key, the salt is `HMAC-SHA256(key,
Secret UID)`, and the digest is `sha256(salt || encoded data)`.

- The same Secret with the same content always has the same digest, so an edit
  changes it and reverting the edit restores it.
- A Secret deleted and created again has a new UID and a new digest, so an old
  pin never matches it. Two Secrets with equal content have different digests.
- Only the coordinator can compute a digest. The key lives in the
  environment's secret manager, mounted as a file, never in Git, an API object,
  a log or a status. The coordinator refuses to admit an installation that
  names a Secret when it has no key.
- `status.resolvedBootstrap.digestKey` is the first 8 hex characters of the
  key's SHA-256. Two digests compare only when their key IDs are equal.
- **Rotation** means replacing the key and restarting the coordinator. There
  is one key at a time. Recorded digests stay as a record of what was
  installed. Callers who pinned are refused `BootstrapDigestMismatch` until
  they pin a digest from an installation made under the new key. Installations
  in flight are unaffected. Rotate only when the key may have leaked; a leaked
  key lets its holder test guesses against digests, not read user-data.

### The data path

1. **Write.** The user creates or edits the Secret. Fleet is not involved.
2. **Request.** A staff member creates the `DeviceInstallation` with the
   Secret's name, and a digest only to pin.
3. **Admit.** The coordinator reads the Secret once. That one object, with its
   data, UID and resourceVersion, is the snapshot. It checks the type, the key,
   UTF-8 and the size, computes the digest, compares a pin, creates the
   operation's sealed copy, and updates custody. That one write admits the
   operation and records the digest, UID and resourceVersion. It is the commit
   point.
4. **Deliver.** The coordinator hands the sealed copy to the site beside the
   assignment, never inside it. The assignment carries custody's snapshot, and
   the site takes the payload's name and digest from that. The site recomputes
   the digest before anything is sent.
5. **Open the window.** The worker adds the digest, salt and data to the
   installer config in the window open request. The site store keeps the digest
   only. The boot endpoint recomputes the digest and refuses the open on a
   mismatch.
6. **Fetch and verify.** The installer fetches its config once over HTTPS with
   the pinned boot root and recomputes the digest before it downloads the image
   or opens any disk for writing.
7. **Write and read back.** The installer writes the image, writes the seed,
   unmounts, mounts the root read-only, and compares the user-data on disk with
   what it holds. It posts `written` with the digest and powers off. The worker
   powers the disk on only if that status carries exactly the admitted digest.
8. **First boot.** cloud-init reads the seed. Fleet's first unit posts the
   first-boot report before cloud-init's config stage.
9. **Result and removal.** Fleet's second unit waits for cloud-init to finish,
   disables cloud-init, removes the user-data from the disk, and posts the
   result, bound to the first report's boot.
10. **Finish.** Custody accepts `Succeeded` only if the installer-verified
    digest equals the digest in its own admission snapshot and the result is
    `done`.
11. **Clean up.** The site deletes its payload when the result is stored. The
    coordinator's sweep deletes the sealed copy, and the hub its transport
    copy. No copy of the installed content remains in Fleet.

**An edit that races an admission.** The admitted content is the object read in
the admit step. An edit stored before that read is included; one stored after
it waits for the next installation. Nothing is read twice, so the digest, the
sealed copy and the recorded resourceVersion always describe the same bytes. If
the custody write fails nothing was admitted, and the next pass starts from a
fresh read. The user can tell which side of the edit they got from the status,
and a caller that cannot accept either answer pins the digest.

**Why the pin is in custody and not the spec.** An operation's spec is
immutable and written by the requester, who does not know the digest. The
resolved digest is recorded where the coordinator records what admission saw,
in the Device snapshot, which the assignment already carries to the site.

### Failures and retry

Installer failures, with whether the disk may be written:

| Code | When | Disk may be written |
| --- | --- | --- |
| `bootstrap-digest-mismatch` | The salt and data do not hash to the config's digest | no |
| `bootstrap-undecodable` | The data is not exactly a bootstrap payload | no |
| `bootstrap-no-cloud-init` | The installed root has no cloud-init | yes |
| `seed-failed` | A seed file could not be written | yes |
| `bootstrap-readback-mismatch` | The user-data on disk differs from the admitted bytes | yes |

An installer failure after the seed is written disarms the disk, which removes
the report token. It should also replace the seed's user-data with an empty
configuration before the installer posts its failure; a test fails each
installer step after the seed is written and asserts the seed holds no
user-data afterwards. A failure the worker decides after the installer has
powered off, such as `BootstrapUnverified`, cannot be reached this way: the
disk holds the user-data, readable only by someone who boots or removes it,
until the next installation overwrites it.

- **A finished installation is never retried in place.** The user creates a new
  one, with a new sealed copy and a new `instance-id`, possibly naming the same
  Secret.
- **Admission commits once.** A coordinator that crashed after creating the
  sealed copy and before the custody write starts again from a fresh read. If
  the content is unchanged it finds the same copy; if it changed it deletes the
  old copy and writes a new one.
- **Delivery repeats safely** under the same derived name on every pass.
- **The config has one holder.** The boot endpoint serves it to the capability's
  holder at the pinned address and to nobody else, until the installer posts its
  first status. The installer retries a fetch that got no answer or a cut one.
- **A worker that resumes** reads the payload again from the site, never from
  the site store.

### The seed on the installed disk

- **Datasource.** NoCloud, from the seed directory on the root filesystem. The
  installer also writes a datasource file that sets the datasource list to
  NoCloud only, so nothing on the boot network can supply user-data through a
  network datasource. The file is named to sort after the image's own
  datasource list, because a later file wins.
- **Files.** `meta-data` and `network-config` from Fleet; `user-data` from the
  user, mode `0600` in a `0700` directory. Without a Secret, `user-data` is an
  empty cloud-config.
- **Precedence.** There is nothing to merge. The user controls `user-data` and
  no other seed file.
- **Run once.** `instance-id` is derived from the window key, which hashes the
  operation and its fence, so each installation is a new instance and a reboot
  is not.
- **Hostname.** `local-hostname` is the Device's name when every dot-separated
  label of it is a valid hostname label, and none otherwise, in which case the
  image's default applies. The installation is not refused for it.
- **An image with no cloud-init.** With a Secret the installer fails
  `bootstrap-no-cloud-init`, so it never leaves a server that silently ignores
  the user's keys. The disk is already written by then; checking before the
  write is deferred.

**Networking is not the user's.** The Secret has no `network-config` key, and
cloud-init takes network configuration from the datasource, not from user-data,
so a `network:` section has no effect. User-data runs as root and can still
rewrite the rendered network files. A server whose user-data changes
networking is outside what Fleet supports: if the change lands before the
first-boot report the installation fails with no report, and if after, Fleet
does not detect it.

### The first-boot report and the result

The first-boot report does not use cloud-init. Today one unit posts the report
once and removes its config. The target splits it into two units, because one
unit cannot both hold cloud-init back and wait for it to finish:

- **The first unit** is a one-shot ordered after network-online and before
  cloud-init's config stage. It makes attempts for at most 90 seconds and then
  exits, delivered or not, so cloud-init waits for it for at most that long. It
  never waits for cloud-init, so it cannot deadlock the boot.
- **The second unit** retries the first report if needed, waits for cloud-init
  to end, records what it saw, removes the user-data, and posts the result. At
  its time limit, set before the window closes, it disables cloud-init and
  removes the user-data even if cloud-init has not ended, and posts
  `unfinished`. Last of all it removes the report config and its state.

The result is bound to the first boot by the boot IDs, so a later boot's clean
cloud-init status cannot report a false `done`. If the server restarts during
the run, the result is `interrupted`, and the installation ends
`BootstrapUnconfirmed` because errors before the restart are not counted. A
restart as cloud-init's own last step, with `power_state`, acts after
cloud-init has written its result and is supported.

### Removing the user-data after first boot

The user-data does not stay on the installed disk. After cloud-init's final
stage has ended, and before the result is posted, the second unit, in this
order: disables cloud-init, replaces the seed's user-data with an empty
configuration, removes cloud-init's copies of the user-data for this instance
and its cached datasource object, and removes its sensitive instance data. A
crash part way leaves cloud-init disabled, never enabled with half its files
gone. It runs whether cloud-init ended with errors or not. It leaves
`meta-data`, `network-config`, the datasource file, the rendered network files
and the logs.

cloud-init is then disabled by default, not as a fallback: its hostname module
runs on every boot against the value it last set, so with the user-data
emptied, a hostname the user set could revert to the Device's name. An
installation without a Secret has nothing to remove, and cloud-init stays
enabled on it.

### cloud-init warnings

Not implemented: nothing counts cloud-init's warnings or errors, and no
`CloudInitWarning` event is emitted.

A warning from cloud-init does not fail the installation. It is shown as an
event on the installation and counted in its status by severity and stage,
never as text.

- **Failure, on every cloud-init version:** cloud-init's own recorded errors.
  One or more gives the result `error`, and the installation ends
  `BootstrapFailed`.
- **Warning:** on the Debian 12 image's cloud-init, the unit counts warning,
  error and critical lines from cloud-init's log by stage. On newer versions it
  counts the recoverable errors cloud-init records itself, never both. A
  cloud-config that cloud-init cannot parse is skipped and is a warning on both
  paths, not a failure.
- **Events** are `CloudInitWarning` events emitted by the site and attached to
  the installation, with a bounded number per installation.

### Where the bytes exist

The user-data exists in these places, for as long as an installation runs:

- the user's Secret, in the project;
- the sealed copy in the provider project, and its transport copy on the hub
  and in its propagation objects;
- the copy on the cell and in the site's memory;
- the boot endpoint's window Secret, until the installer's first status;
- the installer's memory and the installed disk, until removed after first
  boot;
- audit logs on each API server, if they record request bodies for these
  kinds.

The sealed copies are not encrypted at rest in the first version. Encrypting
them, and an audit policy that omits their bodies, is a known follow-up. The
per-installation copy stays for staff installations: reading the user's Secret
again at delivery was refused because an edit at any point in an installation
would then fail it. Fleet does not keep what it installed: after a Secret is
edited or deleted, an older installation's status still shows the digest it
used, and those bytes cannot be retrieved from Fleet.

### What the design relies on from cloud-init

These behaviours of cloud-init are expected and are on the hardware validation
list, not yet confirmed on a physical server:

- the final result file reliably marks the end of a run and its errors, and
  cloud-init writes it before `power_state` acts;
- the first report can be ordered ahead of the config stage by a one-shot unit;
- the datasource file sorts after the image's own list and wins;
- cloud-init sets the short hostname to the first label of a name with dots and
  the FQDN to the whole name;
- a long run fits the 60-minute deadline.

## Production readiness review questionnaire

### How is the feature enabled or disabled?

Per environment, by the hub and cell setting (`--bootstrap-payloads`) that
carries bootstrap payloads, which must be set on both, and the manager's
bootstrap digest key (`--bootstrap-digest-key-file`). With either off,
admission refuses `BootstrapUnsupported` and nothing is sent. An installation with no
`bootstrapSecretRef` behaves as it does without the feature, apart from the
hostname and the datasource file.

### What must operators monitor?

- Installations ending `BootstrapNotFound`, `BootstrapInvalid` or
  `BootstrapUnverified`. `BootstrapFailed` and `BootstrapUnconfirmed` are not
  implemented.
- Sealed payload and transport payload counts returning to zero when no
  installation runs.

### How are failures recovered?

Fix the Secret and create a new installation. A server whose configuration
did not apply can be repaired by hand or reinstalled.

### What must upgrades preserve?

- The endpoint, the site and the installer move together, because every
  decoder refuses a field it does not know.
- The digest key and the sealed encoding. A change to either changes every
  digest and breaks every pin.
- An installation admitted before an upgrade keeps the digest custody recorded
  for it.

## Implementation history

- Secret type, admission and keyed digest, delivery to a physical site,
  installer write and read-back, disk-boot gate and hostname: implemented.
- Two-unit first-boot report, cloud-init result report, removal of the
  user-data, warnings and events, and role bindings: not implemented.
- Hardware validation of the cloud-init behaviours above: not done.

## Drawbacks

- User-data up to 64 KiB travels through the hub and the cell as an API object,
  and sits in the endpoint's memory for each open window.
- `Succeeded` will wait for cloud-init, so a long package install can use up
  the 60-minute deadline.
- `done` does not prove every key applied. A cloud-config that cloud-init
  skipped shows as a warning event, not a failure.
- The first-boot report becomes two units with state on disk, for every
  installation.
- The content pin lives in custody's snapshot, not in the spec, so the site
  reads the sealed reference from a second place.
- The coordinator holds a digest key, and losing it breaks every pin.
- Nothing checks a Secret before an installation uses it. A wrong type or key
  or an oversized value is found at admission, as a refused installation.
- The same name can install different content on different days, and an edit
  reaches other people's later installations. Whoever may edit the Secret
  carries that authority, and everyone with Secret read in the project can read
  user-data.
- A requester who names a Secret can read every Secret in the project.
- cloud-init runs once and is then switched off, and a configuration that
  restarts the server before cloud-init ends cannot succeed.
- A digest cannot be compared across Secrets: each has its own salt.

## Alternatives

- **A dedicated bootstrap configuration kind.** It would give validation and a
  `Ready` condition before any installation, a digest the author could read
  from the object, and a grant that reached one kind. Dropped for one model
  across staff and customer paths, and less to build.
- **An `Opaque` Secret with a documented key.** Any Secret with a `user-data`
  key could be written to a server by someone who cannot read it.
- **The Secret type the customer path reads today.** Fleet must not depend on a
  higher-level service's contract.
- **Bake configuration into images.** Every configuration needs its own image
  build and digest, secrets would sit in an image fetched from a mirror, and one
  image could not serve many servers with different names.
- **An inline field on `DeviceInstallation`.** The viewer role reads
  installations and the spec is immutable and copied into several records, so
  the secret would be in all of them and could not be reused.
- **A config drive partition.** It changes what the installer verified and needs
  a filesystem tool in the installer. It becomes useful for images whose root is
  not writable ext4.
- **Serve a network datasource from the boot endpoint after first boot.** The
  endpoint would hold the bytes across the reboot, a restart would boot the
  server unconfigured, and the installed OS would depend on the endpoint before
  it has any configuration.
- **A required digest on the reference.** Every request would need a lookup, for
  a guarantee most callers do not need. The optional digest keeps it for those
  who do.
- **Read the Secret at delivery instead of copying it at admission.** The site
  could receive content newer than what was admitted, and deleting the Secret
  would break an installation in flight.
- **Keep a salt on the Secret, or derive it from the UID alone, or use a fresh
  salt per installation, or an unkeyed hash.** The first needs write access to
  every Secret; the second lets every viewer compute the salt; the third means
  equal content never shows as equal and a pin could never match; the fourth
  lets viewers test guesses offline.
- **Pin by resourceVersion.** It needs no key but refuses after a metadata-only
  change and cannot show that two installations got the same content.
- **Put the resolved digest in the spec, or let the user create the sealed
  payload.** The spec is the requester's immutable request, and the payload's
  name needs the operation's generated name.
- **Fleet-side templating.** Rendered bytes would differ per device, so no
  admitted digest could prove what reached the disk. cloud-init already
  templates.
- **One report, sent after cloud-init finishes.** A configuration that powers
  off or breaks the network would look the same as an OS that never booted.
- **Deliver Fleet's report through vendor-data.** User-data can disable
  vendor-data.
