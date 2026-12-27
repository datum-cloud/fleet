# HTTPS boot endpoint: install windows

[HTTPS install contract](../../docs/development/https-install-contract.md)

Status: implemented, unwired. Nothing opens a window until the site worker
slice lands.

The endpoint serves the HTTPS boot diagnostic, and when it holds an
installer, install windows. The site worker opens a window for one operation. The
endpoint then serves one server, at the source address that fetched the
window's secret-bearing loader URL, its install script,
the installer and a config. It takes back the installer's status
and the installed OS's first-boot report, and the worker reads both. The
frozen types and routes are in `install_contract.go`; this page records how
the endpoint behaves around them.

## Starting

| Flag | Variable | Default | Meaning |
|---|---|---|---|
| `-installer-dir` | `FLEET_BOOT_INSTALLER_DIR` | `/boot/installer` | Holds `vmlinuz`, `installer.cpio.gz` and `SHA256SUMS` |
| `-installer-digest` | `FLEET_BOOT_INSTALLER_DIGEST` | empty | Optional assertion: `sha256:` and the SHA-256 of `SHA256SUMS`. The endpoint derives the digest from the file and refuses to start when this names another |
| `-previous-dir` | `FLEET_BOOT_PREVIOUS_DIR` | `/boot/previous` | Holds the loaders, installers and burn-in images of earlier builds, each under the digest a window names it by: `loader/<hex>/ipxe.efi`, `installer/<hex>/` and `burnin/<hex>/` |
| `-max-windows` | `FLEET_BOOT_MAX_WINDOWS` | 4 | Windows open at once, 1 to 64 |
| `-image-buckets` | `FLEET_BOOT_IMAGE_BUCKETS` | empty | Cloud Storage buckets the endpoint reads private OS images from. A window whose image is `gs://` in another bucket is refused. See [private OS images](../../docs/development/https-install-contract.md#private-os-images) |

Each variable is its flag's default: empty or unset changes nothing, and a
flag on the command line wins.

Installs are off when the default `-installer-dir` is absent, or when the
flag is empty. Otherwise the endpoint refuses to start unless:

- `SHA256SUMS` has the asserted digest, when one is asserted;
- it lists exactly `vmlinuz` and `installer.cpio.gz`, in either order, in
  `sha256sum` format;
- each file is a regular file that hashes to its listed value;
- `vmlinuz` is at most 64 MiB and `installer.cpio.gz` at most 512 MiB.

The same checks run for every image under `-previous-dir`, and each must
also have the digest it is filed under, as each earlier loader must. The
endpoint refuses to start on any mismatch. None are held when the default
directory is absent, or when the flag is empty. A window names its loader
and its image by digest. Its kernel, initrd and config are served from
exactly that image, the build's own or an earlier build's, and a process
that does not hold it answers 503 and closes the connection. Its loader
address always answers: with the loader it names when the process holds
it, and otherwise with the process's own, when the process was built for
the boot root and boot address the window was opened for. The window's
status records the digest of the loader that was sent.

The files stay open and are served from the handles that were hashed. A
file swapped in by name is never served. A file changed in place, detected
by its size or modification time, answers 500.

## Memory

The installer files are served from disk, never held in memory. Measured
heap in use stays under 4 MiB while two 100 MiB initrds are sent at once.
Expect the process to stay well under 64 MiB. Reading the files fills the
page cache, which the kernel charges to the container but reclaims under
pressure.

A window holds its config, bootstrap data included, until the installer
posts its first status, the fetch window ends or the window closes. A config with
bootstrap data is at most 192 KiB, so the configs held at once are at most
`-max-windows` times 192 KiB: 768 KiB at the default of 4, 12 MiB at the
limit of 64. Ended windows kept for the worker hold no config. An open
request is read whole before it is decoded, at most 208 KiB, and only after
the bearer token is checked; the evidence listener's 30 second read timeout
covers it.

## Evidence tokens

The evidence and window routes take a bearer token: a site's own, or one
that sites share. `EvidenceTokens` reads both from files, again on every
health tick, and compares a presented token with all of them in constant
time. A set that does not validate leaves the one before it in place. No
error or event quotes a token or a line of the file.

A window records the site whose token opened it. `installs.get` and
`installs.fresh` read a window for the caller of a request and answer
another site's as missing, so every evidence route that acts on a window
must read it through them. An open looks past the caller's site, because a
key has one window. The shared token reaches the windows that record no
site, and no others.

A delivery record goes to the site whose window answered the request. The
marker names a server and no window, so its record goes to the site of the
live window that holds the MAC, and to every caller only when none does.
If the windows cannot be read then, no site is shown the marker until a
later evidence read finds the window. That read draws on the worker's
budget, because anyone can use up the one that boot requests share.

An open whose store returns the window without its site is undone and
answered 500. The formats, rotation and the move away from the shared token
are in the [operations guide](../../docs/operations/https-install.md#evidence-tokens).

## Windows

A window is live from its open until it is closed or its report expiry
passes. A live window holds a slot, its MACs and its Device: a second
window for either answers 409. A MAC is held against every site. A
Device's name is held only against the same site's windows and those that
record no site. The next script is served only when exactly one window
matches.

The endpoint refuses (400) a window whose fetch has already ended, whose
report ends before its fetch, whose fetch ends more than 22 minutes from now
(the 20 minute fetch window plus 2 minutes of clock skew), or whose report
ends more than 62 minutes from now (the 60 minute staff installation
deadline plus the same skew).

A config that carries bootstrap data is refused (400, `the window config's
bootstrap data does not match its digest`) unless its digest is
`sha256:<hex>` of the salt followed by the data, compared in constant time.
The endpoint needs no key for this: the salt travels with the data. A
refused open leaves no window and records nothing.

When the fetch window ends the config, which carries the report token, is
dropped. When the window stops being live the capability is dropped too.
The endpoint keeps up to 64 ended windows for each site so its worker can
still read them.

With installs off, every window route answers 501. The client returns
`ErrInstallsOff`, so a misconfigured endpoint is never read as one that has
no window.

## Restarts

The routes read and write windows through a `WindowStore`. The endpoint
binary uses the store in `apistore`, which keeps each window as an object in
the cluster's API, so a window outlives the process that opened it and any
process serves it. The store in memory is for tests. A window status names
no process. The worker pins the digest of the boot secret its open returned
and treats a window with another digest, or no window, as a lost window. An
endpoint that cannot be sure answers 503, which the client returns as
`ErrEndpointUnavailable`: never as a window that is not there.

## The config goes to one holder

`config.json` is marked taken when its transfer starts. It is served only
to a request that presents the capability from the address the window is
pinned to, and that holder is served it again until the installer posts its
first status. So a transfer that fails partway, or a take whose write to the
store lost its answer, costs the installer one more fetch: it retries and
gets the same config. Once a status is posted the config answers 410 and
its plaintext is dropped. `served.config` means the config was written to
the socket, not that the installer received it.

A take whose write fails in a way that does not say whether it landed is
decided again from a read made after the failure. The config is then
served if the window shows it taken and the installer has not begun, and
answered 503 if that read fails too.

## Installer status

The status route stays open until the report expiry, not the fetch expiry,
because writing the image can outlast the fetch window. `written` and
`failed` are final. An identical repeat answers 204, and any other post
answers 409. Once the installed OS has reported, every status post answers
409.

## First-boot report

A report for an unpinned window, or from a source other than the pin, is
answered 404 as an unknown path and changes nothing. From the pinned source,
checks run in order: the token's SHA-256 compared in constant time, then the
report window. The first valid report is kept. Refusals are counted in
`rejected` and emitted as events up to 16 per window; later ones get the
same answer and are not counted.

A later report that differs only in `bootID` answers `repeated`. An
installed OS that reboots before it retries a lost answer reports a new boot
ID for the same install. Any other difference answers 409 and counts as a
duplicate, which the worker refuses.

## Tests

```sh
go test -race ./internal/httpsboot/... ./cmd/fleet-boot-https/...
./hack/boot-https/test-lint-diag-script.sh
```
