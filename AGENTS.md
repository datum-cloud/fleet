# Working in Fleet

Fleet is a Go module (`go.datum.net/fleet`) with alpha Kubernetes APIs, controllers,
site workers, Kustomize deployment roots, and two portal UI plugins. Read `README.md`,
the [architecture guide](docs/architecture/README.md), and the
[implementation status](docs/development/README.md) before changing subsystem
behavior. The pinned source proposals in `docs/proposals/` explain intent; where they
disagree with the code or the implementation status, the code wins.

## Repository layout

| Path | What it holds |
| --- | --- |
| `internal/api/` | API types. `v1alpha1` is `metal.datumapis.com`, `provider/v1alpha1` is `provider.metal.datumapis.com`, `inventory/v1alpha1` and `operations/v1alpha1` are the physical inventory and device-operations kinds in `fleet.datumapis.com`, `boot/v1alpha1` is the boot endpoint's window kind in `boot.fleet.datumapis.com`. The coordination kinds are in `internal/coordination`. |
| `internal/` (other packages) | Controllers and libraries: allocation, custody and operations, capacity registration, offerings and catalog publication, BMC discovery, site execution and Redfish workers, network and IP address adapters, Milo integration, the manager, the simulator, and test harnesses. |
| `cmd/` | One binary per directory: `fleet-manager`, `fleet-registration`, `fleet-bmc-discovery`, `fleet-multiplane` (multi-plane acceptance and the cell site process), `fleet-simulator`, the boot, install and burn-in tools, and smoke and preflight runners. |
| `config/` | Kustomize roots and components. CRDs are in `config/base/crd` (Metal and provider groups), `config/components/inventory/crds`, `config/components/device-operations/crds`, `config/components/boot-windows`, and `config/multiplane/coordination`. See the [deployment guide](config/README.md). |
| `ui/provider`, `ui/consumer`, `ui/shared` | The staff-portal plugin, the cloud-portal plugin, and code both share. Each plugin is its own pnpm project. |
| `docs/` | Architecture, implementation status, functionality, operations runbooks, enhancements, and pinned proposals. Start at [docs/README.md](docs/README.md). |
| `hack/`, `build/`, `test/` | Validation and lab scripts, Dockerfiles and image inputs, and acceptance harnesses. |
| `Taskfile.yaml` | Task entry points for envtest, the standalone smoke, the multi-plane runs, and manifest validation. |

The [API boundaries](docs/architecture/README.md#api-boundaries) table lists every
packaged kind and its CRD file. Keep it in step when a CRD is added or removed.

## Commands

Run from the repository root:

```sh
go test -race ./...         # needs KUBEBUILDER_ASSETS for envtest; `task test:envtest` sets it
go vet ./...
./hack/validate-doc-links.sh  # needs ripgrep
git diff --check
```

For a UI plugin, run in `ui/provider` or `ui/consumer`:

```sh
pnpm install --frozen-lockfile --ignore-scripts
pnpm typecheck && pnpm test && pnpm build
```

CI (`.github/workflows/ci.yml`, `ui-plugins.yml`) also builds every Kustomize root and
runs the `hack/validate-*` and `hack/test-*` scripts. The longer runs
(`task standalone:test`, `task multiplane:acceptance`) are described in the
[implementation status](docs/development/README.md#build-test-and-run) and the
[operations guide](docs/operations/README.md).

## Development conventions

- Keep implementation decisions and their rationale in repository documentation.
  Distinguish proposed contracts from implemented and verified behavior.
- Add dependencies, generation, and CI only when an implementation needs them. Do
  not infer a backend choice from illustrative names in the proposals.
- Preserve separate physical asset, allocation, installation, and managed node
  identities. Keep one authoritative writer for each configuration surface.
- Use the same allocator and installation contracts for standalone and managed
  consumers. Keep networking, IPAM, routing, and service policy with their owners.
- Retain operation authority and exact inputs before effects. Treat uncertain
  execution, cleanup, or verification as unknown; do not convert it to readiness.
- Keep adoption observational until an explicit ownership transition. Creating or
  importing records must not trigger provisioning or expose occupied capacity.
- Keep credentials, kubeconfigs, rendered secret-bearing configuration, and local
  provider token files out of Git. Use synthetic data for examples and fixtures.
- Validate documentation links and whitespace for documentation changes. Document
  the actual commands for new code, and add tests for relevant concurrency,
  authorization, lifecycle, and recovery behavior.
