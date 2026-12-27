# Planning and registering physical devices

For reported locations and authorized, concurrency-safe location record corrections, see
[Device-reported placement](../development/device-reported-placement.md).

[Operations guide](README.md) · [Architecture](../architecture/README.md) ·
[Implementation status](../development/README.md)

Before Fleet can enroll or offer real hardware, operators need to record two
things: where a server is meant to go, and which physical server is actually
there. Recording either must not provision the server, publish capacity, or
take ownership of it.

This package implements a minimal subset of the
[inventory lifecycle and trust proposal (#63)](https://github.com/datum-cloud/fleet/pull/63).
It has eleven kinds in `fleet.datumapis.com/v1alpha1`, including the
observational operational `Site` kind; the
[API boundaries](../architecture/README.md#api-boundaries) table lists them. See the implemented
[Site–Facility relationship](../development/site-facility-relationship.md) for
stable membership references, provider premises identifiers and rollout gates.
The primary workflow is **manual entry, operator review, and explicit record
ownership**. Authorized direct API creation is supported for new records;
GitOps-owned records require a reviewed ownership transition before edits
by another writer. Fleet does not read or reconcile any external inventory
source. A separate writer may copy records in from another system; it writes
ordinary records through the same API and validation, and keeps any record of
where facts came from on its own labels and annotations.

| Kind | What it is | Writer |
| --- | --- | --- |
| `DeviceClaim` | An observational installation plan: the hardware model it expects, as a `DeviceType` in the hardware catalog, an optional expected serial, typed placement and Cable references. | Installation planner, through the record's explicitly assigned writer |
| `Device` | One actual asset, bound to exactly one DeviceClaim when detected hardware is registered. It carries the serial and SMBIOS system UUID, or an explicit marker that neither is on record, the model, an optional BMC endpoint, and interfaces. | The registrar (an operator, for now) |
| `Facility` / `Rack` | Explicit premises and rack definitions; membership is not free-capacity evidence. | Inventory operator through the environment's existing writer |
| `Cable` / `PowerFeed` | Typed termination/lane topology and physical supply dependencies. | Inventory operator through the environment's existing writer |

## Status

| Aspect | State |
| --- | --- |
| CRDs and Go types | Implemented in `config/components/inventory` and `internal/api/inventory/v1alpha1`. |
| Home | Milo. `config/milo` registers eleven CRDs, eleven ProtectedResources and six IAM roles (viewer, editor, manager, importer, discoverer and host reporter). Management and synthetic-staging overlays install none of them. |
| Staff portal | Nine-kind hardware directory (every inventory kind except PowerPanel and DeviceHostReport) in the Bare Metal provider plugin (`ui/provider`), with permission-aware browsing and limited authorized Facility/Rack creation and portal-owned name edits. See [implementation scope](../development/staff-inventory-ui.md). |
| Tests | Unit tests run API-server schema, list-type and CEL validation offline for the inventory kinds, including pruning of retired fields. IAM tests check ProtectedResource and role shape and that no metal role grants inventory access. Plugin tests cover browse/detail, partial placement, reconciliation, restricted, pagination and empty states. |
| Controllers | [BMC discovery](bmc-discovery.md) writes Device `status` only, from read-only Redfish reads. The optional [UUID completer](../development/imported-device-uuid.md#complete-automatically), off by default, adds a missing `spec.identity.systemUUID` once. Nothing else reconciles inventory: staff browsing is read-only, and no reconciler accepts plans, synchronizes external inventory, or publishes eligibility. Flux applies only operator-reviewed Git records. |
| Hardware qualification | None. Spec holds operator-entered facts. Device status holds what a BMC reported, compared with spec; BMC discovery is not qualified on vendor hardware. |

## Host hardware reports

A BMC often lists a server's network ports with a MAC address and link state
and nothing else. A `DeviceHostReport` holds what the server's own operating
system sees: for each physical port, the card's model, PCI address, PCI vendor
and device ID, driver, firmware version, speed and link. It names its source,
`RunningOS` or `BootImage`, and when the host was read.

- **One per Device.** The report has the Device's name and UID. A new reading
  replaces the old one, and an older reading cannot replace a newer one.
- **The writer's clock.** `observedAt` comes from the writer, never from the
  server. A time in the future blocks every later report until that time passes
  or someone deletes the report.
- **A recreated Device.** A report stays with one Device UID. When a Device was
  deleted and created again under the same name, the writer deletes the old
  report before it creates the new one.
- **Separate from Device status.** Fleet trusts Device status to prove which
  server it has, so only BMC discovery writes it. A host report has its own
  role, and a BMC read never changes it.
- **Evidence, not proof.** The report carries the SMBIOS UUID the host read.
  A reader compares that with the Device's UUID before it treats the report as
  that server's. Nothing uses a report to admit an operation.
- **Absent means unknown.** A value the host did not report is left out. A
  report without `networkPorts` did not read them.

The staff portal shows a server's reported ports under its BMC-observed host
NICs. It hides the ports of a report whose UUID is not the recorded one.
Nothing writes these reports yet.

## What registration does and does not do

Creating a Device is the explicit, manual binding step. It records that the
registrar saw this hardware at this planned installation. It does not:

- authorize power, boot, wipe, BMC credential, or network changes;
- create, change, or enable any `MachineCapacity`, or make anything
  allocatable; or
- verify identity, placement, cabling, or power.

Detection is manual too. The registrar records what the BMC (for example
Redfish) and the rack showed them. MachineCapacity is unchanged by this
package. Its `spec.deviceRef` already names a Device by name, and the
allocator forms the asset key
`<capacity namespace>/fleet.datumapis.com/Device/<name>`. Devices live in the
provider project next to its MachineCapacities, so a `deviceRef` in the same
namespace resolves by name. Nothing checks that reference yet.

## Where the records live

Milo is the single home. All ten kinds are namespaced objects in the
**provider project's** control plane, in the same namespace as the
MachineCapacities they will back. No copy exists on the Fleet management
cluster, and no controller syncs them anywhere.

All eleven CRDs carry `discovery.miloapis.com/parent-contexts: Project`, so every
project control plane serves the kinds. Access is what keeps consumers out:

| Role | Grants |
| --- | --- |
| `fleet.datumapis.com-inventory-viewer` | `get`, `list`, `watch` on all eleven inventory kinds |
| `fleet.datumapis.com-inventory-editor` | The viewer role plus `create`, `update`, `patch`, `delete` on every kind except DeviceHostReport |
| `fleet.datumapis.com-inventory-manager` | The viewer role plus `create`, `update`, `patch`; no deletion or status writes |
| `fleet.datumapis.com-inventory-importer` | The viewer role plus `create` and `patch`, for server-side apply; no `update`, deletion or status writes |
| `fleet.datumapis.com-inventory-discoverer` | `get`, `list`, `watch` on Devices and Device status writes only; no spec write and no other kind. For [BMC discovery](bmc-discovery.md). |
| `fleet.datumapis.com-inventory-host-reporter` | `get`, `list`, `watch` on Devices, and every verb on DeviceHostReports; no Device write. For [host hardware reports](#host-hardware-reports). |

No `metal.datumapis.com` role includes or inherits any inventory role. The consumer,
claimant, and viewer roles that reach customer projects therefore grant no
inventory access, and the provider role does not either. Bind the inventory
roles explicitly, scoped to the provider project. Only the discoverer role
grants status writes, and only for Devices; every other kind's status has no
writer.

The manager is a separate least-privilege role for explicitly authorized inventory
staff; it does not change the existing editor or give staff viewers write access.
It grants only the ten operator-written inventory kinds, never hardware operations, allocation,
installation, Metal, networking, billing, or IAM administration. Fleet owns this
role and its tests; environment-specific groups and project bindings belong in
the infrastructure repository. The role ships through `config/milo`; shipping a
role does not bind it or add members in any environment.

The importer is the role for an external importer's identity. It can read
every physical kind, to detect existing records and identity collisions, and
write records with server-side apply, which needs `create` and `patch`. It
cannot delete any record, replace one with `update`, or write status.

The API server can't restrict `patch` to server-side apply, so the role alone
does not stop an importer from changing records another writer owns. Importers
must apply under their own field manager, never force ownership, and leave
records they did not create alone. That way the managed fields show which
writer owns each field. Which kinds an importer writes is the importer's
decision; Fleet does not encode any source system in the role. Binding it,
scoped to the provider project, is the explicit opt-in for that identity to
write.

An importer may pin the Device, Cable and PowerFeed schemas it was reviewed
against and write nothing while Fleet serves others. A pull request that moves
one of them gets a warning from `hack/notice-importer-schema.sh`, which never
blocks it. Release an importer that has reviewed the new schema, then pin it
with the Fleet build that serves it.

A Project resource selector is project-wide, not a namespace filter. These
ProtectedResources have Project parents, and a binding's `metadata.namespace`
locates the IAM object, not the inventory it authorizes. Choosing `default` in a
portal request is a convention, not isolation from other namespaces in that
project. Require a separately supported and tested authorization boundary before
promising namespace-only access.

The manager contract is validated offline with
`go test ./internal/api/inventory/v1alpha1`. That checks manifests, not deployed
authorization. Before adding named members, an environment owner must validate
the deployed role and binding, and explicitly decide record-writer ownership.
IAM capability does not transfer ownership away from Flux or permit two writers
for the same records. Existing GitOps-owned records remain GitOps-owned until a
separate reviewed transition; this role does not perform that transition.

The ProtectedResources use `serviceRef: fleet.datumapis.com`. The authorization
provider looks resources up by `{apiGroup}/{plural}`, so the service name must
equal the API group. No `fleet.datumapis.com` Service or ServiceConfiguration
is registered; the kinds are provider-internal, not a catalog offering.

Staff see the records in the staff portal's Bare Metal plugin, under
**Inventory**. The plugin reads through the portal's Milo proxy with the staff
member's own token, so a staff member needs `fleet.datumapis.com-inventory-viewer`
in the provider project. The plugin never writes.

## Writers and validation

| Rule | Kind | Why |
| --- | --- | --- |
| Records carry no attribution fields | All | Resource audit logs record who changed a record and `metadata.creationTimestamp` records when it was created. A writer that needs to remember where facts came from uses its own labels and annotations. |
| `claimRef` is required and immutable | Device | A Device binds to exactly one claim, and moving hardware to another installation is not an edit. |
| `identity` is immutable, including adding missing fields; requires a serial or system UUID, or `unidentified: true` with a reason and neither | Device | Neither proves chassis identity. Hardware handover is not automated. See [Devices without hardware identity](#devices-without-hardware-identity). |
| An unidentified Device cannot record a `bmc` endpoint | Device | Equipment that cannot be matched to a chassis must not be enrolled as machine capacity. |
| `deviceTypeRef` is required and names a `DeviceType` in the same namespace | DeviceClaim | The plan names its model from the hardware catalog. The model's class says what the slot is for; see [Device class and function](#device-class-and-function). |
| `expectedSerial` is optional | DeviceClaim | It is usually unknown at plan time. |
| `lifecycle` is required and is `Installation` | DeviceClaim | Every claim describes one installation. |
| `placement.scope` is required and names exactly its reference: `Facility` takes `facilityRef`; `RackMembership`, `RackUnits` and `ZeroU` take `rackRef`. Only `RackUnits` takes `position` and `height`, and it requires them and `face`. `ZeroU` may take `face` and `side` (`left` or `right`), and `side` needs `face`. No other scope takes `face` or `side` | DeviceClaim | Partial placement cannot assert rack units, and a side means nothing without the face it is seen from. |
| `reportedPlacement.side` (`left` or `right`) reports zero-U equipment; it needs `rackRef` and `face` and excludes `position`, `height` and `fullDepth` | Device | A zero-U report names a side strip, not rack units. |
| `placement` is immutable | DeviceClaim | Moving an installation is a new claim, not an edit. |
| Interface names are unique; MACs are lowercase and colon-separated, appear at most once per Device, and are either mapped to an interface or listed in `unmappedMACAddresses`, not both | Both | Malformed or ambiguous facts are rejected. |
| The system UUID is in lowercase canonical form | Device | One spelling per identity. |
| `bmc.endpoint` is `https://IPv4:port`, with no credentials, path, query, or fragment | Device | Every inventory viewer can read it, so nothing secret can live in it. BMC discovery contacts only this form, so a hostname, an IPv6 address or a missing port is refused here rather than accepted and never discovered. A record stored before this rule keeps its endpoint through other edits; changing the endpoint must meet the rule. |
| `lifecycle` is `Active` (default), `Decommissioning` or `Retired`; `Active` and `Decommissioning` move between each other, only `Decommissioning` moves to `Retired`, and `Retired` is terminal | Device | Retirement is deliberate and one-way. Only an Active Device can be registered as capacity. See [Device lifecycle](../development/inventory-capacity-registration.md#device-lifecycle). |
| `status` is a separate subresource | All | Device status holds BMC discovery's observations and conditions; see [BMC discovery](bmc-discovery.md#status). Observed identity there is evidence; `spec.identity` stays authoritative. Every other kind's status declares no fields and has no writer. |

The CRDs cannot check that `claimRef` names an existing DeviceClaim, because
CEL cannot read other objects. Until a registrar enforces it, the operator
creates the claim first.

A DeviceClaim's model is checked across objects by the registration webhook,
which `config/milo` installs. A create, or an update that changes
`deviceTypeRef`, is refused unless:

- the DeviceType exists in the claim's namespace and is not being deleted; and
- for `RackUnits` placement, `height` equals the model's
  `modelShape.heightUnits`, when the model records one. A zero-U model cannot
  take rack units; and
- for `ZeroU` placement, the model records a height of 0, or no height.

Other claim updates do not reach the webhook, except on a claim stored without
a `deviceTypeRef`: every update to it does. While the registration service is
down, that claim's finalizers cannot be removed. Delete and re-import such
claims rather than editing them. Deleting a DeviceType does not
check the claims that name it. Roots without the registration webhook, such as
`config/standalone` and `config/milo-synthetic`, do not run these checks; the
staff portal offers only catalog models when it creates a claim. Record the
Manufacturer and DeviceType before the claim.

## Devices without hardware identity

Some equipment has no serial or system UUID on record: passive gear such as
patch panels and cable managers, and active gear such as PDUs, switches,
routers or console servers whose serial was never recorded or does not exist.
Cables reference Devices, so this equipment still needs a Device record.
Record it with an explicit marker instead of inventing a serial:

```yaml
spec:
  claimRef:
    name: rack-01-u40
  identity:
    manufacturer: Example Vendor
    model: Example 24-port panel
    unidentified: true
    unidentifiedReason: passive patch panel; no serial on the chassis
```

The rules:

- `identity.unidentified` may only be `true`. Omit it for a Device with a
  serial or system UUID; there is no `false` spelling.
- `identity.unidentifiedReason` is required with the marker and allowed only
  with it: 1 to 1024 characters, not all whitespace. Say why no identity is
  recorded, not where the record came from.
- A marked Device carries no `serial` and no `systemUUID`. Every Device has
  exactly one of the two forms.
- The marker is part of `identity` and is immutable. If a serial is found or
  recorded later, create a new Device with that identity against the same
  claim, as for a hardware swap. Cables that name the old Device keep naming
  it until they are updated.
- A marked Device cannot record `bmc`.

Use the marker only when no serial or system UUID is known. Do not use it to
skip reading a serial that the equipment reports, and do not put an asset tag
or provider host ID in `serial` to avoid it.

**What it prevents.** A Device without hardware identity cannot back a
MachineCapacity. Nothing can match it to a chassis, so enrollment, wiping and
allocation could reach the wrong machine. Three things enforce this today:

- Admission rejects a `bmc` endpoint on a marked Device, so it has no
  management endpoint to enroll through.
- `CapacityBackingError` in `internal/api/inventory/v1alpha1` is the
  resolution contract for `MachineCapacity.spec.deviceRef`. It returns
  `ErrUnidentifiedDevice` for a marked Device and `ErrDeviceIdentityMissing`
  for one with no identity at all. Any resolver of `deviceRef` must call it
  and treat a non-nil result as ineligible.

- The capacity projector and the allocator, the readers of `deviceRef`, both
  call it. Capacity behind such a Device is never `Prepared`, so it is never
  offered or allocated.

Admission cannot check the reference, because MachineCapacity is a separate
API group and CEL cannot read other objects, so such capacity can still be
created. It stays ineligible; do not create it.

A marked Device still binds to a DeviceClaim through `claimRef`. Do not bind it
to a claim whose `expectedSerial` is set; that claim expects identified
hardware. Admission cannot check this across objects.

Use `unmappedMACAddresses` for MACs detected on the asset that cannot yet be
attributed to a named port. Do not guess a mapping; #63 requires an
authenticated, complete NIC mapping before any network path depends on it.

## Manually record a small installation

1. Choose the provider project and namespace, and inspect existing records and
   their writers. A record applied by GitOps keeps that writer; do not run a
   competing apply against it. Other inventory is direct API/operator-managed.
   Establish the authorized writer per record before making changes.
2. Enter the Facility and Rack facts you actually know. Leave unknown
   dimensions absent. Rack
   membership is not a reserved footprint or evidence of available space.
3. For each installation, record its hardware model as a Manufacturer and
   DeviceType if the catalog lacks it, giving the model its class. Then set
   `DeviceClaim.spec.lifecycle: Installation`, `deviceTypeRef` and typed
   placement. Use `Facility` when only the premises are known,
   `RackMembership` when the rack is known, explicitly reviewed `RackUnits`
   with position, height and face, or `ZeroU` for equipment such as a
   vertical PDU that takes no rack units, with its face and side when known.
   Never guess a rack position or side. Use a new record
   only for a genuinely new installation, not to evade an existing immutable binding.
4. Register an actual Device against that claim only when its identity is known.
   A manual Device requires a real serial or system UUID. If neither exists or
   was recorded, use the explicit
   [no-hardware-identity marker](#devices-without-hardware-identity); otherwise
   keep the plan and defer registration. Provider host IDs and asset tags are
   not serials. Set the Device's `deviceTypeRef` to the claim's model; a
   planned server is attached only to a Device of the model its claim names.
   Use typed `components` and `topologyAuthority: Cable`; put expected
   connections in Cable records, the only topology authority.
   Add PowerFeed facts without inferring usable power or independent redundancy.
5. Review every reference in the same namespace, component type and position,
   cable endpoint, and potential duplicate against existing records. API validation
   cannot enforce cross-object existence or exclusive endpoints. Preserve existing
   names, Device identities, claim bindings and MachineCapacity references.
6. Review the intended record changes with another operator. They must contain
   no status, capacity publication, hardware action, deletion or implicit
   ownership transfer. Submit individually approved new records through the
   authorized API/operator workflow; use the established Flux source for records
   still owned by Flux. Compare acknowledged writes with read-only API and staff
   views. An interrupted or uncertain request is unknown, not failed or ready;
   inspect the record before retrying. Portal forms expose only the subset
   documented in the [staff UI scope](../development/staff-inventory-ui.md).

The [complete synthetic eight-record example](../../hack/testdata/physical/manual.yaml)
shows this workflow without external sources or credentials. It includes a
catalog model with its class, a partial rack
placement, typed network and power components, and one Cable from a PowerFeed to
the Device. It is a test fixture, not an automatically installed overlay. Copy
its shape into private configuration and replace synthetic facts only after
review. No physical status is asserted.

Validate the synthetic example locally:

```sh
go test ./internal/api/inventory/v1alpha1 -run TestManualInventoryRecordsPassAdmission -v
```

The same offline check accepts a private multi-document YAML file of existing
records. It validates creation and unchanged updates against the proposed schemas;
it does not read a cluster, check cross-object relationships, or write records.
Keep the file outside Git. Diagnostics report only kind, ordinal and error count.

```sh
go test ./internal/api/inventory/v1alpha1 -run TestManualInventoryRecordsPassAdmission \
  -count=1 -v -args -inventory-records /private/tmp/reviewed-inventory.yaml
```

## Rack faces, depth and component faces

Three fields together describe where equipment sits in a rack and which way it
points. None is measured or verified; each is a record.

**Mounted rack face.** `face` (`front` or `rear`) on
`Device.spec.reportedPlacement` and on `DeviceClaim.spec.placement` is the rack
face that the chassis front points toward. This is the meaning NetBox gives its
`face` field. It also fixes the rails:

| Depth | Mounted face | Rails and occupancy |
| --- | --- | --- |
| Half depth | `front` | Front rails. Occupies its units on the front face only. |
| Half depth | `rear` | Rear rails. Occupies its units on the rear face only. |
| Full depth | either | Both rails. Occupies its units on both faces. `face` says which way the chassis points. |

A switch mounted reversed, with its ports toward the rack rear, has
`face: rear` when its DeviceType puts the ports on the chassis front. A
half-depth device mounted on one face's rails but pointing into the rack is
not representable. That mount is rare, and adding a second field for it would
make every other record ambiguous until both fields were set.

**Zero-U side strips.** Zero-U equipment, such as a vertical PDU, hangs in
a side channel and takes no rack units. A `ZeroU` claim, or a placement report
with a `side`, records it. `face` is then the rack face whose side channel
holds it, and `side` is `left` or `right` as seen from that face, so the rear
left strip is on the right as seen from the front. This face does not say
which way the chassis points, so it gives no component a rack face.

The elevation draws zero-U equipment as a thin full-height strip on its side
of its face. Equipment with no recorded side or face waits in a
"zero-U, side not recorded" tray under the rack; no side is ever assumed.
Equipment counts as zero-U in three cases:

- It has a `ZeroU` claim or a reported side, and nothing records a height
  above zero for it.
- Its report names the rack, and perhaps a face, with no side or units, and
  either the Device records a height of 0, or it fills a `ZeroU` claim and
  nothing records a height above zero.
- It is placed in a rack with no position or height, and its model and every
  registered Device record a height of 0.

Anything else with no position is flagged as missing one.

**Depth.** Depth uses the existing optional `modelShape.fullDepth` boolean on
both Device and DeviceType. It has no default on either kind: unset means
unknown. A Device value overrides its DeviceType. Readers resolve a Device's
depth in this order:

1. `Device.spec.reportedPlacement.fullDepth`, the depth reported for this
   installation;
2. `Device.spec.modelShape.fullDepth`;
3. the DeviceType's `modelShape.fullDepth`, read through `deviceTypeRef`;
4. otherwise unknown. This includes a Device with no DeviceType, and a
   DeviceType or Manufacturer that is missing or unreadable.

Unknown depth counts as full depth only when computing occupancy and
conflicts, so it never makes the far face look clear, and it is labelled
"Depth unknown" wherever it is shown. A default would hide that and make
conflict checks overconfident. NetBox's `is_full_depth` defaults to true; an
importer, of which none exists today, should copy an explicit NetBox value
directly but should not write a value NetBox only defaulted. A claim-derived
fallback uses the depth of its registered Devices only when all of them
agree.

**Component faces.** A `DeviceType.spec.componentTemplates[]` entry may set
`face` to `Front` or `Rear`. This face is relative to the chassis, never to the
rack, and unset means unknown. A Device component inherits the face of the
template whose `id` equals the component `id`; the Device has no face field of
its own and no override. A component's rack face is derived:

| Chassis face | Mounted `front` | Mounted `rear` |
| --- | --- | --- |
| `Front` | rack front | rack rear |
| `Rear` | rack rear | rack front |

If either face is unknown, the rack face is unknown.

**Faceplate layout.** A DeviceType may also record where each template sits on
its face, as cells of named port banks (`spec.faceplate.banks[]` and
`componentTemplates[].layout`), plus an optional `modelShape.width`. Layout
needs the template's `face`, is catalog data only, and has no Device override.
See [faceplate layout](../development/hardware-catalog.md#faceplate-layout-implemented).

**Conflicts.** Two placements whose units overlap on the same rack face are
shown as "records disagree", and so are two zero-U placements on the same
side strip. Two half-depth devices on opposite faces of the
same units do not disagree. Admission never blocks an overlap, because
placement is reported and not verified. A Cable whose two ends land on
opposite rack faces gets a soft "Check" note in the connection view, never an
error: a pass-through panel or a reversed peer can make that correct.

## Cable ends

Implemented. A Cable lane end names one Device component or PowerFeed
termination, a `position` on it, and optionally a `breakoutLane` from 1 to 8.
The breakout lane says which strand of a breakout cable lands on the
position. It describes the cable, not the port's configuration, so it stays
correct when the port is reconfigured. Absent means the cable occupies the
whole position. Eight is the most electrical lanes any current pluggable
cage carries.

Two ends occupy the same termination when they name the same owner,
component and position, unless both name different breakout lanes. A
whole-position end and a lane end on that position conflict. Within one
Cable, admission rejects two lanes on the same termination and a lane whose
two ends are the same termination. Across Cables, admission cannot enforce
it; staff views show the overlap as "records disagree" by the same rule.

Network attachment needs a recorded switch interface. A server interface
cabled to a breakout lane is reported as attachment unknown, because which
switch interface carries a lane is the switch's configuration.

## Device class and function

Two fields record what rack equipment is, with the same four values:

| Value | For |
| --- | --- |
| `server` | A host Fleet can qualify and sell, with or without a BMC recorded yet |
| `network` | Switches, routers, firewalls and console servers |
| `power` | PDUs and other power distribution |
| `passive` | Unpowered rack equipment: patch panels, cable managers, blanking panels |

- `DeviceType.spec.class` is what kind of hardware a model is. It is the
  default for every Device of that model.
- `Device.spec.function` is what one box is deployed as. **Unset means the
  device is deployed as its DeviceType's class.** Set it only when this box is
  used differently from its model, such as an appliance model deployed as a
  router in one rack and a compute host in the next.

A Device's **effective function** is its `spec.function` when set, else its
DeviceType's class, else none. In Go, `FunctionOf(device, deviceType)` in
`internal/api/inventory/v1alpha1` returns it, and gives no class when the
DeviceType passed is not the one the Device names. Every consumer that asks
what a box does reads the effective function, never the class alone: the
capacity registration picker, the Servers list's "is this a server" test, and
facility card counts of PDUs and switches.

A Device with no function whose DeviceType has no class, or that names no
DeviceType, has **no function**. It is not a server, whatever else it records,
such as a BMC endpoint. `IsServer(device, deviceType)` is the test the
registration picker must use, and it excludes such a Device, so an
unclassified deployment is never offered as capacity. Give the model a class,
or the box a function, to make it offerable.

The staff portal's Servers pages keep a fallback until every model is
classified: a Device with no function whose model has no class is listed as a
server when it records a BMC endpoint or a MachineCapacity names it. A model
classed as anything but server is never listed. The fallback does not make a
Device offerable. A Device listed for its BMC endpoint alone gets no
`ServerStatus`, so its health reads Unknown.

Both fields are optional and mutable. Unset means nobody has said; a writer
that cannot tell leaves them unset rather than guessing. Admission rejects any
other value. Both are a default printer column and a field selector:

```sh
kubectl get devicetypes -n <inventory-namespace> --field-selector spec.class=power
kubectl get devices -n <inventory-namespace> --field-selector spec.function=network
kubectl get devices -n <inventory-namespace> --field-selector spec.function=   # follows its class
```

A field selector reads one stored field, so it cannot return the effective
function: a Device with no `spec.function` lists as empty even when its class
says what it is. To list every Device whose effective function is power, list
the Devices with `spec.function=power`, then the Devices with no function whose
`spec.deviceTypeRef.name` names a DeviceType with `spec.class=power`.

The staff Servers page lists a planned slot that has no Device only when the
slot's DeviceType has class `server`. A slot for a passive, network, power or
unclassified model is never listed there. A Device is listed when a sale
record names it or its effective function is `server`.

The fields are typed rather than labels so admission can check them and field
selectors can use them. Field selectors need CRD selectable fields, which are
generally available from Kubernetes 1.32. Milo's API server is 1.37, and the
tests run envtest 1.37. The staff Register picker does not offer a Device
whose effective function is network, power or passive; an unset one is still
offered. The registration service does not read either field yet: a capacity
still needs the identity and BMC checks in
[capacity registration](../development/inventory-capacity-registration.md).

`DeviceType.spec.hardware` is separate from the class: an optional summary
staff declare (a family name, CPU sockets, GPU count and model) so a model
reads as a kind of hardware before discovery runs. It is for display only.
Allocation, matching and registration never read it; see the
[hardware catalog](../development/hardware-catalog.md#implemented-contracts).

## Servers that already run a workload

Mark a server that runs something Fleet did not install, such as a node of a
running cluster, before anyone gets staff access to it. While the mark reads
`Running`, Fleet refuses staff requests to install, wipe, qualify or power the
server, and gives it to no customer except by adoption. The mark does not
protect a server that a customer already holds: that customer's work, and the
wipe when it is released, still run. The rules are in [External
workloads](../development/device-custody.md#external-workloads).

The CRDs and the manager must both have this release first. A manager from
before it ignores the mark, and an API server with the older Device schema
drops it with only a warning.

1. Set the mark. It changes nothing on the server. If the Device already has
   a mark that ended, use its `revision` plus one.

   ```sh
   kubectl patch device "<name>" -n <inventory-namespace> --type merge -p \
     '{"spec":{"externalWorkload":{"state":"Running","revision":1,"reason":"Node of a running cluster"}}}'
   ```

2. Check that the mark was stored. This prints `Running`.

   ```sh
   kubectl get device "<name>" -n <inventory-namespace> -o jsonpath='{.spec.externalWorkload.state}'
   ```

3. Check that nobody holds the server and that no operation was admitted
   before the mark. This prints `None` and nothing else. If it prints anything
   more, or another holder, the server is not protected.

   ```sh
   kubectl get devicecustody "<name>" -n <inventory-namespace> -o jsonpath='{.spec.holder.type} {.spec.activeOperation.name}'
   ```

4. After the server has left its cluster, clear the mark. Raise `revision` by
   one and give a new reason. Fleet refuses to remove the field.

   ```sh
   kubectl patch device "<name>" -n <inventory-namespace> --type merge -p \
     '{"spec":{"externalWorkload":{"state":"Ended","revision":2,"reason":"Drained and removed from the cluster","reference":null}}}'
   ```

A change to the Device makes BMC discovery read the server again. Staff
operations wait for that read after the mark is cleared.

If two Devices record the same server, a mark on either one makes Fleet refuse
the work on both. The staff portal shows the mark only on the Device that
carries it, so it can still offer an action on the other one that Fleet then
refuses.

A Device that is deleted and created again starts without the mark. Set it
again first. Before you roll Fleet back past this release, save the marks: the
older Device schema drops them at the next write. After you roll
forward, set every mark again with `revision` 1.

```sh
kubectl get devices -n <inventory-namespace> -o json | jq '[.items[] | select(.spec.externalWorkload) | {name: .metadata.name, externalWorkload: .spec.externalWorkload}]'
```

## Replacing hardware

To replace the hardware, create a new Device with its own name and identity
that names the same claim. Leave the old Device in place and move its
`spec.lifecycle` from `Active` to `Decommissioning`, then to `Retired`; see
[Device lifecycle](../development/inventory-capacity-registration.md#device-lifecycle).
Retired is terminal and still counts in the duplicate-identity check while the
Device exists. Environments with
[Device deletion protection](../development/inventory-capacity-registration.md#device-deletion-protection)
delete a Device only once it is Retired, or with its namespace. The one other
path is project teardown: when the deploying repository configures the
[cleanup identity](../development/inventory-capacity-registration.md#cleanup-identity),
that identity, and anyone allowed to impersonate it, can delete Devices
whatever their lifecycle, so a project purge completes. Without it, a project
that holds a Device that is not Retired cannot finish deleting.

## Relationship to the inventory proposal

The names and writers match #63:

- DeviceClaim is a physical installation plan written by the installation
  planner.
- Device is the canonical asset created only by the registrar.
- Collectors submit observations and never edit Device identity. The optional
  [UUID completer](../development/imported-device-uuid.md#complete-automatically)
  is the one exception: once, it copies the system UUID that discovery observed
  into a Device that records none. Discovery itself still only reports. Where
  the completer runs, approving a BMC's TLS key also permits that permanent
  UUID to be recorded without a further review.
- Status is a protected projection.
- Serial and SMBIOS UUID are matching evidence, not authenticators.
- Logical LAGs and VLANs are not ports.

Still deferred to #63:

- Qualified geometry and reservations.
- Plan acceptance, revisions, and reservations; canonical-identity
  adjudication and duplicate detection; and the protected ledger.
- Trust roots, qualification profiles, enrollment challenges, technician and
  collector attestation, and evidence freshness.
- Component incarnations and lineage, maintenance, moves, a retirement
  workflow beyond the recorded Device lifecycle, and adopted custody beyond
  [adopted capacity](../development/device-custody.md#adopted-capacity),
  which binds a server already in use to its project's Machine with no
  hardware effect and is implemented and tested but not yet run on hardware.
- The `Accepted`, `Bound`, `IdentityVerified`, `PlacementVerified`,
  `NetworkPathVerified`, and `PowerPathVerified` predicates and any eligibility
  publication.
- Separation of planner, approver, registrar, and verifier roles. One operator
  can write both kinds today.

**Deliberate divergence: Milo-resident provider inventory.** #63 treats
private inventory, including serials, cable paths, and BMC endpoints, as
material that never reaches consumer catalogs or status, and keeps the
authoritative records in a protected management-side ledger. This package
stores the operator records in the provider project's Milo control plane
instead. Two things keep them away from consumers: they never enter a consumer
project or a catalog, and only the inventory roles can read them. This is a
deliberate change of home, not an oversight. It trades the ledger's isolation
for one authoritative record that MachineCapacity can name and that staff can
read. #63's ledger, trust, and enrollment protocol would still sit behind these
records if adopted.

No automatic move or replacement handover exists. Device identity, its
claimRef and the claim's placement remain immutable.

## Applying the records

`config/milo` installs the CRDs, ProtectedResources, and roles into Milo. Apply
operator-reviewed records through their approved writer after those are established,
claims before the Devices that name them. New records may be created
directly through the provider API with authorization and ownership safeguards.
Existing Flux-owned records remain with Flux until a reviewed transition stops
reconciliation for those exact records. Do not overwrite or adopt them implicitly.
Keep records with real serials,
UUIDs, MACs, endpoints, or cabling in the environment's private configuration,
not in this repository.

`config/inventory` still renders the inventory CRDs alone, for an environment that
applied them to the management cluster before Milo became their home. Once that
environment has moved its records into Milo and stopped reconciling the root, it
will be removed. New environments must not use it.

### Rolling back without losing inventory

Record the last known-good manager and UI artifacts and Git revisions before a
rollout, and revert through the same GitOps source rather than patching a live
writer. Do not downgrade to an older schema once new records exist: retain the
additive CRDs, typed fields and records. Older software may not display them,
and missing UI visibility is not permission to delete. Keep `prune: false` and
`deletionPolicy: Orphan` on inventory sources. Never delete and recreate an
occupied Device, rewrite its identity or `claimRef`, or release capacity to make
a rollback appear clean.

## Compatibility

Earlier `v1alpha1` schemas required `spec.provenance` (method, recorder,
recording time, optional reference and import source) on every kind, required
each spec change to advance `provenance.recordedAt`, and accepted Device
`identity.sourceIdentity`, component `sourceRef`, and
`reportedPlacement.method`/`snapshotDigest`. These fields are gone. The served
and stored version remains `v1alpha1`; this is an alpha breaking change.

Records that still validate without the removed fields need no migration. Each
schema is structural and does not preserve unknown fields, so the API server
prunes the removed fields from stored objects when it reads them and drops them
from requests; they leave storage on the next write.

Two kinds of stored record no longer validate once pruned:

- A Device whose only identity was `identity.sourceIdentity` is left with no
  serial or system UUID. Because `identity` is immutable, delete it and create
  a new Device with a serial or system UUID. Where
  [Device deletion protection](../development/inventory-capacity-registration.md#device-deletion-protection)
  is installed, retire it (`Decommissioning`, then `Retired`) before deleting
  it, or leave it in place and create the new Device alongside it.
- A Device whose `reportedPlacement` lacks `reason` or `reference` must gain
  both the next time its report changes.

Until then, such a record can still be read and deleted, and it accepts
metadata or status updates that leave the invalid fields unchanged, through
CRD validation ratcheting. Ratcheting is always on from Kubernetes 1.33, and
Milo builds on 1.37. Any other spec change is rejected until the record is
valid.
A client that still sends them is not rejected unless it asks for strict field
validation: by default the server drops the fields and returns an unknown-field
warning, while strict validation (the `kubectl` default) returns an error.
Remove the fields from GitOps sources and other writers.

Retirement happened in two steps so that GitOps-applied records could drop the
fields first: provenance became optional and stopped gating edits, then the
fields were removed.

### Rack face and depth semantics

The mounted-face meaning above is a clarification of the existing `face`
field, not a new field or value. Stored values stay `front` and `rear` and are
not rewritten. The meaning changes nothing for half-depth equipment, which sits
on the rails of the face it is recorded on either way, or for occupancy of
full-depth equipment, which covers both faces either way. The only new reading
is the rack face of a component, which needs a component template face, and
no stored template has one yet. Before adding template faces to a model,
review the recorded `face` of each reversed full-depth device, usually a
switch, of that model: if it was recorded as the face its rails are reached
from, rather than the face its chassis front points toward, correct it with
an ordinary report revision.

`modelShape.fullDepth` is unchanged in the schema and still has no default,
so no stored record is reinterpreted. Readers now also consult the Device's
and the DeviceType's model shape when the report omits depth. Before this
change the elevation used only `reportedPlacement.fullDepth` and drew any
Device without it on its mounted face only, with a note that unknown depth
did not establish clearance. It now draws unknown depth on both faces, labelled
"depth unknown", and draws a Device whose model shape says half depth on its
mounted face only. Set `fullDepth: false` on half-depth models so that two
half-depth devices on opposite faces stop disagreeing.
