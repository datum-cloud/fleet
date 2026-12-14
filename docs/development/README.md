# Fleet implementation status

[Documentation overview](../README.md) · [Operations guide](../operations/README.md)

This page records what is built, how it was verified and what is missing. The
code wins where a proposal or an enhancement disagrees. The
[roadmap](roadmap.md) lists proposed milestones. Pinned proposals are in
[docs/proposals](../proposals/fleet-management/README.md).

Current names: customer kinds are in `metal.datumapis.com`, provider offerings
in `provider.metal.datumapis.com`, physical inventory and device operations in
`fleet.datumapis.com`, the cell handoff in `coordination.fleet.datumapis.com`
and boot windows in `boot.fleet.datumapis.com`. The
[API boundaries](../architecture/README.md#api-boundaries) table lists every kind.

## Production readiness

This is the one place that states what is safe to run. Other pages link here.

- **The default packaged deployment is inert.** `config/milo` and
  `config/overlays/management-plane` run the manager with blocked lifecycle
  handlers. It discovers consuming projects, pins `status.requestedHardware` on
  Machines and reports `/readyz` for discovery and cache health. It allocates
  nothing and calls no provider. `fleet-registration` serves admission only.
- **Flags turn on real effects.** `--synthetic-staging` serves networkless
  synthetic servers from a simulator site. `--physical-catalog-publication`,
  `--physical-customer-lifecycle`, `--physical-unverified-handoff` and
  `--physical-site-config` install the physical handlers: they bind a Machine
  to granted capacity, power it and install an OS on a real server through a
  hub handoff to a cell site. Only `config/overlays/physical-catalog-staging`
  sets them, and `hack/validate-unverified-handoff.sh` keeps
  `--physical-unverified-handoff` out of the production roots.
- **Bootstrap payloads are off in every root.** `--bootstrap-payloads` installs
  no handler: it carries payloads through the hub and admits installations that
  name a bootstrap Secret. It needs `--bootstrap-digest-key-file` on the
  manager and `--bootstrap-payloads` on the cell's site. Without it, the
  coordinator refuses every bootstrap Secret and seed with
  `BootstrapUnsupported`.
- **Physical paths are built and lab-tested. They are not qualified for
  production allocation.** An Installation's accepted create is its only
  authorization, no packaged mode configures a Milo quota client, the physical
  path allows every image a publication grants without an image-use check, and
  the site speaks bearer-token HTTP, not mTLS.
- **Hardware telemetry** is optional. Setting `--hardware-telemetry-config`
  turns on the reconciler that renders exporter configuration. It polls on a
  timer rather than watching; see [Explicit gaps](#explicit-gaps).

Passing a synthetic test does not prove live acceptance. See
[Explicit gaps](#explicit-gaps).

## Subsystem status

States: **Implemented** (built, tested, in use by a mode), **Partial** (some
paths built), **Scaffold** (code exists, no mode uses it), **Not started**.
Verified by: `unit`, `envtest` (real API server), `smoke` (standalone smoke),
`multiplane` (Milo, Karmada and a cell), `lab` (emulators, local VMs, QEMU) and
`hardware` (a physical server). No row is verified on `hardware` unless it says so.

| Subsystem | State | Verified by | Known gaps | Docs |
| --- | --- | --- | --- | --- |
| API types and CRDs, five groups | Implemented | unit, envtest | Alpha; Metal Service stays Draft | [API boundaries](../architecture/README.md#api-boundaries) |
| Device custody and operations | Implemented | unit, envtest, smoke, multiplane | Failed operations are not tracked as unknown; recovery holds removed for now | [Device custody](device-custody.md) |
| Allocation, installation and release | Implemented | unit, envtest, smoke, multiplane | No caller-preserving production admission; no quota in any packaged mode | [Device custody](device-custody.md#allocation-and-release), [Manager](manager.md#allocation-and-quota) |
| Machine power | Implemented | unit, envtest, smoke | Allocation creates `DevicePowerOperation` from `Machine.spec.powerState` under `--physical-customer-lifecycle`; no run on a physical site | [Device custody](device-custody.md#device-power-operations) |
| Commissioning and burn-in | Implemented | unit, envtest, smoke, multiplane, lab | Simulator, local VM and Redfish sites run workers; no production site registers one | [Device custody](device-custody.md#commissioning), [HTTPS burn-in](../operations/https-burnin.md) |
| Capacity projector and registration | Implemented | unit, envtest, smoke, multiplane | Deployment trust inputs and live Milo acceptance | [Capacity registration](inventory-capacity-registration.md) |
| Planned capacity | Implemented | unit, envtest | Customer portal offers one location | [Planned capacity](../enhancements/planned-capacity/README.md) |
| Provider offerings and catalog publication | Partial | unit, envtest, smoke | Installation and management policy on the offering is proposed | [Provider offerings](provider-offerings.md) |
| Manager: discovery, per-project runtime, requested hardware | Implemented | unit, envtest (multi-project) | None recorded | [Manager](manager.md) |
| Customer admission: creator webhooks, preflight | Partial | envtest | Creator webhooks ship; the preflight component is in no root | [Manager](manager.md#admission) |
| Milo quota claim | Scaffold | unit | No packaged mode configures a Milo quota client; planned-capacity quota holding applies only where quota is wired | [Manager](manager.md#allocation-and-quota) |
| Network attachment (NSO) | Partial | unit, envtest | `internal/network/nso` is built and the manager watches NSO Network and claims, but no binary sets `Allocator.Network`; a networked Machine is refused | [Network attachment](../operations/network-attachment.md) |
| Physical inventory, ten kinds | Implemented | unit, envtest | No physical verification or adoption path | [Physical inventory](../operations/physical-inventory.md), [hardware catalog](hardware-catalog.md) |
| BMC discovery | Implemented | unit, TLS end to end | Not qualified on vendor hardware | [BMC discovery](../operations/bmc-discovery.md) |
| Site framework and Redfish workers | Implemented | unit, multiplane, lab | Site store is one process's memory; no replication; no mTLS site identity | [Site execution](../operations/site-execution.md), [Redfish lab](../operations/redfish-lab.md) |
| Simulator site | Implemented | unit, smoke | Test only | [Test harnesses](test-harnesses.md#simulator-site) |
| HTTPS boot endpoint, install and burn-in | Implemented | unit, envtest, lab | Not run behind a real load balancer or on hardware | [HTTPS install](../operations/https-install.md), [contract](https-install-contract.md), [burn-in contract](https-burnin-contract.md) |
| Network boot (DHCP reservations) | Implemented | unit, envtest, lab (Kea) | Not exercised at a site | [Boot network](../operations/boot-network.md) |
| OS images and bootstrap data | Partial | unit, envtest, multiplane | No image-use check: the physical path allows every published image; seed delivery runs only in isolated tests | [Machine images](machine-images.md) |
| Cell handoff (coordination group) | Implemented, opt-in | multiplane | No production overlay installs it | [Multi-plane](../operations/multiplane.md) |
| Hardware telemetry | Partial | unit, envtest | Dynamic delivery not verified live; key pin enforced locally, upstream contribution open; the optional publisher is not deployed | [Hardware telemetry](../enhancements/hardware-telemetry/README.md) |
| Activity policies | Implemented | unit | Milo does not apply them yet | [Activity policies](activity-policies.md) |
| UI plugins (staff, customer) | Implemented | unit | See the UI documents | [Staff inventory UI](staff-inventory-ui.md) |
| Milo acceptance harness | Scaffold | unit | The live command always ends `Blocked` | [Test harnesses](test-harnesses.md#milo-acceptance-harness) |
| Managed clusters, node services, `datumctl metal` | Not started | none | Proposals only | [Roadmap](roadmap.md) |

## Documents in this folder

| Document | What it holds |
| --- | --- |
| [Manager](manager.md) | Project discovery, per-project runtime, routes, requested hardware, admission, allocation and quota |
| [Test harnesses](test-harnesses.md) | Standalone smoke, simulator site and Milo acceptance harness |
| [Device custody](device-custody.md) | Custody, operations, site execution, power, commissioning, capacity status |
| [Inventory capacity registration](inventory-capacity-registration.md) | Stage 1 and stage 2 capacity admission and Device deletion protection |
| [Provider offerings](provider-offerings.md) | Offerings, assignments and consumer access |
| [Machine images](machine-images.md) | Image catalog, publication and bootstrap data |
| [HTTPS install contract](https-install-contract.md) | The endpoint, worker, installer and installed-OS interfaces |
| [HTTPS burn-in contract](https-burnin-contract.md) | The network-booted burn-in |
| [Hardware catalog](hardware-catalog.md) | Manufacturer and DeviceType records |
| [Site and Facility relationship](site-facility-relationship.md) | The inventory `Site` kind and Facility membership |
| [Device-reported placement](device-reported-placement.md) | Observational placement on a Device |
| [Imported Device UUID](imported-device-uuid.md) | Completing a serial-only Device identity |
| [Physical bind](physical-bind.md) | The bind confirmation boundary for physical Machines |
| [Inventory telemetry](inventory-telemetry.md) | Proposed inventory power telemetry |
| [Activity policies](activity-policies.md) | One ActivityPolicy per Fleet kind |
| [Staff inventory UI](staff-inventory-ui.md) | The staff portal inventory tab |
| [Datum inventory UI alignment](datum-inventory-ui-alignment.md) | Navigation and style rules for the inventory UI |
| [Infrastructure navigation proposal](infrastructure-navigation-proposal.md) | Proposed host navigation for the infrastructure area |
| [Roadmap](roadmap.md) | Proposed milestones and required evidence |

Package and tool READMEs: [HTTPS boot endpoint](../../internal/httpsboot/README.md),
[telemetry delivery](../../internal/hardwaretelemetrydelivery/README.md),
[telemetry discovery](../../internal/hardwaretelemetrydiscovery/README.md),
[telemetry reconciler](../../internal/hardwaretelemetrycontroller/README.md),
[device hardware publisher](../../internal/devicehardwarepublisher/README.md),
[device hardware projection](../../internal/devicehardwaremetrics/README.md),
[consumer hardware metric projection](../../internal/hardwaremetrics/README.md),
[telemetry rendering](../../internal/hardwaretelemetryrender/README.md),
[hardware telemetry exporter overlay](../../third_party/idrac_exporter/README.md),
[resource metrics policies](../../config/components/resource-metrics/README.md),
[installer image build](../../hack/installer/README.md),
[isolated DHCP proof](../../hack/dhcp/isolated-proof.md),
[staff portal plugin](../../ui/provider/README.md),
[cloud portal plugin](../../ui/consumer/README.md),
[Milo acceptance harness](../../test/acceptance/milo/README.md) and its
[coverage inventory](../../test/acceptance/coverage.md).

## Build, test, and run

Run the implemented checks from the repository root:

```sh
go test -race ./...
go vet ./...
./hack/validate-doc-links.sh   # needs ripgrep
git diff --check
```

CI runs every Go test once with the race detector, split across parallel jobs
by package and, for the custody, allocation, staging and redfishwork
packages, by test. A skipped test fails its job,
because each skip here means a missing tool or envtest assets. Render,
kustomize and script checks run in their own jobs, and the `hack/validate-*`
and `hack/test-*` scripts run there too. A pull request builds every published
image without pushing it. Images and the Kustomize bundle are published only
from `main` and from release tags; see
[published artifacts](../../config/README.md#published-artifacts).

`NOTICE` lists the licenses of the third-party Go modules in Fleet's binaries,
of the pinned idrac_exporter and its Go modules, and of the npm packages in the
portal plugins. A change to `go.mod`, a portal plugin's lockfile or the pinned
idrac_exporter revision needs `task notice`, which runs `hack/notice.sh` with
Go, jq and the plugins' pinned pnpm. CI fails a pull request whose `NOTICE`
differs from a fresh generation, and a release tag with a stale `NOTICE`
publishes nothing.

Run it with a standard Go install. go-licenses fails to classify the standard
library when `GOROOT` sits inside the module cache, which is where a toolchain
Go downloads by itself lives.

An npm package that ships no license file fails the script. Add its upstream
license text, with the copyright line, as
`hack/notice-licenses/<name>@<version>`, with `/` in the name written as `%`.
The script also fails when a file there names no installed package version.

The boot image carries its own notices in `/usr/share/doc/fleet-boot-https/`,
outside the `/boot` tree it serves. The Dockerfile's `licenses` stage builds
them from the image's own inputs with `hack/boot-https/collect-licenses`:
`COMPONENTS.tsv` lists iPXE and every Debian package in the installer and
burn-in images with its version, source package and licenses; `ipxe/` holds
iPXE's license files, the source tree of the pinned commit and the loader's
build inputs; `debian/` holds each package's copyright file, the license
texts they refer to and `SOURCES.tsv`, the source package versions on the
pinned Debian snapshot; `SOURCE-OFFER` is the written offer for the Debian
sources; `NOTICE` is the file above. The stage fails the build, and so the
publish, when a shipped package has no copyright file, a copyright file names
a license text the image lacks, or iPXE's license files or source are missing.
A copyright file that names a license text Debian never shipped goes in
`build/boot-https/license-reference-exceptions` as package and file name;
the stage also fails on an entry no copyright file needs.
`hack/boot-https/test-collect-licenses.sh` tests these checks.

The manager's multi-project envtest test needs envtest binaries. CI installs
them. Locally, run `task test:envtest`, which sets `KUBEBUILDER_ASSETS` through
`setup-envtest` and runs `go test -race ./...`.

| Task | What it runs |
| --- | --- |
| `task standalone:test` | The [standalone smoke](../operations/standalone-smoke.md) in a disposable kind cluster |
| `task multiplane:acceptance` | The [multi-plane acceptance](../operations/multiplane.md) |
| `task multiplane:redfish-acceptance` | The same run through the [Redfish lab](../operations/redfish-lab.md) |
| `task multiplane:https-install-acceptance`, `task multiplane:https-burnin-acceptance` | The HTTPS [install](../operations/https-install.md) and [burn-in](../operations/https-burnin.md) suites on a UEFI lab VM |
| `task multiplane:flux-qualification`, `task multiplane:media-acceptance` | The Flux scenarios and the virtual media suite |
| `task multiplane:preflight`, `task multiplane:test-harness` | Prerequisite check and the harness's offline tests |
| `task boot-network:kea-lab` | Real Kea, the synchronizer and the feed on one bridge |
| `task manifests:validate` | Renders and validates the production roots |
| `task activity:test` | The [ActivityPolicy](activity-policies.md#changing-the-policies) checks |
| `task milo:validate`, `task milo:test:fail-closed` | The Milo acceptance packaging and its fail-closed tests |

For UI plugins, run `pnpm install --frozen-lockfile --ignore-scripts`, then
`pnpm typecheck && pnpm test && pnpm build` in `ui/provider` or `ui/consumer`.

Render every Kustomize root before publishing the bundle:

```sh
kustomize build config/milo >/dev/null
kustomize build config/milo-synthetic >/dev/null
kustomize build config/overlays/management-plane >/dev/null
kustomize build config/overlays/synthetic-staging >/dev/null
kustomize build config/overlays/physical-catalog-staging >/dev/null
```

For an isolated local simulator site, create a synthetic token file and
enrollment and keep the default loopback listener:

```sh
state_dir=$(mktemp -d)
runtime_token_file=$(mktemp)
chmod 600 "$runtime_token_file"
openssl rand -hex 32 >"$runtime_token_file"
cat >"$state_dir/enrollment.json" <<'JSON'
{"default/server-example-001": {"bmcEndpoint": "https://192.0.2.31:443", "systemUUID": "00000000-0000-4000-8000-000000000031", "bootMACAddress": "02:00:00:00:00:31", "bmcPublicKeySHA256": "3131313131313131313131313131313131313131313131313131313131313131", "disks": ["disk-0"]}}
JSON
go run ./cmd/fleet-simulator \
  --runtime-token-file="$runtime_token_file" \
  --enrollment-file="$state_dir/enrollment.json"
```

Add `--discover` to write fixture discovery with the in-cluster credential.
Remove the token and enrollment files when the run is complete.

## Explicit gaps

- No caller-preserving admission authorizes a lifecycle effect. The create
  webhooks record the creator, but a watch controller cannot recover the
  original caller, and the physical path takes the accepted create as authority.
- No packaged mode holds a Milo quota claim. Milo supplies neither a custody
  anchor nor a release acknowledgment for one, so Fleet's own finalizer stands
  in for both.
- No image-use check runs. The physical path allows every image a
  publication grants; the Milo image-use check is not implemented.
- Live Milo project, IAM, catalog and quota event adapters are not implemented.
  Fleet's controllers use watches. Three loops poll instead: the hardware
  telemetry reconciler, the custody coordinator loop and synthetic staging's
  fixture discovery, each described below.
- Two writers emit the Device hardware families
  `datum_fleet_device_hardware_{fan_speed_rpm,temperature_celsius}`: the
  Collector rename path the manager configures, and the
  [device hardware publisher](../enhancements/hardware-telemetry/publisher.md).
  The design wants one. Which stays is undecided.
- The hardware telemetry reconciler polls. It requeues itself every
  `reconcileIntervalSeconds` and lists Devices on each pass instead of watching
  them, which departs from the controller-runtime watch direction the rest of
  Fleet follows.
- The custody coordinator loop polls. It makes a pass every second, and each
  pass lists every Device and DeviceCustody in the provider namespace through
  to the API server, not from a cache.
- Synthetic staging's fixture discovery polls. The manager writes fixture
  discovery for the synthetic site's Devices every minute.
- The packaged exporter template lacks the admission store volume, the 9349 and
  9350 listeners and the TLS Secrets the current exporter needs. See the
  [template README](../../config/hardware-telemetry/README.md#what-an-operator-must-add).
- No binary sets `Allocator.Network`, so a Machine that names a network
  interface is refused.
- There is no mTLS workload identity, target-level authorization or production
  site credential protocol.
- The site store is one site process's memory. Replication and backup are not
  implemented.
- The Milo acceptance harness cannot pass: its live scenario does not exist.
