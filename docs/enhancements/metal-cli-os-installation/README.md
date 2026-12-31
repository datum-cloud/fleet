---
status: provisional
stage: alpha
---

# Installing an OS with the Bare Metal CLI

[Documentation overview](../../README.md) · [Bare Metal CLI experience](../metal-cli/README.md) · [OS images and bootstrap data](../machine-images/README.md)

- [Summary](#summary)
- [Status](#status)
- [Why a separate document](#why-a-separate-document)
- [Goals and non-goals](#goals-and-non-goals)
- [Logging in](#logging-in)
- [Commands](#commands)
- [Journeys](#journeys)
- [Safety rules](#safety-rules)
- [Output](#output)
- [Exit codes](#exit-codes)
- [Dependencies](#dependencies)
- [Decisions and open questions](#decisions-and-open-questions)
- [Implementation history](#implementation-history)

## Summary

`datumctl metal` gains commands to choose an OS image, install it on a Machine,
replace it with another, and follow the result. Each install is a durable
Installation request that the service carries out on its own schedule. The CLI
creates that request, shows what it will replace and erase before it writes
anything, and reports what the service later says happened. It never claims an
OS is installed until the service says so.

A proposed extension prints each install's steps and waiting reason while it
runs, and one outcome when it ends: what happened, why, whose side the problem
is on, what it did to the disk, and the command to run next. It also prints
the Machine's OS status, its boot disk and failing drives, and its power with
the reading's age. The CLI reads each of these from the API and works none of
them out itself.

## Status

Provisional: the commands are implemented but not released, and may still
change. The service side already exists: images published to a project, the
Installation request with an expected predecessor, reinstall, and the result
with what happened to the disk.

The commands below are implemented in the plugin as designed here. They are
tested against a fake project API, and their requests against an API server
that runs the packaged API definitions. No release has published them, and no
live project has run them. The [implementation status](../../development/README.md)
lists what is tested.

Proposed, not implemented: the parts marked **Proposed** below. They read API
fields that do not exist yet:

| What the CLI reads | Contract |
| --- | --- |
| The Installation's steps, waiting reason and last report time | [Machine allocation and installation](../machine-lifecycle/README.md), from the operation's steps in [operation progress](../operation-progress/README.md) |
| The Installation's outcome: result, cause, side, disk effect, retry and next request | [Machine allocation and installation](../machine-lifecycle/README.md), from the operation's outcome in [device custody and operations](../device-operations/README.md) |
| The Machine's OS status and the `Replaced` phase | [Machine allocation and installation](../machine-lifecycle/README.md) |
| The Machine's drive summary | [Machine allocation and installation](../machine-lifecycle/README.md) |
| The Machine's power reading, reading time and lasting setting | [Machine allocation and installation](../machine-lifecycle/README.md) |
| An image's label and build date | [OS images and bootstrap data](../machine-images/README.md) |

The outcome's disk effect, retry safety and next request are read already, as
[when an install fails](#when-an-install-fails) says. The rest of the outcome
output is still proposed.

Until each field exists, the CLI behaves as the unmarked text says. When the
field arrives, the CLI's own reading that it replaces is deleted, not kept
beside it: the `stale` mark, and the workload states built from the Machine's `Ready`
reasons.

## Why a separate document

The [Bare Metal CLI experience](../metal-cli/README.md) proposes the whole
plugin, from choosing an offering to releasing a machine, before most of its
APIs existed. Its install sections assume no image catalog and offer bootstrap
Secrets, and neither holds now. This document replaces those sections with the
design for the part being built, against the API as it is. The broader
document keeps the rest of the plugin.

The broader document puts install under `machines`. This one uses top-level
verbs that take the Machine name, like the `power` and `boot` commands that
have shipped.

## Goals and non-goals

Goals:

- Find an image a project may install.
- Install an OS on a Machine that has none, and replace the OS on one that has.
- Make a rerun safe: the same request, rerun, finds the first one.
- Show exactly what will be erased and replaced, and ask before writing.
- Report progress and results, and on failure, whether the disk was written.
- Show the same OS status, outcome, drives and power as the cloud portal, from
  the same fields.
- Work the same at a terminal and in scripts.

Non-goals:

- Creating, deleting or releasing Machines, and a release's erase progress.
- Power commands beyond what an install needs. The
  [Bare Metal CLI](../metal-cli/README.md#power-and-console-access) owns them;
  [power around an install](#power-around-an-install) covers the rest.
- Cancelling an install. The API has no way to stop one, and deleting an
  Installation request does not remove the OS it installed. The CLI offers
  neither.
- Customer bootstrap data, such as cloud-init user data. The service refuses it
  today.
- Anything inside the installed OS.

## Logging in

An installed OS is only useful if someone can log in to it. The service puts
SSH public keys on the OS for the image's login user. An Installation with
keys also carries a fixed marker that names no Secret. Service releases that do
not read keys refuse any bootstrap reference before they touch the disk, so the
marker keeps such a release, after a rollback, from installing an OS nobody can
reach. The API refuses keys without the marker, and the marker without keys.
The CLI sets the marker whenever it sends keys; the user never types it.

Customer bootstrap data, such as a cloud-init script, is still refused.

The CLI handles logging in as follows:

- For an image that takes SSH keys, `install` and `reinstall` require a
  decision: one or more `--ssh-key FILE`, or `--no-ssh-key`. With neither, they
  exit 2 before writing. Nobody erases a disk for an OS they cannot reach
  without saying so.
- An image that takes no SSH keys refuses `--ssh-key` before anything is
  written, and needs no decision. Its plan says that this CLI cannot set up a
  login for it.
- The CLI checks each key locally with the service's own rules: an OpenSSH
  public key of an accepted type, at most five in all. A file that holds a
  private key is refused, and the CLI never prints a key file's contents.
- With SSH keys, before it asks for confirmation, the CLI sends the request as
  a dry run: the API runs the checks it makes at write time and stores
  nothing. That proves the API accepts the request as written and keeps the
  keys; it does not prove the image or predecessor checks the service makes
  later. The dry run uses strict field checking, so an older API that does not
  know the keys refuses the request instead of dropping them. The CLI also
  checks that the keys are still in the API's answer, so it does not depend on
  strict checking being enforced. Either failure exits 1 before the prompt,
  says that this Bare Metal API does not accept SSH keys yet, and creates
  nothing. Any other refusal shows the API's own reason.
- The CLI then reads the request's name again and expects nothing there. If
  the dry run was not honored and the request exists, the CLI exits 3, names
  it, and does not prompt.
- The real create uses strict field checking too, and the CLI checks the keys
  in its answer again. If they are missing there, the CLI exits 3, prints the
  Installation, and says it was created without SSH keys. The marker stays, so
  the service refuses that request before it writes the disk.
- The keys and the marker are part of the request. The same command run again
  finds the same request; the same name with other keys is a conflict.
- `--no-ssh-key` says in the plan that nobody will be able to log in. With an
  image that takes no keys it is accepted and changes nothing, so one script
  works for every image.

Every install, the first one and each reinstall, boots an OS that makes a new
SSH host key. When the result has a login address, the CLI prints the login
command and one more line after it:

```text
Log in with: ssh debian@192.0.2.10
The install made a new SSH host key. If ssh says it changed, run: ssh-keygen -R 192.0.2.10
```

Whoever logged in to an earlier OS on the Machine, or to another server that
had the address before, still has the old key in `~/.ssh/known_hosts`. OpenSSH
then reports that the remote host identification has changed and refuses the
login. That is expected after an install. `ssh-keygen -R` drops the old key,
and the next login asks to accept the new one. The CLI prints the line after a
first install too, because a reused address makes the same warning likely and
the CLI cannot see what the user's `known_hosts` holds. The service does not
report the new key's fingerprint yet, so the CLI cannot print it for checking.
Turning off host key checking is never the fix.

Why this choice: sending keys unchecked risks the very failure the marker
protects against. The dry run asks the API itself, right before the write, so
the answer cannot go stale, and an older API is caught before the prompt. If
the marker is later replaced by a general way for a request to name what the
service must support, the CLI changes with it.

## Commands

| Command | What it does |
| --- | --- |
| `datumctl metal images list` | Lists the images published to the project. |
| `datumctl metal images get IMAGE` | Shows one image. |
| `datumctl metal install MACHINE` | Requests the first OS install on a Machine that has none. |
| `datumctl metal reinstall MACHINE` | Requests an install that replaces the Machine's current OS. |
| `datumctl metal installations list` | Lists Installations, newest first, and marks each Machine's current one. |
| `datumctl metal installations get NAME` | Shows one Installation as a table row, or the API object with `-o`. |
| `datumctl metal installations describe NAME` | Explains one Installation: request, result, disk and what to do next. |
| `datumctl metal installations wait NAME` | Waits for an Installation to finish. It writes nothing. |

Every command takes `--project` and `--namespace` (default `default`) like the
existing commands, and checks that the project has Bare Metal without ever
requesting it. `--kubeconfig` and `--context` use a kubeconfig instead of
datumctl's project, and skip that check.

No `machines` command is added. `datumctl get machines` lists the project's
Machines, or `kubectl get machines` with a kubeconfig.
`installations list --machine MACHINE` shows whether a Machine has a current
installation and its name; for a Machine with no Installations it prints an
empty table, and for a Machine that does not exist it exits 1. `install` and
`reinstall` each point to the other when the Machine needs it.

Flags of `install` and `reinstall`:

| Flag | Meaning |
| --- | --- |
| `--image IMAGE` | Required. The image to install. |
| `--ssh-key FILE` | An OpenSSH public key file, repeatable. See [logging in](#logging-in). |
| `--no-ssh-key` | Install with no SSH keys. Nobody will be able to log in. |
| `--name NAME` | The Installation's name. By default the CLI derives one. |
| `--replaces NAME` | `reinstall` only: the Installation the Machine runs now. Refuses if it runs another. `--yes` needs this or `--name`. |
| `--replace-workload` | `install` only: say in the request that it may erase the workload the server already runs, which Fleet did not install, or an OS of which the Machine names no installation. `--yes` needs this on such a server, or while Fleet cannot tell. |
| `--yes` | Skip the confirmation prompt. Required unless stdin and stderr are both terminals. |
| `--wait` | After the request is created, wait for it to finish. |
| `--timeout DURATION` | How long `--wait` waits. Default 30 minutes. Only with `--wait`. |

`installations list` takes `--machine MACHINE`. `installations wait` takes
`--timeout`.

## Journeys

All names and addresses below are synthetic.

### Choose an image

```text
$ datumctl metal images list --project project-a
NAME          FAMILY   VERSION  ARCH   FIRMWARE   LOGIN   AVAILABLE
debian-12     debian   12.8     amd64  UEFI       debian  Available
debian-11     debian   11.11    amd64  UEFI,BIOS  debian  Withdrawn
talos-1-9     talos    1.9.2    amd64  UEFI       -       Available
```

AVAILABLE is what the image's copy in the project reported when the provider
published it. An image marked withdrawn stays in the list, because existing
Installations still name it, and cannot be used for a new install. One the
provider has not finished publishing shows `Unknown` and cannot be used
either. The service checks availability again when it runs a request, and
refuses a withdrawn image without writing the disk. `images get` shows the
same facts for one image, with the published digest.

**Proposed:** once the catalog carries each release's label and build date,
the list gains LABEL and BUILD columns, such as `Debian 12` and
`2026-12-15`. Every plan and report that names an image then shows it as
`Debian 12, 15 Dec build (debian-12-20261215)`. An image published without a
label shows its name only.

### Install the first OS

With an SSH key:

```text
$ datumctl metal install worker-01 --image debian-12 --ssh-key ~/.ssh/id_ed25519.pub --project project-a
Install an OS on Machine worker-01
  Project:       project-a
  Namespace:     default
  Machine:       worker-01, Ready, amd64, UEFI, no installation recorded
  Image:         debian-12 (debian 12.8, amd64, UEFI)
  Installation:  worker-01-7c2e91d4
  Login:         1 SSH key, for user debian
The install writes the Machine's install disk. Anything on it is lost.
Type the Machine name to continue: worker-01
Installation worker-01-7c2e91d4 created. The service installs it next.
Follow it with: datumctl metal installations wait worker-01-7c2e91d4 --project project-a
```

With `--no-ssh-key` instead, the plan says `Login: none. Nobody will be able
to log in to this OS.`

**Proposed:** the plan reads the Machine's OS status, drives and power, and
names the drive the install writes:

```text
Install an OS on Machine worker-01
  Project:       project-a
  Namespace:     default
  Machine:       worker-01, Ready, amd64, UEFI, Not installed
  Image:         Debian 12, 15 Dec build (debian-12-20261215)
  Installation:  worker-01-7c2e91d4
  Login:         1 SSH key, for user debian
  Boot disk:     Bay 0, 960 GB NVMe. The other 5 drives are left as they are.
  Power:         set to Off. The install powers the server on, and Datum turns it off again when the install ends.
The install writes the boot disk. Anything on it is lost.
Bay 3: The server predicts this drive will fail soon. Read 2026-12-28 14:05 UTC.
Type the Machine name to continue: worker-01
```

- The Machine line ends with the Machine's OS state: `Not installed`, `runs a
  workload Fleet did not install` for an existing system, or `OS unknown`.
  Today the CLI builds these from the Machine's Installations and `Ready`
  reasons. With no OS status, which is the case while Fleet cannot confirm
  that it holds the server, the CLI keeps the `CustodyLost` rule below.
- The boot disk line comes from the Machine's drive summary: the drive marked
  as the boot disk, by bay, or `Drive 1` where Datum does not know every bay.
  Without a drive summary the plan keeps today's `the Machine's install disk`.
  Sizes are decimal, as the portal shows them.
- A drive the server reports as failing or degraded gets one line after the
  plan, with its fixed sentence and the reading's time. A reading older than
  three hours ends with `(stale)`. No line ever says a drive is healthy.
- The power line appears only when power is set to Off. With power set to On
  or unset, the server is on after a proven first boot, and the plan says
  nothing about power.

When Fleet adopted the server with a workload already on it, and no
Installation has succeeded on the Machine since, the plan says so. The Machine
line ends with `runs a workload Fleet did not install` instead of
`no installation recorded`, and the last line says that the install erases that
workload and its data. Typing the Machine's name confirms it, as for a
reinstall. With `--yes` there is no such answer, so `install` also needs
`--replace-workload`. Without it, the CLI refuses with exit 1, sends nothing,
and prints the command to run:

```text
$ datumctl metal install worker-01 --image debian-12 --no-ssh-key --yes --project project-a
Error: Machine worker-01's server already runs a workload that Fleet did not
install, and an install erases it. Nothing was sent. To install anyway, run:
  datumctl metal install worker-01 --image debian-12 --no-ssh-key --replace-workload --name worker-01-3d90be17 --project project-a
```

The confirmed prompt and `--replace-workload` both send
`expectedPredecessor.type: ExistingWorkload`. The service refuses an install on
such a server without it (`WorkloadNotAcknowledged`). An API from before this
type refuses the request, and nothing is created.

After a failed install that may have written the disk, the plan and the refusal
say that the server `already ran` the workload, and that an install erases what
is left of it.

When Fleet can no longer confirm that a bound Machine holds its server, the
Machine reports the reason `CustodyLost` in place of the one that marks an
adopted server. With nothing installed on record, the CLI then cannot tell an
adopted server from any other. The plan says that the server `may run a
workload Fleet did not install`, and `--yes` alone is refused:

```text
Error: Fleet cannot confirm now which server Machine worker-01 holds, so it
cannot tell whether the server runs a workload that an install would erase.
Nothing was sent. To install anyway, run:
  datumctl metal install worker-01 --image debian-12 --no-ssh-key --replace-workload --name worker-01-3d90be17 --project project-a
```

A Machine can also have an OS and name no current installation. Its OS status
then reads `Installed`, when Fleet can no longer tie the OS to a named
installation, or `Unknown`, when an install may have changed the disk. The plan
says `OS installed, by an installation Fleet can't name` or `OS unknown`, and
that the install replaces what is on the boot disk. `--yes` alone is refused
here too, and `reinstall` points to the same command, because there is no
installation that it could name as replaced:

```text
Error: Machine worker-01 has an OS installed that Fleet can't tie to a named
installation, and an install replaces what is on the boot disk. Nothing was
sent. To install anyway, run:
  datumctl metal install worker-01 --image debian-12 --no-ssh-key --replace-workload --name worker-01-3d90be17 --project project-a
```

Here the request says `expectedPredecessor.type: None`, not `ExistingWorkload`:
the service takes `ExistingWorkload` only while no install has succeeded on the
server. It refuses `None` once an install that the Machine can name has
succeeded, so the request never replaces an installation the plan did not show.

On a server without such a workload, `--replace-workload` is accepted, and the
service installs as it does without it. The CLI reads all this from the Machine,
so it cannot warn about a Machine that has no server yet, or one bound to an
adopted server after the CLI read it. The service refuses those installs. After
it refused one, the CLI treats the Machine as one that runs a workload.

After the prompt is confirmed, the CLI reads the Machine again, for `install` and
`reinstall`. It exits 1 and sends nothing when another Machine has the name, the
Machine is being deleted, or its current installation or what is known of its
workload is no longer what the plan showed.

The plan and the prompt go to stderr. The result line goes to stdout.
"Created" means the service has the request, not that anything is installed.
Every command the CLI prints for a next step carries the scope flags the user
passed.

`install` first looks for an Installation of the request's name, as described
in [run it again](#run-it-again). Only when there is none does it check, and
refuse with exit 1 when a check fails:

- The Machine exists and is not being deleted.
- The Machine has no current installation, and none of its Installations has
  succeeded. Otherwise it points to `reinstall`.
- None of its Installations is unfinished: not yet seen by the service,
  pending, or installing. Its outcome is not known yet. The CLI names it and
  the `wait` command.
- With `--yes`, the Machine does not say that its server runs, or may run, a
  workload that Fleet did not install, or that it has or may have an OS with
  no current installation named, or `--replace-workload` is given.
- The image is published to the project and not marked withdrawn, and takes
  SSH keys if any were given.

The Machine's Installations are those the service recorded for this Machine,
plus any it has not yet matched to a Machine. Installations made for an
earlier Machine of the same name do not count.

When an earlier install on the Machine failed after it may have written the
disk, the plan adds that the disk may hold an OS from that failed install.

**Proposed:** the checks read the Machine's OS state instead of its
Installations. `install` needs `Not installed`, `Existing system`, or
`Installed` or `OS unknown` with no current installation. Either of the last
two with a current installation points to `reinstall`. `Waiting`, `Installing` and
`Reinstalling` refuse, naming the attempt and the `wait` command. `OS unknown`
adds that the install replaces whatever is on the disk.

These checks avoid requests that are sure to fail. They are not the authority:
the service checks again when it runs the request. It refuses an image that
does not fit the Machine's server, such as another firmware mode, without
writing the disk. A request for a Machine that has no server yet waits until
it has one.

The derived name is the Machine name, shortened if needed to keep the whole
name within 63 characters with room for a retry suffix, and a short code made from the Machine's
identity, the image and the installation it replaces, or that it may erase a
workload Fleet did not install. So a request that the service refused for not
saying so never holds the name of the one that does. The same request gets
the same name every time, and a Machine deleted and created again under the
same name gets other names. SSH keys are not part of the name: the same
request with other keys is a conflict, not a second request.

The request names its Machine by name only. If the Machine is deleted and
created again under the same name between the CLI's read and its write, which
includes the time the user takes to confirm, the request is for the new
Machine. The CLI cannot close that window, because a request does not carry
the identity of one Machine. If the Machine is gone or being deleted when the
request arrives, the service refuses the request (`MachineNotFound`,
`MachineDeleting`), and it never runs on a Machine created later.

### Run it again

A rerun looks up the request's name first, and writes nothing when it finds
one:

| What the CLI finds | What it does |
| --- | --- |
| No Installation of that name | Checks, asks, and creates it. |
| One with the same request, unfinished | Says it already exists. Exits 0, or waits with `--wait`. |
| One with the same request, finished | Reports its result: exit 0 if it succeeded, exit 1 with the failure guidance if it failed. |
| One with a different request | Refuses with exit 1. Nothing is changed. |

A rerun of `install` without `--replace-workload` also finds the request that may
erase a workload, because the Machine stops showing the workload once an install
has succeeded. A rerun with the flag also finds the same request as a CLI from
before `ExistingWorkload` sent it, unless the service refused that one for the
workload.

So a script that lost the answer to `install` and reruns it after the install
succeeded gets exit 0 and the Installation, not a refusal. While the Machine
names that Installation as its current one, the CLI repeats its login lines.
When the Machine has since been reinstalled, the CLI adds that the Machine now
runs another installation instead. When it names another installation or none,
the CLI shows no login.

`reinstall` without `--replaces` derives its name from the Machine's current
installation at the moment it runs. A rerun after the first reinstall finished
would see the new installation as current. So before it plans, `reinstall`
checks whether the current installation is itself a reinstall made by this
same command: one that replaced another installation, with the same image,
under the name this command derives for that installation. A first install
never counts, and neither does a stale current installation (see
[inspect history](#inspect-history)), whose OS may be gone. If the current
installation is such a reinstall, the CLI treats it like the name lookup
above. A rerun with `--name` and no `--replaces` replaces what the request of
that name replaces, so it finds that request too. Otherwise it plans as usual:

```text
Nothing was reinstalled. worker-01 already runs worker-01-a41f0b37, which this
same request created, completed 2026-11-02 15:41 UTC.
To reinstall it again, run:
  datumctl metal reinstall worker-01 --image debian-13 --no-ssh-key --replaces worker-01-a41f0b37 --project project-a
```

This applies only at a terminal: with `--yes`, `reinstall` refuses without
`--replaces` or `--name`. At a terminal, a rerun with another image is a new
request, which the CLI shows and asks about. So is one with other SSH keys, or
with none: that is how to change the keys, and it erases the disk like any
reinstall. The CLI first says that the Machine already runs the result of this
command with other keys. A rerun with the same keys finds its own request. The
same keys in another order or with other comments are a conflict, and plan
nothing.

A failed request is never retried under the same name. The failure guidance
prints the command to try again with the next unused name, such as
`--name worker-01-7c2e91d4-2`, or `-3` when that exists too. A reinstall retry
pins `--replaces`. Running that command twice finds one request, and the same
name with other keys is a conflict, as for a derived name.

### Replace the OS

```text
$ datumctl metal reinstall worker-01 --image debian-13 --no-ssh-key --project project-a
Reinstall Machine worker-01
  Project:       project-a
  Namespace:     default
  Machine:       worker-01, Ready, amd64, UEFI
  Current:       worker-01-7c2e91d4, debian-12, installed 2026-11-02 14:05 UTC
  Image:         debian-13 (debian 13.2, amd64, UEFI)
  Installation:  worker-01-a41f0b37, replaces worker-01-7c2e91d4
  Login:         none. Nobody will be able to log in to this OS.
The reinstall erases the Machine's install disk, including the current OS and
its data.
Type the Machine name to continue: worker-01
Installation worker-01-a41f0b37 created. The service installs it next.
```

**Proposed:** the Current line comes from the Machine's OS status, which
names the current installation, its image and when it was installed. The
Image line shows the change when the label stays the same:

```text
  Current:       worker-01-7c2e91d4, Debian 12, 1 Dec build, installed 2026-11-02 14:05 UTC
  Image:         Debian 12, 1 Dec → 15 Dec build (debian-12-20261215)
```

With another label it reads `Debian 12 → Debian 13`. While the OS is unknown
the Current line reads `OS unknown; worker-01-7c2e91d4 was the last
successful install`, and the plan says the reinstall replaces whatever is on
the disk. The boot disk, drive and power lines are those of
[install](#install-the-first-os).

The installation being replaced stays `Ready` while the reinstall waits and
writes, because its OS is still on the disk. It reads `Replaced` only once the
reinstall succeeds. A reinstall that fails leaves it as it was.

At a terminal, `reinstall` takes the Machine's current installation as the one
to replace and shows it before asking. The Installation it shows is the one it
sends as the predecessor. If the Machine moves on between the prompt and the
service running the request, the request fails as a conflict; it never
replaces a newer OS.

With `--yes`, `reinstall` skips the prompt and also needs `--replaces` with the
name the caller believes is current, or a fixed `--name`. The CLI keeps no
memory of earlier runs, so without either it cannot tell a rerun from a new
request, and a rerun would erase the disk again. It refuses with exit 2, sends
nothing, and names the Machine's current installation. That one may be the
result of an earlier run, so it gives the flag to add with a warning:

```text
$ datumctl metal reinstall worker-01 --image debian-13 --no-ssh-key --yes --project project-a
Error: reinstall --yes needs --replaces or --name, so that a rerun cannot erase
the disk again. Machine worker-01 runs worker-01-7c2e91d4, which may be the
result of an earlier run. Nothing was sent. Only if you mean to erase
worker-01-7c2e91d4, add: --replaces worker-01-7c2e91d4
```

When the current installation is a finished reinstall made by this same
command, as in [run it again](#run-it-again), the CLI can tell. It still
refuses with exit 2, but offers no flag to add:

```text
Error: reinstall --yes needs --replaces or --name, so that a rerun cannot erase
the disk again. Machine worker-01 runs worker-01-a41f0b37, which is already the
result of this request. Nothing was sent. Adding --replaces worker-01-a41f0b37
would erase the disk again
```

Either flag keeps a rerun from reinstalling again
after the first reinstall succeeded, whatever image it names. With `--name`, a
different image is a conflict. With `--replaces`, if the Machine's current
installation is another, the CLI refuses with exit 1 and names the current
one. It never substitutes a newer one on its own. After a failed reinstall, a
rerun with `--replaces` and another image is a new request and reinstalls.

`reinstall` looks up the request's name first, like `install`. Only when there
is none does it check, and refuse with exit 1 when a check fails:

- The Machine exists, is not being deleted, and has a current installation.
  Otherwise it points to `install`.
- That current installation is the one `--replaces` names, when given.
- None of the Machine's Installations is unfinished.
- The image is published and not marked withdrawn, and takes SSH keys if any
  were given.

When the Machine's most recent install failed after it may have written the
disk, the plan says that the Machine may not be running the current OS any
more. A reinstall is the right next step in that case, and it is allowed.

### Two reinstalls at once

Two people each see `worker-01-7c2e91d4` as current. One asks for debian-13,
the other for debian-12 again. The service runs one at a time. When the first
one finishes and has replaced the OS, the second does not run: it fails with
the disk unchanged. With `--wait`, the second command exits 1:

```text
Installation worker-01-5d93ce20 failed (OvertakenByInstall). Another install on
this machine came first.
The disk was not written.
The Machine now runs worker-01-a41f0b37. To replace it, run:
  datumctl metal reinstall worker-01 --image debian-12 --no-ssh-key --replaces worker-01-a41f0b37 --project project-a
```

If the first one failed without writing the disk, the second runs. If the
first one ended and the service cannot rule out that it wrote the disk, the
second does not run either, and the message names the first one and says that
the Machine's OS is unknown and should be reinstalled. The CLI builds this
message from the outcome's next request and a fresh read of the Machine.

**Proposed:** the CLI prints the outcome as [when an install fails](#when-an-install-fails)
describes:

```text
Installation worker-01-5d93ce20: Install not accepted. Another install on this machine came first.
Needs you.
Nothing was sent.
The machine runs another install now.
To replace worker-01-a41f0b37, which the Machine runs now, run:
  datumctl metal reinstall worker-01 --image debian-12 --no-ssh-key --replaces worker-01-a41f0b37 --project project-a
```

It still reads the Machine again for the `--replaces` value.

The CLI never retries against the newer installation itself. That is a new
decision, which the person or script makes. A request that replaces another
installation derives another name, so no `--name` is needed.

If both asked for the same image, both derive the same name, so the second
finds the first request and creates nothing.

### Follow progress

```text
$ datumctl metal installations wait worker-01-a41f0b37 --timeout 30m
Waiting for Installation worker-01-a41f0b37. Ctrl-C stops waiting; the install continues.
Waiting: Waiting for earlier work on this server to finish.
Under way: Waiting for the site to start the install.
Ready: installed debian-13-2-amd64, sha256:3f1c…9a07, at 2026-11-02 15:41 UTC.
No login: this Installation set no SSH keys.
```

`wait` reads the Installation until it finishes. On stderr it reports each
change of phase or reason with the service's own sentence, so an Installation
that stays pending says what it waits for. A reason from the shared waiting
set reads `Waiting`, and `WaitingForSite`, once the install was accepted,
reads `Under way`. The result, the `Ready` and login
lines, goes to stdout. It exits 0 when the Installation is
ready, 1 when it failed or does not exist, 3 when the time runs out or the
Installation is deleted while waiting, and 130 when interrupted. Deleting an
Installation does not stop its install, so its outcome is then unknown.
Neither a timeout nor Ctrl-C stops the install, and the message says so.
With a login address, the login line is followed by the
[host key line](#logging-in). `installations describe` shows the login
command only.
`install --wait` and `reinstall --wait` behave the same once the request is
created.

**Proposed:** once the Installation carries its steps, `wait` prints each
customer step as it starts, and a wait's reason while the install has not
started:

```text
$ datumctl metal installations wait worker-01-a41f0b37 --timeout 30m
Waiting for Installation worker-01-a41f0b37. Ctrl-C stops waiting; the install continues.
Waiting: Waiting for earlier work on this server to finish.
Waiting for the site: started 15:19 UTC. The install must end by 15:49 UTC.
Preparing the server: started 15:20 UTC.
Starting the installer: started 15:22 UTC. The installer must start by 15:32 UTC.
Writing the disk: started 15:27 UTC.
Writing the disk: no report from the server since 15:29 UTC. The install continues until 15:49 UTC.
Writing the disk: the server reports again.
First boot: started 15:37 UTC.
Installed: Debian 13, 15 Dec build (debian-13-20261215), at 2026-11-02 15:41 UTC.
No login: this Installation set no SSH keys.
```

- The five steps are Waiting for the site, Preparing the server, Starting the
  installer, Writing the disk and First boot. The CLI prints their names, never
  a staff step, a site or a server.
- Before the install is accepted it has no steps. The `Waiting:` line is the
  `Ready` condition's fixed sentence for the wait's reason, printed again
  whenever the reason changes. `wait` already prints each new reason's
  sentence, so this needs no list in the CLI. The `Under way` line goes with
  the reason it stood for.
- A step's own deadline, such as when the installer must start by, is printed
  with the step. The install's deadline is printed once, with the first step.
- A step in which the server is expected to report is stalled when neither a
  report nor the step's start is less than 10 minutes old. The CLI prints the
  stall once, and once more when the server reports again. A stall is only a
  sign: the install goes on until its result or its deadline, and the CLI's
  exit code does not change. A step that expects no reports never stalls.
- A step that reads `Stopping` gets one line, `Writing the disk: stopping.`,
  then the outcome follows as [when an install fails](#when-an-install-fails)
  describes.
- A step is printed when it starts, not when it ends. `Done` says only that the
  install moved on; it never means the disk was written.
- The CLI polls, so a step that starts and ends between two reads is printed
  late, and still in order.
- With `-o json` or `-o yaml`, stdout holds the Installation, with its steps as
  the API wrote them.
- An Installation from a service that reports no steps prints today's lines.

### Inspect history

```text
$ datumctl metal installations list --machine worker-01
NAME                  MACHINE    IMAGE      PHASE   DISK            CREATED (UTC)      COMPLETED (UTC)    CURRENT
worker-01-5d93ce20    worker-01  debian-12  Failed  Unchanged       2026-11-02 15:20   -
worker-01-a41f0b37    worker-01  debian-13  Ready   Installed       2026-11-02 15:19   2026-11-02 15:41   yes
worker-01-7c2e91d4    worker-01  debian-12  Ready   Installed       2026-11-02 13:40   2026-11-02 14:05
```

Rows are sorted by creation, newest first. A request that was refused or did
not run has no completion time, and shows `-`. CURRENT says `stale` when
another Installation of the Machine failed with the disk possibly changed, or
not reported, and either completed after the current one or has no completion
time. The Machine's record still names the current installation, but its OS
may be gone.

`describe` shows what was requested and what was installed, side by side:

```text
$ datumctl metal installations describe worker-01-a41f0b37
Installation:  worker-01-a41f0b37
Machine:       worker-01 (current installation)
Requested:     image debian-13
Installed:     debian-13-2-amd64, sha256:3f1c…9a07
Replaces:      worker-01-7c2e91d4
Phase:         Ready
Disk:          Installed
Created:       2026-11-02 15:19 UTC
Completed:     2026-11-02 15:41 UTC
Login:         none. This Installation set no SSH keys.
```

The installed image is the provider's name for the release. Once the API
accepts SSH keys, an Installation made with keys shows
`Login: ssh debian@203.0.113.10`. That address is the one the OS reported on
its first boot; the service does not update it later. For a stale current
installation, `describe` adds that the OS behind that login may be gone.

**Proposed:** the list and `describe` read an ended Installation's outcome and
the Machine's OS status:

```text
$ datumctl metal installations list --machine worker-01
NAME                MACHINE    IMAGE      RESULT                DISK          CREATED (UTC)     COMPLETED (UTC)   CURRENT
worker-01-5d93ce20  worker-01  debian-12  Install not accepted  Nothing sent  2026-11-02 15:20  2026-11-02 15:42
worker-01-a41f0b37  worker-01  debian-13  Installed             Disk written  2026-11-02 15:19  2026-11-02 15:41  yes
worker-01-7c2e91d4  worker-01  debian-12  Replaced              Disk written  2026-11-02 13:40  2026-11-02 14:05
```

- RESULT is the outcome's label: Installed, Install failed, Install not
  accepted, Install not confirmed, Install interrupted or Install cancelled.
  A replaced install reads `Replaced`. An unfinished one shows its phase. DISK
  is the outcome's disk effect: Nothing sent, Disk unchanged, May have changed
  or Disk written. An Installation with no outcome shows `-` in both.
- Every ended Installation has a completion time, a refused one included.
- CURRENT says `yes` on the installation the Machine's OS status names as
  current. The `stale` mark goes. While the Machine's OS is unknown no row
  says `yes`, and the list ends with `Machine worker-01: OS unknown.`
- `describe` adds the outcome and the kept steps:

```text
$ datumctl metal installations describe worker-01-a41f0b37
Installation:  worker-01-a41f0b37
Machine:       worker-01 (current installation)
Requested:     image debian-13
Installed:     debian-13-2-amd64, sha256:3f1c…9a07
Replaces:      worker-01-7c2e91d4
Result:        Installed
Disk:          Disk written
Created:       2026-11-02 15:19 UTC
Completed:     2026-11-02 15:41 UTC
Steps:         Waiting for the site     Done   0m 08s
               Preparing the server     Done   1m 52s
               Starting the installer   Done   5m 00s
               Writing the disk         Done  10m 00s
               First boot               Done   4m 40s
Login:         none. This Installation set no SSH keys.
```

An Installation that ended without success adds `Side:` and `Retry:` lines
from its outcome, and marks the step it stopped at with `stopped here`. The
steps stay on the Installation after it ends, so `describe` shows where any
earlier attempt stopped and how long each step took. A refused Installation
has no steps, so it never reads as started. A `Replaced` Installation names
the installation that replaced it and when, and shows no login, because the OS
it logged in to is gone. While the Machine's OS is unknown, `describe` of its
last successful installation says that the OS behind that login may be gone.

### When an install fails

Every failure report gives the service's reason and its sentence as written:
why the install failed, what is known about the disk, and what to do. The CLI
adds the disk outcome and, when trying again can help, the exact command:

| Disk | CLI adds | Command shown |
| --- | --- | --- |
| Nothing sent or unchanged | The disk was not written. | The same install or reinstall with a new `--name`, when the outcome says that a retry is safe and the Machine still runs what the request replaces. |
| May have changed or written | The disk may have been written, so the OS on it is unknown. Reinstall before using the Machine. | When the next request is a reinstall, `reinstall` replacing the current installation, or `install` with a new `--name` when there is none. |
| No outcome | Treated as may have changed. The service recorded no outcome, so it does not say whether trying again is safe. | None. |
| May have changed, and a later install finished since | The disk may have been written, but the later install has installed over it since. The Machine now runs the later install. | None. |

The CLI reads the outcome's retry safety and next request, and keeps no list
of reasons. It gives no command when a later install finished: it says which
installation the Machine now runs. When another install's result is unknown, it
shows the command that replaces what the Machine runs now. When a retry is not
safe, the next request decides what it shows:

- **Reinstall:** the command that replaces what the Machine runs now, read
  again. An overtaken install gets the guidance of
  [two reinstalls at once](#two-reinstalls-at-once).
- **Replace the workload:** `install` with `--replace-workload`, or a reinstall
  when the Machine has a current installation by now.
- **Any other:** the outcome's advice, such as `Choose another image.`, and no
  command.

An Installation that ended under a manager from before outcomes were recorded
has none. The CLI then shows its `Ready` condition and gives no command. The
current manager records the outcome once it sees that Installation.

The CLI never turns a failed or unknown result into success.

**Proposed:** the service writes one outcome on every ended Installation, and
the CLI prints it as written. It keeps no reasons of its own:

```text
Installation worker-01-7c2e91d4: Install failed. The server didn't start the installer.
Provider-side: you don't need to change anything.
The disk wasn't changed.
To try again, run:
  datumctl metal install worker-01 --image debian-12 --no-ssh-key --name worker-01-7c2e91d4-2 --project project-a
```

1. The result's label and the cause's sentence.
2. The side: `Provider-side: you don't need to change anything.` or
   `Needs you.`
3. The disk: `Nothing was sent.`, `The disk wasn't changed.`, `The disk may
   have changed.`, or `The disk was written.` for an install that wrote and
   then failed to confirm.
4. When retry is `Safe`, `To try again, run:` and the command. Otherwise the
   outcome's retry reason, then the command its next request names, where the
   CLI can build one:

| Next request | Command shown |
| --- | --- |
| Try again | The same install or reinstall under the next unused `--name`. |
| Reinstall | `reinstall` with `--replaces` set to the Machine's current installation as read now, or `install` under a new `--name` when there is none. |
| Choose an image | The same command with `--image IMAGE` and a new `--name`. |
| Fix the SSH keys | The same command with `--ssh-key KEY-FILE` and a new `--name`. |
| Replace the workload | `install` with `--replace-workload`. |
| Install without keys | The same command with `--no-ssh-key` and a new `--name`. |
| Use another machine, or contact support | A sentence. No command. |

Results read as follows:

- `Install not accepted` always means nothing was sent for this request.
- A failure that may have changed or written the disk leaves the Machine's
  OS unknown, and its next request is a reinstall. `Install not confirmed`
  and `Install interrupted` mean the result could not be checked, or the run
  stopped partway.
- `The disk wasn't changed.` appears only when the service has proof. A step
  reached proves nothing about the disk.
- The CLI still adds that a later install has written over this one, when the
  Machine's current installation finished after it, as the last row of the
  table above says.
- An Installation with no outcome prints its `Ready` condition and no command.

The next request was decided when the install ended. The service checks a new
request again when it is made, and that check wins: an image withdrawn since
refuses the retry then.

### Power around an install

Today `power on`, `off`, `restart` and `cycle` each open a short BMC session,
send one Redfish command and exit 3 when the session cannot show its effect.
`power status` opens an observing session and reads power and the boot
override from the server. None of them sets the Machine's power setting. After an install the Machine's
power reads `Unknown` until the next hourly read.

**Proposed:** power is a lasting setting on the Machine, and every reading
carries its time. An install powers the server on as it needs to, and Datum
returns the server to the setting when the install ends. A proven first boot
leaves power `On`.

```text
$ datumctl metal power status worker-01 --project project-a
Setting:  Off
Power:    On (read 1m ago)
Pending:  Powering off since 15:41 UTC. The server did not turn off in time. Datum tries again.
```

- The reading reads `On (read 2m ago)`. A reading older than 10 minutes keeps
  its value and age and is marked stale: `Off (read 3h ago, stale)`. `Unknown`
  means no reading counts, such as just after an operation that may have
  changed power. A stale reading is never shown as current.
- `Pending` appears while a current reading does not yet show the setting,
  with the time Datum first found it unmet and the condition's sentence.
- `power status` reads the Machine and opens no session.
- `install --wait` and `reinstall --wait` print the Machine's power on stderr
  after a successful install, in the same form.

The power commands change the setting and send nothing to the server:

| Command | Proposed |
| --- | --- |
| `power on MACHINE` | Sets power to On. |
| `power off MACHINE` | Sets power to Off, and warns that the OS gets no shutdown. |
| `power restart MACHINE` | Asks for a restart. Refused while power is set to Off: `Power is set to Off. Power on first.` |

With `--wait`, they wait until the Machine says the request is fulfilled, or
`--timeout` passes. They exit 0 when it is fulfilled, 1 when the server cannot
do it or the API refuses the update, and 3 on a timeout with the request still
pending. Without `--wait` they exit once the API accepts the update. `power
cycle` and the session flags of the power commands are removed. `boot pxe
--restart` and `boot disk --restart` keep their session, and are refused while
power is set to Off. `bmc --profile Power` keeps its raw session and prints a
notice when power is set, because Datum applies the setting again after it.

## Safety rules

- **Check before writing, and let the service decide.** The CLI's checks catch
  requests that would certainly fail. The service checks the same rules again,
  and its answer wins.
- **Find before creating.** Every write first looks up the request's name. A
  rerun, a lost answer, or two identical commands find one request. A new name
  is always the user's choice.
- **Confirm the destructive step.** When stdin and stderr are terminals, the
  CLI shows the plan and asks for the Machine's name. Otherwise `--yes` is
  required, or the command exits 2 and sends nothing. `--yes` skips only the
  prompt: every check still runs. It never says by itself that an OS or a
  workload may be replaced: `reinstall` also needs `--replaces` or `--name`,
  and `install` needs `--replace-workload` on a server that already runs, or may
  run, a workload Fleet did not install, or that has or may have an OS with no
  current installation named.
- **Never guess the predecessor.** `reinstall` sends the installation it
  showed or was given as the one it replaces. A conflict ends the command; it
  does not retry.
- **Refuse while an outcome is unknown.** A Machine with an unfinished
  Installation gets no new one until it finishes.
- **No cancel and no delete.** Neither exists, and Ctrl-C only stops the CLI.
- **Report lost answers as unknown.** When the create's answer is lost, the
  CLI exits 3, says that the request may exist, and prints its name and the
  exact command to rerun, with `--replaces` pinned for a reinstall. A timeout,
  a broken connection, or a server error counts as lost. A clear refusal, such
  as invalid input or no permission, exits 1. An answer that the name already
  exists sends the CLI back to the lookup. The CLI never repeats the write by
  itself.
- **Never drop SSH keys silently.** See [logging in](#logging-in).

## Output

- Tables and messages for people by default.
- With `-o json` or `-o yaml`, stdout is either empty or holds exactly one API
  object: the Installation that was created or found; with `--wait`, the last
  one read, also on a timeout; the Installation or image read; or the list.
  Plans, prompts, progress and guidance go to stderr.
- `describe` is for people only and refuses `-o json` and `-o yaml`;
  `get -o json` gives the object.
- Times are UTC. A missing fact shows as `-`, never as zero or success.
- **Proposed:** the CLI prints the API's customer sentences as written: the
  waiting reason, the cause, the retry reason and the power condition. It
  keeps its own words only for the step names, the result labels, the disk
  effects, the side and the OS states, which match the cloud portal's.
- **Proposed:** an age counts from the reading's time to the CLI's clock. A
  reading time ahead of that clock counts as current. A stale reading keeps its
  value and is marked `stale`; it never becomes `Unknown` with age.
- **Proposed:** no output names a site, a server, a serial number, a BMC or a
  staff step. With `-o json` the object is the API's, which carries none of
  them either.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | The request was created or already existed; or the Installation is ready (`wait`, `--wait`, or a rerun that found it ready). |
| 1 | A check refused the request before writing, the API refused it, the Installation failed, or it does not exist. |
| 2 | Invalid input, `--yes` missing without terminals, neither `--replaces` nor `--name` with `reinstall --yes`, or no SSH key decision. Nothing was sent. |
| 3 | The create's answer was lost, a wait ran out of time or lost its Installation, or the request was created other than as confirmed. The request may exist or may still finish. |
| 9 | The confirmation was declined or mistyped. Nothing was sent. |
| 10 to 13 | The project's Bare Metal access is not active, as for every other command. |
| 130 | Interrupted before the create was sent, with nothing sent, or while waiting, when anything already created continues. Interrupted while the create was in flight exits 3. |

Exit 1 covers both a refusal before writing and a failed Installation. With
`-o json`, stdout is empty for the first and holds the Installation for the
second.

130 is new for the plugin. The existing `power` and `boot` commands keep their
codes, and the plugin's exit code table gains the new rows. **Proposed:** the
power commands' codes become those of
[power around an install](#power-around-an-install), and `wait` exits 0 for
an Installation whose outcome is `Installed`, or that reads `Replaced`, and 1
for every other ended outcome.

## Dependencies

| Dependency | Effect until it lands |
| --- | --- |
| The installed OS reports its address | The login shows the user, and the address only when the service can confirm it. |
| Customer bootstrap data | Not offered by the CLI. The service refuses it. |
| The publisher keeps each project's copy of an image current when the provider withdraws or unpublishes it | The CLI may show an image as available that the service then refuses, with the disk unchanged. |
| A way to stop an install | No cancel command. Ctrl-C and timeouts do not stop an install. |
| Bare Metal published in the service catalog | Through datumctl, the commands work only where the provider publishes Bare Metal, as for the existing commands. |
| Install steps and waiting reasons on the Installation | `wait` prints phase changes and the service's sentence, as today. |
| One outcome on each ended Installation | Recorded. The CLI reads its disk effect, retry safety and next request, and does not print its label, side or steps yet. |
| The Machine's OS status and the `Replaced` phase | The CLI works out the current installation and the `stale` mark from the Machine's Installations. |
| The Machine's drive summary | The plan names no drive and shows no drive health. |
| The Machine's power reading time and lasting setting | Power commands keep their one-shot sessions. |
| Image labels and build dates | Plans and lists show the image name only. |
| The installer reports every minute in the steps that can stall | A virtual media install never reads stalled while it writes the disk. |

## Decisions and open questions

Decided in this design:

- Install commands return once the request exists, like `access request`, and
  wait with `--wait`.
- A retry after a failure takes a new name, which the guidance prints.
- An image that takes no SSH keys needs no key decision.
- No `machines` command; `installations list --machine` answers what install
  needs.

Decided on 2026-12-28:

- A failed Installation, a refusal before writing, and an install that is not
  confirmed or interrupted all exit 1. Scripts read the result from
  `--output json`.
- A stall is printed only; `wait` does not exit on it.
- A pending Installation the service cannot run yet blocks new installs on
  its Machine. The customer deletes it to install again; the CLI adds no rule.
- The Machine reports the boot override in its status, so `power status`
  shows it without a session. See the
  [machine lifecycle](../machine-lifecycle/README.md#implementation-decisions).
- The plan names the boot disk and any drive with a failing reading, as the
  portal does.

Left for later: shell completion for Machine, image and Installation names.

## Implementation history

- 2026-12-28: Added the proposed install steps and waiting reasons, the
  install outcome with cause, disk effect, retry and next command, the
  Machine's OS status and the `Replaced` phase, drive output and power around
  an install.
