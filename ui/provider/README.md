# Bare Metal staff portal plugin

A [staff-portal](https://github.com/datum-cloud/staff-portal) plugin for the
provider project's Bare Metal resources (`metal.datumapis.com`). It is a Module Federation remote: the
portal fetches `plugin-manifest.json` and `remoteEntry.js` server-side and
mounts its pages under `/plugins/<slug>/`, with one **Infrastructure** item under
Operations in the navigation. The plugin draws no navigation of its own. Its
`portal.nav/platform` entry declares `items` for staff-portal to nest under
**Infrastructure** in its Operations rail, which makes Infrastructure a
collapsible parent with four children: **Sites** (the mount root, first so
that a host opening the entry at its first child lands on the same page as the
entry's own path), then in lifecycle order **Inventory**, **Offerings** and
**Machines**. Hardware models (Manufacturers and Device types) are a
category group on Inventory, and Hardware profiles are a tab on Offerings.
Each page keeps its own route, so links and deep links reach it directly;
the old **Catalog** (`catalog`) and **Profiles** (`profiles`) paths stay
mounted and redirect to
`inventory?kind=Manufacturer` (keeping a given `kind`, record and filters) and
`offerings?tab=profiles`. Offerings and Machines show their name as a
visible page heading with the page's action at the right end of the same row.
Sites, All servers and Operations keep their headings for screen readers only,
since the host's breadcrumb names them; they have no tab line and no Register
server button. Inventory keeps
its own category heading and category switcher. Page copy
follows the staff vocabulary in the asset-clarity proposal (§2): Planned slot,
Site, Hardware model, Hardware profile, Access grant, Qualify, Put up for sale
and Deliver a machine.

> [!IMPORTANT]
> The nested entries are proposed host behaviour, not implemented: they need
> staff-portal to support `items` on `portal.nav/platform` (see
> [Plugin sub-navigation](#plugin-sub-navigation-proposed-host-behaviour)).
> A host without that support strips the field and shows only the single
> **Infrastructure** entry, which opens Sites; the other pages are then
> reachable only by URL.

In operator text a server is the physical capacity, a Machine is the
customer's, a project reads "organization / project", and a server holding a
Machine reads **In use**; API phase names stay in popovers.

- **Sites** (the mount root, where the nav item points; its tabs and
  breadcrumb still say Servers) lists each physical
  server once, the first column headed Server. A server is a `default` Device
  that is a server, joined to the MachineCapacity that names it (its sale
  settings), or a MachineCapacity no listed Device backs
  (`lib/server-list.ts`). "Is a server" is the Device's effective function
  (`serverDevice`, the page's port of `IsServer` in
  `internal/api/inventory/v1alpha1`, which the server status projector calls),
  or a MachineCapacity naming the Device; the Devices list's All servers filter
  uses it too. Each server's Stage and health are Fleet's `ServerStatus`. A
  planned slot has no Device and so no summary: its row keeps the slot's own
  Delivered state (Awaiting delivery, Arrived, Identity incomplete, Mismatch), Attach server and the
  hardware-model filter, and has its own filter group beside Stage and Health. Inventory › Facilities and Sites show a Servers count beside Devices, by
  the same test. A server Device with no
  MachineCapacity reads **No sale record**, with its next step (Register
  server, or what blocks registration) on its Device page. Its row menu offers
  only Qualify, and only where the server can be qualified. A MachineCapacity with no Device carries a **No device record** badge
  whose popover says why. Two MachineCapacities naming one Device (admission
  refuses this) show as that Device's one row, as Fleet's summary reports it.
  When the Device list cannot be read the page says so and lists
  MachineCapacities alone; a pool or namespace view always lists
  MachineCapacities alone. The search box matches names, serial, asset tag,
  BMC address, place and customer project. `project`, `pool` and `namespace`
  come from other pages' links; `server` narrows the list to one server by a typed key:
  `device:<namespace>/<name>` for a server with a Device (the Devices list's
  Sale column links here), `capacity:<namespace>/<name>` for a
  MachineCapacity with none. The two never match each other, so a
  MachineCapacity that shares a Device's name never opens from that Device's
  link. The search box keeps its own text and writes `q` once typing pauses
  (see "Search boxes" below). Each row shows Fleet's summary of the server
  (`ServerStatus`, written by the server status projector; see
  [server-status.md](../../docs/development/server-status.md)): its stage
  (Planned, Received, Racked, Reachable, Qualified, Offered, In use,
  Releasing or Retired) and a health badge (OK, Needs action or Unknown). The
  plugin computes no verdict of its own. The badge is a button that opens a
  popover, by tap, click or keyboard, with the summary's sentence, the next
  step, who holds the server and the reason codes behind a Details
  disclosure, closed by default. A summary that is missing, unreadable or
  older than two minutes reads Unknown, never the server's last state. A next
  step links to the Device's Hardware tab. At 480px and below
  the table keeps every column and scrolls sideways inside its frame, by
  touch, never the page: Server (with its row menu, pinned on the left), Stage
  and Project (the reservation's project, or the project of the Machine using
  an unreserved server) share the screen's width and wrap, so nothing needs
  scrolling to read them; the rest are a swipe away. A Location column (`spec.locationRef`) appears only when the
  listed servers are in more than one Location, a server without one counting
  as its own, and no server's facility is known (the Server cell then says
  where it is). A server without a Location is never given to a new Machine: Fleet
  reads it Qualified and Needs action, Reserve is unavailable, and its
  menu offers **Set Location**, a dialog with the provider project's usable
  Locations (one: a one-click confirm; several: one select; none: one blocked
  line), written as a merge patch guarded by the `resourceVersion` read. The
  Device page's Location fact opens the same dialog as Change. With no server
  registered yet the page shows one line, "No servers registered yet"; a
  server is registered from its Device's record in Inventory. A table that scrolls
  sideways fades its right edge into the card colour only while columns are
  off screen. Row menus, state marks and select options are at least 36px
  targets (44px on a coarse pointer). A verified host session can
  **Register server** from a Device's record in Inventory (its Usage facts,
  for a server no sale record names yet): one existing `default` Device as capacity named for its DeviceClaim, the slot.
  The dialog lists only servers (Devices with a BMC endpoint) that no
  capacity names yet, registrable ones first, searchable by name, site and
  model; the rest say what to fix. With nothing to pick it shows one line in
  place of the list, and Register stays off: "No servers yet. Add one with
  its BMC address in Inventory." or "Every server is registered. Add new ones
  in Inventory." (Inventory links to adding a Device), or, when inventory or
  the registered servers cannot be read, the reason with **Read again**.
  Staff pick an existing pool or name a new
  one, written as the `fleet.datumapis.com/capacity-pool` label. Every server
  is registered in a Location (`spec.locationRef`) of the provider project
  that is not being deleted or Ready False: the only one silently, one select
  when there are several, and with none, one line in place of the list.
  Selection retains the exact Device UID/resourceVersion; the named reference
  is immutable. Registration is Disabled/Retain with cleaning explicitly
  unconfigured, without class assignment, allocation, preparation or positive
  readiness. The capacity name is the DeviceClaim's, so a slot has at most
  one capacity, and a Device backs only its own slot's. The server enforces permissions and checks live Devices for
  duplicates. Unknown completion blocks retries in the form and never deletes
  capacity to roll back. See the [registration contract](../../docs/development/inventory-capacity-registration.md).
  Each row's menu (a real menu: arrow keys, Escape) lists **Reserve** for a
  server Fleet reads Offered and OK, **Edit reservation** and **Release reservation** for any
  reserved one (also while a Machine runs on it), and Delete; an action that
  does not apply now is listed
  disabled with its reason under it, and Delete is disabled while a Machine
  holds, allocates or releases the server. Reserve, Edit reservation, Release
  reservation and Take server back are disabled, with the reason, for staff
  without the
  [reserve permission](../../docs/development/inventory-capacity-registration.md#reservation-permission),
  while it is being checked and when it cannot be checked. So is Delete on a
  reserved or adopted server, because it ends the reservation. Reserve and a move in Edit make the
  chosen project able to use the server in one step: when no reserved-only
  MachineOffering (`spec.capacity.reservedOnly: true`) selects the server,
  they first create `<pool>-reserved` for its pool with the provider profiles
  its hardware fits (power control on, no console, no custom profiles), or add
  those profiles to the reserved-only offering that lacks them; then they
  write `spec.reservedFor` guarded by the `resourceVersion` the dialog read
  when it opened. "Already exists" for that same reserved-only offering counts
  as created. A server that fits no hardware profile blocks Reserve with a link to
  Hardware profiles; unreadable offerings or profiles block it too. Save stays off
  until the reads answer, and the dialog closes only after a write. When the
  read shows another reservation than the row did, Reserve becomes Change and
  names the holder. A 409 says "Changed by someone else. Reloaded." and
  rereads. Reserve then creates the project's Machine on the server, as the
  signed-in staff member: it waits (at most 30 seconds) for the offering's
  `status.reservations` to show the class published in the project, and
  creates a Machine in `default` with the reserved-only class, a profile the
  server fits and the server's own Location; nobody chooses one. Save waits
  for the chosen project's Locations; when it has none of that name usable,
  the dialog says so in one line and writes nothing. Reserve stays off until
  a project is chosen. The
  name comes from the server's records alone (its Device's display name,
  else the capacity's name), so two flows for one server pick the same name.
  The project's Machines are read again right before the create; a Machine
  already bound to the server, or one of the class already waiting in the
  project, is not duplicated, and a name already taken gets a short suffix.
  Each dialog is its title, the Project select (Reserve and Edit), the choice or switch where one
  applies, one sentence and the footer; it repeats neither the row's state
  badge nor its holder.
  Each dialog says what its write does in one sentence, from the live server
  and allocations and true for what is chosen, naming no class or offering:
  Reserve "Only <project> can use this server, and gets a Machine on it.";
  Release with nothing on the server "No Machine is on this server, so it
  comes back now."; a Pending Machine "<Machine> in <project> is withdrawn
  before it starts." (whatever is chosen); a Releasing one "<Machine> is
  already being released." The page says "Reserved <server> for <project> and
  created Machine <name>." When the Machine cannot be created the reservation
  stays and the line says why, with **Deliver a machine** to try again. While a
  Machine runs on the server that taking it back would reach, Release and a
  move in Edit offer two choices instead of a sentence, each with its own:
  **Keep the Machine running** (the default unless take back is stored,
  "<Machine> keeps running; the
  server comes back once it is released." or "…; <project> gets the server
  once <Machine> is released.", and the move creates no Machine) or **Take
  the server back** ("<Machine> in <project> loses this server now.",
  pre-selected when the stored choice is take back), whose
  button turns destructive: "Release and take back" or "Move and take back";
  otherwise "Release" or "Move". Reserve and an Edit that keeps the project
  carry instead one switch, **Take the server back when the reservation
  ends**, for later; Edit then says "Nothing changes now." The switch is the
  design system's, labelled by its whole 44px row, and the choices are its radio
  group; the states of both come from the plugin's own CSS (`.fleet-switch`,
  `.fleet-choice`), since the host lacks those utilities. Either is written as
  `spec.reservationReleasePolicy` (`Retain` or `Reclaim`; absent reads as
  `Retain`) in the same guarded merge patch as the reservation, never a second
  write; a release or a move with no choice to make keeps the stored value.
  Reserve starts with the switch off and writes that, whatever an unreserved
  server has stored; Edit starts from the stored value. Edit pre-fills the
  holder; saving with the same project writes the choice alone, and Save
  stays off while nothing changed. Fleet's rule is level-based: with take
  back after the write, an Active Machine bound through a reserved-only
  offering whose project the reservation then does not name is taken back at
  once, whoever held the reservation before, so such an Edit says "<Machine>
  in <project> loses this server now." A write that takes back or withdraws
  has a destructive confirm button reading "<Action> and take back" or
  "<Action> and withdraw" (Reserve, Release, Move or Save); an Edit that keeps
  the project names it only when the edit itself causes it, so one that
  happens whatever is chosen (a Pending Machine of another project) leaves a
  plain **Save**. Opening a dialog
  reads the allocations again, and the button reads "Reading…" until they
  answer. When they fail, or do not answer within 15 seconds, also after a
  failed reread, the dialog says so with **Read again**, offers no choice and
  keeps any running Machine (a plain button). Reserve or a move creates the
  new project's Machine only when the server is known to come free: nothing
  bound, taken back, withdrawn or already being released. When the Machine
  on the server already belongs to that project it says "<Machine> already
  runs on this server for <project>." (or "already waits for this server
  in" while Pending), offers no choice and creates none. When the bound
  Machine differs from the one the row showed (also after a 409 reload) the
  dialog says so before any click. A move whose server is then free creates the
  new project's Machine like Reserve, waiting within the same 30 seconds for
  the old allocation to be Released; if it is not, the line says "the server
  was not free in time: Machine <name> still holds it" with **Create
  Machine**. Release creates and deletes no Machines. An unreserved server
  still running an Active Machine a reservation bound (released earlier
  keeping it running) offers **Take server back…**, red like Delete: the same
  dialog with no switch, the sentence and a destructive **Take back**,
  writing only the choice set to take back under the version guard; when the
  live reads show nothing to take back it says "Nothing would be taken back."
  and stays off. Every dialog's footer keeps Cancel first and the confirm
  second, side by side also on a phone (`.fleet-dialog`). A reserved row whose
  stored choice is take back carries a small mark after its project, with
  the reason in a popover; a row reserved for nobody shows no mark or hint,
  whatever is stored. While Fleet takes a server back its summary reads
  Releasing ("Being taken back from <Machine>…"); a refused take-back keeps In
  use, reads Needs action and says so. A write that stops after the offering says
  so in one line and is safe to retry. A reserved server its project cannot
  use (no Active access grant of an ordinary offering, no reserved-only
  offering with a fitting hardware profile) shows **Open to project**, which
  writes that offering and then creates the Machine the same way; when nothing
  would help, a warning says why. **Deliver a machine…** is also in the row menu, and
  in the project view's Machines table, of a reserved server with no Machine
  bound or waiting. Every write says
  what it did in one line above the table; failures stay in the dialog. The table shows the project
  each capacity is reserved for and the Machine bound to it, read from the
  provider's MachineAllocations; a staff member who cannot list them sees `?`.
  A row is named by its Device's display name and links to the Device; projects
  read "organization / project"; a name with no Device says why it is not a
  link. Resource names are the tooltips, and every
  write and link uses them; rows that share a name show their resource name
  after it. One cached Device list and one cached read per
  project and organization supply the names; a failed read keeps the resource
  name.
  See [reserved capacity](../../docs/development/device-custody.md#reserved-capacity-and-allocation-only-binding).
- **The Datum look** (proposal "Design system notes"). Fleet's staff pages share
  a few parts in `src/components/fleet-ui.tsx`, composed from datum-ui: the
  compact uppercase status pill, count chips, the panel with its head strip,
  the "Label: value" stat strip and the dashed placeholder that names the
  slice a missing field waits for (never a 0 or a green state). Status
  colours are fixed: OK and Free lime, Needs action amber, Failed red,
  Reserved and running info blue, In use navy on grey, Unknown grey. Lime is
  datum-ui's `--card-tertiary` token, which no datum-ui class uses yet, so
  `fleet-ui.css` carries that one rule.
- **One site** (`sites/:site`, the same page module) is everything recorded
  at a site. Fleet records a Site with the facilities it groups
  (`Site.spec.facilityRefs`), while racks, planned slots and placements name a
  facility, so the page key is a Site's record name and the page covers all
  of its facilities; a facility no Site groups is keyed by its own name. A
  facility card's title links here. The page opens with one header: the
  site's code large, then a muted line of the Location each facility names,
  its facilities (code, then name, each with its rack count when there are
  several) and its racks with their total height, and at the right
  **Elevations** (the rack's own when there is one, else Inventory's racks)
  and **Open in Inventory**. Racks, Servers and Other equipment are each a
  card with a heading and count; the cards carry the counts, so there is no
  separate line of them. **Racks** comes next and reads Site > Facility > Rack > Device
  (`lib/site-racks.ts`): a group per facility, a row per rack with its name
  and height, a bar of its units used, planned and not recorded with the
  same counts in words (the Rack page's own counts, `lib/rack-units.ts`; a
  unit no record names is never called free; the bar is one image whose
  label reads the counts), its Devices by kind as badges, and a link to the
  Rack page in Inventory for the elevation. The bar's colours are datum-ui
  theme tokens (`site-page.css`), so it reads in light and dark. A rack's row opens to its Devices, top of the rack first, with
  unit and face; Devices placed at the facility in no rack listed are the
  last row, **Unracked**. **Servers** is All servers pinned to the site's
  facilities: the pin is not written into the address and the Filter panel
  has no Facility field there. It has no view tabs (it always lists every
  view), no row selection or bulk actions, no Register server or Copy link,
  and no grouping by facility, even on a site with several facilities, since
  the page and its Racks section already split by facility; search, the
  other filters and the other groupings work as on All servers. Its search,
  Filter and Group by sit in one compact row at the right of the card's
  heading (search on a line of its own on a phone), with no stage strip. Its
  table has its own columns for staff supporting the customer on it
  (`CapacityTable` `layout="site"`, `lib/server-spec.ts`):
  **Server**, led by the power state the BMC last reported; **Hardware**, the
  hardware profile the server is expected to satisfy or matches (else its
  processor or GPUs, else its model). Until commissioning reports hardware,
  the match is on the processor and memory BMC discovery read, and the card
  tags it Matches per BMC. The name opens a card on hover, a click, a
  tap, Enter or Space: the profile, the model and height, and the hardware
  part by part with an icon each (GPUs, CPU, memory, drives by size and kind,
  network ports by speed), from the reported hardware else BMC discovery. The
  column is left out when grouped by hardware; **Where**, the rack and unit,
  linked to the rack's Elevation with the server selected; **Customer**, the
  organization then the project, each cut short past 12rem with the whole name
  in the tooltip, or Available or Not for sale when nobody holds
  it; **Machine**; **Address**, the Machine's primary address, read from the
  Machines of the projects using the site's servers; and **Status**, blank when
  the server is healthy and nothing runs on it, else the running operation or
  the health reason, with a fault or an issue also marked on the row's leading
  edge. Stage, Health, Serial, Offering, Operation and Next step are All
  servers' columns; the serial, the Machine's address and the organization stay
  searchable. A Site none of whose facilities is recorded pins a facility no
  server has, so its page lists no servers rather than the whole fleet. **Other
  equipment** lists every other Device placed at the site by its reported
  placement or planned slot (never by the name guesses the Servers list uses for
  a server's facility), one table at a time: a switch at the right of the card's
  heading picks an effective function (`lib/site-scope.ts`), Network, Power and
  Passive always (disabled at none) and Unclassified when any is, each with its
  count, and opens on the first with devices. Each row has its model, rack, unit
  and face where recorded; with several facilities each row also names its
  facility. Cabling, ports and power connections are left to the Device's
  Inventory record, which each row links to.
- **Sites** (slice P2; decision D14) is the plugin's root and its first rail
  item. **All servers** (`servers`) and **Operations** (`operations`) are pages
  of the same component with no rail item: the rail is Sites, Inventory,
  Offerings and Machines, and in-page links (a card's servers, a pool, a
  server row, the totals) open All servers. Sites has no tab
  line and no Register server button. An old address at the root that names
  a list filter, a view or a grouping (or `tab=all`) is sent to All servers,
  and `tab=operations` to Operations, so links made before still open. The
  pages draw no visible heading (the host's breadcrumb names them; an
  `sr-only` h1 stays for screen readers). A host that passes the page
  `contextBarSlot` (an element at the right of staff-portal's breadcrumb row)
  gets the page's totals there as muted "Label: N" pairs
  (`components/context-totals.tsx`): on Sites, the fleet's Total Sites,
  Total Racks and Total Servers; on a site's page, that site's Total Racks
  and Total Servers; on other pages, none. A total shows only once every
  collection it counts has been read: while one is loading, or when it is
  denied, that total is left out rather than shown as 0. Sites need the Sites
  and Facilities, racks the Racks, servers the Devices, planned slots and
  hardware models, and a site's servers also every placement collection that
  pins them to it. A host
  without the slot passes nothing, and Sites puts the fleet totals first, on a card of their own with
  when they were read at its right. The standalone harness puts the slot at
  the right of its page list. Then comes one control row, a full-width toolbar snug under the breadcrumb row on the card's colour with a hairline under it: View, Sort and Status as compact
  selects and a plain datum-ui search input, kept in the address as
  `overview`, `by`, `sort`, `status` and `site`. Then comes capacity by site
  as a grid of compact cards (or, with `overview=table`, a table by site,
  hardware model or offering, `by=model|offering`), and what is running now.
  The row and the grid are laid out in `fleet-overview.css`, which ships with
  the page, because the host lacks the plugin's responsive utilities: the
  controls are 32 px high (datum-ui's Select and Input have no size) and wrap
  only on a narrow screen, and the grid has three cards to a row when the
  content area is at least 1040 px wide, two from 600 px, else one; a long
  chip ends in an ellipsis inside its card. It follows the content width (a
  container query), not the window, so it reflows beside the host's
  navigation. The cards follow the site page's look: a rounded card with no
  dividers, the site code large with the name muted under or beside it, quiet
  label and value rows, and the stage counts as small muted chips. A card's
  head is the site code, name and status pill; the
  pill's tooltip, also read to screen readers, gives each health count ("2 OK
  · 1 Needs action"), and a Needs action pill opens those servers. A power
  line follows; then one row per fact: servers by stage, hardware models,
  offerings (where a server has one), racks with and without servers, and
  running work; then links to All servers, Elevations and Power feeds. Every
  number that links is a link to All servers with a facet filter, and each
  count is worked out by that same filter (`applyServerQuery`), so the link
  always opens exactly that many rows; the fleet-scale page test follows every
  link to check it. Rack counts are not server counts, so they do not link;
  the row's chevron opens the servers grouped by rack. Two facets serve it:
  **Capacity** (Free, Reserved, In use, Not ready, Retired; Not ready is
  Received through Qualified plus Releasing) and **Running now** (the
  operation holding a server). A facility card reads the facility's site,
  racks and recorded power feeds, with rated power at the 80% continuous
  limit; a facility whose feeds carry no rating says "Rating not recorded",
  never 0. Nothing is printed under the cards: what Fleet does not track yet
  (address, PUE, measured draw, devices by role, PDU and switch state,
  bandwidth) is simply absent. A server's facility comes from the first of:
  its reported rack or facility, its installation plan, the sale record's
  Location, its pool, then the Device's name or labels. A planned slot or
  planned capacity has no Device: its slot places it as an installation plan
  does (its facility, or its rack's), else its Location or pool, so it is
  listed and counted at its own site. It is no server in a rack yet, and while
  it waits for delivery it has no health and needs no attention. Servers nothing places
  get an **Unplaced** card, and a facility without servers gets a card only
  to fill a spare slot in the last row of three. It
  shows only while the grid has three columns (or, all of them, when a search
  finds nothing else), goes before Unplaced, comes first by code, never shows
  under a Status filter (it has no status), and has no status and no links
  that read 0. A card's status comes from its servers: none without servers,
  Needs action if any server needs action, OK only when every one is OK,
  Unknown otherwise; the Status control filters on the same test. Without a
  current server summary, stages and holders come from the same records the
  Server page falls back to (`recordView`), and health stays Unknown; the
  card's status pill says so in its tooltip (and to screen readers),
  not as page text. The Overview draws no Needs attention or Lifecycle panel
  and no footnotes under the cards: the All servers tab's Needs attention
  view and the cards' rows carry the same facts.
  A server's rack and unit are its reported ones, else its installation
  plan's, as the rack elevation draws it.
- **History** (slice P5). The Server page's History tab is one timeline of the
  server's changes, operations and notes, newest first, grouped by day.
  Changes and operations are the sentences Fleet's ActivityPolicies make
  (`docs/development/activity-policies.md`), read with one ActivityQuery in
  the provider project using the filter that doc gives for a server. Milo
  answers at most 30 days per query, so the tab reads a 30-day window at a
  time, in pages of 50, and Load older steps back a window, to 90 days; the
  windows are fixed when the tab first reads, so pages neither gap nor
  overlap. Cable changes are not listed yet. Each entry shows the policy's
  sentence with the server's display name, the actor (a person by username,
  Fleet's controllers as Fleet, importers and service accounts by their own
  name and never under People), the reason the writer gave, and "Part of
  request r-..." when a bulk request (P3) wrote it, which opens the writes
  made under that request across servers, read from the 30-day window that
  holds the entry and the one before it, up to 2,000 entries, and says so when
  it stops at that cap (Fleet's outcomes stay on each server's History). Chips
  filter by Changes, Operations and Notes, and by People or Fleet. Notes (D18,
  D10 A) are AssetNotes, matched to the kind in fleet#534 and its
  `docs/development/asset-notes.md`: a type (Note, Wipe record or Ticket),
  text of up to 8,192 characters and an optional HTTPS link, about this Device
  by group, kind, name and UID. The composer sends the caller from a
  SelfSubjectReview (the same read the power actions use) as `spec.author`;
  Milo's webhook replaces it with the authenticated caller either way, and if
  the caller cannot be read nothing is sent. The tab lists notes with a field
  selector on `spec.targetRef.uid`, falls back to the namespace's list when
  the API refuses the selector, and shows a link's title when it has one. A
  listed note appears once, as itself: the activity sentence for adding it is
  hidden, and a note's activity waits until the note list is read. The link
  shape that names the note in that activity is taken from the kind's policy
  and is not yet checked against an Activity Milo recorded. The kind's delete
  activity does not name the Device, so a deleted note leaves no entry here.
  Notes are exercised only by fixtures and tests until fleet#534 is deployed.
  The tab asks the API's discovery whether it serves `assetnotes` with list
  and create; until it does (and on a 404), the composer is hidden and the tab
  says notes are coming. `ServerHistory` in `components/server-history.tsx` is
  where the host's `<ActivityTimeline>` goes when slice 22 lands.
- **Long-running operations** (slice P4). **Operations** is a page of its own
  (`operations`, no rail item):
  every power operation, qualification (`DeviceCommissioning`), wipe
  (`DeviceWipe`, from a release or a wipe request), staff wipe request
  (`DeviceWipeRequest`), install (`DeviceInstallation`) and BMC reset
  (`DeviceBMCReset`) that is running or ended in the last 24 h, newest
  first, filtered by kind, facility and request ID. `op_server` filters it to
  one Device and lists all of that Device's operations, however old: the
  Server page's banner (Open detail) and its History card's All operations
  link there. A bulk batch running in
  this tab is one group above them, and its power operations carry its
  request ID. One function, `operationView`
  in `lib/operations.ts`, reads an operation for the row's Operation column,
  and the Operations page: "Qualifying · Sent to the
  site · 2 h 10 min", counted from when Fleet admitted it. Past the deadline
  the coordinator recorded at admission (`status.deadline`, the same in
  custody) it reads **Needs action**. Fleet records no expected duration apart
  from that deadline (a qualification's deadline is its burn-in plus the
  method's overhead), so nothing says "taking longer than expected";
  `operationView` shows that state only for an operation that records an
  expected duration, and none does yet. The rows read the
  custody collection, one record per Device naming its active operation, every
  10 s with one clock for every row; the six operation histories are read
  only while Operations is open. The Server page reads its Device's
  custody, which it already reads for power. A kind or a custody list that
  cannot be read is named, never shown as nothing running.
- **Qualify** is one dialog, from the Server page's action bar and the row
  menu on Servers (`components/qualify-dialog.tsx`,
  `lib/commissioning.ts`). It reads what Fleet will check, names everything
  in the way, and sends one `DeviceCommissioning` under the server's current
  plan, with a reason and the server's name typed. Without a usable plan it
  shows the server's model, serial and hardware, and offers **Create plan**
  (`components/create-plan.tsx`, `lib/commissioning-plan.ts`), which writes one
  for this server from values staff confirm. Operations shows
  a finished run as **Passed** or **Failed** with why, from its evidence, and
  a request Fleet refused or lost as **Refused** or **No result**. See
  [Server page: Qualify](../../docs/development/staff-inventory-ui.md#server-page-qualify).
  `lib/commissioning-vectors.json` holds the digest and request Go produces.
  Both languages test against it; after a deliberate change, rewrite it from
  the repository root:

  ```sh
  UPDATE_COMMISSIONING_VECTORS=1 go test ./internal/custody -run TestCommissioningVectors
  ```
- **Bulk actions** (slice P3, decision D15 A). All servers has a checkbox
  column (datum-ui's selection column), a selection that survives filters
  and grouping, **Select group** in the bar when grouped, and the rack page's
  **Select rack servers**, which opens the list with the rack's servers
  selected (`select=shown`). The bar holds the count, Clear and one
  **Actions (N)** menu grouped Sale (Put up for sale, Take off sale), Power
  (On, Force off, Force restart, Cycle) and Lifecycle (Qualify, Retry
  discovery and Retire, disabled until slices 13 to 15); an action the staff
  member cannot run is disabled with its reason under it. The dialog runs
  preflight before any write: each server is Will change, Already done or
  Skipped with its reason, then **Check with the API** sends every change as
  a server-side dry run (`dryRun=All`), moves refusals to Skipped and shows
  the impact on offerings. A reason is required; Take off sale and the
  power actions that stop a server need the count typed. One request ID
  covers the batch and every write's reason carries it (the change-reason
  annotation on sale records, the service request and annotation on power
  operations). Where admission still refuses the annotation (before
  fleet#441 is deployed), the check runs without it and the dialog says the
  reason will not be recorded. The batch runs in the browser, four requests
  at a time, one batch at a time, and outlives the page: leaving All servers
  mid-run keeps its progress, and closing the tab asks first. The results
  panel lists the outcome failed first: Done, Failed with the API's words,
  Skipped, and Unknown for a reply that never came (30 s). Retry failed runs
  preflight again on the failed only and folds the outcome into the same
  panel; Select failed and unknown puts them back in the selection; Check
  unknown re-reads each one, and only a read that sees the write settles it
  (as Done): one that does not see it yet stays Unknown, never Failed, so a
  lost power operation is never sent twice. While a batch runs, or the last
  one still has Unknown servers, the bar starts no other. Sale permission is
  checked in every namespace the selection touches. Nothing is rolled back.
  `trackBatch` in `components/bulk-actions.tsx` is where the host task
  queue's `useTaskQueue().enqueue` goes once plugins can use it
  (staff-portal#944, portal-plugin-sdk#33). The fixture preview injects one
  refused and one lost bulk sale write (`FIXTURE_WRITE_FAULTS`).
- **Rack elevation** (slice N3). On the Rack page each server unit carries
  its stage colour, stage word and health dot; planned slots with no device
  are dashed outlines; runs of units no record names read "not recorded",
  never free. Above it, the rack's units (Servers, Other devices, Planned,
  Not recorded) and its servers by stage, with **Select rack servers**
  opening All servers filtered to the rack through the new Rack facet (bulk
  actions, P3, come later). Facility racks and the Racks list show Used,
  Planned and Not recorded units, and the Facility totals them.
- **Density** (the reference layouts). All servers is one
  line per server: datum-ui DataTable's `density="compact"` with cells one
  step tighter, a **Where** column ("EXC1 · A01 · U1", by site code when
  the facility has no code), a `*` after a stage that comes from records
  with one footnote under the table, and the health reason on the badge's
  line (wide screens only). With a mouse the row menu trigger is 24 px;
  touch keeps 44 px. Panel heads are 32 px, fact rows tighter, the page
  frame's gaps 12 px, the Server page's Sale and Records panels side by side,
  and a facility card's head the code large with its name muted
  ("EXC1", then "Example EXC").
- **Put up for sale / Take off sale** (slice 7, journey J2) is one dialog,
  from the Server page's action bar and the first entry of each row menu on
  All servers, that sets a server's sale record (MachineCapacity): For sale
  (`spec.allocationPolicy`), the pool label, the Location and the cleaning
  policy, so staff never need `kubectl`. Take off sale changes For sale
  alone, as admission requires, and says what happens to a reservation or a
  machine on the server: nothing is evicted. The write is explicit, in two
  steps. **Check changes** sends the merge patch as a server-side dry run
  (`dryRun=All`, which runs registration admission) and shows each field
  that will change, which offerings gain or lose the server, and any refusal
  in plain words. Only then, with a reason and the confirm box ticked, does
  the apply button write the same patch, guarded by the version read; a
  change to the form asks for a new check. Each write carries the reason and
  a request ID in `fleet.datumapis.com/change-reason`, which the activity
  policies add to the History sentence. Where admission still refuses that
  annotation (before fleet#441 is deployed), the dialog checks the change
  without it and offers **Apply without recording the reason** as a separate,
  labelled button. A dry run that comes back with a new version, or a write
  with no answer, reads Unknown, never failed. The action is disabled with
  the reason when a SelfSubjectAccessReview for patching sale records is
  denied, and a project's pages do not offer it.
- **Install settings** sets, changes or clears the disk and network port a
  customer's operating system install uses (`spec.httpsInstall` on the sale
  record). It is in each row menu on All servers and beside **OS installs** in
  the Server page's Sale rows. A port only the BMC reports can be added to the
  device record from the same dialog. Put up for sale, its bulk form and
  Reserve warn when a server has none, and go on. See
  [Install settings](../../docs/development/staff-inventory-ui.md#install-settings).
- **Servers at fleet scale** (asset-clarity slice P1). One **Filter** button
  beside the search box, the same `FilterPanel` the Inventory toolbar uses,
  shows how many filters apply and opens a panel with one labelled datum-ui
  multi-select per facet, each option carrying its count ("Offered (2)"),
  where Inventory's fields stay single-select: Stage (with **No sale record**
  for a server Device nobody registered), Health, Reason, Capacity, Site ›
  Facility, Rack, Hardware model, Offering, Held by, Customer (the
  organization), Running now, then Planned slot, and **Clear filters**, which
  clears those fields and keeps the search. The button counts each field that
  filters once. The table takes the full width. Each option's count is the
  number of servers it would show given every other active filter; options
  chosen within one facet are OR'd, facets are AND'd, and each chosen option
  is one repeated parameter in the address. Built-in view tabs (All, Needs
  attention, For sale, In use, Retiring) carry their counts; Group by
  (Facility, Rack, Stage, Offering, Customer) uses datum-ui `GroupedTable`,
  each group headed by its server and stage counts; groups over 200 servers
  start closed. Ungrouped, the table pages 50 rows at a time. Columns: Server,
  Stage, Health (with the reason's short word), Where (Site or Facility · Rack
  · U), Serial, Hardware, Operation, Customer, Offering, Next step (a link to
  the Device page where the step is done). Everything lives in the URL: `view`, `group`,
  and one repeated parameter per facet value (`stage`, `health`, `reason`,
  `facility`, `rack`, `model`, `offering`, `held`, `customer`), so **Copy
  link** reproduces the list. The verdict comes from one function,
  `serverVerdict` (`lib/server-facets.ts`), which only names the summary's
  values by the shared wording keys; all words are in `ui/shared/wording.ts`.
  Placement reads Sites, Facilities, Racks and Device types once; when some
  cannot be read the page says the placement facets are incomplete. The
  **Servers by stage** totals sit at the top, under the breadcrumb, where the
  overview's totals line sits.
- **Machines** (`machines`) lists every Machine in every consumer project,
  bound or not: its project ("organization / project"), one state in staff
  words from the shared wording table (an installed binding reads **Ready**,
  an allocation-only binding **Allocated, not provisioned**, one waiting
  "Waiting for capacity"), with the customer's word beside it when it
  differs, the bound server (linked to its Device) and its
  age; offering and profile are not columns. The state comes from the Machine's own conditions first (including
  `ReleaseUnproven`, "Release not confirmed", `ReclaimedByProvider` or
  `RecoveredByStaff` on Bound or Ready, "Taken back" with Fleet's message in its popover, no next step and
  never "Waiting for capacity", and `RequestResolved`), and only
  for an unbound Machine whose own reasons say nothing more, from the provider
  side: no offering of that name, no access grant opening it to the project
  (or, for a reserved-only offering, no server reserved for it), every
  applicable access grant suspended, a profile that does not exist, a
  profile the grant does not cover, or waiting with the free and total
  capacity in the offering's pool, counted by the same rule the Offerings page
  uses. Nothing is guessed while those reads load. Each state opens a popover
  with the reason, next step and raw conditions (behind Details). State is the
  column after Machine. Search covers Machine,
  project and organization; filters pick a project and a state, and a state
  with no Machines offers to clear the filter. Machines taken back come
  after the table, under one closed **Taken back (N)** row that opens their
  own table; the search narrows them too, and filtering to Taken back lists
  them in the table itself. When they are the only Machines listed, or the
  only search matches, the row opens by itself and no empty table sits above
  it. Nothing is deleted: a taken-back Machine stays in
  the customer's project, and its page stays reachable. `?project=<name>` is a
  project's view: one Machines table, with no Offerings table above it, a row
  per Machine and server pair: a Machine bound to a server is one row, a
  server reserved for the project with no Machine has the Machine side empty
  (Deliver a machine or Open to project in its place; a Machine taken back never
  binds again, so it does not count, and the new Machine takes the next free
  of the plain name, the suffixed name and up to four counted ones after it) and the server's sale
  state, and a Machine with no server has the server side empty. A row on a
  server the project holds (reserved for it, or reserved for nobody and bound
  to the row's own Machine) carries the Servers table's row menu beside the
  server (Deliver a machine, Reserve, Edit reservation, Release reservation, Take
  server back; no Delete), with the same dialogs. A Machine with no server,
  deleted, taken back, on a server whose allocation is releasing, or on a
  server now reserved for another project has none. After a write the project's Machines and the allocations
  are read again. The table's columns are Machine, State, Server and Age
  (with the same closed Taken back row); at 480px and below Machine, State
  and Server fill the screen and Age is a swipe away, as on every Machines
  table, the Taken back one included. Search and
  the state filter cover those server rows too; an icon in its header opens the project's own Machines page
  (below). Adding `&namespace=&machine=` opens one
  Machine: state and the next step, with the server's row menu at the end of
  the title while the Machine is on a server its project holds, by the same
  rule; project,
  profile, server, pool and power with when it was observed; then
  a **Conditions** disclosure, closed by default, with the offering, the
  allocation's name and the conditions with times. A write from the menu reads the Machines
  and allocations again. Server
  rows link their Machine and reserved project here. Consumer projects are
  the ones the Reserve picker lists; each project's Machines are read through
  the same per-project proxy path, at most six at a time, every 30 seconds
  while the Machines page is open (other pages read none). A
  project whose read fails shows as Unreadable; a failed refresh keeps the
  last good list, marked "Not current" with a Refresh button.
- **On a customer project's page** the plugin adds two `portal.page/project`
  pages, mounted at `/customers/projects/<project>/plugins/<slug>/`: the
  project view above (index path `""`, `ProjectMachines`) and one Machine
  (`<namespace>/<machine>`, `ProjectMachineDetail`). The index page's `label`
  and `icon` name its entry in the project's sidebar. The project comes from the
  route; the host shows its header and navigation, so there is no provider-page
  navigation, project title or project filter. They read only that project's Machines; Machine
  rows open the project-scoped detail, while servers, pools and offerings link
  to the provider pages. The page heading is **Machines**. A project with no
  Active `metal` ServiceConsumer shows "Machines are not enabled for this
  project".
- **Offerings** (`offerings`) has three tabs held in `?tab=`: **Offerings**
  (the default), **Access grants** (`grants`) and **Hardware profiles**
  (`profiles`). The heading row's action follows the tab: Create offering, or
  Create hardware profile on Hardware profiles. **Hardware profiles** lists
  MachineProfiles and creates new ones. A hardware profile can't be changed
  after it is created, so there is no edit. The **Offerings** tab lists the
  provider's MachineOfferings
  (`provider.metal.datumapis.com`) by display name: the pool that serves each,
  as "n free · r reserved of m", its profiles and what consumers
  may do (power, console), or nothing. A reserved-only offering (the kind
  Reserve creates as `<pool>-reserved`) is marked **Reservation**, counts its
  pool as "n reserved", and offers no Delete while a server is reserved through
  it (or capacity is unread), since reservations depend on it; its marker's
  popover then says so (with no holders it offers Delete and says nothing about
  deletion) and lists the projects that hold it through
  reservations, each linking to its project view. Grant access, Edit and Delete are
  at least 36px targets (44px on touch). Create and Edit set the display name, profiles, pool, power control
  and **Reserved servers only**; custom
  profiles and console access stay off on create and are left as they are on
  edit. An edit is a merge patch guarded by the version read. The
  **Access grants** tab lists every MachineOfferingAssignment: the offering, who has
  it (All consumer projects, or "organization / project"), its profiles (All,
  or the selected ones), and one plain status badge from its `Accepted`,
  `Revoked` and `Published` conditions, `spec.state` and delivery counts,
  opening a popover with the reason and raw condition; an access grant accepted
  for only some of its profiles reads published and names the unsupported
  ones. `?offering=<name>` shows one offering, `?pool=<pool>` the offerings of one pool, on both tabs. **Grant access** on an offering picks all consumers or a project from
  the Reserve dialog's picker, and all or some of the offering's profiles; on
  a reserved-only offering it notes that an access grant is not needed.
  Rows change profiles, suspend or resume (`spec.state`, with the effect in
  one sentence), or delete; the
  offering and audience are immutable, so nothing edits them. An access grant
  whose offering is gone stays listed under its offering's resource name.
  Deleting an offering deletes its access grants first, read fresh, and stops
  without deleting the offering if one of them fails. Consumer
  MachineClasses are the publisher's views and are not shown or written here.
  See [provider offerings](../../docs/development/provider-offerings.md).
- **Inventory** (`inventory`) is a hardware directory, starting with
  Devices rather than installation claims. Nine static searchable categories cover
  Devices, Cables and Power feeds (Equipment); Sites, Facilities and Racks
  (Locations); Planned slots (Planned); and Manufacturers and Device types
  (Hardware models). Inventory reads and writes use only `default`.
  Query-string detail links retain the kind and record name (and accept the existing
  explicit `namespace=default`) without adding host routes. Foreign namespace
  links never resolve records or change request scope.
  Facilities lead to racks and planned slots; planned slots lead to every
  device recorded against them; cable endpoints lead to devices or feeds. Identity, typed components,
  internal paths, external service references, network interfaces, and record
  identity remain available in URL-held tabs (see the
  [page design rules](../../docs/development/staff-inventory-ui.md#page-design-rules)).
  Device detail adds a connection view of Cable records
  (diagram and list), not live link state; see the
  [connection view](../../docs/development/staff-inventory-ui.md#device-connection-view-implemented).
  A server's Device page and the Devices list show its sale state: state, pool,
  reserved project, bound Machine and offerings, or what it needs to be
  registered, with a Sale filter (`capacity=`), disabled with its reason
  when the sale records cannot be read, so no rows are hidden; see
  [Device page: capacity](../../docs/development/staff-inventory-ui.md#device-page-capacity-implemented-in-the-ui).
  Missing claims do not hide hardware, and historical
  registrations do not establish an active device. Authorized manual management uses
  focused Datum dialogs for Facility/Rack creation, display-name editing, and
  separate reported-location correction. Device, Cable and planned-slot creation
  uses `inventory/create/device`, `inventory/create/cable`, and
  `inventory/create/planned-slot` task pages (the old
  `inventory/create/installation-plan` path opens the same task), with explicit back/cancel and
  URL-preserved list filters. Dirty dismissal requires confirmation; pending and
  unknown writes never imply cancellation or success. All existing guarded write
  handlers and default-only scope remain. Site membership and premises identifiers remain
  direct API operations. Records are not managed through Git. See the
  [Site–Facility contract](../../docs/development/site-facility-relationship.md).

The portal proxy forwards the staff member's own token, so creating capacity
and profiles needs a Bare Metal role with `machinecapacities.create` and
`machineprofiles.create` in the provider project (Register server and Set
Location also read `locations.miloapis.com/locations.list` there, and Set
Location needs `machinecapacities.patch`), and Offerings needs
`list`, `create`, `patch` and `delete` on
`provider.metal.datumapis.com/machineofferings` and
`machineofferingassignments` there; `metal.datumapis.com-provider` grants all
of them. Reserve and Open to project also need `list`, `get`, `create` and
`patch` on `machineofferings` and `list` on `machineprofiles`, since they
write the reserved-only offering; the same role grants them. Reserve, Edit,
Release and Take back, and Delete of a reserved or adopted server, also need
`machinecapacities.reserve`, which only
`metal.datumapis.com-capacity-reserver` grants. Creating the
reservation's Machine needs `metal.datumapis.com/machines.list` and
`machines.create` and `locations.miloapis.com/locations.list` in the
customer project, and for an inventory server the Devices list its name is
read from; without them the reservation stays and the result line
says "Permission denied (403)". The Servers
page shows the Machine bound to each server from `machineallocations`, which
the same role reads. The Machines page lists
consumer projects with `services.miloapis.com/serviceconsumers.list` in the
provider project, names projects as the Servers page does, and needs
`metal.datumapis.com/machines.list` in each consumer project, which
`metal.datumapis.com-viewer` grants there; no Fleet role grants it across
projects, so a project the staff member holds no role in reads Unreadable. A customer
project's Machines page needs the same, but reads Machines in that project
alone. The Inventory page needs list access to
the inventory kinds in `fleet.datumapis.com`, which
`fleet.datumapis.com-inventory-viewer` grants; metal roles grant no inventory
access. The Devices list and Device page also read `machinecapacities`,
`machineallocations` and `machineofferings` in the provider project for each
server's capacity; without them the inventory still renders and capacity reads
"Unreadable". Capacity registration additionally requires current named Device read
permission and list access to MachineCapacities, Sites, Racks and
DeviceClaims in `default`; without the capacity list it is blocked, and
without the others servers show no site. Fixture builds cannot register capacity. Errors show inside each dialog and
successes in one line on the page, because staff-portal does not share its
toast module with plugins. Every list is read page by page to the end, and
server error text is generally not shown; the status says what failed. Where a
dialog uses the shared failure words, a write that Fleet's admission refuses
reads "Fleet refused it" with the reason. Put up for sale and Take off sale word
their own refusals and can quote the API's message.

This started as the MVP from [#17](https://github.com/datum-cloud/fleet/issues/17).
It is deployed by `config/components/provider-ui-plugin` and registered through
the `metal` ServiceConfiguration's `userInterface`.

The provider project is `datum-cloud`, the only one for now, set in
`src/lib/api.ts`. The wire types are in `../shared/fleet-api.ts`, transcribed
by hand from Fleet's Go API types and CRDs; `src/types.ts` maps them to the
list's view.

## Plugin sub-navigation (proposed host behaviour)

> [!NOTE]
> This is a proposed contract between this plugin and staff-portal. The
> plugin's side (the manifest entry, the pages without tabs, the tests) is
> implemented here. Staff-portal's side is a parallel change and is not
> implemented or verified yet.

There is no separate plugin rail. The plugin's one `portal.nav/platform`
entry stays one item in the Operations menu (the top-bar dropdown) and in the
Operations rail. In the rail, its optional `items` make that item a
collapsible parent, using staff-portal's one-level `NavSubItem.children`
behaviour:

```text
Operations rail
  Activity
  Email Activity
  Infrastructure ▾      (collapsible; expanded on any of the plugin's pages)
    Inventory           /plugins/<slug>/inventory
    Servers             /plugins/<slug>
    Offerings           /plugins/<slug>/offerings
    Machines            /plugins/<slug>/machines
```


| Item | `path` | Icon |
| ---- | ------ | ---- |
| Inventory | `inventory` | `boxes` |
| Servers | `""` (the mount root) | `server` |
| Offerings | `offerings` | `package` |
| Machines | `machines` | `cpu` |

`catalog` and `profiles` are no longer items; their pages stay mounted only to
redirect old links.

The rules the host is to apply:

- Each item has an `id` (non-empty, unique within the entry), a `title`, an
  optional `icon` (a lucide name the host's icon map resolves; unknown names
  fall back as other plugin icons do), an optional `order`, and a `path`
  relative to the plugin mount (`""` is the mount root). Items are leaves:
  they have no `children`.
- An entry without `items` stays a plain link in the Operations rail.
- The parent row is a disclosure, not a link. It is active and expanded on
  every page under the plugin mount. The Operations top-bar menu still links
  to the entry's `path` and highlights Infrastructure across the whole mount.
- An item is active when the URL is its page or below it, and the longest
  matching path wins. The mount-root item (`path: ""`) is active only when no
  other item matches.
- The breadcrumb reads `Operations / Infrastructure / <item>`.
- A host that does not know `items` strips it (its zod schema drops unknown
  keys), so the plugin can ship the field first. That host shows only the
  **Infrastructure** entry; the other pages are then reachable only by URL.

`src/plugin-exposes.test.ts` checks the entry against this contract: its ids
and paths, that no item has `children`, that every path is a
`portal.page/platform` page, and that icons are limited to `server`, `cpu`,
`boxes`, `layers`, `settings` and `package`.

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
(`FIXTURE_SCENARIOS`). `qualify-<state>`, such as `qualify-ready` or
`qualify-failed`, puts the Qualify dialog or its result in that state
(`src/lib/commissioning-fixtures.ts`). The scenario is read once per page load.

`?fixture=fleet-scale` swaps the Servers list's records for 2,000 synthetic
servers over three sites and four facilities (`src/lib/fleet-scale-fixture.ts`),
with offerings, allocations and server summaries to match. Its summaries
follow the projector's rules for each kind of server but are written out, not
derived by the projector, since the fixture Devices carry no discovery
evidence. `capacity-list-scale.test.tsx` checks every facet count and group
against the rows it filters to, and that a copied address reproduces the list.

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

## Search boxes

The Servers and Inventory search boxes keep their text in local state
and write it to the URL `q` parameter with a replace navigation 300 ms after
the last keystroke (datum-ui's search delay), or at once on Enter. In
staff-portal, a search-param change is a navigation that runs the host's
loaders before the address changes. An input that reads the URL, or that
navigates on every keystroke, therefore drops characters while a navigation is
pending and sends a host request for each keystroke. `useSearchDraft`
(`src/lib/use-search-draft.ts`) holds the shared behavior. When the URL catches
up with a value the box applied, the box keeps any characters typed since. When
something else changes `q`, the box takes the new value and drops its pending
write. Clear filters also remounts the search box, so text typed but not yet
applied cannot come back after the pause. The data-table searches on Machines,
Offerings, Access grants and Hardware profiles keep their state inside
datum-ui's table and never touch the URL.

## Differences from the consumer plugin

The Inventory list page follows staff-portal's list style: one toolbar row (a
category switcher grouped by Equipment, Locations, Planned and Hardware models;
then search, Filter, Refresh and Create) on top of a compact sortable datum-ui data table with a
rows-per-page footer. Each category shows its count once access resolves.
Planned slots do not allocate capacity, and Site membership and Facility
premises remain distinct. Devices is the Inventory default. Existing query
bookmarks and detail and task routes keep working, including old Catalog links,
which redirect to Hardware models on Inventory; Back and Forward restore
filters. See the
[implemented navigation](../../docs/development/staff-inventory-ui.md#inventory-navigation-implemented).

The Inventory page loads the physical inventory collections with API pagination.
Counts describe loaded records, not capacity or verified equipment. Unknown
occupancy, power budgets, and ambiguous bindings stay unknown. Contextual help
explains these boundaries; there is no report picker, sync, or hardware action.
Reads require the provider-scoped inventory viewer role, not a consumer Metal
role. Management separately checks backend create/patch permission in the
provider project: Facility/Rack/Installation-plan/Device/Cable creation
and portal-owned display-name editing. The existing
`fleet.datumapis.com-inventory-manager` role and separate
`physical-inventory-managers` group binding are not deployed by this UI phase.
Group names/staff membership never enable controls. Flux-managed and unknown-writer
records remain read-only pending ownership review. New inventory is direct
API/operator-managed. There is no namespace selector or namespace/access disclosure.
Default-only UI scope is not a backend authorization boundary; namespaced APIs and
existing IAM remain unchanged. Denied
collections and detail links show access guidance, not empty inventory; readable sections remain available.
See [hardware directory scope and design gaps](../../docs/development/staff-inventory-ui.md).

Every provider page sits on a muted surface (`FleetPage`, `fleet-page.css`),
so its cards and tables stand out: the theme's muted colour in light, the
page background in dark, where muted is the card's own colour. staff-portal's
`<main>` is white and a flex column, as is its plugin outlet, so the surface
grows to the bottom of the window and no white shows under a short page. The
harness draws the same full-height white `<main>` so this can be checked.

The standalone harness imports `src/preview.css`, compiling the installed Datum UI
theme with Tailwind. That stylesheet is not imported by federated pages; the host
still supplies its design system, but only the Tailwind utilities the host
itself uses: a design-system control whose states are utilities the host never
uses (the release switch's thumb position and icons) renders wrong in the portal
while the harness looks right. Such states are restated in the plugin's own
scoped CSS (`.fleet-switch`), and a production-bundle test checks the Capacity
page's shipped CSS for them. Inventory-specific CSS is scoped under
`.fleet-inventory` and shipped with the existing remote. No second app or host
navigation is introduced. Fixture mode includes inventory records with
explicitly synthetic identities and no verified state (see [Fixture mode](#fixture-mode)).

- The local harness pins react-router 8.5.3 and shares it with
  `requiredVersion: false`, matching the host's Router ^8.3.1 major version.
  Authenticated host integration remains an acceptance check, not proven by
  local harness tests.
- staff-portal shares datum-ui subpaths as singletons. The plugin takes
  `badge`, `button`, `card`, `date-time`, `hooks`, `icons`, `skeleton` and
  `tooltip` from the host; `date-time`, `hooks` and `tooltip` are for the
  `ui/shared` components. Everything else, including the data table, is
  bundled, so its peer packages are runtime dependencies here.
- Both network traffic views bundle datum-ui's `chart` entry and its Recharts
  peer together. The remote ships its own chart dimensions and tooltip styles;
  colors come from the portal theme. Both directions share one chart on the
  same rate scale: receive above zero, transmit mirrored below. Each step
  covers one minute; missing minutes stay blank, while a zero stays on the
  baseline.
- The metrics store computes the traffic rates in one range query per Device
  and time range, per reported interface. Each interface finds its physical
  port by name (`src/lib/network-interfaces.ts`). The naming rule comes from
  the canonical name of the Device's manufacturer; today only Arista has
  one, where `Ethernet<N>/<L>` is lane L of the port `Ethernet<N>/1`. With
  no device type or no rule, names match exactly or not at all.
- Every port the device type lists is physical, and a name that is exactly
  a physical port's is that port before any lane rule. A recorded port the
  device type does not list, which the rule places as a lane of another
  port, is shown under that port, and its Cable state counts toward the
  port's tile and row. A port channel or VLAN interface never matches a
  port.
- A physical port shows the sum of its interfaces on the faceplate, in the
  table and in its card. A port with more than one interface, or with one
  other than its own name, lists them as lanes under its row and in its
  card, each with its rate; a recorded lane appears only when the device
  reports it or a Cable names it. A Cable end on the port that names a
  breakout lane is shown on that lane's row and makes the port show lanes
  even when the device reports nothing on it; such a row shows no rate. Once
  lanes show, a Cable end on the port with no lane is shown on lane 1; a port
  that is not broken out keeps it on its row. Port channels,
  VLAN interfaces, unrecognised names and names two ports share are listed
  under the Device's traffic chart. The Device total adds physical ports only.
- Responses from staff-portal's `/api/internal` proxy are wrapped in an
  envelope; `proxyFetch` returns its `data`.
- `ui/shared/` holds code both plugins use. Each plugin resolves dependencies
  from its own `node_modules`, so only the React components in `ui/shared/ui`
  import packages: react, lucide-react and the datum-ui subpaths listed in each
  plugin's `tsconfig.json` `paths`. `ui/shared/vite-shared-packages.ts` resolves
  those imports as if the plugin's own code made them, so a package the host
  shares stays the host's copy. Each plugin renders `FLEET_SHARED_CSS` once.
- `ui/shared/machine-status.ts` reads what Fleet reports of a Machine and its
  operations: the OS status, an Installation's or a device operation's outcome
  and steps, the waiting sentence, the power reading and setting, and drives.
  `ui/shared/time.ts` holds the time rule `When` in `ui/shared/ui` draws.
- `ui/shared/paging.ts` reads a list page by page for both plugins. It starts
  again when the continue token expires (410), and fails rather than loop or
  return part of a list. `listAllPages` in `src/lib/api.ts` uses it.
- `ui/shared/wording.ts` is the one staff and customer wording table: the
  nine server stages, health words, the customer availability words (D17,
  not shown yet), the machine words and the reason words, each with its
  staff and customer word. `machineWordKey()` picks a Machine's word from
  its own conditions, and both plugins call it. `src/wording.test.tsx` walks
  every fixture in `ui/shared/wording-fixtures.ts` through both plugins and
  fails when a phase reads differently on staff and customer pages; it lives
  here because the staff view model needs this plugin's packages.
