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
| `cmd/` | One binary per directory: `fleet-manager`, `fleet-registration`, `fleet-bmc-discovery`, `fleet-multiplane` (multi-plane acceptance and the cell site process), `fleet-simulator`, the boot, install and burn-in tools, the BMC session relay (`fleet-bmc-relay`) and the `datumctl metal` plugin (`datumctl-metal`), and smoke and preflight runners. |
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
task test:envtest           # every Go test; plain `go test` skips the API server tests and still prints ok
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

A pull request that changes only docs or a portal plugin skips the Go jobs.
`hack/ci-skip.sh` decides that. When a Go test starts to read a file under `docs/` or
a plugin, add the file to the list there. CI fails a test that reads an unlisted file
by name, but not one that scans a directory.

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

## What never enters the repository

This repository is public. Check every change, including commit messages, pull
request text and test fixtures, for details of a real deployment.

| Never commit | Use instead |
| --- | --- |
| Real IP addresses, public or private | `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24` or `2001:db8::/32` |
| Real hostnames and domains of an operator | `example.com`, `.example`, `.test` or `.invalid` names |
| Real site, rack, server, cluster or project names | Invented names such as `ex1`, `rack9`, `node7` or `project-a` |
| Real serial numbers, system UUIDs, MAC addresses or key pins | Obviously synthetic values |
| People's names, usernames or email addresses | A role, or `alice@example.com`. `CODEOWNERS` and CI approval policy are the exceptions |
| Links to private repositories, pull requests or dashboards | State the requirement; leave the wiring to the deploying repository |
| Dated rollout evidence, branch commit hashes, environment checklists | Keep them with the environment. Document how to do the task anywhere |

Values a build or deployment needs from a real environment come from outside the
repository, such as a repository variable or a patch in the deploying
repository. `hack/validate-ip-literals.sh` fails CI on an unlisted IPv4 literal
and on an unlisted global or unique local IPv6 literal.
`hack/validate-deployment-names.sh` fails CI on rack, cluster and domain names
in the form real deployments use, on a vendor-assigned MAC address, on a
generated `netbox-` record name that does not start with eight zeros, and on
links to the private infrastructure repository. Neither catches a bare site
code, a serial number, a MAC address without separators or a person's name, so
check for those yourself.
