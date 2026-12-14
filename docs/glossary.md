# Glossary

[Documentation overview](README.md) · [API boundaries](architecture/README.md#api-boundaries)

Terms are listed in the order they meet a server: hardware, supply, customer
request, operation, then places. Kinds in `fleet.datumapis.com` live in a
provider project. Kinds in `metal.datumapis.com` live in the project that owns
them, as noted.

## Hardware and inventory

**Device.** One physical server, identified by its serial number or system
UUID. Operators write it in the provider project. Its identity and its
DeviceClaim reference never change. BMC discovery writes its status.

**DeviceClaim.** An approved plan for one rack slot. A MachineCapacity is named
for its DeviceClaim, so a slot has one capacity whether or not a server has
arrived. A Device names the claim it fills.

**Site.** An inventory kind that groups Facilities under one operational
placement. It is observational and unrelated to a cell or a site process. The
[cluster lifecycle proposal](proposals/fleet-management/cluster-lifecycle.md#site-and-cluster-resources)
uses `Site` for a different, unimplemented placement policy. See
[Sites and Facilities](development/site-facility-relationship.md).

**Location.** A Milo platform resource that names a geography, such as a
region. A Machine requests one in `spec.locationRef`, and the allocator
chooses capacity whose `locationRef` has the same name. It does not check the
Location's readiness or a Fleet `ServiceAvailability`.

## Supply

**MachineCapacity.** The provider's offer of one Device to be allocated. It is
namespaced in the provider project and named for its DeviceClaim. Its
`Available` condition comes from commissioning evidence, not from a person.

**MachineOffering.** A provider's product: the profiles it supports and the
capacity that fulfills it. It lives in `provider.metal.datumapis.com`.

**MachineClass.** The consumer's one-hop view of an offering, created by the
publisher in a consumer project. A MachineClass is not a product definition.
The offering owns the definition; the class shows an offering to a project that
may use it.

**Assignment.** A `MachineOfferingAssignment`: the grant that lets a project
acquire an offering. A reservation on capacity also grants a reserved-only
offering to its project. Publication shows an offering and does not by itself
grant it.

**Offering vs. publication.** Offering is the provider's definition.
Publication is the act of creating or updating the consumer's MachineClass and
profiles from it.

**Commissioning.** The staff-run work that verifies and prepares a Device
before it is offered. A `DeviceCommissioning` runs under a
`DeviceCommissioningPlan` and, on a pass, sets the capacity `Prepared`,
`Healthy` and `Available`. Burn-in is one plan content type.

**Cleaning policy.** A `CleaningPolicy` states how a drive is wiped and what
assurance the wipe must reach. Capacity registration and the capacity
projector read it. The allocator pins a copy in the MachineAllocation, and
release reads that pin.

## Customer request

**Machine.** The customer's durable handle in a consumer project. It names a
class, a profile and a Location and may name interfaces and a power state.
Customer authority comes from its creator.

**MachineProfile.** Exact hardware requirements: cores and memory, with
immutable content.

**MachineAllocation.** The protected, immutable record that binds one Machine
to one Device. It lives in the provider project and is named from the consumer
project and Machine UIDs. `Released` is terminal.

**Installation.** One OS installation or reinstall request for a Machine. A
reinstall names its predecessor. It is immutable.

**MachineImage.** A provider-published, digest-pinned OS image release.

## Operations and custody

**DeviceCustody.** One record per Device that says who holds it (`None`,
`Allocation`, `Release`, `Service` or `Retired`) and which operation runs on it.
The custody coordinator is its only writer.

**Operation.** A request for one physical action on a Device:
`DevicePowerOperation`, `DeviceInstallation`, `DeviceWipe`, `DeviceDiskWipe` or
`DeviceCommissioning`. Its spec is immutable and its phase only moves forward.

**Custody fence.** An integer in custody that only rises. A site worker refuses
work under an older fence, so an old worker cannot act after a newer
operation is admitted.

**Boot window.** A `BootWindow`: one open install or burn-in window of the
HTTPS boot endpoint, with the digest of its secrets. It lives in the cluster
the endpoint runs in.

## Planes and places

**Plane.** A control plane Fleet runs against. The **Milo root** serves
project APIs and holds the customer and provider records. The **management
plane** runs the manager, the custody coordinator and the registration server.
A **cell** runs one location's site work.

**Hub.** The Karmada federation API that carries work between the management
plane and cells.

**Handoff.** A `MachineAllocationHandoff` in `coordination.fleet.datumapis.com`:
one admitted operation for one cell. Management writes its intent on the hub,
Karmada delivers it, the cell writes local results and Karmada reflects them
back for management to validate.

**Cell and site.** A cell is a location's Kubernetes cluster. A site is the
process that runs workers for the Devices it serves, usually one in each cell.
The simulator, local VM and Redfish sites are site processes. The inventory
`Site` kind is something else; see above.

**Boot endpoint.** The HTTPS service that serves a loader, installer and
burn-in image to a server's firmware during an open window.
