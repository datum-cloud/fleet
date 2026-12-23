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
- [Blocking dependency: logging in](#blocking-dependency-logging-in)
- [Commands](#commands)
- [Journeys](#journeys)
- [Safety rules](#safety-rules)
- [Output](#output)
- [Exit codes](#exit-codes)
- [Dependencies](#dependencies)
- [Open questions](#open-questions)

## Summary

`datumctl metal` gains commands to choose an OS image, install it on a Machine,
replace it with another, and follow the result. Each install is a durable
Installation request that the service carries out on its own schedule. The CLI
creates that request, shows what it will replace and erase before it writes
anything, and reports what the service later says happened. It never claims an
OS is installed until the service says so.

## Status

Provisional. Everything below is proposed behavior. The service side already
exists: images published to a project, the Installation request with an
expected predecessor, reinstall, and the result with what happened to the disk.
What the plugin implements and has tested is listed in the
[implementation status](../../development/README.md). This section will say
which commands have shipped once they do.

## Why a separate document

The [Bare Metal CLI experience](../metal-cli/README.md) proposes the whole
plugin, from choosing an offering to releasing a machine, before most of its
APIs existed. Its install sections assume no image catalog and offer bootstrap
Secrets, and neither holds now. This document replaces those sections with the
design for the part being built, against the API as it is. The broader
document keeps the rest of the plugin.

## Goals and non-goals

Goals:

- Find an image a project may install, and see why it cannot use one.
- Install an OS on a Machine that has none, and replace the OS on one that has.
- Make running the same command twice safe: it finds the first request.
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

## Blocking dependency: logging in

An installed OS is only useful if someone can log in to it. The service can
put SSH public keys on the OS for the image's login user, but the public API
does not accept them yet, on purpose: a service component that did not know
about keys would ignore them, erase the disk, and install an OS nobody can log
in to. The API gains the keys only once every component reads them. Customer
bootstrap data is refused for the same reason.

**Until the API accepts SSH keys, every install produces an OS that nobody can
log in to. That blocks customer use.** The commands are still useful to test
the install path, and they are ready for the day the API accepts keys.

The CLI handles this as follows:

- `install` and `reinstall` require a decision: one or more `--ssh-key FILE`,
  or `--no-ssh-key`. With neither, they exit 2 and send nothing. Nobody erases
  a disk for an OS they cannot reach without saying so.
- `--ssh-key` is designed and visible now. The CLI checks each key locally
  first: it must be an OpenSSH public key of a type the service accepts, at
  most five in all. A file that holds a private key is refused, and the CLI
  never prints a key file's contents.
- The CLI sends the keys with the API's strict field checking, so an API that
  does not know the field refuses the whole request instead of dropping the
  keys. Today that refusal is what happens: the command exits 1, says that this
  Bare Metal API does not accept SSH keys yet, and nothing is created. When the
  API gains the field, the same command works, with no new CLI release.
- `--no-ssh-key` says plainly in the plan that nobody will be able to log in.
- An image without a login user takes no keys. `--ssh-key` with such an image
  is refused before anything is written.

Why this choice: hiding the flag until the API is ready would need a second
CLI release and leave scripts unwritten. Sending the keys without strict
checking risks the very failure the API is protecting against. Strict checking
asks the API itself, at the moment of the write, so the answer cannot go stale.
If the service ever answered without enforcing strict checking, the CLI would
see that the created request lacks the keys and say so, and the result would be
no worse than `--no-ssh-key`.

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
existing commands, checks that the project has Bare Metal without ever
requesting it, and accepts `--kubeconfig` and `--context` to use a kubeconfig
instead of datumctl's project. No `machines` command is added: the plan and the
Installation views show what install needs to know about the Machine, and
`datumctl get machines` lists them.

Flags of `install` and `reinstall`:

| Flag | Meaning |
| --- | --- |
| `--image IMAGE` | Required. The image to install. |
| `--ssh-key FILE` | An OpenSSH public key file, repeatable. See [logging in](#blocking-dependency-logging-in). |
| `--no-ssh-key` | Install with no SSH keys. Nobody will be able to log in. |
| `--name NAME` | The Installation's name. By default the CLI derives one. |
| `--expected NAME` | `reinstall` only: the Installation the Machine runs now. Required with `--yes`. |
| `--yes` | Skip the confirmation prompt. Required when there is no terminal. |
| `--wait` | After the request is created, wait for it to finish. |
| `--timeout DURATION` | How long `--wait` waits. Default 30 minutes. |

`installations list` takes `--machine MACHINE`. `installations wait` takes
`--timeout`.

## Journeys

All names and addresses below are synthetic.

### Choose an image

```text
$ datumctl metal images list --project project-a
NAME          FAMILY   VERSION  ARCH   FIRMWARE   LOGIN   AVAILABLE
debian-12     debian   12.8     amd64  UEFI       debian  Yes
debian-11     debian   11.11    amd64  UEFI,BIOS  debian  Withdrawn
talos-1-9     talos    1.9.2    amd64  UEFI       -       Yes
```

A withdrawn image stays in the list, marked, because existing Installations
still name it. It cannot be used for a new install. An image the provider has
not finished publishing shows `Unknown` and cannot be used either.
`images get` shows the same facts for one image, with the published digest.

### Install the first OS

```text
$ datumctl metal install worker-01 --image debian-12 --ssh-key ~/.ssh/id_ed25519.pub
Install an OS on Machine worker-01
  Project:       project-a
  Namespace:     default
  Machine:       worker-01, no OS installed
  Image:         debian-12 (debian 12.8, amd64, UEFI)
  Installation:  worker-01-7c2e91d4
  Login:         1 SSH key, for user debian
The install writes the Machine's install disk. Anything on it is lost.
Type the Machine name to continue: worker-01
Installation worker-01-7c2e91d4 created. The service installs it next.
Follow it with: datumctl metal installations wait worker-01-7c2e91d4
```

The plan and the prompt go to stderr. The result line goes to stdout.
"Created" means the service has the request, not that anything is installed.

Before it writes, `install` checks, and refuses with exit 1 when one fails:

- The Machine exists and is not being deleted.
- The Machine has no current installation, and none of its Installations has
  succeeded. Otherwise it points to `reinstall`.
- None of the Machine's Installations is still pending or installing, because
  its outcome is not known yet. It names that Installation and the `wait`
  command.
- The image is published to the project and available, and takes SSH keys if
  any were given.

These checks avoid requests that are sure to fail. They are not the authority:
the service checks again when it runs the request, and refuses one that is no
longer valid without touching the disk.

The derived name comes from the Machine, the image and what the install
replaces, so it is the same every time for the same request. A Machine deleted
and created again under the same name gets different names.

### Run it again

Running the same command again finds the request by its name and writes
nothing:

| What the CLI finds | What it does |
| --- | --- |
| No Installation of that name | Checks, asks, and creates it. |
| One with the same request, pending or installing | Says it already exists. Exits 0, or waits with `--wait`. |
| One with the same request, finished | Reports its result: exit 0 if it succeeded, exit 1 with the failure guidance if it failed. |
| One with a different request | Refuses with exit 1. Nothing is changed. |

A failed request is never retried under the same name. To try again, the user
passes a new `--name`, and the failure guidance shows the command.

### Replace the OS

```text
$ datumctl metal reinstall worker-01 --image debian-12 --no-ssh-key
Reinstall Machine worker-01
  Project:       project-a
  Namespace:     default
  Current:       worker-01-7c2e91d4, debian-12, installed 2026-11-02 14:05 UTC
  Image:         debian-12 (debian 12.8, amd64, UEFI)
  Installation:  worker-01-a41f0b37, replaces worker-01-7c2e91d4
  Login:         none. Nobody will be able to log in to this OS.
The reinstall erases the Machine's install disk, including the current OS and
its data.
Type the Machine name to continue: worker-01
Installation worker-01-a41f0b37 created. The service installs it next.
```

At a terminal, `reinstall` takes the Machine's current installation as the one
to replace and shows it before asking. A script passes `--expected` with the
name it believes is current, and must, with `--yes`. If the Machine's current
installation is not the one given, the CLI refuses with exit 1 and names the
current one. It never substitutes a newer one on its own.

Before it writes, `reinstall` checks, and refuses with exit 1 when one fails:

- The Machine exists, is not being deleted, and has a current installation.
  Otherwise it points to `install`.
- That current installation is the one `--expected` names, when given.
- None of the Machine's Installations is still pending or installing.
- The image is available and takes SSH keys if any were given.

When the Machine's most recent install failed after it may have written the
disk, the plan says so: the Machine may not be running the current OS any
more. A reinstall is the right next step in that case, and it is allowed.

### Two reinstalls at once

Two people can each see `worker-01-7c2e91d4` as current and each request a
reinstall. The service runs one. The other ends as failed, with the disk
unchanged, because another install replaced the OS first. With `--wait`, the
second command exits 1:

```text
Installation worker-01-5d93ce20 did not run: another installation finished on
this Machine first. The disk was not written.
The Machine now runs worker-01-a41f0b37. To replace it, run:
  datumctl metal reinstall worker-01 --image debian-12 --expected worker-01-a41f0b37
```

The CLI never retries against the newer installation itself. That is a new
decision, which the person or script makes. A request that names another
predecessor derives another name, so no `--name` is needed.

If both asked for the same image, both derive the same name, so the second
finds the first request and creates nothing.

### Follow progress

```text
$ datumctl metal installations wait worker-01-a41f0b37 --timeout 30m
Waiting for Installation worker-01-a41f0b37 (Ctrl-C stops waiting; the install continues)
Installing: the server is installing the image.
Ready: installed debian-12, sha256:3f1c…9a07, at 2026-11-02 15:41 UTC.
No login: this Installation set no SSH keys.
```

`wait` reads the Installation until it finishes, and reports each change of
phase on stderr. It exits 0 when the Installation is ready, 1 when it failed, 3
when the time runs out, and 130 when interrupted. Neither a timeout nor Ctrl-C
stops the install, and the message says so. `install --wait` and
`reinstall --wait` behave the same once the request is created.

### Inspect history

```text
$ datumctl metal installations list --machine worker-01
NAME                  MACHINE    IMAGE      PHASE   DISK            COMPLETED          CURRENT
worker-01-a41f0b37    worker-01  debian-12  Ready   Installed       2026-11-02 15:41   *
worker-01-5d93ce20    worker-01  debian-12  Failed  Unchanged       2026-11-02 15:43
worker-01-7c2e91d4    worker-01  debian-12  Ready   Installed       2026-11-02 14:05
```

`describe` shows what was requested and what was installed, side by side:

```text
$ datumctl metal installations describe worker-01-a41f0b37
Installation:  worker-01-a41f0b37
Machine:       worker-01 (current installation)
Requested:     image debian-12
Installed:     debian-12, sha256:3f1c…9a07
Replaces:      worker-01-7c2e91d4
Phase:         Ready
Disk:          Installed
Completed:     2026-11-02 15:41 UTC
Login:         ssh debian@203.0.113.10
```

The login line appears only when the service reports one, which needs SSH
keys. Its address is the one the OS reported on its first boot; the service
does not update it later. Without one, `describe` says that nobody can log in
with SSH.

### When an install fails

Every failure report says what the service knows about the disk:

| Disk | Message | Next step |
| --- | --- | --- |
| Unchanged | The disk was not written. | Run the install again under a new name. |
| May have changed | The disk may have been written, so the OS on it is unknown. Reinstall before using the Machine. | `reinstall` with the current installation, or `install` again when there is none. |
| Installed | Only on success. | None. |

The guidance shows the exact next command. It adds the service's own sentence
on why the install failed, which never names provider internals. The CLI never
turns a failed or unknown result into success.

## Safety rules

- **Check before writing, and let the service decide.** The CLI's checks catch
  requests that would certainly fail. The service checks the same rules again,
  and its answer wins.
- **One request, one name.** A stable name means a rerun, a lost response or
  two identical commands find one request. A new name is always the user's
  choice.
- **Confirm the destructive step.** At a terminal, the CLI shows the plan and
  asks for the Machine's name. Without a terminal, `--yes` is required, or the
  command exits 2 and sends nothing. `--yes` skips only the prompt: every check
  still runs.
- **Never guess the predecessor.** `reinstall` names the installation it
  replaces. A conflict ends the command; it does not retry.
- **Refuse while the outcome is unknown.** A Machine with an unfinished
  Installation gets no new one until it finishes.
- **No cancel and no delete.** Neither exists, and Ctrl-C only stops the CLI.
- **Lost responses are reported as such.** If the API's answer to the create is
  lost, the CLI exits 3 and says that the request may exist. Rerunning the same
  command, or `installations get NAME`, finds out. The CLI does not retry the
  write by itself.
- **Withdrawn images are not offered.** The CLI refuses them before writing,
  and the service refuses one withdrawn after the check without writing the
  disk.

## Output

- Tables and messages for people by default.
- With `-o json` or `-o yaml`, stdout holds only the API object: the
  Installation that was created or found, or with `--wait` as it ended; the
  Installation or image read; or the list. Plans, prompts, progress and
  guidance go to stderr, so a script can parse stdout at every exit code.
- `describe` is for people only and refuses `-o`; `get -o json` gives the
  object.
- Times are UTC. A missing fact shows as `-`, never as zero or success.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | The request was created or already existed; or the Installation is ready (`wait`, `--wait`, or a rerun that found it ready). |
| 1 | A check refused the request before writing, the API refused it, or the Installation failed. |
| 2 | Invalid input, `--yes` missing without a terminal, `--expected` missing with `--yes`, or no SSH key decision. Nothing was sent. |
| 3 | The create's answer was lost, or a wait ran out of time. The request may exist or may still finish. |
| 9 | The confirmation was declined or mistyped. Nothing was sent. |
| 10 to 13 | The project's Bare Metal access is not active, as for every other command. |
| 130 | Interrupted. Anything already created continues. |

## Dependencies

| Dependency | Effect until it lands |
| --- | --- |
| The API accepts SSH keys on an Installation | Every install produces an OS nobody can log in to. Blocks customer use. |
| Customer bootstrap data | Not offered by the CLI. The service refuses it. |
| A way to stop an install | No cancel command. Ctrl-C and timeouts do not stop an install. |
| Bare Metal published in the service catalog | Through datumctl, the commands work only where the provider publishes Bare Metal, as for the existing commands. |

## Open questions

- Should `install` and `reinstall` wait by default at a terminal? This design
  returns once the request exists, like the rest of the plugin, and offers
  `--wait`.
- A pending Installation the service cannot run yet, such as one waiting for an
  authorization check, blocks new installs on its Machine until it finishes.
  Should the provider be able to end such a request?
