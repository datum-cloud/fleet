# Staff physical inventory UI

## Inventory navigation (implemented)

List pages follow staff-portal's list style (its Customers page): one toolbar
row directly on top of a compact sortable table, then the "rows per page ·
1–N of M" footer. This replaces the earlier two rows of group and kind tabs.

| Page | Navigation | Categories |
| --- | --- | --- |
| Inventory | A category switcher (like staff-portal's `SectionSwitcher`): a datum-ui Popover of links grouped by Equipment, Locations, Planned and Hardware models | Devices, Cables, Power feeds · Sites, Facilities, Racks · Planned slots · Manufacturers, Device types |

Manufacturers and Device types are reference descriptions and templates, not
installed equipment or capacity; they are grouped apart as **Hardware models**
but live on the same Inventory page. Record links are absolute. The old Catalog
page (`/catalog`) is no longer a rail item: its path stays mounted and
redirects to `/inventory`, keeping a given `kind`, record and filters and
opening Manufacturers when no kind is given, so old bookmarks keep working.

- The navigation renders outside the session boundary and is laid over the left
  end of the toolbar row by the page frame (`.inventory-list-frame`); the row
  reserves its measured width (`--inventory-switcher-w`). On detail pages
  (`.inventory-detail-frame`) it is hidden but stays mounted. At phone width it
  sits above the row and the Filter button shows only its icon.
- Each category carries its count ("Devices 18"): the switcher trigger shows the
  current one, and the menu shows every one. A filtered
  directory shows "shown/total" and a denied collection "?". The count is the
  link's accessible description, never part of its name. `PhysicalInventory`
  reports counts through `InventoryCountsProvider` only after the session
  boundary resolves, so the public shell and pending and unavailable states
  render no number.
- The switcher opens on the current category; arrow keys move between
  categories. Choosing the current category is not a navigation. Devices is the
  Inventory default. Directories have no
  breadcrumb, visible title or description; an `sr-only` `h1` names the page.
- The toolbar row: a borderless search (applies as the reader types; Enter
  applies at once), one **Filter** popover for facility and model with
  **Clear filters**, an icon-only Refresh named "Refresh inventory", then
  Create. Same-category links retain `q`, `location` and `model`; switching
  categories starts an unfiltered directory; Back and Forward restore prior URLs.
- The table is datum-ui's `DataTable.Client` at compact density: sortable
  uppercase headers, one-line cells, the whole row opens the record. Columns
  come from `inventory-directory-rows.ts` per record type. A row that needs a
  second look keeps its coloured edge (red for a conflict, amber for
  unavailable data) and its reasons as the row tooltip (`data-attention` and
  `title`, set on each row by `InventoryListTable`).
- Same-principal presentation navigation reuses loaded collections and keeps the
  page on screen while the host loads; see
  [Session boundary](#session-boundary-a-change-of-signed-in-user-implemented).

## Page design rules

Most people open this dashboard to find one record and confirm it is the right
one. Detail and list pages follow these rules so that they are not slowed down
by unnecessary or duplicated information. Follow them when adding a kind,
field or view.

1. **Compact header.** The header shows the display name and one summary line:
   lifecycle (only when it is not the normal state), location and issue
   badges. A Device adds one strip of identity facts under it. A control
   that is unavailable explains why in its tooltip and accessible
   description, not in a sentence beside it. Page actions, including
   **Edit display name** (except on a Device), sit in the header beside **Refresh inventory**.
   The generated resource name and creation date close every record page
   as one quiet **Record** line ("Record example-rack-a01 · created
   2026-10-01"), plus any fact the page shows nowhere else. The namespace
   (always `default`), the UID and a per-record verification row are not
   shown. No page has a general History tab; it returns when an activity
   timeline exists. A server's live operation is a banner under its header,
   and its History card links to all its operations. The breadcrumb is the
   way back; there is no separate back link.
2. **One primary view per kind**, above the fold:

   | Kind | Primary view |
   | --- | --- |
   | Device | The device picture, then the dense component table (see [Device page](#device-page-picture-and-component-table)) |
   | Cable | A one-lane Cable is one line, "Compute a01-01 · eth0 ⟷ Leaf a01 · swp1". More lanes are a table, one line per lane, with an end device (and port) every lane shares named once in its column head. An end another Cable also names is red, naming and linking that Cable, with the reason as tooltip and accessible text. A breakout lane reads "lane 2" after the port; distinct lanes of one port are not a conflict |
   | PowerFeed | The power path: upstream, feed rating and capacity, outlet tiles for the feed and each PDU, then device PSUs (see [Power path](#power-path-and-telemetry-implemented-telemetry-mocked)) |
   | Facility | None: Racks, Without a rack, Power feeds and Cables tabs (see [Locations and hardware model pages](#locations-and-hardware-model-pages-implemented)) |
   | Rack | Its elevation |
   | Site | None: Facilities (unless the header names its one facility), Racks, Devices and Planned slots tabs |
   | DeviceType | The faceplate drawn from the model's layout, then a dense component table |
   | Manufacturer | None: Device types and Devices tabs |
   | Claim | Placement, expected hardware (its DeviceType, linked when readable), expected serial and registered devices. A registered device of another DeviceType, or of none, is red, with the reason as tooltip and accessible text. No lifecycle badge or registration count; the Planned connections tab appears only when the plan names Cables |

3. **Secondary detail goes in tabs held in the URL** (`?tab=`), for example
   a Facility's Racks and Cables. A Device has cards instead (see
   [Device page cards](#device-page-cards-implemented-in-the-ui)). Tabs hold
   only what the primary view does not already show. A tab label carries its count, or `?` when the collection is
   unreadable. A count that needs checking (`17+` when incomplete, `?` with a
   reason) is amber, with the reason as its tooltip and in the tab's
   accessible name, instead of a sentence on the page. Every panel stays mounted and inactive panels are `hidden`, so
   open dialogs and permission checks keep their state. `tab` is in the session
   boundary's presentation allowlist, so switching tabs never refetches
   inventory. Links to other records never carry `tab`.
4. **Say each fact once.** Do not repeat a facility or rack name in rows when
   the header or breadcrumb states it. Put type words and shared values (for
   example "Power outlets · IEC C19") in the group header, not on every row.
   Do not show a field in both the summary and the body. Replace a related
   records list with a count that links to the tab holding the list.
   `ui/provider/src/lib/display-names.ts` holds the helpers for this, next to
   the rack page's `condensedName` for port tiles.
5. **Issues first, quiet when normal.** Disagreements, unknown placement,
   conflicts and unreadable or missing records become short banners at the top
   of the page that link to the problem (`IssueBanners`), unless the primary
   view already shows them: the Device page leaves Cable disagreements to its
   picture, its table rows and the count line, where "n disagree" is red. Empty and "not
   recorded" fields are hidden by default (`Facts`). Keep an absent value
   visible only when the absence itself matters: verification is unknown,
   power budget is unknown, and "No cable recorded" stays on outlets because
   it means unknown, not free.
6. **State, not caveats.** Pages carry no legend lines or caveat prose
   ("not verified", "not free", "does not prove…"). States are shown
   visually and named in words where they apply: "No cable recorded", red
   and amber edges, "?" counts, with the reason as the tooltip and
   accessible name. Nothing may look free, available or verified, and when
   a collection is unreadable, counts and states read as unknown, never
   zero or empty.
7. **List pages are search-first and dense.** Search and filters sit at the
   top and keep their URL parameters (`q`, `location`, `model`); search
   matches the text the row shows. Directory tables use `inventory-dense-table`:
   one line per row, long cells cut with an ellipsis and the full text in the
   tooltip. Each kind has its own columns (`inventory-directory-rows.ts`):

   | Kind | Columns |
   | --- | --- |
   | Devices | Name, Rack, U, Face, Model, Serial, Asset tag, Power (feeds the PSUs reach) |
   | Cables | Name, Medium, A end, B end, Lanes |
   | Power feeds | Name, Location, Type, Voltage, Breaker, Capacity, Load |
   | Sites | Name, Code, Facilities, Racks, Devices, Servers |
   | Facilities | Name, Code, Site, Racks, Devices, Servers |
   | Racks | Name, Height, Devices, Used ("12/42U"), Planned, Not recorded, Power, Feeds |
   | Planned slots | Name, Rack, U, Face, Model, Device, State |
   | Manufacturers | Name, Aliases, Device types, Devices |
   | Device types | Name, Manufacturer, Model key, Height, Depth, Ports, Devices |

   Facility appears before Rack only when more than one facility exists.
   Serial, Asset tag, Power, Lanes and Aliases appear only when some row has
   a value. Devices and plans sort by location (facility, rack, top of rack
   first), with unplaced devices last; other kinds sort by name. A cable end
   is "Leaf a01 · swp1", and a breakout end that reaches several devices is
   "4 devices · eth0" with each lane in the tooltip. Related records show
   their display names, never record names, except to tell apart catalog
   records whose display names collide. A non-Active device has its
   lifecycle as a muted word after the name.

   State is colour, not words in cells. A row whose records disagree
   (multiple registrations, two cables on one port, overlapping rack
   placements) has a red edge; a missing or unreadable peer, an unknown
   position, a planned-only location or a placement that differs from its plan
   has an amber edge. The reason is the row tooltip and part of the name
   cell's accessible text. Unknown values read "?", with the reason in the
   tooltip and accessible text; Used units never show free space and read "?"
   when any placement lacks a position. Clicking a row opens the record; the
   name stays the keyboard link.
8. **Mobile.** At 390 px the header, primary view and tabs must work without
   horizontal page scroll. `pnpm screenshots` fails a page that overflows.

Write controls stay available but quiet: display-name editing and Refresh sit
in the header actions, and reported-location correction is on the Device's
Location card. Their dialogs, task pages, dirty-dismiss confirmation and
unknown-outcome handling are unchanged.

The building blocks are in `ui/provider/src/components/inventory-record-layout.tsx`
(`RecordSummary`, `IssueBanners`, `RecordTabs`, `Facts`, `FactSection`,
`RecordFooter`), and the per-kind views are in `inventory-record-detail.tsx`.
`inventory-record-layout.test.tsx` covers the disclosure, tab URL state, issue
banners, hidden empty fields, list columns, and the Device page's header
strip, picture, table, one count line and tab contents.

## Form controls (implemented)

Every control in the staff and consumer plugins comes from datum-ui:
Select, Input, Button, Table and the `picker` DateTimePicker. Neither plugin
renders a native `<select>`, `<input>`, `<textarea>` or `<button>`, apart from
the exemptions below.

- **Selects.** `FieldSelect` (`ui/provider/src/components/field-select.tsx`)
  wraps the datum-ui Select and takes a plain string value, where `''` means
  none. A field that can be cleared (the directory filters, Hardware model,
  a lane's device, and Facility, Rack, Face and Depth in the location
  correction) lists its clearing choice first: "All facilities", "All
  models", "All media", "No hardware model", "Device or feed",
  "Unknown / not recorded" or "Unknown". A required field (Location,
  Planned slot, Cable medium, a lane's port, a Rack's Facility and the
  capacity registration's Device) shows its prompt until a choice is made,
  and the prompt is not a choice. Groups (facilities and racks, racks and
  power feeds) keep their headings. A marked option keeps its amber text and
  its reason as its tooltip ("· has device", "· cabled"). An unavailable
  option, such as an ineligible Device or "Selected hardware model unavailable", is
  listed but cannot be chosen. The open list may be wider than a narrow
  trigger, up to the screen width less 32 px.
- **Keyboard.** Enter, Space or an arrow key opens a Select. Arrow keys move
  through the options, typing jumps to a match, Enter chooses and Escape
  closes without choosing. A disabled Select does not open.
- **Directory filters.** The facility and model (or medium) filters still
  write `location` and `model` to the URL. Choosing the "All" option removes
  the parameter.
- **Validation.** Inside a form, each Select keeps a hidden form select, so
  required Selects and lane ports (with their `data-problem` rule) take part
  in validation. `InventoryForm` reports the problem against the visible
  trigger: it is marked invalid, described by the summary line, and focused
  when that line is clicked. Choosing a value clears the mark.
- **Observed at.** The location correction picks the observation time with
  the datum-ui date-time picker: a calendar, a typed `HH:mm` time, and the
  browser time zone shown. It opens set to the time the form was opened,
  cannot be cleared, and cannot pick a future date. The picker greys out
  later days only, so a later time today shows "Observation time cannot be
  later than now." under the field at once, marks the trigger invalid, and
  disables Save until the time is earlier. The save still rejects a time
  later than now.
- **Tables.** The component and lane editors are datum-ui Tables.
- **Copy.** The TLS key fingerprint's Copy button on the Device page is a
  datum-ui Button. Its tooltip and text change to "Copied" for 1.5 s.
- **Exemptions.** Port tiles (`PortTileButton` in `device-faceplate.tsx`)
  stay native buttons. They are drawn faceplate tiles, and their look is the
  drawing. Rack slot links are links, not form controls.
- **Guard.** `src/test/native-controls.test.ts` in each plugin fails when a
  component uses a native `<select>`, `<input>`, `<textarea>`, `<button>` or
  `<table>`. The only exemption is the `<button>` inside the `PortTileButton`
  function; a native control anywhere else in `device-faceplate.tsx` still
  fails, and the guard tests that.
- **Tests.** `ui/provider/src/test/field-select.ts` opens a Select from the
  keyboard and picks an option by value (`chooseValue`), lists the options a
  reader would see (`selectOptions`) and reads the chosen value
  (`selectedValue`).

## Default-only directory and stable controls

This update supersedes the namespace-choice and
access-dependent navigation descriptions in the historical phase notes below.

- All nine inventory collections, including Sites, Manufacturers, and DeviceTypes,
  are read from `/namespaces/default/`, including every continuation page.
  Collection responses and rendered inventory are filtered to explicit `default`
  metadata; foreign and missing namespaces are not silently relabeled.
- The directory and query-string details cannot select
  a foreign namespace. A missing query namespace means `default`; an explicit
  foreign namespace shows safe unsupported-scope guidance rather than resolving
  even a same-named default record. Old explicit default links still work.
- Creation, display-name editing, reported-placement editing, management reviews,
  and reference rereads reject nondefault scope before any request. Reference
  responses must also belong to `default`. Reference choices and relationship
  projections only use readable default records. Inventory query cache keys
  include the fixed namespace; real denial still redacts cached data and drafts.
- The namespace input and Namespace & access disclosure are removed. Namespace
  columns and repeated default labels are unnecessary in this UI. Public group
  and selected-group category labels never disappear or change their active default because of
  access results. No private record names or counts appear in the public shell.
- Pending, allowed, and denied directory states share the heading and the
  toolbar's search, filter, action and status slots. Actions remain mounted
  and disabled until usable; neither a pending permission check nor a
  successful one adds visible text. Missing management access and ownership restrictions are the
  disabled button's tooltip and accessible description, not a sentence.
  Explanations for unavailable references, expired sessions, and uncertain
  saves remain visible. Long failure explanations
  may wrap rather than being clipped. The composition follow-up below replaces
  expanding forms with focused dialogs and child task pages.
- Existing immutable edit baselines, submit-time authorization, read/write
  generation guards and principal/logout fences are retained. Hidden/pagehide
  fences were removed on 2026-11-24 (see
  [Session boundary](#session-boundary-a-change-of-signed-in-user-implemented)).
  Visible window blur/focus remains a complete no-op, including draft, DOM,
  request, loader, and operation-authority behavior.

This is a frontend scope restriction, not a new security boundary. Backend
namespace support, schemas, IAM policies, other Bare Metal surfaces, audit logs,
and live inventory are unchanged. Backend default-only enforcement or namespace
migration remains deferred and would require separate design and authorization.

Validation includes provider and consumer Vitest suites, typechecks and builds,
inventory Go tests, documentation links and whitespace. New synthetic tests cover
all nine kinds, static layout structure through access transitions, foreign URL
selection, paginated default requests, and foreign reference and
mutation guards. DOM/CSS structure checks do not prove pixel geometry in the
authenticated staff portal. No browser login manipulation, live writes, deployment,
or authenticated visual acceptance was performed for this update.

### Platform composition follow-up (implemented)

This follow-up changes presentation and navigation, not domain APIs or authority.

The platform audit confirms that the mismatch is page/form composition, not a
missing Datum primitive library. Source exemplars reviewed from the supplied audit
archives (these are source observations, not authenticated visual acceptance):

| Source and supplied pin | Concrete pattern | Fleet follow-up |
| --- | --- | --- |
| [Compute page chrome](https://github.com/datum-cloud/compute/blob/9521a49e10c55e13b42d652533caaa5c7fe09494/ui/consumer/src/components/workload-page-chrome.tsx) and [plugin tabs](https://github.com/datum-cloud/compute/blob/9521a49e10c55e13b42d652533caaa5c7fe09494/ui/consumer/src/components/plugin-tabs.tsx) | Breadcrumb, PageTitle actions, and line-style route tabs; disabled action while authority is pending | Standardize directory/detail breadcrumb and title/action/table chrome without copying provisioning behavior or introducing a global sidebar |
| [Cloud portal domain form](https://github.com/datum-cloud/cloud-portal/blob/7456e469a8589d03afe13623b15992e712563d0f/app/features/edge/domain/domain-form-dialog.tsx) | Focused controlled `Form.Dialog`, closing after an acknowledged successful mutation | Separate focused display-name and reported-location dialogs; compact Facility/Rack create dialogs |

- Details and task pages use a local composition of Datum Breadcrumb and
  PageTitle, with explicit accessible headings and stable action/status slots.
  Directories use the category switcher and the toolbar instead.
  The plugin's own tab row is gone: its pages are proposed items nested
  under Infrastructure in staff-portal's Operations rail (see [Infrastructure navigation](#infrastructure-navigation-in-the-operations-rail-plugin-side-implemented-host-side-proposed)).
  The grouped-navigation follow-up organizes the nine inventory categories
  without changing their contracts. No
  new global navigation or unsupported Activity/audit surface is added.
- Facility/Rack creation and portal-owned Facility/Rack/Device/Cable display-name
  edits use controlled Datum Dialog. Reported-location correction is a separate
  dialog: correcting an observation never means a physical move or reservation.
  These surfaces no longer expand the directory or detail page.
- Device, Cable, and installation-plan creation use
  `inventory/create/device`, `inventory/create/cable`, and
  `inventory/create/installation-plan`. The manifest and federation exposure
  register the child routes. There is no per-claim route. Unsupported
  task kinds and foreign namespace URLs fail closed before reads or writes.
- `q`, `location`, and `model` directory filters are URL-backed. Task/back links
  retain only those filters and the relevant kind, not arbitrary redirect targets
  or foreign scope. Same-category record/back links preserve filters. Back/forward
  and direct task URLs work without storing drafts in browser storage or URLs.
  Search applies as the reader types, 200 ms after the last keystroke, or at
  once on Enter. The field keeps its own draft, so URL updates and host loader
  revalidation never interrupt typing or weaken session fences. The no-match
  view offers **Clear filters**, which clears `q`, `location` and `model`.
- Dialogs provide focus trapping/restoration through Datum's Radix-backed primitive,
  viewport-bounded scrolling, and explicit Cancel / Create record / Save changes.
  Native field errors have an accessible summary, field descriptions, and focus
  links; failed saves focus a summary while sanitized status stays visible.
- Forms carry no recordkeeping disclaimers. Why a create or edit trigger is
  unavailable ("Needs inventory management access", "Checking access…",
  "References unreadable", "Session expired — sign in again", "Managed
  elsewhere — not editable here", "Refresh to retry") is the trigger's
  tooltip and accessible description. The status line holds save results
  only and takes no space when empty; a create page, which has no trigger,
  shows the reason as its one line.
- Display name comes first. The form generates the record name, a random
  inventory ID, and never asks for it. One form keeps one ID, so a save
  repeated after an unknown outcome cannot create a second record. A Device
  has no display name: its form asks for none, and the result names its ID.
  Hints are one short line under the field they protect:
  "Can't be changed later" (planned slot, catalog model, plan
  location), "Real serial or system UUID required. Not an asset tag or
  provider ID", "Physical ports and parts only — no interfaces or IPs" and
  "No credentials or secrets" (evidence). An unreadable reference collection
  is an amber "list incomplete" line, never an empty list.
- Rules the browser cannot check are checked before any request and reported
  in the error summary on their field: a serial or a system UUID, a
  lowercase system UUID, unique component and lane IDs, and distinct cable
  ends. A rule the form checks while saving (such as a changed installation
  plan) shows its own message; only an API rejection reads as generic. Field
  patterns compile under the browser's unicode-sets mode.
- Dirty dismissal (Cancel, Escape, outside click, and router navigation) requests
  browser confirmation. Reload/close uses `beforeunload`. Pending dialog dismissal
  is disabled. Explicit navigation during a pending write requires a separate
  warning that leaving does not cancel the write. Unknown results keep the form
  open and disabled, with **Leave form**, not Cancel; leaving requires an explicit
  unknown-outcome warning. No retry or success is inferred from dismissal.
- Existing exact scopes, captured UID/resourceVersion baselines, after-await
  checks, denied-reference redaction, real hidden/logout/principal fences, and
  inert visible blur/focus remain. Session boundaries still discard private drafts;
  the router guard does not intercept explicit logout routes. Verification Unknown remains visible.

The inspected [staff-portal federation host](https://github.com/datum-cloud/staff-portal/blob/a0c4cd3e4bd9e0343ffe3310caaa25b160073b41/app/modules/plugins/client/federation-host.ts)
shares only Datum badge, button, card, icons, and skeleton, alongside React,
React DOM, router, and query singletons. Dialog, Breadcrumb, PageTitle, and the
existing field primitives are bundled from Fleet's installed Datum UI; no new
dependency or shared-module declaration is added. Controlled Dialog wraps the
existing guarded form handlers instead of adopting a new submission owner.
Portal `Table.Client` and `useTableUrlAdapter` remain application-local and are
not imported. The host's nested plugin Routes accept the additive task exposure.

Validation: provider and consumer suites/typechecks/builds, inventory Go race tests
with local disposable Kubernetes 1.37.0 envtest assets,
documentation links, and whitespace. Regression coverage includes all five create
kinds, all four supported label edits, separate location correction, native field
validation/focus, dirty dismissal, pending/unknown results, child routes/history,
default-only crafted URLs, StrictMode task activation, permission changes, and session transitions. Existing
real-handler tests continue to cover exact write bodies and operation fencing.
Local Chromium checks use only a temporary synthetic fetch harness: desktop and
390px mobile layout, dialog focus/dirty Escape/restoration, task routing, no page
overflow, and a scrollable location dialog capped at 90dvh. The harness is not
shipped. These are synthetic UI/accessibility checks, **not authenticated staff
portal acceptance**. No login manipulation, live mutation, deployment, or IAM
change occurred. Full authenticated/federated acceptance, catalog editing,
backend namespace restriction, and operational provisioning remain outside scope.

## Historical implementation phases

The additive [Site–Facility directory](site-facility-relationship.md) extends this
baseline with operational Site reads and provider-qualified premises identifiers.
Its identity/membership fields are managed by direct API, not new UI forms.

This phase does not publish,
deploy, change IAM membership, or change inventory ownership.
The [provider plugin](../../ui/provider/README.md) remains the existing staff-portal
Module Federation remote. The implemented inventory API, not the broader
[inventory proposal](../proposals/fleet-management/inventory.md), bounds the UI.

## Native Pencil comparison

Read and rendered the `asset-inventory.pen` design file with Pencil's
native Get, TakeScreenshot and Export tools. No design mutations were made.
Source SHA-256:
`1c20996c68b29206597c69ad2bd6b7833854b906427b2ec30d63b6afd0c40590`.

Inspected Physical Devices (`IqwfB`), Locations (`IReVL`), Site Detail (`fbmDU`),
Rack Detail (`Kick4`), Rack Elevation (`i8lb9P`), Cable Plant (`qLV4T`), device
create/edit (`owtU7`, `txtZw`), site registration (`lj6gc`), add-device panel
(`vSVae`), non-racked equipment (`GcX1u`), and cable creation (`zFUzi`).

| Design pattern | Before this phase | Local implementation |
| --- | --- | --- |
| Compact heading, search/filter, dense bordered rows | Duplicate Bare Metal and inventory headings; six large kind tiles | Host navigation, compact category navigation and one section heading; real model/facility/medium filters |
| Location drill-down | Generic record/relationship directory | Facility racks and facility-only equipment; descriptive facility → rack → equipment links |
| Front/rear elevation beside equipment | Placement text only | Recorded plan geometry beside equipment; separate unpositioned and non-unit mounts |
| Device identity and components | Read-only generic details | Hardware registration with typed components; immutable identity preserved in details |
| Cable plant and endpoints | Generic records | Endpoint columns, medium filter, lane details and typed endpoint creation |
| Restrained physical forms | Facility/Rack only | Facility, Rack, planned slot, Device and Cable creation with permission checks |

The result follows the actual design's information layout, not its invented
operational facts. The host sidebar is not duplicated. Phone layouts stack
sections and keep wide tables internally scrollable. This is not a claim of
pixel identity or completed authenticated staging acceptance.

## Supported workflows

- Browse Devices, Facilities, Racks, Planned slots (the API's DeviceClaim),
  Cables and Power feeds. Counts are loaded records, not verified hardware.
- Search recorded values; filter by actual model, facility and cable medium.
  Namespaced detail links, typed references and historical registrations remain.
- Rack elevation renders only complete, in-range RackUnits plans with a known
  front/rear face and known rack height. Blank units are unverified, never free
  capacity. Unknown placement stays in the explicit unpositioned section.
  Zero-U equipment is a full-height strip on its recorded side of its
  recorded face; without both it sits in a "zero-U, side not recorded" tray
  under the rack, and two on one strip are flagged like overlapping units.
  Multiple registrations do not select an
  active device. Overlapping plans are labeled for review, not resolved silently.
  Multi-unit plans render as one continuous block spanning their recorded unit
  range, with one detail link; overlapping plans occupy separate visual columns.
  Model height alone never supplies missing placement geometry.
  Occupancy is face-aware
  ([semantics](../operations/physical-inventory.md#rack-faces-depth-and-component-faces)):
  full-depth equipment, and equipment of unknown depth, is drawn on both
  elevations, muted and hatched on the far face and labelled "rear of" the
  equipment; half-depth equipment is drawn only on its mounted face, so the
  other face keeps its unverified dashes. Each block carries its depth source
  (reported, recorded on Device, catalog, or "depth unknown"). Overlaps on the
  same face are coloured red and labelled "records disagree" in the tooltip
  and accessible name; they are never blocked. The logic is in `ui/provider/src/lib/rack-faces.ts` and
  `device-depth.ts`.
  The Rack page layout is described under [Rack page](#rack-page-implemented).
- Create Facility/Rack facts; rack height is optional. Create an Installation
  plan at a known Facility or Rack (grouped Facilities / Racks) with unknown
  unit position, a required hardware model from the catalog (re-read at
  submit, like a Device's) and an optional expected serial, then separately register a Device with a real serial or
  system UUID and typed components. The Device form starts with the
  planned slot; a plan that already has a device reads "· has device" in
  amber. Selecting a plan or a catalog model never fills observed identity or
  components. Components are one dense table row each (ID, Name, Type,
  Connector, Positions).
  The form does not offer the `identity.unidentified` marker; record such a
  Device through the API. Directory and detail views show the marker and its
  reason as "No hardware identity".
  This is not an atomic multi-record workflow or an adoption operation.
- Create Cable records with a medium and named lanes using existing readable
  Device/PowerFeed components with recorded positions. Each lane is one row
  (ID, End A, End B); an end is picked device or feed first (grouped by
  readable rack, then power feeds), then port ("swp49/1"). A port that a
  recorded Cable already names is amber with "· cabled" and the Cable's name
  as its tooltip; the same port twice is red. New lanes default to `lane-N`.
  The form does not set an end's breakout lane; record it through the API.
  No guessed ports, cable lengths or live connectivity. Reference owner UID/resourceVersion is retained
  and checked before creation; the API still cannot atomically reserve endpoints.
- Edit display name only for records with established
  portal ownership, and never for a Device. No device identity, claim binding, components, topology,
  placement, lifecycle, status or operational changes are exposed through edit.
- Correct Device-reported location in a separate form, including the first report
  on an existing Device. Evidence reference, reason and explicit
  unknown geometry are retained without changing identity or claim binding.

## Authorization, ownership and concurrency

Device-reported locations and labelled claim fallback now share a placement
projection. See [Device-reported placement](device-reported-placement.md) for the
additive contract and ordinary authorized corrections, including first reports
on existing Devices. Immutable identity and claim binding remain intact.

The existing `fleet.datumapis.com-inventory-manager` role inherits the viewer and
adds create/update/patch for all ten kinds, project-wide. The UI uses
SelfSubjectAccessReviews and the signed-in principal's API request, never group
names or staff membership. The answer that enables a Create or Edit control is
checked once per kind and verb, shared by every record of that kind, and reused
for ten minutes: management access rarely changes. A new principal gets a new
query cache, and **Refresh inventory** checks again at once. Every write is
still checked at submit time and authorized by the server. Role/binding deployment and membership are separate
work; nothing here asserts their live state. There are no delete/status grants.

Inventory is direct API/operator-managed, not GitOps-only. Flux- or Argo-managed
records keep their writer until an explicit safe transition. This UI's
deliberately narrow display-name edit policy still requires exclusively
`fleet-staff-inventory-ui` managed fields, with no deletion/other-owner
markers. The separate reported-location editor permits operator-managed
Devices under normal manager authorization, excluding records with GitOps
markers from its UI. These markers are not server authorization or owner isolation. Location
record correction is not a handover or installation move.
New authorized API records do not require editing Git.

Before writes, the UI renews exact create/patch permission. Hardware references
are re-read and checked against selected UID/resourceVersion and lifecycle/type.
Each awaited prerequisite rechecks the operation authority. Edits freeze their
original UID/resourceVersion and use atomic JSON Patch test operations. They do
not silently adopt a refreshed baseline. No automatic write retries occur.

Existing session protections are retained: principal-isolated QueryClients,
operation invalidation at principal/navigation/unmount boundaries, operations
held (not retired) while the host re-runs its loaders or confirms the user on a
tab return, and a fresh cache even for a React-batched A→B→A principal change. Already-dispatched uncertain
outcomes stay unknown rather than becoming cancelled-success.

### Session boundary: a change of signed-in user (implemented)

The inventory treats a change of signed-in user, as the host observes it, as
the only session boundary. Nothing else discards loaded inventory or open forms,
and nothing is shown while the user is being confirmed.

**Decision (2026-11-24).** The earlier design treated hiding the tab
(`visibilitychange` to hidden, `pagehide`) and every host loader revalidation as
session boundaries. On each one the page masked the inventory behind "Checking
inventory access…", re-ran the host loaders, discarded the private query cache
and read all nine collections again. In use this flashed on every return to the
tab and on host events such as a theme change, and it cancelled in-flight saves.
That masking and re-reading was removed.

**Decision (2026-11-25): re-check the user when a tab returns.** Removing the
hidden/pagehide handling also removed the only re-check of the signed-in user
after a tab had been in the background or in the back-forward cache. If another
user signed in elsewhere meanwhile, the old user's inventory stayed on screen
and a save went out under the new session. The host does not cover this:

- The principal reaches the plugin only through the `layouts/milo.layout`
  loader data, read by `HostedInventory` (`useRouteLoaderData`) and the router
  subscription in `SessionQueries`. That loader calls `requireStaffUser`
  ([milo.layout.tsx L16-L18](https://github.com/datum-cloud/staff-portal/blob/ba00ea6322933632f87ca37a175a386163d1bf02/app/layouts/milo.layout.tsx#L16-L18)) and runs
  only on navigations and explicit revalidations.
- Staff-portal has no `focus`, `visibilitychange` or `pageshow` handling under
  `app/` (searched at staff-portal `ba00ea6`). Its only automatic
  `revalidate()` is the colour-scheme client hint
  ([client-hints.tsx L28-L29](https://github.com/datum-cloud/staff-portal/blob/ba00ea6322933632f87ca37a175a386163d1bf02/app/components/misc/client-hints.tsx#L28-L29)),
  and the root loader opts out of ordinary revalidation
  ([root.tsx L73-L85](https://github.com/datum-cloud/staff-portal/blob/ba00ea6322933632f87ca37a175a386163d1bf02/app/root.tsx#L73-L85)).
- The host's shared QueryClient
  ([query.ts L41-L47](https://github.com/datum-cloud/staff-portal/blob/ba00ea6322933632f87ca37a175a386163d1bf02/app/modules/tanstack/query.ts#L41-L47)) keeps
  TanStack's default refetch on window focus, but that refreshes host queries,
  not the Milo loader, so it never delivers a new principal to the plugin.

So `SessionQueries` re-checks the user itself (`useReturnCheck` in
`ui/provider/src/components/inventory-session-boundary.tsx`), invisibly:

1. Hiding the tab or `pagehide` *holds* the session's reads and operations.
   A hold is not a cancellation. Loaded data stays, and a read or save in flight
   simply waits: a read waits to start or to deliver its result, and a save
   waits before it dispatches its write (`InventoryOperation.settle()` runs
   immediately before every `dispatch()`).
2. Showing the tab again, or a `pageshow` (always when `persisted`, i.e. a
   back-forward-cache restore), calls the host's `router.revalidate()`, which
   re-runs the Milo loader.
3. When the host loaders have settled: if they name the same user, the hold is
   released and held reads and saves go on. If they name another user or no
   user, report an error, or `revalidate()` rejects, the session's operations
   are invalidated and its reads suspended. Held writes are never sent, and a
   new principal remounts the private cache, as for any change of user. After a
   failed check, a later successful check opens the session again for new work
   only.

No "Checking…" text, placeholder or re-render is shown for any of this, and a
same-user return makes no request except the host loader.

What happens now:

| Event | Inventory on screen | Private cache | Open forms and in-flight saves |
| --- | --- | --- | --- |
| Focus or blur | Unchanged | Kept | Unchanged |
| Tab hidden, then shown; `pagehide`, then `pageshow` (including a back-forward-cache restore); same user | Unchanged | Kept | Held while hidden and until the host confirms the user, then continue |
| Tab return or `pageshow` that finds another user, no user, or cannot confirm the user | Replaced (another user) or session expired / host error | Replaced or discarded | Ended; a held write is never sent |
| Host loader revalidation, same user (for example a theme change) | Unchanged | Kept | New reads and saves wait while the loaders run, then continue |
| Filter, record or tab change (presentation navigation) | Stays until the host finishes loading | Kept | Operations pause while the navigation is pending |
| Change of non-presentation URL parameters | Stays until the host finishes loading | Replaced | Ended |
| Change of signed-in user, including a fast A→B→A change | Replaced | Replaced, one fresh read | Ended; nothing transfers to the new user |
| Sign-out | Session expired state | Discarded | Ended |

Retained protections:

- One private QueryClient per signed-in user, never the host's shared client.
- The API authenticates and authorizes every request as the caller, through the
  staff portal's caller-preserving proxy.
- Submit-time permission checks, after-await operation checks, and atomic
  UID/resourceVersion JSON Patch tests on edits, so a stale page cannot
  overwrite a changed record.
- A write that Fleet's admission refuses shows Fleet's reason, not a missing
  permission, although both can answer 403. Every form asks `fleetRefusal` in
  `lib/failure.ts` first. The API server's own text is never shown: any other
  answer gives only its status or the form's own words.
- 401 and 403 responses are handled where they occur: expired sessions and
  denials are shown, and denied references are redacted from the view.
- Dispatched saves whose outcome is uncertain are reported as unknown, never as
  success.

Limit: a write already dispatched before the tab was hidden is not recalled; its
result is reported as unknown if the user turns out to have changed. A denial or
permission change that happens while the page is idle is seen on the next read
or save, as on other staff-portal pages. Refresh inventory re-reads on demand
and re-checks management access with a SelfSubjectAccessReview.

Tests (`ui/provider/src/components/`):

- `inventory-return-check.test.tsx`: the real inventory page. A same-user return
  shows nothing and requests nothing but the host loader, and a held create
  resumes. Refresh during a check reads nothing until it resolves. A different
  user on return removes the old records, and the held create is never sent. A
  back-forward-cache `pageshow` re-checks, with or without a `pagehide` first.
  A failed check sends nothing.
- `inventory-visible-focus-save.test.tsx`: create, display-name and placement
  saves held at their permission review or baseline read across a tab return,
  for the same and another user.
- `reviewer-exact-staging.test.tsx`: overlapping return checks stay held until
  the newest loader finishes, and logout or host failure on return (immediate
  and held) removes the private page and refuses held work.
- `adversarial-review.test.tsx`: a check answered after another `pagehide`
  keeps work held until the next return.
- `inventory-session-boundary.test.tsx`: same-user revalidation, hidden and
  `pagehide` keep data and authority. A failed check stays closed until a later
  check succeeds.
- `inventory-navigation-safety.test.tsx`: a same-user host revalidation holds a
  pending save, then lets it finish with one write.

### Regression evidence and acceptance limits

The evidence below predates the 2026-11-24 session-boundary change. Statements
about hidden/pagehide masking describe removed behaviour. The background-return
check was restored on 2026-11-25 without masking (see
[Session boundary](#session-boundary-a-change-of-signed-in-user-implemented)),
and its generation, after-pagehide, failed-check and logout/failure tests were
restored in that form.

The inventory contract has no provenance,
Device source identity, component source references, reported-placement method
or snapshot digest, and no built-in NetBox importer/planner. The portal does not
restore those fields as compatibility inputs or infer writer ownership from them.
Display-name edits retain managed-field ownership checks; both label and location
patches retain exact UID/resourceVersion guards. Creation metadata is display
history only, never evidence of a current Device or verified placement.
The visible-focus no-op and actual host/background authority fences are unchanged.

The actual-component stable-controls matrix covers all five create kinds,
display-name and location editing, collapsed/expanded access, and StrictMode.
Repeated visible blur/focus preserves exact markup, DOM nodes, enabled controls,
drafts, disclosures and captured operation authority with no added requests.
Hosted pending-save tests cover delayed permission, baseline reads and dispatch;
saves continue across visible focus with the original UID/resourceVersion tests.
The same hosted cases revoke pending work across true hidden/visible and principal
changes; already-dispatched results never publish success into the new view.
Inventory-page tests also drive the query focus manager and assert no added
requests. Previous blur-revocation cases now use real hidden/pagehide or explicit
host boundaries, retaining delayed-operation, A→B→A, denied-read and unknown-write
coverage. These tests are local regression evidence, not independent signoff.

Earlier synthetic browser geometry/keyboard checks
exercised the now-superseded disabled-view behavior; they are not acceptance
evidence for this revision. Authenticated Safari URL-bar acceptance remains
unverified.
Independent review, CI and authenticated staging/Safari acceptance remain release
gates; this work does not change inventory, IAM or imported data.

Temporarily restoring the management form's blur invalidation fails 29 of 56
focused stable-controls/pending-save tests; the mutation was removed before the
full passing run. This is sensitivity evidence, not independent review.

Revised synthetic browser checks at 390px retain identical markup, form/control
nodes, bounding rectangles and request counters across visible blur/focus for
all five create kinds with collapsed/expanded access, plus display-name and
location editors. Native Tab advances to an enabled form input; subsequent
synthetic blur/focus retains that focus and markup without requests. Pagehide
removes forms, held pageshow verification keeps them absent, and release restores
fresh data without old drafts. No writes occurred. These are synthetic Chromium
DOM/geometry/event checks, not real browser-chrome or Safari acceptance. The owned
tab and fixture server were closed after checking.

For an optional synthetic browser check, run from `ui/provider`:

```sh
pnpm exec vite --config vitest.config.ts --host 127.0.0.1 --port 7793
```

Open `/session-fixture.html`. This mounts the actual inventory page and boundary
under a synthetic host loader, not the preview bypass. API calls are handled in
memory; writes return a synthetic failure and never reach an API. The console's
`inventorySessionFixture` exposes `hold(boolean)`, `release()`,
`principal(string|null)`, `denied(boolean)`, and `stats()`. Blur/focus should
do nothing. Pagehide/pageshow re-runs the host loader with no visible change. A
principal change replaces the data. This harness
is not a production build entry and is not evidence of real Safari acceptance.

Read-only users browse without enabled writes. No-read and direct-link denials
show calm access guidance, not empty/zero inventory. Partial collection failures
preserve readable sections and do not offer inaccessible references as choices.
401, 403, 404 and transient errors remain distinct. Submit denial retains safe
input, blocks retries and explains the change. Restricted cached records are
removed on an observed denial/session boundary. Reads are manually refreshed;
this is not instantaneous notification of a server-side grant change during an
idle session. Detail pages now offer the same explicit Refresh inventory action.

A failed submit-time reference read is distinct from a denied write. It carries
the reference kind and namespace, removes that kind's cached records and form
choices conservatively across the current view, and clears selected references
without discarding unrelated user-entered fields. In-flight inventory reads are
cancelled before cached records are removed. Session expiry hides all kinds.
Reopening inventory starts a fresh access evaluation; refreshing an existing view
does not clear its recorded read failures. Search indexes explicit visible fields
and readable endpoint identities, not raw records or redacted references.

### Retained host source evidence

The prior implementation inspected staff-portal source at
`b1489125fe5b77ea6fc379ad378c8e1951174de5`: `app/server/routes/internal.ts`
accepts methods under `/api/internal/*`; `app/server/lib/proxy.ts` forwards body,
Content-Type and the caller's token, supporting SSAR POST, inventory POST and
JSON Patch. Authentication and same-origin middleware still apply. Successful
responses use an HTTP 200 `data` envelope; failures retain actual HTTP status
and an `error` string. No new proxy method is assumed by the added forms.

The protected `layouts/milo.layout` loader supplies the IAM User metadata
UID/name. The host QueryClient is a singleton and must not be reused for private
inventory across principals. The existing plugin boundary provides the isolated
cache and synchronous router invalidation. Source support does not prove the
deployed revision, upstream SSAR permission, or authenticated runtime behavior.

## Device connection view (implemented)

Device detail's primary view is the device picture and the component table
under it (see [Device page](#device-page-picture-and-component-table)). It
is the one place the page lists the Device's components and what each is
cabled to. It joins the Device's typed
components to the Cable lanes that name them, using the Cables, Devices,
PowerFeeds and DeviceTypes the Inventory tab already lists. It adds no
requests, API fields or permissions.

`deviceConnections()` in `ui/provider/src/lib/device-connections.ts` is a
pure join. It returns one link per component position and per claiming lane,
grouped as power, network, console, pass-through, modules and items, or not
on this Device. Each link has one of five record states:

| State | Glyph | Meaning |
| --- | --- | --- |
| Cable recorded | ● | Exactly one Cable lane names the position, and the readable peer records the far component and position. |
| No cable recorded | ○ | No readable Cable names the position. This means unknown, not free. |
| Records disagree | ! | Two or more lanes occupy the position or the far port (distinct breakout lanes do not), or a Cable names a component or position that this Device or the peer does not record. Every claiming Cable is shown; the reason ("2 Cable lanes name this position.") is said once. |
| Peer unavailable | ? | The peer collection is denied, or the named peer record is not in the namespace. A denied peer shows no name, component, position or rating. A missing peer shows only what the Cable records, marked "record not found". |
| Device type only | ◇ | A DeviceType template whose id (matched by convention) is not recorded on the Device. |

A breakout cable end names a position and, optionally, a breakout lane (see
[cable ends](../operations/physical-inventory.md#cable-ends)). Ends on
distinct lanes of one position do not disagree; a whole-position end and a
lane end on the same position do. Views add "· lane 2" after the port. A
fan-out of distinct lanes ends an onward trace. PowerFeed peers show
their recorded supply rating. When a peer Device records an internal mapping
(FrontPort to RearPort, or PowerOutlet to PowerInlet), the link traces onward
for up to four hops, stopping at the first hop that is unrecorded, disputed
or unreadable. A Device's own internal mapping is shown on its local port.
When Cables cannot be read, the view says that connections are unknown and
classifies nothing: the picture draws every recorded port as unknown, and
the table still lists the components, without the State and Connected to
columns.

### Device page: picture and component table

The Device page shows two things, and nothing else competes with them: a
picture of the device and a dense table of its components. Top to bottom:

1. **Header.** The display name, the location line ("Facility · Rack · U2
   front", prefixed "Planned ·" only when it comes from the installation
   plan), then one facts strip: the model link (its label names the
   manufacturer, so it is not repeated) · Serial · Asset tag · Draw. Empty
   facts are hidden, including the draw when nothing reports one (each
   PSU's card still says "Not reported"). The draw is short ("358 W", "≥"
   when only some PSUs report, ◷ when stale); its age and "observed, not
   verified" are the tooltip and accessible text. A Device whose model is
   not from a readable catalog shows the recorded model; the reason is its
   tooltip and the catalog banner. A Device's name cannot be edited. Issue
   banners follow, one compact line each.
2. **Picture.** Always shown, never toggled. The drawn faceplate when the
   DeviceType records a layout (see [Faceplate drawing](#faceplate-drawing)),
   otherwise the grouped port tiles captioned "Layout not recorded". Faces
   carry short labels, "Front" and "Rear", with the rack face added only
   when the Device is mounted reversed ("Front · rack rear"); the full title
   stays each face's accessible name. Drawn faces are scaled whole to their
   column, between 1.15 px/mm and the 1.9 px/mm drawing scale (0.7 px/mm
   below 600 px wide), so front and rear sit side by side when both fit and
   stack otherwise; a face too wide for its frame scrolls inside it. The
   picture has no outer frame (each chassis is its own) and no "Not on the
   faceplate" tray: the table lists those components. Clicking, tapping
   or Enter on a port opens the shared card.
3. **Component table,** directly under the picture. One row per component,
   about 30 px high, 13 px type, no wrapping (a breakout listing several
   peers is the exception) and tabular figures. Columns:
   - **Component**: the name. The component id is its tooltip. A lane end
     that matches no recorded position adds "· position 0" or "· position
     not recorded".
   - **Type**: short words ("Network", "Power inlet", "Module"), with the
     connector and any "4 positions" muted inline.
   - **Face**: "Front", "Rear" or "Face unknown", by the same rule as the
     picture's labels.
   - **State**: the glyph and words of the record states below, never
     colour alone. Modules and items that no Cable names read "■ Component
     recorded". The reason for a disagreement is the cell's tooltip and
     accessible text; a soft opposite-face check shows a short "· Check"
     with its sentence the same way.
   - **Connected to**: the peer link, then "via" and the Cable as a small
     secondary link, with the Cable's medium and lane as its tooltip. A
     peer's rating or "You cannot read this peer" is the tooltip and
     accessible text. A recorded path beyond the peer reads "+1 hop", with
     the full trace in words ("via internal path to Rear 1, then Cat6 patch
     rear 1 to Management a01 · ge1") as its tooltip and accessible text; the
     port card lists the same path. No cable recorded reads "Unknown",
     never an empty cell. A breakout lists each cabled position and "No
     cable recorded at position 1, 3, 4".
   - **Serial** and **Asset tag** appear only when some component records
     one.

   Rows follow the picture's groups (power, network, console, pass-through,
   modules and items), then components that only a Cable names, then Cable
   lane ends `deviceConnections()` cannot place (see below). With Cables
   denied the table has Component, Type, Face and any Serial and Asset tag
   columns.

   The table's header row holds the one count line ("9 ports · 4 recorded ·
   1 disagree · 4 device type only"), which also describes the table for
   assistive technology. With Cables denied it reads "5 components · Cable
   records are unavailable to you." There is no legend: each state is its
   glyph and words in place, and "· catalog unavailable" joins the count
   line when the catalog cannot be read.
4. **Cards:** the picture and table sit in a card of the Device's page, with
   Identity, Location and the rest (see
   [Device page cards](#device-page-cards-implemented-in-the-ui)), then the
   **Record** section.

**MAC addresses.** A recorded network interface whose name matches a
component's name or id puts its MAC address in a **MAC address** column,
shown only when some row has one (`interfaceAddresses()` in
`lib/device-connections.ts`). Interfaces that match no component are listed
in Hardware & management. Once BMC discovery has read the host NICs, a
recorded MAC that no host NIC reports is amber, with "No host NIC reports
this MAC address" as its tooltip and accessible text.

**Installed hardware.** A server's Hardware card shows it.
Capacity inventory comes only from `MachineCapacity.status.hardware`: exactly one
capacity in the inventory namespace must reference this Device by name and its
registration annotation must match the Device UID. A missing record or observation,
unreadable collection, ambiguous reference or unverified incarnation is not an
empty hardware inventory. The Redfish commissioning collector counts processors as
sockets and sums their cores; the capacity projector also carries memory capacity,
disk names and sizes, interface names and speeds, and boot mode when available.
Threads, GPUs, disk media/bus and interface type are displayed if supplied, not
inferred. Counts are per reported list, never a combined chassis or disk count.

Read-only BMC discovery separately reports physical drive identities and attributes
per Redfish System in `Device.status.discovery.inventory`, with the observation's
own timestamp and endpoint. Missing storage is unknown; a reported empty storage
collection means zero reported drives. Capacity disk names are not joined to drive
IDs or serials. Capacity interfaces do not carry MAC addresses. Host NICs, manager
NICs, recorded interface MACs and unmapped recorded MACs retain their sources.
DeviceType detail shows model component templates and links to its Devices tab:
installed hardware is a fact about an individual Device, never inferred from a type.

**Highlight.** Hovering or focusing a row outlines that component in the
picture, and hovering or focusing a picture port (or hovering a drawn
module) outlines its row. Both use a `--ring` outline, not colour alone,
from one piece of state in `DeviceConnections` (`ComponentHighlight` in
`device-faceplate.tsx`). Touch does not highlight; a tap opens the card.

The page has one view: the picture and the table. A `view` value in a link,
such as `diagram`, `table` or `picture`, is ignored and shows the default
page.

`deviceConnections()` drops a Cable lane end that names a recorded component
at a position below 1, or with no position (an omitted position decodes as
0). `unmatchedLinks()` returns those ends with their peer resolved under the
same access rules, and the table lists them last as "Records disagree" rows
with the reason. So every Cable that names the Device appears in the table.

The tabs carry no component counts or badges.

The Device's tabs were **Location** and **Hardware & management**. Their
facts are now on the Location card and, for a server, the BMC and discovery
card; the Location card names placement, report, planned slot and depth
as their own rows.
Location states each fact once: **Placement** holds only
the basis, units, height and face ("Reported · U2 · 1U · front"), because
the header names the facility and rack and depth has its own fact; the
**Placement report** gives the revision, observation time and "not
physically verified", with the reason and evidence on a small second line;
**Planned slot** links the claim the hardware was placed against;
**Depth for rack conflicts** is unchanged, followed by the catalog size and
any recorded size. **Correct location** (or **Add reported location**) sits
on the Placement row and stays behind its permission check, with the reason
as its tooltip. Its dialog is two columns: Facility | Rack, Position |
Height, Face | Depth, Zero-U side, then Observed at | Evidence and the
reason. Observed at is a date-time picker (see [Form controls](#form-controls-implemented)). Choosing a rack sets its facility; changing the facility clears a
rack outside it. Hardware & management groups its
facts into the installed hardware and physical drives sections described above,
**Device identity & network interfaces** (the reported
model when a catalog model is assigned, system UUID, MAC addresses without
an interface, and a small table of interfaces that match no component) and
**Management** (management endpoint and provider host), plus small tables
for **Internal paths** and **Service references** when recorded. Empty
facts and sections are hidden. The model is stated once, in the header
strip.

### Device page: BMC discovery status

BMC discovery is the only writer of `Device.status` (see
[BMC discovery](../operations/bmc-discovery.md)). The UI reads it from the
same Device list as spec; it has no other request. `lib/device-discovery.ts`
derives what the page shows and mirrors the comparisons in
`internal/bmcdiscovery/status.go`; `components/device-discovery.tsx` draws
it. Red is a disagreement or failure, amber needs checking, and OK stays
plain: there is no green. Every reason is a tooltip and accessible text.

- **Header chip.** One chip ends the identity strip once status exists:
  "BMC ✓" when all five conditions are True; else the first False condition
  in discovery order, red ("BMC unreachable", "BMC key not approved", "BMC
  key changed", "BMC auth failed", "BMC not read", "Identity mismatch",
  "BMC key shared"); else "BMC ?" in amber.
- **Hardware: expected next to observed.** When discovery has read a
  System, a Field | Expected | Observed table replaces the reported model
  and system UUID facts: Serial, Model, Manufacturer, System UUID and SKU.
  The observed power state is in the header strip (see
  [Device page: power](#device-page-power-implemented-in-the-ui)). Expected is `spec.identity`
  and is blank where spec does not record the field. The compared System is
  the one reporting the spec system UUID, else the spec serial (as serial
  number or SKU), else the only System; with several candidates the table is
  hidden and the IdentityMatched chip carries the reason. An observed value
  is red when IdentityMatched is False with SerialMismatch, ModelMismatch or
  SystemUUIDMismatch for that field (the condition message is the tooltip),
  or when it differs by discovery's rule (a vendor prefix on the model is
  allowed). Manufacturer is shown but, as in discovery, not compared. The
  page never calls identity verified.
- **Observation from another endpoint.** When the retained inventory was
  read from an endpoint other than `spec.bmc.endpoint` (or spec records no
  endpoint), discovery reports
  IdentityMatched Unknown with StaleObservation, so the page compares
  nothing: observed values are amber with "Read from … ; spec.bmc.endpoint
  is …" as the tooltip, no spec MAC is marked unobserved, and a TLS key
  read from another endpoint is amber before anyone approves it.
- **Host NICs.** `systems[].networkInterfaces` of the compared System, one
  row each: NIC, MAC address, Link, and Speed when reported. A link that is
  not up (LinkDown, NoLink or not reported) is amber with the raw
  `linkStatus` as its tooltip. An observed MAC that `spec.interfaces`
  records is followed by that interface's name; matching is by MAC address
  only, never by name. When spec interfaces match no component, their table
  sits beside the host NICs, with a spec MAC no NIC reports in amber.
  Interfaces that match a component keep their MAC in the component table,
  so no MAC is listed twice.
- **Management.** The five conditions as one line of chips (Reachable, Auth,
  Inventory, Identity, Key unique), each with type, status, reason and
  message as its tooltip: red ✕ for False, amber ? for Unknown or absent,
  plain for True. Then **Last attempt** (relative, absolute time as the
  tooltip; the attempt endpoint is added in amber only when it differs from
  `spec.bmc.endpoint`), **TLS key** (the SHA-256 shortened, full value as
  the tooltip, with Copy), **Key expiry** (amber within 30 days, red once
  expired), and **Key approval**: Approved when Authenticated is True, "Not
  approved" in amber for PinNotApproved, red for PinMismatch, and hidden for
  other reasons. Then a BMC table (Manager, Model, Firmware, and the service
  root's Redfish version, Vendor and Product; empty columns hidden) and the
  manager NICs in the same NIC table form.
- **Before discovery.** A Device with a BMC endpoint and no status adds one
  muted "Not discovered" fact under Management and nothing else.
- **Unreadable Devices.** Status arrives only inside a readable Device. A
  denied or redacted Device collection shows the access state, never a
  Device or its status.

The preview fixtures carry discovery status on three servers: a01-01
(matched, powered on, NICs up, key approved), a01-02 (serial mismatch, a
spec MAC not observed, an interface outside the component list) and a01-05
(key not approved, certificate expiring in 12 days, one host NIC down).
`device-discovery.test.ts` and `device-discovery.test.tsx` cover the
comparison and mismatch marking, condition chips and tooltips,
PinNotApproved, expiry tones, link states, MAC matching without name
mapping, the no-status case and denied Devices.

`device-connections.test.tsx` covers the picture with no toggle, the table
columns and rows (unmatched lanes included), conditional serial and asset
columns, the single count line, the absence of a legend and a diagram
(every `view` value is the default page), the highlight in both directions, denied peers and denied
Cables. `inventory-record-layout.test.tsx` covers the drawn and tiled
pictures on the fixture pages, the header strip and the Edit button's
description.

### Device page: power (implemented in the UI)

Staff power a Device on or off, or reset it, from the Device page by creating a
staff `DevicePowerOperation`. The UI is tested against synthetic data, not live
hardware. It offers only actions discovery explicitly observed. The coordinator decides
admission. The page repeats only the checks its records show; discovery age
is left to the coordinator, because the page does not know the configured
discovery interval.

- **Header.** The identity strip shows **Power state** with the observed state
  of the System discovery compares (amber when read from another endpoint),
  then how long ago discovery read it (`status.discovery.inventory.observedAt`;
  the full time is the tooltip). A read over two hours old is amber and says
  "Stale": it is the age past which the manager reports a Machine's power as
  `Unknown` (`DISCOVERY_MAX_AGE_MS`). A read is marked the same way when
  custody's last operation finished at or after it, because the operation may
  have changed the power. When that operation is a power operation that proved
  the state later than the read, the strip shows the proven state and its time
  instead. `lib/power-reading.ts` follows the manager's rule
  (`PowerReading` in `internal/custody/power.go`), and
  `power-reading-vectors.json` tests both against the same cases. While custody
  cannot be read, only the age counts. The dot before each server's name in a
  site's server list follows the same rule, from the custodies the list already
  reads: an amber ring is a state that may no longer hold, and its label says
  why. The latest power operation follows the state as a
  badge while it runs and for an hour after it ends. "Power state" is the
  server's own state; the Devices list's **Power feed** column is the feed its
  PSUs reach in the Cable records.
- **Power button.** It sits in the header actions. Users for whom a
  SelfSubjectAccessReview does not allow `create` on `devicepoweroperations` in
  `default` do not see it. The answer is cached and rechecked on
  **Refresh inventory**, like the inventory management checks. The button is
  disabled, with the reason as its tooltip and accessible description, when:
  discovery has not read the inventory, read another BMC endpoint, or has not
  read the System with the recorded system UUID; no system UUID is recorded;
  the System offers no power action; IdentityMatched is not True at the
  Device's generation; the BMC key was not read at the recorded endpoint, or
  another Device shares it; custody is missing or unreadable;
  the holder is `Allocation` or `Release` ("Allocated to a
  customer") or `Retired`; custody has an active
  operation; the holder is `Service` without one; a power operation for the
  Device has not ended; the caller's
  identity or the operations list cannot be read.
- **Dialog.** The user chooses an action and enters a required reason (at
  most 512 characters). The actions are those the System with the recorded
  system UUID lists in `resetTypes`, in the order On, Force off, Force restart,
  Power cycle. `ForceOff`, `ForceRestart` and `PowerCycle` ask again: the
  confirmation and its button name the server ("Force restart Compute
  a01-01").
- **Request.** One POST with `metadata.generateName`, the
  `fleet.datumapis.com/device-uid` label set to the Device's UID, `spec.creator`
  set to the caller's username and, when present, UID from a SelfSubjectReview through the
  same proxy, `spec.deviceRef` with the Device's name,
  `spec.authority.serviceRequest.reason`, `spec.action`, and
  `spec.expectedSystemUUID` set to the recorded system UUID in lower case. The
  creator UID identifies the authenticated caller, not an inventory object. No field is typed by hand except
  the reason. A denied (401, 403) or rejected
  (422) create, or a failure before the POST is sent, reports that nothing
  was created. Any other failure after sending is an unknown outcome: because
  the name is generated, a second POST would be a second operation, so the
  control stays disabled until the Device page is opened again. As in the
  location correction, leaving the page, a session or navigation change, or a
  changed Device closes an open request without sending it.
- **Operations tab.** Up to 20 power operations for the Device, newest first:
  Time, Action, Result, Power (before → after, with when the command was sent
  and the reset evidence as the tooltip), Creator, Reason. The tab carries the
  count, or an amber `?` when the list is unreadable. An unreadable list shows
  the package's restricted state when the read is denied (401, 403) and its
  error state with Retry when it failed; the status is the tooltip. The
  server's error message is never shown. Results: Pending,
  Starting, Sent and Verifying (dashed); Succeeded (plain); Refused (red, a
  `Failed` that custody never admitted) or Failed (red, admitted, so a command
  may have been sent); Expired (amber,
  `Cancelled` with `Expired`) or Cancelled (amber).
  The reason and message are the tooltip.
- **Updates.** Operations and custody are polled every 10 seconds, and every
  2 seconds while an operation runs; a failed read keeps polling. Operations
  are listed with a selector on the Device's `device-uid` label, and kept only
  when they name the Device. Custody counts as the Device's only when its
  `device-uid` label is the Device's UID.

Fixture builds grant the power permission, use a synthetic caller, and keep a
created operation in memory as `Pending`; nothing is sent. a01-01 is free with
a history covering each result, and a01-02 is allocated. `device-power.test.tsx` and
`device-power.test.ts` cover the offered actions, the required reason, the
destructive confirmation, the exact request body, the hidden and each disabled
state, each phase and result, and the unknown create outcome.

### Device page: capacity (implemented in the UI)

A server's page says whether it is sellable and who uses it, in one strip under
the identity facts. Its reads are the Capacity and Offerings tabs' own
(`machinecapacities`, `machineallocations` and `machineofferings` in the
provider project, same queries and 10-second refresh), matched to the Device by
`spec.deviceRef` in the inventory namespace.

- **Which Devices.** A server is a Device whose effective function is `server`
  (its own, else its DeviceType's class). A Device with no function whose
  model has no class is a server when it records a BMC endpoint or a
  MachineCapacity names it (`serverDevice`; see [Server test and Device function](#server-test-and-device-function)).
  Switches, PDUs and patch panels show no capacity strip. The effective-function
  part is the Go `IsServer` the server status projector uses to decide which
  Devices get a `ServerStatus`, and the Devices list uses the same test. A planned slot has no
  Device and no summary; the Servers page keeps its Delivered state.
- **Sale.** Fleet's summary of the server (`ServerStatus`, read by
  `lib/server-status.ts`), the same badge as the Servers page: the stage
  (Planned … Retired), followed by the health when it is not OK ("Qualified ·
  Needs action"). The badge is a button that opens a popover, by tap, click or
  keyboard, with the summary's sentence, the next step (linked to the Hardware
  tab), who holds the server, and, behind a closed Details disclosure, the
  reason codes as Fleet wrote them. Projects read by their "organization /
  project" labels. Without a summary, or with one older than two minutes, it
  reads Unknown and says why. The Devices list's sale state filter offers Needs
  action, Unknown health and each stage.
- **Location.** The server's `spec.locationRef`, with **Change** beside it
  (the Servers tab's Set Location dialog). A server without one reads "None",
  its reason in a popover, with **Set**: no new Machine is given it.
- **OS installs.** Whether the sale record has an install disk and port: "Set
  up", "Set up, not usable" when the hardware as last read no longer has them,
  or "Not set up", with **Install settings** beside it. See
  [Install settings](#install-settings).
- **Pool, Reserved for, Machine, Offerings.** The pool links to the Servers
  tab narrowed to it; the reserved project and the bound Machine link to the
  Machines views, and each offering links to that offering. Offerings are those whose capacity selector names the
  capacity's namespace and pool; one whose selector narrows further says so in
  its tooltip. A reserved-only offering is listed only while the server is
  reserved, since it sells nothing else.
- **No sale record.** A server no MachineCapacity names reads "No sale
  record", and so does the Sale filter's option for it.
  When the registration form's own check (`ineligibleReason`) passes, the strip
  offers **Register server**, which opens the registration form with this
  Device preselected from the form's own fresh read. Otherwise it lists what to
  do (record the serial number, record the system UUID, set lifecycle to
  Active, replace a placeholder identity, resolve a duplicate identity), with
  the check's reason as each item's tooltip.
- **Unreadable.** When the capacity read is denied or fails, the inventory
  page still renders and the strip reads "Unreadable" with "Permission denied"
  or "Read failed" and the status as the tooltip.

The Devices list adds a **Sale** column with the same badge and popover for
servers, empty for other Devices, and a muted dash with the reason when
capacity is unreadable. Beside a server's badge an arrow link, **Open on
Servers**, opens the Servers page narrowed to that server
(`?server=device:<namespace>/<name>`, never a sale record's own name), where
each physical server is listed once, joined to its sale record. The Filter
adds **Sale**: all servers, each state the Servers tab names, in its order,
and No sale record; it is kept in the URL as `capacity=` like the other
filters. While capacity cannot be read the filter is disabled with the reason
beside it and hides no rows, and a reason shared by every listed Device is
worked out from the whole list, not the filtered one. The
**Power feed** column (formerly "Power") shows the feeds the PSUs reach; a PSU
whose feed is not recorded is a muted dash with each PSU's reason as the
tooltip, not a `?`. A row's amber edge is kept only for a reason the row does
not share with every listed Device: a reason common to all of them (such as
no placement reported anywhere) stays in the row tooltip without marking every
row. The list sizes columns to their content and cuts long values with an
ellipsis, so the Devices list fits a 1280 px window; narrower content areas
scroll the table sideways.

Fixtures: `src/lib/fixtures.ts` adds capacity for example-srv-a01-01 (in use by
example-project-alpha's Machine web-01, with stale discovery evidence), a02-03
(available), a01-02 (reserved for example-project-bravo) and a01-05
(unhealthy) in pool `example-dc1-metal`, sold by the offering
`example-dc1-metal`; the allocation for web-01 is with the Machines tab's
fixtures in `src/lib/machine-fixtures.ts`, so every tab shows the same binding. a02-02 is registrable but
not capacity, a03-04 has a BMC but no serial or system UUID, and the leaf, PDU
and patch panel are not servers. `device-capacity.test.ts` and
`device-usage.test.tsx` cover the mapping, the checklist, the strip, the column,
the filter and the unreadable states.

### Install settings

**Implemented in the UI; tested with synthetic records.** A customer can
install an operating system only on a server whose sale record names an install
disk and a boot port (`spec.httpsInstall`). A server without them is assigned
allocation-only. **Install settings** sets, changes or clears both
(`components/install-settings-dialog.tsx`, `lib/install-settings.ts`).

- **Where.** In each row menu on All servers and beside **OS installs** in the
  Server page's Sale rows. It needs the same `patch` permission on sale records
  as Put up for sale. A planned server has neither, because admission refuses
  the field until a Device is attached; see
  [the field rules](inventory-capacity-registration.md).
- **Disks** are the drives Fleet observed on the Device's own system, shown
  with model, size and serial number. Empty bays and the BMC's virtual media are
  left out. A drive the allocator would refuse is listed, disabled, with the
  reason. When one drive keeps the whole server from being wiped, the dialog
  says so.
- **Ports** are the interfaces on the Device record, with their MAC addresses,
  because the allocator looks the boot port up there by name.
- **Add to record.** A port only the BMC reports is listed below, with a button
  that copies its name and MAC address onto the Device's `spec.interfaces`
  (`lib/record-port.ts`, `components/record-port.tsx`). A confirm step shows
  both first. It changes the record and never the server.
  - **The name** is the BMC's. The allocator and the HTTPS install accept any
    name that install settings also use. Only a qualification plan without a
    burn-in method needs a port named `primary`.
  - **When it is refused.** The BMC is not confirmed as this server's or was
    not read lately, the record is full or managed by GitOps, the name is taken
    or too long, the MAC address cannot name one port, or another port or
    Device has it. Admission compares ports within one Device only, so the page
    reads every Device before the confirm and again before the write. Two
    people adding one MAC address to two Devices at the same moment can still
    both succeed. A retired Device counts too, and the page names the record to
    delete: its release wipe may still boot by that address, and registration
    refuses a second Device with the same serial number until the first is
    deleted. Delete it only once no allocation holds it and its release wipe
    has finished, because custody starts no operation for a deleted Device. The
    portal cannot delete a Device: use a client that can.
  - **The write** is one JSON patch that tests the UID and `resourceVersion`
    the confirm step read. That step reads the Device again when it opens,
    because discovery updates the Device soon after a port is added. It needs
    `patch` on Devices, which the inventory editor and manager roles have.
  - **The NetBox importer** writes the same list, only for ports whose MAC
    address NetBox records. It applies without force and the list merges by
    name, so it keeps this entry. If NetBox later records the MAC address under
    another name, or the name with another MAC address, the importer's updates
    to that Device are refused until one entry is removed. The portal has no
    control for that: remove it with a client that can patch the Device.
- **What the UI cannot check.** Whether the cleaning policy has a method for
  each drive. Admission checks neither value against the hardware, so a setting
  that is wrong for another reason fails when the server is assigned.
- **A server that runs a workload.** Fleet pins the disk when a machine binds
  the server, and the customer's next install erases it. An adopted server
  already runs its project's workload before that bind. So a new disk on an
  adopted server, or on one a machine has, is named in a warning that needs a
  confirm. Custody or allocations that cannot be read count as a workload. A
  machine that has the server keeps its pinned disk, but Fleet can make a
  pending assignment again with the new one.
- **Before the write** the page reads the sale record, the Device, the
  allocations and custody again. It saves nothing when the disk or port can no
  longer be used, when the server cannot be read, or when a new disk
  was chosen and a workload appeared that staff did not confirm. Clearing
  skips these reads.
- **The write** is one merge patch guarded by the `resourceVersion` read. A
  conflict reads the record again and waits for a new click. Settings can be
  cleared even when the Device cannot be read.
- **A server in use** keeps the disk and port its allocation pinned. The dialog
  names the machine and says the change applies from the next assignment. An
  allocation still pending may be withdrawn and made again with the new values.
- **A server with no verified wipe.** Fleet assigns a server with these
  settings only when a verified wipe is its latest result. An allocation-only
  release runs no wipe; staff can then [wipe](#server-page-wipe) the free
  server. A server that
  nobody has held is accepted without one only where the manager runs with
  [`--physical-unverified-handoff`](../../config/README.md#unverified-handoff),
  which only lab roots may set and the UI cannot read. So setting them on any
  free server with no current wipe can take it out of supply, although a server
  nobody held still reads `Available`. The dialog says so and asks for a
  confirm. Clearing them offers it again as bare hardware, to a project it is
  reserved for, and with no wipe.
- **Clearing the settings of a used server.** Fleet assigns bare hardware
  without a wipe and [without looking for an earlier
  holder](device-custody.md#a-used-server-is-remembered), so the next holder
  may read what the last one left. The dialog says so and asks for a confirm
  when custody shows that someone held the server, or cannot be read. It never
  refuses; staff who want the server clean [wipe](#server-page-wipe) it first. It warns after a verified
  wipe too, because the page cannot tell who had the server after it, and
  during a release, whose wipe may have failed. It stays silent for a server
  nobody held, for an adopted one, which Fleet never offers as bare hardware,
  and while an active machine assigned with settings holds it, because its
  release wipes the server.
- **What the allocator checks.** The allocator also checks the wipe against
  the server's current drives and cleaning policy, so it can still refuse a
  wipe the dialog accepts.
- **Warnings that never block.** Put up for sale, its bulk form and Reserve say
  that customers won't be able to install an operating system when the settings
  are empty. Bare hardware is a real choice. A planned server gets no warning.

### Server page (implemented in the UI)

A Device that is a server opens the Server page instead of the plain Device
page (asset-clarity proposal §3 "The Server page", slice 6), laid out as a
header and one column of cards. It keeps the Device page's URL
(`inventory?kind=Device&record=…`). The proposal's own route,
`/servers/<device>`, needs a new host page registration and is left for later.
Network, power and passive Devices get the same header and cards, chosen by
function (see [Device page cards](#device-page-cards-implemented-in-the-ui)).

- **Which Devices.** The Servers list's test, `serverDevice` (`isServerDevice`
  in `lib/server-page.ts`); see
  [Server test and Device function](#server-test-and-device-function).
- **Header** (`ServerHeader` in `components/server-cards/header.tsx`). The name
  large, with the stage and health badges from `ServerStatus`, then one muted
  line of model, facility › rack › units and power state with its age, as the
  site page's header. The age, and the mark on an old read, are those of
  [Device page: power](#device-page-power-implemented-in-the-ui). The actions are **Power ▾** (the existing power control as a menu
  of the actions the BMC offers), **Qualify**
  ([below](#server-page-qualify)), **Wipe** ([below](#server-page-wipe)) and,
  while a stopped release needs it, **Recover**
  ([below](#server-page-recover)). The sale button, Edit record, refresh and
  More are left off this page; there is no BMC reset in the UI.
- **Cards** (`ServerCards`). Every card is the site page's `SiteSection` on a
  datum-ui Card, with the same header and no hint sentence in it. One card per
  topic, in page order. There are no tabs. Anything Fleet does not record reads
  "Not recorded", and a list of what is not reported is one muted line.
  - Identity: model (DeviceType link), manufacturer, serial, asset tag and
    system UUID.
  - Location: site, facility, rack, units, face, depth, whether a placement
    report or the planned slot says so (with the report's evidence) and the
    planned slot, with the editor that sets or corrects the reported placement
    and a link to the rack's elevation.
  - Power and health: observed power state and its age, draw when telemetry
    reports it, the BMC chip and the Reachable, Auth and Identity conditions,
    health with its reason and next step from `serverState`, and the last
    discovery attempt. A missing or stale summary reads Unknown, never OK.
  - Network: the BMC address, then each recorded port with the switch port its
    Cable reaches, and the link, speed and switch traffic when reported. When
    the ports carry no MAC, the interfaces follow with their MAC, link and
    speed. Host IP addresses come from the Device's `spec.addresses`, which
    the inventory importer writes.
  - Lifecycle: stage and how long, held by, customer, project, allocation and
    the Device's own lifecycle, then the sale record as label and value rows:
    the OS first (see
    [Server page: operation banner and OS row](#server-page-operation-banner-and-os-row)),
    then sale state, pool, Location with Change, Reserved for, Machine,
    offerings, or the register step.
  - Hardware: CPU, cores, memory, disks, NICs, GPUs and boot mode from the sale
    record's `status.hardware` when exactly one record names this Device
    incarnation, else what the BMC observed, then each drive the BMC reports.
  - Power feeds: each PSU's feed, PDU outlet, rating and draw; a column with
    nothing reported is left out.
  - Firmware: the BMC's version and the drives' versions, counted.
  - Components and cabling: the Device page's picture and component table.
  - BMC and discovery: the Device page's identity and NIC comparisons,
    management facts and discovery health.
  - History and Records, collapsed at the bottom: the server's timeline
    (slice P5), ending in **All operations** (the Operations page filtered to
    the server), and the API records behind the page.
- **Words.** Every Server page word is in `SERVER_PAGE` (its `cards` part for
  the header and cards) and `HOLDER_WORDS` in `ui/shared/wording.ts`.

The fixture preview has no metrics, so switch traffic is left out there.
`server-page.test.tsx` covers a healthy server, one needing action, one in use,
one with no summary, a stale summary, Not recorded values, the operation banner
and OS row, the header's actions, the collapsed cards, ports and feeds, and a
non-server Device; `lib/server-page.test.ts` covers the row logic. The
screenshot list captures `server-detail`, `server-page-healthy`,
`server-page-needs-action`, `server-page-no-summary`, `server-page-hardware` and
`server-page-history`.

- **History (slice P5).** The Server page's History tab tells the server's
  changes and operations as Fleet's ActivityPolicy sentences (actor, reason,
  bulk request) and its notes (AssetNote, D18 with D10 A) in one timeline; see
  `ui/provider/README.md`. A request's entries are read from two 30-day
  windows, up to 2,000. It replaces the History placeholder this page
  carried since slice 6.
- **Operations (slice P4).** A Server page has no operations card: what
  runs is the header's banner, and the History card's **All operations**
  opens the Operations page filtered to the server (`op_server`), which then
  lists every operation of that Device, however old. All servers and the
  Operations page are described in `ui/provider/README.md`.

### Server page: operation banner and OS row

- **Banner.** One slim row directly under the header's facts line
  (`components/server-cards/operation-banner.tsx`, read by
  `lib/operation-banner.ts`). It shows while an install, wipe, BMC reset or
  qualification runs, or after one ended Failed, Refused, Result unknown,
  Interrupted or Stopped; Succeeded, Cancelled and no operation show none,
  and there is at most one. The page reads only this Device's operations of
  those four kinds, by the device-uid label custody requires before it
  admits one, every 10 s. When a kind cannot be read the banner reads
  **Operations could not be read**, never nothing. The operation is
  custody's active one when it is one of those kinds. When custody was read
  and names none, a listed record that still looks running does not show as
  running, unless custody has not admitted it yet (Pending). Else it is the
  newest that runs, else the newest that ended.
- **When an ended banner clears.** A Failed, Refused, Result unknown,
  Interrupted or Stopped banner stands until a newer install, wipe, BMC
  reset or qualification starts or ends, or for 7 days after it ended.
  Custody records no time for a holder change, so a new holder does not
  clear it. A spinner or icon, a bold noun-first lead ("Install
  stalled", "Wipe resuming"; only a running step leads with a verb,
  "Installing Debian 12"), muted details (the step, time so far, Must finish
  by, No report for, Was due, and for an ended one the step it stopped at,
  the disk effect and the end), then the API's own Next sentence
  (`progress.stalledMessage`, `progress.overdueMessage` or
  `outcome.nextMessage`, as written) and **Open detail**. Tint is info while
  it runs, warning when it needs a look, destructive only for Failed. Times
  are UTC; a deadline is absolute and so far is a duration. Until an
  operation has a page of its own, Open detail opens the Operations page
  filtered to the server. Power operations and wipe requests have no banner.
  A Failed operation with no recorded outcome reads "<kind> failed", with no
  step, disk effect or Next, as nothing says what it did. An install's lead
  names its image by the catalog label the install recorded when it was
  admitted, and only by that; the raw image name is the lead's tooltip. It
  reads "Reinstalling" when the boot disk record says Installed or Existing
  system, as the record keeps its last value while an install runs.
- **OS row.** The first row under Sale record (`lib/server-os.ts`). Its only
  source is the boot disk record on the server's summary,
  `status.operatingSystem` (see
  [the boot disk](server-status.md#the-boot-disk)), so it reads the same for
  a free server, one held for staff work and one a customer holds. No
  customer Machine is read, so the row needs no access to the customer's
  project. It shows no value while the summary loads. A failed read, a
  missing summary and one that is out of date read Unknown, and never the
  record from before. The newest successful installation is never read as
  what is on the disk. Otherwise it reads:
  - Installed: "Debian 12 · 15 Dec build · installed 3 hours ago", the
    image's label and build date in words, the time relative and in UTC. The
    exact image name is only in the tooltip. An image recorded without a
    label reads "Installed 3 hours ago"; Installed with no image reads
    Unknown.
  - NotInstalled: "Not installed".
  - ExistingSystem: "Existing system", with "Datum did not install it." in
    the tooltip.
  - Unknown: "Unknown", with the reason's sentence in the tooltip. NotRecorded
    reads "Not recorded yet". A reason the page does not know reads Unknown
    with a general sentence, never a success.
  - Once the summary's install is past waiting, in the phases the banner
    reads it running (a reported step, Dispatched or Verifying): "Installing"
    or, over an Installed or Existing system record, "Reinstalling", with the
    image label the install recorded. While the banner reads it waiting or
    starting, the row keeps the record's value. While the summary's operation
    is a wipe or a disk wipe: "Wiping". The record keeps its last value while either runs, so a
    release's wipe never reads as the image it is erasing (#1118).
- **Servers list.** The list shows no OS column. It already has ten columns
  (Server, Stage, Health, Where, Serial, Hardware, Operation, Customer,
  Offering and Next), and a free-text OS value would crowd Hardware and
  Operation on a laptop screen. The Server page carries it.
- **Words.** `OPERATION_BANNER_WORDS`, `SERVER_PAGE.cards.os`,
  `OS_STATE_WORDS` and `DISK_OS_REASON_WORDS` in `ui/shared/wording.ts`.
  `DISK_OS_REASON_WORDS` maps each API reason code to one staff sentence; a
  test reads the reason codes from the API types and fails when one has no
  sentence or the table has one the API does not name. The record's drive
  serials are not shown.

### Server page: Qualify

**Qualify** asks Fleet to qualify one server under its current plan. It is on
the Server page and in each row's menu on Servers, for a server with or
without a sale record. It is not on a project's Machines pages, and bulk
qualification is not built. `lib/commissioning.ts` holds the rules and the
request, `components/qualify-dialog.tsx` the dialog, and `QUALIFY_WORDS` its
words.

- **Where it is offered.** `qualifyUnavailable` reads the summary's stage,
  holder and first reason code, never its English next step. A server that a
  customer holds, that is being released, that is retired, or whose BMC has
  not been read has no menu entry; the Server page shows the button disabled
  with the reason. A reading or a summary that has only gone stale leaves it
  offered, as the dialog reads the live records, unless the last summary
  records a holder or a running operation. Without permission to create
  `devicecommissionings`, the button is hidden and the menu entry disabled.
- **The check.** The dialog reads the Device, its custody, its earlier
  requests, every plan, the other Devices, and the sale records and
  allocations that say whether the server is adopted. It lists every blocker
  the coordinator would refuse for. What the coordinator would wait for (a
  discovery that has not caught up) is a warning, and the request can still be
  sent. A server with no custody record is not blocked: the coordinator writes
  one. A server with no serial number is blocked too: admission takes it, but
  the site refuses it. The plan is chosen by `CurrentPlan`'s rule.
- **A server with install settings and a verified wipe.** Admitting a
  qualification raises custody's fence, so the wipe is no longer the current
  result, whether the run passes, fails or is stopped. The allocator then
  refuses the server for installs, also under
  `--physical-unverified-handoff`, because a wiped server was held before
  (`TestCommissioningEndsTheHandoffAWipeProved`). The dialog says so and needs
  a confirm. When the sale record cannot be read, it says that instead. A staff
  power action ends the wipe the same way, and Power does not warn yet. See
  [Install settings](#install-settings).
- **Left to Fleet.** How old discovery may be, and whether the site serves the
  Device, holds the plan's image and offers network boot. The browser cannot
  read these.
- **The request.** The one `hack/commissioning-request commission` prints:
  the plan's content as Go encodes it, its name, generation, digest and UID
  (or approval name, for a plan without a method), the `device-uid` label and
  the caller as creator. The browser computes the digest, so it needs HTTPS.
  `commissioning-vectors.json` holds Go's output for the cases where the two
  languages differ, and a test in each reads it. A plan bound to one server
  for a diagnostic needs a preflight record, so the dialog refers it to the
  tool.
- **Sending.** The dialog reads the records again and stops if a blocker
  appeared or the plan changed. It then sends one POST. The name is generated,
  so a request sent twice would qualify the server twice: after a reply that
  never came, the dialog does not offer to send again until the page is
  reloaded.
- **Results.** `operationOutcome` in `lib/operations.ts` labels every ended
  operation from `status.outcome`, in the words staff Activity uses, such as
  Interrupted or Result unknown. A run whose server failed ends in phase
  `Succeeded` with `status.evidence.result: Failed`, and reads as Failed, with
  the phase that failed and the mismatches. An operation that ended before
  outcomes were recorded reads from its phase. For a qualification, phase
  `Failed` means Fleet or the site refused the request (Refused) or never got
  a result (No result, by the reasons in `custody.Unproven`), and is not shown
  as a failed burn-in. Fleet records every diagnostic as Failed, as it never
  qualifies a server, so one that booted reads as Boot delivered or Boot not
  delivered.
- **No plan.** The dialog says what the server is: its model, serial and
  hardware, never its label keys. It counts a disk as Fleet's inspection does,
  only when it is present and has a capacity, as some BMCs also list empty USB
  entries. From here staff can create a plan.

### Server page: Wipe

**Implemented in the UI.** **Wipe** asks Fleet for a verified wipe of a free
server: one no customer holds, nothing runs on and no allocation names. It
creates a DeviceWipeRequest, and Fleet's release controller decides it from
live records. When it accepts, it runs up to three ordinary wipes, and the one
that succeeds makes the server available again.

- **Who sees it.** Only staff with the wipe request operator role; the page
  checks whether the caller may create wipe requests.
- **When it is off.** The button stays visible but disabled, with the reason as
  its tooltip. The first reason wins: the server is not Active, no system UUID
  is recorded, custody cannot be read or does not exist, a customer holds it,
  it is retired, an operation runs on it, staff hold it, or an earlier wipe
  request is still in progress.
- **From the Servers list.** Each row's ⋯ menu offers **Wipe…** to the same
  staff and opens the same dialog. The entry is disabled, with the reason,
  from what the row already shows: a customer holds the server or a Machine is
  bound to it, it is retired, an operation runs on it, or staff hold it. The
  dialog then runs every check above before it can send, so a reason the row
  cannot see, such as a wipe request still in progress, keeps it from sending.
  A request whose answer was lost keeps Wipe off on both pages until the page
  is loaded again.
- **Left to Fleet.** Whether an allocation names the server, whether it is
  adopted, whether a current wipe already proves it clean, and whether the
  drives can be wiped. A request Fleet refuses ends Refused with Fleet's
  reason.
- **The request.** A reason is required, at most 512 characters. Wiping erases
  every drive, so the dialog asks again, naming the server. The request names
  the caller as its creator, the server by name and by its Device UID label,
  and the system UUID on record. Its name is generated, so the page sends it
  once; when the answer is lost it stays off until the page is loaded again.
- **The outcome.** The latest request shows beside the button while it runs
  and for an hour after: Pending, Wiping, Wiped, Refused, Failed or Expired,
  with Fleet's reason and each wipe's result as the tooltip. Wipe requests and
  their wipes are listed on the Operations page and in the server's history.

### Server page: Recover

**Implemented in the UI.** **Recover** asks Fleet to wipe and release a server
whose release stopped. It creates a DeviceReleaseRecovery, and Fleet's release
controller decides it from live records; see
[recovering a stranded server](../operations/site-execution.md#recovering-a-stranded-server).

- **Who sees it.** Only staff with the release recovery operator role; the page
  checks whether the caller may create recoveries.
- **When it shows.** Only while a current `ServerStatus` has the stage Releasing
  and its next step is to create a recovery. The page matches Fleet's own step
  (`RECOVERY_STEP`), and the Go test `TestThePortalKnowsEveryRecoveryStep` fails
  when the two differ. It does not show when something else comes first, such as
  an operation to wait for, a drive to move or a cleaning policy to set. Nor does
  it show for a server that a Machine still has, although a recovery is one of
  the steps when that Machine's project is gone: use the runbook for that.
- **When it is off.** The button is disabled, with the reason as its tooltip:
  the server runs a workload Fleet did not install, no system UUID is recorded,
  custody or the recoveries cannot be read, a recovery or an operation is in
  progress, or no single allocation names a server whose custody was lost.
- **From the Servers list.** Each such row's ⋯ menu offers **Recover…** to the
  same staff and opens the same dialog, which runs the same checks.
- **What it names.** The dialog shows the allocation, holder and fence that the
  page read, and the request carries them with the Device's UID, the
  allocation's UID when it was read, and the system UUID. If any of them changes
  after **Continue**, the dialog asks again. Fleet refuses the request when
  custody changed since.
- **The request.** A reason is required, at most 512 characters. A recovery
  erases every drive, so the dialog asks again, naming the server. As with Wipe,
  it is sent once, and stays off after a lost answer until the page is loaded
  again.
- **The outcome.** The latest recovery shows beside the button while it runs and
  for an hour after: Pending, Accepted, Wiping, Releasing, Recovered, Refused,
  Failed, Cancelled or Expired, with Fleet's reason as the tooltip. When the
  last one did not succeed, the dialog says why above the form. Recoveries are
  not listed on the Operations page or in the server's history; their wipes are.

### Server page: Create plan

**Implemented in the UI.** The Qualify dialog offers **Create plan** when the
only thing in the way is the plan: none selects the server, several do, or the
current one uses a removed burn-in method. It creates one
`DeviceCommissioningPlan`. It sends nothing to the server and requests no
qualification: staff do that next, in the same dialog, with its own
confirmation. `components/create-plan.tsx` is the form,
`lib/commissioning-plan.ts` the rules, and `PLAN_WORDS` the words.

- **One plan per server.** `planSelector` alone chooses the labels: the three
  the NetBox importer writes (`source`, `type` and `id`), which together name
  one record. A Device without all three cannot get a plan here, and neither
  can one that shares them with another Device. A server imported again under
  the same ID matches its old plan.
- **Not while qualified.** A new plan ends the server's qualification and
  takes it off sale, so the page refuses while the sale record's `Prepared` is
  True. Without a definite answer there, it refuses while the latest result is
  a pass under the current plan (`qualifiedNow`).
- **The burn-in image** is the digest the server's site reports in
  `ServerStatus.status.burnInImageDigest`; see
  [server status](server-status.md). A manager or site from before that field
  reports none. Without one, or without a current summary, the button is
  disabled and says why. The form calls it the site's current image and shows
  the digest, because the image has no version of its own: its build is
  reproducible, and one burn-in image can ship in several releases. Each site
  image's labels name its burn-in digest, but the page has no way to look a
  digest up. Once the site moves to another image, a plan still runs the one it
  pins while the boot endpoint carries it.
- **The values** come from discovery: cores, memory, the disks that inspection
  counts, and network interfaces. Cores and memory must match exactly what
  inspection adds up, and discovery reads the BMC's own totals, which some BMCs
  round. So the latest inspection of the server fills those two in when there is
  one, and the page says when the BMC now reports another value. Memory is
  written in Mi when it is not whole Gi. Discovery reads no architecture, so
  that comes from an earlier inspection or is left for staff to choose.
  Staff confirm all the values with one checkbox, and changing a value clears
  it.
- **Older plans.** The new plan supersedes every plan that selects the server
  now, for this server only, so those plans stay current for their other
  servers. The API allows 16. Past that it names only the ones still in force.
- **Sending.** The page reads the records again and stops if the offer changed.
  Before it sends, it checks by `CurrentPlan`'s rule that the new plan would be
  the server's only one. The name is chosen when the page opens, so trying
  again after a lost answer cannot create a second plan. Two people creating at
  once leaves two current plans, and the dialog then offers a plan that
  replaces both.
- **No second approval.** One person can create the plan and then qualify the
  server, as with the command-line tool. Fleet requires no separate approval of
  a plan ([#300](https://github.com/datum-cloud/fleet/pull/300)).
- **Permission.** Creating `devicecommissioningplans`, which
  `fleet.datumapis.com-device-commissioning-plan-author` grants.

`burnin-plan-vector.json` holds one plan that this page and
`hack/commissioning-request burnin-plan` both write; a test in each reads it.

### Device page cards (implemented in the UI)

A Device that is not a server opens the Server page's layout: the same
header and the same `SiteSection` cards, one card per topic, no tabs and no
hint sentences (`components/device-page.tsx`). It shares the header, the
Identity and Location cards and the collapsed cards with
the Server page (`components/server-cards/`).

- **Header** (`DeviceHeader`). The name, a badge for the Device's function
  (Network, Power or Passive), a lifecycle badge when the record is not
  Active, and a health badge. Fleet reads health for these Devices only from
  the BMC discovery conditions (Reachable, Authenticated, IdentityMatched),
  so a Device without a BMC reads Unknown. Below, one muted line of model,
  facility › rack › units and power state with its age, or draw. The one action is
  **Power ▾**, shown only when the Device has a BMC.
- **Cards by function.** The function is the Device's own, else its hardware
  model's class (`effectiveFunction`). An unclassified Device gets every card
  that has something to show.

  | Function | Cards |
  | --- | --- |
  | Network | Identity, Location, Management, Ports and cabling |
  | Power | Identity, Location, Management, Outlets and feeds |
  | Passive | Identity, Location |

  **Ports and cabling** is the Device page's picture and component table,
  the Server page's Components and cabling card. **Outlets and feeds** lists
  each inlet, then each outlet, with what its Cable reaches, linked, and the
  draw when telemetry reports one (`portRows` in `lib/server-page.ts`). When
  no outlet or inlet has a Cable, one line says so and the column is left
  out. **Management** shows the management address and provider host and
  appears only when one is recorded. A Network or Power Device's History card
  ends in **All operations**, the Operations page filtered to it.
- **Missing values** read "Not recorded". A card with nothing to show is
  left out.
- **History and Records** are collapsed cards at the bottom, as on the
  Server page. Records names the Device, its hardware model and its planned
  slot.
- **Issues.** A location issue's Review link goes to the Location card;
  other issues have no link, since the tabs they pointed at are gone.

`device-page.test.tsx` covers the header, the cards for each function, the
collapsed cards and the issue links.

### Names

Views never show a generated resource name (`netbox-00000000000000000000295e`,
or any name with a run of twelve or more hex digits, or a UID) by default.
`humanName()` in `ui/provider/src/lib/display-names.ts`, the single home for
name condensing, uses the display name, or the resource name when it reads as a
human name (`pdu-a.rack-01.ex1`). The generated-name test applies only to
resource names: a recorded display name, even a twelve-digit asset number, is
used as given, unless it only repeats the resource name as importers write it. A Device
with no display name is named by its inventory ID (`k7m2x9q4ab`). Where no model
is shown beside it, such as a connection card, a cable end or the rack panel,
`labelWithModel()` puts the model first ("EX-1U-C · k7m2x9q4ab"). Without a display name, a Cable is named by its medium
("Copper cable") and a peer by its kind ("Unnamed device"). When two different
records would read the same, `viewNames()` adds a short suffix from the
resource name ("Copper cable #295e"). A denied peer is never named or
disambiguated. Full resource names appear only in each record's own footer. Type
words ("Device", "Power", "NetworkPort") appear only in group headers.

The same helpers name things on the Servers and Machines pages. `recordedName()` reads
`spec.displayName` for inventory kinds and the `kubernetes.io/display-name`,
then `kubernetes.io/description`, annotation for platform Projects and
Organizations. A MachineCapacity carries no name of its own, so
`capacityLabel()` names it by the display name of the Device it was registered
for, or by that Device's inventory ID when it has none, only when the capacity
records that Device's UID and the Device read has it. Labels can repeat: where two capacity rows, or two Devices in the
registration picker, read the same, `collidingLabels()` and `distinctLabel()`
add the resource name after the label ("Example server 01 · device-…") on those
entries only, in the visible text and in the row's action names. A delete
confirmation is typed as the label, without the model a bare ID is shown with,
and shows the resource name once as the record's identifier. A MachineOffering
is named by its `kubernetes.io/display-name` annotation through
`displayLabel()`, which the offering form sets, with its resource name as the
tooltip. MachineProfiles, capacity pools and Machines have no display name;
their resource names are chosen by people and shown as they are.

### Port tiles

The tiles are the picture when the Device's model records no layout.
They carry a "Layout not recorded" caption: they are
grouped, not placed. `portLayout()` lays the tiles out
as a faceplate: by chassis face (Front, Rear, or Face unknown), then one
cluster per type, ordered by the first component of that type, which follows
the DeviceType's template order. Each face's title states its derived rack
face once ("Rear · rack rear"); when no port has a recorded face, one caption
reads "Component faces not recorded". `portLayout()` decides grouping for the
tiles; recorded positions are decided only by `faceplate-layout.ts`. A
cluster that is entirely device type only
is hidden behind a "Show … device type only" button.

The faceplate is the shared `PortFaceplate` component in
`ui/provider/src/components/device-faceplate.tsx`, which the rack side panel
uses too. Its pieces are exported for layout rendering: `PortTileButton`
(state, accessible name, optional short label, optional connector shape and
lane states), `PortTooltip` and `PortCard`.

Each tile is one component. In a cluster of 12 or fewer
(`TEXT_TILE_LIMIT`), a tile shows a short label (`PSU 1`, `eth0`, `BMC`) that
`shortLabels()` keeps unique within its cluster, starting from the shared
`condensedName()` abbreviations. A larger cluster draws port-shaped squares
with no text, like a switch faceplate, and prints faint port numbers at the
first port, every eighth port (`NUMBER_EVERY`), each bank edge where the
connector changes, and the last port, so port 37 is easy to find. A
multi-position component
draws one lane bar per position, and the tile takes its most urgent lane
state. The outline follows the recorded connector only when the free text
clearly names a family (RJ45, SFP, QSFP, LC, IEC C13/C14/C19/C20/C22); anything else is
a generic tile. State never relies on colour:

| State | Tile |
| --- | --- |
| Cable recorded | Solid foreground fill |
| No cable recorded | Empty outline |
| Records disagree | `!` and a 2 px destructive outline |
| Peer unavailable | `?` and a dashed outline |
| Device type only | Faint dashed outline |

The label stays in the foreground colour on disagreeing tiles, because the
destructive token measures 3.4:1 (dark) to 3.9:1 (light) against the card,
which is under the 4.5:1 that 11 px text needs. Measured in both themes, tile
labels are at least 6.2:1 and outlines at least 3.4:1.

The tile grid is one tab stop. Arrow keys move between tiles by their drawn
rows (left and right, up and down, Home and End). Each tile's accessible name
gives the port, state and every peer and Cable, so nothing hidden visually is
lost. Hover or keyboard focus shows a one-line tooltip ("swp37 · no cable
recorded"), hidden from assistive technology because it repeats the
accessible name. A click, tap, Enter or Space opens the port's card, a
non-modal dialog named "swp37 details". The card leads with the answer: each
position's record state, then "→ peer · port" with "via Cable" on its own
muted line, using display names and the Cable's medium as its tooltip (a
breakout names its shared Cable once, then one line per lane). A reason
every link shares, such as "2 Cable lanes name this position.", is said
once under the links; other reasons and any opposite-face check follow
their link. Power tiles (PSUs and outlets) then get a **Telemetry** section
with the values, their ages and a sparkline, and a load tint and words in
their accessible name when a source reports values; the collector, observed
time and freshness window are the section's tooltip. See
[Power path and telemetry](#power-path-and-telemetry-implemented-telemetry-mocked).
A **Health** section appears only when a telemetry source observes health;
with none there is no section, so unknown never reads as OK. The card ends
with the facts that are recorded, inline: **Connector** (and positions),
**Identity** (serial and asset tag), **Internal path** and the onward
**Path**. There is no More: record names, match basis and "recorded on"
wording are not shown. A denied peer's name and record name appear
nowhere. On screens 600 px
wide or less, the card is a bottom sheet. Touch shows no tooltip. Escape or
Close closes the card and returns focus to the tile.

On the Device page, the table's header row holds the port counts ("60 ports ·
7 recorded · 51 unknown · 2 disagree"). It does not repeat the Device's
name, which the page heading already shows.

### Faceplate drawing

**Implemented.** When the Device's DeviceType records a
[faceplate layout](hardware-catalog.md#faceplate-layout-implemented), Device
detail's picture is the drawing, and the rack side panel shows the same one.
`faceplate-drawing.tsx` draws each recorded face from one pure geometry
function, `faceGeometry()` in `lib/faceplate-layout.ts`, in millimetres at
1.9 px/mm. The drawing never invents a position:

- **Banks.** Each bank is a grid of cells. Banks with offsets sit at
  offset × face width; banks without offsets flow left to right with even
  gaps. A layout wider or taller than the face is scaled down and says so.
  CEL cannot check physical fit.
- **Ports.** Ports are the shared `PortTileButton` in their cells, with the
  shared tooltip and `PortCard` through `usePortGrid()`. They are not a
  second tile or card. A cell's outline comes from the connector kind (see
  below).
- **Module cells.** Drive bays, fans and accessory ports (`Module`,
  `InventoryItem`, `DeviceBay`) are drawn with no Cable state. They read
  "Component recorded" (■) or "Device type only" (◇, hatched), and they are not
  focusable.
- **The dense rule.** `TEXT_TILE_LIMIT` (12) is one constant, in
  `lib/faceplate-layout.ts`. It is shared by the tile clusters and the drawn
  banks. Above it, ports carry no text: faint printed-style numbers sit at
  the bank's first and last columns, above the top row and below the bottom
  row. Hover or focus shows the one-line tooltip, and click, tap or Enter
  opens the card. Smaller banks print short labels above the top row or
  below the bottom row. Module cells carry their label inside. Accessible
  names always give the port, its state and every peer.
- **Not on the faceplate.** Templates without a layout, layout that
  disagrees (an overlap, a bank on the other face, outside the grid), and
  Device components with no matching template are listed in this tray with
  the reason. They are never placed. Disagreeing layout also shows a
  "Records disagree" warning on the face.
- **Template join.** `joinTemplates()` in `lib/faceplate-layout.ts` decides
  which component a template cell draws. The id join comes first. A
  component with no template of the same id falls back to an exact match on
  name and type, with names trimmed and runs of whitespace collapsed (case
  is kept). The fallback is used only when exactly one template matches,
  that template is not joined by id to another component, and no other
  component falls back to the same template. Otherwise the component stays
  in the tray. Imported records need this: their component ids are importer
  instance ids (`interfaces-3362`) and their template ids are template ids
  (`interface-templates-34`), so no ids match. A
  name match only positions the component on the drawing. Record state,
  Cable joins, chassis faces (and so opposite-face checks), the grouped
  tiles and the table still join by id, so a name-matched template still
  appears there as device type only. The long-term fix is for the importer to
  record each component's template id (gap P7). Changing component ids is
  not the fix, because Cables reference component ids.
- **Honest labels.** Unknown width is drawn full width and says "Width not
  recorded". A zero-U model is drawn as a one-unit strip and says its
  length is not recorded. A model with no `heightUnits` gets tiles.
- **Keyboard.** The drawing is one tab stop. Ports are in row-major order
  per bank, so Left and Right move along a drawn row, and Up and Down move
  to the nearest port in the next drawn row. Escape closes the card and
  returns focus to the port.
- **Phones.** The chassis keeps its drawn width and scrolls sideways inside
  its own frame. The page itself never overflows at 390 px.

**Connector kinds** are derived, never stored. `connectorKind()` in
`lib/connector-kind.ts` holds the one fixed table. It matches whole tokens,
case-insensitively, and the first row wins:

| Kind | Matches (examples) | Nominal cell (mm) |
| --- | --- | --- |
| QSFP-DD | `QSFP-DD`, `qsfpdd`, `400gbase-x-qsfpdd` | 18.4 × 10.8 |
| OSFP | `OSFP`, `800gbase-x-osfp` | 22.6 × 13 |
| QSFP56 | `QSFP56`, `200gbase-x-qsfp56` | 18.4 × 9.4 |
| QSFP28 | `QSFP28`, `100gbase-x-qsfp28` | 18.4 × 9.4 |
| SFP28 | `SFP28`, `25gbase-x-sfp28` | 13.7 × 9.2 |
| SFP | `SFP`, `SFP+`, `sfpp`, `10gbase-x-sfpp`, `1000base-x-sfp` | 13.7 × 9.2 |
| RJ45 | `RJ45`, `rj-45 keystone`, `8P8C`, and any `<rate>base-t` or `<rate>base-tx`: `1000base-t`, `100base-tx`, `10gbase-t`, `2.5gbase-t`, `5gbase-t` | 13.2 × 11.6 |
| LC (duplex fiber) | `LC`, `lc`, `LC duplex`, `lc-upc`, `LC/APC` | 13 × 10 |
| C13, C14, C19, C20, C22 | `IEC C13`, `iec-60320-c14`, `iec-60320-c22` | 24 × 16.4; 22 × 17 |
| USB | `USB`, `USB-A`, `usb-c` | 13.2 × 6 |
| DB9 (serial) | `DB9`, `DE-9` | 31 × 12.5 |
| VGA | `VGA`, `DE-15` | 31 × 12.5 |
| Other | anything else, including `QSFP`, `QSFP+`, `40gbase-x-qsfpp`, `SFP56`, `MPO`, `100base-t1`, and blank or absent text | 14 × 12 |

NetBox interface types read `<rate>base-<media>-<form factor>`, so the cage
rows match the last token (`800gbase-x-osfp` is OSFP, `10gbase-x-sfpp` is
SFP). Copper types name no form factor and come after every cage row, so a
copper module in an SFP cage stays SFP. Single-pair types (`*base-t1`) are
not 8P8C jacks and stay Other.

QSFP56 is its own kind, not a QSFP28 alias: it has the same cage and nominal
size, so it is drawn with the QSFP outline, but the card does not
call a 200G port QSFP28. Plain `QSFP` and `QSFP+` stay Other. `QSFP` names no
generation, and adding `QSFP+` would mean a new kind for a family the
imported data does not use; the table keeps only families operators name.

The tile outline (`connectorShape()`) derives from the same table. LC is
drawn as a duplex connector: one body with a latch notch for each fiber.

**Elevation slots show names only.** `RackSlotDevice` draws the device's
name ("rear of" on the far face of a full-depth device) and, for equipment
taller than one unit, its range and height; no faceplate drawing sits inside
the slot. The selected device's faceplate is in the side panel. Each unit is
18 px, and the only view control is the face: **Front + rear** (the
default), **Front** or **Rear**. The slot is one link. A slot that needs
checking is colour coded rather than marked: red when records disagree
(overlapping placements, or ports more than one Cable names) and amber when
a connection reaches a missing or unreadable record, as a tinted fill and a
3 px left edge. The reason is the tooltip and the link's accessible name
("2 ports disagree"). The elevation has no legend or caption text: the
face switch is its only control.

**Every unit is drawn.** The elevation has no collapsed rows: each unit is
one grid row (row = height − unit + 1), so no placement's row ever moves and
Front + rear columns always line up. A run of units with no recorded
placement on a face reads "not recorded" once, across the run (its tooltip:
unknown, not free); blank is never free. The rack page's
arrow keys, Home and End move between equipment links in drawn order, top
to bottom.

**Not implemented:**

- health marks; a card has a Health section only when health is observed;
- decorative marks;
- photos or hotspots;
- cards for module cells;

`pnpm screenshots` captures these pages:

- `faceplate-server`, `faceplate-storage` and `faceplate-switch`;
- `faceplate-switch-card`;
- `faceplate-patch-pdu` and `faceplate-pdu`;
- `faceplate-fallback`;
- `faceplate-imported` and `faceplate-imported-phone`: a synthetic imported switch whose component
  ids match no template id, drawn by name and type, with its two same-name
  PSUs in the tray;
- `rack-panel-faceplate`, which includes a 390 px phone.

### Screenshots and chassis faces

`pnpm screenshots` captures the tiles (`ports-server`, `ports-leaf`), open
cards (`ports-leaf-card`, `ports-server-conflict-card`,
`ports-denied-peer-card`), and the same faceplate in the rack panel
(`rack-leaf-faceplate`, `rack-leaf-card`) at desktop light, desktop dark and
the opt-in `phone-dark` viewport. `device-table` captures the default page
through the retired `?view=table`, and `server-detail` and
`device-detail-no-layout` capture a whole Device page with and without a
recorded layout.

A port's chassis face comes from the DeviceType template with the same id
and is unknown without a readable catalog. When the Device's mounted face is
known, the face label adds the derived rack face only when it differs
("Front · rack rear" on a reversed switch). A Cable whose two ends land on
opposite rack faces gets a soft "Check" note in the table row and in the
port's card. The note does not change the record state.

Not shown, because the model does not record them: link speed, Cable label,
colour or length, x/y port positions and port layout, live or observed link
state, health, and any verified state. Shared-failure or redundancy analysis
is not attempted.

## Rack page (implemented)

The Rack page centres the elevation and moves everything else into tabs, so
the page answers "what is in this rack" without scrolling past related
records. `ui/provider/src/components/rack-detail.tsx` wraps the existing
elevation (`RackOverview` in `inventory-location.tsx`) rather than redrawing
it.

- **Header.** The title, then one line: the facility, the rack height and
  issue badges ("2 placements disagree", "1 without a position"). There is
  no separate count strip or free-space line. **Edit display name** sits in the header
  beside **Refresh inventory**; the resource name closes the page in the
  one-line **Record** footer.
- **Stages, planned slots and units (slice N3).** Each server unit carries its
  stage colour (the Servers list's tones, `stageKeyTone`), its stage word
  (with `*` when it comes from records) and a health dot (lime OK, amber Needs
  action, grey Unknown). Stage and health are in the unit's accessible name,
  so colour is never the only signal. `lib/rack-servers.ts` reads them the way
  the Servers list does: the same server test, Fleet's summary, the records'
  stage while no summary is current. A planned slot with no Device is a dashed
  lime outline reading "Planned slot". Above the elevation, **Units** counts
  the rack's units as Servers, Other devices, Planned and Not recorded
  (`lib/rack-units.ts`: a unit is used when any record places equipment in it
  on either face, a recorded device wins over a plan, and the four add up to
  the height). **Servers in this rack** counts them by stage, each chip
  opening All servers at this rack and stage, and **Select rack servers**
  opens All servers filtered to the rack (the Servers list's Rack facet) with
  the rack's servers selected (`select=shown`), ready for a bulk action from
  the bar's one Actions menu: Put up for sale, Take off sale or a power
  action, each with a preflight, a server-side
  dry run and results failed first (slice P3; the Servers list and its bulk
  actions are described in `ui/provider/README.md`). A Facility's Racks tab
  and the Racks list show Used, Planned and Not recorded per rack, and the
  Facility totals them; a rack without a recorded height is named apart, never
  counted as zero units.
- **Tabs.** Elevation (default), Equipment, Cables and Power, each related
  tab with its count ("Equipment 10"): "?" when the collection is
  unreadable, never 0, and "+" when it is incomplete. The tab
  is the `tab` query key beside `kind`, `record` and `namespace`; Back and
  shared links restore it. An unknown value falls back to the elevation.
- **Selection.** Selecting equipment in the elevation sets `selectedKind`
  (`Device` or `DeviceClaim`) and `selected` (the record name) and opens a
  side panel. With nothing selected there is no placeholder panel: the
  elevation takes the full width. Below 600 px it is a bottom sheet (`role="dialog"`, non-modal,
  focus on Close). The panel leads with the device's faceplate, then model,
  units, rack face, depth, lifecycle, a count of recorded cable states, and
  links to the Device page and planned slot. Arrow keys, Home and End
  move between elevation entries; Enter selects; Escape closes the panel and
  returns focus to the entry. A selection that is not among the readable
  records for this rack says so without repeating the name.
- **Faceplate.** `DeviceFaceplate` in `device-faceplate.tsx` draws the same
  port faceplate as the Device connection view (see "Port tiles" above), so
  the two cannot drift apart. The rack panel also draws a recorded face that
  has no components ("No component records this face."), and keeps
  catalog-only clusters visible. When Cables are denied it still draws the
  recorded components, each named "Cable details unavailable, connections
  unknown", never "no cable recorded".
- **Equipment tab.** One dense table (`Rack equipment`), top of rack first,
  then equipment with no usable position ("No position"), then non-unit
  mounts (named by their mount). Columns: **U**, **Device** (lifecycle only
  when not Active; a plan with no registered device shows its name, muted),
  **Model**, **Face**, **Depth** (Full, Half or Unknown), **Ports** (cabled
  of total, the reason in the tooltip), **Power** (the feeds its PSUs reach,
  "?" when unknown, amber for a single feed), and **Serial** and **Asset
  tag** when any row records them. Rows that need checking carry the
  elevation's red or amber edge. Facility, rack and planned slot are
  not repeated per row; the plan is one step away in the side panel.
- **Cables tab.** One dense table (`Rack cables`), one row per Cable lane
  that reaches a device in this rack, listed once even when both ends are
  here. Columns: **Cable** (display name; a breakout lane adds "· 1/4"),
  **End** (this rack's device · port), **Far end** (device or feed · port)
  and **Medium** when any lane records one. There is no status column and no
  record names. A lane whose records disagree has a red edge and the end
  more than one lane names in red; a missing or unreadable peer has an amber
  edge and the far end in amber. The reasons are the row's tooltip and the
  far end's accessible text. Below 600 px the ends wrap and Medium is
  dropped, so nothing scrolls sideways. With Cables or Devices unreadable
  the tab reads "Cable details unavailable." or "Device details
  unavailable." and its count is "?".
- **Power tab.** One redundancy view: the rack's feeds side by side, and
  each device once with its PSUs under the feed their recorded path reaches
  (see
  [Power path and telemetry](#power-path-and-telemetry-implemented-telemetry-mocked)).
  Each feed column carries a compact capacity bar ("706 VA · 14%", the
  rating, continuous limit and age in the tooltip) and the feed's
  terminations as outlet tiles (peer and Cable in each tile's name, tooltip
  and card); the feed name links to its page and power path. Rows carry no
  feed-class badges: the columns show which feeds each PSU reaches, PSUs in
  the Feed unknown column are named only, and a single-feed row has an
  amber edge with the words as its tooltip. A PDU's row links to the PDU,
  whose page draws every outlet. The separate "Feed outlets" and "PDUs" lists below the grid were
  removed because they repeated this. When power feeds are unreadable the
  grid still lists devices and PDUs, with every PSU's feed unknown and no
  feed named.
- **Issue banners.** Above the elevation, one short banner per cluster of
  same-face overlapping placements, from the elevation's own face-aware
  occupancy (flagged, not blocked), and one for equipment that
  names the rack without a usable unit position. Each names the affected
  equipment as links that select it.

`RackSlotDevice` (`rack-slot-device.tsx`) is the single component that
renders equipment in a unit span. For a readable Device it draws a mini
faceplate (see [Faceplate drawing](#faceplate-drawing)). The elevation toolbar (`RackOverview`'s `toolbar` slot, beside the
face switch) and the stage's `data-view="2d"` leave room for a later 2D/3D
toggle; no 3D view exists. `condensedName()` in `lib/display-names.ts`
shortens component names for tiles (Ethernet 0 → eth0, Outlet 3 → O3); the
full name stays in the tile's accessible name and card.

## Power path and telemetry (implemented, telemetry mocked)

**PowerFeed page.** The primary view is the recorded power path, read left
to right and stacked at phone width: **Upstream** (up to three source ids,
one line each and truncated with the full id as tooltip; more become a count
linking to an Upstream sources tab, the only time that tab exists) →
**Feed** (rating, phase, capacity bar, and the feed's terminations as outlet
tiles) → **PDUs** (each PDU cabled to a termination, drawn as its faceplate
when its model records a layout, otherwise as outlet tiles: inlet first,
then outlets) → **Devices** (one dense table, one row per PSU: **Device**,
once per device; **PSU**; **Via**, the PDU outlet, or just "Outlet 1" when
the path has one PDU, with the PDU in the tooltip and accessible text, or
the other feed it is on, or "Feed unknown" with the reason hidden for
assistive technology; and **Draw**, "182 W" with the age as tooltip, "?"
when not reported). A device on a single feed or with a PSU whose feed is
unknown has an amber edge on its cell, with the feed class as tooltip and
accessible text; separate feeds carry no mark. PSUs on another feed are
muted rows. `feedPath()` and `psuFeeds()` in
`ui/provider/src/lib/power-paths.ts` derive this from Cable records and PDU
internal mappings only; `feedConnections()` in `device-connections.ts` joins
a feed's terminations with the same record states as Device components.

Outlets are tiles, not rows of text. A PDU whose DeviceType records a
layout is drawn by the shared faceplate renderer (`FaceplateDrawing` with
`fit`), cropped to its recorded banks and scaled to the column, down to
1.2 px/mm, and never wider than the column, so a 390 px phone shows every
outlet. Its face label is the short one ("Rear"). Anything else, including a
feed's terminations, is `OutletTiles` in `power-feed-path.tsx`: the shared
`PortTileButton` shaped by connector kind. Both use `usePortGrid`, so the
tooltip, keyboard model and `PortCard` match the Device faceplate; there is
no second card. The dense rule is the faceplate's: above `TEXT_TILE_LIMIT`
(12) outlets the tiles carry no text and faint edge numbers mark the first,
every eighth and the last. Each tile has the load tint and the status marks
(`↑`, `⚠`, `◷`, `≠`, `✕`); what an outlet is cabled to is in its accessible
name, tooltip and card, and the numbers (A, W) are in the card only. A
group (the feed's outlets, each PDU) shows a freshness line only when some
reading is stale or missing: "Stale · updated 3 h ago", "Updated 50 s ago ·
6 not reported" or "Not reported" (`groupFreshness()`). When every reading
is fresh the ages are in each tile's accessible name and card. A group is
one tab stop: arrow keys, Home and End move; Enter or a click opens the card;
Escape closes it and returns focus.

**Capacity.** `feedCapacity()` in `power-capacity.ts` computes the rated
apparent power from the recorded supply: single-phase `S = V × I`,
three-phase `S = √3 × V × I` (recorded line-to-line voltage), DC
`P = V × I`. The continuous limit is 80% of that, drawn as a line on the bar.
A missing voltage, current or phase leaves the rating unknown. Measured
apparent power (or real power, when apparent is not reported) fills the bar.
The text is the same on the PowerFeed page and the rack Power tab, "706 VA ·
14%"; the full reading, rating, continuous limit, formula and age are its
tooltip and accessible text. Without telemetry it reads "No load reported",
never empty or 0. Load above 80% of the continuous limit is "high" (`↑`), above it "over"
(`⚠`).

**Rack Power tab.** `RackPowerRedundancy` in `rack-power.tsx` shows the
rack's feeds as columns (plus any feed reached but recorded on another rack,
and "Feed unknown"), and each device with a power inlet as one row, its PSUs
in the column of the feed they reach. `classifyFeeds()` classifies a device
as separate feeds, single feed (amber row edge), feed unknown for some PSUs
or feed unknown; the words are the row's tooltip and accessible text, and
nothing claims redundancy.
Below 700 px each row stacks and names the feed in each cell.

**Telemetry.** Views read observed values through `TelemetrySource`
(`ui/provider/src/lib/telemetry.ts`), keyed by inventory identity (feed,
Device, or a component of either). Each value carries its origin, observed
time, the collector's staleness window and an optional 24-hour series. The
display rules, in `power-telemetry.tsx`:

- every value shows its age, and accessible names carry value, unit and age;
- stale values are greyed, dotted and labelled "Stale", never green;
- a missing value is "Not reported", never 0;
- over-threshold values get a glyph as well as colour;
- a tile reading with no limit to scale against (a Device's PSU) is a
  neutral full bar (`reported`), never red: red is only for over the limit
  and for observed-and-recorded disagreement;
- observed health appears only when reported; "OK" is plain text with its
  age, Fault is red with `✕` and Absent amber with `▼`;
- observed load on a component with no Cable recorded is "observed and
  recorded disagree": a banner on the PowerFeed page, a `≠` mark on the
  tile, and a note in the card, each linking to the records, which are not
  changed. With Cables unreadable nothing is compared;
- sparklines appear only in cards;
- the Device page's header strip shows "Draw X W", with the age and
  "observed, not verified" as its tooltip (hidden when nothing reports a draw), and PSU cards show input
  power and observed status ("Not reported" when absent).

Every build uses the `none` source: everything reads "Not reported" and "No
telemetry source configured". Fixture builds load a synthetic mock
(`telemetry-mock.ts`) behind the same build-time flag as the fixture
inventory; `?telemetry=normal|high-load|stale|missing|mismatch|none` picks a
scenario. `src/test/production-bundle.test.ts` builds the production bundle
and fails if any mock-only string appears in it. The real source is a
[proposal](inventory-telemetry.md).

`pnpm screenshots` captures `power-feed-normal`, `power-feed-high-load`,
`power-feed-stale`, `power-feed-mismatch`, `power-feed-no-telemetry`,
`power-feed-outlet-card`,
`rack-power-redundancy`, `device-psu-card` and `device-single-feed` (a server
whose PSUs both reach Feed A through one PDU: "Single feed (recorded)").
`rack-elevation` shows every unit.

## Infrastructure navigation in the Operations rail (plugin side implemented, host side proposed)

> [!IMPORTANT]
> The nested entries are proposed staff-portal behaviour, not implemented. The
> plugin ships its side first. A host without `items` support strips the
> field, shows only the one **Infrastructure** entry (which opens Sites),
> and leaves the other pages reachable only by URL.

The plugin's `portal.nav/platform` entry is one item, **Infrastructure**, in
the Operations menu and the Operations rail. There is no separate plugin rail:
an earlier draft swapped the whole rail on the plugin's pages, which hid the
other Operations entries. The entry declares flat `items` that staff-portal is
to nest under Infrastructure as one level of children, making it a
collapsible parent that is active and expanded on every plugin page, with
four children: **Sites** (the plugin root, listed first so a host that opens
the entry at its first child lands on the entry's own page), then in
lifecycle order **Inventory**, **Offerings** and **Machines**. Catalog
moved into Inventory as the Hardware models group, and Profiles into
Offerings as the Hardware profiles tab; their old paths stay mounted and
redirect. The breadcrumb reads
`Operations / Infrastructure / <item>`. The contract (item fields, no `children`, host icon
names, the longest matching path wins, and the root item is active only when
no other item matches) is in the
[plugin README](../../ui/provider/README.md#plugin-sub-navigation-proposed-host-behaviour);
`plugin-exposes.test.ts` checks the manifest against it. Every page keeps its
own route, so links and deep links (`/offerings?offering=…`,
`/inventory?kind=Device&record=…`) open it directly, and no page reads
another page's lists for the navigation.

The plugin draws no tab row or More menu. `fleet-page.tsx` is the shared page
frame: padding like the host's pages (`p-6`) and, for a page that passes a
`title`, one heading row with the page's visible heading and its action at the
right end:

| Page | Heading | Action |
| --- | --- | --- |
| Sites, All servers, Operations | Their own: a visually hidden heading ("Sites", "All servers", "Operations"); the host's breadcrumb names each page | None: the rail opens Sites; in-page links open All servers; Operations opens at its own address, from an old `tab=operations` link, or from a server page's banner or All operations link; a server is registered from its Device's record in Inventory |
| Machines | Machines | Refresh (with "Not current" while a refresh has failed) |
| Offerings | Offerings, with tabs Offerings, Access grants and Hardware profiles (`?tab=`) | Create offering, or Create hardware profile on the Hardware profiles tab |
| Inventory | Its own: a visually hidden heading named for the category, which the category switcher shows | Refresh and Create in the toolbar |
| Create task | Its own record header ("Create device", …) | Back to inventory |

Inventory and Servers pass no title, so the frame does not double their heading.
The Servers Overview's layout (totals line, control row, site cards) is
described in the [provider plugin README](../../ui/provider/README.md). The
row's styles (`.fleet-page-head`, `.fleet-page-actions`) are plain CSS in the
plugin's stylesheet; `production-bundle.test.ts` checks that each exposed page
ships them and ships no tab or menu styles.

The standalone harness has no host rail. `src/preview-nav.tsx` draws the
manifest's items as one row of links above each provider page, by the same
active rule; it is imported only by `src/main.tsx`, and
`production-bundle.test.ts` checks it is in no exposed page's assets.

Operator text on Servers and Machines uses one vocabulary: a **server** is
the physical capacity, a **Machine** is the customer's, a **project** reads
"organization / project", and a **pool** groups servers. A server holding a
Machine reads **In use**. Machine words come from the shared wording table
in `ui/shared/wording.ts`, which the customer plugin reads too: a Machine
with no free server reads **Waiting for capacity**, a bound and installed one
**Ready**, and one bound allocation-only **Allocated, not provisioned**. When
the customer's word differs from the staff word, the state shows it beside
the staff word ("Release not confirmed (customer sees Releasing)"), and every
state's popover says what the customer sees. API phase and condition
names stay in popovers and the Machine page's Conditions disclosure. API fields and
identifiers keep their names.
- **Search** appears only when a list has 10 or more rows (`SEARCH_MIN_ROWS`).
- **Tables** keep one line per row. At phone width the table scrolls inside
  its frame and the page does not; the leading columns are the ones operators
  scan for. While columns are off screen to the right the frame is marked
  (`data-scroll-more`, `scroll-fade.tsx`) and its right edge fades into
  `--card`; nothing is drawn when nothing scrolls. The earlier always-on
  background gradient on the table container drew a dark block in the host's
  dark theme and is gone.
- **Phone columns.** At 480px and below the Servers table and every
  Machines table, the Machines tab's, a project's and the Taken back table
  (`.fleet-phone-columns`), keep every column and scroll sideways inside
  their frame, by touch (`-webkit-overflow-scrolling`), with
  `overscroll-behavior-x: contain` so the page never scrolls sideways. The
  first three columns share the frame's width (40, 26 and 34% of the
  viewport less the page padding and frame borders) and wrap, so they read
  as before with nothing scrolled: Server, State, Project on Servers
  (Project is the reservation's project, or the project of the Machine using
  an unreserved server, shown through `.fleet-phone-only`, since Machine
  starts off screen), Machine, State, Project on the Machines tab, and
  Machine, State, Server on a project's table. The rest stay one line each
  and are a swipe away; the edge fade says so, and clears at the end of the
  scroll. The name column stays pinned on the left on `--card`, so a row
  stays identifiable while scrolled. An earlier rule hid every column after
  the third instead, which left a phone no way to reach Machine, Pool, CPU,
  Memory or Age. Each frame is a `ScrollFrame`, which watches its own
  element: a fade hook in the component above the DataTable attached before
  the table's frame existed and never saw its scroll, so the fade stayed on
  at the end. Row menus, state marks, select options and the project-page
  icon link are at least 36px targets, 44px on a coarse pointer.
- **Empty states** are one line, never the design system's illustrated
  empty card: "No servers registered yet" under the tab row, whose Register
  server is the action, and in Register server one line in place of the list
  saying what to do next (add servers, with their BMC address, in Inventory;
  or Read again when inventory or the registered servers could not be read),
  with Register off.

**Servers** columns are Server | Stage | Health | Where | Serial |
Hardware | Operation | Customer | Offering | Next step, with Location after Offering
only while no server's facility is known and the servers span Locations. The
row menu sits beside the name, so at phone width name, menu and stage come
first, and the Customer column is headed Project. While a server is released or
taken back, "Released by" or "Taken back from" stands before the project it comes
from, here and on the Server page, and the server is not counted or grouped under
that customer. The checkbox (where the
table has one) and the Server name are pinned on the left in the paged table,
the grouped table and the site page's table. Once the table itself is at
least 900 px wide (whatever the window, so a sidebar counts), Next step is
pinned on the right, so the middle columns scroll under it and the action
stays in view; the edge fade is then dropped, as the pinned column's border
marks the edge. A table without Next step, as on a site's page, keeps its
fade. Serial, Operation, Customer and Offering collapse when no row has a
value for them (Operation stays while custody cannot be read, as each row then
says so). The set is worked out from every row the page holds, before search
and filters, so typing in search never adds or removes a column. Health is the
badge and the reason's short word, cut to the column, with the full reason as
the word's tooltip. In the paged table Next step stays on one line; the
grouped table sizes its columns exactly, so a long next step wraps there.

A server known only by its inventory ID is named with its model, "EX-1U-C ·
k7m2x9q4ab" (`serverRowLabel` in `lib/display-names.ts`), in the list, on
Machines and Operations, and in the dialogs that act on it. Where staff type a
name to confirm, they type the ID alone. A planned slot's name never stands in
for a server. Serial, beside Where, is the Device's recorded serial number, and
search matches it.

The Hardware column (`lib/server-hardware.ts`, `hardwareSummary`) says what the
server is in one line. It takes the width the other columns leave, and cuts the
line only when that runs out, with the full text in its tooltip,
which keyboard focus also opens: the expected MachineProfile, or else the
matching profile, first; then what sets the price (GPUs, else CPU sockets,
cores and memory); then the height; then the hardware model's part number,
muted, unless the server's name already starts with it. Each part comes from the best source that has it: the sale record's
reported hardware (the declared hardware for an adopted server), else the
Device's BMC discovery inventory; then the expected profile's requirements;
then the hardware model's declared summary (DeviceType `spec.hardware`, read
through `lib/model-hardware.ts`; a model that declares nothing adds nothing). A reported GPU without a model
reads as its vendor and "GPU", never as its slot name. Height is the
placement's, else the Device's or the model's shape. Reported values are plain
text; expected and declared values are italic and muted, with the source as
visually hidden text beside each, and the tooltip has one line per source.
When reported hardware has CPUs and memory but no GPUs, a GPU count from the
profile or the model stays, marked as expected or declared. For a GPU server
the cores and memory are left out of the line but kept in the tooltip and in
search.

A matching profile is named only when the server has an offering and exactly
one of that offering's profiles fits the reported hardware; a server with no
offering shows only its expected profile, never a guessed match. When the
reported or declared hardware does not fit the expected profile, the profile
name carries a warning mark, and its tooltip and hidden text give the reason.
With no offering, the Offering cell names the expected or matching profile
instead, and says why in its tooltip.

Hardware is also a facet and a Group by choice. The group is the hardware
itself, whichever source supplied it: GPU count, the sorted GPU models (or,
when no model is known, the vendor) and the height for a GPU server, and CPU
sockets, cores, memory and the height otherwise. A server with neither a GPU
nor a CPU socket or core count known is under Hardware unknown. A profile's
GPU floor and an exact count of the same model group together, while the row
itself still reads the floor ("8+×"), marked as expected.
Search matches the values only (profile name, each part, the model's part
number and family), not the tooltip's wording. The Hardware model facet stays,
as the Sites overview links to it.

The Stage column is
Fleet's summary of the server (`ServerStatus`, written by the server status
projector in `internal/serverstatus`; see [server-status.md](server-status.md)):
the stage as a word, then a health badge (OK, Needs action, Unknown). The page
computes no verdict of its own: it formats the summary it reads.

- The health badge opens a popover with the summary's sentence, the next step
  (linked to the Device's Hardware tab when the server has a Device page), who
  holds the server, and, behind a closed Details disclosure, the reason codes.
  The accessible name carries the health, the sentence and the next step.
- Project names in the sentence read by their "organization / project"
  labels; the summary carries resource names only.
- A summary not read yet, missing, unreadable, or older than two minutes
  (`SUMMARY_MAX_AGE_MS`; the projector refreshes an unchanged one each
  minute) reads Unknown with that reason, never the server's last state. An
  old summary keeps its stage and shows its last sentence as detail. The page
  re-reads its clock every 15 seconds, so a summary turns Unknown even while
  polls return the same data. Age is the browser's clock less `computedAt`,
  so a staff clock more than about a minute off skews it.
- Green is only for a server anyone can buy now (Offered, OK, unreserved);
  a server in use or reserved stays grey, and Needs action and Unknown are
  amber.
- Filters: Stage and Health, held in the URL as `stage` and `health` (the
  API's words, such as `Offered` and `NeedsAction`).
- Reserve is offered only on a server the summary reads Offered and OK;
  Delete is disabled while it reads In use ("A Machine uses it", or "Being
  allocated" for a Pending allocation), Releasing ("Being wiped", or "Its
  release has stopped" or "An ended allocation holds it" when a current summary
  says so), or held for service or an operation ("Fleet is working on it").

On a phone the pinned name column wraps instead of truncating, and the row
menu stays beside the name. Disabled menu items show only the blocking
clause. The name links to the Device when the capacity is in the inventory
namespace (`default`); otherwise an info button says why it is not a link.
`?namespace=…&pool=…` filters the list to one pool, with a "Show all" link.

The preview (`pnpm dev:fixtures`) serves summaries the projector derived from
the preview's own records: `server-status-fixtures.test.ts` writes the records
to `src/lib/server-status-fixtures/inputs.json`, and
`go test ./internal/serverstatus -run TestUIFixtures` derives
`summaries.json` from them with the projector's `Inputs` and `Derive`. Each
side fails while its file is out of date; regenerate with
`UPDATE_SERVER_STATUS_FIXTURES=1 pnpm vitest run src/lib/server-status-fixtures.test.ts`
and then `go test ./internal/serverstatus -run TestUIFixtures -update`. A sale
record in the `fleet-provider` pool, whose Device the preview inventory does
not hold, is given a synthetic identified Device for the projector only. The
preview's writes (Reserve, Set Location) change its sale records but not its
summaries.

**Register server** registers one server; it is disabled when the session or
permission is missing, and an info button beside it opens the reason. With
nothing to pick, the dialog shows one line instead of the search, list and
pool: "No servers yet. Add one with its BMC address in Inventory." when
inventory has no Device with a BMC endpoint, "Every server is registered.
Add new ones in Inventory." when each has capacity (Inventory links to
adding a Device), or "<Inventory | Registered servers> could not be read:
<reason>." with Read again. A confirmed registration closes the
dialog and says in one line that the server is not for sale until allocation
is enabled. See
[inventory-backed capacity registration](inventory-capacity-registration.md#ui).

**Reserve for a project** is one step. Reserve and a move in Edit reservation first
make sure a reserved-only offering sells the server, then write
`spec.reservedFor` with the version read when the dialog opened:

- A reserved-only offering that selects the server and supports a profile its
  hardware fits is used as it is.
- One that selects it but supports no fitting profile gets those profiles
  (the full list is written, guarded by its version).
- Otherwise the dialog creates `<pool>-reserved` (a hashed tag when that name
  is too long or taken) selecting exactly the pool label, with
  `capacity.reservedOnly: true`, every provider profile the hardware fits,
  power control on, no console and no custom profiles.

An offering of that name that already exists counts as created only when it
is reserved-only and selects the server. A server with no pool, unread
hardware, or no fitting hardware profile cannot be reserved; the last case links to
Hardware profiles. The dialog says in one sentence what it does ("Only Alpha can use
this server, and gets a Machine on it."), naming no class or offering, and
Reserve stays off until a project (and a Location, when the project has
several) is chosen. When the offering is written and the reservation is not,
the dialog stays open, says so in one line, and Save retries the reservation
alone. A version conflict keeps the changed-since-opened behaviour. Release
writes only the reservation and creates and deletes no Machines.

**What happens to the Machine when the reservation ends.** Each dialog is
built around one sentence that is true for what is chosen and for the live
binding; there are no stacked caveats and no row facts repeated. Reserve,
Edit, Release and Take back read, top to bottom: the title, the Project
select (Reserve and Edit), a Location select only when the project has
several, the choice or switch where one applies, the one sentence, and the
footer. The row's state badge and a "Reserved for <project>" line are not
repeated: the row and the Project select already say them, and a holder
that changed since the row was read is said by the changed-since-opened
warning.

- Release, and an Edit that moves the reservation to another project, decide
  now. While a Machine runs on the server that taking it back would reach (an
  Active allocation made through a reserved-only offering whose project the
  reservation after the write does not name), they offer two choices, the design
  system's radio group drawn as cards, its states restated in the plugin's
  own CSS (`.fleet-choice`) as for the switch, each with
  its sentence: "Keep the Machine running" and "Take the server back"
  (destructive), starting from the stored choice: take back when it is
  stored (the operator chose it when reserving), keep otherwise. Keep says "<Machine>
  keeps running; the server comes back once it is released." or, for a move,
  "…; <project> gets the server once <Machine> is released.", and a move that
  keeps the Machine running creates no Machine for the new project. Take back
  says "<Machine> in <project> loses this server now." (", and <project> gets
  a Machine on it." for a move). The button follows: "Release" or "Move",
  or red "Release and take back" or "Move and take back". With no such
  Machine there is no choice, just the sentence, and the stored value is
  written again.
- Reserve and an Edit that keeps the project set the choice for later with
  one switch, "Take the server back when the reservation ends" (the design
  system's switch, labelled by its whole row, 44px tall); Edit then says
  "Nothing changes now." unless Fleet's level-based rule reaches a Machine at
  once (below). The switch's state styles (thumb position, track and thumb
  colours, the X or check icon, light and dark) are Tailwind variants the
  host portal does not ship, so the plugin restates them in its own CSS
  scoped to `.fleet-switch`.
- Either is `spec.reservationReleasePolicy` (`Retain`, the API default and
  the reading of an absent value, or `Reclaim`; see
  [reclaim on reservation removal](device-custody.md#reclaim-on-reservation-removal)),
  sent in the same merge patch as the reservation, guarded by the same
  `resourceVersion`, so Fleet never reads the reservation gone under a stale
  choice. A new reservation starts with the switch off; Edit starts from the
  stored value.
- Edit (formerly Change) is offered on every reserved server, also while a
  Machine runs on it. It pre-fills the holder; with the holder kept it writes
  the choice alone, and Save stays off until something changed.
- Fleet's rule is level-based: with `Reclaim` after the write, an Active
  allocation made through a reserved-only offering (`reservedOnly`) whose
  project the reservation after the write does not name is released at once,
  whoever held the reservation before, so an Edit that only turns the switch
  on can say "<Machine> in <project> loses this server now." and read "Save
  and take back". The dialog decides from the reservation as the write leaves
  it and from the live capacity joined to the allocations, never from the
  row it was opened from.
- The allocator's claim withdraws an allocation that is not yet Active when
  the capacity is reserved for another consumer, or unreserved while the
  allocation is reserved-only or allocation-only, whatever the release
  choice. The dialog mirrors it: such a Machine "is withdrawn before it
  starts", with a destructive button ending "and withdraw". An Edit that
  keeps the project names the withdrawal (or a take back) on its button only
  when the edit itself causes it, compared with the stored choice: a Pending
  Machine of another project is withdrawn whatever is chosen, so changing
  only the switch reads a plain, non-destructive "Save", while the sentence
  still says the Machine is withdrawn. A Releasing
  allocation "is already being released" and is neither kept nor taken back.
- Reserve or a move creates the new project's Machine only when the server is
  known to come free for it: nothing bound, taken back, withdrawn or
  Releasing (the step waits within its bound for the release). When the
  Active or Pending Machine on the server already belongs to that project,
  the dialog says "<Machine> already runs on this server for <project>." (or
  "already waits for this server in <project>."), offers no choice and
  creates no second Machine. With the binding unread, Reserve with the switch
  on says "one may lose it now." beside its destructive button. After a 409
  the dialog waits ("Reading…") for the new allocations before it decides
  again, and each opening or Reserve/Edit flip starts the choices afresh.
- Opening a dialog reads the allocations again and counts only answers that
  came after it; confirm reads "Reading…" until then. When they cannot be
  read, do not answer within 15 seconds, or a refetch fails over older data,
  the binding is unknown: an alert says so with Read again, no choice is
  offered, a release or a move writes keep, and the button is not
  destructive. When the live binding differs from the row's (another Machine,
  or none), the dialog says so before any click; after a 409 the server and
  allocations are read again and only a new click writes.
- A move that leaves the server free for the new project (nothing bound, or
  taken back) creates the new project's Machine like Reserve. The step treats
  a Machine of another project still bound to the server as holding it and
  rereads within the same 30-second wait until the old allocation is
  Released; otherwise the result line says "the server was not free in time:
  Machine <name> still holds it" with Deliver a machine. A move that leaves the
  Machine running creates none.
- A reserved Capacity row whose stored choice is take back carries a small
  mark after its project with the reason in a popover; keep is unmarked, and
  so is any row reserved for nobody, whatever it has stored: nothing ends
  there, and Reserve starts from keep.
- A release that kept the Machine running leaves the server unreserved with
  that reserved-only Machine still Active on it. Fleet takes it back as soon
  as the choice is set to take back on the unreserved capacity, so that row
  (and only that one, and only while the stored choice is keep) offers
  "Take server back…", styled destructive like Delete by the plugin's own CSS.
  It opens the reservation dialog in its own mode: no
  project or switch, the sentence naming the Machine and its project
  from the live reads, and a destructive "Take back" that writes the choice
  alone with the `resourceVersion` guard, with the same 409 reread. When the
  live reads show no Active reserved-only Machine, or the server reserved
  meanwhile, it says nothing would be taken back and stays off. The result is
  "<server> is being taken back from <Machine>."
- These dialogs, Deliver a machine and Delete keep the design system's footer
  order, Cancel then the confirm, and keep them side by side on a phone too
  (the plugin's `.fleet-dialog` CSS), where the stacked footer would put a
  destructive confirm above Cancel.
- After a take-back the server stays unreserved with take-back stored. Reserve
  still starts with the switch off for the new reservation and writes the choice
  explicitly in the same patch, so nothing is inherited silently.
- An allocation with `Reclaimed` True reads Releasing in Fleet's summary,
  "Being taken back from <Machine> because its reservation was removed."
  `Reclaimed` False with `ReleaseUnproven` keeps the stage In use, reads Needs
  action and adds "Taking it back was refused: Fleet cannot show that nothing
  ran on it."
- A Machine whose Bound or Ready reason is `ReclaimedByProvider` or `RecoveredByStaff` (any status
  but True) reads **Taken back**, with Fleet's message in its popover, on the
  Machines tab, the project table and its page, and has no next step; it is
  never "Waiting for capacity", and its row and page carry no reservation
  menu. A Machine bound again (Bound True) is not taken back, whatever a stale
  Ready still says. It never binds again, so it does not count as the server's Machine
  for Deliver a machine. Each such Machine keeps
  its name, so the new Machine takes the first free of the plain name, the
  suffixed name and the suffixed name with `-2` to `-5`.
- Those Machines stay in the customer's project until the customer deletes
  them; the plugin never deletes a customer's Machine. So that each take back
  and re-reserve does not grow the list, the Machines tab and a project's
  table list them after the others, under one closed "Taken back (N)"
  disclosure that opens their own table with the same columns. The table's
  search narrows them as well and hides the row when none match; filtering
  the state to Taken back lists them in the table itself instead. When they
  are the only Machines listed, or the only search matches, the row opens by
  itself and the empty table above it is hidden, so no "No Machines" sits
  over them. Each still links to its Machine page.

**Reserve creates the Machine.** A customer who sees a reserved server but no
Machine reads the reservation as failed, so a new reservation continues, as
the signed-in staff member, into the customer project:

- It waits, at most 30 seconds, for the offering's `status.reservations` to
  show the class published in the project.
- It creates one Machine in namespace `default`, named `machine-` and five
  Crockford base32 characters hashed from the server and the project. The
  name becomes the customer's hostname, so it never comes from our hardware
  names. Two flows for one server and project choose the same name, and the
  API's 409 stops the second. The Machine has the reserved-only class, the first
  profile the offering allows that the server fits, and a Location. Fleet's
  allocator does not pick servers by location, so any Location of the project
  serves: its only usable one (not deleting, not Ready False), or the one the
  operator chooses in a select shown only when there are several; Reserve
  waits for that read before it can be saved.
- A Machine bound to the server, or unbound Machines of the class at least as
  many as the project's free reserved servers in the pool, counts as already
  there. This is checked before the wait, again right before the create, and
  again after a 409. A Machine that merely has the chosen name is never
  taken for this server's: the step tries the next of five more names hashed
  the same way. Leaving the page during the wait stops the step
  before any write.

The result line says "Reserved <server> for <project> and created Machine
<name>." If the Machine cannot be created (denied, class not published in
time, no Location) the reservation is kept, and the line says why and offers
**Deliver a machine**, which opens the same step in its own dialog. Deliver a
machine is also in the Servers row menu and, in the project view's Machines
table, in the Machine column of a reserved, usable server with no Machine
bound or waiting; Open to project
continues into it on its own.

**One menu wherever a server shows.** A row of a project's Machines table
on a server the project holds carries the Servers table's row menu beside the
server, and a Machine's page carries it at the end of its title by the same
rule (`offersServerMenu`): the server is reserved for this project, or
reserved for nobody and bound to this row's own Machine. A Machine of another
project still running on a server now reserved elsewhere never offers that
reservation's actions, and nothing is offered while the Machine is deleted,
taken back, or its server's allocation is releasing or unread. The menu has the same
`capacityMenu()` entries and the same Reserve/Edit/Release/Take back and
Deliver a machine dialogs (`server-actions.tsx`, which the Servers tab uses
too), without Delete. A Machine with no server, or one taken back, has no
menu. A write refreshes the capacities as on the Servers tab and then reads
the project's Machines and the allocations again, so the row and the
Machine's state follow at once.

A Machine's page shows its state, next step and primary facts (project,
profile, server, pool, power, Location, created); the offering, the
allocation's name and the conditions table sit behind a **Conditions**
disclosure, closed by default. The Machines tables' columns are Machine |
State | Project | Server | Age on the Machines tab and Machine | State |
Server | Age on a project's table: offering and profile are plumbing to a
support engineer, and the offering's internal name (such as a pool's
`-reserved` offering) is no primary fact anywhere.

A project's view lists its Machines and servers in one table, since a
reservation now creates the Machine and separate Servers and Machines tables
showed the same pair twice. That table is the page: no Offerings table sits
above it, on the Machines tab's project view or the customer project page. A Machine and the server it is bound to are one
row with the Machine's state; a server reserved for the project with no
Machine is a row with its Capacity state and the Machine side empty; a
Machine with no server has the server side empty. The state filter names
those server rows by their Capacity state. The all-projects Machines tab
lists Machines only.

A server reserved for a project that cannot use it (no reserved-only offering
with a fitting hardware profile and no Active access grant of an ordinary
offering that sells it to the project) shows **Open to project** beside the project, in the
Servers table and the project view's row for the server. It writes the
same offering step without a confirmation, since the offering grants only the reservation
holder; its tooltip says what it writes. When no write would help, a "Not
usable" popover gives the reason instead.

The Offerings page has three tabs held in `?tab=`: **Offerings** (default),
**Access grants** (`grants`) and **Hardware profiles** (`profiles`, where the
old `/profiles` page redirects).

**Offerings** columns are Name | Capacity | Hardware profiles | Access. A reserved-only
offering, the kind Reserve creates as `<pool>-reserved`, carries a
"Reservation" mark beside its name and offers no Delete while any server is
reserved through it, or while capacity is unread: reservations depend on it.
The mark's popover then says so; with no holders Delete is offered and the
popover says nothing about deletion. It lists the projects that hold it,
derived from the reserved capacities it selects, and its Capacity cell reads
`pool · n reserved`. Fleet writes no marker for an offering the UI created,
so every reserved-only offering is treated alike. A row's Grant access, Edit and
Delete are at least 36px targets (44px on touch, `.fleet-offering-actions`). Otherwise Capacity is the
pool the offering selects as `central-metal · 1 free · 1 reserved of 8`,
counted by the rule the Machines tab's Waiting state uses
(`offeringPoolCounts`: the offering's whole label selector, each server joined
to its MachineAllocation), linked to Servers filtered to that pool. The count
is amber when nothing in the pool is free, and "?" when capacity cannot be
read; "? free" when allocations cannot be read, since a Pending allocation may
hold any otherwise free server. `?offering=<name>`
shows one offering with a "Show all" button. The create and
edit forms pick the pool from the pools that MachineCapacities carry, each with
its count, and derive the namespace from that choice; with no readable pool, an
offering cannot be created. An edit keeps the selector unless the pool
changes, and then replaces it with exactly the pool label. Both forms have a
"Reserved servers only" checkbox that sets or removes
`capacity.reservedOnly`.

**Access grants** is its own tab, one row per MachineOfferingAssignment:
Offering | Project | Hardware profiles | State | Status. Project is "All consumer
projects" or the "organization / project" label, with the project name as the
tooltip. Hardware profiles is "All" or the selected names. Status is one badge that
opens a popover with the condition's message:

| Badge | When |
| --- | --- |
| Not evaluated | No status yet |
| Updating | `observedGeneration` is behind the spec |
| Rejected (red) | `Accepted=False`, except `ProfileNotOffered` for only some profiles |
| Published, with a warning | `Accepted=False ProfileNotOffered` for some profiles; names them |
| Revoked | `Revoked=True`; grey when suspended, amber otherwise |
| Published · n/m (green) | `Published=True`, with published / eligible projects |
| Pending · n/m (amber), Conflict · n/m (red), No projects | `Published=False` by reason |
| Unknown | `Published` is Unknown or absent |

Grant access, Hardware profiles and Suspend or Resume open dialogs; the Suspend and Resume
dialog states its effect in one sentence. A failed write stays in the dialog
with its error, and a finished one says what it did in one line above the
tables. A new assignment is named
`<offering>.all-consumers` or `<offering>.project.<project>`, and the picker
leaves out audiences that already hold the offering. The offering and audience
are immutable and have no edit control. Assigning a reserved-only offering is
allowed; the dialog notes that it is not needed. Every check of whether a
project holds an offering, on the Machines views as well, counts the grant a
reservation implies, by the rule Fleet uses for which reservations count. See [provider offerings](provider-offerings.md#reserved-only-offerings).

Assignments are listed whenever any exist, including ones whose offering is
gone (named by its resource name) and when offerings cannot be read. Deleting
an offering first deletes its assignments, listed at delete time, so a later
offering of the same name grants no old audience; its confirmation shows how
many go with it. The first failed assignment delete stops it, keeps the
offering, and keeps the dialog open with the error.

### Server test and Device function

A Device's effective function is its own `spec.function` when set, else its
DeviceType's `spec.class`, else none (server, network, power or passive; see
[Device class and function](../operations/physical-inventory.md#device-class-and-function)).
The UI reads the effective function, never the class alone: two boxes of one
model can be deployed differently (`effectiveFunction` in
`provider/src/lib/hardware-catalog.ts`).

| Place | Test |
| --- | --- |
| `serverDevice` in `provider/src/lib/device-capacity.ts`: the Servers page rows (`joinServers`), the Devices list Capacity column and "All servers" filter, and the Device page capacity strip (`deviceUsage`) | Effective function `server`. Any other function or class (network, power, passive) is not a server, even with a BMC or a MachineCapacity. Fallback for unclassified models: a Device with no effective function is a server when it records a BMC endpoint or a MachineCapacity names it. A server without a BMC gets the "Record its BMC endpoint" step |
| `IsServer` in `internal/api/inventory/v1alpha1` (Go): `serverstatus.Projector`, which Devices get a `ServerStatus` | Effective function `server`, the rule `serverDevice` ports; a MachineCapacity that names a Device also makes it a server. Planned capacity names no Device and gets none |
| `plannedServerSlot` in `provider/src/lib/server-list.ts`: a planned slot with no Device and no capacity on the Servers page | The slot's DeviceType has class `server`. Nothing is inferred from other Devices; an unlisted or unclassified model is not a server |
| `offeredServer` in `provider/src/lib/capacity-registration.ts`: the registration picker (`registrationChoices`), the empty-picker message in `create-capacity-dialog.tsx` | A BMC endpoint is recorded, and the effective function is `server` or unset. A Device whose function or model class says network, power or passive is not offered; an unclassified one still is. When DeviceTypes cannot be read, only the Device's own function excludes it |

The fallback exists because many hardware models have no class yet, and
without it their servers would drop off the Servers pages. It goes once every
model is classified, leaving the effective function alone, as Go's `IsServer`
has it. An explicit class wins over the fallback: a Device whose model is
classed as a switch or PDU is not a server even when a MachineCapacity names
it, so a wrong class hides a sold Device until the class is corrected. The
server status projector still writes such a Device a `ServerStatus`, because Go
counts any Device a MachineCapacity names. The Servers
page reads DeviceTypes with the Devices and planned slots. If they cannot be
read, it says so and lists no planned slot without a sale record and no unsold
Device that sets no function; the Devices list and Device page show such a
Device's sale as unreadable rather than guessing either way.

## Deliberate gaps and decisions

| Interaction | Remaining boundary |
| --- | --- |
| Other-writer edits | Reported-location correction is available to managers for operator-managed Devices; GitOps-managed records remain outside the UI. Other edit forms retain their existing restrictions |
| Rack position entry, move/assign equipment | Reported-location correction supports unknown or explicit geometry; physical moves, installation/binding changes and handovers still require separate workflows |
| PowerFeed creation; component or endpoint edits | API kinds exist, but these forms are not implemented. Existing records remain browsable; no dead action buttons |
| Online/active/connected badges, occupancy/free units | No verified evidence projection; never infer health/readiness from inventory |
| Power utilization | Views accept observed telemetry through `TelemetrySource`; only `none` (every build) and a fixture-only mock exist. The real source is [proposed](inventory-telemetry.md) |
| Device role in the UI; primary IP, cages/maps/address, cable length/color | The Device function and DeviceType class are in the API but not shown or used yet ([above](#server-test-and-device-function-proposed)); the rest have no matching authoritative fields in the present contract |
| Hosted infrastructure, circuit/service CRUD, provisioning | Out of scope; networking, IPAM, routing and billing remain with their owners |
| Cross-object consistency and endpoint exclusivity | Prerequisite re-reads are not backend transactions/reservations; operators must review duplicates and changed references |
| Allocation-only servers in synthetic mode | The UI cannot see allocation-only servers in synthetic mode, so it may show them as free |
| Authenticated host acceptance | Still unverified. Supplied host pin `b1489125fe5b77ea6fc379ad378c8e1951174de5` uses Router `^8.3.1`; local harness uses Router 8.5.3. No live login was manipulated |

## Validation and review

Run from the repository:

```sh
pnpm --dir ui/provider test
pnpm --dir ui/provider typecheck
pnpm --dir ui/provider build
go test ./internal/api/inventory/...
git diff --check
```

Prior UI phase results: the UI tests, TypeScript check, production build and the
Go inventory package tests pass. Build warnings concern the existing
transitive undici share and Zod annotation handling; they do not fail the build.
Documentation relative links and whitespace were checked. At that phase, the 68
independent tests remained byte-for-byte identical to the supplied review suite.

The independent suite from an earlier review was
originally copied unchanged into `exact-head-independent.test.tsx` (68 cases), alongside
the original adversarial regressions. New tests cover geometry, unknown height,
non-unit mounts, real filters, hardware payloads, typed references, permission
denial, input retention, unavailable prerequisites, and unmount during delayed
endpoint validation. These are regression evidence, not a new independent review.

Local browser checks use the existing standalone harness with synthetic fixtures
or intercepted `/api/internal` envelopes only. Desktop and 390×844 phone checks
cover compact lists, rack faces/equipment, location and cable links, device and
cable forms, reader/manager controls, denial after submit, partial/no-read states,
session expiry, backend failure, and removed stale identities after observed
denial. Synthetic successful submissions are not live inventory mutations.
Screenshots are local browser artifacts; the original Pencil exports are separate.

### Local visual evidence

Screenshots below were kept in a local browser-artifacts directory
(synthetic data only, not committed application assets):

| Check | Screenshot file |
| --- | --- |
| Before: generic directory | `browser-screenshot-localhost-mwpst023-01d6f601.png` |
| After: compact desktop devices | `browser-screenshot-localhost-mwptcps2-5bac903c.png` |
| After: desktop rack and equipment | `browser-screenshot-127-0-0-1-mwpvdwjl-dfeb7d93.png` |
| After: mobile devices | `browser-screenshot-127-0-0-1-mwpv9qeo-18b6794c.png` |
| After: mobile device form | `browser-screenshot-127-0-0-1-mwpvb96u-707e61d0.png` |
| After: mobile rack faces | `browser-screenshot-127-0-0-1-mwpvcnqw-6a677229.png` |
| Detail read revocation, desktop | `browser-screenshot-127-0-0-1-mwpvf3ib-0af0ac53.png` |
| Detail read revocation, mobile | `browser-screenshot-127-0-0-1-mwpvfer9-fdda9c70.png` |

Keyboard search and Tab navigation, Enter on the rear-face control, facility →
rack and cable → device links were checked. Explicit detail refresh after a
synthetic 403 removed the restricted device name while retaining other categories.
Mobile lists, forms and rack views had no page-wide horizontal overflow. These
checks do not replace screen-reader testing or authenticated host acceptance.

Authenticated host integration, including principal changes and proxy
enforcement, remains a release acceptance check.

## Locations and hardware model pages (implemented)

Site, Facility, Manufacturer and DeviceType pages carry no caveat sentences or
issue banners: counts on tabs show unknown (`?`) and incomplete (amber `N+`)
collections, with the reason in the tooltip.

- **Site.** The header is the site code and, when the Site links exactly one
  readable facility, a link to it. Otherwise the first tab is **Facilities**
  (Facility | Premises code | Racks), with an unresolved membership as one
  amber line. **Racks** uses the shared racks table. **Devices** is a dense
  table: Device | Rack · U (Location, naming the facility, when the devices
  span several) | Model | Serial | Asset tag | Lifecycle; a planned-only or
  unknown location has an amber edge, the reason in its tooltip.
  **Planned slots** is Plan | Planned location | Expected model |
  Registered device, sorted by rack, then unit.
- **Facility.** The header is the premises code (provider and identifier
  type in the tooltip), Site links and the geographic location reference.
  Tabs: **Racks** (Rack | Height | Equipment | Used | Planned | Not recorded
  | Power, under a strip that totals the units, the power as the Rack
  page's compact load per feed; red edge when placements overlap, amber
  when some have no usable position), **Without a rack** (the Rack page's
  equipment table without the U column, plus **Plan**: the plan's link,
  "Unavailable" when plans are unreadable, or amber "Plan not found" with
  the missing plan's name in the tooltip), **Power feeds** (Feed | Rack |
  Capacity) and **Cables** (Cable | Medium | Lanes | End A | End B; red edge
  when another Cable names the same position).
- **Manufacturer.** Tabs **Device types** (Device type | Model key | Size |
  Devices) and **Devices** (Device | Model | Rack · U | Serial | Asset tag,
  reported placement only; the facility only when devices span several or a
  device has no rack). An alias equal to the record name is not repeated in
  the header.
- **DeviceType.** The header is one facts strip: manufacturer link, model key
  (tooltip "Model key"), class, the declared hardware (family, GPUs, CPU
  sockets, each with the tooltip "Declared by staff", left out when not
  declared), height and depth; a zero-U model reads "Zero-U" with no depth.
  **Edit hardware** in the header sets `spec.hardware` only, by a JSON patch
  that tests the UID and resourceVersion it opened on. It is unavailable,
  with the reason as its tooltip, when another field manager owns the exact
  path `f:spec` → `f:hardware`, such as Flux or an importer; the tooltip names
  that manager. A manager that owns other fields does not block it. When
  another manager's entry has no `fieldsV1`, ownership is unknown and the
  action is unavailable. `modelHardwareSummary` in `lib/model-hardware.ts`
  formats the declaration as one line, such as "GPU 8-way · 8× B200 · 2× CPU
  · 8U", for other readers. The picture is `FaceplateDrawing dense` over
  `modelDrawingModel(model)`: the model's layout with every template catalog
  only, no Cables and no rack face. Without banks it reads "Layout not
  recorded". The component table is Component | Type | Face | Connector |
  Positions, Positions only when some template has several; hovering or
  clicking a row outlines its tile. **Devices** uses the Site's device table
  without the Model column.

The Rack page's equipment table lives in `equipment-table.tsx` and is shared
with the Facility's **Without a rack** tab.

### Operational Site membership

Site detail shows linked Facilities, equipment recorded at those premises,
and planned slots. Facility links use `Site.spec.facilityRefs` in the same
namespace, never display names or provider codes. Shared/duplicate Facility links
and device/rack records are deduplicated; equipment is **at linked facilities**,
not assigned to the Site. Counts grant no eligibility, capacity or readiness.

Devices follow the existing reported-placement projection, with explicitly labeled
claim-derived fallback only when no report exists. Rack-only references resolve
through readable, non-deleting Rack records. Every matching device registration
is counted; none is selected as the active device. Plans use their own typed
placement. The implemented API has no execution-status fields, so no plan
shows ready or complete. Operator, address and region are absent from the
implemented Facility schema and are not invented from provider identifiers or
display names.

Missing/deleting Facility references remain unresolved. Denied collections redact
names and links and read "Access denied"; unavailable collections read "Records
unavailable". Readable subsets remain useful with incomplete counts where
dependencies are unavailable or unresolved.

This is presentation over the existing authorized default-only inventory snapshot.
No new queries, forms, mutations, cache policy or session/operation guards are
introduced. Same-principal cache reuse, observed denial redaction, actual session
fencing, inert visible blur/focus and exact mutation preconditions are unchanged.

Validation uses provider component/regression tests, typecheck and production build,
plus documentation link and whitespace checks. Tests cover Site → Facility → Rack
→ claim/device paths, direct reports, duplicates/shared premises,
missing/deleting/foreign references, denied collections and partial reads. No
browser or authenticated host acceptance, live inventory reads/writes, deployment,
or operational readiness is claimed. Responsive behavior uses the existing scoped
layout and scrollable Datum tables; visual layout remains unverified in a browser.

Consumer/shared API code is unchanged by this provider-only presentation
change.

## Observed network port traffic

The provider plugin reads the staff portal's same-origin `POST /api/metrics` for a readable Device with recorded network ports. Its component table and port details show switch-side RX/TX bits per second, never inferred peer traffic or link status. One query per Device refreshes every minute; the UI computes counter deltas over up to five minutes, allowing for resets. A reading older than five minutes is stale; if no samples remain in the ten-minute lookback it is not reported. Samples must match a unique Device info source and current UID at their observation times. The inventory read gate is not server-side metrics RBAC: the host authorizes staff access. Fixture mode does not call the live endpoint. This is plugin behavior, not evidence that any portal deployment has picked up the build.

Interfaces are what the device reports; ports are what inventory records. Each reported interface finds its physical port by name when the page reads. The naming rule is chosen by the canonical name of the Device's manufacturer, read through its device type; a Device with no device type, or whose manufacturer has no rule, gets none. The only rule today is Arista EOS on a fixed switch: `Ethernet<N>/<L>` is lane L of the port named `Ethernet<N>/1`, and `Ethernet<N>` and `Management<N>` are their own ports. Every port the device type lists is a physical port, whatever its name, so a device type that lists `Ethernet3/1` and `Ethernet3/2` as two cages keeps them apart. A recorded port the device type does not list is a lane when the rule places it as a lane of another physical port; that is a lane recorded as if it were hardware, and its Cable state counts toward the port's tile and row. A reported name that is exactly one physical port's name is that port before any lane rule; otherwise the rule places it, and with no rule it goes with the Device. A name the rule says names no port, such as a port channel or VLAN interface, never matches a port, whatever a recorded component is called. The faceplate and the component table show each physical port once with the sum of the interfaces it carries; a port carrying more than one, or carrying an interface other than its own name, lists them as lanes, each with its rate, and a recorded lane with a Cable stays visible under its port even when the device does not report it. A Cable end on the port's own component that names a breakout lane is shown on that lane's row, and such a Cable makes the port show lanes by itself, even when the device reports one interface or none; a lane row that only a Cable creates is labelled with its lane number and shows no rate. Once a port shows lanes, a Cable end on the port with no lane is shown on lane 1, so the port row names no single peer; a port that is not broken out keeps a whole-port Cable on its row. Placing a Cable on a lane row never changes its state: conflicts come from the Cable rules alone. A port's current rate sums only the interfaces with a reading in the last five minutes, so a lane that stops reporting drops out of the sum rather than blanking the port. In a history, an interface counts at a time only when both of its directions have a point there. Port channels, VLAN interfaces and any interface that reaches no single port are listed with the Device. The Device total adds physical ports only, because a port channel or VLAN interface repeats its members' traffic.
