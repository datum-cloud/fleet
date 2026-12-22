# Local Milo, Karmada and PXE acceptance

This opt-in harness runs native Milo project routing, actual Karmada delivery and
status reflection, and the [local VM site](local-vm.md) through the allocator and
[Device custody](../development/device-custody.md). On the
selected cell, one long-lived site process runs every assignment; see
[site execution](site-execution.md).
Every long-running service is installed by each cluster's own Flux from a source
artifact built from the checkout; see [Flux-reconciled local environment](gitops.md). It is not enabled by the production manager or any
production overlay. Production authority and deployment equivalence remain
**unqualified**.

Status: **implemented, and not yet run end to end in this composition.** The
offline harness tests and the Go tests pass. The live run on the single site
process, with no volume claim, has not been recorded here.

Read the [writer placement contract](../architecture/README.md#control-plane-placement-and-writers),
[pinned design sources](../architecture/design.md#source-proposals), and
[local VM site](local-vm.md) first.

The [Redfish mode](redfish-lab.md) (`task multiplane:redfish-acceptance`) runs the
same composition with the Redfish workers. The site process then has no libvirt
socket and reaches two lab VMs only through the DMTF Redfish Interface Emulator.

## Topology and versions

| Surface | Local implementation | Writer |
| --- | --- | --- |
| Provider project | Milo v0.32.5 native `/projects/provider/control-plane` route; dedicated API Deployment and etcd StatefulSet with its own PVC on the platform kind cluster, reconciled by Flux. It holds the inventory and custody CRDs, the Devices, `DeviceCustody`, the operations and the MachineAllocations. It enforces the custody CRD rules. It registers no creator webhook. | Bootstrap fixture supplies definitions and observations. Each component has its own token: the custody coordinator (the only custody writer), the Metal provider (allocations and installations), the release controller (wipes), a discovery identity (fixture discovery), and a staff recovery operator (DeviceReleaseRecoveries) in Redfish mode. |
| Consumer A / B | Two independently restartable Milo v0.32.5 Deployments and etcds, one Flux Kustomization each; native project routes; both use namespace `default` and Machine name `allocation` | Separate customer credentials create/watch requests; management writes public status |
| Custody coordinator | A workstation process for the run, started by `hack/multiplane/coordinator.sh`. It also hosts the release recovery controller and the ServerStatus projector, as `fleet-manager` does. | The coordinator's own token. It admits operations, delivers each assignment through Karmada, and accepts the cell's results by fence. The recovery controller watches under the Metal provider and release controller tokens, and ServerStatus is written under the projector token. |
| Coordination intent | Karmada v1.16.0 API (hub Flux `HelmRelease`), separate from the host Kubernetes API | The coordinator's credential creates immutable handoffs and labels them answered; it cannot write status |
| Selected cell | Separate kind Kubernetes API running its own Flux and the Flux-owned site Deployment | Karmada delivers intent; the site's ServiceAccount is the only local status writer |
| Reflected results | Karmada interpreter aggregates each member's identity and observation | Karmada; management validates before projection |
| Physical effects | One Flux-owned site Pod on the cell: the site process and a privileged libvirt/QEMU runtime container; amd64 guest under native arm64 TCG on Colima, or under KVM on an amd64 runner in [CI mode](#ci-mode) | The site process runs each assignment. The site store, with each Device's fence, journal and results, is in its memory; guest disks and boot evidence are in `emptyDir` volumes. The site claims no volume. |

The platform integration choices were discovered in these connected sources:

- Fleet's `go.mod` pins Milo **v0.32.5**. The local Milo checkout reviewed was
  `3c2a160d6d5614d6dc7bf119b8d022fc641c5d4f` (v0.32.5 plus later commits).
  Its `pkg/server/filters/projects.go` implements project path routing and
  `internal/apiserver/storage/project/mux.go` uses `/projects/<project>` etcd
  prefixes. The harness runs the released v0.32.5 image, not that dirty checkout.
- `datum-cloud/test-infra` federation checkout
  `3619e71d4686c3d1ead01f08a1136f7d272b3344` pins the Karmada Helm chart to
  **v1.16.0**. Its Taskfile and `components/karmada/values.yaml` supplied the
  bootstrap model. This harness keeps fsync enabled; it does not adopt that
  checkout's `unsafe-no-fsync` tuning or insecure TLS kubeconfig rewrites.
- The connected Compute federation interpreter supplied the supported Karmada
  `statusReflection` / `statusAggregation` customization interface. Fleet's
  interpreter preserves *all* reflected replicas and their Karmada cluster
  names, rather than accepting the first result.
- kind nodes use **v1.35.0**, digest-pinned to the already exercised local VM
  node image. Karmada's chart pins its own API/controller images to v1.34.1 and
  its etcd to 3.6.0-0. Milo's local etcd uses 3.5.16-0. The Milo arm64 image is
  digest-pinned in the launcher. Some upstream Helm hook images still use
  floating tags; this is a remaining reproducibility seam.
- Flux **v2.9.6** runs on each of the three kind clusters; see
  [versions and pins](gitops.md#versions-and-pins) for why not v2.10.0.

Independent local Milo roots make project process/storage failures independently
injectable without a hand-written proxy. Each is a Flux-managed Deployment with
its own etcd StatefulSet and volume on a dedicated platform kind cluster, not a
bare Docker container. **This is still a local placement seam:** it is not the
platform's complete root/ProjectControlPlane provisioning machinery, Kyverno
orchestration, shared root IAM, or project retirement path. Milo's
native project routing and project storage are real. Separate roots and etcds
prevent namespace-based isolation shortcuts. The coordinator and the
management phases run on the host, each with its own credential, against the
provider project's API and the Karmada API.

## Run

Prerequisites: Go from `go.mod`, Python 3.12+, OpenSSL, Docker, kind, kubectl,
kustomize, curl, Git, Colima, network access to GitHub releases, `ghcr.io`,
`registry.k8s.io` and Docker Hub, and the task-owned native arm64 VZ Colima profile `fleet-acceptance-tcg`
with 4 CPUs, 8 GiB memory, amd64 container emulation, and at least 12 GiB free in
its Docker data root. Never use `fleet-e2e-x86`. The harness never changes the
global Docker context, never creates a Colima profile, and never stops or deletes
another run's containers. Stopped diagnostics from earlier runs are left alone.

One command runs preflight, a fresh topology, every acceptance phase, sanitized
evidence, and owned-resource teardown:

```sh
task multiplane:acceptance
# equivalent:
FLEET_MULTIPLANE_INOTIFY=1024 hack/multiplane/run.sh
```

`FLEET_MULTIPLANE_INOTIFY=1024` (set by the task) is the explicit opt-in for a
reversible, nonpersistent `fs.inotify.max_user_instances` adjustment inside the
task Colima VM only; the original value is restored at teardown or stop and both
values are recorded in `sysctl.json`. Options:

| Option | Effect |
| --- | --- |
| `--preflight-only` (`task multiplane:preflight`) | Run every check below, create nothing, exit |
| `--bootstrap` | If the existing `fleet-acceptance-tcg` profile is stopped, start it with its saved configuration |
| `--keep` | After a pass, stop instead of delete this run's containers |
| `--leave-running` | After a failure, leave containers running for live diagnosis instead of stopping them |
| `--skip-readiness-tests` | Skip the implementation test gate (diagnosis only) |
| `--resume STATE\|PREFIX [--from PHASE]` | Debugging only: restart a failed run's retained topology at a suite phase, by default its failed phase ([details](#resuming-a-failed-run)) |

Preflight records `evidence/preflight.json`. Prerequisite checks cover tools,
the exact Docker context socket, reachability, architecture, memory, CPUs, free
disk, amd64 emulation, inotify, and concurrent Fleet runtimes. Readiness checks
require the CLI subcommands and location-denial error the harness drives, then
run `go test -race -count=1 ./internal/coordination ./internal/custody
./internal/site/... ./internal/multiplane ./cmd/fleet-multiplane`, plus
`./internal/redfish` in Redfish mode. Failing either blocks before any resource is
created.

### One run at a time

Runs share the profile through a lock, so concurrent starts queue instead of
colliding. Only the shared Colima profile is locked; a run in CI mode
(`FLEET_MULTIPLANE_RUNTIME=ci`) owns its single-use runner and takes no lock:

1. A run first passes every check that no other run can change, including the
   readiness tests, so it is ready when its turn comes.
2. It then queues for the profile's lock. Waiting runs are served in arrival
   order and print a status line at each change and once a minute: their queue
   position, and the holder's process, state directory and current phase.
3. Holding the lock, it repeats the checks another run can change: no running
   `fleet-local-*` or `fleet-mp-*` container, and free disk. If the sources the
   readiness tests cover changed while it waited, it runs those tests again.
   It waits for the containers of a live run from an older checkout that does
   not take the lock. A run is live while a process other than its coordinator
   names its state directory, so an open `tail -f` on a dead run's state also
   counts. Containers no live run owns, such as those left by `--leave-running`
   or by a run killed outright, fail the check at once; they need a person to
   inspect them.
4. It keeps the lock until it exits, including after a signal, once it has
   stopped its containers and written its result.

The lock is a kernel file lock named for the profile. A detached holder keeps
it while the owning run's process exists and is not a zombie, so a run killed
outright cannot leave the profile locked. A waiter whose run was killed gives
up its place, and the next waiter removes a killed waiter's ticket. The lock
directory must be private to the user; the harness refuses one that is not.

A script that starts runs without the lock, such as one queueing runs of an
older checkout, gets its fair turn by running each through
`hack/multiplane/with-lock.sh COMMAND...`. The wrapper takes a place in the same
queue, holds the lock while the command runs, and a `run.sh` or another
`with-lock.sh` inside it uses the lock the wrapper holds. Start the runs inside
one wrapper one after another; runs it starts in parallel would share the
lock. A script that only polls for an idle profile can keep
losing the race to runs that queue.

All waiting shares one bound, by default 4 hours
(`FLEET_MULTIPLANE_LOCK_TIMEOUT`, in seconds), for the lock and then for a run
without the lock. A run whose wait expires exits 4 having created nothing; if
it expired waiting for the lock, `result.json` names `runtime-lock` as the
failed phase. `evidence/lock.json` records the queue position on arrival, the
time waited and the outcome. `--preflight-only` does not queue.

Exit codes and `evidence/result.json` status:

| Exit | Status | Meaning | Resources |
| --- | --- | --- | --- |
| 0 | `passed` | Every phase and evidence assertion passed, and the run reached its last line | Owned containers, clusters and image tag deleted; private credentials removed |
| 0 | `preflight-passed` | `--preflight-only`: every prerequisite is present; no acceptance ran | None created |
| 1 | `failed` | A phase or assertion failed | Owned containers stopped, state retained, custody Unknown |
| 2 | `preflight-failed` | A local prerequisite is missing | None created |
| 3 | `blocked` | Implementation readiness gate failed | None created |
| 4 | `timeout` | A bounded phase expired; its process group was terminated | Stopped and retained as for 1 |
| 4 | `timeout` | The wait for the runtime lock, or for a run without the lock, expired | None created |
| 5 | `resumed` | A resumed run reached its last line. It is never an acceptance pass | As for 0 |
| 64 | `usage` | Invalid option, or a run that cannot be resumed | None created |
| 129, 130, 143 | `interrupted` | The run received HUP, INT or TERM. It stops every phase it started, records the phase it was in as `interrupted`, and names it as the failed phase | Stopped and retained as for 1 |
| 1 | `interrupted` | The run exited 0 before its last line, so nothing proves it finished | Stopped and retained as for 1 |

Only a run that reaches its last line writes the completion marker the result
requires for `passed`. A result recorded as `passed` before this rule, by a run
that was interrupted, proves nothing.

The full run uses three kind nodes (platform, hub, cell), a registry, Flux on
each node, three small Milo/etcd pairs and Karmada. Node caps are
2300 MiB (platform), 2600 MiB (hub), 4400 MiB (cell) and 512 MiB (registry).
The `https-install` mode raises the cell to 10000 MiB, since its UEFI
target holds the 3 GiB OS image in 5 GiB of RAM; at 4400 MiB the kernel
killed the target mid-download. That mode needs a runner of about 16 GiB.
The registry's cap also counts the page cache of the image layers it writes;
at 128 MiB the kernel killed it during a fast runner's site image push. They
total about 9.6 GiB and deliberately overcommit the 8 GiB VM, because
actual usage is much lower. In a debug run the cgroup peaks were 1.99 GiB for
the platform node (under reclaim pressure at the earlier 1900 MiB cap), 2.06 GiB
for the hub and 1.6 GiB for the cell after its restart; VM usage was about 4 GiB
after the install. Re-measure with `docker stats` and each node's
`memory.peak` if you change workloads. The cell holds the cell API, Flux and the site Pod, whose
runtime container has a 3 GiB limit. Each Milo API has a 384 MiB cap. The VM
guest is configured with 2 GiB and 2 vCPUs, using TCG. A 2.5 GiB provider cap
caused an installer OOM in an earlier fresh run. Evidence fails on any OOM kill
in the site Pod, any kind node, or the Flux, Karmada or Milo containers. Expect 20 to 60 minutes,
mostly bootstrap, image pulls and builds. Every phase has an explicit bound.

Host ports are loopback only. Docker assigns the registry's port as it binds
it. kind chooses each cluster's ports before it starts the node, so another
process can take one in between. When Docker then reports the port already
allocated, the run deletes that cluster, which has run nothing yet, and creates
it again with fresh ports, at most three times. Any other failure stops the run.

#Resume supports unsharded local PXE and Flux qualification runs only. Virtual media, synchronized DHCP and hosted runs require a fresh run. An existing failure snapshot is archived with its attempt before resume.

## CI mode

The `multiplane-acceptance` workflow runs the same acceptance on a disposable
GitHub-hosted `ubuntu-24.04` runner, one run per mode with every scenario in
one topology.

To run it, apply the `multiplane-acceptance` label to a pull request whose
branch contains the workflow. Each application starts one run of both modes,
and a newer run for the same pull request cancels the older one. Pushing to a
labeled pull request does not start a run, so its result goes stale: remove and
reapply the label to test the new head. The workflow
also runs nightly on `main`, and on demand from `main` with a `mode` input
(`both`, `localvm`, `redfish` or `media`). It never runs on every push.

Explicit run parameters select the runtime. Their defaults are the Colima run
above, unchanged:

| Variable | Default | CI value |
| --- | --- | --- |
| `FLEET_MULTIPLANE_RUNTIME` | `colima` | `ci` |
| `FLEET_MULTIPLANE_DOCKER_CONTEXT` | `colima-fleet-acceptance-tcg` | `default` |
| `FLEET_MULTIPLANE_ARCH` (site binary and runtime architecture) | `arm64` | `amd64` |
| `FLEET_MULTIPLANE_ACCEL` | `tcg` | `kvm` |
| `FLEET_MULTIPLANE_GROUP` (scenario group) | `all` | `all` |

Lab timers shorten the waits the scenarios provoke, in every runtime. Each
scenario still proves the same outcome, and production defaults are unchanged:

| Variable | Default | Production | Scenario |
| --- | --- | --- | --- |
| `FLEET_MULTIPLANE_INSTALLATION_DEADLINE` | `2m` | 40 minutes | The short-deadline installation ends `Failed` |
| `FLEET_MULTIPLANE_SKEW_MARGIN` | `30s` in CI mode, `2m` otherwise | 2 minutes | The coordinator waits this long past a deadline before declaring it exceeded |

The coordinator refuses both overrides unless `FLEET_LAB_COORDINATOR_OVERRIDES`
is `lab-run`. The lab script sets it and a site's deployment does not.

The skew margin covers clock skew between the coordinator and a site. In CI
mode every process reads one Linux kernel clock. A Colima VM's clock can drift
from the workstation's, so that run keeps the production margin. The deadline
scenario still requires the wipe to be admitted after the site stopped the installation. On a
host too slow to journal the installer boot and delete the Machine within the
deadline, the scenario fails saying so; raise
`FLEET_MULTIPLANE_INSTALLATION_DEADLINE` there.

In CI mode, preflight requires a GitHub-hosted runner (`GITHUB_ACTIONS=true` and
`RUNNER_ENVIRONMENT=github-hosted`) and a context that points at
exactly `unix:///var/run/docker.sock`. It reads free disk, inotify and a readable, writable `/dev/kvm`
on the runner itself, and memory and CPUs from the runner's daemon. It never
calls Colima. Every other check still applies. Preflight fails closed on an
accelerator it cannot honor: KVM without an amd64 runtime or without
`/dev/kvm`, and any unknown value. `preflight.json` records the
parameters.

Every component must agree on the accelerator. The site runtime refuses KVM
without `/dev/kvm`, with no software fallback, and publishes the accelerator it
runs. The site process runs only against a runtime that published its own
accelerator. Evidence then requires both
domain definitions and every QEMU command line to show the selected accelerator,
and `summary.json` records it.

A run passes only if exactly one run recorded `passed` with every phase
passed, teardown passed, the expected scenario group and no retained
container. The workflow's `acceptance` result passes only if
every suite passed. After the run, including
after a timeout or cancellation, the job scans the evidence for secrets again
and redacts any match. It uploads only `evidence/`, and only after a clean scan.
A match fails the job even after its redaction.
The evidence includes `runner/`, the runner's memory, swap and free disk in
the Docker data root sampled every 10 seconds, per-container memory, and any
kernel OOM events. Every tool and action is pinned.

KVM on a GitHub-hosted runner is nested virtualization in a cloud VM. It is a
qualification target of its own, separate from the Colima TCG runs and from
physical hardware, and a pass in one qualifies neither of the others.

### State and evidence layout

All containers have one fresh `fleet-mp-<random>` prefix. The command prints a
mode-0700 `/tmp/fleet-multiplane.*` state directory (override the parent with
`FLEET_MULTIPLANE_STATE_ROOT`). Only its `evidence/` subdirectory is shareable:

| File | Content |
| --- | --- |
| `result.json` | Final status, exit code, failed phase, every phase record, retained containers, custody statement |
| `phases.jsonl` | One record per bounded phase: name, status, exit code, bound, duration |
| `failure-snapshot.json` | Failed or timed-out runs only: why the run stopped, recorded before its containers stop. It ships only if the secret scan passes |
| `preflight.json` | Each prerequisite and readiness check |
| `summary.json` | Written when the evidence checks pass, with `acceptance: evidence-verified` and the `suite` that ran: allowlisted scenario evidence, operations, digests, receipt hashes, qualification flags. It does not say the run passed; `result.json` does, and names the suite |
| `flux-verify.json`, `flux-initial.json`, `flux-rbac-restore.json`, `flux-final.json`, `flux-ownership-final.json`, `flux-reconciles.json`, `flux-partition.json`, `flux-reflection-suspension.json`, `gitops-r<N>.SHA256SUMS` | Flux source revisions and digests, Ready/generation/revision of every Kustomization and HelmRelease, inventories and single-writer ownership, and each GitOps scenario ([details](gitops.md#acceptance-coverage)). The Flux qualification suite adds `flux-drift.json` and `flux-restart.json` |
| `site-rbac.json` | The site identity's allowed and denied verbs, and that no volume claim exists |
| `custody-crd-rules.json` | Each forbidden custody or operation write and whether the provider project API refused it, and that the CRDs were removed |
| `kubernetes-execution.json` | The site Deployment's containers, images and volume kinds, the site Pod's UID and restart counts, and that no volume claim exists. Evidence fails if the site container restarted during the run |
| `install.json`, `delivery-faults.json`, `wrong-location.json` | Scenario-specific observations, no secrets |
| `import-inert.json`, `staff-access.json`, `contention.json`, `release-waits.json`, `deadline-failed.json`, `deadline-released.json` | The #174 failure scenarios ([coverage](../../test/acceptance/coverage.md#device-custody-and-operations)) |
| `release-wiped.json`, `release-strand.json`, `release-recovery-stale.json`, `release-recovery.json` | Redfish mode only: consumer A's ordinary release wipe; then, on a later cycle of the server, the stranded release, the stale recovery refused, and the staff recovery that wiped and released the server ([phases](redfish-lab.md#acceptance-phases)) |
| `source-SHA256SUMS`, `binary-SHA256SUMS`, `image-id`, `sysctl.json`, `teardown.json` | Tested inputs and teardown record |

A failure snapshot holds custody and each Device operation's phase, reason
and fence, each handoff's reported result on the cell and the hub, Karmada's
ResourceBinding and Work conditions, and the recent error lines of the
coordinator and the site. It copies no spec, Secret or receipt.
Every copied string is masked for credential shapes, including ones the run
never retained, and cut to a bounded length. After a credential keyword such
as password, token, secret or cookie, or a credential flag such as `--pass`,
`-P` or `-u`, the rest of the line is masked whatever its quoting or spacing.
This errs towards hiding: an error about a missing Secret or an expired token
loses the object names after the keyword, while the separate phase and reason
fields still say what failed. A section it cannot read records
why. A run stopped by a signal gives it 8 seconds, so its containers still
stop; any other failure gives it 60. Status: verified against a fake API
only, until a real failed run produces one.

Before reporting, the harness scans `evidence/` for every retained static token,
ServiceAccount token (including the short-lived site probe
token), kubeconfig client key, fence and boot capability, and
redacts and fails on any match. Outside `evidence/`, `logs/<phase>.log` keeps
each phase's full output and the kubeconfigs, tokens and binaries
remain private. Never publish the state directory itself.

### Acceptance phases

`hack/multiplane/acceptance.sh` lists the ordered phases; `steps.sh` implements
the harness-side ones and `k8s_evidence.py` records the Kubernetes facts. Before
acceptance starts, the run does the following:

- builds the current source and the site image, and verifies its binary checksum;
- verifies the pinned Flux CLI and install manifest;
- creates the run registry and the platform, hub and cell kind clusters, and
  pushes the site image (the cell pulls it by digest);
- publishes source revision 1 and bootstraps Flux on each cluster (the
  [bootstrap boundary](gitops.md#bootstrap-boundary)). Flux then installs
  Milo, Karmada, host RBAC, the Karmada API configuration and the site base
  in dependency order;
- enrolls credentials, including one token per provider-project component, and
  seeds fixtures;
- starts the custody coordinator on the workstation (the `coordinator` phase,
  `hack/multiplane/coordinator.sh`), which also writes fixture discovery through
  its own discovery identity. Real BMC discovery is not part of this run;
- publishes revision 2, which adds the site services with dispatch disabled.
  `site.sh check` requires the following:
  - the one site Deployment Available from the published digest, labelled as
    owned by the Flux `fleet-site-services` layer;
  - the boot Service at its fixed ClusterIP;
  - the mounted dispatch file reading `false`;
  - only `emptyDir`, ConfigMap, Secret and projected volumes, and no volume
    claim or Job in the site namespace;
- runs `flux-verify`.

The phases are then:

1. **Native Milo routing and RBAC.** Customer create/watch, with equal namespace and request
   names in separate project APIs. Exact Project and namespace UIDs distinguish
   lifetimes. `rbac` verifies against real API servers that the site's
   ServiceAccount cannot create objects, write handoff specs, delete intent, read
   Secrets or create workloads. It also checks forbidden project and hub writes, and
   that revoking the site RoleBinding denies its reads. The cell's Flux,
   not the harness, then restores the binding.
   `custody-crd-rules` then installs only the [Device custody](../development/device-custody.md)
   CRDs into the provider project and requires the project API to refuse the
   writes their CEL rules forbid. It then removes the objects and the CRDs. Milo ignores
   admission policies stored in a project, so this proves the rules hold
   there. It sends nothing to any server.
   `import-inert` then requires that importing the Devices admitted,
   delivered and sent nothing: no operation, allocation, assignment or
   journal entry, and custody with no operation or result. In
   Redfish mode the BMC audit must hold no effect. `staff-access` requires
   the staff identity to read custody, and to be
   forbidden Secrets, every other operation, allocations and custody writes.
   Staff hold no consumer-project or hub credential. `commission-dispatch`
   publishes a source revision that enables dispatch, `commission` then
   commissions the Device as three people, a plan author, an approver and an
   operator, and waits until the capacity projector offers its capacity, and
   `commission-settle` publishes the next revision, which disables dispatch
   again so the install is delivered before the site can start it. Changing
   dispatch does not restart the site Pod. The site boots
   the site image once in burn-in mode. In Redfish mode
   `redfish-commission-mark` requires that burn-in to be target A's one
   effective `On`, with one passed receipt and no effect on target B.
2. **Contention.** Two consumers request one provider capacity. Custody grants one
   allocation; `verify-contention` independently reads Bound for A and
   Pending/InsufficientCapacity for B, and requires custody to name the one
   MachineAllocation, A's. `tenant-isolation` then requires that B, which
   holds nothing, cannot reach the server: its project serves no Device API,
   and an installation the Metal provider names for its unheld allocation is
   refused by custody admission for `HolderMismatch`. The fence, the site
   store and, in Redfish mode, the BMC audit stay unchanged, and nothing is
   delivered.
3. **Admission before effects.** The coordinator admits the `DeviceInstallation`
   and raises the Device's fence, then writes one immutable hub handoff carrying
   that exact assignment, before any effect. `await-delivery` requires the
   following:
   - exactly one Karmada-delivered assignment handoff;
   - no cell status and no journal entry for the operation.
4. **Partition.** Suspend consumer A's Flux Kustomization, stop its API and pause
   the hub. `dispatch` then publishes a revision that sets dispatch to true.
   The cell's own Flux reconciles it from the registry with no hub access,
   and the site process starts the assignment from its local replica.
5. **Completion.** `complete` waits until the site publishes the stored
   `Succeeded` result on the cell's handoff. Evidence later proves exactly one
   firmware-network installer start followed by exactly one disk-only start.
   It uses libvirt's append-only QEMU log, plus one partition marker, one installer
   receipt and one disk-boot receipt in the guest serial logs.
6. **Readiness under partition.** The platform's root sync first reconciles the dispatch revision
   while consumer A stays suspended at the same UID and generation, with no
   Pods (`flux-partition.json`). Consumer A's Kustomization is then resumed and
   Flux restores its API. The site has finished the install,
   but public Ready must still be False while the hub is
   disconnected. A finished site process is not readiness.
7. **Heal and project.** Restart the hub. Flux on every cluster
   must return to Ready at the current revision. Karmada reflects the
   result, and the coordinator accepts it only if it is this cell's observation
   of exactly the assignment carried, with:
   - the assignment's digest, Device, operation and fence;
   - a result at the active operation's fence;
   - observation freshness.

   Public status then follows custody.

   Installation is repeated to confirm the projection is idempotent.
8. **Invalid and stale results.** With the Karmada `HelmRelease` suspended and its
    controller stopped, the harness reopens the answered install handoff and
    substitutes one attribute of the real reflected result at a time: wrong
    cluster name, foreign reporter, duplicate replicas, wrong
    assignment digest, wrong Device, wrong operation, a stale fence, and missing
    reflection. The coordinator must ignore each: custody stays unchanged and the
    handoff stays unanswered. This is fault injection, not a replacement status
    relay.
9. **Release and reuse.** Release creates a `DeviceWipe` through the release
    controller. The wipe goes through the same federation path and site process. `release-status-a` requires consumer A's Machine to be Released with
    Ready False, no `currentInstallationRef`, and no Fleet finalizer, and its
    Installation Released. Custody then names consumer B's allocation, and B
    must show Bound under a higher fence. No mode here has Milo quota, so the quota
    claim is not exercised.
10. **Delivery faults.** `delivery-faults` injects three faults with cell
    bootstrap credentials:
    - the install assignment under a second name, which the API refuses;
    - an assignment naming another cell;
    - an assignment replayed below the Device's stored fence.

    The site must start neither of the last two. The site store must be
    unchanged, no result may appear, and consumer B must stay Bound. In
    Redfish mode the BMC audit must gain no effect.
11. **Deadline and Machine deletion.** `deadline-admit` arms a lab-only hook
    in the site, which then withholds every boot while staying Ready,
    and restarts the coordinator with the lab installation deadline for
    consumer B's installation only. The site still starts the assignment, and the
    installer boot is requested but never served. `machine-delete` has the
    customer delete B's Machine mid-install. One release pass must leave
    custody holding the Device for release with the installation still active
    and no wipe. `deadline-failed` requires the hook to have denied at least
    one boot request, the installation to end `Failed` with
    `DeadlineExceeded`, custody to keep the Device for release, and the site
    to have stopped the work. It accepts an unchanged custody fence: when the
    site reports the deadline before the coordinator expires the
    installation, the next admission raises the fence. The hook is then
    cleared. `deadline-released` requires the release's wipe
    to be admitted above the failed fence and succeed, the Device to be free,
    and the deleted Machine to be gone.
12. **Wrong location.** With capacity free, the consumer A customer recreates its
    request with `locationRef: remote-elsewhere`. Allocation must fail with the
    location-not-served error. The custody records, the site store's state, and the
    Machine's finalizers and status must be unchanged. Free capacity rules out contention as the reason for denial.
13. **Closed boot and evidence.** Live HTTP probes from the site Pod to the
    boot Service are denied after closure. Evidence requires all of:
    - PXE mode, one install and two wipes, each `Succeeded` at its own fence,
      and B's installation `Failed` at its deadline, with the fences
      strictly increasing;
    - completed broker writes and a DHCP lease for the installer NIC;
    - network-only installer XML, and disk XML with no NIC or direct kernel;
    - closed boot admission, no remaining domain or disk;
    - one site Pod for the whole run, whose site container never restarted,
      and no volume claim;
    - custody with no holder;
    - zero OOM kills.
14. **Final convergence and teardown.** `flux-final` requires all three
    clusters at the last revision with nothing suspended, and repeats the
    single-writer ownership audit. After a pass, only exact-prefix resources are deleted, the
    inotify value is restored, and private credentials are removed.

### Flux qualification suite

`task multiplane:flux-qualification` (`run.sh --suite flux-qualification`)
runs the GitOps behavior scenarios that test Fleet's Flux packaging rather
than Fleet itself. It uses the same preflight, lock, fresh topology, Flux
bootstrap and site install as the acceptance runs, and the same exit codes.
Then it completes one installation, runs the scenarios,
releases the Device and verifies the release:

- `flux-drift`: Flux corrects drift, including the boot Service and the site
  Deployment;
- `flux-restart`: controllers restart without duplicate effects.

Each scenario checks that the site Pod, the site store and custody are
unchanged ([coverage](gitops.md#acceptance-coverage)). The
acceptance runs keep Flux bootstrap, site install, `flux-verify`, every Flux
fault guard and `flux-final`, so they still prove the
services Fleet runs on are Flux-installed, single-writer and converged.

Run the suite, and require it to pass, when a change touches any of the
following:

- the Flux or site packaging under `config/`;
- the Flux harness, `flux.py`, or the suite's own phases;
- the pinned Flux or Karmada versions.

Also run it once on the exact head before merging the change. Add
`--redfish` when the change touches the Redfish site packaging. A pass of the
suite never stands in for an acceptance pass, and an acceptance pass is not a
Flux qualification: `result.json` and `summary.json` name the suite that ran.

### Failed or interrupted runs

Failures stop this run's coordinator process and its exact containers (never
delete them) and retain the full private state; execution and custody are **Unknown**. `result.json` names the
failed phase and the retained containers. Stopping is not release evidence:

```sh
hack/multiplane/stop.sh /tmp/fleet-multiplane.REPLACE      # stop only; idempotent
hack/multiplane/teardown.sh /tmp/fleet-multiplane.REPLACE --discard-unknown
```

`teardown.sh` without `--discard-unknown` refuses unless `summary.json` records
verified acceptance evidence. `--discard-unknown` is an explicit human decision after inspection: it
deletes the same exact-prefix resources, keeps every private file, and records
in `teardown.json` that it is not release evidence. Neither script touches other
prefixes. The original limit of 128 inotify instances was insufficient for this
API count: the real Karmada webhook exited with `too many open files`. The bounded
value 1024 resolves that local prerequisite.

### Automatic cleanup

After `FLEET_MULTIPLANE_CLEANUP_AGE_HOURS` (default 12), cleanup removes only runs whose result records a fresh pass with verified release and whose summary verifies the evidence. Failed, resumed or unknown runs, failure snapshots, and containers without retained state remain for manual inspection. Set `FLEET_MULTIPLANE_CLEANUP=0` to disable automatic cleanup. It never touches the following:

- a run that holds or waits for the lock;
- a run being resumed, or one a live process names;
- a run with no result;
- a run with a running container, or a container that was never started;
- containers outside the `fleet-mp-` prefix;
- anything that needs Docker, when Docker cannot be read;
- orphaned containers, when any state directory cannot be read.

It checks a run again just before acting, and first renames its state out of
every search, so a resume cannot pick it up while it is removed. A cleanup
that stopped part way is finished by the next one. Each cleanup tears down at
most two runs (`FLEET_MULTIPLANE_CLEANUP_MAX_TEARDOWNS`), so a backlog cannot
hold the lock for long. `evidence/cleanup.json` lists each removed run with its
status and failed phase, and what was kept and why.
`task multiplane:cleanup -- --dry-run` lists what would be removed; without
`--dry-run` it removes it. A CI runner is single-use, so CI mode does not
clean up.

### Resuming a failed run

To debug a late failure without rebuilding everything, resume the failed run:

```sh
task multiplane:acceptance -- --resume /tmp/fleet-multiplane.REPLACE --from deadline-admit
# or by its prefix; --from defaults to the failed phase:
hack/multiplane/run.sh --resume fleet-mp-REPLACE
```

A resumed run takes the lock like any run, keeps the retained run's state
directory, suite and site provider, and starts its stopped containers.
Stopping the cell's container restarts the site Pod, so the resumed site
starts with an empty store, no guests and no boot evidence. Resume only at a
phase that does not depend on what the site held. It
waits until every API, Flux and the site are available, restarts the
coordinator, and runs the suite from the named phase. It records each earlier
suite phase as `skipped`. It refuses a run that passed, a run with no result
(still going, or killed before it stopped its containers), and a phase
outside the suite: a run that failed during bootstrap must be run fresh. It
cannot be combined with `--redfish`, `--suite` or `--preflight-only`. A resume
that stops before its suite starts, for example in preflight, waiting for the
lock or restarting the topology, leaves the run resumable at the same phase.

Skipped phases are not replayed, so their side effects are not recreated:
coordinator flags, a partition, a suspended Flux object, or a file an earlier
phase wrote. Resuming at a phase that depends on such state starts from a
different state than the original run did; pick `--from` with that in mind.
If the Go sources changed while the resume waited for the lock, it runs the
readiness tests again under the lock, as a fresh run does.

A resumed run reuses the retained run's binaries and site image, so Go
changes made since then are not under test; `resume-<N>.json` records
whether the Go sources changed. Each attempt's phase records and result are
kept as `phases-attempt<N>.jsonl` and `result-attempt<N>.json`.

A resumed run is never an acceptance pass. Its `result.json` carries the
resume record. When it completes, its status is `resumed`, it exits 5, it
says it is not a pass, and its custody is recorded as unverified; when it
fails, it records the failure like any run. Its `summary.json` says
`resumed: true`, and a teardown after it records that it is not acceptance or
release evidence. Only a fresh run whose
every phase passed and that reached teardown counts. After debugging with
`--resume`, a final fresh run is still required.

Offline harness tests run in CI and locally with `task multiplane:test-harness`.
They use fake runtime tools to cover preflight outcomes, the runtime lock
(concurrent starts, arrival order, release on exit and TERM, recovery from a
killed holder, waiter or unreaped owner, the bounded wait, the checks repeated
under the lock, waiting for a live run without the lock), resuming (refusals,
skipped phases, the `resumed` result), cleanup (only old, finished, unlocked runs), Flux source staging
(credential refusal, revision variants, rendering), push records, reconcile waits
(stale acknowledgements rejected, stripped requests reissued), fault-guard
suspension and root-revision receipts, bounded phase timeouts
that kill the process group, journal observation, secret detection,
result mapping, and effect-free teardown refusal.

## Implementation and trust boundaries

**The coordinator.** The custody coordinator (`fleet-multiplane coordinator`) is a
workstation process with its own token. Its loop (`internal/delivery`) reconciles
each Device's custody, builds the assignment for the active operation from custody
and the operation spec as admitted, creates its handoff, collects the cell's
results. The coordinator configuration names the
cell as the site serving each Device. It is the only custody writer. The Metal
provider creates allocations and installations, and the release controller
creates wipes, each with its own token. An operation's creator is the identity a
`SelfSubjectReview` reports. The local Milo enforces the custody CRD rules and
registers no creator webhook, so this run does not prove that rule.

The same process hosts the release recovery controller on a controller-runtime
manager, as `fleet-manager` does. It watches custody and allocations as the
Metal provider and recoveries and wipes as the release controller, reads each
consumer's Machine before a recovery releases its allocation, and creates
recovery wipes as the release controller. The ServerStatus projector writes
each server's summary under the projector token.

**Handoffs.** `internal/coordination.Hub` creates an immutable
`MachineAllocationHandoff` under `coordination.fleet.datumapis.com/v1alpha1`,
labelled with the cell and a role. An assignment handoff carries one assignment
(`spec.device` and `spec.assignmentJSON`). A report handoff has no assignment and
asks for a Device's fence report. The assignment is stored as a JSON string so
API-server normalization cannot reorder it and change its digest. `spec` is
immutable through CRD CEL. The name derives from the Device, the operation UID and
the fence, so a changed assignment under the same name conflicts.

`internal/coordination.SiteReconciler` runs in the site process
(`fleet-multiplane site`), a controller manager that watches this cell's
handoffs. It reconciles a handoff when it is delivered or relabelled and when
its worker stops. It validates that the handoff names this cell, that its
name is derived from its assignment, and that the assignment is valid. While
dispatch is on it starts each unanswered assignment that has no stored
result, through the site runner, which fences and checks every step. An
assignment below the Device's stored fence is refused. It publishes the
fence it has seen for the Device. For an assignment, it publishes the result
that the handoff already carries, or else its stored result. It forgets a
result once the coordinator has labelled the handoff answered. It writes a
report only when its contents change, and the
coordinator reads the last report written, with no age limit. See
[site execution](site-execution.md#the-site-process).

The site holds no hub, consumer or provider-project credential. The
coordinator accepts only this cell's observation of exactly the assignment the
handoff carries. This proves operation completion, not ongoing guest
health or live production hardware attestation.

Allocation serves exactly one location, `local`, bound to the configured cell.
`Runner.request` rejects any other Machine `locationRef` or an empty
`Config.Cell`. It returns `ErrLocationNotServed` before the quota claim, the
allocation or any finalizer. The CLI treats this rejection, conflicts, fencing
and invalid requests as terminal instead of retrying until timeout.

Release projection runs only after the allocation is `Released`, which needs every
release gate closed and custody back at `None`, so finalizer removal is safe. Each step is
retry-safe. The referenced Installation is retired first (`Released`, Ready
False), then `currentInstallationRef` is cleared and the Machine is published
`Released` with Bound and Ready False. The Fleet finalizer is removed last, from
the server's fresh copy, so the removal is not reverted. Reuse writes consumer B's
Bound status only from the allocation custody committed. The CRD types
Installation `status.phase` as a free-form string with no enum or CEL rule, so
`Released` is schema-valid. `release-status-a` reads it back from the real Milo
API.

The site enrolls each Device it serves. The local VM site's enrollment is
`config/site/base/enrollment.json`, and the Redfish site's is built by
`redfish-enroll`. Fixture access checks it against the admitted snapshot before
any effect. No Device, capacity, allocation or Installation identity is
substituted for another.

The site has one identity: get, list and watch on handoffs, update of
handoff status, and get on a payload by name. In its own namespace it may
create a Lease, get and update only its own leader Lease, and record Events.
Its token is mounted only in the site container.

The coordinator's hub Role grants handoff create, get, list, watch and patch (to
label a result answered, while the spec stays immutable), but no status writes. Karmada uses a separate member
ServiceAccount with namespace-scoped intent writes. It also has cluster-wide
read/watch for handoffs, because its member informer lists that resource across
namespaces, and it can read nodes/pods/namespaces and discovery/health endpoints.
It has no Secret-reading permission or local status-writing grant. Coordinator and
Karmada tokens are 24-hour local ServiceAccount tokens; the harness does not
refresh them for long-running deployments. Bootstrap administrator credentials
remain on the host. No cell credential leaves the cell.

Milo static-token RBAC grants live in the native root RBAC store, where its RBAC
authorizer reads them. Customer tokens cannot write status or read Secrets. The
coordinator, the Metal provider, the release controller and the discovery identity
each have a separate provider-project role (`hack/multiplane/milo.py`). The
management phases use separate project read/status roles. Tests also delete the
cell RoleBinding, verify denial, and restore that exact binding. These tests
establish Kubernetes RBAC behavior, not caller-preserving production Milo IAM.

The local runner's catalog, publication, hardware observations, source-use
admission and `Clear` cleaning policy are explicit synthetic fixtures, and no
quota system serves the run. The MachineAllocation, custody and operation records
are written before effects. Networking is deliberately empty; no NSO/IPAM/routing
implementation is substituted. Adoption and production service readiness are never
enabled.

## Verification and remaining gaps

No live run of this composition is recorded yet. The offline checks below
pass; they establish neither federation nor PXE acceptance.

### Offline checks

```sh
go test -race -count=1 ./...
go vet ./...
task multiplane:test-harness        # includes hack/multiplane/test-k8s-evidence.py
shellcheck -S warning hack/multiplane/*.sh hack/local-vm/start-libvirt hack/local-vm/site-runtime
git diff --check
```

Deterministic Go tests cover, among others:

- allocation, installation, release and reuse on custody against a real API server
  (`TestAllocateInstallReleaseReuse`, `TestConcurrentAllocatorsOneWinner`,
  `TestAnAllocationThatLostItsDeviceIsReplaced`);
- the federation layer: an assignment's round trip, only this cell's observation
  accepted, and a cell running only its own assignments
  (`internal/coordination`);
- the local VM site: install then wipe, and the boot server serving only an
  open admission at the stored fence (`internal/site/vmwork`);
- the site framework's fences, deadlines and results (`internal/site`);
- location rejection before allocation (`internal/multiplane`).

They do not pretend to implement Karmada in memory.
Only the live command establishes federation and PXE acceptance.

### Known limitations of the local MVP

These limits apply, and the harness does not hide them:

- **Nothing survives a site restart.** The site store, with each Device's
  fence, journal and results, is in the site process's memory, and guest
  disks are in the Pod's scratch volumes. A restarted site reports no fence,
  no longer refuses older assignments, and runs a still-delivered assignment
  again from its first step. No failure handling covers this: no journal
  resume, no replay protection and no record of steps that reached the
  server. See [site restart](site-execution.md#restart).
- **Location validation is local to this runner.** `ErrLocationNotServed` is
  enforced by `internal/multiplane.Runner.request` for its single `local`
  location and configured cell. The shared allocator and the production manager
  do not implement location binding.
- **Lost effects end at the deadline.** A lost PXE network, lease or broker
  delivery leaves the assignment waiting until its deadline, when the
  operation ends `Failed` and custody frees the Device.
- **Single-node site.** The site is one Pod on one kind node. Multi-node or
  HA execution is not designed.
- **Site revisions roll the Pod.** A services-layer change, such as a new
  site image, recreates the Pod and stops any running guest.
- **GitOps seams.** The Flux source is a plain-HTTP, unsigned registry on the
  kind network. Credentials are enrolled imperatively, not with SOPS or
  External Secrets. The Karmada API is reconciled with its admin kubeconfig,
  and the three clusters share one VM. Revisions are staged from the checkout;
  nothing is published. See [what is not production](gitops.md#what-is-not-production).
- **No creator webhook, and no real BMC discovery.** The local Milo enforces the
  custody CRD rules but registers no creator webhook. Fixture discovery writes
  Device status through a separate discovery identity on the workstation; real
  BMC discovery is not part of the run.
- **Qualification scope.** A non-disposable provider, KVM, UEFI, real hardware/BMC,
  production Milo IAM, quota and networking remain out of scope.

The production gaps include caller-preserving admission, source-use IAM,
service-owned quota recovery/settlement, source publication custody, true project
provisioning/deletion, cell enrollment and revocation at the hardware effect
boundary, live hardware/network attestation, token rotation, sustained outage
behavior beyond configured freshness, restart recovery at the site, and independent HA failure domains.
There is no production-equivalence or production-readiness flag to enable.

### Automation notes

Source fingerprints include all internal Go packages, `config/multiplane`,
`config/site`, the harness, and module manifests, and exclude Python caches.
Each Flux source revision also has its own per-file SHA-256 list in evidence. Phase deadlines are
enforced even with partial output or closed stdout. Image-tag removal is
reported separately from container cleanup. Teardown does not verify that
every Docker volume is absent. Scenario booleans in the summary derive from
successful bounded phases and checked log markers. The partition check runs
with the host publisher stopped, as described above.
