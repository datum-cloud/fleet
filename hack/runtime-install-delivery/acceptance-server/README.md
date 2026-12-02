# Synthetic local experimental v3 acceptance authority

This Go-only helper serves the existing [guest installer](../../../internal/guestinstall/README.md)
and [v3 enrollment](../../../internal/runtimeproofv2/README.md) contracts over
authenticated TLS. It is a disposable local acceptance fixture, **not** a Fleet
production endpoint, custody authority, allocation, or hardware qualification.
It makes no infrastructure, VM, disk, network, or provider changes.

An enrollment acknowledgement proves that a syntactically valid, identity-bound
guest receipt was durably retained. The server does **not** independently observe
disk readback, poweroff, disk boot, runtime network configuration, or SSH proof.
The receipt's `installation: flushed-unmounted` is a guest completion assertion,
not an independent or exhaustive disk readback.
`ready.json` means the local TLS listener was prepared, not installation readiness.

## Commands

Run from the repository root with the repository's Go toolchain:

```sh
go run ./hack/runtime-install-delivery/acceptance-server init \
  --state /ABS/PRIVATE_PARENT/fresh-state \
  --config /ABS/INPUT/config.json \
  --rootfs /ABS/INPUT/rootfs.tar.gz \
  --operation synthetic-UNIQUE-UID --fence 1 \
  --origin https://GUEST_REACHABLE_HOST:8443 --ttl 1h

go run ./hack/runtime-install-delivery/acceptance-server serve \
  --state /ABS/PRIVATE_PARENT/fresh-state --listen 127.0.0.1:8443

go run ./hack/runtime-install-delivery/acceptance-server revoke \
  --state /ABS/PRIVATE_PARENT/fresh-state
```

Substitute absolute paths and the guest-reachable host. The state directory must
not exist; its parent must already exist and be trusted. Use a separate private
parent per acceptance run. `serve` accepts only numeric loopback listeners; guest
reachability requires separately arranged forwarding to that listener. This
helper does not create that forwarding. The origin is the exact HTTPS origin
the guest uses, without a path, query, userinfo, or fragment. Its hostname/IP
becomes the generated certificate's SAN. Forward TLS unchanged; never expose the
bearer in an unauthenticated proxy or public boot URL.

`--config` is an existing `fleet-runtime-config/v3` JSON document, not a delivery
document. It must validate through `Config.Canonical()`, including native renderer
hashes and public keys. `imageDigest` must equal SHA-256 of the exact rootfs file.
The helper derives `configDigest` from canonical config bytes and binds all
expected identity fields. It does not compile or invent networking intent and
does not update the caller's config. Config reads are bounded by `v2.MaxBytes`.
The rootfs must be an absolute, clean path to a nonempty regular file, at most
`guestinstall.MaxRootFS` (8 GiB), not a symlink. The helper hashes, but does not
unpack or qualify, that artifact. The guest independently validates its archive.

Keep the rootfs and all input/state parent directories immutable and trusted for
the entire run. The artifact is retained by path, **not copied**. Every config,
artifact, and enrollment acceptance checks its digest again. Same-descriptor
hashing and streaming avoid path replacement between opening and sending; they
do not prevent a trusted local writer changing an already-open file in place.
The guest also verifies downloaded bytes before installation.

## Retained files

`init` creates a `0700` state directory and `0600` files:

| File | Purpose |
| --- | --- |
| `authority.json` | Immutable expected/config identity, bootstrap secret, artifact path and fixed expiry. |
| `current.json` | Current expected identity; its absence revokes the authority. |
| `document.json` | Exact `fleet-runtime-install/v3` document, with separate enrollment URL. |
| `ca.pem`, `tls-key.pem` | Dedicated self-signed Ed25519 TLS certificate and private key. |
| `medium-source.json` | Secret-bearing `guestbootstrap.Document` input with `origin`, `operationKey`, `token`, `caPEM`. |
| `medium.bin` | Encoded private bootstrap frame consumed by the existing guest bootstrap loader. |
| `authority.lock`, `server.lock` | Cross-process revocation and single-server locks. |
| `receipts/` | Private `v2.FileStore` directory; accepted records and per-operation locks. |

`medium-source.json` is **not** the installer's `Bootstrap` JSON: the bootstrap
loader materializes the guest's private bootstrap and CA files. See the
[Go integration recipe](../GO.md). Protect both medium files like credentials.
Do not commit, print, publish, or place them in a public artifact. Neither a
private key nor bearer is printed by the CLI; failure diagnostics are generic.
Do not manually rewrite authority, current identity, or receipt files.

`serve` writes owner-only `ready.json` containing `origin`, actual `listen`,
`expected`, `expires`, and `receiptPath`. It contains no bearer or private key.
The receipt filename is the full hex SHA-256 of the operation UID plus `.json`.
The summary is removed on orderly shutdown; after a crash it may be stale, so
its mere existence is not a liveness check. A second server for the same state
is refused. State directories and authority/key/lock files must be private and
owned by the invoking user; nonregular files and final symlinks are refused.

## Experimental v3 compatibility

Authority files require `fleet-acceptance-authority/v3`. Unversioned, old-v2,
or mixed-version state is rejected, not upgraded. Initialize fresh authority
and rebuild artifacts before any separately authorized execution. Enrollment
asserts `installation: flushed-unmounted`; it is not exhaustive disk readback.
The `runtimeproofv2` Go package path is retained but its wire contract is v3.

## HTTP and lifecycle semantics

- `GET /runtime-install-v3/<key>/config`: validated delivery document.
- `GET /runtime-install-v3/<key>/rootfs`: exact digest-bound artifact bytes.
- `POST /runtime-enroll-v3/<key>`: exact `fleet-installer-receipt/v3` body;
  returns `fleet-enrollment-ack/v3` only after durable acceptance.

`<key>` is the first 16 hex digits of SHA-256 of the operation UID. All three
routes require TLS and exactly one `Authorization: Bearer <token>` header.
Paths are exact: encoded aliases, query strings and trailing slashes are not
accepted. Responses disable caching; no redirects are emitted. Missing/wrong
credentials or stale authority return 401; unknown paths 404; unsupported methods
405; invalid/oversized receipts 400; conflicting receipts 409; unavailable
artifact/storage/commit authority 503. Receipt decoding rejects unknown,
duplicate, mis-cased fields and trailing JSON. The HTTP server bounds headers,
receipt size, and read/write duration; it suppresses request/error logging.

TTL must be positive and at most 24 hours (default one hour). Expiry is retained
at certificate-second precision and never extended by restart. Use whole-second
TTLs. Restart uses the same token, certificate, config, expiry and receipts; it
rejects revoked/expired state, changed artifact bytes, or inconsistent receipts.
The caller must use a fresh directory for a new authority. Initialization is
exclusive, not resumable: if interrupted midway, preserve that directory for
inspection and initialize a different fresh directory rather than repairing it.

The shared authority lock spans a request, including upload and durable receipt
commit. `revoke` takes the exclusive lock, removes `current.json`, and syncs its
directory. Thus an in-flight request can finish before revocation completes;
revocation may wait for its bounded HTTP timeout. After successful revocation,
new requests and retries are denied, including retries of already accepted
receipts. Repeating `revoke` is harmless. It preserves enrollment evidence and
does not stop the listener, power off a guest, or undo any guest disk effects.

`v2.Handler` revalidates authority at commit and delegates serialization, atomic
rename and directory sync to `v2.FileStore`. Byte-identical receipt retries return
the original durable acknowledgement, including after restart. A different valid
receipt conflicts; even semantically equivalent but differently encoded JSON is
not an exact retry. Lost responses do not imply failed enrollment: inspect retained
evidence or retry exactly, while authority remains current. No production manager
registration, external service dependency, Python, or VM launch is involved.

## Focused validation

```sh
go test ./hack/runtime-install-delivery/acceptance-server -count=1 -timeout=60s
go test ./internal/guestbootstrap ./internal/guestinstall ./internal/runtimeproofv2
```

Tests use temporary directories, tiny synthetic transport bytes, and loopback TLS
listeners. They cover the real Go guest client, authentication, closed JSON and
size bounds, artifact identity, expiry at commit, serialized revocation, retained
durable retry/conflict behavior, private outputs, and server lifecycle. They do
not validate a bootable rootfs or claim a successful guest installation.
