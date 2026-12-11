# Bare Metal staff portal plugin

A [staff-portal](https://github.com/datum-cloud/staff-portal) plugin for the
provider project's Bare Metal resources (`metal.datumapis.com`). It is a Module
Federation remote: the portal fetches `plugin-manifest.json` and
`remoteEntry.js` server-side and mounts its pages under `/plugins/<slug>/`,
with one **Infrastructure** item in the Operations navigation. Its pages are
Inventory, Servers (the mount root), Offerings and Machines, plus two pages
mounted on a customer project's page.

This README covers commands, fixture mode, preview and deployment. The pages,
roles and host integration are in
[Staff portal plugin pages and access](../../docs/development/staff-provider-plugin.md), and
the design rules and workflows in
[Staff inventory UI](../../docs/development/staff-inventory-ui.md). The
nesting of the pages under Infrastructure is a
[proposal for staff-portal](../../docs/development/infrastructure-navigation-proposal.md).

The plugin is deployed by `config/components/provider-ui-plugin` and registered
through the `metal` ServiceConfiguration's `userInterface`. The wire types are
in `../shared/fleet-api.ts`, transcribed by hand from Fleet's Go API types and
CRDs; `src/types.ts` maps them to the list view. `src/types.ts` still patches
`MachineOffering` status and reservations and the `MachineCapacity`
`locationRef` locally, because `../shared/fleet-api.ts` lacks those fields.

## Commands

| Command                  | What it does                                                        |
| ------------------------ | ------------------------------------------------------------------- |
| `pnpm install`           | Install dependencies (Node 26, see `.nvmrc`).                       |
| `pnpm test`              | Run the vitest suite.                                               |
| `pnpm typecheck`         | Type-check without emitting.                                        |
| `pnpm build`             | Build into `dist/`, reading the live Fleet API.                     |
| `pnpm build:fixtures`    | Build with synthetic data instead of the API (`--mode fixtures`).   |
| `pnpm preview`           | Serve `dist/` on http://localhost:7781.                             |
| `pnpm preview:fixtures`  | `build:fixtures`, then serve it on http://localhost:7781.           |
| `pnpm dev`               | Vite dev server for the standalone `index.html` only.               |
| `pnpm dev:fixtures`      | The same dev server with synthetic data.                            |
| `pnpm screenshots`       | Build the fixture preview and capture review screenshots.           |

Run `pnpm install` in `../consumer` too before `pnpm typecheck` or
`pnpm test`. The shared wording test (`src/wording.test.tsx`) renders the
consumer plugin's status component, and its vitest config resolves React
and datum-ui to this plugin's copies so both render with one React.

## Fixture mode

The Fleet CRDs are on staging, but reading them needs a Bare Metal role. A
fixture build replaces every API read with synthetic data:

- `useMachineCapacities` returns the MachineCapacities in `src/lib/fixtures.ts`:
  one in each state the Servers page names but Retired, with the conditions
  Fleet's capacity projector writes. Hardware profiles and
  offerings start with the standalone fixture's, with one access grant to every
  consumer and one suspended access grant to a named project; ones you create
  or change stay in memory until the page reloads. A second offering, `gpu-metal`, has an
  empty pool and is granted to one project and suspended for another; a
  third, `example-dc1-metal`, sells four capacities that back preview
  inventory servers (in use, available, reserved, unhealthy). A fourth,
  `central-metal-reserved`, is reserved-only: `example-project-bravo` holds it
  through its reserved servers. `central1-baremetal-09` is reserved with Take
  the server back and in use; `-10` lost its reservation but its take-back
  was refused; `-11` is being taken back; `-12` was released keeping
  `reserved-05` running, so it offers Take server back. `edge-metal` has no offering: one free server,
  one reserved for `example-project-alpha` (Open to project), and one no profile
  fits. Reserving writes the offering and the reservation to memory, so the
  project view shows the new class as Fleet would grant it.
- The Machines page reads `src/lib/machine-fixtures.ts`: four consumer
  projects with two running Machines bound through Active MachineAllocations
  (one on a preview-inventory server, so its Device page names it), a deleted
  one whose release is not confirmed on a Releasing allocation, one waiting
  for capacity, one without a grant, one asking for a profile that does not
  exist, one whose offering is suspended, four on reserved servers (bound,
  bound with a refused take-back, Taken back while the server is released,
  and Taken back), and one project that answers 403. The
  Reserve picker lists the same projects, and every page reads the same
  reservations and allocations.
- `useInventory` returns the preview dataset in `src/lib/inventory-fixtures.ts`:
  one facility with three 42U racks, about fifteen Devices (1U and 2U servers,
  a 48+8-port leaf mounted reversed, a half-depth rear patch panel, a PDU on a
  non-unit mount, a Device with a rack but no position, one with no placement,
  two overlapping placements, a Decommissioning and a Retired Device, and a
  server whose PSUs both reach one feed through the same PDU), the
  hardware models (Manufacturers and DeviceTypes) with network, power, console and
  BMC templates, two power feeds, and Cables covering every connection-view
  state (recorded, two Cables on one port, a missing peer, a 4-lane breakout,
  PSU to PDU outlet to feed, and a patch-panel pass-through). It is typed
  against `../shared/fleet-api.ts`, so wire-type drift fails `pnpm typecheck`,
  and `inventory-fixtures.test.ts` checks it stays coherent.
- Inventory writes are disabled: permission checks answer "not allowed", so
  management and capacity-registration controls stay hidden or read-only.
  Nothing is sent to the API.
- Device power reads synthetic custody and power operations
  (`src/lib/power-fixtures.ts`). The power permission is granted so the
  control shows; an operation created on the page stays in memory as
  Pending. Nothing is sent to the API.

Add `?fixture=<scenario>` to a preview URL to deny whole collections, as a
403 would: `power-feeds-denied`, `devices-denied` or `cables-denied`
(`FIXTURE_SCENARIOS`). The scenario is read once per page load.

Power telemetry is mocked the same way. Normal builds use the `none`
telemetry source, so power views read "Not reported" and "No telemetry
source configured". A fixture build loads synthetic telemetry
(`src/lib/telemetry-mock.ts`) lazily behind the same flag; add
`?telemetry=<scenario>` to pick `normal` (the default), `high-load`,
`stale`, `missing`, `mismatch`, or `none` for the production view.
`src/test/production-bundle.test.ts` builds the production and fixture
bundles and fails if a mock-only string reaches the production one. The real
source is [proposed](../../docs/development/inventory-telemetry.md).

Fixture data can never reach a production build. `VITE_FLEET_FIXTURES` is
baked into the bundle at build time and is only honoured in Vite's `fixtures`
mode, which the `*:fixtures` and `screenshots` scripts pass. `vite.config.ts`
fails any other build or dev server that sets it, including through a local
`.env` file (`scripts/fixture-mode.ts`). The image build runs plain
`pnpm build`, which compiles the flag to `false`; the inventory dataset is
loaded lazily behind it, so it is not in that bundle at all.

## Preview locally

```bash
# fleet/ui/provider
pnpm preview:fixtures   # or pnpm dev:fixtures for hot reload
```

Open http://localhost:7781/. The standalone harness (`index.html`, `src/main.tsx`)
uses browser URLs under the same `/plugins/metal-datumapis-com/` and
`/customers/projects/<project>/plugins/metal-datumapis-com/` paths staff-portal mounts, with no login and no session boundary.
There is no host rail, so a preview-only page list (`src/preview-nav.tsx`)
sits above every provider page. It reads the manifest's nav `items`, so it
lists the same pages, in the same order, as the rail nests under
Infrastructure. Federated pages never import it, and a production-bundle
test keeps it out of every exposed page. Stable URLs:

| View                         | Path                                                                                             |
| ---------------------------- | ------------------------------------------------------------------------------------------------ |
| Machines                     | `/plugins/metal-datumapis-com/machines`                                                          |
| Project view                 | `/plugins/metal-datumapis-com/machines?project=example-project-alpha`                            |
| Machine detail               | `/plugins/metal-datumapis-com/machines?project=example-project-alpha&namespace=default&machine=web-01` |
| Project page (customer)      | `/customers/projects/example-project-alpha/plugins/metal-datumapis-com`                          |
| Machine (customer project)   | `/customers/projects/example-project-alpha/plugins/metal-datumapis-com/default/web-01`           |
| Not a consumer (customer)    | `/customers/projects/example-project-echo/plugins/metal-datumapis-com`                           |
| Inventory list               | `/plugins/metal-datumapis-com/inventory`                                                         |
| Rack elevation               | `/plugins/metal-datumapis-com/inventory?kind=Rack&record=example-rack-a01&namespace=default`     |
| Server detail and connections | `/plugins/metal-datumapis-com/inventory?kind=Device&record=example-srv-a01-01&namespace=default` |
| Large switch (list fallback) | `/plugins/metal-datumapis-com/inventory?kind=Device&record=example-leaf-a01&namespace=default`   |
| Denied peer                  | the server URL plus `&fixture=power-feeds-denied`                                                |
| Power path                   | `/plugins/metal-datumapis-com/inventory?kind=PowerFeed&record=example-feed-a&namespace=default`  |
| Rack power redundancy        | the rack elevation URL plus `&tab=power`                                                         |
| Servers that are not capacity | `/plugins/metal-datumapis-com/inventory?kind=Device&capacity=not-capacity`                      |
| Server not registrable       | `/plugins/metal-datumapis-com/inventory?kind=Device&record=example-srv-a03-04&namespace=default` |

The banner's button switches light and dark; `?theme=light` or `?theme=dark`
on any URL sets it directly. The choice is remembered in local storage. The
theme switch is part of the harness only; federated pages use the host's theme.
`session-fixture.html` is a separate dev-only page for session-boundary tests
and is not built.

## Screenshots

```bash
# fleet/ui/provider
pnpm screenshots
```

This builds with fixtures, serves the build on port 7782, and captures each
page in `scripts/screenshot-pages.ts` at 1280px light, 1280px dark and 390px
phone width into `screenshots/` (gitignored). It prints every file it wrote,
and fails if a page logs a console error, throws, calls the API, renders
without the fixture banner, or scrolls horizontally at 390px. Playwright is a
pinned devDependency; if its Chromium is missing, run
`pnpm exec playwright install chromium`.

| Variable                | Effect                                                     |
| ----------------------- | ---------------------------------------------------------- |
| `SCREENSHOT_DIR`        | Output directory (default `ui/provider/screenshots`).      |
| `SCREENSHOT_PORT`       | Preview port (default 7782).                               |
| `SCREENSHOT_ONLY`       | Comma-separated page names to capture.                     |
| `SCREENSHOT_SKIP_BUILD` | `1` reuses `dist/` from an earlier `pnpm build:fixtures`.  |

To capture a new view, append an entry to `PAGES` in
`scripts/screenshot-pages.ts`: a `name` (the file stem), a preview `path`
(without `theme`), a `ready` selector to wait for, and optionally an `element`
selector to capture instead of the full page or a `viewports` subset. A
`click` selector, or a list of selectors clicked in order, is clicked (tapped at phone width) after `ready`, and the
visible viewport is captured, which is how the port-card pages open a card.
The opt-in `phone-dark` viewport (390px, dark) is captured only for pages
that list it in `viewports`. Name
records from `inventory-fixtures.ts`, adding any the view needs there; a unit
test fails if a page names a record or scenario the dataset lacks.

## Run inside staff-portal

```bash
# fleet/ui/provider
pnpm preview:fixtures

# staff-portal, in another terminal (you must be in the staff-users group)
PORTAL_PLUGINS='metal-datumapis-com=http://localhost:7781' pnpm dev
```

If staff-portal's `.env` already sets `PORTAL_PLUGINS_JSON`, add
`{"slug":"metal-datumapis-com","assets":{"baseURL":"http://localhost:7781"}}`
to that array instead.
