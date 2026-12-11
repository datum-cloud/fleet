# Staff portal plugin pages and access

The Bare Metal staff plugin (`ui/provider`) is a Module Federation remote for
the provider project's Bare Metal resources (`metal.datumapis.com`). The portal
fetches `plugin-manifest.json` and `remoteEntry.js` server-side and mounts the
pages under `/plugins/<slug>/`. For build, preview and deployment commands see
the [plugin README](../../ui/provider/README.md). Page design rules and
workflows are in [Staff inventory UI](staff-inventory-ui.md).

The plugin draws no navigation of its own. One `portal.nav/platform` entry,
**Infrastructure**, lists four pages in lifecycle order: **Inventory**,
**Servers** (the mount root), **Offerings** and **Machines**. Nesting them
under Infrastructure needs
[host support that is proposed](infrastructure-navigation-proposal.md).
Operator text uses one vocabulary: a server is the physical capacity, a
Machine is the customer's, a project reads "organization / project", a server
holding a Machine reads **In use**, and API phase names stay in popovers. The
staff terms are Planned slot, Site, Hardware model, Hardware profile, Access
grant, Qualify, Put up for sale and Deliver a machine.

## Pages

| Page | Route | Design and workflows |
| --- | --- | --- |
| Servers | mount root | [Plugin pages](staff-inventory-ui.md#plugin-pages-servers-machines-and-offerings), [reserved capacity](device-custody.md#reserved-capacity-and-allocation-only-binding) |
| Offerings, Access grants, Hardware profiles | `offerings` (`?tab=`) | [Plugin pages](staff-inventory-ui.md#plugin-pages-servers-machines-and-offerings), [provider offerings](provider-offerings.md) |
| Inventory | `inventory` | [Inventory navigation](staff-inventory-ui.md#inventory-navigation), [page design rules](staff-inventory-ui.md#page-design-rules) |
| Machines | `machines` | below |
| Project Machines | `/customers/projects/<project>/plugins/<slug>` | below |

Inventory is a hardware directory of nine categories, starting with Devices:
Devices, Cables and Power feeds (Equipment); Sites, Facilities and Racks
(Locations); Planned slots; and Manufacturers and Device types (Hardware
models). Reads and writes use only the `default` namespace. Detail links keep
the kind and record name in the query string, and a foreign namespace never
resolves a record or changes request scope. Planned slots do not allocate
capacity, and Site membership and Facility premises stay distinct. Counts
describe loaded records, not capacity or verified equipment; unknown
occupancy, power budgets and ambiguous bindings stay unknown. Reads need the
provider-scoped inventory viewer role. Management separately checks backend
create and patch permission for Facility, Rack, planned slot, Device and Cable
creation and portal-owned display-name editing. Group names and staff
membership never enable controls, and Flux-managed and unknown-writer records
stay read-only. The default-only scope is not a backend authorization
boundary. Denied collections and detail links show access guidance, not empty
inventory, and readable sections stay available.

## Machines

**Machines** lists every Machine in every consumer project, bound or not:
its project, one state in staff words from the shared wording table (an
installed binding reads **Ready**, an allocation-only binding **Allocated, not
provisioned**, one waiting **Waiting for capacity**) with the customer's word
beside it when it differs, the bound server (linked to its Device) and its
age.

The state comes from the Machine's own conditions first, including
`ReleaseUnproven` ("Release not confirmed") and `ReclaimedByProvider` ("Taken
back", with Fleet's message in its popover, no next step and never "Waiting
for capacity"). Only for an unbound Machine whose own reasons say nothing more
does it come from the provider side: no offering of that name, no access grant
opening it to the project (or, for a reserved-only offering, no server
reserved for it), every applicable access grant suspended, a profile that does
not exist or that the grant does not cover, or waiting with the free and total
capacity in the offering's pool. Nothing is guessed while those reads load.
Each state opens a popover with the reason, the next step and the raw
conditions behind Details.

Search covers Machine, project and organization; filters pick a project and a
state. Taken-back Machines come after the table under one closed **Taken back
(N)** row; nothing is deleted, and a taken-back Machine stays in the
customer's project with its page reachable.

`?project=<name>` is a project's view: one table of Machine and server pairs
(see [Plugin pages](staff-inventory-ui.md#plugin-pages-servers-machines-and-offerings)),
with the Servers table's row menu on a server the project holds. Adding
`&namespace=&machine=` opens one Machine: its state and next step, project,
profile, server, pool, power and when it was observed, then a **Conditions**
disclosure.

Consumer projects are the ones the Reserve picker lists. Each project's
Machines are read through the per-project proxy path, at most six at a time,
every 30 seconds while the Machines page is open (other pages read none). A
project whose read fails shows as Unreadable; a failed refresh keeps the last
good list, marked "Not current" with a Refresh button.

## Project pages

On a customer project's page the plugin adds two `portal.page/project` pages,
mounted at `/customers/projects/<project>/plugins/<slug>/`: the project view
(index path `""`, `ProjectMachines`) and one Machine (`<namespace>/<machine>`,
`ProjectMachineDetail`). The index page's `label` and `icon` name its sidebar
entry. The project comes from the route and the host shows its header and
navigation, so these pages have no provider navigation, project title or
project filter. They read only that project's Machines. Machine rows open the
project-scoped detail, while servers, pools and offerings link to the provider
pages. A project with no Active `metal` ServiceConsumer shows "Machines are
not enabled for this project".

## Roles and permissions

The portal proxy forwards the staff member's own token, and the plugin shows
errors inside each dialog and successes in one line on the page, because
staff-portal does not share its toast module with plugins. Every list is read
page by page to the end, and server error text is never shown.

| Page or action | Needs |
| --- | --- |
| Register server, Offerings | `metal.datumapis.com-provider` in the provider project: `machinecapacities.create` and `.patch`, `machineprofiles.create`, and `list`, `create`, `patch` and `delete` on `provider.metal.datumapis.com/machineofferings` and `machineofferingassignments` |
| Register server, Set Location | `locations.miloapis.com/locations.list` in the provider project |
| Reserve, Open to project | The provider role: `list`, `get`, `create` and `patch` on `machineofferings`, `list` on `machineprofiles`, because they write the reserved-only offering |
| The reservation's Machine | `metal.datumapis.com/machines.list` and `machines.create`, and `locations.miloapis.com/locations.list`, in the customer project, plus the Devices list for an inventory server's name. Without them the reservation stays and the result line says "Permission denied (403)" |
| Servers: bound Machine | `machineallocations` in the provider project (the provider role reads them) |
| Machines | `services.miloapis.com/serviceconsumers.list` in the provider project, and `metal.datumapis.com/machines.list` in each consumer project, which `metal.datumapis.com-viewer` grants there. No Fleet role grants it across projects, so a project the staff member holds no role in reads Unreadable |
| Project Machines | `machines.list` in that project alone |
| Inventory | List access to the inventory kinds in `fleet.datumapis.com` (`fleet.datumapis.com-inventory-viewer`); metal roles grant no inventory access |
| Devices list and Device page capacity | `machinecapacities`, `machineallocations` and `machineofferings` in the provider project; without them inventory renders and capacity reads "Unreadable" |
| Capacity registration | Read on the named Device and list on MachineCapacities, Sites, Racks and DeviceClaims in `default`; without the capacity list it is blocked, and without the others servers show no site |

The provider project is `datum-cloud`, the only one for now, set in
`ui/provider/src/lib/api.ts`. The wire types are in `ui/shared/fleet-api.ts`,
transcribed by hand from Fleet's Go API types and CRDs, and
`ui/provider/src/types.ts` maps them to the list view. `ui/shared` does not yet
carry every field the provider reads: `types.ts` still patches
`MachineOffering` status and reservations and the `MachineCapacity`
`locationRef` locally. The plugin is deployed
by `config/components/provider-ui-plugin` and registered through the `metal`
ServiceConfiguration's `userInterface`.

## Search boxes

The Servers and Inventory search boxes keep their text in local state and
write it to the URL `q` parameter with a replace navigation 300 ms after the
last keystroke, or at once on Enter. In staff-portal a search-param change is
a navigation that runs the host's loaders before the address changes, so an
input that reads the URL, or navigates on every keystroke, drops characters
while a navigation is pending. `useSearchDraft`
(`ui/provider/src/lib/use-search-draft.ts`) holds the shared behaviour: when
the URL catches up with a value the box applied, the box keeps any characters
typed since; when something else changes `q`, the box takes the new value and
drops its pending write; Clear filters remounts the box. The data-table
searches on Machines, Offerings, Access grants and Hardware profiles keep
their state inside datum-ui's table and never touch the URL.

## Host integration

- The local harness pins react-router 8.5.3 and shares it with
  `requiredVersion: false`, matching the host's Router ^8.3.1 major version.
  Authenticated host integration is an acceptance check, not proven by local
  tests.
- staff-portal shares only the `badge`, `button`, `card`, `icons` and
  `skeleton` datum-ui subpaths. Everything else, including the data table, is
  bundled, so its peer packages are runtime dependencies here.
- The standalone harness imports `src/preview.css`, which federated pages do
  not. The host supplies its design system but only the Tailwind utilities it
  uses itself, so a control whose states are utilities the host never uses
  (the release switch's thumb and icons) renders wrong in the portal while the
  harness looks right. Such states are restated in the plugin's scoped CSS
  (`.fleet-switch`), and a production-bundle test checks the shipped CSS for
  them. Inventory CSS is scoped under `.fleet-inventory`.
- Responses from staff-portal's `/api/internal` proxy are wrapped in an
  envelope; `proxyFetch` returns its `data`.
- `ui/shared/` holds code both plugins use and must not import packages,
  because each plugin resolves dependencies from its own `node_modules`.
  `ui/shared/wording.ts` is the one staff and customer wording table: the
  server stages, health words, the machine words and the reason words, each
  with its staff and customer word. `machineWordKey()` picks a Machine's word
  from its own conditions, and both plugins call it.
  `ui/provider/src/wording.test.tsx` walks every fixture in
  `ui/shared/wording-fixtures.ts` through both plugins and fails when a phase
  reads differently on staff and customer pages; it lives in the provider
  because the staff view model needs that plugin's packages.

## Network traffic views

Both traffic views bundle datum-ui's `chart` entry and its Recharts peer, with
the plugin's own chart dimensions and tooltip styles and colours from the
portal theme. Both directions share one chart on one rate scale: receive above
zero, transmit mirrored below, one minute per step, with missing minutes blank
and a zero on the baseline.

The metrics store computes the rates in one range query per Device and time
range, per reported interface. Each interface finds its physical port by name
(`ui/provider/src/lib/network-interfaces.ts`). The naming rule comes from the
canonical name of the Device's manufacturer; today only Arista has one, where
`Ethernet<N>/<L>` is lane L of the port `Ethernet<N>/1`. With no device type
or no rule, names match exactly or not at all.

- Every port the device type lists is physical, and a name that is exactly a
  physical port's is that port before any lane rule. A recorded port the
  device type does not list, which the rule places as a lane of another port,
  is shown under that port, and its Cable state counts toward the port's tile
  and row. A port channel or VLAN interface never matches a port.
- A physical port shows the sum of its interfaces on the faceplate, in the
  table and in its card. A port with more than one interface, or one other
  than its own name, lists them as lanes under its row and in its card, each
  with its rate. A recorded lane appears only when the device reports it or a
  Cable names it. A Cable end that names a breakout lane is shown on that
  lane's row and makes the port show lanes even when the device reports
  nothing on it; such a row shows no rate. Once lanes show, a Cable end with
  no lane is shown on lane 1.
- Port channels, VLAN interfaces, unrecognised names and names two ports
  share are listed under the Device's traffic chart. The Device total adds
  physical ports only.
