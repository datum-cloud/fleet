# HTTPS OS install

A staff member creates one `DeviceInstallation` for a free, Active physical
server. The [hardware cell site](site-execution.md#hardware-cell-deployment)
installs the pinned OS image on the named disk by booting the server once
over UEFI HTTPS. The installation reaches `Succeeded` only when the installed
OS's first boot reports back and the report matches what was admitted:
the server, the disk, the image and UEFI boot.

The admission rules, the window API, `config.json` and the first-boot report
are frozen in the [HTTPS install contract](../development/https-install-contract.md).
This guide covers the site side: what the worker does, what the site needs,
and what has been tested.

## Status

| Piece | State |
| --- | --- |
| Site worker, its refusals and undo | Built; unit tested with a fake BMC and a fake boot endpoint, including `-race` |
| Site configuration and per-Device opt-in | Built; unit tested; the hardware site render validates |
| Boot endpoint window client (slice B) | Not on this branch. A site configured for HTTPS install refuses to start until it is |
| Installer (slice C) | Not on this branch |
| Lab BMC UEFI mode | Built; its self-tests pass in the UEFI image, and `virt-fw-vars --set-boot-uri` was run on Debian's `OVMF_VARS_4M.fd` |
| Simulated acceptance (`https-install`) | Written; never run end to end. It stops with exit 3 and names what is missing |
| Real hardware | Not run |

## The sequence

The site runs the install as eight journaled steps. Each step is written to
the journal before its effect, so a site that restarts mid-step observes the
step instead of repeating it. A precondition that fails stops the step before
it sends anything.

| # | Step | Effect |
| --- | --- | --- |
| 1 | `install-record` | Reads only. Records the boot settings, the MACs the window will serve and the endpoint's instance |
| 2 | `install-window` | Opens the install window at the boot endpoint with a fresh report token |
| 3 | `install-arm` | One ETag-guarded PATCH: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri` set to the boot URL |
| 4 | `install-power-on` | `Reset On`, then waits for the installer to report `written` and the server to power off |
| 5 | `install-restore` | One ETag-guarded PATCH clearing the override and the URI, then reads it cleared twice over a minute |
| 6 | `disk-power-on` | `Reset On`. The firmware boots the boot entry the installer wrote |
| 7 | `install-report-verified` | Waits for the first-boot report and verifies it against the admitted inputs |
| 8 | `install-close` | Closes the window. The site store keeps no token after this |

The server ends powered on, running the installed OS.

### Refused before anything is sent

The site refuses the install, and the installation ends `Failed` with the
reason, when any of these holds:

- the site is not configured for HTTPS install, or the Device has no
  `httpsInstall.source` in the enrollment;
- the installation is not a staff (`serviceRequest`) install;
- the spec is not network boot only, names a boot network, carries bootstrap
  data, lists a firmware mode other than `UEFI`, or names other than one
  target disk by serial and one pinned `https` OS download;
- the image digest is not the installer digest the site is configured with;
- the server is not powered off;
- a boot override or an HTTP boot URI is already pending;
- the system does not boot in UEFI mode or does not offer `UefiHttp`;
- Secure Boot is on;
- the server's `Boot.Certificates` does not hold the boot root;
- the boot endpoint is unreachable, fails TLS verification, or serves another
  loader;
- the boot endpoint refuses the window (`MediaWindowRefused`). Its 409 also
  covers an installer digest it does not serve;
- the boot settings changed between the read and the arm, or the BMC reports
  no ETag.

### Failure, undo and restart

On any failure after the window opens, the site closes the window. If it
armed the override and has not restored it, it clears the override only if
the settings are still the ones it set. **It never changes power.**

The worker fails when:

- the installer reports `failed:<code>`;
- the config is not fetched within 20 minutes;
- the window closes;
- the endpoint restarts and loses the window;
- the server stays off without `written`;
- the report does not match;
- the deadline passes, 60 minutes for a staff install.

The site store lives in memory. After a site restart the journal is gone. If
the endpoint still holds a window for the operation, the rerun sends nothing
and ends unproven: an earlier process may have begun the install, and the
site cannot tell how far it got.

## Configuring a site

A hardware site with none of the settings below runs exactly as before and
offers no install. All of them are optional objects in the Deployment.

| Object | Key | Content |
| --- | --- | --- |
| ConfigMap `fleet-site-https-boot` (`envFrom`) | `FLEET_HTTPS_BOOT_URL` | The loader URL the BMC is armed with, e.g. `https://35.236.220.152/boot/v1/ipxe.efi` |
| | `FLEET_HTTPS_BOOT_LOADER_DIGEST` | `sha256:<loader>` |
| | `FLEET_HTTPS_BOOT_ROOT_FILE` | `/etc/fleet-https-boot/root.pem` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN` | The endpoint's evidence origin, e.g. `https://35.236.220.152:443` |
| | `FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE` | `/var/run/fleet/https-boot/token` |
| | `FLEET_HTTPS_INSTALL_INSTALLER_DIGEST` | `sha256:<installer SHA256SUMS>` |
| | `root.pem` | The boot root, mounted at `/etc/fleet-https-boot/root.pem` |
| Secret `fleet-site-https-boot-token` | `token` | The endpoint's evidence token, mounted at `/var/run/fleet/https-boot/token` with mode `0400` |
| ConfigMap `fleet-site-delivery` | `methods` | `[{"method":"NetworkBoot"}]` |

The six `FLEET_HTTPS_*` keys are all or none. A partial set stops the site at
start and names the missing keys. A hardware site also refuses
`FLEET_HTTPS_BOOT_DEVICE`, `FLEET_HTTPS_BOOT_SOURCE` and
`FLEET_HTTPS_BOOT_TRUST`, which belong to the
[diagnostic](https-boot-diagnostic.md). `envFrom` also sees the `root.pem`
key. Depending on the Kubernetes version, the kubelet either skips it with
an `InvalidEnvironmentVariableNames` event or sets it as one more variable,
which the site ignores. Either is expected.

Each Device opts in through the enrollment. `source` is the IPv4 address the
server's firmware, installer and installed OS connect from. It is the address
the endpoint pins the window to, so it must be unique per site:

```json
{
  "site": "cell-example",
  "devices": {
    "inventory/server-example-031": {
      "bmc": {
        "endpoint": "https://192.0.2.31:443",
        "systemID": "Self",
        "systemUUID": "00000000-0000-4000-8000-000000000031"
      },
      "ssh": {
        "endpoint": "198.51.100.31:22",
        "hostKey": "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
      },
      "httpsInstall": {
        "source": "203.0.113.22"
      }
    }
  }
}
```

Before the first install on a server:

1. Enroll the boot root in the server's `Boot.Certificates`.
2. Turn Secure Boot off.
3. Power the server off.

### The window client seam

`cmd/fleet-multiplane/httpsinstall.go` builds the endpoint client in one
place, `newInstallEndpoint`. It builds the existing evidence client from the
`FLEET_HTTPS_BOOT_*` settings and uses it once that client implements the
window API. Slice B adds those methods, and no site change is needed then.
Until it does, the seam returns an error, and a site configured for HTTPS
install refuses to start rather than run without one.

## Tested offline

```sh
go test -race ./internal/site/redfishwork -run HTTPSInstall
go test ./internal/site/... ./cmd/fleet-multiplane
./hack/validate-hardware-site-render.sh
```

The worker tests drive a fake Redfish BMC and a fake boot endpoint. They
cover:

- a full success, proven by custody's evidence checks;
- a refusal before effect for each precondition above, including a stale
  ETag and a 412;
- a rerun after a site restart, which ends unproven;
- a lost power-on response that is observed;
- a lost window-open response;
- failures with undo and no power change: an installer failure, the fetch
  window passing, the endpoint restarting, each report mismatch and the
  deadline.

The lab BMC's UEFI mode has its own self-test:

```sh
docker build --build-arg FLEET_LAB_FIRMWARE=uefi \
  --build-context upstream=<emulator> -f hack/redfish-lab/Containerfile hack/redfish-lab
docker run --rm --network none --entrypoint python3 <image> /opt/fleet-lab/test_adapter_uefi.py
```

## Simulated acceptance: `https-install`

`hack/multiplane/acceptance-https-install.sh STATE` runs on a Redfish-mode
multiplane topology. One staff `DeviceInstallation` installs the pinned
Debian image on lab target A, a q35 OVMF machine with a target disk and a
decoy disk, then the negatives run.

| Phase | Proves |
| --- | --- |
| `install`, `verify` | `Succeeded` only from the report; `firstBoot.rootDiskSerial` is the target; the decoy's digest is unchanged; the override is cleared; two boot PATCHes and two power-ons, no other reset; no window record left |
| `neg-already-on` | Server On: `Failed`, nothing sent |
| `neg-not-enrolled` | Root not in `Boot.Certificates`: `Failed`, nothing sent |
| `neg-firmware-trust` | BMC lists the root but the firmware is not given it: no delivery, `Failed`, both disks unchanged |
| `neg-wrong-uuid` | Guest SMBIOS UUID differs: the installer refuses, `Failed`, both disks unchanged |
| `neg-site-restart` | Site Pod deleted after power-on: never `Succeeded`, one arm |
| `neg-endpoint-restart` | Endpoint restarted after power-on: `Failed` |

The lab pieces:

- **BMC.** The [lab BMC](redfish-lab.md) with `FLEET_LAB_FIRMWARE=uefi`
  serves:
  - a UEFI boot override with an ETag;
  - `HttpBootUri`;
  - `Boot.Certificates`, passed to OVMF on `etc/edk2/https/cacerts`;
  - `SecureBoot`;
  - two NVMe drives with fixed serials;
  - libvirt DHCP with no boot options.
- **PKI and services.** `hack/https-install-lab/` generates a lab root, then
  runs the endpoint and an HTTPS mirror of the pinned image on the lab
  bridge, `192.168.77.1`, inside the site runtime.

A report from another source carrying the right token is not run here. The
lab's view of the site store never includes the report token, so no lab
step can forge one. The endpoint's unit tests own that case.

### What has run

Only the parts that do not need slices B and C have run:

- Both lab BMC self-tests passed, in an image built with
  `FLEET_LAB_FIRMWARE=uefi`.
- The default lab BMC image still builds, and its self-test still passes.
- The acceptance script ran without a topology. It exited 3 and listed what
  is missing.

The end-to-end run has not happened, and this mode is not in `run.sh` or
required CI.

### Missing pieces

Before this mode can run, these must exist. None of them is on this branch:

- **Slice B:** the evidence client's window methods and the endpoint's
  `-installer-dir`, `-installer-digest` and `-max-windows` flags.
- **Slice C:** `cmd/fleet-install` and `build/installer`.
- **Hardware-mode cell site.** A `config/multiplane` overlay that runs the
  cell's site in hardware mode, with the lab enrollment, these objects
  pointing at `https://192.168.77.1`, and target A's
  `httpsInstall.source` set to `192.168.77.10`:
  - `fleet-site-https-boot` (ConfigMap);
  - `fleet-site-https-boot-token` (Secret).
- **UEFI lab BMC in `run.sh`.** `run.sh` builds the lab BMC image with
  `--build-arg FLEET_LAB_FIRMWARE=uefi` and runs it with that variable set.
- **Site runtime image.** It carries `OVMF_CODE_4M.fd`, `mkfs.ext4` and
  `openssl`.
- **Provider identity.** One that may create a staff `DeviceInstallation`.
  The multiplane staff identity is forbidden to.
