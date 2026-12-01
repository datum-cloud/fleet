# Authenticated runtime installer delivery

For the new **Go v2 integration**, use [the Go installer recipes and bootstrap
loader](GO.md), paired with the [Go target rootfs](../runtime-os-proof/GO.md).
The Python workflows below are retained reference prototypes;
they are not dependencies or qualification evidence for the new Go path.

This adapter connects an **already trusted Linux installer environment** to the
retained Fleet boot admission. It does not make the existing unauthenticated HTTP
PXE environment trusted, manufacture allocations, enable fixture seeds, or supply
a hardware bootstrap-delivery integration. The bounded disposable ISO and private
CD loader below supply a guest boot environment, not an admitted Redfish transport.

The site mounts `redfishwork.RuntimeInstallerDelivery.Handler()` at
`/runtime-install/` beside `RuntimeEnrollmentHandler` at `/runtime-enroll/`, on
TLS only. Its explicit configuration is the site store, the live `Current`
authority checker, the verifier's Ed25519 **public** key, an absolute rootfs
artifact path, and its bare HTTPS origin. The verifier private key stays in the
site adapter. An absent/incomplete configuration denies delivery. The same live
installer boot bearer, fence, deadline, MAC and retained assignment checks apply
to delivery and enrollment. The endpoint revalidates authority after hashing and
before sending bytes. No allocation or identity is accepted from the guest.

`GET /runtime-install/<redfishwork.Key(operation)>/config` returns:

- `schema: fleet-runtime-install/v1`.
- `expected`: the existing `runtimeproof.Expected` fields, including the full
  opaque operation key and fence.
- `config`: the exact six fields accepted by `hack/runtime-os-proof/install.py`.
- `enrollmentURL`: the configured origin plus `/runtime-enroll/<key>`.

`RuntimeInstallerConfig(expected, verifierPublicKey)` serializes the six fields
as sorted compact JSON plus LF, matching `install.py`, and refuses unless that
hash equals the already-admitted `configDigest`. It does not mint or change that
digest. `GET .../rootfs` hashes the open regular artifact against the admitted
`imageDigest`, seeks and serves that same file, with a five-minute write deadline.
Artifacts must remain immutable while served. Guest-side hashing independently
checks the complete downloaded bytes before any installer invocation.

## Trusted bootstrap prerequisite

The authenticated boot/deployment mechanism must install the runner, the existing
`install.py`, and this private root-owned file, for example `/run/fleet-bootstrap.json`:

```json
{
  "origin": "https://installer.example.invalid",
  "operationKey": "0123456789abcdef",
  "token": "<live boot bearer, exactly 64 lowercase hexadecimal characters>",
  "caFile": "/etc/fleet/installer-ca.pem"
}
```

Values must come from the admitted site's actual boot record and approved TLS
trust, not a manually fabricated operation. File mode is `0600`; all containing
directories, executables and the CA file must be root-owned and not writable by
group/other. Symlinks in these trusted paths are refused. The CA is public trust
material; the bearer is secret. Never embed the bearer in a public artifact,
HTTP boot script, kernel command line, console log, or checked-in example.
The existing HTTP boot capability is not a confidential provisioning channel:
hardware execution requires an authenticated boot/bootstrap path that does not
expose this bearer through legacy PXE. That integration is **not supplied here**.

Within that environment, with Python 3.11+, trusted TLS CA, systemd PID 1,
udev, the disk/bootloader utilities required by `install.py`, and enough RAM-backed
`/run` capacity for the rootfs (bounded to 8 GiB):

```sh
python3 -I /opt/fleet/runtime-install-delivery/run.py install \
  --bootstrap /run/fleet-bootstrap.json \
  --installer /opt/fleet/runtime-os-proof/install.py --erase-disk
```

The runner disables proxies and redirects, validates TLS with only the supplied
CA, fetches the fixed document and verified artifact, and rechecks the document
before invoking the existing installer. It writes canonical config and fixed
enrollment state in a private `/run` directory. Its generated callback POSTs the
receipt only to the fixed HTTPS URL with the same bearer, and succeeds only for
an exact durable acknowledgement matching operation, incarnation and receipt
hash. A malformed/missing acknowledgement fails the existing installer before
its poweroff request; it is not retried or converted into success. Installation
itself is never retried by this runner. Files are removed on normal/error exit;
they reside in volatile `/run` if poweroff terminates the process first.

`install.py` remains responsible for disk selection, actual writing/readback,
new SSH host key, receipt emission and final `systemctl poweroff` (never reboot).
The site receipt store retains the enrolled host key. The worker separately
observes Off, withdraws boot authority, transitions the network, starts disk boot
and verifies the runtime while leaving it On. No console marker substitutes for
the authenticated receipt. This adapter neither performs nor proves those later
effects.

## Focused validation

The additive boot increment is described in [installer ISO qualification](ISO.md).

```sh
go test ./internal/site/redfishwork -run 'TestRuntime(Installer|Enrollment)' -count=1
python3 -m unittest discover -s hack/runtime-install-delivery -p 'test_*.py' -v
```

Tests exercise configuration/identity mismatches, expired/closed/stale-fence
admissions, live-authority failures and revocation during delivery, artifact
replacement, private guest files, bounded downloads, redirect refusal, exact
durable acknowledgement and invocation of the existing installer. Guest disk
effects are mocked; these tests are not hardware qualification.

The [Go disposable acceptance harness](acceptance-vm/README.md) exercises isolated
firmware network boot and records synthetic-network evidence separately from
production admission and IPAM.
