# Enhancements

[Documentation overview](../README.md) · [Implementation status](../development/README.md)

Each folder holds one design: its motivation, contract, alternatives and
implementation history. A design describes intent. Where it disagrees with the
code, the code and the implemented contract win. The last column links the
contract or runbook that describes what is built.

States: **Implemented**, **Partial** (some of the design is built), **Proposed**
(nothing built). Verification is in the [status page](../development/README.md#subsystem-status).

| Enhancement | Summary | State | Implemented contract or runbook |
| --- | --- | --- | --- |
| [Machine lifecycle](machine-lifecycle/README.md) | `Machine`, `MachineCapacity`, `MachineAllocation` and `Installation` across consumer and provider projects | Partial: the allocation and installation APIs are built; managed clusters and unknown-outcome tracking are not | [Device custody](../development/device-custody.md), [the manager](../development/manager.md) |
| [Device operations](device-operations/README.md) | One custody record per Device and one envelope for every physical action | Implemented | [Device custody](../development/device-custody.md) |
| [Machine images](machine-images/README.md) | A digest-pinned image catalog and sealed bootstrap data | Partial: the catalog, publication and sealed store are built; no image-use check runs | [Machine images](../development/machine-images.md) |
| [Boot delivery](boot-delivery/README.md) | Network boot and virtual media behind one install contract | Partial: network boot and the installation's method check are built; virtual media installs are a lab prototype; method qualification by commissioning, machine class method lists and virtual media wipes are not built | [Boot endpoint](../operations/boot-endpoint.md), [HTTPS install contract](../development/https-install-contract.md) |
| [Boot network](boot-network/README.md) | DHCP reservations that exist only while a boot is admitted | Implemented, not exercised at a site | [Boot network](../operations/boot-network.md) |
| [PXE installation](pxe-installation/README.md) | Managed images and bounded delegation to a customer's PXE | Partial: the managed-image install runs over HTTPS boot; delegated PXE is not built | [HTTPS install](../operations/https-install.md) |
| [cloud-init configuration](install-cloud-init/README.md) | Customer cloud-init user-data for an installation | Partial: Secret admission, delivery and installer write-back are built; the result report is not | [HTTPS install contract](../development/https-install-contract.md#fields-for-cloud-init-configuration) |
| [Talos installs](install-talos/README.md) | Putting Talos on a server through the HTTPS install | Implemented, run on a lab server | [HTTPS install](../operations/https-install.md), [the enhancement](install-talos/README.md) |
| [Host network](host-network/README.md) | Bonds and VLANs described on a Device and applied at install | Proposed | None |
| [Capacity supply](capacity-supply/README.md) | A provider's view of supply, and offer, withdraw and hold actions | Partial: the capacity projector sets `Prepared`, `Healthy` and `Available`; the supply view and actions are not built | [Capacity registration](../development/inventory-capacity-registration.md) |
| [Planned capacity](planned-capacity/README.md) | Reserve a rack slot for a project before the server arrives | Implemented | [Planned capacity](planned-capacity/README.md#implementation-history), [Capacity registration](../development/inventory-capacity-registration.md) |
| [Hardware telemetry](hardware-telemetry/README.md) | Operator and tenant hardware metrics from server BMCs | Partial: the manager's reconciler, the exporter overlay and disabled packaging are built; delivery is not verified live | [Telemetry packaging](../../config/hardware-telemetry/README.md) |
| [Bare Metal CLI](metal-cli/README.md) | `datumctl metal` for discovery, machines and recovery | Proposed | None |

Broader proposals are in [docs/proposals](../proposals/fleet-management/README.md).
