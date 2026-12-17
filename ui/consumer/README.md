# Bare Metal consumer portal plugin

A [cloud-portal](https://github.com/datum-cloud/cloud-portal) plugin for a
project's machines. It is a Module Federation remote: the portal fetches
`plugin-manifest.json` and `remoteEntry.js` server-side and mounts the pages at
`/project/:projectId/services/<slug>/`. The **Machines** nav item opens the
list; the layout follows network-services-operator's NLB pages.

- **Machines** (the mount root) lists the project's Machines: name, status,
  hardware profile, location, power and creation time. The profile's pinned cores and memory are
  in its tooltip. An **Address** column (the first interface address, the rest
  behind "+N") appears only when some Machine has an address. Search matches the
  status labels shown and the addresses. **Status**, **Location** and **Class**
  filters (datum-ui `DataTable.SelectFilter`) offer the values the rows show;
  Status compares the customer word, so an allocation-only Machine matches
  Ready. The table shows 50 machines a page, with a pager when there are more.
  Under the table, **Available to
  deploy** shows a card for each profile the project can deploy (each card is
  a datum-ui Button that opens the deploy dialog), and a muted,
  disabled card for each class that isn't usable yet, with the reason in its
  tooltip. A class published from another project (with `spec.source`) is read
  from `status.resolvedClass` and stays unusable until Fleet resolves it; the
  project's own class is read from its spec. A project with no Machines gets a
  hero line, the Deploy button and the profile cards instead.
- Each name opens the Machine's page (`:machineName`): the status chip with the
  observed power (the requested power follows in amber only when it differs;
  when power was reported is in the tooltip), then what was requested, the
  hardware and the network, then the steps **Accepted**, **Server
  assigned**, **Network** and **Ready**, from the Accepted, Bound,
  NetworkReady and Ready conditions, with the time elapsed since the Machine
  was created, shown until it is Ready. A Machine that installs an
  OS (`spec.initialInstallationRef` or `status.currentInstallationRef`, or
  Ready with reason `Installing`) has an **Installing OS** step before Ready.
  A failed install still shows as in progress, because no failure reason is
  mapped to a word yet.
  A condition Fleet hasn't written yet is a step still to come. A refused
  request says what the customer can do: release the Machine or contact
  support. The network card leads with each interface's addresses
  and marks an interface that isn't ready in amber.

Status words come from the shared staff and customer wording table in
`ui/shared/wording.ts`, so a Machine reads the same here as the customer word
on the staff Machines page: Pending, Waiting for capacity, Preparing, Ready,
Releasing, Taken back or Rejected. A Machine Fleet bound without installing
it (allocation-only) reads Ready, with its observed power beside it. Power
words and step words come from the same table. The one shared test,
`ui/provider/src/wording.test.tsx`, renders this plugin's status for every
fixture in `ui/shared/wording-fixtures.ts` next to the staff Machines page's
word; it lives in `ui/provider`, whose vitest config dedupes React so it can
render both plugins' components.

Status colours: amber for "check this" and red for a rejected request or an
unusable class. Ready is drawn in a neutral colour, never green.

### What a customer never sees

Fleet's condition messages are written for operators and can describe other
tenants' capacity, so the plugin never renders them: `toMachineDetail` drops
them, and conditions other than the four lifecycle ones are dropped too. Each
known condition reason maps to a short customer word in the shared wording
table (`ui/shared/wording.ts`, read by `reasonText` in `src/types.ts`), for
example `InsufficientCapacity` → "Waiting for capacity".
An unmapped reason shows a generic word ("Done", "In progress", "Not
accepted"), with the reason itself in a tooltip only when it is a single
CamelCase token; anything else could be message text and is not shown at all.
The tests open every tooltip on the page and check that no message reaches
the DOM.

The plugin also keeps out the provider's project name, namespaces, and API
error text: load failures say "Couldn't load machines" with a Retry button,
and deploy and release failures say what failed in the plugin's own words.

Machines, classes and profiles are read page by page to the end
(`ui/shared/paging.ts`, which the staff portal uses too). A read that fails on
any page shows the error, never the pages read so far as if they were the
whole list. Leaving the page cancels the read. A Machine whose status is only
partly written stays in the list, with the missing parts blank.

A list is read again every 10 seconds, or every 3 seconds while a Machine in it
is still changing. Each page of 100 adds that much again, up to 60 seconds: 250
Machines are read every 30 seconds, or every 9 while one is changing. The
catalog counts the longer of classes and profiles. A Machine's own page always
uses 10 and 3 seconds. Coming back to the tab reads the Machines at once, and so
does each deploy, release, power change and restart, whose dialog closes without
waiting for it. When a refresh fails, the page keeps what it last read and says
it couldn't refresh it. A 403, or a 404 on a Machine's page, replaces it.

Deploying creates a Machine in the `default` namespace for the chosen
class, profile and location, with its power unmanaged. Every choice names its
class, profile and location; `us-central-1` is the only location offered for
now (`DEPLOY_LOCATIONS` in `src/lib/api.ts`), because neither a MachineClass
nor a MachineOffering publishes its locations yet. It allocates hardware only; installing an OS is a separate
Installation this plugin does not offer yet. Creating a Machine reserves
nothing: it lists as Waiting for capacity or Pending until Fleet assigns a
server.

**Deploy machine** (or a profile card, which picks the profile) opens a dialog
that asks for a profile and location and a name, shows the profile's hardware
as one chip line, and says that the machine counts against the project's
machine quota. The line gives no count: the plugin has no quota read until
the portal SDK's `useResourceQuota` reaches plugins. No availability word is
shown (decision D17): it waits for the server summary to reach customers.

**Power on** / **Power off**, at the top of a Machine's page, sets the
Machine's persistent `spec.powerState` with a JSON merge patch after the user
types the Machine's name, as `datumctl metal machines power` does. It offers
Off when the Machine is on or was asked to be, On otherwise, and shows only
for a Machine with a server, in a class whose `access.powerControl` is true,
that is not releasing. The page then shows the requested power in amber until
Fleet reports it. In fixture mode the reported power follows a few seconds
later.

Under the status chip, and in the power dialog, the page says where a power
request stands, in words from `POWER_REQUEST_WORDS` in the shared wording
table:

- **Power change pending** while a requested state is not reported yet. That
  is the normal wait while a server changes state, never a failure.
- **Power state unknown** when Fleet reports the power as `Unknown`.
- **Power request failed** only when Fleet reports the request failed. The
  page then offers both Power on and Power off, because Fleet never repeats
  a failed request for the same Machine generation. The Machine's
  `PowerRequestFulfilled` condition reports a failure, but the plugin does not
  read it yet, so this state does not show.

**Reinstall** is not offered until the Installation successor API exists, and
**Console** not until the brokered session API exists
(`docs/enhancements/metal-cli`).

**Release**, at the top of a Machine's page or as a row action in the list,
uses the same icon in both places and deletes the Machine after the user types
its name. Fleet's finalizer keeps the Machine, listed as Releasing, until
cleanup finishes; then it disappears and the page shows it as not found.
Release is hidden on a Machine that is already releasing. In fixture mode a
released Machine stays Releasing until the page reloads.

This started as the MVP from [#16](https://github.com/datum-cloud/fleet/issues/16).
It is deployed by `config/components/consumer-ui-plugin` and registered through
the `metal` ServiceConfiguration's `userInterface`, with
`visibility.entitlement: Required`: a project sees **Machines** only with an
Active entitlement to the service.

Consumers see their own Machines, never the provider's MachineCapacity or the
private MachineAllocation between them: allocated hardware comes from
`Machine.status`, following the
[machine lifecycle proposal](https://github.com/datum-cloud/fleet/blob/main/docs/enhancements/machine-lifecycle/README.md).
The wire types are in `../shared/fleet-api.ts`, transcribed by hand from
Fleet's Go API types and CRDs; `src/types.ts` maps them to the list's view.

## Commands

| Command                  | What it does                                            |
| ------------------------ | ------------------------------------------------------- |
| `pnpm install`           | Install dependencies (Node 26, see `.nvmrc`).           |
| `pnpm test`              | Run the vitest suite.                                   |
| `pnpm typecheck`         | Type-check without emitting.                            |
| `pnpm build`             | Build into `dist/`, reading the live Fleet API.         |
| `pnpm build:fixtures`    | Build with synthetic Machines instead of the API.       |
| `pnpm preview`           | Serve `dist/` on http://localhost:7780.                 |
| `pnpm dev`               | Vite dev server for the standalone `index.html` only.   |

## Fixture mode

The Fleet CRDs are on staging, but reading them needs a Bare Metal role. Setting
`VITE_FLEET_FIXTURES=true` at build time makes `useMachines` return the
synthetic Machines in `src/lib/fixtures.ts` instead of calling the project
control plane: one Ready, one waiting for capacity, one releasing, and one
still connecting a second interface (documentation-range addresses). Machines deployed in fixture mode are kept in memory until the
page reloads. They follow Fleet's standalone fixtures and the statuses its
standalone runner writes. The flag is baked into the build, so rebuild without
it to use the real API.

## Run inside cloud-portal

Serve the built plugin, not the Vite dev server: dev-mode remote entries use
host-absolute URLs that break behind the portal's `/api/plugins/<slug>/` proxy.

```bash
# fleet/ui/consumer
pnpm build:fixtures && pnpm preview

# cloud-portal, in another terminal
PORTAL_PLUGINS='metal-datumapis-com=http://localhost:7780' AUTH_DEV_TOKEN_EXCHANGE=1 pnpm dev
```

If cloud-portal's `.env` already sets `PORTAL_PLUGINS_JSON` for other plugins,
add `{"slug":"metal-datumapis-com","assets":{"baseURL":"http://localhost:7780"}}`
to that array instead. The slug follows the services-operator convention
(service name with dots as dashes) and assumes the service is registered as
`metal.datumapis.com` (Bare Metal); the plugin code does not depend on it.

Open any project; **Machines** appears in the Build section of the project
navigation. Plugins loaded through `PORTAL_PLUGINS` skip the entitlement gate
and show a dev badge.

## Conventions

- The plugin has no CSS build. Use datum-ui components and Tailwind classes the
  host already ships; the few extra styles live inline in
  `src/components/fleet-styles.tsx`, built on the host theme's variables.
- Import only datum-ui subpaths the host shares (cloud-portal's
  `app/modules/plugins/client/federation-host.ts`) and list each one in
  `vite.config.ts` `shared`.
- The federation `name`, the manifest `name`, and the `exposes` /
  `exposedModules` keys must stay in sync.
