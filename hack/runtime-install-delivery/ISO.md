# Disposable UEFI installer ISO

This is a minimum Debian amd64 live ISO, not a production trusted-boot solution.
It includes Python 3.11, systemd, udev, networkd, disk and GRUB tools, and unchanged
copies of `run.py` and `../runtime-os-proof/install.py`. The ISO contains **no
operation credential, private CA key, private verifier key, assignment or rootfs**.
The six-field installation configuration and rootfs arrive over authenticated TLS.
Neither this increment nor its test enables worker runtime installation; the
worker's unsupported-transport guard remains in force. NSO is not needed here.

## Build

From the repository root:

```sh
sh hack/runtime-install-delivery/build-iso.sh /private/tmp/fleet-installer-iso
```

`FLEET_DOCKER_CONTEXT` defaults to `colima-fleet-acceptance-tcg`, deliberately not
the default shared Docker daemon. The script creates an allowlisted temporary
build context containing only the seven guest/build source files and `install.py`.
No secrets or arbitrary repository files are copied. Output includes
`fleet-installer-amd64.iso`, `packages.tsv`, and `SHA256SUMS`. Debian's base digest
is pinned and apt authenticates package metadata; package versions are recorded,
but apt repositories are not snapshot-pinned and the ISO is not reproducible.
The build does not prune data or stop any daemon.

The ISO uses GRUB + Debian live-boot + squashfs, boots directly through UEFI,
and starts `fleet-install.service` once after DHCP and udev settle. Root login is
locked, interactive gettys are masked, and there is no SSH server. A failure stays
failed; no automatic retry, reboot or success poweroff is performed. The existing
installer requests poweroff only after its write/readback and enrollment callback.
Secure Boot, signed artifact distribution and physical firmware are unqualified.
Allow enough RAM for the squashfs overlay, rootfs download in `/run`, and installer
working state; this proof uses 4 GiB with a 227 MB compressed rootfs. The runner's
8 GiB artifact cap is **not** a promise that this guest has 8 GiB of scratch RAM.
The service has a private mount namespace. Its startup wrapper requires `/run`
to be tmpfs and remounts it executable **inside that namespace**, because the
unchanged runner writes its enrollment callback there. Other services keep the
original mount flags; no disk-backed or shared-host execution path is enabled.

## Private configuration CD

Use an authenticated, confidential out-of-band attachment path. The loader trusts
the attaching operator/site, not a CD label or magic string. An attacker able to
attach/replace media can select their own origin and trust root. The ISO alone
does not authenticate media, and Secure Boot would not solve that bootstrap trust
problem. Do not use public HTTP, public object storage, kernel arguments, console
input or a logged command to deliver the bearer.

The private medium is exactly 65,536 bytes, presented as a **second read-only CD**,
not an ISO9660 filesystem and not a required virtio block-device serial. Format:

1. 17 bytes: `FLEET-CONFIG-v1` followed by two NUL bytes.
2. Four-byte unsigned big-endian JSON byte length.
3. UTF-8 JSON object with exactly `origin`, `operationKey`, `token`, `caPEM`.
4. NUL padding to exactly 65,536 bytes.

`origin`, `operationKey`, and `token` use the existing runner contract. `caPEM`
contains PEM CA certificate material, never a private key or guest-selected path.
Prepare a mode-0600 JSON file in a mode-0700 private directory, then run:

```sh
python3 -I hack/runtime-install-delivery/load-medium.py pack \
  --input /private/tmp/private-proof/medium-source.json \
  --output /private/tmp/private-proof/config.raw
```

The output is mode 0600 and must not already exist. The packer refuses symlink,
nonregular, oversized, other-owned or group/world-accessible inputs. It does not
enforce parent directory confidentiality on the build host: the caller must use
a private directory. Do not publish or check in either input or output.

The guest scans kernel optical block devices (`sr*`, SCSI type 5). A device is a
candidate if it has the format magic **or** the exact private-medium size. Exactly
one candidate is required before parsing; duplicates fail even if identical.
The reusable installer CD is not a candidate. An oversized magic-bearing CD,
64 KiB malformed CD, missing/unreadable medium, writable block device, invalid
frame/length/padding, duplicate JSON keys, unexpected fields, invalid capability
or invalid CA all fail closed. No medium filesystem is mounted. Reads are bounded
and the device is opened without following symlinks. Other noncandidate optical
media are ignored; unrelated arbitrary disks are never parsed for configuration.

The loader exclusively creates `/run/fleet-bootstrap` mode 0700 and writes
`bootstrap.json` and `ca.pem` mode 0600, owned by root, after checking trusted
root-owned nonwritable parent directories. Existing paths fail, including stale
state from an earlier attempt. No secret value is printed. Secrets remain only
on the private attached medium and volatile guest `/run` until poweroff; detach
and destroy/revoke the medium at the appropriate authority boundary. The loader
does not implement transport revocation, media ejection or worker journaling.

## Actual adapter/VM qualification

The additive `proof-server` is **only a synthetic fixture**. It generates a fresh
short-lived TLS certificate and boot token, retains a synthetic assignment plus
`BootPurposeRuntimeInstaller` boot record, and mounts the existing Go
`RuntimeInstallerDelivery.Handler()` and `RuntimeEnrollmentHandler()` with the
actual durable `runtimeproof.FileStore`. Its `Current` checker validates the
fixed local fixture identity/deadline, not control-plane authority. It deliberately
does not call `RuntimeAdapter.Prepare` or bypass its production transport guard.
Its synthetic Ed25519 private key is memory-only and also supplies the fixture
verifier public identity. It is not retained for a later runtime SSH proof; this
fixture qualifies installation through Off, not the subsequent runtime handoff.

```sh
go build -o /private/tmp/fleet-delivery-proof-server \
  ./hack/runtime-install-delivery/proof-server
python3 hack/runtime-install-delivery/prove-iso.py \
  --directory /private/tmp/fleet-delivery-new-proof \
  --iso /private/tmp/fleet-installer-iso/fleet-installer-amd64.iso \
  --rootfs /private/tmp/fleet-runtime-proof-artifacts-20261201/rootfs.tar.gz \
  --server /private/tmp/fleet-delivery-proof-server
```

Requires Python 3.11+, QEMU x86_64, `nc`, and EDK2 firmware. `--firmware` defaults to
Homebrew's `/opt/homebrew/share/qemu`; it expects `edk2-x86_64-code.fd` and
`edk2-i386-vars.fd`. `--directory` must be new. The server binds loopback only;
QEMU user networking is restricted, forwarding only the fixture TLS destination.
The VM receives two CDs and a new disposable 4 GiB target disk. It boots the actual
ISO through UEFI, not `-kernel`/`-initrd`. Host monitoring requires a QMP
`SHUTDOWN` with `reason=guest-shutdown`, QEMU exit zero and a real durable receipt
loaded from the server store. No fake callback/acknowledgement is substituted.

`evidence.json` records artifact hashes, the receipt hash, observed power evidence
and qualification limits. `accepted.json` comes from the real receipt store.
`config.raw`, `medium-source.json`, and site boot records contain the synthetic
bearer; keep the entire scratch directory private. Only public receipt/evidence
and console-without-token may be shared. The harness terminates its own server
and QEMU on completion/error, never shared infrastructure. A successful run does
not prove production worker ordering, Redfish media attachment, network-owner
transitions, runtime DHCP renewal, runtime disk boot or hardware support.

```sh
python3 -m unittest discover -s hack/runtime-install-delivery -p 'test_*.py' -v
go test ./internal/site/redfishwork -run 'TestRuntime(Installer|Enrollment)' -count=1
```

## Recorded disposable proof — 2026-12-01

Passed on macOS/ARM with QEMU TCG amd64 + EDK2: actual ISO UEFI boot, two
read-only CDs, isolated loopback TLS forwarding, root-owned private bootstrap,
actual delivery handlers, disk write/readback, actual durable enrollment handler
acknowledgement, and independently observed QMP guest shutdown + process exit 0.
The unchanged runner accepted the exact durable acknowledgement before the
unchanged installer requested Off. No synthetic acknowledgement executable was
used. All 22 Python tests passed under Linux root, including actual 0700/0600
staging; focused Go delivery/enrollment tests passed. Host tests pass with the
Linux-root-only test skipped.

| Artifact | Bytes | SHA-256 |
| --- | ---: | --- |
| `fleet-installer-amd64.iso` | 307824640 | `2e864e16bc4c9d690513972f8bc2025823fcc94158fb835cb80d54018b20f654` |
| Reused `rootfs.tar.gz` | 227015061 | `bba84467d261e3f61f79a341a0d0ca1cbd93666872251620c0df700b479bd5dd` |
| `packages.tsv` | 4870 | `40fa905d0a75ea5f8a5ecc541a859f3482ff27f5360144ed698adfe7e8297f51` |

The raw receipt hash acknowledged by the real handler is
`a6b4396f5bbd23117e9b43c89e8a6b9fc0f091d0d1230e07f1f780e08b8a9b6d`.
Local evidence is `/private/tmp/fleet-delivery-vm-20261201-final/evidence.json`;
it hashes the console, QMP events, accepted record and actual acknowledgement.
The console was checked for absence of the synthetic bearer. The task's VM and
TLS server exited; shared daemons and data were not stopped or pruned.

Qualification caveats: the authority is a retained synthetic local fixture, not
live control-plane admission. Off is a QMP observation, not BMC evidence. This
does not qualify the guarded worker path, Redfish configuration-medium delivery,
NSO transitions, DHCP renewal, runtime disk boot or physical/Secure Boot hardware.
Shutdown reports busy read-only live-CD/squashfs loop mounts before reaching
actual ACPI S5; the target filesystem was unmounted. These warnings are retained
in the evidence rather than presented as a fully clean live-media shutdown.
