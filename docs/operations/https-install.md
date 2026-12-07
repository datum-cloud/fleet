# HTTPS OS install

A staff member creates one `DeviceInstallation` for a free, Active physical
server. The [hardware cell site](site-execution.md#hardware-cell-deployment)
installs the pinned OS image on the named disk by booting the server once
over UEFI HTTPS. The installation reaches `Succeeded` only when the installed
OS's first boot reports back and the report matches what was admitted:
the server, the disk, the image and UEFI boot.

The admission rules, the window API, `config.json` and the first-boot report
are frozen in the [HTTPS install contract](../development/https-install-contract.md).
Neither the site nor the boot endpoint is configured with a server's or a
site's address: see [The boot endpoint](#the-boot-endpoint).
This guide covers the site side: what the worker does, what the site needs,
and what has been tested.

## Status

| Piece | State |
| --- | --- |
| Site worker, its refusals and undo | Built; unit tested with a fake BMC and a fake boot endpoint, including `-race` |
| Site configuration | Built; unit tested; the hardware site render validates |
| Boot endpoint window client (slice B) | Merged. The site uses the endpoint's evidence client |
| Installer (slice C) | Merged; in the lab it boots over HTTPS, fetches the pinned image from the public mirror and writes the target disk |
| Lab BMC UEFI mode | Built; its self-tests pass in the UEFI image, and `virt-fw-vars --set-boot-uri` was run on Debian's `OVMF_VARS_4M.fd` |
| Simulated acceptance (`https-install`) | Passes in CI: the positive install and all six negatives (see [What has run](#what-has-run)) |
| Real hardware | Not run |

## The sequence

The site runs the install as eight journaled steps. Each step is written to
the journal before its effect, so a site that restarts mid-step observes the
step instead of repeating it. A precondition that fails stops the step before
it sends anything.

| # | Step | Effect |
| --- | --- | --- |
| 1 | `install-record` | Reads only. Records the boot settings to restore and the MACs the window will serve |
| 2 | `install-window` | Opens the install window at the boot endpoint with a fresh report token, and keeps the endpoint instance that answered in the window record |
| 3 | `install-arm` | One ETag-guarded PATCH: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri` set to the boot URL. Its journal entry pins the endpoint instance |
| 4 | `install-power-on` | `Reset On`, read back for up to 10 seconds, then waits for the installer to report `written` and the server to power off |
| 5 | `install-restore` | One ETag-guarded PATCH clearing the override and the URI, then reads it cleared twice over a minute |
| 6 | `disk-power-on` | `Reset On`. The firmware boots the boot entry the installer wrote. A resumed worker counts it sent only if the server is on |
| 7 | `install-report-verified` | Waits for the first-boot report, received after the disk power on, and verifies it against the admitted inputs |
| 8 | `install-close` | Closes the window. The site store keeps no token after this |

The server ends powered on, running the installed OS. The evidence also
names the `BootNext` and `BootOrder` the restore left, as `Boot####` names or
a digest.

Before the arm and before each power on, the worker reads the window again.
It sends nothing if the window is gone, closed, on another endpoint instance
than the one the arm journaled, or already holds a first-boot report.

### Refused before anything is sent

The site refuses the install, and the installation ends `Failed` with the
reason, when any of these holds:

- the site is not configured for HTTPS install;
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
- the boot endpoint refuses the window (`MediaWindowRefused`). Its 409
  covers a live window that already holds the Device or one of its boot
  MACs, an installer digest it does not serve and an endpoint with no room,
  and its 501 an endpoint with installs off;
- the boot settings changed or the server powered on between the read and
  the arm;
- the BMC reports no ETag, or refuses the conditional arm although nothing
  changed, as a BMC with a weak ETag does;
- the worker starts more than 2 minutes, the install's start window, after
  admission with nothing journaled (`Stale`).

### Failure, undo and restart

On any failure after the window opens, the site closes the window. If it
armed the override and the restore is not done, it sends the restore again,
which clears the override only if the settings are still the ones it set. A URI the BMC stored with a different
case or an explicit default port still counts as its own. **It never changes
power.** If the override or the window cannot be shown cleared and closed,
the `Failed` message says so.

The worker fails when:

- the installer reports `failed:<code>`;
- the fetch window, 20 minutes, ends with no installer running. The message
  says whether the config was never received or was consumed by a transfer
  that failed;
- the endpoint takes a first-boot report before the disk boot;
- the window closes;
- the endpoint restarts and loses the window;
- the server stays off without `written`;
- the report does not match;
- the deadline passes, 60 minutes for a staff install.

Once the first-boot report is verified, the install succeeds. If the window
then will not close after three tries, the evidence records
`install-close failed; the window expires on its own` and the install still
succeeds.

The worker does not compare the endpoint's clock with the site's to order the
report after the disk boot. A report taken before the disk power on fails the
window check the site makes just before sending it. The endpoint's report
time must fall within the 60-minute report deadline, with 1 minute of clock
skew allowed, the same skew custody allows. A report stamped later fails with
"the first-boot report was received after the report window's deadline".

The site store lives in memory. After a site restart the journal is gone:

- If the handoff already carries this assignment's result, the site adopts
  it and runs nothing.
- If the endpoint still holds the operation's window, the rerun ends
  unproven. An earlier process may have begun the install. The rerun closes
  the window and clears an override that is still the install's, and never
  powers the server on.
- If neither survives, a start more than 2 minutes after admission is
  refused as `Stale`.

One case remains. If the site and the endpoint both restart inside the
2-minute start window, after the installer finished and the restore ran, the
rerun finds a server that looks untouched and installs again. This is not
expected on real hardware, where writing the image takes longer than 2
minutes. A site store that survives a restart would close it.

The site Deployment uses `Recreate`, so any change to it restarts the site
and drops its journal. Roll it while no install runs.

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
| ConfigMap `fleet-site-https-boot-root` | `root.pem` | The boot root, mounted at `/etc/fleet-https-boot/root.pem` |
| Secret `fleet-site-https-boot-token` | `token` | The endpoint's evidence token, 32 to 4096 non-space characters, mounted at `/var/run/fleet/https-boot/token` with mode `0400` |
| ConfigMap `fleet-site-delivery` | `methods` | `[{"method":"NetworkBoot"}]` |

The six `FLEET_HTTPS_*` keys are all or none. A partial set stops the site at
start and names the missing keys. A hardware site also refuses
`FLEET_HTTPS_BOOT_DEVICE`, `FLEET_HTTPS_BOOT_SOURCE` and
`FLEET_HTTPS_BOOT_TRUST`, which belong to the
[diagnostic](https-boot-diagnostic.md), so a site that still sets any of them
no longer starts. `envFrom` turns every key of `fleet-site-https-boot` into
a variable, so that ConfigMap holds the six settings and nothing else. The
site reads the token once at start and refuses to start, naming the Secret
and key, if it is missing or malformed.

The enrollment names no install setting. A site with the settings above
installs any Device it enrolls, once staff create the installation, and
never names the address the server connects from. An enrollment that still
carries the removed `httpsInstall` field stops the site at start with
`the enrollment field httpsInstall is removed`:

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
      }
    }
  }
}
```

Before the first install on a server:

1. Enroll the boot root in the server's `Boot.Certificates`.
2. Turn Secure Boot off.
3. Power the server off.

## The boot endpoint

`fleet-boot-https` takes no source address. `-allow` and `-evidence-allow`
are removed, and it refuses to start with either.

| Flag | Content |
| --- | --- |
| `-boot-address` | The IPv4 address firmware is armed with |
| `-loader`, `-loader-digest` | The loader file and its pinned `sha256:<hex>` |
| `-root` | The PEM root built into the loader |
| `-tls-cert`, `-tls-key` | The serving pair, which must chain to the root and name the boot address |
| `-listen`, `-evidence-listen` | The public boot listener and the evidence listener |
| `-evidence-token-file` | The evidence bearer token |
| `-installer-dir`, `-installer-digest` | The installer files and the pinned digest of their `SHA256SUMS`; installs are off without the digest |
| `-max-windows` | The most install windows live at once |
| `-health-file`, `-health-interval` | The serving certificate's health, for the readiness probe |

The public port answers any address. The loader is public, and a source with
no window gets 404 on every install route. The site worker may use either
listener: the evidence and window routes are served on both, behind the
bearer token.

What protects an install, now that no address is configured:

- **The window.** Install routes answer only while a staff installation's
  window is open: one per Device, at most `-max-windows` live, a 20 minute
  fetch window, and no two live windows share a MAC.
- **The boot secret.** The endpoint mints 256 random bits for each window
  and returns them to the worker, which arms the BMC with the window's own
  loader URL:

  ```text
  https://<boot address>/boot/v1/b/<boot secret>/ipxe.efi
  ```

  Fetching that URL is the only request that pins a window to a source
  address. The secret is never logged; the journal, the result evidence and
  the BMC audit show the URL with `[redacted]` in its place, plus the
  secret's SHA-256.
- **The pin.** Every later request for the window, and the first-boot
  report, must come from the pinned address. Anything else is answered 404,
  as an unknown path is. The pinned address is in the window status, the
  endpoint's `window-pinned` event and the result's `firstBoot.from`.
- **The MAC list and the capability.** The next script is served only to
  the pinned source, for a MAC the window names. It carries a 256-bit
  capability, and the kernel, the initrd, the single-use config and the
  installer status need it.
- **The report token.** The first-boot report must carry the token the
  config delivered, compared in constant time.
- **The installer's system-UUID check.** The installer writes nothing unless
  the machine's DMI UUID is the admitted one.
- **The evidence bearer token.** Opening, reading and closing windows needs
  it. A request without it gets 401 whether or not the window exists.
- **The pinned installer and loader digests**, and TLS to a certificate
  that chains to the root built into the loader.

A caller on the internet who knows a boot MAC, and does not hold the boot
secret, gets 404 on every install route, pins nothing, receives no
capability, config or report token, and cannot stop the real server's
install. The [contract](../development/https-install-contract.md#what-a-caller-without-the-secret-can-do)
has the full account.

**Nothing in front of the boot port may rewrite the client address.** The
pin is the source address the endpoint sees. Behind a load balancer or NAT
that substitutes its own address (SNAT), every caller looks like one
source: once a server pins its window, anything else arriving through that
translator is treated as the pinned server, and `firstBoot.from` on every
result names the translator instead of the server. Expose the boot port
with the client address preserved, for example a pass-through load balancer
or a Service with `externalTrafficPolicy: Local`, and check that
`firstBoot.from` on a first result is the server's own egress address.

Upgrade the endpoint and the site workers together. A worker and an
endpoint on different sides of this change refuse each other at the window
step with "the install window was requested and its outcome is unknown",
before anything is sent to a BMC.

### The endpoint client

`newInstallEndpoint` in `cmd/fleet-multiplane/httpsinstall.go` builds the
endpoint's evidence client from the `FLEET_HTTPS_BOOT_*` settings, pinned to
the boot root and the boot address. An endpoint with installs off answers
501, which the client maps to `ErrInstallsOff`; the worker refuses the
install before any effect.

## Tested offline

```sh
go test -race ./internal/site/redfishwork -run HTTPSInstall
go test ./internal/site/... ./cmd/fleet-multiplane
./hack/validate-hardware-site-render.sh
```

The worker tests drive a fake Redfish BMC and a fake boot endpoint. They
cover:

- a full success, proven by custody's evidence checks, including an
  installer that reorders the boot entries and a BMC that serves its ETag
  only as a header;
- a refusal before effect for each precondition above, including a stale
  ETag, a 412, a weak ETag, the server powered on before the arm and an
  endpoint with installs off;
- a rerun after a site restart, which ends unproven and undoes, and a late
  fresh start, which is refused as stale;
- a resume after an endpoint restart, which never re-arms or powers on;
- a lost power-on response that is observed, and a power state reported
  late;
- a lost window-open response;
- a first-boot report taken before the disk boot;
- a BMC that normalises the stored URI;
- failures with undo and no power change: an installer failure, the fetch
  window passing with the config not received or consumed, the endpoint
  restarting, each report mismatch and the deadline.

The lab BMC's self-tests, BIOS and UEFI mode, run without the BMC image, and
CI runs them:

```sh
./hack/redfish-lab/self-test.sh
```

## Simulated acceptance: `https-install`

One staff `DeviceInstallation` installs the pinned Debian image on lab
target A, a q35 OVMF machine with a target disk and a decoy disk, then the
negatives run. Run it in CI or locally:

```sh
gh workflow run multiplane-acceptance.yml --ref <branch> -f mode=https-install
task multiplane:https-install-acceptance
```

`run.sh --redfish --https-install` brings up the Redfish-mode topology with:

- the cell site in hardware mode, from `config/site/redfish/https-install`;
- the UEFI lab BMC and a site runtime with OVMF;
- a provider identity, `install-staff`, that may create a
  `DeviceInstallation`.

Before the site is published, `hack/multiplane/https-install-prepare.sh`
builds this run's lab root, endpoint, loader and installer. It also creates
the site's enrollment, BMC and SSH credentials, install settings and
evidence token in the cell. `FLEET_HTTPS_INSTALL_NEGATIVES` narrows the
negatives; it defaults to all six. A failed phase writes the lab's logs to
`evidence/https-install`, with long tokens masked in the printed tails.

| Phase | Proves |
| --- | --- |
| `install`, `verify` | `Succeeded` only from the report; `firstBoot.rootDiskSerial` is the target; the decoy's digest is unchanged; the override is cleared; two boot PATCHes and two power-ons, no other reset; no window record left |
| `neg-already-on` | Server On: `Failed` because the server is not powered off; nothing sent |
| `neg-not-enrolled` | Root not in `Boot.Certificates`: `Failed` because the certificates do not hold the boot root; nothing sent |
| `neg-firmware-trust` | BMC lists the root but the firmware is not given it: the endpoint serves no loader, and the install fails when the 20-minute fetch window expires with its config not received; both disks unchanged |
| `neg-wrong-uuid` | Guest SMBIOS UUID differs: `Failed` with the installer's `system-uuid-mismatch`; both disks unchanged |
| `neg-endpoint-restart` | Endpoint restarted once the installer has posted `started`: `Failed` because the endpoint lost the window |
| `neg-site-restart` | Site container restarted once the installer has posted `started`, its store empty: `Failed` with the outcome unknown, one arm. The lab stops the container alone, since its Pod also holds the target VM and the endpoint |

Before installation, preflight checks the runtime tools and runs the disk probe against two small synthetic ext4 filesystems: one with both report files present and one with both absent. This catches missing runtime dependencies and incompatible filesystem-tool output before booting a target. The HTTPS lab image includes Python for this probe.

Each negative must fail for its own cause: the phase checks the worker's failure message, not only `Failed`, since about fifteen refusals share the `TargetUnsupported` reason. In the two restart negatives the installer keeps running after the site fails the install, so it writes the target, has `written` refused, disarms the disk and halts. The lab does not power the target off until it has settled on its own, then requires the target disk's digest to have changed and a Debian root to be readable on it. It reads that root with `debugfs` and requires both `/etc/fleet/report.json` and the first-boot report unit link to be absent. Only an explicit missing-path response proves absence; copy failures, read errors and ambiguous output fail the check. The decoy must be unchanged and the override cleared. The endpoint must log exactly one target request after the fault: the refused `written` status, logged as `other`. Any further request, including a refused report logged as `other`, fails the check. The restart negatives do not assert window closure from the site's store, because restarting the site empties that store.

Before each negative, target A is powered off and its disk is emptied again, so every negative starts from the same blank target as the positive install. Otherwise firmware would boot the installed OS, which writes its own disk. A negative counts only the BMC requests made between its fault and the install's end.

The lab pieces:

- **BMC.** The [lab BMC](redfish-lab.md) with `FLEET_LAB_FIRMWARE=uefi`
  serves:
  - a UEFI boot override with an ETag;
  - `HttpBootUri`;
  - `Boot.Certificates`, passed to OVMF on `etc/edk2/https/cacerts`;
  - `SecureBoot`;
  - two NVMe drives with fixed serials;
  - libvirt DHCP with no boot options.
- **PKI and endpoint.** `hack/https-install-lab/` generates an RSA lab root
  and runs the endpoint on the lab bridge, `192.168.77.1`, inside the site
  runtime. The endpoint serves the leaf certificate alone, as staging does.
- **OS image.** The installer trusts only the system CA bundle for the
  image, as on a real server, so it fetches the pinned image from
  `cloud.debian.org` itself. A mirror signed by the lab root is refused,
  by design.
- **Image egress.** The site runtime drops everything a target forwards off
  the bridge except to the boot Service. With the `fleet-lab-image-egress`
  ConfigMap, which the prepare script creates from the pin, it also admits
  TCP 443 to any public address. It drops every private, shared, loopback,
  link-local and multicast range first. The mirror's redirector picks a
  backend per request, so an address list resolved once does not hold for
  every download. `FLEET_LAB_IMAGE_EGRESS=pinned` admits only the
  addresses the mirror and its redirects resolve to when the runtime
  starts, and logs them in the run's evidence.
- **Target DNS.** Targets resolve names through the bridge's dnsmasq,
  which forwards every query to the Pod's DNS server
  (`FLEET_LAB_TARGET_DNS=pod`). DNS is not filtered: a target can resolve
  cluster Service names. It cannot connect to the private addresses they
  resolve to.
- **Egress check.** Before the install, the `egress` phase fetches the
  image from a bridge address. It also proves the bridge still drops plain
  HTTP to the mirror and HTTPS to the cluster API and cluster DNS Service
  addresses. In pinned mode it also proves HTTPS to any other public
  address is dropped.
- **Store probe.** The negatives read the site store through a loopback
  probe that only the `--lab-store-probe` flag turns on. It is a flag, not
  an environment variable, so no ConfigMap loaded with `envFrom` can turn
  it on at a real site.

A report from another source carrying the right token is not run here. The
lab's view of the site store never includes the report token, so no lab
step can forge one. The endpoint's unit tests own that case, and the race
between two sources for one window's pin.

The lab endpoint and the lab enrollment name no target address. `verify`
fails unless the endpoint's log shows it pinned the window to target A's
address and then served that address the window's loader URL, the one that
carries the boot secret. No next script may be served before the pin.

While the window is open and unpinned, `install` asks the endpoint for
target A's next script from the site runtime, a source that knows the boot
MAC and not the boot secret. `verify` fails unless every such request got
404, the endpoint recorded each as an unknown path, and at least one
arrived before the pin. The install must still succeed.

The failure diagnostics strip boot secrets and capabilities from every
console and BMC log before writing it to the evidence directory.

### What has run

The mode passes in CI (`multiplane-acceptance.yml`, `mode=https-install`).
The positive install reaches `Succeeded` from the first-boot report. Each
negative fails with its own message:

| Negative | Message | Target disk |
| --- | --- | --- |
| `neg-already-on` | the server is not powered off | unchanged |
| `neg-not-enrolled` | the firmware boot certificates do not hold the boot root | unchanged |
| `neg-wrong-uuid` | the installer failed before writing the disk: `system-uuid-mismatch` | unchanged |
| `neg-firmware-trust` | the fetch window ended with no installer running: its config was not received | unchanged; no loader served; failed 20 to 25 minutes after admission |
| `neg-endpoint-restart` | the boot endpoint restarted or lost the install window; the outcome is unknown | **written**, then disarmed |
| `neg-site-restart` | the boot endpoint already holds this operation's install window; the outcome is unknown | **written**, then disarmed |

In both restart negatives the installer keeps going after the site has failed the install:

1. It downloads the image and writes the target disk.
2. It posts `written`, which the endpoint refuses because the window is gone.
3. It removes the first-boot report's config and unit link from the installed root, then halts.

The server stays powered on, halted, and nothing powers it off. The decoy is unchanged, the boot override is cleared, no further target request arrives after the refused `written` status. Window closure is not independently verified in these negatives. On real hardware, plan for a server left on with a written but disarmed disk after either restart. The lab does not check the firmware boot entries the installer removes.

The restart negatives fault about 60 seconds after admission. A site process that comes back more than 2 minutes after admission (`HTTPSInstallStartBy`) refuses the install as stale before the worker runs, so nothing closes the window or clears the boot override. The lab has not exercised that case.

The positive install's phases, from the window opening, in three runs:

| Phase | Elapsed |
| --- | --- |
| Installer started | 54 to 59 seconds |
| Image written | 3.4 to 4.5 minutes |
| Installed OS boots from disk | 4.4 to 5.5 minutes |
| Report verified | 4.7 to 5.7 minutes |

The bounds the worker enforces:

- An install that has journaled nothing must start within 2 minutes of admission (`HTTPSInstallStartBy`). The worker opened the window within seconds.
- The 20-minute fetch window fails an install only if its installer never started.
- The report window, and the whole install, end 60 minutes after admission.

The `evidence` phase records this timeline and each negative's message in
`evidence/https-install.json`, from the site journal and the endpoint's
request log.
