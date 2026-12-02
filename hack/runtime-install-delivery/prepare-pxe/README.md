# Offline public PXE bundle preparation

This Go CLI implements the [explicit public-manifest derivation contract](../../../docs/development/runtime-handoff-v2.md#explicit-public-manifest-derivation).
It prepares local artifacts only: it does not approve, publish, admit, activate,
install, configure a server, or contact a network service.

From the repository root, using the repository's Go toolchain and dependencies:

```sh
go run ./hack/runtime-install-delivery/prepare-pxe \
  --source /operator/full-export \
  --full-manifest-sha256 "$PINNED_FULL_EXPORT_SHA256" \
  --output /operator/new-public-bundle > /operator/bundle-provenance.json
```

The pin is mandatory: exactly 64 lowercase hexadecimal characters, without a
`sha256:` prefix. Obtain it independently through the operator's build provenance
and approval process; computing a digest from untrusted inputs does not approve
them. The tool itself establishes neither source approval nor firmware trust.
Use a provenance destination outside the output directory, and retain the full
export and its original manifest separately.

The input `SHA256SUMS` must contain exactly these five entries, in order:
`fleet-installer-go-amd64.iso`, `vmlinuz`, `initrd`, `filesystem.squashfs`,
`packages.tsv`. Each line has a lowercase SHA-256, two ASCII spaces, the fixed
filename, and LF. Additional entries, duplicates, reordered entries, alternate
paths, CRLF, and missing final LF are rejected even with a matching pin.
Other source-directory files are ignored and never copied.

All five artifacts are verified before output creation. Only `vmlinuz`, `initrd`,
and `filesystem.squashfs` are copied, using their verified open descriptors; the
copy stream and reopened position in each output descriptor are hashed again.
The final `SHA256SUMS` contains only their three canonical lines, in that order.
A successful output directory contains exactly those four files, with no ISO,
package inventory, provenance, credentials, or bootstrap document added by the
tool. Binary contents are not scanned for embedded secrets: operator review of
the source as safe for public distribution remains required.

Bounds match `RuntimePXEServerV2`: manifest 4 KiB, kernel 128 MiB, initrd 512 MiB,
SquashFS 8 GiB. Additional preparation-only limits are ISO 16 GiB and inventory
16 MiB. Every input must be a nonempty regular file, opened with final-component
symlink refusal and nonblocking mode. Reads are streaming and limited to the
applicable maximum plus one byte; no whole artifact is loaded into memory.

## Filesystem and completion contract

- Source, its ancestors, and output parent must be operator-controlled and stable
  throughout the command. Source contents must remain immutable. This is not a
  defense against an adversary concurrently replacing parent directories or
  changing mounts. Ancestor symlinks are resolved, not prohibited; final source
  directory and input-file symlinks are refused.
- The output parent must already exist. Output must not exist, including as a
  dangling symlink, and must be outside the resolved source tree. Alias paths
  through ancestor symlinks are checked. Bind-mount aliases are outside this
  operator-controlled filesystem contract.
- A new directory is reserved with exclusive `mkdir`; artifact files are created
  exclusively. Files are synced before completion. The manifest is staged as
  `.SHA256SUMS.pending` and renamed to `SHA256SUMS` only after all verification
  and successful provenance output. Existing directories are never reused.
- Treat **exit status zero plus the final manifest** as completion. Stdout is
  emitted before the final rename, so provenance alone is not completion proof.
  On failure a newly created output can remain partial, but has no completed
  `SHA256SUMS`. The tool never recursively deletes or cleans up paths. Inspect a
  failed directory manually and choose a fresh destination for retry. Existing
  output, including any existing manifest, is left untouched on refusal.
- Directory entries are not fsynced; this is not a crash-durable transaction or
  automatic crash recovery protocol. After a crash, independently verify the
  entire output before use. Keep a prepared bundle immutable while serving.

## Separate identities and integration

Stdout is one JSON object with `fullExportSHA256` and `publicManifestSHA256`,
both bare lowercase hex hashes of the exact respective manifest bytes. They are
different identities; the original digest is never substituted for the derived
digest. Retain this mapping alongside build provenance outside the public tree.

After separate review and approval, the derived public manifest digest is the
one to pin in `DeviceInstallation.spec.image.digest` (using its required digest
format), with the approved name in `spec.image.name`; configure
`RuntimePXEServerV2.Image` as that same `name@sha256:<publicManifestSHA256>`.
The installed OS rootfs digest in `runtimeV2.config.imageDigest` remains separate.
Never rewrite an admitted operation to use this output. Source approval,
production route registration, private bootstrap, publication, and installation
activation are not supplied here. See the [Go export instructions](../GO.md) and
[runtime handoff boundary](../../../docs/development/runtime-handoff-v2.md).

## Synthetic validation

```sh
go test ./hack/runtime-install-delivery/prepare-pxe -count=1
go test -race ./hack/runtime-install-delivery/prepare-pxe -count=1
go vet ./hack/runtime-install-delivery/prepare-pxe
```

Tests use tiny temporary synthetic files (including FIFO and symlink refusal).
They do not build images, boot guests, publish content, or qualify hardware.
