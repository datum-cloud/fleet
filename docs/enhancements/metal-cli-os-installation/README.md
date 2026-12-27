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

## Summary

`datumctl metal` gains commands to choose an OS image, install it on a Machine,
replace it with another, and follow the result. Each install is a durable
Installation request that the service carries out on its own schedule. The CLI
creates that request, shows what it will replace and erase before it writes
anything, and reports what the service later says happened. It never claims an
OS is installed until the service says so.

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
- Work the same at a terminal and in scripts.

Non-goals:

- Creating, deleting or powering Machines.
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
| `--replace-workload` | `install` only: say in the request that it may erase the workload the server already runs, which Fleet did not install. `--yes` needs this on such a server, or while Fleet cannot tell. |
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
  workload that Fleet did not install, or `--replace-workload` is given.
- The image is published to the project and not marked withdrawn, and takes
  SSH keys if any were given.

The Machine's Installations are those the service recorded for this Machine,
plus any it has not yet matched to a Machine. Installations made for an
earlier Machine of the same name do not count.

When an earlier install on the Machine failed after it may have written the
disk, the plan adds that the disk may hold an OS from that failed install.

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
Installation worker-01-5d93ce20 failed (PredecessorMismatch). Another
installation finished on this Machine after this one was asked for, or at about
the same time, so this one did not run. …
The disk was not written.
The Machine now runs worker-01-a41f0b37. To replace it, run:
  datumctl metal reinstall worker-01 --image debian-12 --no-ssh-key --replaces worker-01-a41f0b37 --project project-a
```

If the first one failed without writing the disk, the second runs. If the
first one ended and the service cannot rule out that it wrote the disk, the
second does not run either, and the message says that the Machine's OS is
unknown and should be reinstalled. The CLI builds this message from the
service's reason and a fresh read of the Machine.

The CLI never retries against the newer installation itself. That is a new
decision, which the person or script makes. A request that replaces another
installation derives another name, so no `--name` is needed.

If both asked for the same image, both derive the same name, so the second
finds the first request and creates nothing.

### Follow progress

```text
$ datumctl metal installations wait worker-01-a41f0b37 --timeout 30m
Waiting for Installation worker-01-a41f0b37. Ctrl-C stops waiting; the install continues.
Pending: The installation is waiting for the server.
Under way: The installation was accepted. Progress is not shown; it may already be running.
Ready: installed debian-13-2-amd64, sha256:3f1c…9a07, at 2026-11-02 15:41 UTC.
No login: this Installation set no SSH keys.
```

`wait` reads the Installation until it finishes. On stderr it reports each
change of phase or reason with the service's own sentence, so an Installation
that stays pending says what it waits for. The result, the `Ready` and login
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

### When an install fails

Every failure report gives the service's reason and its sentence as written:
why the install failed, what is known about the disk, and what to do. The CLI
adds the disk outcome and, when trying again can help, the exact command:

| Disk | CLI adds | Command shown |
| --- | --- | --- |
| Unchanged | The disk was not written. | The same install or reinstall with a new `--name`, unless the reason means a retry cannot help. |
| May have changed | The disk may have been written, so the OS on it is unknown. Reinstall before using the Machine. | `reinstall` replacing the current installation, or `install` with a new `--name` when there is none. |
| Not reported | Treated as may have changed. | As above. |
| May have changed, and a later install finished since | The disk may have been written, but the later install has installed over it since. | `reinstall` replacing the current installation. |

A retry cannot help when the image is withdrawn or does not fit the server, a
key was refused, the Machine is missing, is being deleted, no longer has this
server or is another Machine of the same name, or the Machine's allocation or
Installation conflicts with another. Then the CLI shows the service's sentence and no command. When the
request did not run because another installation got there first, the CLI
shows the guidance of [two reinstalls at once](#two-reinstalls-at-once), with
the Machine's current installation read again.
The CLI never turns a failed or unknown result into success.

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
  run, a workload Fleet did not install.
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
codes, and the plugin's exit code table gains the new rows.

## Dependencies

| Dependency | Effect until it lands |
| --- | --- |
| The installed OS reports its address | The login shows the user, and the address only when the service can confirm it. |
| Customer bootstrap data | Not offered by the CLI. The service refuses it. |
| The publisher keeps each project's copy of an image current when the provider withdraws or unpublishes it | The CLI may show an image as available that the service then refuses, with the disk unchanged. |
| A way to stop an install | No cancel command. Ctrl-C and timeouts do not stop an install. |
| Bare Metal published in the service catalog | Through datumctl, the commands work only where the provider publishes Bare Metal, as for the existing commands. |

## Decisions and open questions

Decided in this design:

- Install commands return once the request exists, like `access request`, and
  wait with `--wait`.
- A retry after a failure takes a new name, which the guidance prints.
- An image that takes no SSH keys needs no key decision.
- No `machines` command; `installations list --machine` answers what install
  needs.

Open:

- Should a failed Installation get its own exit code, apart from a refusal
  before writing? This design keeps both at 1.
- A pending Installation the service cannot run yet, such as one waiting for an
  image's publication, blocks new installs on its Machine until it finishes.
  Should the CLI allow a new one when the pending one has not been admitted, or
  should the provider be able to end it?
- Machine, image and Installation names do not complete in the shell yet.
