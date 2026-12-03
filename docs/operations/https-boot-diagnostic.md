# HTTPS boot diagnostic

`HTTPSBootDiagnostic` proves that one running staging Device can UEFI HTTP boot
a Fleet loader over verified HTTPS and return to its installed OS. It installs
nothing, touches no disk and never records a successful commissioning.

## What one cycle does

The worker runs on the [running-host commissioning](running-host-commissioning.md)
binding and journals five steps. It never repeats a step it may have sent.

| Step | Redfish effect |
|---|---|
| `diag-record` | None. Records the original `Boot` override, `HttpBootUri` (null, empty or absent), `BootNext`, `BootOrder`, power state and the loader service's delivery baseline. |
| `diag-arm` | One `PATCH`: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri`, guarded by `If-Match`. |
| `diag-shutdown` | One `GracefulShutdown`, then polls for `Off`. No forced power-off. |
| `diag-power-on` | One `On`, then polls the boot service for this boot's loader and marker. |
| `diag-restore` | One `PATCH`: `Disabled`, `None`, `UEFI` and the original URI form. |

The cycle passes only when the service saw the complete loader, then a marker
for one of the Device's MACs, both from the allowed source, after the
recorded baseline and after the power-on. A marker shows the loader ran. It
does not show the host came back; check the OS separately.

The restore checks override, URI, `BootNext` and `BootOrder` against the
record. A mismatch or a refused restore leaves the operation unknown and holds
the Device. Nothing retries a mutation.

Some boards refuse `HttpBootUri: null`. Fleet clears with an empty string on
the MSI `CX171-S4056`, and on any board whose original URI was already an
empty string.

## Trust

The loader is iPXE v2.0.0 built from source with one embedded script and one
trusted root. It has no HTTP, TFTP or file download, no SAN boot and no EFI
image loading. See [the build](../../build/boot-https.Dockerfile) and
`hack/boot-https/build-loader`, which builds twice without cache and refuses
different outputs.

Firmware must trust the same root, enrolled in the BMC's `Boot.Certificates`.
`FLEET_HTTPS_BOOT_TRUST` states which run this is:

- `UnenrolledControl`: the root must be absent. Firmware should refuse the
  loader, so no delivery is expected.
- `Enrolled`: the root must be present, compared by SHA-256 of its DER.

Enrolling the root is a person's step and is not automated.

## Worker configuration

| Variable | Value |
|---|---|
| `FLEET_HTTPS_BOOT_URL` | `https://<IPv4>/boot/v1/ipxe.efi` |
| `FLEET_HTTPS_BOOT_LOADER_DIGEST` | `sha256:<hex>`, equal to the plan's workload digest |
| `FLEET_HTTPS_BOOT_ROOT_FILE` | The PEM root built into the loader |
| `FLEET_HTTPS_BOOT_SOURCE` | The address firmware connects from |
| `FLEET_HTTPS_BOOT_TRUST` | `Enrolled` or `UnenrolledControl` |
| `FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN` | `https://<host>:<port>` of the evidence listener |
| `FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE` | The evidence bearer token |

The worker verifies the evidence listener's certificate against the loader
root and the boot address, whatever host it dials.

## Boot service

`fleet-boot-https` refuses to start unless the loader matches its digest and
the serving certificate chains to the built-in root with an IP SAN for the
boot address. It serves `HEAD` and `GET` of the loader and the marker to
allowed sources, answers everything else 404 and other sources 403, and keeps
the last 512 delivery records in memory. A restart loses them, and the worker
then reports the evidence lost rather than absent.

Firmware TLS stacks built without elliptic curves offer only DHE and RSA key
exchange. The boot listener therefore accepts RSA key exchange with AES-GCM
after the ECDHE suites; the evidence listener accepts ECDHE only.
