# Infrastructure navigation in the staff portal (proposal)

This is a proposed contract between the Bare Metal staff plugin and
staff-portal. The plugin's side is implemented: its manifest entry, pages
without tabs, and the tests listed below. Staff-portal's side is not
implemented or verified.

A host without `items` support strips the field. It then shows one
**Infrastructure** entry, which opens Servers, and the other pages are
reachable only by URL. The plugin pages are described in
[Staff inventory UI](staff-inventory-ui.md#plugin-pages-servers-machines-and-offerings).

## Proposal

There is no separate plugin rail. The plugin's one `portal.nav/platform` entry
stays one item in the Operations menu (the top-bar dropdown) and in the
Operations rail. Its optional `items` make that item a collapsible parent,
using staff-portal's one-level `NavSubItem.children` behaviour:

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

Hardware models (Manufacturers and Device types) are a category group on
Inventory, and Hardware profiles are a tab on Offerings. The `catalog` and
`profiles` paths are not items. Their pages stay mounted only to redirect old
links to `inventory?kind=Manufacturer` and `offerings?tab=profiles`, keeping a
given `kind`, record and filters. Every page keeps its own route, so deep
links such as `/offerings?offering=…` and `/inventory?kind=Device&record=…`
open it directly.

## Rules the host applies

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
- A host that does not know `items` strips it, because its zod schema drops
  unknown keys. The plugin can therefore ship the field first.

## Plugin checks

`ui/provider/src/plugin-exposes.test.ts` checks the entry against this
contract: its ids and paths, that no item has `children`, that every path is a
`portal.page/platform` page, and that icons are limited to `server`, `cpu`,
`boxes`, `layers`, `settings` and `package`.
