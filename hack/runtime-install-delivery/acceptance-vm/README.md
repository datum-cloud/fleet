# Disposable VM acceptance

The original `acceptance-vm` CLI **only validates inputs and prints a plan**.
The separate opt-in `disposable-preflight` CLI now connects real execution
adapters. Neither command contacts Fleet APIs, hardware or live infrastructure.
Planner `executionAvailable` remains false: a manifest alone is not execution
authority. Network qualification is always false, even after a successful
synthetic installation and authenticated disk-boot proof.

See [historical local execution evidence](VALIDATION.md) for old artifact hashes,
boundaries and retained failures. Those records do not qualify the breaking v3
contract; this migration has mock validation only, with no new VM execution.

## Opt-in disposable execution

Build the sibling acceptance-server and this executor with an isolated cache:

```sh
GOCACHE=/private/tmp/fleet-acceptance-go-cache go build -o /ABS/PRIVATE/acceptance-server ./hack/runtime-install-delivery/acceptance-server
GOCACHE=/private/tmp/fleet-acceptance-go-cache go build -o /ABS/PRIVATE/disposable-preflight ./hack/runtime-install-delivery/acceptance-vm/cmd/disposable-preflight
/ABS/PRIVATE/disposable-preflight --config /ABS/PRIVATE/execution.json
```

Execution configuration is closed JSON with `directory` (fresh absolute output),
`serverExecutable`, `qemuExecutable`, `netcatExecutable` (absolute local executable
paths), `timeoutSeconds` (1–3600), and `artifacts` (the seven public artifact
roles below with exact paths and SHA-256; omit `privateOptical`). Executables and
input artifact provenance must be independently trusted. No arbitrary QEMU
arguments, host disk paths, remote targets or operation identities are accepted.

The executor:

- Checks available filesystem capacity for an 8 GiB disposable disk, staged
  artifacts, duplicate firmware-variable/PXE-loader/kernel/initrd copies and a
  4 GiB reserve before creating any output. Capacity evidence records these
  separately and includes their required total. Sparse allocation
  is not a reservation; other processes can still exhaust free space.
- Creates a fresh private directory, copies/rechecks all seven pinned artifacts,
  creates an exclusive raw disk, and gives QEMU a private writable firmware copy.
- Generates independent Ed25519 management/proof keys and a fresh 256-bit nonce.
  Both private signers stay only in memory; neither is written to disk.
  It compiles synthetic inventory, network and address-assignment inputs through
  `hostnetwork.Compile`; these local fixtures are not Fleet API allocation evidence.
  It creates a new synthetic authority with fence `1`, exact retained config and
  rootfs digest, a one-hour expiry and a newly generated private optical frame.
- Uses QEMU TCG, a single restricted user-mode network, public TFTP boot files,
  a loopback-only public HTTP listener and an independent loopback-only TLS
  authority. Only explicit guest forwards reach those listeners. No bridge,
  host DHCP service, TAP device, physical disk or arbitrary network access exists.
- Starts QEMU paused, negotiates QMP, then resumes it. Power observations come
  only from that owned process's socket. Host termination and reset never count
  as guest poweroff. Cancellation and phase cleanup share one termination
  operation on the owned leader handle, then wait for it to be reaped and verify
  process-group absence. Surviving group members leave cleanup unknown: cleanup
  does not signal a potentially reused group ID, even after checking the leader.
  Helpers that escape the group are not tracked;
  this is not process-tree containment. Output is never deleted.
  The authority initializer is subject to the same bounded absence check before
  the serving process starts, with its own `authority-init-cleanup.json` receipt.
- Loads the durable receipt with `FileStore.Load` and compares its complete
  expected identity with the initialized authority before recording enrollment.
  Flushed/unmounted completion remains an installer assertion, not exhaustive
  disk readback. Bootstrap acceptance is inferred from
  this newly authenticated enrollment, not from a console message or ready file.
- Only after verified receipt and guest-originated shutdown, starts a separate
  disk-only process with no private optical medium, TFTP, guest forwards or NIC
  boot ROM. The same disposable disk/UEFI variables are retained.
- Pins the enrolled SSH host key and dedicated proof signer through a
  loopback-only forward to `10.0.2.15:22`. `ValidateProof` checks the exact config,
  installed disk, enrolled root UUID, Debian 12/x86_64/UEFI evidence profile,
  connection-local address, and fresh lifecycle nonce. Network configuration
  and rendered-file contents are not observed by this reduced proof. An authenticated failed proof is terminal; the challenge is
  not reused after executing a failed proof command.
- After proof success, a separate eight-second SSH connection uses only an
  admitted management key, pins the same enrolled host key, and runs a fresh
  nonce command with `SSH_CONNECTION` address checking. Only its success sets
  `managementAccessVerified`; proof success alone cannot satisfy this boundary.
- On authenticated proof rejection, the distinct synthetic management signer
  can collect bounded read-only network, mount and service diagnostics through
  the same enrolled host-key pin. This is diagnostic access, never proof-key
  fallback or evidence that the failed runtime proof passed.

The runtime configuration is intentionally one physical NIC with static
`10.0.2.15/24`, no routes/DNS, and IPv6 enabled with no assigned IPv6 addresses,
link-local addressing, SLAAC or RA. The reduced proof does not inspect routes or
establish IPv6 connectivity. Forwarded SSH proves only this isolated
guest path, never site reachability, LACP, DHCP ownership or physical installation.

Outputs include `capacity.json`, pinned `manifest.json`, retained `config.json`,
`authority/` (secret-bearing; never publish it), per-phase QEMU arguments, console
and QMP logs, per-phase observations, an authenticated `runtime-proof.json` when
successful, and `result.json`. The entire output must stay private. Cleanup kills
the owned authority rather than treating its `ready.json` as durable liveness;
that file may remain stale. Failures preserve partial artifacts and never resume
or overwrite an earlier attempt. A retry requires a fresh directory and nonce.

## CLI and manifest

From the repository root:

```sh
go run ./hack/runtime-install-delivery/acceptance-vm/cmd/acceptance-vm --config /absolute/manifest.json
go test -count=1 ./hack/runtime-install-delivery/acceptance-vm/...
```

The manifest is strict JSON, limited to 1 MiB. Duplicate/unknown fields, trailing
JSON, positional arguments, missing inputs, and unknown artifact roles fail
closed. Fields are:

| Field | Contract |
| --- | --- |
| `operationKey` | Exact operation key in the private bootstrap medium, not an inferred UID |
| `proofNonce` | Nonempty caller-supplied challenge, at most 256 bytes; generate fresh per attempt |
| `outputDirectory` | Clean absolute nonexistent path with an existing symlink-free parent |
| `diskBytes` | Integer, 8–64 GiB inclusive |
| `diskSerial` | 1–64 ASCII letters, digits, underscores or hyphens |
| `timeoutSeconds` | Integer, 1–3600 seconds for the lifecycle |
| `topology` | Exactly `usernet-smoke`; not LACP/VLAN qualification |
| `artifacts` | Object containing exactly the eight roles below |

Artifact roles are `firmwareCode`, `firmwareVariables`, `pxeLoader`, `kernel`,
`initrd`, `liveFilesystem`, `rootfs`, and `privateOptical`. Each value is an object
with `path` (absolute, clean, symlink-free existing nonempty regular file) and
`sha256` (64 lowercase hexadecimal characters). Paths reject commas, newlines,
carriage returns and NUL. Artifact files are streamed through SHA-256; this is
integrity verification, not format, architecture, signature or boot compatibility
validation. Private optical data must be an owner-private 65,536-byte frame. The
same bounded bytes are hashed and decoded with `guestbootstrap.Decode`, including
operation binding; its token, origin and CA are never serialized into the plan.

Plans include the manifest's paths, hashes, identifiers and nonce. Do not embed
credentials in these metadata fields. Treat input artifacts and their ancestors
as trusted and immutable during validation. A plan is not a sealed execution
authorization: a future staging adapter must reverify what it actually uses.
Artifact, manifest and adapter errors are generic rather than echoing private
contents or arbitrary backend error text.

## Library contracts

`BuildPlan(Config)` performs read-only validation and describes two phases:

1. UEFI/PXE installation with the private optical medium. Require authenticated
   bootstrap, installer-reported flushed/unmounted completion, durably recorded enrollment,
   and a guest-originated shutdown without reset.
2. A separate UEFI **disk-only** boot, with PXE disabled and the optical medium
   removed. Require independently verified installed-disk identity and an
   authenticated runtime proof bound to the expected operation, rootfs digest,
   disk serial, and fresh challenge nonce, plus independent pinned management-key
   authentication and nonce response.

`Run(ctx, Config, Backend)` validates before effects and calls `Backend.Start`
once per admitted phase. A backend returns a `Process` with `Observe(ctx)` and
`Stop(ctx)`. Even a partial start must return its owned process so cleanup can
run. A missing handle leaves cleanup unknown. Start and Observe must honor
cancellation and the shared lifecycle deadline; Stop must honor a separate
five-second cleanup deadline. The orchestration cannot forcibly interrupt a Go
adapter that ignores its context. Validation/hashing precedes this deadline.
Cleanup runs after observation, including failures, and must succeed before the
next phase or a successful result. Backend error details are suppressed while
`errors.Is` cancellation/deadline classification is retained.

Observation booleans are a trusted adapter contract, **not a verifier**. The
adapter must independently verify enrollment and runtime proofs against trusted
expected identity and pre-enrolled credentials. It must enforce nonce freshness
and prevent replay; matching caller-provided nonce text alone proves neither.
`InstallerReportedReadback` is explicitly the installer's report, not independent
host-side disk inspection. Neither receipt arrival, QEMU process exit, host
termination, cleanup, nor guest reset is guest-shutdown success.

`ParsePowerEvent` classifies bounded strict QMP JSON: only a SHUTDOWN with
`guest: true` and `reason: "guest-shutdown"` establishes guest shutdown. Guest
reset, host-originated shutdown and unknown events remain distinct. Duplicate
fields, malformed data, missing guest/reason evidence and trailing JSON fail.
The opt-in executor connects this parser to its owned QMP socket, negotiating
capabilities before resuming the initially paused VM and retaining raw events.

`PrepareOutput(directory, diskBytes)` is an explicit effectful primitive, never
called by the CLI or `Run`. It requires an existing owner-private parent owned by
the current user, creates a fresh 0700 directory and an exclusive 0600 `disk.raw`,
then truncates/syncs/closes it. Root-relative filesystem operations constrain
access to the opened directory. It refuses existing outputs, including symlinks;
it never recursively deletes or overwrites them. Failures retain partial output
for inspection and require a new destination on retry. The low-level size range
is 1 byte–64 GiB to permit tiny tests; the planner's VM minimum remains 8 GiB.
Sparse allocation depends on the filesystem and reserves no physical capacity.
Parent trees must be trusted against concurrent replacement. The executor adds
capacity preflight, writable UEFI variable copying and staged-byte revalidation.
This is not a crash-resumable output transaction or a disk-space reservation.

## Acceptance-server interface

The sibling server's integration contract is:

```text
acceptance-server init --state DIR --config FILE --rootfs FILE --operation UID --fence 1 --origin HTTPS_ORIGIN --ttl 1h
acceptance-server serve --state DIR --listen ADDR
```

Initialization provides `medium.bin`, `medium-source.json` and `ca.pem`; serving
publishes safe `ready.json` while the listener is active. The operation key is
the first 16 lowercase hexadecimal characters of SHA-256 of the operation UID,
not the CLI operation UID itself. It must match the medium. Pin the SHA-256 of
`medium.bin` as `privateOptical`. Both medium files are secret-bearing; keep them
private and never publish their contents.
The receipt confirms **durable enrollment**, not independent disk readback or
runtime boot success. The planner does not invoke this server or consume its
receipt. The opt-in executor does so separately, comparing the complete retained
expected identity, parsed original receipt bytes and receipt digest.

## Operator acceptance boundary

The unused generalized acceptance-network Go library is removed. The retained
[operator checklist](../acceptance-network/README.md) describes work still needed
for network acceptance; it is not an authenticated acceptance API or permission
to clear holds. The single-NIC executor proves only its admitted management
reachability and boot identity. NetworkQualified stays false. Production custody
cannot accept this result as installation success.

## Experimental v3 artifacts

`result.json` uses `fleet-acceptance-result/v3`; its evidence uses
`fleet-acceptance-evidence/v3`. The completion field is
`installerReportedCompletion`, not disk readback. Old results are historical
records, never input to v3 success; this executor does not resume old state.
Historical `VALIDATION.md` records are unchanged and do not qualify this new
contract. Prior image/binary hashes must not be reused as v3 evidence. This
migration is validated with mocks only: no new VM, image build, or live
infrastructure qualification has been performed. Success remains boot and
management reachability evidence, not network/operator acceptance or readiness.

## Remaining qualification gaps

- Production Fleet admission, artifact/bootstrap custody and hardware delivery.
- Independent host-side durable disk readback, rather than installer assertion.
- Crash recovery and resumable authority/output ownership.
- Real topology validation; user-mode networking does not qualify DHCP ownership,
  runtime network transition, VLANs, LACP, hardware or staging infrastructure.

Tests use small synthetic artifacts, fake processes, loopback QMP/SSH servers and
a 4 KiB output file. They check actual SSH host-key/nonce rejection and disk-only
argument isolation in addition to the original lifecycle boundaries.
They do not launch a VM or demonstrate an installation. No live infrastructure
access or large artifact creation is required by this package's tests.
