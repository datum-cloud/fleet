# Bounded runtime handoff adapters

This package implements installer enrollment and pinned SSH verification. It
does not mount an HTTP service, admit operations, power devices, modify DHCP,
or establish staging readiness. The site integration must wire those effects.

## Enrollment API

- `Expected` is copied from immutable admitted work, never from the receipt.
  It binds operation UID, fence, installation incarnation, image/config digests,
  disk, NIC MAC, and firmware.
- `Handler{Store, Authorize}` is an HTTPS-only `http.Handler`. `Authorize` must
  authenticate the installation-bound principal, bind the operation-specific
  endpoint, and reject expired, closed, or noncurrent admission **before**
  returning `Expected`. It runs before reading the receipt and again immediately
  before publication, after receipt-lock waiting and temporary-file staging.
  Both checks must return the same identity. The callback is the trusted
  principal-to-operation boundary, not a receipt-derived identity.
- HTTP acceptance requires `GuardedStore.AcceptGuarded`. Its guard encloses
  publication under the receipt lock, including identical retries. Optional
  `Handler.CommitGuard` additionally serializes authority changes with that
  revalidation and publication. The site adapter holds its device fence lock,
  preventing local boot closure or fence advancement during acceptance, and
  rechecks expiry after current-authority API reads. This is not an atomic
  transaction with remote authority services.
- `BearerAuthorizer.Authorize` is an optional fixed-operation token adapter. It
  checks the exact endpoint and constant-time credential hash before invoking
  mandatory `Current(ctx, expected)`. The caller owns token provisioning,
  admission expiry, current fence validation, and revocation. Never populate
  `Expected` from unauthenticated request data.
- `Store.Accept(ctx, expected, raw)` accepts exact receipt bytes;
  `Store.Load(ctx, operationUID)` retrieves the retained identity. Alternative
  stores must provide durable, atomic, immutable acceptance, not a cache.
  `Accept` is a trusted low-level API, not an authenticated enrollment endpoint;
  endpoint implementations must use guarded acceptance.
- `NewFileStore(absoluteDirectory)` provides the actual durable implementation.
  The parent directory must already exist. The final directory is private
  (`0700`), records are `0600`, and writes use a same-directory temporary file,
  file fsync, rename, directory fsync, and cross-process flock. Directory
  creation also fsyncs its parent. Exact retries re-sync the directory and retain
  the accepted identity; different bytes or admission fields return
  `ErrConflict`. Corrupt records are refused, never replaced automatically.

Use an operator-controlled local durable filesystem with flock, atomic rename,
and fsync semantics. This is deliberately single-node storage, not HA or a
network-filesystem protocol. Protect the directory and its ancestors from
untrusted writers; retain it across service restarts. No automatic identity
rotation, record deletion, or reenrollment is provided. An uncertain write can
already have persisted: retry identical bytes rather than generate new keys.

The hosting `http.Server` must set read/header/write timeouts and header limits,
terminate TLS directly, and avoid logging Authorization, receipts, or private
configuration. The package caps receipt/acknowledgement bytes at 16 KiB. Durable
acceptance returns `fleet-enrollment-ack/v1` with `durable:true`, operation UID,
incarnation, and the SHA-256 digest of the exact posted bytes. Validation errors
are 400, unauthorized requests 401, conflicts 409, and unavailable persistence
503. A successful response does not imply runtime verification or power state.

## Installer executable

Build with `go build ./cmd/fleet-runtime-enroll`. The executable takes exactly
one argument: a private receipt **path**, not receipt contents. It reads private
`/etc/fleet-runtime-enroll/config.json` with this structure:

```json
{
  "endpoint": "https://enroll.example.test/operations/synthetic-operation/enroll",
  "token": "synthetic-example-only",
  "caPEM": "<explicit PEM trust certificate>",
  "expected": {
    "operationUID": "synthetic-operation",
    "fence": "synthetic-fence",
    "installationIncarnation": "synthetic-installation",
    "imageDigest": "sha256:<64 lowercase hex characters>",
    "configDigest": "sha256:<64 lowercase hex characters>",
    "disk": "/dev/disk/by-id/synthetic-whole-disk",
    "nicMAC": "02:00:00:00:00:01",
    "firmware": "uefi"
  }
}
```

Provision this enrollment configuration privately through the authenticated
installer delivery path, never inside public artifacts. It is separate from
the guest proof configuration. Both input files must be regular files with no
group/other permissions; final-component symlinks are rejected. The CLI does
not use token environment variables, accept credentials on the command line,
print receipts, or print transport errors. It emits only a generic failure and
exits nonzero unless the server acknowledges those exact bytes durably.

`Enroll(ctx, ClientConfig, raw)` is the reusable client. It validates the receipt
before transport, requires explicit CA trust and HTTPS, rejects redirects and
query credentials, disables proxy discovery, limits response bytes, and has a
15-second request timeout. There is no insecure TLS switch or automatic retry.

The guest configuration digest is the hash of sorted compact JSON plus LF for
`installationIncarnation`, `imageDigest`, `nicMAC`, `verifierPublicKey`, `disk`,
and `firmware`. Its exact construction belongs to artifact/admission wiring;
this package compares the admitted digest without inventing new guest inputs.
Expected IP is passed separately to verification, never guest configuration.

## Runtime verification

`Verify(ctx, accepted, allocatedIPv4, signer) (Proof, error)` connects as root to
port 22, pins the enrolled Ed25519 host key, and authenticates with the explicitly
provided verifier signer. There is no known-host discovery, password fallback,
or runtime trust-on-first-use. It generates a 256-bit nonce and executes only
`fleet-runtime-proof <64lowercasehex>`, without caller-supplied commands. The
image must force `/usr/local/bin/fleet-runtime-proof` for this verifier key.

The eight-second deadline covers dial, SSH handshake, command, and output; caller
cancellation closes the connection. Stdout and stderr are independently capped
at 16 KiB, and nonempty stderr is rejected. Stdout must be one JSON line including
its final LF, no more than 16 KiB. `ValidateProof` validates the schema, fresh
nonce, identities, root UUID/ext4/rw block-device source, admitted disk, selected
NIC, exact allocated/local SSH address, positive DHCP lifetime, server address,
and routes on that NIC. DHCP lifetimes may be positive integer JSON values or
decimal strings to accommodate the systemd lease observation format.

This trusts the enrolled image's forced proof program to inspect the root disk
ancestry and **current remaining** DHCP lifetime truthfully. It is not hardware
attestation and does not make a compromised guest trustworthy. The observed
root path alone cannot independently prove disk ancestry. Network allocation
and power authority remain with their owners. Verification never changes the
OS power state; a verified OS remains On.

## Local validation

`go test -race ./internal/runtimeproof ./cmd/fleet-runtime-enroll` exercises real
TLS enrollment, admission rejection, false acknowledgements, durable concurrent
retry/reopen/conflict/corruption behavior, private inputs, and a loopback SSH
server for pinned-key success, wrong-key refusal, nonce replay refusal, output
limits, and cancellation. These synthetic tests are not live staging evidence.
