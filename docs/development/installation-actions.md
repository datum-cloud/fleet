# Installation actions without another provisioning control plane

Fleet owns permission to provision and the evidence needed to finish. Installation
mechanics belong behind a small execution boundary so they can use upstream
implementations without adopting Tinkerbell's inventory, metadata service,
workflow engine, or DHCP/BMC control plane.

This is the division of responsibility for the Go runtime installation checkpoint.
It does **not** claim that a Tinkerbell action is integrated. Source audit rejected
the initially proposed unmodified `archive2disk` substitution. The current backend
continues using Debian-provided utilities. HookOS is a separate feasibility
investigation, not a dependency or an activation decision.

## Ownership and execution

| Responsibility | Owner |
| --- | --- |
| Allocation, source approval, custody, fence and admitted intent | Fleet control plane |
| Private bootstrap, authenticated download, complete artifact digest and archive validation | Fleet guest agent |
| Exact disk resolution, inactivity/size observations, late revalidation | Fleet guest agent |
| Fixed GPT/filesystem creation, archive extraction, bootloader installation | Selected installation backend |
| Mount lifecycle, network/proof-key configuration, host-key generation | Fleet guest agent |
| Flush/unmount, durable enrollment, shutdown, separate installed-disk proof | Fleet guest agent and independent verifier |

`guestinstall.InstallationActions` has three stages: `PrepareDisk`, `ExtractRootFS`,
and `InstallBootloader`. Fleet passes an exact resolved disk layout, a downloaded
artifact path and controlled mount root, or the admitted firmware mode. It does
not pass the bootstrap bearer, CA, enrollment client, custody object or management
credentials. There are no arbitrary action names, container images, shell strings,
metadata URLs or environment-driven backend choices in this interface.

The guest composition explicitly selects `debianActions`; an absent backend is
refused before disk effects. Fleet verifies the artifact and NICs, refetches the
admitted document, and repeats disk checks before `PrepareDisk`. Backend errors
and cancellation end the attempt, trigger best-effort unmounting where needed,
and never select another backend or automatically retry destructive work.
Nonrecursive work-directory cleanup remains unchanged.

Backend success does not authorize enrollment or prove disk boot. Fleet still
configures target state, checks sync/unmount/disk flush, requires durable
enrollment acknowledgment, and separately checks a fresh authenticated proof
after disk-only boot. Existing qualification limits remain unchanged.

This is a code responsibility boundary, **not a sandbox**. The backend executes
with installation privileges and can access target files. Replacements must be
trusted, pinned and reviewed. Withholding credentials as arguments does not prove
they are inaccessible to privileged code. Command cancellation is not general
descendant containment; disk checks are not an atomic lock against other writers
or hotplug.

## Current upstream reuse

The backend invokes distribution tools rather than implementing their algorithms:
util-linux `sfdisk`, systemd `udevadm`, dosfstools `mkfs.vfat`, e2fsprogs `mkfs.ext4`,
GNU tar with `--numeric-owner -xzpf`, initramfs-tools and GRUB. The refactor preserves
their arguments and order for supported inputs. Mismatched disk/partition paths
and unsupported firmware are refused. The rootfs archive guards remain unchanged.
The experimental v3 proof contract explicitly no longer promises full-tree
readback or runtime network correctness.

The installer recipe packages these tools; exported `packages.tsv` records their
versions. A digest-pinned base is not reproducible package installation: apt
versions are not locked by this change. Qualify and pin resulting installer
artifacts, not a moving recipe.

## Pinned Tinkerbell audit

Audited revision:
[`ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d`](https://github.com/tinkerbell/actions/tree/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d).
These findings concern that source, not all future releases. The repository is
Apache-2.0 licensed; revision-tagged actions have no backward-compatibility promise.

- [`archive.Write`](https://github.com/tinkerbell/actions/blob/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/archive2disk/archive/archive.go)
  accepts a URL, creates its own HTTP client and background context, and cannot
  accept Fleet's verified local artifact, caller context, authorization headers or
  private CA through its API. Extraction helpers are private.
- Its [extractor](https://github.com/tinkerbell/actions/blob/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/archive2disk/archive/utils.go)
  verifies the checksum after writing. Gzip input hashes decompressed tar rather
  than Fleet's compressed artifact. It does not restore numeric UID/GID, timestamps
  or extended attributes, lacks explicit traversal/parent-symlink containment
  checks, and warns rather than refuses unsupported entries. The
  [CLI](https://github.com/tinkerbell/actions/blob/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/archive2disk/main.go)
  mounts a fixed directory without an unmount path.
- [`image2disk`](https://github.com/tinkerbell/actions/blob/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/image2disk/image/image.go)
  streams raw images, not rootfs archives; its integrity and error semantics need
  a separate image contract and review.
- [`grub2disk`](https://github.com/tinkerbell/actions/blob/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/grub2disk/grub/grub.go)
  uses shell interpolation, background contexts, bind mounts and process-wide
  chroot without complete mount cleanup. It is not selected.
- [`rootio`](https://github.com/tinkerbell/actions/tree/ae3e51dfb3c1dd54c143e6d2fe48c248ae86e78d/rootio)
  exposes broader metadata-driven disk operations. Its target selection and error
  behavior need review; a lower-level dependency can be evaluated separately.

Do not add an unused import, disable upstream checksums, hide these differences
behind a loopback HTTP bridge, or label GNU tar as a Tinkerbell action. A maintained
upstream change or clearly identified fork must be compared against continuing
to use GNU tar. Reuse should remove maintenance responsibility, not merely add a
dependency. No Tinkerbell source was copied or forked in this checkpoint.

## Acceptance for a replacement

1. Review source, license, dependencies and pinned executable/image digest. No
   dynamic fetch or `latest` selection during installation.
2. Use only Fleet's exact disk/layout. Verify complete artifact integrity and
   archive safety before writes; do not discover or substitute targets.
3. Preserve required rootfs ownership/modes/links. Test traversal, symlink,
   malformed/truncated archive and metadata behavior.
4. Bound cancellation and retain uncertain partial effects/cleanup. Never infer
   enrollment or success from exit status; never fall back on a failed action.
5. Rebuild and qualify disposable PXE installation, independent disk-only boot
   and fresh runtime proof with the new artifact digests.
6. Obtain independent adversarial integration review. Physical authority and
   approved-disk gates remain separate and closed until qualified.

Current tests cover exact action arguments, layout refusal, failure/cancellation
propagation, and no action invocation after failed Fleet preflight, using injected
executors only. No fresh image, VM, staging or hardware acceptance is implied.

See [retained v2 integration](runtime-handoff-v2.md),
[guest installation](../../internal/guestinstall/README.md), and
[artifact-specific evidence](../../hack/runtime-install-delivery/acceptance-vm/VALIDATION.md).
