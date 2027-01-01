# HTTPS burn-in commissioning

A staff member creates one `DeviceCommissioning` for a free, Active physical
server under a plan that names the `HTTPSBootBurnIn` method. The
[hardware cell site](site-execution.md#hardware-cell-deployment) inspects the
server, boots it once over UEFI HTTPS into the plan's burn-in image, and
records the image's own verdict. A pass makes the Device's `MachineCapacity`
`Prepared`. The server always ends powered off, and nothing is written to
its disks.

The burn-in boots the same way a [staff OS install](https-install.md) does
and takes no setting of its own: a site configured for the install runs it.
Nothing is stored on the Device, no SSH is used, and nothing is configured
per device or per site. The window API, the image's statuses and its verdict
are in the [burn-in contract](../development/https-burnin-contract.md).

## Status

| Piece | State |
| --- | --- |
| Plan and request API, admission and evidence validation | Built; unit tested and tested against a real API server |
| Site worker, its refusals and undo | Built; unit tested with a fake BMC and a fake boot endpoint, including `-race` |
| Site wiring | Built; a hardware site runs it on the install's settings and refuses it without them, before it reads a credential |
| `commissioning-request` | Prints the plan and the request; unit tested |
| Simulated acceptance (`https-burnin`) | Written; see [What has run](#what-has-run) |
| Real hardware | Not run. No burn-in has booted a physical server, and no run has covered more memory than a lab VM holds |

## What a pass covers

A pass says the admitted server ran the plan's image for the plan's
duration, loaded every online CPU, and wrote and read back about half of its
available memory with no mismatch.

It says less than that sentence may suggest:

- **Memory.** The image tests half of the memory the kernel has available,
  not all of it, so one bad module outside the tested half can pass.
- **Missing hardware.** The first line is the inspection before the boot,
  which compares the BMC's inventory with the plan exactly. The run's own
  floors are loose: a pass is rejected only when it tested under a quarter
  of the plan's memory, which is an operating system that sees less than
  about half of it, or loaded fewer CPUs than the plan's cores, which on a
  server with two threads per core is half of its threads. Memory or CPUs
  the BMC lists and the kernel does not see can pass above those lines.
- **Correctable errors.** A correctable ECC error is not detected. The image
  compares what it wrote with what it read, and corrected data reads back
  right. It reads no error counter.
- **Machine checks.** An uncorrectable error that makes the kernel kill the
  workload or halt gives no verdict. The run ends with its outcome unknown,
  which is a failed operation, not a failed burn-in.
- **Disks, network and firmware.** None is exercised. The image holds no
  storage driver and refuses to run if it can see a disk.

A pass does not prove the report came from the burn-in image. If firmware
falls through to the disk instead of taking the armed HTTPS boot, an
operating system already on that disk can read the boot URL, with its
secret, from the BMC over the in-band host interface, fetch the run's config
from the server's own address, and report a pass without running anything.
The endpoint cannot tell the two apart, because both are the server. The
worker narrows this: it records a verdict only when the endpoint served this
window's loader, script, kernel, image and config, and the verdict came from
the address that fetched the loader. A staff install has the same exposure.

## Writing the plan

Staff can create a plan for one server from the portal's Qualify dialog; see
[Create plan](../development/staff-inventory-ui.md#server-page-create-plan).
For any other plan, `commissioning-request` prints it, so nobody writes it by hand. It
refuses a duration outside 1 minute to 30 minutes and an image digest that is
not a SHA-256.

`--site-image` names the published site image of the build the site runs.
The tool reads the burn-in image digest that build was published with from
the image's labels, through `crane`, and writes it into the plan, so nobody
copies a digest. A tag can move, so the tool resolves it to a digest once,
reads the labels by that digest, and prints the image it read on standard
error. The plan still pins that one image: a build that changes
the burn-in image takes a new plan, written the same way. `--image-digest
sha256:<burn-in SHA256SUMS>` names the digest directly instead.

```sh
go run ./hack/commissioning-request burnin-plan \
  --name r760-burnin-v1 --namespace fleet-provider --username "$(kubectl auth whoami -o jsonpath='{.status.userInfo.username}')" \
  --select fleet.datumapis.com/hardware-model=r760 \
  --site-image ghcr.io/datum-cloud/fleet-site-runtime:<bundle tag> --duration 10m \
  --cores 64 --memory 512Gi --disks 2 --min-disk 400Gi --interfaces 2 | kubectl create -f -
```

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceCommissioningPlan
metadata:
  name: r760-burnin-v1
  namespace: fleet-provider
spec:
  creator:
    username: plan-author@example.com
  deviceSelector:
    matchLabels:
      fleet.datumapis.com/hardware-model: r760
  content:
    inspection:
      cpu:
        architecture: amd64
        cores: 64
      memory:
        capacity: 512Gi
      disks:
        count: 2
        minCapacity: 400Gi
      interfaces:
        count: 2
    burnIn:
      method: HTTPSBootBurnIn
      image:
        name: fleet-burnin
        digest: sha256:<burn-in SHA256SUMS>
      duration: 10m0s
```

- `burnIn.image.digest` is the digest of the burn-in image's `SHA256SUMS`,
  which the site's boot endpoint derives from the images it holds. A plan
  that pins an image the endpoint does not hold is refused when the run
  opens its window.
- `burnIn.duration` is whole seconds from 1 minute to 30 minutes. The API
  refuses a longer one: `an HTTPSBootBurnIn runs from 1 minute to 30 minutes`.
- `inspection` is what the BMC must report before anything boots. `cpu.cores`
  and `memory.capacity` also set the floors a pass must cover.
- The plan needs no approval and no `burnin-target` label. It is the
  Device's current plan when its selector matches the Device's labels and no
  other matching plan supersedes it.

### Qualifying again on a newer image

A new plan for servers that are already qualified takes them off sale until
each passes under it. Where the
[plan guard](../development/device-custody.md#commissioning) is registered,
Fleet refuses such a plan and names the servers. To go ahead, name the plan
it replaces with `--supersedes` and the servers with `--take-off-sale`:

```sh
go run ./hack/commissioning-request burnin-plan \
  --name r760-burnin-v2 --namespace fleet-provider --username "$(kubectl auth whoami -o jsonpath='{.status.userInfo.username}')" \
  --select fleet.datumapis.com/hardware-model=r760 \
  --supersedes r760-burnin-v1 --take-off-sale server-example-031,server-example-032 \
  --site-image ghcr.io/datum-cloud/fleet-site-runtime:<bundle tag> --duration 10m \
  --cores 64 --memory 512Gi --disks 2 --min-disk 400Gi --interfaces 2 | kubectl create -f -
```

`--supersedes` takes one plan; repeat it for more, up to 16. Also name
every plan the old one supersedes, directly or through another, or it applies
again once the old one is deleted. Without `--supersedes` the
old and the new plan both apply, and no server can be qualified under either.
`--take-off-sale` takes a comma-separated list and can be repeated. The tool
contacts no API server, so leave the flag out to see the servers in the
refusal `kubectl` prints. A server a customer holds is named too. It keeps
running, and cannot be qualified again until the customer releases it.

Once the new plan is stored, the old one can go. Where the plan guard is
registered, Fleet refuses the delete while a server's qualification still
rests on the plan:

```sh
kubectl -n fleet-provider delete devicecommissioningplan r760-burnin-v1
```

Then [request a run](#requesting-a-run) under the new plan for each server.

## Requesting a run

Each run is one `DeviceCommissioning` with a service request, printed from
the stored plan and Device:

```sh
kubectl -n fleet-provider get devicecommissioningplan r760-burnin-v1 -o json > plan.json
kubectl -n fleet-provider get device server-example-031 -o json > device.json
go run ./hack/commissioning-request commission --plan plan.json --device device.json \
  --username "$(kubectl auth whoami -o jsonpath='{.status.userInfo.username}')" --reason 'intake burn-in' | kubectl create -f -
```

```yaml
apiVersion: fleet.datumapis.com/v1alpha1
kind: DeviceCommissioning
metadata:
  generateName: server-example-031-commission-
  namespace: fleet-provider
  labels:
    fleet.datumapis.com/device-uid: 00000000-0000-4000-8000-000000000d31
spec:
  creator:
    username: operator@example.com
  deviceRef:
    name: server-example-031
  authority:
    serviceRequest:
      reason: intake burn-in
  plan:
    name: r760-burnin-v1
    generation: 1
    digest: sha256:<plan spec digest>
    planUID: 00000000-0000-4000-8000-000000000a31
    content:
      # an exact copy of the plan's content
```

Admission requires what every commissioning does: the Device is `Active`
and nobody holds it, so its custody holder is `None`.

A commissioning powers the server off. A server that is on gets a graceful
shutdown, then `ForceOff` after 2 minutes, so an operating system running on
it is stopped. The run ends with the server off, and so does every run that
fails after its window opened.

Before the run, turn Secure Boot off. The server need not hold the boot
root: the worker enrolls it, as an
[install](https-install.md#preparing-the-server) does.

The run's deadline is 45 minutes plus the plan's duration: 20 minutes for
firmware to fetch the image, the run, 10 minutes of report retries and 15
minutes for preparing the server, the final power off and closing the
window. The endpoint keeps a window's report open for at most 60 minutes, so
a 30 minute run whose boot takes the whole fetch window loses some of its
report retries.

When HTTP boot is off in the server's BIOS settings, or firmware has not
taken a boot certificate yet, the worker prepares the firmware first, with
`netburnin-` steps that match an
[install's](https-install.md#preparing-the-firmware), and leaves the setting
on. They power the server on once with no boot override, so the OS on its
disk may begin to boot for a few seconds before the worker forces it off,
and for up to the full 10-minute wait when the setting never applies; a
burn-in does not overwrite that disk. The power on follows the server's own
boot order, so one that puts a network entry first may boot whatever the
site's network serves it. A setting that did not apply is held as an
install holds it: no later install or burn-in powers the server on for it
again until its BIOS settings change or a person removes the hold, across
site restarts, as
[Preparing the firmware](https-install.md#preparing-the-firmware) says. A
worker stopped from outside, by a site shutdown or a newer operation, skips
the undo, so a server it powered on may stay on until the
next operation for the Device powers it off. Those steps take from 18
minutes 5 seconds to 26 minutes at their bound, counting
preparing the server, and the deadline does not grow for them, so the worker
refuses, with nothing sent, a run whose deadline no longer leaves them, the
run and 17 minutes for the report. A server that is off with the root
enrolled fits if the worker starts within about 9 minutes 30 seconds of
admission; a running server with the root enrolled, within about 3 minutes
30 seconds; a running server with no root, within about 2 minutes.

## The sequence

The site runs the burn-in as up to ten journaled steps. Everything that can
refuse the run is checked before the first write to the server, and the
window opens at the endpoint before the server is changed.

| Step | Effect |
| --- | --- |
| Inspection | Reads only. The BMC must report the admitted serial number and system UUID, hardware that meets the plan, and every firmware baseline. A mismatch ends the run with a `Failed` result in the `Inspect` or `Firmware` phase, and nothing boots |
| `netburnin-record` | Reads only. Records the boot settings to restore and the MACs the window serves, after checking power, the boot override, Secure Boot and the endpoint's loader |
| `netburnin-window` | Opens the burn-in window for the plan's image and duration with a fresh report token |
| `netburnin-enroll-root` | Only when `Boot.Certificates` does not hold the boot root |
| `netburnin-power-off` | Only when the server is powered on |
| `netburnin-arm` | One ETag-guarded PATCH: a one-time UEFI HTTP boot of the boot URL |
| `netburnin-power-on` | `Reset On`, then waits for the image to report `running` |
| `netburnin-restore` | Clears the override and the URI as soon as the image runs, before the long wait |
| `netburnin-verdict` | Waits for the image's report and verifies it against the window, the plan and the floors |
| `netburnin-final-off` | Waits up to 2 minutes for the image to power the server off, then sends `ForceOff` and reads the server off. A server that reads off is sent nothing |
| `netburnin-close` | Closes the window. The site store keeps no token after this |

A BMC that stops answering during the final power off, or during the
identity read that follows it, does not cost the run its verdict at once.
The worker reads the power state again after 15 seconds, then at doubling
intervals of up to 4 minutes, until 4 minutes before the deadline. It sends
nothing while the BMC is silent. When the BMC answers, a server that reads on
is forced off, and the verdict is recorded once the server reads off and its
identity matches. A BMC still silent 4 minutes before the deadline ends the
run with no verdict, and the undo below follows.

A burn-in is never resumed. A site process that is told to stop undoes the
run before it exits. The site's journal does not outlive the process, so a
site process that starts again looks for the operation's window on the boot
endpoint: when it finds one, however long ago the run was admitted, it ends
the run with its outcome unknown and undoes it.

The undo clears a boot override that is still the burn-in's, closes the
window and powers the server off. It never writes over boot settings someone
else changed, and a boot root the worker enrolled stays enrolled.

### Where the undo stops

Four cases end with the outcome unknown and the server not shown off. Each
says so in the operation's message.

- **A newer operation took the Device.** The superseded worker closes its
  own window and sends the BMC nothing more, because the newer operation may
  be driving the server. The message begins `a newer operation superseded
  this burn-in`. The newer operation owns the server's power from there.
- **A restart that cannot reach the boot endpoint.** A new site process
  that finds the burn-in's begun record and no journal asks the endpoint
  for the window for up to 2 minutes. If the endpoint never answers, the
  worker cannot know what the earlier process sent the server, so it powers
  nothing off. It still asks the endpoint to close the window. The message
  says whether the window was shown closed, and `The server's power and boot
  override were not read`. Check the server's power state and boot override
  on its BMC, and power it off if it is on. If the window could not be shown
  closed, wait for it to expire before commissioning again: at most 60
  minutes after it opened. The same holds when the BMC checks fail.
- **A restart after the endpoint lost the window.** The endpoint and the
  site both restarted, or the window's report time passed. The worker reads
  the server and sends nothing. The run ends `StepFailed` with the outcome
  unknown whatever the server shows, and `DeadlineExceeded` after the
  deadline. It never ends `Stale`: the site recorded that it began the
  burn-in, so a server that is off with no override pending may still have
  run the image. A server that is on may still be running it, and the image
  powers the server off by itself no later than the plan's duration plus 15
  minutes after it started. Check the server's power state after that time
  and power it off if it is still on.

A site process that restarts never runs a burn-in again that an earlier
process began. It reads the begun record the site wrote to the cluster
before the burn-in's first effect: see
[the begun record](site-execution.md#the-begun-record). A burn-in with no
record was begun by no site process. It runs once a site process is up,
however long ago it was admitted, and ends `Stale` with nothing sent if its
deadline passed first. So a commissioning created while the site was
rolling out runs after the rollout.

## Outcomes

There are three, and they are deliberately different objects.

### Passed

```yaml
status:
  phase: Succeeded
  evidence:
    result: Passed
    serialNumber: EXAMPLE-SERVER-001
    systemUUID: 0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021
    burnIn:
      method: HTTPSBootBurnIn
      workloadDigest: sha256:<burn-in SHA256SUMS>
      result: Passed
      redfishOff: true
      startedAt: "2030-01-01T10:04:11Z"
      completedAt: "2030-01-01T10:14:19Z"
      report:
        systemUUID: 0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021
        sourceAddress: 198.51.100.31
        cpus: 128
        testedBytes: 270582939648
        passes: 41
      httpsBoot:
        bootURI: https://203.0.113.10/b/[redacted].efi
        sourceAddress: 198.51.100.31
        restored: true
        overrideConsumed: true
        powerAfter: "Off"
    steps:
      - name: netburnin-window
        completedAt: "2030-01-01T10:01:02Z"
      # ... one entry per step above
```

`startedAt` and `completedAt` are the endpoint's clock: when it took the
first `running` status and when it took the report. `cpus` is how many CPUs
ran the workload, `testedBytes` the memory they wrote and verified between
them, and `passes` the fewest complete passes any one of them made.

The Device's capacity then reads:

```yaml
status:
  conditions:
    - type: Prepared
      status: "True"
      reason: Commissioned
      message: the server passed commissioning under the current plan
```

### Failed verdict

The run is proven and the server failed it. The operation still ends
`Succeeded`, because its verdict is proven, and the capacity is not
`Prepared`.

```yaml
status:
  phase: Succeeded
  evidence:
    result: Failed
    failedPhase: BurnIn
    mismatches:
      - "the burn-in image reported a failure: memory-mismatch"
    burnIn:
      method: HTTPSBootBurnIn
      result: Failed
      redfishOff: true
      report:
        systemUUID: 0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021
        sourceAddress: 198.51.100.31
        cpus: 128
        testedBytes: 270582939648
        passes: 12
        code: memory-mismatch
```

| Code | Meaning |
| --- | --- |
| `memory-mismatch` | A block read back differently from what was written |
| `no-memory` | The server has too little usable memory to give each CPU a block to test |
| `cpu-pin-failed` | A CPU that was online would not take the workload, as one that went offline does |

Only a finding about the hardware is a failed burn-in. An image that did not
run, or a pass that covered too little, is an [unknown
outcome](#unknown-outcome).

```yaml
status:
  conditions:
    - type: Prepared
      status: "False"
      reason: CommissioningFailed
      message: the latest commissioning failed in its BurnIn phase
```

### Unknown outcome

The run could not be proven either way. The operation ends `Failed` with no
verdict: never a failed burn-in, never a pass. Staff read the message, fix
the cause and create another commissioning.

```yaml
status:
  phase: Failed
  reason: StepFailed
  message: >-
    the burn-in image stopped reporting and sent no verdict: its last status
    is older than 5m0s, so the run hung or lost its network; the burn-in's
    outcome is unknown; the boot override was cleared, the burn-in window
    was closed, the server was shown powered off
```

| Cause | Message begins |
| --- | --- |
| A hang, a machine check or a lost network | `the burn-in image stopped reporting and sent no verdict` |
| The window was deleted, or another one was opened under its key | `the boot endpoint no longer holds the burn-in window this operation opened` |
| The site restarted mid-run | `the boot endpoint already holds this operation's burn-in window, so an earlier site process may have begun the burn-in` |
| The same site process ran the operation twice | `an earlier run of this burn-in was interrupted, and a burn-in is never resumed` |
| The endpoint did not serve the boot behind a failure | `the burn-in window holds a failure the endpoint did not serve the burn-in image for` |
| Firmware never fetched the loader | `the fetch window ended before the burn-in image reported running: firmware never fetched the loader` |
| The server powered off early | `the server powered off without a burn-in verdict` |
| A report that does not prove the run | `the burn-in verdict does not prove the run:` and why, such as a report before the duration passed |
| The image did not run | `the burn-in image did not run the burn-in (wrong-server):` with the image's code and what it means |
| A pass on fewer CPUs than the plan's cores | `the burn-in reported 96 CPUs loaded, under the 128 this plan requires` |
| A pass over less than a quarter of the plan's memory | `the burn-in reported 12Gi tested, under the 128Gi this plan requires` |

When firmware never fetched the loader and the Device records a primary
interface MAC, the message also says which NIC firmware's HTTP boot used.
Some BMCs bind an `HttpBootUri` arm to the first NIC whatever the operation
asked for, as the [HTTPS install](https-install.md) describes. The worker
reads the System's `BootOptions` at each poll of the fetch window until it
finds the option whose `UefiDevicePath` carries this window's loader URL,
the loader is served or the window ends, and journals that option's MAC as
`netburnin-arm NIC`. A bound NIC other than the primary interface is named
with both MACs. A BMC that lists no such option, or fails the read, gets
`the BMC listed no HTTP boot option for this window's loader, so the NIC
firmware booted from is unknown`. This is a diagnosis, never a refusal: the
other NIC may reach the boot network too.

An image that did not run tested nothing, so its code says nothing about the
server's hardware:

| Code | Meaning | What to check |
| --- | --- | --- |
| `wrong-server`, `system-uuid-unreadable` | Firmware reports another system UUID to the image than the admitted one, or none | The Device's recorded system UUID against the server's firmware |
| `disk-visible` | The image saw a disk. The production image cannot reach one | The image the boot endpoint serves |
| `trust-root-mismatch` | The image was built for another boot root than the site's | The image the boot endpoint serves |
| `sysfs-unreadable` | The image could not read the kernel's list of hardware | The image the boot endpoint serves |
| `cpu-affinity` | The image could not run on every online CPU | How the image was booted, and that the server has no more than 1024 CPUs |
| `meminfo-unreadable`, `memory-unmappable` | The image could not read how much memory is available, or the kernel refused it the memory to test | The image the boot endpoint serves |

A code this version does not know is an unknown outcome too. The
[contract](../development/https-burnin-contract.md#statuses) sorts the codes.

A pass that covered too little is not a failed burn-in either. The server
may have less than the plan lists, or the plan may list more than the model
has, and the run cannot tell which. The CPU floor is the plan's cores, not
threads, so a server with hyper-threading off can meet it. The memory floor
is a quarter of the plan's capacity because the image tests half of what is
available, and firmware, the kernel and the image itself take some of the
rest. A healthy server tests close to half. A plan whose floors cannot be
checked, over 65536 cores or under 4Mi of memory, is refused before anything
is sent.

An admitted run that ends `Failed` counts as the Device's latest
commissioning, so the capacity is not `Prepared` until a later run passes:

```yaml
status:
  conditions:
    - type: Prepared
      status: "False"
      reason: CommissioningFailed
```

## Refusals

A refusal sends nothing to the server. Each ends the operation `Failed` with
a reason and a message.

| Where | Reason | Message |
| --- | --- | --- |
| API server | | `an HTTPSBootBurnIn runs from 1 minute to 30 minutes` |
| Admission | `BurnInDurationUnsupported` | `an HTTPSBootBurnIn runs for whole seconds from 1m0s to 30m0s, not 45m0s` |
| Admission | `PlanNotCurrent`, `PlanMismatch`, `PlanNotQualified`, `DeviceNotActive` | As for every commissioning; see [custody](../development/device-custody.md) |
| Site, before a credential is read | `UnsupportedKind` | `this site has no HTTPS boot settings, so it runs no burn-in` |
| Site, before a credential is read | `UnsupportedKind` | `this site's boot root is not one PEM certificate with the configured fingerprint` |
| Site, before a credential is read | `UnsupportedKind` | `this site's burn-in runs only staff commissionings` |
| Site, before a credential is read | `UnsupportedKind` | `this site runs only the HTTPSBootBurnIn burn-in method` |
| Site | `TargetUnsupported` | `Secure Boot is on; firmware would refuse the unsigned loader. Turn it off, which takes a boot of its own, before a burn-in commissioning` |
| Site | `TargetUnsupported` | `the server does not boot in UEFI mode`, `the system does not offer a one-time UEFI HTTP boot`, `the system does not offer power on and ForceOff` |
| Site | `DeviceIdentityMismatch` | `the BMC reports another serial number or system UUID than the Device records` |
| Site | `MediaWindowRefused` | `the site's boot endpoint serves no burn-in image; deploy it with a burn-in image and its digest, then commission again` |
| Site | `MediaWindowRefused` | `the site's boot endpoint serves another burn-in image than the plan pins; replace the plan with one that pins the image the endpoint serves, or deploy the plan's image` |
| Site | `DeadlineExceeded` | `the operation's deadline leaves too short a fetch window after the server is prepared; nothing was sent` |
| Site | `DeadlineExceeded` | `the operation's deadline leaves too short a report window for the burn-in's duration; nothing was sent` |

A server that an earlier run prepared stays `Prepared` after an
`UnsupportedKind` refusal and after nothing else. Those four are the
refusals a site makes from its own settings and the request alone. Every
other admitted refusal makes the capacity `CommissioningFailed`, as an
unknown outcome does, even where the site sent the server nothing: Secure
Boot on, the other `TargetUnsupported` rows, `DeviceIdentityMismatch`,
`MediaWindowRefused`, `DeadlineExceeded` and `Stale`. Run the commissioning
again once the cause is fixed.

A proven verdict whose window the endpoint could not be shown to close still
succeeds, and says so in the operation's message:

```yaml
status:
  phase: Succeeded
  message: >-
    the verdict is proven, but the boot endpoint could not be shown to have
    closed the burn-in window. It closes by itself when its report window
    ends, and until then a new commissioning or installation of this server
    is refused
```

The evidence rules custody applies are consistency checks over fields the
site writes. They catch a worker bug. They do not stop a compromised site,
which can record a pass for a server that never ran.

## What a site needs

Nothing new. The burn-in uses the four `FLEET_HTTPS_BOOT_*` settings an
[install](https-install.md#configuring-a-site) uses, the same boot root and
the same evidence token, whether the site has [its own](https-install.md#evidence-tokens)
or shares one.

A site that is asked to stop lets a running burn-in finish for up to 30
minutes, then cancels it and gives it 150 seconds to undo the run. The site
Deployment's termination grace period, 1980 seconds, covers both. A
commissioning created during the stop is not started by the stopping
process: the next one runs it. See
[rollouts and restarts](site-execution.md#rollouts-and-restarts).

The boot endpoint must serve the burn-in image. The published endpoint image
carries it at `/boot/burnin`, and the endpoint serves it from there with no
flag; `-burnin-dir` or `FLEET_BOOT_BURNIN_DIR` names another directory. An
endpoint started with no burn-in directory named, whose image holds no
burn-in image, refuses every burn-in window, and each run ends
`MediaWindowRefused`. The bundle's Deployment names the directory, so there
an image without a burn-in image refuses to start instead.

A plan pins one burn-in image by digest. The endpoint serves it when its
image holds that digest, as its own burn-in image or as one carried from
an earlier build, so a commission in flight goes on across a rollout that
changes the burn-in image; see
[a rollout to another image](https-install.md#a-rollout-to-another-image).

## Tested offline

`internal/site/redfishwork/httpsburnin_test.go` runs the worker against a
fake BMC and a fake endpoint: the pass from a powered-on server with no root
enrolled, the refusals that send nothing, the unknown outcomes including
both coverage floors, the failed verdicts, the final power off, a site that
restarts with an empty store and finds the begun record and a worker
stopped from outside, each of which leaves the server off, a worker that
lost its fence, which closes its window and sends the BMC nothing, a
restart that cannot reach the endpoint, a burn-in no site process began,
which runs however old it is and ends `Stale` past its deadline, and one
found begun with no window, which is never `Stale`. `internal/custody/httpsburnin_test.go` covers
admission and every evidence rule, and
`cmd/fleet-multiplane/httpsinstall_test.go` the site wiring.

## Simulated acceptance: `https-burnin`

A plan author writes the plan and an operator commissions lab target A, a
q35 OVMF machine with two disks, with `commissioning-request`. Then the
negatives run.

```sh
gh workflow run multiplane-acceptance.yml --ref <branch> -f mode=https-burnin
task multiplane:https-burnin-acceptance
```

`run.sh --redfish --https-burnin` brings up the
[https-install lab](https-install.md#simulated-acceptance-https-install)
and also builds the burn-in image for the run's lab root. The endpoint
serves it beside the installer, and the site is given no burn-in setting. The endpoint is started with no
digest flag and must name the lab's digests in its `serving` event.
`FLEET_HTTPS_BURNIN_NEGATIVES` narrows the phases that follow the positive
run; it defaults to all seven, of which `endpoint-restart` is not a
negative. A failed phase writes the lab's logs to `evidence/https-burnin`.

| Phase | Proves |
| --- | --- |
| `plan` | The tool refuses a 31 minute and a 59 second burn-in, the API refuses a 31 minute plan, and the plan author creates the one minute plan |
| `unprepared` | Sets up the server nobody prepared: target A powered on, no certificate in `Boot.Certificates`, and a BMC that refuses a certificate without an AMI owner GUID |
| `burnin`, `verify` | `Succeeded` and `Passed` from one report the endpoint accepted from target A's address, for the plan's image, both CPUs and at least the memory floor, over at least the minute. The BMC audit shows one refused enrollment then one with the owner GUID, one `ForceOff` and one power-on. The server is off, the override cleared, both disks' digests unchanged, the window closed and no window record left. `MachineCapacity` is `Prepared` |
| `neg-secure-boot` | Target A is powered on, holds no boot root and reports Secure Boot on: refused with no certificate POST, no reset, no boot PATCH and no window, and the capacity the positive run prepared is no longer `Prepared` |
| `neg-wrong-uuid` | The guest's SMBIOS UUID differs: the image refuses to run with `wrong-server`, so `Failed` with no verdict, the server off, and the capacity not `Prepared` |
| `neg-other-image` | The endpoint serves the same files under another digest: `MediaWindowRefused`, nothing reaches the server, and the capacity is not `Prepared` |
| `neg-site-restart` | The site process is stopped while the image runs and starts again with an empty store: it finds the begun record and the window on the endpoint and ends the run `Failed` with no verdict; the server off, the override cleared, the window closed, and the capacity not `Prepared` |
| `endpoint-restart` | Not a negative. The endpoint is stopped and started once the image reports `running`. The new process loads the window from the cell's API and the run passes on the image's own report, with one window opened and none left open, and the capacity `Prepared`. Written with the stored windows and not run yet |
| `neg-suspended` | The VM is suspended once the image reports `running`, as a hang: `Failed` when the heartbeat is five minutes old, with no verdict; the worker forces the server off |
| `neg-forged-report` | A passed report for the open window, by its real key, from the site runtime's address: the endpoint answers `404` and records no report, and the run passes on the image's own report |

A workload that fails its memory check is not run in the lab. The production
image has no knob that makes it fail, by design; `internal/burnin` and the
worker's unit tests own that verdict.

### What has run

Nothing on hardware. The lab VM has two CPUs and, for a burn-in boot, the 2 GiB its BMC reports, so no run
has shown the image's behaviour across hundreds of gigabytes, many sockets
or a real firmware's HTTPS boot. The lab's firmware is OVMF, and its BMC is
an emulator with a lab adapter.
