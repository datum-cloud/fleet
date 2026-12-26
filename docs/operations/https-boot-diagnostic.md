# HTTPS boot diagnostic

`HTTPSBootDiagnostic` proves that one running test Device can UEFI HTTP boot
a Fleet loader over verified HTTPS. It installs nothing, touches no disk and
never records a successful commissioning. It does not prove that the host's
operating system came back; a person checks that.

## What one cycle does

The cell's site process runs the worker and journals five steps in its
memory. It never repeats a step it may have sent. The site's endpoint is
configured for one Device, named in `FLEET_HTTPS_BOOT_DEVICE`, and the
worker refuses any other. That Device needs no entry in the site's
enrollment: the worker reaches its BMC on the target the admitted snapshot
names, the BMC endpoint, system UUID, Redfish System ID and BMC TLS key, and
refuses a snapshot that lacks one before it reads a credential. A [hardware cell](site-execution.md#hardware-cell-deployment) does not serve
the diagnostic. A site that restarts mid-cycle forgets the journal: the
operation ends `Failed` at its deadline, and a person restores the boot
settings by hand, as described under [after a failure](#after-a-failure).

| Step | Redfish effect |
|---|---|
| `diag-record` | None. Records the original `Boot` override, `HttpBootUri` (null, empty or absent), `BootNext`, `BootOrder`, power state, Secure Boot and the boot service's delivery baseline. |
| `diag-arm` | One `PATCH`: `Once`, `UefiHttp`, `UEFI`, `HttpBootUri`. Sent only if a fresh read still equals the record, with `If-Match` set to that read's ETag. |
| `diag-shutdown` | One `GracefulShutdown`, then polls for `Off`. No forced power-off. |
| `diag-power-on` | One `On`, sent again for up to 2 minutes while the BMC answers HTTP 503, and only while a read shows the server off with this diagnostic's override armed. Then polls the boot service for this boot's loader and marker, then waits for firmware to consume the override. |
| `diag-restore` | One `PATCH`: `Disabled`, `None`, `UEFI` and the original URI form. Sent only if a fresh read still shows this diagnostic's own URI and override, with `If-Match` set to that read's ETag. Nothing is sent if nothing is pending. |

The cycle passes only when the service saw the complete loader, then a marker
for one of the Device's MACs, both from the worker's
`FLEET_HTTPS_BOOT_SOURCE`, after the
recorded baseline and after the power-on. The marker proves the loader ran.
It is not cryptographically bound to the loader, so anything at the Device's
address during the window could send it.

After the marker the loader asks the boot service for a next script, as it
does in an install. A diagnostic opens no window, so every try is answered
404. The loader tries 40 times with 185 seconds of pauses between the
tries, waits 10 more seconds and hands back to firmware: about 3 minutes
15 seconds after the marker. The delivery verdict does not wait for that.
It needs only the loader and the marker. The server stays in the loader for that
time, so it boots whatever is next in its boot order about 3 minutes 15
seconds later than the marker's record shows.

Run a diagnostic with the boot service scaled to one replica. The delivery
records are kept in each replica's memory, so with two replicas most runs
end failed or unknown for a reason that says nothing about the server; see
[the boot service](#boot-service).

### Other actors' boot settings

The worker writes only boot settings it owns. If anyone changes the override
or the URI after `diag-record`:

- Before the arm, nothing is sent and the operation ends `Failed`.
- Between the arm's read and its `PATCH`, the BMC refuses the `If-Match`, and
  the operation ends `Failed` with nothing applied.
- After the arm, the restore is not sent and the operation ends `Failed`.
  The other actor's settings stay in place, and the evidence
  never claims a restore.

A board that reports no ETag is refused before the arm. The test server's BMC sends one
and accepted `If-Match` on every `PATCH` in the HTTP test. Whether it refuses
a stale ETag has not been observed.

### Restore and settle

Firmware writes the consumed override back on its own schedule. On the test server it
wrote `Once` to `Disabled` about 2.5 minutes after `On`. The restore
therefore waits until the override reads consumed, or until the plan's bound
passes, and never races that write.

Firmware does not always write it back. On the MSI `CX171-S4056`, whose BMC
answers as AMI MegaRAC, the BIOS writes it back only sometimes, and an HTTP
boot that fetched the loader can still read `Once`. So `Once` after the
window shows neither that firmware skipped the override nor that it took
it. The firmware's DHCP vendor class tells the two apart by hand:
`HTTPClient` when it takes the HTTP boot override, `PXEClient` when it falls
back to its boot order. See [Override write-back on AMI
MegaRAC](https-install.md#override-write-back-on-ami-megarac).

After the restore, the worker re-reads the settings for one minute. Every read
must show the override disabled with no URI, and `BootOrder` and `BootNext`
byte for byte as recorded. Any difference ends the operation `Failed`.
Nothing retries a mutation or repairs a difference.

The evidence records the settle reads, the power state at their end, and
Secure Boot before and after. A host that was `Off` before the cycle ends
`On`, booted from its disk.

Some boards refuse `HttpBootUri: null`. Fleet clears with an empty string on
the MSI `CX171-S4056`, whose BMC names its manufacturer `MSI` or
`Micro-Star International Co., Ltd.`, and on any board whose original URI
was already an empty string. When the BMC refuses a clear with HTTP 400,
Fleet reads the settings again and, if they are still the operation's own,
sends the clear once more in the other form. A board whose manufacturer name
changes in a firmware update, and that refuses `null` with 400, is still
restored. If the second read no longer shows the operation's settings, for
example because the BMC applied part of the refused clear, Fleet sends
nothing more and reports the restore as refused, so the override may still
be armed. The evidence states both forms.

## Manual preflight and acceptance

A person runs these read-only checks before each run and repeats them after.

The worker reads the System's `BootOptions` itself. When they report UEFI
device paths and none is an HTTP boot over IPv4 on the server's NICs, HTTP
boot is off in the BIOS settings, and the diagnostic refuses with nothing
sent. It also refuses while the BMC reports a boot certificate firmware has
not taken yet (`CertificateDataIncomplete`). The diagnostic changes no
firmware setting: an HTTPS install or burn-in turns the setting on, or a
person does in the BIOS setup. A BMC that lists no boot options, or more
than the read's bounds, leaves the `httpBootAttribute` check below to the
person.

Do not create the `DeviceCommissioning` until every Before check is recorded
and passes. The request helper and admission enforce this:

- `hack/commissioning-request commission` prints a diagnostic only with
  `--preflight <record>`, a JSON record of every Before check below. A record
  for another Device, older than two hours, with a missing or unknown field,
  or with any failing check prints nothing.
- The helper ends the request's reason with `; preflight sha256:<digest>` of
  the record's exact bytes. Admission refuses a diagnostic whose reason does
  not end that way, with `PreflightNotRecorded`.
- Keep the record with the run's evidence. Its digest in the admitted
  operation is how a reviewer finds it.

```json
{
  "deviceUID": "<Device UID>",
  "recordedBy": "<person>",
  "recordedAt": "2026-12-04T15:00:00Z",
  "checks": {
    "secureBoot": "Disabled",
    "httpBootAttribute": "Enabled",
    "pendingBIOSSettings": 0,
    "bmcClockOffsetSeconds": 3,
    "hostClockOffsetSeconds": -2,
    "bootOverrideEnabled": "Disabled",
    "httpBootURI": "Empty",
    "bootOrder": [
      "Boot0000",
      "Boot0001"
    ],
    "bootNext": "",
    "hostOS": "Up"
  }
}
```

`httpBootURI` is `Empty`, `Null` or `Absent`. `httpBootAttribute` is
`NWSK006` on MSI boards. `bootOrder` and `bootNext` are what the After checks
compare against.

| Check | Before | After |
|---|---|---|
| Secure Boot | Off. The worker also refuses `Enabled` itself. | Unchanged |
| BIOS attribute `NWSK006` (IPv4 HTTP boot on MSI) | `Enabled` | Unchanged |
| Pending BIOS settings | Empty | Empty |
| BMC clock and host clock | Within a minute of UTC. A reset clock looks exactly like a refused certificate. | |
| Boot override, `HttpBootUri`, `BootOrder`, `BootNext` | Override `Disabled` with target `None`, none, `Cd`, `Pxe` or `Hdd`, no URI set; `BootOrder` and `BootNext` recorded | Override `Disabled` with target `None` whatever the preflight recorded, URI form as stated in the evidence; `BootOrder` and `BootNext` equal to the preflight record |
| Host OS | Up | Login prompt or SSH observed by a person |

For an `UnenrolledControl` run, acceptance is no loader delivery, the override
consumed, the settings restored, and at least one TLS handshake error from the
Device's address in the boot service log. The delivery records cannot tell
"firmware refused the certificate" from "firmware never reached the service";
the handshake error from that source is what shows firmware tried.

## After a failure

A diagnostic that cannot prove its outcome ends `Failed`, and custody frees
the Device. Nothing holds the Device, so check the server before the next
operation.

Read why first. The operation's `status.reason` and `status.message` name
the step the worker stopped in and, when it knows, the cause, for example
`the boot settings restore is unverified: someone else changed the boot
settings after the arm; they were left in place and not restored`, or `the
HTTP boot arm was sent and its outcome is unknown`. They never quote the
BMC's response.

Then a person reads the boot settings and Secure Boot and compares them with
the preflight record. If the override or URI is still pending, restore it by
hand: `Disabled`, `None`, `UEFI`, with `HttpBootUri: ""` on this board and
`If-Match` from the read.

## Trust

The loader is iPXE v2.0.0 built from source with one embedded script and one
trusted root. It has no HTTP, TFTP or file download, no SAN boot and no EFI
image loading. The root is built in twice: as the one trusted fingerprint
(`TRUST=`) and as a stored certificate (`CERT=`). The boot service sends only
its leaf, and iPXE completes a chain only from certificates it holds, so with
the fingerprint alone it refuses the leaf ("No usable certificates") and the
build turns off the download that would otherwise fetch an issuer. See
[the build](../../build/boot-https.Dockerfile) and
`hack/boot-https/build-loader`, which builds twice without cache and refuses
different outputs. Before the embedded script runs, iPXE asks the boot
service for `autoexec.ipxe` and `/autoexec.ipxe` over verified HTTPS. The
service answers 404 to both, and a test pins that.

`hack/boot-https/lint-diag-script` checks every command in the script,
including each one after `||` and `&&`, against exact forms, and refuses
anything else. `hack/boot-https/test-lint-diag-script.sh` runs in CI.

Firmware must trust the same root, enrolled in the BMC's `Boot.Certificates`.
`FLEET_HTTPS_BOOT_TRUST` states which run this is:

- `UnenrolledControl`: the root must be absent. Firmware should refuse the
  loader, so no delivery is expected.
- `Enrolled`: the root must be present, recognized
  [as the install does](https-install.md#preparing-the-server). The diagnostic
  is refused while [a removal of the root
  waits](https-install.md#removing-the-boot-root) for the server's next boot.
  When no loader was delivered, it reads the list again, and says when the BMC
  dropped the root at that boot.

For this diagnostic, enrolling the root is a person's step. The
[HTTPS OS install](https-install.md#preparing-the-server) enrolls it itself.

### What each stage verifies

| Stage | Chain to the root | IP SAN | Expiry |
|---|---|---|---|
| Boot service | At start and every 10 seconds | At start and every 10 seconds | At start, on every handshake and every 10 seconds |
| iPXE loader | Yes, rehearsed | Yes, rehearsed | Yes, rehearsed, using the host clock |
| OVMF firmware (rehearsal) | Yes | Yes | **No.** It accepted an expired leaf |
| AMI firmware on the test server | Unknown | Unknown | Unknown |

The boot service's expiry check does not make firmware reject an expired
certificate. Anyone holding the CA key, or the key of any leaf it ever
issued, expired or not, can serve a loader that firmware accepts, if they
can reach the Device's network path. Secure Boot is off, so that loader runs
any pre-OS code. The CA key lives in a cluster Secret. That is acceptable for
testing only; production needs name constraints, an offline or KMS-held
root and a shorter trust window.

## Worker configuration

| Variable | Value |
|---|---|
| `FLEET_HTTPS_BOOT_DEVICE` | The one Device the endpoint serves |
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
boot address and is within its validity. It serves `HEAD` and `GET` of the
loader and the marker to any source, answers everything else 404, and keeps
the last 512 delivery records in memory. It has no source address list:
`-allow` is removed and the service refuses to start with it. The loader is
public, and the worker counts only the records from its own
`FLEET_HTTPS_BOOT_SOURCE`. Any address can add records, so a flood can push
this boot's records out of the 512. A restart loses them too. Either way
the worker reports the evidence lost rather than absent.

The delivery records are the one thing the endpoint still keeps in a
process's memory. Install and burn-in windows are in the cluster's API and
every replica serves them; the records are not. The packaged Deployment
runs two replicas. A diagnostic passes only when one replica answered the
worker's first read, served the loader and the marker, and answered the
worker's later reads: about one run in four when connections are spread
evenly over two replicas. It never passes on records it cannot tie
together. When one of the worker's reads reaches the other replica it ends
with `the boot service lost its delivery records; the delivery is unknown`.
When the loader or the marker was fetched from the other replica it ends
failed, with `no complete loader delivery and marker from the server within
the bound` or `the loader was delivered but its marker never arrived within
the bound`, and that verdict says nothing about the server. To run a
diagnostic that means something, scale the Deployment to one replica for
its length and back afterwards. That is safe while installs and burn-ins
are in flight: the remaining replica serves their windows.

The diagnostic arms the public loader URL, which says nothing about any
install window. An [HTTPS install](https-install.md#the-boot-endpoint) arms
a per-window loader URL that carries a boot secret instead, and only a
fetch of that URL binds a window to a source address. That binding, like
`FLEET_HTTPS_BOOT_SOURCE` here, needs the endpoint to see each server's
real address: a load balancer or NAT in front of the boot port that
substitutes its own address makes every caller look like the same server.

The worker reads evidence from the evidence listener, which is meant to stay
in-cluster. A worker outside the cluster can instead read it on the boot
listener's public port, from any address. `-evidence-allow` is removed, and
the service refuses to start with it. The bearer token alone guards the
evidence routes there: a request without it gets 401 and nothing else, and
evidence reads are never recorded as deliveries. The worker's evidence
client offers ECDHE suites only, on either listener.

### Certificate rotation and expiry

The service re-reads the mounted pair every 10 seconds and logs one JSON
event per change:

| Event | Meaning | Effect |
|---|---|---|
| `certificate-rotated` | A new pair passed the checks and is served | None |
| `certificate-rejected` | A new pair failed the checks, or the files are unreadable. The last good pair is still served | The pod is not ready until a good pair arrives |
| `certificate-invalid` | The served pair no longer passes, for example past its `NotAfter` | Handshakes are refused and the process exits. The restart refuses to start until a valid pair is mounted, which shows as a crash loop |

The readiness probe is `fleet-boot-https probe`. It reads the health file the
service writes every 10 seconds under `-health-file` and opens no
connection. Routine probes therefore add no TLS handshakes to the logs, and
handshake errors in the log come from real clients.

### TLS

Firmware TLS stacks built without elliptic curves offer only DHE and RSA key
exchange. The boot listener therefore accepts RSA key exchange with AES-GCM
after the ECDHE suites; the evidence listener accepts ECDHE only.

## Image

`publish.yml` builds `ghcr.io/datum-cloud/fleet-boot-https` from
`build/boot-https.Dockerfile`. The loader embeds one public root and one
boot address, and the installer and burn-in image carry the same root, so
one image serves one environment. Each publish line therefore has its own
root and address, and neither names an environment:

| Published from | Root | Address, a repository variable |
|---|---|---|
| A push to `main` | `build/boot-https/roots/main.pem` | `BOOT_HTTPS_ADDRESS` |
| A release tag (`v*`) | `build/boot-https/roots/release.pem` | `BOOT_HTTPS_RELEASE_ADDRESS` |

A root is the public certificate of the boot CA of the environment that
follows that line, committed without its key. No address is committed.
`hack/boot-https/publish-inputs <git ref>` picks the pair and is the first
boot step of a publish run. It fails, naming the file to commit or the
variable to set, when the line's root is not committed, holds a key or more
than one certificate, or when its address is not an IPv4 address. It also
fails when both lines have the same root or the same address, so a release
never trusts or calls the environment that follows `main`. A run that fails
there publishes no boot image, no site image and no bundle. It still pushes
the manager, portal plugin and telemetry images, which do not wait for the
boot check; no bundle names them, so no deployment takes them. Nothing builds
against a placeholder, and a pull request builds the image against a
throwaway root and pushes nothing.

A boot CA is self-signed, and its common name is
`fleet-boot-https-<name>-ca`, with lowercase letters, digits and hyphens in
`<name>`. A site recognizes a root of an earlier build by that name, so a root
with another name could not be removed from servers later.

To publish releases for an environment, commit its boot CA's certificate as
`build/boot-https/roots/release.pem`, record its fingerprint below, and set
`BOOT_HTTPS_RELEASE_ADDRESS`:

```sh
openssl x509 -in build/boot-https/roots/release.pem -noout -subject -dates
openssl x509 -in build/boot-https/roots/release.pem -outform DER | shasum -a 256
gh variable set BOOT_HTTPS_RELEASE_ADDRESS --body 203.0.113.20
./hack/boot-https/check-root-fingerprints
BOOT_HTTPS_ADDRESS=203.0.113.10 BOOT_HTTPS_RELEASE_ADDRESS=203.0.113.20 ./hack/boot-https/publish-inputs refs/tags/v1.2.3
```

The addresses above are documentation addresses. Every environment that
follows one line gets that line's root and address, so two environments
with different boot CAs or boot addresses cannot both follow release tags.

The root of the `main` line is the `ca.crt` of the `fleet-boot-https-ca`
Secret in the control plane of the environment that follows `main`,
exported without its key:

| Field | Value |
|---|---|
| Valid | 2026-12-03 22:30:28 UTC to 2036-11-30 22:30:28 UTC |
| SHA-256 of DER | `ec5ca52f056ae090c822b0ba245c28a80c400d9ea9fe7c2a1265b8ea04f06117` |

The root of the release line is the `ca.crt` of the same Secret in the
control plane of the environment that follows release tags:

| Field | Value |
|---|---|
| Valid | 2026-12-10 16:36:36 UTC to 2036-12-07 16:36:36 UTC |
| SHA-256 of DER | `c1ce64ee4d061b1813d80a6851d234617d10677d63977c1997195c8beb0a1efb` |

`hack/boot-https/check-root-fingerprints` fails unless every committed root
has a `SHA-256 of DER` row in this section and every row has a root.

Changing this file changes the loader, the image and the firmware
enrollment.

The loader stage always runs as `linux/amd64` with the Debian snapshot's
native gcc, whatever the build host or image platform, so every image and
every builder carries the same x86-64 loader. The loader lists its toolchain
in `TOOLCHAIN`. An arm64 host builds that stage under x86-64 emulation, which
needs a reliable emulator: qemu-user 7.0 crashed gcc at random here, so use
Rosetta, a newer qemu or an amd64 host.

`hack/boot-https/check-image-build <root> <address> <dir>` builds the whole
image for both platforms twice without cache and fails unless both builds
have the same image digest and the same files, every platform carries the
same loader and no earlier generation is carried. CI
runs it on every change against a throwaway root from
`hack/boot-https/fixture-root`, whose key is deleted as it is made. That root
is never a boot root and its loader is never served. CI builds it for the
documentation address `203.0.113.10`. CI runs the two builds at once on
separate runners, each with a build number as a fourth argument, and
`hack/boot-https/compare-image-builds <dir>` then compares what both recorded.

### Boot files of earlier builds

An image holds the boot files of its own build and of the builds published
before it on the same line, so an endpoint on a newer build still serves a
window opened under an older one. How the endpoint uses them is in
[a rollout to another image](https-install.md#a-rollout-to-another-image),
and the layout is in
[the boot files of earlier builds](https-install.md#the-boot-files-of-earlier-builds).

| Build argument | Default | Content |
|---|---|---|
| `BOOT_GENERATIONS` | `3` | How many generations the image holds, its own included. `1` carries nothing |
| `PREVIOUS_IMAGE` | `scratch` | The image to carry earlier generations from, by digest. `scratch` carries nothing |

A publish run sets `PREVIOUS_IMAGE` itself.
`hack/boot-https/previous-image` resolves the image published before on the
same line to a digest: the image tagged for `main` on a push to `main`, and
the image of the nearest earlier release tag on a release tag. It names
that image only after verifying its build record, described under
[the build record of a previous image](#the-build-record-of-a-previous-image),
and fails the run when an image of the same generation history has none.
It prints `scratch` for a first build. Any other registry failure fails
the run rather
than publish an image that carries nothing. A pull request and a local
build name no previous image and carry nothing.

`hack/boot-https/carry-generations` runs in the image build, with the
previous image mounted read-only. It:

- lists the build's own generation first. Its digests are computed from
  the build's own files and do not depend on what is carried;
- checks every generation the previous image lists, its own and the ones
  it carried, against the digests they are filed under, and fails the build
  on any mismatch, any missing file and any index it cannot read. A carried
  file is never trusted by its name;
- carries nothing when the previous image has no index, which is how an
  image from before this layout reads, or when the previous image was built
  for another boot root or boot address. A loader or an installer built for
  another root or address trusts or calls another endpoint, so it is never
  served;
- keeps the newest generations up to `BOOT_GENERATIONS`, drops the rest,
  and stores each distinct loader, installer and burn-in image once;
- carries the license folder of every generation it keeps, as the image
  that built that generation shipped it, into
  `/usr/share/doc/fleet-boot-https/previous/<loader>/<installer>/<burnin>/`,
  and fails the build when the previous image lacks the folder of any
  generation it lists;
- writes `/usr/share/doc/fleet-boot-https/BOOT-FILES.tsv`, which lists
  every file under `/boot` with its SHA-256 and the license folder that
  covers it.

`hack/boot-https/check-boot-notices` then fails the build when a file
under `/boot` has no entry in `BOOT-FILES.tsv`, its SHA-256 differs, or
its license folder lacks a notice it lists, its source offer, the
iPXE source for a loader or the Debian source list for an installer or
burn-in image. `check-image-build` runs it again on the exported image.
`hack/boot-https/test-check-boot-notices.sh` covers it.

The carried files are copied byte for byte with fixed times, so two builds
of one commit against one previous image have the same digest.
`check-image-build` builds without a previous image, and also fails unless
the image lists exactly its own generation and carries no other.
`hack/boot-https/test-carry-generations.sh` covers the script: the first
build, an image from before this layout, the limit, each kind of mismatch
and a change of root or address.

Publish runs on one line run one at a time, so each build carries from
the image the run before it pushed. There are two lines: main, and the
releases, which share one queue although every release tag is its own
ref. When several runs of a line wait, only the newest waiting run is
kept and the superseded ones publish nothing. On main the next run
carries from the last image that was published. A release carries from
the nearest earlier release, so a release whose earlier release has no
image fails its run instead of publishing an image with no earlier
generation: run the earlier release's publish again, then the later one.
Only a first build carries nothing: a release with no release before it,
a publish over an image of another
[generation history](#the-build-record-of-a-previous-image), and a publish
from main when the registry has no image tagged for `main`.

#### The build record of a previous image

A publish run records the boot image it published. After
`published-digests` has read and checked the image by its digest, the
`attest-boot-https-image` job makes a GitHub build provenance attestation
for that digest. The record is signed for the identity of the run: this
repository, the publish workflow and the ref it ran on. GitHub keeps it,
apart from the image and the registry. The job has permission to write
that record and read the registry, and nothing else, and no bundle is
published without it. Just before it makes the record it reads the run's
tag again, and makes none when the tag no longer names the digest that was
checked.

The next run of the line asks for the record before it carries anything.
`previous-image` runs `gh attestation verify` on the digest it resolved,
and requires a record signed for the publish workflow of this repository,
on a GitHub-hosted runner, on the same line: `refs/heads/main` for main,
and the earlier release's own tag for a release. With no such record the
run fails, names the image, and publishes no boot image, no site image and
no bundle. Nothing is carried from an image that was not verified, and no
setting skips the check. The job that runs it may read build records and
can write nothing.

What the check proves: a run of this repository's publish workflow, on
that line, published an image, read it back by this exact digest, checked
its files, and recorded the digest. Whoever can write to the registry
cannot make that record, so an image this workflow did not build on that
line is refused.

What it does not prove:

- that the source the run built was good. A commit merged to `main` is
  trusted as before;
- that a release was reviewed. On the release line the record proves a
  publish run on that tag. It does not prove the tagged commit was
  reviewed or is on `main`, so it is only as strong as the repository's
  control over who may create release tags;
- that the image under the tag is the newest. A record binds a digest,
  not a tag. Whoever can write to the registry can point a line's tag
  back at an older image this workflow built on that line. That image
  passes, and the next build carries its generations, which rolls the
  carried generations back;
- that the image is the one the run's build step pushed. The digest is
  read from the registry a few jobs after the push, by the run's own tag.
  An image put under that tag in between would be recorded, if it also
  passed `published-digests`. Reading the tag again just before the
  record narrows this to the time between the push and that first read,
  and does not close it. Closing it needs the shared publish workflow to
  output the digest it pushed;
- anything about each carried file on its own. The record covers the image
  as a whole. `carry-generations` still checks every file against the
  digests the image lists, which catches damage but, alone, not an image
  replaced with a consistent one;
- anything to a site or an endpoint. Only the publish run reads the
  record. A deployment still pins the boot image by the digest in its
  bundle.

`build/boot-https/generation-history` holds the generation history's
number. An image belongs to the history that file held at the commit the
image was built from. `previous-image` reads that commit from the image
under the line's tag: its `org.opencontainers.image.revision` label,
which the shared publish workflow sets. It compares the file at that
commit with the file at the commit being published. Where they differ, or
the earlier commit has no such file, or the image names no single commit
the checkout knows, the run carries nothing, asks for no record, and says
so in a notice or a warning. The job checks out the whole history to find
the commit, and fails on a checkout that does not hold it.

The label is not trusted. Carrying nothing is always safe, so a false
label can at most make a run carry nothing. A label that places an image
in the current history only sends the image on to the record check, and
after that check passes the commit the record itself names must share the
history too, or nothing is carried.

The run decides from the image under the tag, and not from the commit
before the push, because the two can differ. The image comes from the
last run that pushed one. A run can fail before it pushes, be superseded
while it waits, or be run again later. In each case the next run still
reads the right history from the image.

The images published before build records existed have none, and the
commits they were built from have no history file. So the first publish
from `main` that finds such an image, and the first release whose earlier
release is one, each carry nothing and publish an image that lists its own
generation only. An endpoint that rolls to that image still answers the
loader fetch of a window opened under an earlier build, with its own
loader, as long as the boot root and boot address are the same. It
answers 503 only to a window whose installer or burn-in digest is not the
new image's own, and only once the replicas of the earlier image are
gone; that window must be opened again. See
[what can still fail an install](https-install.md#what-can-still-fail-an-install).

A line recovers from a missing record in one of two ways. When the run
that published the image failed after the push, run its failed jobs again:
the record is made for the same digest, and the later run then passes.
Otherwise change the number in `generation-history`. A reviewer sees that
as a change to the file in a pull request. The run that publishes the
change carries nothing, and so does every run after it until one of them
pushes an image of the new history. Nothing more is needed when that
first run fails or is superseded: the next run finds the image of the old
history still under the tag and carries nothing from it either.

History 2 started when images began to carry the license folder of each
earlier generation. Images of history 1 hold no such folders for what they
carry, so no publish carries from them, and the first image of history 2
on each line lists its own generation only.

`hack/boot-https/test-carry-generations.sh` covers `previous-image` with a
stand-in registry and a stand-in `gh`: an image with a record is named, an
image of the same history without one is refused on both lines, and each
kind of first build carries nothing. It covers the runs that do not
follow the push before them: a change of history whose run failed, a first
run that was superseded, a run that is run again later, and an image that
names no commit.

The image grows with each generation it holds: about 205 MB with one, and
about 195 MB more for each earlier generation whose installer and burn-in
image both differ. Lower `BOOT_GENERATIONS` to trade image size against how
many boot-file changes an in-flight window survives.

The address is embedded in the loader's script, so the loader digest
changes with it: a local `build-loader` run must use the same address as
the line's variable to reproduce the published loader.

A hardware site no longer pins this digest by hand: its image carries the
digest of the loader its own publish run built; see
[Following a build](https-install.md#following-a-build). The comparison
below still applies to the diagnostic, whose site is configured with the
digest, and to anyone checking a published loader against an independent
build.

The digest to pin is the loader in the published image:
`hack/boot-https/image-loader-digest <image>@sha256:<digest>` reads it for
each platform, checks it against the image's `SHA256SUMS` and prints it.
Compare it with a local `build-loader` run against the same root. **A
difference is a stop.** Do not pin either digest. Pin only once the published
loader and an independent local build agree byte for byte.
