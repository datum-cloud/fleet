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
- Each name opens the Machine's page (`:machineName`); see
  [The Machine's page](#the-machines-page).

### The Machine's page

From the top:

1. **Name, status and actions.** One status chip, then the location and, while
   the Bound condition is True, "Dedicated to you since" with the time that
   condition last changed. **Power** and **More** (Release) are menus.
2. **Server.** A drawing of the server's front with one bay per reported drive
   (up to 24), lit only while the server is observed on, then its processor,
   memory, storage and network. Nothing is guessed: a part that is not reported
   says so, "NVMe" needs the interface or every drive's name to say it, and no
   port speed is shown unless one is reported. Before a server is assigned the
   figures are what was requested. The card also says what a Machine waits for,
   with the time since it was created, or why it was refused and what the customer can do:
   release the Machine or contact support. Only a Machine that is pending,
   waiting or awaiting delivery has a server "on its way"; one that was taken
   back, rejected or lost its server (`CustodyLost`) does not.
3. **Operating system**, one slot for the next step: see
   [Installing an operating system](#installing-an-operating-system).
4. **Power and cooling**, only while the Machine has a server, and the same
   whether it is on or off. **Power draw** and **Fan speed** are empty boxes that
   say "Metrics coming soon", because no customer can read either metric yet. See
   the [telemetry plan](../../docs/enhancements/hardware-telemetry/consumer-integration.md).
5. **Details** and **History.** Details has the machine type, class, drives,
   power, location and creation time. It adds an accepted profile that differs
   from the request, GPUs, and the interfaces that have an address or aren't
   ready. The processor and ports are only in the server card. Power is the
   observed power (the requested power follows in amber when it differs).
   Without a server no power state shows, here, in the server card or in the
   list, even if Fleet still reports one. History lists only recorded times: the
   Machine's creation, its Accepted and Bound conditions while True, its own installs and
   its release. A condition's time is only its last change. An install is listed
   as accepted, not started, because one can end before it begins on the server
   and nothing records when it began. Nothing records who
   asked, so it doesn't say. When the installs can't be read it says it may be
   incomplete.

The chip says **Running** only when the server is observed on and an operating
system that Fleet installed is on it, **Ready for an operating system** only
when the page offers a first install, **Installing** while one runs, and
**Preparing** while Fleet prepares the server. Any other Machine with a server
reads **Assigned · on** or **Assigned · off**, from the observed power, or
**Assigned** when no power is reported. The page never says Ready there, because
nothing may be able to run on the server. A Machine without a server, or being
released, keeps its status word, or **No server assigned** when Fleet lost it.

Status words come from the shared staff and customer wording table in
`ui/shared/wording.ts`, so a Machine reads the same here as the customer word
on the staff Machines page: Pending, Waiting for capacity, Preparing, Ready,
Releasing, Taken back or Rejected. A Machine Fleet bound without installing
it (allocation-only) reads Ready in the list. Power words come from the same table. The one shared test,
`ui/provider/src/wording.test.tsx`, renders this plugin's status for every
fixture in `ui/shared/wording-fixtures.ts` next to the staff Machines page's
word; it lives in `ui/provider`, whose vitest config dedupes React so it can
render both plugins' components.

Status colours: amber for "check this" and red for a rejected request or an
unusable class. Ready is drawn in a neutral colour. Only Running, which needs
an observation that the server is on, and the drawing's lights are green.

### What a customer never sees

The name Fleet: it is an internal service. `src/customer-words.test.ts` checks
the customer words and the plugin's own text for it.

Fleet's condition messages are written for operators and can describe other
tenants' capacity, so the plugin never renders them: `toMachineDetail` drops
them, and conditions other than the four lifecycle ones are dropped too. Each
known condition reason maps to a short customer word in the shared wording
table (`ui/shared/wording.ts`, read by `reasonText` in `src/types.ts`), for
example `InsufficientCapacity` → "Waiting for capacity".
An unmapped reason shows a generic word ("In progress" or "Not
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
nor a MachineOffering publishes its locations yet. It allocates hardware only;
an operating system is installed afterwards, from the Machine's page. Creating a
Machine reserves nothing: it lists as Waiting for capacity or Pending until
Fleet assigns a server.

**Deploy machine** (or a profile card, which picks the profile) opens a dialog
that asks for a profile and location and a name, shows the profile's hardware
as one chip line, and says that the machine counts against the project's
machine quota. The line gives no count: the plugin has no quota read until
the portal SDK's `useResourceQuota` reaches plugins. No availability word is
shown (decision D17): it waits for the server summary to reach customers.

**Power on** / **Power off**, in the Power menu of a Machine's page, sets the
Machine's persistent `spec.powerState` with a JSON merge patch after the user
types the Machine's name, as `datumctl metal machines power` does. It offers
Off when the Machine is on or was asked to be, On otherwise, and shows only
for a Machine with a server, in a class whose `access.powerControl` is true,
that is not releasing and was not taken back. **Restart** is there too while the
server is observed on. The page then shows the requested power in amber until
Fleet reports it. In fixture mode the reported power follows a few seconds
later.

Under the name, and in the power dialog, the page says where a power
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

**Console** is not offered until the brokered session API exists
(`docs/enhancements/metal-cli`).

**Release**, in the More menu of a Machine's page or as a row action in the list,
uses the same icon in both places and deletes the Machine after the user types
its name. Fleet's finalizer keeps the Machine, listed as Releasing, until
cleanup finishes; then it disappears and the page shows it as not found.
Release is hidden on a Machine that is already releasing. It stays offered
during an install. While a server job is queued or running, the dialog adds that
the release waits until the install ends, on the Machine's page and in the list.
When a dialog opened from the Power or More menu closes, the focus returns to
that menu's button.
Fleet waits until every install on the server has ended, then wipes the server
(`internal/allocation/release.go`).
In fixture mode a released Machine stays Releasing until the page reloads.

### Installing an operating system

The **Operating system** slot shows where the Machine's installs stand. The
logic is in `src/installs.ts`; every word is in `ui/shared/wording.ts`.

**The page offers no installs today**; see "Installs are off" below.

| State | The slot shows | Button |
| --- | --- | --- |
| No server | No slot: the server card says there is none, or that one is on its way | None |
| Server taken back before an install ran | "The provider took the server back before the install started. Nothing was installed. To install, use another machine." | None |
| Not installed | "Install an operating system to start using it", or "Not installed" when no install is offered | Install operating system |
| Allocation-only | "Operating system installs aren't set up for this server yet. Contact support." | None |
| Release not confirmed | "This machine is still being released, so nothing can be installed on it." | None |
| Existing system | "Existing system" | None |
| Disk changed | "The disk may have been changed." | Install operating system |
| Waiting | What it waits for, and the time so far | Cancel, until a server job exists |
| Accepted, no step reported | "Install of … accepted", the time so far, and "Progress is not shown; it may already be running." | None |
| Installing | The image, and the time so far | None |
| Installed | The image, the date and the `ssh` command. Without a known address, the user only | Reinstall |
| Failed | What happened, and whether the disk may have changed | Try again |

- **Install operating system**, **Reinstall** and **Try again** open one dialog: an image, one to
  five SSH public keys, and the Machine's name to confirm that the disk is
  erased. Reinstall and Try again fill in the last image and keys. Each creates
  a new Installation. `spec.expectedPredecessor` names the Machine's
  `status.currentInstallationRef`, or is `None`, as read when the dialog
  opened, so Fleet refuses the request if another install finished since.
- An Installation names its Machine and can't name its UID. So the dialog reads
  the Machine again just before it sends the request, and sends nothing when
  another Machine has taken the name, when the Machine can't take an install any
  more (it is being released, lost its server or runs an existing system), when
  the read fails, or when the dialog was closed meanwhile. Fleet refuses
  an install asked for during a release or older than its Machine. A Machine
  recreated between that read and the request is still not noticed.
- The dialog offers only images that are Available, list `NoCloud` in
  `bootstrapFormats` and name a `loginUser`. Without one it says so, and Install
  stays off.
- Each line of the keys field holds one key. The form refuses what the CRD and
  `internal/sshkeys` refuse, such as an RSA key outside 2048 to 16384 bits, a
  second key on a line, an entry over 4096 characters, or keys that come to more
  than 8192 characters together. Only Fleet checks that an ECDSA point is on its
  curve.
- A private key is removed from the field as soon as it is entered, before the
  form reads it, and the page says to replace it. Public keys on other lines stay.
- The request sends the keys with `spec.bootstrapConfigRef.name:
  ssh-authorized-keys`, because the CRD refuses either without the other. A
  refusal shows in the page's own words, and the API's text is dropped.
- **When an install is offered.** Install, Reinstall and Try again show only
  while the Machine's Bound condition is True, and never on one that is
  releasing, allocation-only, an existing system or without its server. An open dialog closes when
  that changes. Cancel shows on an install that waits, bound or not, unless the
  Machine is releasing. While the installs can't be read, only Retry shows.
- **Existing system.** Fleet took the server over with a workload it did not
  install, which an install would erase. Fleet says so with the Ready reasons
  `Adopted`, `AdoptedUnobserved` and `AdoptedNetworkNotAttached`, but only once
  the server is bound. That is why nothing is offered before.
- **No server.** Without a binding the slot shows no earlier install or login,
  only one that waits, runs or ended because the server was taken back
  (`ServerTakenBack`). Fleet can end an install so before the Machine itself says
  `ReclaimedByProvider` or `RecoveredByStaff`, so the slot goes by the install
  too. It shows the newest such install, and says nothing of earlier ones: their
  disk is no longer this Machine's. If the one shown may have changed the disk,
  the slot says so and never that nothing was installed. With none of these, the slot is hidden, unless the
  installs can't be read, which it says with Retry. A Machine being released keeps its last state,
  unless it was refused, or its server was lost or taken back. `CustodyLost`, a rejection, a take-back
  and a release replace the Ready reason that marked an existing system, so the page then says
  nothing of the disk without an Installation record.
- **Being released.** Once a deleted Machine's release starts, Fleet gives the
  Ready reason `Releasing`, `ReleaseBlocked` when the release cannot go on, or
  `ReleaseUnproven` when it can't show that nothing ran on an allocation-only
  server. The reason replaces `AllocationOnly` and the ones of an existing
  system, so the slot never says "Not installed" or "Existing system". It says
  that the machine is being released. For `ReleaseBlocked` it says instead that
  the release is blocked and to contact support, also beside an install on record
  and when the server was lost. The status reads "Releasing" for all three. An
  install that is on record still shows, with its login.
- **Disk changed.** Only a refused second install is left, and the run before it
  may have changed the disk. The slot never says "Not installed" then.
- After a reinstall the slot adds `ssh-keygen -R <address>`, because the
  server's SSH identity changed. After a failed reinstall it shows the old login
  only when no attempt since may have touched the disk. Fleet writes only the
  user when it can't confirm the address. The slot then names the user, says the
  address isn't known, and shows no command, because Fleet never adds the
  address later. A user name that isn't plain, or an address that isn't an IP
  address, is never shown.
- **Matching.** Installations outlive their Machine and names are reused, so the
  card matches `status.machineUID` to the Machine's UID. While that is empty it
  matches by name, and ignores an Installation older than the Machine.
- **Two at once.** The slot shows the install that runs. The other appears as a
  note under it, waiting or refused, never as "Install failed".
- **Cancel** deletes the Installation, only if it hasn't changed since the page
  read it. Fleet creates the server job just before it writes status, so a
  cancel can still come too late.
- **Power on**, **Power off** and **Restart** are off while an install runs.
- **Polling.** The page reads the project's Installations every 10 seconds, or
  every 3 seconds while one of this Machine's waits, runs or has just finished.
  The interval grows with the number of pages, as for the other lists.

**Installs are off.** `INSTALLS_OFFERED` in `src/install-switch.ts` is `false`.
Set it to `true` only once production and staging both run a CRD and a manager
that include [#881](https://github.com/datum-cloud/fleet/pull/881) and
[#892](https://github.com/datum-cloud/fleet/pull/892). An API or manager without
#881 refuses every install the page asks for.

While it is off, the page has no Install, Reinstall or Try again. An empty
Machine and an allocation-only one say "Operating system installs aren't
available yet.", and no text says to install. Installs already on record still
show, and one that waits can still be cancelled.

The table and rules above describe the page with installs on. The tests cover
both settings, whatever the constant is. The plugin creates with
`fieldValidation=Strict`, so an API without either field refuses the request
with a 400 rather than dropping the keys.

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

The Fleet CRDs are on staging, but reading them needs a Bare Metal role.
`pnpm build:fixtures` sets `VITE_FLEET_FIXTURES=true` and builds with
`--mode fixtures`; any other build or dev server with the variable set fails.
In such a build `useMachines` returns the
synthetic Machines in `src/lib/fixtures.ts` instead of calling the project
control plane: one Ready, one waiting for capacity, one releasing, one still
connecting a second interface, and one with an install running
(documentation-range addresses). `src/lib/install-fixtures.ts` adds one Machine
for each other state of the Operating system slot, named `os-` and the state, servers with 0, 1, 12 and 24
drives (`drives-<count>`), and Machines without a server (`awaiting-delivery`,
`custody-lost`, `rejected`). An install requested in fixture mode finishes in about 25 seconds. The project named `no-images` has no images, so its dialog
shows that state. Machines and installs made in fixture mode are kept in memory
until the page reloads. They follow Fleet's standalone fixtures and the statuses its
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
