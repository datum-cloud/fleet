# Datum Metal and Fleet

Bare Metal is Datum's customer-facing machine service at `metal.datumapis.com`.
Fleet manages physical infrastructure at `fleet.datumapis.com`; the internal
handoff API between management and cells uses `coordination.fleet.datumapis.com`.

Fleet manages owned and rented infrastructure. It tracks equipment, allocates
machines, installs operating systems, and supports managed clusters and node
services. Each subsystem owns its resources and controls changes to them.

Fleet is under development. This repository contains the service design, alpha
APIs, lifecycle libraries, site workers, deployment manifests and synthetic and
lab validation environments. By default the manager makes no provider changes.
Manager flags enable physical paths that are built and lab-tested but not
qualified for production allocation. The
[implementation status](docs/development/README.md) states what each mode does,
how each subsystem was verified and what is missing.

## What Fleet is for

- Plan, register, and verify physical infrastructure and its connections.
- Publish machine classes into eligible projects and allocate provider-owned
  capacity through one shared allocator.
- Install supported operating systems and provide allocation-scoped networking,
  power, console access, and safe release for standalone customers.
- Manage cluster membership, logical node identity, configuration, and replacement
  using the same machine allocation and installation services.
- Place platform node services, such as Private DNS resolvers, on managed nodes
  and incorporate their readiness into consumer placement gates.

The first bare-metal release must exercise a standalone customer workload on a
qualified OS other than Talos, without requiring a managed cluster or an ongoing
guest agent. Provisioning engines and provider integrations remain pluggable.

The [enhancements index](docs/enhancements/README.md) lists each design with its
implementation state. The network-boot contract is implemented; see
[boot network](docs/operations/boot-network.md). The
[PXE installation enhancement](docs/enhancements/pxe-installation/README.md)
proposes managed images and bounded delegation to customer PXE.

## Learn more

Start with the [product overview and documentation guide](docs/README.md) to
understand who Fleet serves, how its lifecycle fits together, and what exists
today. Then choose a topic:

| Topic | What you will find |
| --- | --- |
| [Functionality](docs/functionality/README.md) | Capabilities, customer journeys, and API contracts |
| [Architecture](docs/architecture/README.md) | Planes, subsystems, ownership boundaries, and design rationale |
| [Operations](docs/operations/README.md) | Runbooks, binaries, and deployment |
| [Troubleshooting](docs/troubleshooting/README.md) | Symptoms and where to look |
| [Enhancements](docs/enhancements/README.md) | One design per feature, with its implementation state |
| [Glossary](docs/glossary.md) | Terms and kinds |

Hardware telemetry from server BMCs is described in the
[hardware telemetry enhancement](docs/enhancements/hardware-telemetry/README.md).
The manager's optional reconciler configures a shared exporter and
OpenTelemetry Collector from registered Devices. An optional
[device hardware publisher](docs/enhancements/hardware-telemetry/publisher.md)
is a second, not-yet-deployed path to the same two metric families.
The [Bare Metal CLI enhancement](docs/enhancements/metal-cli/README.md) proposes
`datumctl metal`.

Contributors should also read the [repository guidance](AGENTS.md) and
[implementation roadmap](docs/development/roadmap.md).
