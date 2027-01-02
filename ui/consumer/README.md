# Bare Metal consumer portal plugin

A [cloud-portal](https://github.com/datum-cloud/cloud-portal) plugin for a
project's machines. It is a Module Federation remote: the portal fetches
`plugin-manifest.json` and `remoteEntry.js` server-side and mounts the pages at
`/project/:projectId/services/<slug>/`. The **Machines** nav item opens the
list; the layout follows network-services-operator's NLB pages.

- **Machines** (the mount root) lists the project's Machines: name, status,
  operating system, hardware profile, location, power and creation time. The
  profile's pinned cores and memory are in its tooltip. An **Address** column
  (the first interface address, the rest behind "+N") appears only when some
  Machine has an address. The status is the one the Machine's page shows,
  without the power, which has its own column. A settled operating system is cut
  at 11rem with an ellipsis, and its tooltip names the image. Search matches the
  statuses shown and the addresses. **Status**, **Location** and **Class**
  filters (datum-ui `DataTable.SelectFilter`) offer the values the rows show.
  The table is as wide as its columns and scrolls when the page is narrower. The
  table shows 50 machines a page, with a pager when there are more. Under the
  table, **Available to deploy** shows a card for each profile the project can
  deploy in each Location its class has servers in (each card is a datum-ui
  Button that opens the deploy dialog), and a muted, disabled card for each
  class that isn't usable yet or has no servers, with the reason in its
  tooltip. A class published from another project (with `spec.source`) is
  read from `status.resolvedClass` and stays unusable until Fleet resolves it;
  the project's own class is read from its spec. A project with no Machines gets
  one of the [empty states](#a-project-with-no-machines) instead.
- Each name opens the Machine's page (`:machineName`); see
  [The Machine's page](#the-machines-page).

The header's **Deploy machine** button shows only when there is something to
deploy. It stays hidden while the catalog is first read, and when it can't be
read. The header keeps the button's height, so the table doesn't move when the
button appears. A failed refresh keeps the last catalog, and the button with it.

### A project with no Machines

Datum assigns servers to projects, so the page never suggests that people can get
one by themselves.

| State | The page shows |
| --- | --- |
| The list, or the catalog of an empty project, is still loading | A skeleton |
| Nothing to deploy: no class, or none that is ready and has servers | "This project has no machines yet. Datum assigns servers to each project." and a docs link, with no Deploy button |
| Hardware to deploy | The Deploy button, a small docs link and the profile cards |
| The catalog couldn't be read | The same card as nothing to deploy, plus "Couldn't check for hardware to deploy." with Retry. A 403 is an answer, so it adds nothing |
| The list is refused (403) | "You don't have permission to view this project's machines. Ask an organization owner for access." and a docs link |
| The list couldn't be read | "Couldn't load machines", with Retry |

The docs address is one constant, in `src/lib/docs.ts`. It is the docs home until
the bare metal page is published.

### The Machine's page

From the top:

1. **Name, status and actions.** One status chip, then the location, and
   "Releasing since" while the Machine is released. **Power** and **More**
   (Release) are menus.
2. **Server.** A drawing of the server's front with one bay per reported drive
   (up to 24), lit only while the server is observed on, then its processor,
   memory, storage and network. Nothing is guessed: a part that is not reported
   says so, "NVMe" needs the interface or every drive's name to say it, and no
   port speed is shown unless one is reported. Before a server is assigned the
   figures are what was requested. The card also says what a Machine waits for,
   with the time since it was created, or why it was refused and what the customer can do:
   release the Machine or contact support. Only a Machine that is pending,
   waiting or awaiting delivery has a server "on its way"; one that was taken
   back, rejected or lost its server (`CustodyLost`) does not. The network
   figure counts the ports with a network attached.
3. **Network** and **Storage**, side by side on a wide screen and stacked on a
   phone, only while the Machine has a server. Network first lists the server's
   own addresses (`status.addresses`) bare, with Copy: the primary first and
   marked Primary, then public before private space (RFC 1918, shared address
   space and IPv6 unique local), which is marked Internal. A `/32` or `/128`
   that is not the primary is a routing loopback and is left out, unless no
   address is primary. Then it lists each port the server reported, joined by
   name to `status.network.interfaces`: its speed as a rate (`25G` reads 25
   Gb/s), and the network attached and its addresses with Copy, the external
   ones marked Public. A port with no network attached shows only its name. Only
   a port whose attach conditions (`Allocated`, `Prepared`, `Programmed`) are
   not all True is marked, "Connecting" or "Not attached", with a fixed sentence
   for the first one not done in its tooltip.
   Opening a row shows its MAC, MTU, gateways, routes and DNS servers. Storage
   lists `status.storage.drives` in bay order with the shared `DriveRow`: size
   and type, "Boot disk" on the drive an install writes, and each drive's erase
   during a release. No other drive carries a label.
4. **Operating system**, one slot for the next step: see
   [Installing an operating system](#installing-an-operating-system).
5. **Power and cooling**, only while the Machine has a server, and the same
   whether it is on or off. **Power draw** and **Fan speed** are empty boxes that
   say "Metrics coming soon", because no customer can read either metric yet. See
   the [telemetry plan](../../docs/enhancements/hardware-telemetry/consumer-integration.md).
6. **Details** and **History.** Details has the machine type, class, power,
   location and creation time. It adds an accepted profile that differs from
   the request, and GPUs. The processor is only in the server card, the ports
   and drives only in their cards. Power is the
   shared power reading described under [Power](#power).
   Without a server no power state shows, here, in the server card or in the
   list, even if Fleet still reports one. History is the platform's Activity
   feed (datum-ui `Activity`, which the portal shares lazily), compact under day
   headers, with the entries about the Machine or one of its installs since it
   was created, at most 30 days back. The sentences are the ones Fleet's
   ActivityPolicies write. Each operation is one row: an install's request folds
   into its result, which already names the requester and adds an outcome other
   than success ("· Install failed"), and a release reads "You released web-1".
   The customer's own entries read "You", from the `currentUser` the portal
   passes. A Machine name opens its page; a row and **View all activity** open
   the project's Activity page.

The chip says **Running** only when a current power reading says on and the
Machine's OS status is Installed, **Ready for an operating system** only when
the page offers a first install, **Installing** while one runs, and
**Preparing** while Fleet prepares the server. Any other Machine with a server
reads **Assigned · on** or **Assigned · off**, from the power reading, or
**Assigned** when there is no current reading. The page never says Ready there,
because nothing may be able to run on the server. A Machine without a server, or
being released, keeps its status word, or **No server assigned** when Fleet lost
it.

Status words come from the shared staff and customer wording table in
`ui/shared/wording.ts`, so a Machine reads the same here as the customer word
on the staff Machines page: Pending, Waiting for capacity, Preparing, Ready,
Releasing, Taken back or Rejected. A Machine that holds its server shows its
page's status instead, in the list too: Running, Installing, Ready for an
operating system or Assigned. The list reads the project's installs for that, as
the page does, and offers no first install while they can't be read. Power
words come from the same table. The one shared test,
`ui/provider/src/wording.test.tsx`, renders this plugin's list status for every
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
Machines are read every 30 seconds, or every 9 while one is changing. The list's
installs are read the same way at 10 seconds, and no longer once the project
refuses them. The catalog counts the longer of classes and profiles. A Machine's
own page always uses 10 and 3 seconds. Coming back to the tab reads the Machines
at once, and so does each deploy, release, power change and restart, whose
dialog closes without waiting for it. When a refresh fails, the page keeps what
it last read and says it couldn't refresh it. A 403, or a 404 on a Machine's
page, replaces it.

Deploying creates a Machine in the `default` namespace for the chosen class,
profile and location, with its power unmanaged. Every choice names its class,
profile and location. Each class is offered in the Locations its
`status.resolvedClass.locations` lists, where its offering has servers this
project could get. A class that lists none offers nothing. It allocates hardware
only; an operating system is installed afterwards, from the Machine's page.
Creating a Machine reserves nothing: it lists as Waiting for capacity or Pending
until Fleet assigns a server.

**Deploy machine** (or a profile card, which picks the profile) opens a dialog
that asks for a profile and location and a name, shows the profile's hardware
as one chip line, and says that the machine counts against the project's
machine quota. The line gives no count: the plugin has no quota read until
the portal SDK's `useResourceQuota` reaches plugins. No availability word is
shown (decision D17): it waits for the server summary to reach customers.

### Power

**Power on** / **Power off**, in the Power menu of a Machine's page, sets the
Machine's persistent `spec.powerState` with a JSON merge patch after the user
types the Machine's name, as `datumctl metal machines power` does. It offers
Off when the Machine is on or was asked to be, On otherwise, and shows only
for a Machine with a server, in a class whose `access.powerControl` is true,
that is not releasing and was not taken back. **Restart** is there too while a
current reading says the server is on. While the setting is Off, Restart is
off and the menu says "Power is set to Off. Power on first.", because Fleet
refuses a restart then. In fixture mode the reading follows a
few seconds later.

The list, the Details card and the line under the name draw the reading with
the shared `PowerReading` (`ui/shared/ui`), from the readers in
`ui/shared/machine-status.ts`:

- **On**, **Off** or **Unknown**, with how old the reading is. A reading older
  than ten minutes keeps its value, muted with a clock mark, and counts as no
  reading for Restart, the chip and the drawing's lights.
- **Powering on** or **Powering off**, with a spinner, only while Fleet's
  `status.power.pendingSince` says the setting is not reached. A setting that
  differs from the reading without it is not pending: other work may hold the
  server. After ten minutes it turns amber.
- The `PowerRequestFulfilled` condition's message, as Fleet wrote it, once a
  pending setting is slow, when a request is held or ended without effect,
  and in the power dialog.

### Console and release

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

The **Operating system** slot shows the Machine's `status.operatingSystem`,
which Fleet's OS projector writes, with the shared readers in
`ui/shared/machine-status.ts` and components in `ui/shared/ui`. The
Installations it names add the login, the steps of the install that runs and
how the last attempt ended. The plugin keeps no list of reasons or advice: every
sentence besides the state, result, step and disk labels is the API's, as
written. The logic of what to offer is in `src/installs.ts`.

| OS status | The slot shows | Button |
| --- | --- | --- |
| None, no server | No slot: the server card says there is none, or that one is on its way | None |
| None, allocation-only | "Operating system installs aren't set up for this server yet. Contact support." | None |
| None, with a server | "This server's operating system isn't known yet." Fleet withholds the status while it can't tell what the disk holds, such as during a recovery | None |
| Not installed | "Install an operating system to start using it", or "Not installed" when no install is offered | Install operating system |
| Existing system | "Existing system" | None |
| Waiting | The image, the Ready condition's sentence, the time so far and the five steps to come | None |
| Installing, Reinstalling | The image, the time so far and the five steps, with the server's last report, the deadline and the stalled marker. Before the first step, the Ready condition's sentence. A reinstall of the same image says "1 Dec → 15 Dec build", of another "Replaces Debian 12" | None |
| Installed | The image, its build ("15 Dec build", the exact image in its tooltip), when, and, for an install with SSH keys, the `ssh` command. Without a known address, the user only. Without an image, build or time when Fleet can't name the install that put it there | Reinstall |
| OS unknown | An amber chip: an attempt may have changed the disk | Reinstall |
| Erasing | The time so far and the four erase steps from `status.release.erase.step`, then "Disks erased" only once the step is gone and every drive reads Erased | None |

The state is a heading when settled, and a chip only for work under way and
for OS unknown. When the newest attempt since the current system ended without
success, a panel under the state says how, once: the ending, coloured by its
result (red only for Failed), the image and when; then rows for the cause, as
the API wrote it (the sentence says whose side it is on, so the side label is
not shown again), the disk, and Next; then that attempt's steps, with a failed
step red and an interrupted one under a neutral stopped mark. Next holds one
thing: Try again when `outcome.retry.safety` is `Safe`, otherwise the reinstall
or install, with one muted line built from `retry.reason` saying why it is not
Try again. A cancelled
attempt has no panel. Only when that Installation can't be read does a marker
beside the state say the ending instead (**Last install failed** and so on).

- **Install operating system**, **Reinstall** and **Try again** open one dialog:
  an image, SSH public keys, and one line saying what happens to the disk.
  There is no name to type. A first install "Installs to the 960 GB NVMe boot
  disk", from the drive the Machine reports as its boot disk. A reinstall's line
  is amber: "Replaces Debian 12 (1 Dec build) and erases the 960 GB boot
  disk", or "Erases whatever is on the 960 GB boot disk" while the OS is
  unknown or installed without a named install, and its button is a danger button. "Other drives are left as they
  are" follows on a server with more drives, and "Powers on to install, then
  turns off again" while power is set to Off. Reinstall and Try again fill in
  the last image and keys. Each creates a new Installation.
  `spec.expectedPredecessor` names the Machine's `status.currentInstallationRef`,
  or is `None`, as read when the dialog opened.
- **The command line's checks.** `cmd/datumctl-metal` checks a request before
  it sends one, and the API does not make all of these checks, so the dialog
  makes them too. Just before it sends, it reads the Machine and the project's
  Installations again, and sends nothing when:
  - another Machine has taken the name;
  - the Machine can't take an install any more, because it is being released,
    lost its server or runs an existing system;
  - its current install or OS state changed since the dialog opened;
  - another of its installs hasn't ended (named by its image, never its id),
    which Fleet would otherwise queue behind it;
  - either read fails, or the dialog was closed meanwhile.

  An Installation older than its Machine is refused by Fleet. A Machine
  recreated between that read and the request is still not noticed.
- **One request.** The dialog picks the Installation's name when it opens, the
  Machine's name and five random letters, rather than `generateName`. The
  button is off while a request is in flight. When the API says the name exists,
  or a request whose answer was lost is sent again, the dialog reads that
  Installation: the same request counts as done, and another says so.
- **Images.** The dialog offers the images whose `Available` condition is True
  and that have `status.resolved`, as the command line does, labelled by their
  display name, or their own name without one. Two of one label add the build
  ("Debian 12 · 15 Dec build"). Without one it says so, and the button stays
  off.
- **SSH keys.** An image that takes keys (`NoCloud` in `bootstrapFormats` and a
  `loginUser`) needs one to five keys, or the choice of **No SSH key**, so that
  none is left out by accident. An image that takes none, such as Talos, shows
  no keys field and sends none.
- Each line of the keys field holds one key. The form refuses what the CRD and
  `internal/sshkeys` refuse, such as an RSA key outside 2048 to 16384 bits, a
  second key on a line, an entry over 4096 characters, or keys that come to more
  than 8192 characters together. Only Fleet checks that an ECDSA point is on its
  curve.
- A private key is removed from the field as soon as it is entered, before the
  form reads it, and the page says to replace it. Public keys on other lines stay.
- The request sends the keys with `spec.bootstrapConfigRef.name:
  ssh-authorized-keys`, because the CRD refuses either without the other. With
  keys it is sent first as a dry run, so the admission webhook checks them
  before anything is stored. Every create uses `fieldValidation=Strict`, so an
  API without either field refuses the request rather than dropping the keys.
  A refusal shows in the page's own words, and the API's text is dropped. A 403
  says the customer can't install on the Machine.
- **When an install is offered.** Install, Reinstall and Try again show only
  while the Machine's Bound condition is True, and never on one that is
  releasing, allocation-only, an existing system or without its server, and
  never while an install waits or runs. **Try again** shows only when the failed
  attempt's `outcome.retry.safety` is `Safe`; otherwise the page offers a
  reinstall, or a first install on an empty disk. An open dialog closes when
  that changes. Nothing is offered while another install of the Machine hasn't
  ended, nor a first install while an earlier one reads Ready without being
  current. While the installs can't be read, the slot keeps the OS status and
  shows only Retry.
- **Existing system.** Fleet took the server over with a workload it did not
  install, which an install would erase. Fleet says so with the Ready reasons
  `Adopted`, `AdoptedUnobserved` and `AdoptedNetworkNotAttached`, but only once
  the server is bound. That is why nothing is offered before.
- **No server.** Fleet writes no OS status while the Machine holds no server,
  or holds one only as an allocation, so the slot is hidden there. An install
  that waits for a server still shows in History.
- **Being released.** A deleted Machine reads Erasing while its server is
  erased, with no login. For `ReleaseBlocked` the slot says instead that the
  release is blocked and to contact support, also when the server was lost. The
  status reads "Releasing" for all of them.
- After a reinstall the slot adds `ssh-keygen -R <address>`, because the
  server's SSH identity changed. After a failed reinstall it shows the old login
  only while the OS status is still Installed. Fleet writes only the
  user when it can't confirm the address. The slot then names the user, says the
  address isn't known, and shows no command, because Fleet never adds the
  address later. A user name that isn't plain, or an address that isn't an IP
  address, is never shown.
- **Matching.** Installations outlive their Machine and names are reused, so the
  card matches `status.machineUID` to the Machine's UID. While that is empty it
  matches by name, and ignores an Installation older than the Machine.
- **No Cancel yet.** Deleting an Installation stops nothing once Fleet has
  queued its server job, and records no result. Cancel waits until Fleet can
  cancel a waiting install at a safe boundary
  ([#1090](https://github.com/datum-cloud/fleet/issues/1090)).
- **Power on**, **Power off** and **Restart** are off while an install runs.
- **Polling.** The page reads the project's Installations every 10 seconds, or
  every 3 seconds while one of this Machine's waits, runs or has just finished.
  The interval grows with the number of pages, as for the other lists.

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
drives (`drives-<count>`), `network-waiting` and `network-failing` for a second port,
`release-erased` for a proven erase, `power-stale`, `power-pending` and `power-slow` for
the power reading, and Machines without a server (`awaiting-delivery`,
`custody-lost`, `rejected`). An install requested in fixture mode finishes in about 25 seconds. The project named `no-images` has no images, so its dialog
shows that state. These projects show the list's other states: `no-machines`, `no-offerings`,
`offerings-fail`, `no-access` and `machines-fail`. `nothing-to-deploy` has machines and no classes. Machines and installs made in fixture mode are kept in memory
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
