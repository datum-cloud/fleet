# Fleet functionality

[Product overview](../README.md) · [Architecture](../architecture/README.md) ·
[Operations](../operations/README.md) · [Troubleshooting](../troubleshooting/README.md)

Fleet's design covers infrastructure from planning to reuse. Not every
capability is built: check the [implementation status](../development/README.md)
before relying on one. The [enhancements index](../enhancements/README.md)
lists each design with its state.

Customer machine allocation and installation are exposed through **Bare Metal**
at `metal.datumapis.com`. Fleet manages the underlying physical infrastructure;
see [API boundaries](../architecture/README.md#api-boundaries) for the
distinction between the customer service, the inventory and device operation
kinds, and the alpha, opt-in coordination contract. The [glossary](../glossary.md)
defines the terms.

## Capabilities and contracts

Each row names the current contract or runbook first. The proposal is the
background.

| Capability | Experience | Current contract or runbook | Proposal |
| --- | --- | --- | --- |
| Physical inventory | Plan installations and verify equipment, cables and power | [Planning and registering devices](../operations/physical-inventory.md), [BMC discovery](../operations/bmc-discovery.md) | [Inventory](../proposals/fleet-management/inventory.md), [bare-metal hardware](../proposals/fleet-management/bare-metal-hardware.md) |
| Offerings and access | Publish provider offerings to permitted projects without exposing inventory or reserving supply | [Provider offerings](../development/provider-offerings.md) | [Capacity publication](../proposals/fleet-management/capacity-publication.md) |
| Capacity | Register, commission and offer a server; reserve planned servers before delivery | [Capacity registration](../development/inventory-capacity-registration.md), [planned capacity](../enhancements/planned-capacity/README.md) | [Capacity supply](../enhancements/capacity-supply/README.md) |
| Machine allocation | Request hardware in a project through the shared allocator | [Device custody](../development/device-custody.md), [Machine lifecycle](../enhancements/machine-lifecycle/README.md) | [Allocation](../proposals/fleet-management/bare-metal-hardware.md) |
| Installation | Install an approved OS and retain the exact inputs | [HTTPS install](../operations/https-install.md), [OS images](../development/machine-images.md) | [OS configuration](../proposals/fleet-management/os-configuration.md) |
| Boot and burn-in | Network boot, DHCP reservations and burn-in commissioning | [Boot endpoint](../operations/boot-endpoint.md), [boot network](../operations/boot-network.md), [HTTPS burn-in](../operations/https-burnin.md) | [Boot delivery](../enhancements/boot-delivery/README.md) |
| Networking and power | Attach interfaces to customer networks; set power | [Network attachment](../operations/network-attachment.md), [Machine power](../development/device-custody.md#machine-power) | [Host network](../enhancements/host-network/README.md) |
| Hardware telemetry | Hardware metrics from server BMCs | [Hardware telemetry](../enhancements/hardware-telemetry/README.md) | |
| Managed clusters | Membership, logical node identity, replacement and bounded rollouts | Not built | [Cluster lifecycle](../proposals/fleet-management/cluster-lifecycle.md) |
| Platform node services | Place and update services on managed nodes | Not built | [Node services](../proposals/fleet-management/node-services.md) |

## Follow a user journey

- **Standalone machine consumer:** Read the
  [allocation and installation experience](../enhancements/machine-lifecycle/README.md#managing-allocated-machines),
  then the [API examples](../enhancements/machine-lifecycle/api-examples.md).
  Allocation-only and allocation-with-installation are separate handoffs;
  installation is not continuous guest OS management.
- **Owned infrastructure operator:** Follow the
  [owned bare-metal journey](../proposals/fleet-management/examples/owned-bare-metal/README.md)
  from planning and physical verification through customer release.
- **Managed platform operator:** Read the
  [rented-capacity adoption example](../proposals/fleet-management/examples/rented-capacity-adoption.md)
  alongside the cluster lifecycle contract. Adoption starts with observation,
  not reprovisioning or exposing occupied machines as available.

These examples illustrate proposed contracts. For an executable local scenario,
use the [standalone synthetic smoke guide](../operations/standalone-smoke.md); for broader
validation requirements, read the
[machine lifecycle acceptance tests](../enhancements/machine-lifecycle/acceptance-tests.md).
