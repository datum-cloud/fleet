// The pages `pnpm screenshots` captures. Add a view by appending an entry.
//
// Each page is captured at every viewport in VIEWPORTS (desktop light,
// desktop dark, phone) unless `viewports` narrows it. Paths are preview URLs
// served from the fixture build; record names come from
// src/lib/inventory-fixtures.ts (FIXTURE_NAMES), and a unit test checks that
// every `record=` named here exists in the fixture dataset.
//
// Keep this file free of imports: Node runs the capture script directly by
// stripping types, and the app's modules use bundler-style imports.

export interface Viewport {
  name: string;
  width: number;
  height: number;
  theme: 'light' | 'dark';
  mobile?: boolean;
  /** Phone-width checks: the page must not scroll horizontally. */
  checkOverflow?: boolean;
  /** Captured only for pages that list it in `viewports`. */
  optIn?: boolean;
}

export interface CapturePage {
  /** File name stem: <name>-<viewport>.png. Lowercase and hyphenated. */
  name: string;
  /** Path and query on the preview server, without `theme`. */
  path: string;
  /** CSS selector that must be visible before capture. */
  ready: string;
  /** Capture only this element instead of the full page. */
  element?: string;
  /** Viewport names to capture; defaults to every viewport that is not opt-in. */
  viewports?: string[];
  /**
   * Selectors to click (tap, on touch viewports) in order after `ready`, such as a port tile and then its card's More.
   * A `{ fill, text }` step types text into a field instead, such as a dialog's reason.
   */
  click?: string | (string | { fill: string; text: string })[];
}

export const VIEWPORTS: Viewport[] = [
  { name: 'desktop-light', width: 1280, height: 900, theme: 'light' },
  { name: 'desktop-dark', width: 1280, height: 900, theme: 'dark' },
  { name: 'phone', width: 390, height: 844, theme: 'light', mobile: true, checkOverflow: true },
  { name: 'phone-dark', width: 390, height: 844, theme: 'dark', mobile: true, checkOverflow: true, optIn: true },
];

const CONNECTION_VIEWPORTS = ['desktop-light', 'desktop-dark', 'phone-dark'];
const tile = (componentID: string) => `.inventory-port[data-tile$="/${componentID}"]`;

const INVENTORY = '/plugins/metal-datumapis-com/inventory';
const record = (kind: string, name: string, extra = '') => `${INVENTORY}?kind=${kind}&record=${name}&namespace=default${extra}`;

const INSTALL_EDIT = '[data-testid="fleet-plugin-device-install-edit"]:enabled';
/** The current value, once the disks and ports are read; clicking it changes nothing. */
const INSTALL_READY = '[data-testid="fleet-plugin-install-settings"]:has([role="combobox"]:enabled) [data-testid="fleet-plugin-install-current"]';

export const PAGES: CapturePage[] = [
  { name: 'inventory-list', path: INVENTORY, ready: '[data-testid="fleet-plugin-inventory-list"] table' },
  { name: 'hardware-models', path: '/plugins/metal-datumapis-com/inventory?kind=Manufacturer', ready: '[data-testid="fleet-plugin-inventory-list"] table' },
  { name: 'capacity-list', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', viewports: ['desktop-light', 'desktop-dark', 'phone', 'phone-dark'] },
  // Servers › Overview (slice P2) over the 2,000-server fixture: facility cards, then the capacity table.
  { name: 'servers-overview', path: '/plugins/metal-datumapis-com?fixture=fleet-scale', ready: '[data-testid="fleet-plugin-facility-card"]', viewports: ['desktop-light', 'desktop-dark', 'phone', 'phone-dark'] },
  { name: 'servers-overview-table', path: '/plugins/metal-datumapis-com?fixture=fleet-scale&overview=table', ready: '[data-testid="fleet-plugin-overview-capacity"] table', viewports: ['desktop-light', 'desktop-dark'] },
  { name: 'servers-overview-small', path: '/plugins/metal-datumapis-com', ready: '[data-testid="fleet-plugin-facility-card"]', viewports: ['desktop-light', 'phone'] },
  // The Servers list at fleet scale: 2,000 synthetic servers over three sites (src/lib/fleet-scale-fixture.ts).
  { name: 'servers-fleet-scale', path: '/plugins/metal-datumapis-com?fixture=fleet-scale&tab=all', ready: '[data-testid="fleet-plugin-server-total"]', viewports: ['desktop-light', 'desktop-dark', 'phone', 'phone-dark'] },
  { name: 'servers-fleet-scale-grouped', path: '/plugins/metal-datumapis-com?fixture=fleet-scale&view=needs-attention&group=rack', ready: '[data-testid="fleet-plugin-server-group-title"]', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'capacity-pool', path: '/plugins/metal-datumapis-com?namespace=fleet-provider&pool=central-metal', ready: '[data-testid="fleet-plugin-capacity-filter"]', viewports: ['desktop-light'] },
  // The Reserve dialog: what a reservation does before a project is chosen, then in a pool no offering sells, where Reserve also adds the reserved-only offering.
  { name: 'capacity-reserve', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-01"]', 'role=menuitem[name=/^Reserve…/]'], viewports: ['desktop-light', 'phone', 'phone-dark'] },
  { name: 'capacity-set-location', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-13"]', 'role=menuitem[name=/^Set Location…/]'], viewports: ['desktop-light', 'phone'] },
  { name: 'capacity-reserve-no-offering', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for edge1-baremetal-01"]', 'role=menuitem[name=/^Reserve…/]', '[data-testid="fleet-plugin-reserve-capacity-form"] [role="combobox"]', 'role=option[name="Example Org / Alpha"]'], viewports: ['desktop-light', 'phone'] },
  // A server no profile fits: Reserve is blocked, with the way to Profiles.
  { name: 'capacity-reserve-no-fit', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for edge1-baremetal-03"]', 'role=menuitem[name=/^Reserve…/]'], viewports: ['desktop-light', 'phone'] },
  // Install settings: nothing set, the disk list, set and in use, clearing, a new disk on a server in use, a used server that was never wiped, the port list, adding a port, no hardware read, the Server page's row, the row menu and Reserve's warning.
  { name: 'install-empty', path: record('Device', 'example-srv-a01-02'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY], viewports: ['desktop-light', 'phone'] },
  { name: 'install-disks', path: record('Device', 'example-srv-a01-02'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY, 'role=combobox[name="Install disk"]'], viewports: ['desktop-light', 'phone'] },
  { name: 'install-in-use', path: record('Device', 'example-srv-a01-01'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-clear', path: record('Device', 'example-srv-a01-01'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, '[data-testid="fleet-plugin-install-clear"]:enabled'], viewports: ['desktop-light'] },
  { name: 'install-erase-disk', path: record('Device', 'example-srv-a01-01'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY, 'role=combobox[name="Install disk"]', 'role=option[name=/SYNTH-A01-01-D2/]', '[data-testid="fleet-plugin-install-erase"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-clear-unwiped', path: record('Device', 'example-srv-a01-05'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY, 'role=combobox[name="Install disk"]', 'role=option[name=/SYNTH-A01-05-D1/]', 'role=combobox[name="Network port"]', 'role=option[name=/^eth0/]', '[data-testid="fleet-plugin-install-confirm"]', '[data-testid="fleet-plugin-install-save"]:enabled', `body:not(:has([role="dialog"])) ${INSTALL_EDIT}`, '[data-testid="fleet-plugin-install-clear"]:enabled'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-never-wiped', path: record('Device', 'example-srv-a01-05'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-ports', path: record('Device', 'example-srv-a01-05'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY, 'role=combobox[name="Network port"]'], viewports: ['desktop-light'] },
  { name: 'install-add-port', path: record('Device', 'example-srv-a01-05'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, INSTALL_READY, 'role=button[name="Add EthernetInterface1 to the record"]', '[data-testid="fleet-plugin-record-port-send"]:enabled'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-no-hardware', path: record('Device', 'example-srv-a02-03'), ready: INSTALL_EDIT, click: [INSTALL_EDIT, '[data-testid="fleet-plugin-install-hardware"] >> nth=0'], viewports: ['desktop-light'] },
  { name: 'install-row-set', path: record('Device', 'example-srv-a01-01'), ready: INSTALL_EDIT, element: '[data-testid="fleet-plugin-server-lifecycle"]', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'install-row-empty', path: record('Device', 'example-srv-a01-02'), ready: INSTALL_EDIT, element: '[data-testid="fleet-plugin-server-lifecycle"]', viewports: ['desktop-light'] },
  { name: 'install-menu', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: '[aria-label="Actions for central1-baremetal-07"]', viewports: ['desktop-light'] },
  { name: 'install-reserve-warning', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-01"]', 'role=menuitem[name=/^Reserve…/]', '[data-testid="fleet-plugin-reserve-no-install"]'], viewports: ['desktop-light', 'desktop-dark'] },
  // Release: what the project loses.
  { name: 'sale-put-up', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-07"]', 'role=menuitem[name=/^Put up for sale…/]'], viewports: ['desktop-light', 'phone'] },
  { name: 'sale-put-up-preflight', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-07"]', 'role=menuitem[name=/^Put up for sale…/]', { fill: '[data-testid="fleet-plugin-sale-reason"]', text: 'Qualified; rack A01 ready for sale' }, '[data-testid="fleet-plugin-sale-check"]', '[data-testid="fleet-plugin-sale-confirm"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'sale-take-off-preflight', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-04"]', 'role=menuitem[name=/^Take off sale…/]', { fill: '[data-testid="fleet-plugin-sale-reason"]', text: 'PDU swap in rack A01, change CHG-77' }, '[data-testid="fleet-plugin-sale-check"]'], viewports: ['desktop-light', 'phone'] },
  { name: 'capacity-release', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-04"]', 'role=menuitem[name=/^Release reservation…/]'], viewports: ['desktop-light'] },
  // Machines across consumer projects: every state the tab derives, one project's view, a bound and a waiting Machine.
  // A reservation that takes the server back when it ends, with its Machine running: Release names the Machine and turns destructive; Edit pre-fills the choice.
  { name: 'capacity-release-take-back', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-09"]', 'role=menuitem[name=/^Release reservation…/]'], viewports: ['desktop-light', 'phone'] },
  { name: 'capacity-edit-reservation', path: '/plugins/metal-datumapis-com?tab=all', ready: '[data-testid="fleet-plugin-capacity-table"] table', click: ['[aria-label="Actions for central1-baremetal-09"]', 'role=menuitem[name=/^Edit reservation…/]'], viewports: ['desktop-light', 'phone'] },
  { name: 'machine-detail-reclaimed', path: '/plugins/metal-datumapis-com/machines?project=example-project-charlie&namespace=default&machine=reserved-04', ready: '[data-testid="fleet-plugin-machine-details"]', viewports: ['desktop-light', 'phone'] },
  { name: 'machine-list', path: '/plugins/metal-datumapis-com/machines', ready: '[data-testid="fleet-plugin-machine-table"] table' },
  { name: 'machine-project', path: '/plugins/metal-datumapis-com/machines?project=example-project-alpha', ready: '[data-testid="fleet-plugin-project-view"] [data-testid="fleet-plugin-machine-table"] table', viewports: ['desktop-light', 'desktop-dark', 'phone', 'phone-dark'] },
  { name: 'machine-detail-bound', path: '/plugins/metal-datumapis-com/machines?project=example-project-alpha&namespace=default&machine=web-01', ready: '[data-testid="fleet-plugin-machine-details"]' },
  { name: 'machine-detail-waiting', path: '/plugins/metal-datumapis-com/machines?project=example-project-alpha&namespace=default&machine=batch-01', ready: '[data-testid="fleet-plugin-machine-details"]', viewports: ['desktop-light', 'phone'] },
  { name: 'machine-project-unreadable', path: '/plugins/metal-datumapis-com/machines?project=example-project-delta', ready: '[data-testid="fleet-plugin-project-view"]', viewports: ['desktop-light'] },
  // A project's Machines taken back, opened from their one closed row after the table.
  { name: 'machine-project-taken-back', path: '/plugins/metal-datumapis-com/machines?project=example-project-charlie', ready: '[data-testid="fleet-plugin-machine-taken-back"]', click: '[data-testid="fleet-plugin-machine-taken-back"] > summary', viewports: ['desktop-light', 'phone'] },
  // A customer project's own Bare Metal page, at the host's project-scoped mount: its Machines, one Machine, and a project that is not a consumer.
  // The Servers table's row menu on a project's server, and on a Machine's page; the Machine's conditions opened.
  { name: 'machine-project-menu', path: '/plugins/metal-datumapis-com/machines?project=example-project-bravo', ready: '[data-testid="fleet-plugin-project-view"] [data-testid="fleet-plugin-machine-table"] table', click: '[aria-label="Actions for central1-baremetal-04"]', viewports: ['desktop-light', 'phone', 'phone-dark'] },
  { name: 'machine-detail-menu', path: '/plugins/metal-datumapis-com/machines?project=example-project-bravo&namespace=default&machine=reserved-01', ready: '[data-testid="fleet-plugin-machine-server-menu"]', click: '[aria-label="Actions for central1-baremetal-09"]', viewports: ['desktop-light', 'phone'] },
  { name: 'machine-detail-conditions', path: '/plugins/metal-datumapis-com/machines?project=example-project-alpha&namespace=default&machine=web-01', ready: '[data-testid="fleet-plugin-machine-details"]', click: '[data-testid="fleet-plugin-machine-details"] > summary', viewports: ['desktop-light', 'phone'] },
  { name: 'project-machines', path: '/customers/projects/example-project-alpha/plugins/metal-datumapis-com', ready: '[data-testid="fleet-plugin-project-machines"] [data-testid="fleet-plugin-machine-table"] table' },
  { name: 'project-machine-detail', path: '/customers/projects/example-project-alpha/plugins/metal-datumapis-com/default/web-01', ready: '[data-testid="fleet-plugin-machine-details"]' },
  { name: 'project-not-consumer', path: '/customers/projects/example-project-echo/plugins/metal-datumapis-com', ready: '[data-testid="fleet-plugin-project-not-consumer"]', viewports: ['desktop-light'] },
  { name: 'hardware-profiles', path: '/plugins/metal-datumapis-com/offerings?tab=profiles', ready: '[data-testid="fleet-plugin-profile-table"] table' },
  { name: 'offering-list', path: '/plugins/metal-datumapis-com/offerings', ready: '[data-testid="fleet-plugin-offering-table"] table' },
  { name: 'access-grants', path: '/plugins/metal-datumapis-com/offerings?tab=grants', ready: '[data-testid="fleet-plugin-assignment-table"] table', viewports: ['desktop-light', 'phone'] },
  // A reserved-only offering's marker, opened: what it means and who holds it through reservations.
  { name: 'offering-reserved-only', path: '/plugins/metal-datumapis-com/offerings', ready: '[data-testid="fleet-plugin-offering-reserved-only"]', click: '[data-testid="fleet-plugin-offering-reserved-only"]', viewports: ['desktop-light', 'phone'] },
  { name: 'rack-elevation', path: record('Rack', 'example-rack-a01'), ready: '.inventory-rack-layout' },
  { name: 'rack-overlap', path: record('Rack', 'example-rack-a02'), ready: '.inventory-rack-layout' },
  { name: 'rack-zero-u-tray', path: record('Rack', 'example-rack-a03'), ready: '[data-testid="rack-zero-u-tray"]' },
  { name: 'rack-page-elevation', path: record('Rack', 'example-rack-a01'), ready: '.inventory-rack-stage' },
  { name: 'rack-page-selected', path: record('Rack', 'example-rack-a01', '&selectedKind=Device&selected=example-leaf-a01'), ready: '.inventory-rack-panel[data-variant="side"] .inventory-faceplate', viewports: ['desktop-light', 'desktop-dark'] },
  { name: 'rack-page-equipment', path: record('Rack', 'example-rack-a01', '&tab=equipment'), ready: '.inventory-rack-tab[data-tab="equipment"] table' },
  { name: 'rack-power-redundancy', path: record('Rack', 'example-rack-a01', '&tab=power'), ready: '.inventory-rack-tab[data-tab="power"]' },
  { name: 'rack-page-cables', path: record('Rack', 'example-rack-a01', '&tab=cables'), ready: '.inventory-rack-tab[data-tab="cables"] table' },
  { name: 'rack-page-phone-sheet', path: record('Rack', 'example-rack-a01', '&selectedKind=Device&selected=example-srv-a01-01'), ready: '.inventory-rack-panel[data-variant="sheet"] .inventory-faceplate', viewports: ['phone'] },
  // The Server page (slice 6): a server in use, a healthy free one, one needing action, one Fleet has no summary for, and its Hardware & cabling tab.
  { name: 'server-detail', path: record('Device', 'example-srv-a01-01'), ready: '[data-testid="fleet-plugin-server-lifecycle"]' },
  { name: 'server-page-healthy', path: record('Device', 'example-srv-a02-03'), ready: '[data-testid="fleet-plugin-server-health"]' },
  // Qualify: the dialog with a usable plan, each thing in its way, and the run's progress and result in the banner and All operations.
  { name: 'server-qualify-ready', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-ready'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', { fill: '[data-testid="fleet-plugin-qualify-reason"]', text: 'New delivery, ready to qualify' }, { fill: '[data-testid="fleet-plugin-qualify-confirm"]', text: 'Compute a02-03' }], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-waiting', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-waiting'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-waits"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-wiped', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-wiped'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-wipe"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-no-plan', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-no-plan'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  // Create plan, from the same dialog: as it opens, confirmed, created, replacing two plans, and refused.
  { name: 'server-create-plan', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-no-plan'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-create-plan-open"]:not([disabled])', '[data-testid="fleet-plugin-create-plan"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-create-plan-confirmed', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-ambiguous'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-create-plan-open"]:not([disabled])', '[data-testid="fleet-plugin-create-plan"] [role="combobox"]', 'role=option[name="amd64"]', '[data-testid="fleet-plugin-create-plan-confirm"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-create-plan-created', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-no-plan'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-create-plan-open"]:not([disabled])', '[data-testid="fleet-plugin-create-plan"] [role="combobox"]', 'role=option[name="amd64"]', '[data-testid="fleet-plugin-create-plan-confirm"]', '[data-testid="fleet-plugin-create-plan-send"]', '[data-testid="fleet-plugin-create-plan-done"]'], viewports: ['desktop-light'] },
  { name: 'server-create-plan-no-image', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-no-image'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-create-plan-refused"]'], viewports: ['desktop-light', 'phone'] },
  { name: 'server-qualify-ambiguous', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-ambiguous'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-blocked', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-blocked'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-not-active', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-not-active'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-old-plan', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-old-plan'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-no-interface', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-no-interface'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-adopted', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-adopted'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-unreadable', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-unreadable'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', '[data-testid="fleet-plugin-qualify-blockers"]'], viewports: ['desktop-light'] },
  { name: 'server-qualify-sent', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-ready'), ready: '[data-testid="fleet-plugin-qualify"] button:not([disabled])', click: ['[data-testid="fleet-plugin-qualify"] button:not([disabled])', { fill: '[data-testid="fleet-plugin-qualify-reason"]', text: 'New delivery, ready to qualify' }, { fill: '[data-testid="fleet-plugin-qualify-confirm"]', text: 'Compute a02-03' }, '[data-testid="fleet-plugin-qualify-send"]', '[data-testid="fleet-plugin-qualify-result"]:not(:empty)'], viewports: ['desktop-light', 'phone'] },
  { name: 'server-qualify-running', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-running'), ready: '[data-testid="fleet-plugin-server-operations"] table', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-passed', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-passed'), ready: '[data-testid="fleet-plugin-server-operations"] table', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-failed', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-failed'), ready: '[data-testid="fleet-plugin-server-operations"] table', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-refused', path: record('Device', 'example-srv-a02-03', '&fixture=qualify-refused'), ready: '[data-testid="fleet-plugin-server-operations"] table', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'server-qualify-unavailable', path: record('Device', 'example-srv-a01-01'), ready: '[data-testid="fleet-plugin-qualify"]', element: '.inventory-record-header', viewports: ['desktop-light', 'phone'] },
  { name: 'servers-qualify-menu', path: '/plugins/metal-datumapis-com?tab=all&q=a02-03&fixture=qualify-ready', ready: '[data-testid="fleet-plugin-row-menu"]', click: '[data-testid="fleet-plugin-row-menu"]', viewports: ['desktop-light', 'phone'] },
  { name: 'servers-qualify-operations', path: '/plugins/metal-datumapis-com/operations?fixture=qualify-failed', ready: '[data-testid="fleet-plugin-operations-table"] table', viewports: ['desktop-light', 'phone'] },
  // A site's servers with a planned capacity and a planned slot not marked as capacity yet, and that slot's menu.
  { name: 'site-planned', path: '/plugins/metal-datumapis-com/sites/example-site-one', ready: '[data-testid="fleet-plugin-capacity-slot"]' },
  { name: 'site-planned-menu', path: '/plugins/metal-datumapis-com/sites/example-site-one?q=A03', ready: '[data-testid="fleet-plugin-capacity-slot"]', click: '[aria-label="Actions for Installation · A03 U30"]', viewports: ['desktop-light', 'phone'] },
  { name: 'server-page-needs-action', path: record('Device', 'example-srv-a01-05'), ready: '[data-testid="fleet-plugin-server-health"]' },
  { name: 'server-page-no-summary', path: record('Device', 'example-srv-a03-01'), ready: '[data-testid="fleet-plugin-server-health"]' },
  { name: 'server-page-hardware', path: record('Device', 'example-srv-a01-01'), ready: '[data-testid="fleet-plugin-server-hardware"]' },
  { name: 'server-page-history', path: record('Device', 'example-srv-a01-01'), ready: '[data-testid="fleet-plugin-server-history-card"] button', click: '[data-testid="fleet-plugin-server-history-card"] button', viewports: ['desktop-light', 'phone'] },
  // The secondary tab and the Record section that closes every record page.
  { name: 'device-hardware', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '[data-tab="hardware"] .inventory-fact-section', element: '.inventory-record-tabs', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  // BMC discovery in the Hardware & management tab: matched, identity mismatch, key not approved.
  { name: 'device-discovery-matched', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '[data-tab="hardware"] .inventory-discovery-chips', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'device-discovery-mismatch', path: record('Device', 'example-srv-a01-02', '&tab=hardware'), ready: '[data-tab="hardware"] .inventory-discovery-chips', element: '.inventory-record-tabs', viewports: ['desktop-light', 'phone'] },
  { name: 'device-discovery-pin', path: record('Device', 'example-srv-a01-05', '&tab=hardware'), ready: '[data-tab="hardware"] .inventory-discovery-chips', viewports: ['desktop-light', 'phone'] },
  { name: 'device-discovery-none', path: record('Device', 'example-srv-a02-02', '&tab=hardware'), ready: '[data-tab="hardware"] .inventory-fact-section', element: '.inventory-record-tabs', viewports: ['desktop-light', 'phone'] },
  // Staff power: the header control and fact, the dialog and its destructive confirmation, the Operations tab, and a server with an operation running.
  { name: 'device-power-header', path: record('Device', 'example-srv-a01-01'), ready: '.inventory-power-control button', element: '.inventory-record-header', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'device-power-dialog', path: record('Device', 'example-srv-a01-01'), ready: '.inventory-power-control button:not([disabled])', click: ['[data-testid="fleet-plugin-power-menu"]', 'role=menuitem[name="Force restart"]'], viewports: ['desktop-light', 'phone'] },
  { name: 'device-power-operations', path: record('Device', 'example-srv-a01-01', '&tab=operations'), ready: '[data-tab="operations"] table', element: '.inventory-record-tabs', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'device-power-running', path: record('Device', 'example-srv-a01-05', '&tab=operations'), ready: '[data-tab="operations"] table', viewports: ['desktop-light', 'phone'] },
  { name: 'device-location', path: record('Device', 'example-leaf-a01', '&tab=location'), ready: '[data-tab="location"] .inventory-fields', element: '.inventory-record-tabs', viewports: ['desktop-light', 'phone'] },
  { name: 'record-footer', path: record('Device', 'example-srv-a01-01'), ready: '.inventory-record-footer', element: '.inventory-record-footer', viewports: ['desktop-light', 'phone'] },
  // Device detail for a model without a layout (grouped tiles), and the one component table.
  { name: 'device-detail-no-layout', path: record('Device', 'example-app-a01'), ready: '.inventory-connections' },
  // `view=table` is no longer a choice: it falls back to the default page, picture and table.
  { name: 'device-table', path: record('Device', 'example-srv-a01-01', '&view=table&tab=hardware'), ready: '.inventory-connection-table', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'leaf-connections', path: record('Device', 'example-leaf-a01'), ready: '.inventory-connections', element: '.inventory-connections' },
  // Both rack faces: full depth on both (muted far side), reversed leaf,
  // half-depth rear equipment and unknown depth.
  { name: 'rack-depth-faces', path: record('Rack', 'example-rack-a01'), ready: '.inventory-rack-faces', element: '.inventory-elevation' },
  // Ports grouped by chassis face, with derived rack faces.
  { name: 'server-connections-by-face', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '.inventory-connections', element: '.inventory-connections' },
  // A Cable whose ends land on opposite rack faces carries a check note, shown in the port's card.
  { name: 'opposite-face-check', path: record('Device', 'example-app-a01'), ready: '.inventory-port-grid', click: tile('net0') },
  // Detail and list pages for each kind, for page-design review.
  { name: 'cable-detail', path: record('Cable', 'example-brk-swp49'), ready: '.inventory-entity-header' },
  // A one-lane Cable is one line; a duplicate's shared end is red.
  { name: 'cable-detail-dac', path: record('Cable', 'example-dac-a01-01-eth0'), ready: '.inventory-cable-line' },
  { name: 'cable-detail-conflict', path: record('Cable', 'example-dac-a01-01-eth1-dup'), ready: '.inventory-cable-line' },
  { name: 'power-feed-detail', path: record('PowerFeed', 'example-feed-a'), ready: '.inventory-entity-header' },
  { name: 'facility-detail', path: record('Facility', 'example-dc1'), ready: '.inventory-entity-header' },
  { name: 'site-detail', path: record('Site', 'example-site-one'), ready: '.inventory-entity-header' },
  { name: 'device-type-detail', path: record('DeviceType', 'example-server-1u'), ready: '.inventory-entity-header' },
  { name: 'manufacturer-detail', path: record('Manufacturer', 'example-compute'), ready: '.inventory-entity-header' },
  { name: 'site-devices', path: record('Site', 'example-site-one', '&tab=devices'), ready: '[data-tab="devices"] table' },
  { name: 'site-plans', path: record('Site', 'example-site-one', '&tab=plans'), ready: '[data-tab="plans"] table' },
  { name: 'facility-unracked', path: record('Facility', 'example-dc1', '&tab=unracked'), ready: '[data-tab="unracked"] table' },
  { name: 'facility-feeds', path: record('Facility', 'example-dc1', '&tab=feeds'), ready: '[data-tab="feeds"] table' },
  { name: 'facility-cables', path: record('Facility', 'example-dc1', '&tab=cables'), ready: '[data-tab="cables"] table' },
  { name: 'device-type-leaf', path: record('DeviceType', 'example-leaf-48x25-8x100'), ready: '.inventory-drawing' },
  { name: 'device-type-pdu', path: record('DeviceType', 'example-pdu-8'), ready: '.inventory-entity-header' },
  { name: 'manufacturer-devices', path: record('Manufacturer', 'example-compute', '&tab=devices'), ready: '[data-tab="devices"] table' },
  { name: 'claim-detail', path: record('DeviceClaim', 'example-srv-a01-01-install'), ready: '.inventory-entity-header' },
  { name: 'devices-list', path: `${INVENTORY}?kind=Device`, ready: '[data-testid="fleet-plugin-inventory-table"]' },
  // Capacity on the Devices list and the Device page header: in use by a Machine, available, reserved,
  // unhealthy, not capacity but registrable, not registrable (no serial or system UUID), and the filter.
  { name: 'devices-list-not-capacity', path: `${INVENTORY}?kind=Device&capacity=not-capacity`, ready: '[data-testid="fleet-plugin-inventory-table"]', viewports: ['desktop-light', 'phone'] },
  { name: 'device-usage-in-use', path: record('Device', 'example-srv-a01-01'), ready: '[data-testid="fleet-plugin-device-usage"] a', element: '.inventory-record-header', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
  { name: 'device-usage-available', path: record('Device', 'example-srv-a02-03'), ready: '[data-testid="fleet-plugin-device-usage"] a', element: '.inventory-record-header', viewports: ['desktop-light'] },
  { name: 'device-usage-reserved', path: record('Device', 'example-srv-a01-02'), ready: '[data-testid="fleet-plugin-device-usage"] a', element: '.inventory-record-header', viewports: ['desktop-light'] },
  { name: 'device-usage-unhealthy', path: record('Device', 'example-srv-a01-05'), ready: '[data-testid="fleet-plugin-device-usage"] a', element: '.inventory-record-header', viewports: ['desktop-light'] },
  { name: 'device-usage-registrable', path: record('Device', 'example-srv-a02-02'), ready: '[data-testid="fleet-plugin-device-usage"] button', element: '.inventory-record-header', viewports: ['desktop-light', 'phone'] },
  { name: 'device-usage-unregistrable', path: record('Device', 'example-srv-a03-04'), ready: '[data-testid="fleet-plugin-device-usage"] li', element: '.inventory-record-header', viewports: ['desktop-light', 'phone'] },
  { name: 'cables-list', path: `${INVENTORY}?kind=Cable`, ready: '[data-testid="fleet-plugin-inventory-table"]' },
  { name: 'racks-list', path: `${INVENTORY}?kind=Rack`, ready: '[data-testid="fleet-plugin-inventory-table"]' },
  { name: 'denied-peer-connections', path: record('Device', 'example-srv-a01-01', '&fixture=power-feeds-denied&tab=hardware'), ready: '.inventory-connections', element: '.inventory-connections' },
  // Port tiles: the 1U server, the 48+8-port leaf, an open card, and a denied peer's card.
  { name: 'ports-server', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '.inventory-port-grid', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'ports-leaf', path: record('Device', 'example-leaf-a01'), ready: '.inventory-port-grid', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'ports-leaf-card', path: record('Device', 'example-leaf-a01'), ready: '.inventory-port-grid', click: tile('swp49'), viewports: CONNECTION_VIEWPORTS },
  { name: 'ports-server-conflict-card', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '.inventory-port-grid', click: tile('eth1'), viewports: CONNECTION_VIEWPORTS },
  { name: 'ports-denied-peer-card', path: record('Device', 'example-srv-a01-01', '&fixture=power-feeds-denied&tab=hardware'), ready: '.inventory-port-grid', click: tile('psu-2'), viewports: CONNECTION_VIEWPORTS },
  // The same shared faceplate in the rack side panel: the leaf's unlabelled tiles, and an open card.
  { name: 'rack-leaf-faceplate', path: record('Rack', 'example-rack-a01', '&selectedKind=Device&selected=example-leaf-a01'), ready: '.inventory-faceplate .inventory-port-grid', element: '.inventory-faceplate', viewports: CONNECTION_VIEWPORTS },
  { name: 'rack-leaf-card', path: record('Rack', 'example-rack-a01', '&selectedKind=Device&selected=example-leaf-a01'), ready: '.inventory-faceplate .inventory-port-grid', click: `.inventory-faceplate ${tile('swp37')}`, viewports: CONNECTION_VIEWPORTS },
  // Power: the feed's power path with synthetic telemetry (`telemetry=` picks a
  // mock scenario; fixture builds only), and the production-like view with none.
  { name: 'power-feed-normal', path: record('PowerFeed', 'example-feed-a'), ready: '.inventory-power-path' },
  { name: 'power-feed-high-load', path: record('PowerFeed', 'example-feed-a', '&telemetry=high-load'), ready: '.inventory-power-path' },
  { name: 'power-feed-stale', path: record('PowerFeed', 'example-feed-a', '&telemetry=stale'), ready: '.inventory-power-path' },
  { name: 'power-feed-mismatch', path: record('PowerFeed', 'example-feed-a', '&telemetry=mismatch'), ready: '.inventory-power-path' },
  { name: 'power-feed-no-telemetry', path: record('PowerFeed', 'example-feed-a', '&telemetry=none'), ready: '.inventory-power-path' },
  { name: 'power-feed-outlet-card', path: record('PowerFeed', 'example-feed-a'), ready: '.inventory-power-path', click: `.inventory-power-strip[aria-label="PDU a01 (rear left) outlets"] ${tile('outlet-1')}` },
  { name: 'device-psu-card', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '.inventory-port-grid', click: tile('psu-1') },
  // A server whose PSUs both reach Feed A through one PDU: "Single feed (recorded)".
  { name: 'device-single-feed', path: record('Device', 'example-srv-a01-05', '&tab=hardware'), ready: '.inventory-connections' },
  // Faceplates drawn from DeviceType layouts: the 1U server and the 48+8 leaf,
  // an open card on a dense face, the no-layout fallback, mini faceplates in
  // the elevation at each level of detail, and the drawing in the rack panel.
  { name: 'faceplate-server', path: record('Device', 'example-srv-a01-01', '&tab=hardware'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'faceplate-storage', path: record('Device', 'example-sto-a01-03'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: ['desktop-light'] },
  { name: 'faceplate-switch', path: record('Device', 'example-leaf-a01'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'faceplate-switch-card', path: record('Device', 'example-leaf-a01'), ready: '.inventory-drawing', click: `.inventory-drawing ${tile('swp49')}`, viewports: CONNECTION_VIEWPORTS },
  { name: 'faceplate-patch-pdu', path: record('Device', 'example-patch-a01'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: ['desktop-light'] },
  { name: 'faceplate-pdu', path: record('Device', 'example-pdu-a01'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: ['desktop-dark'] },
  { name: 'faceplate-fallback', path: record('Device', 'example-app-a01'), ready: '.inventory-faceplate-fallback', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  // Imported records whose component ids match no template id: drawn by name
  // and type, with the duplicate-name PSUs in the tray.
  { name: 'faceplate-imported', path: record('Device', 'example-imported-sw-01'), ready: '.inventory-drawing', element: '.inventory-connections', viewports: CONNECTION_VIEWPORTS },
  { name: 'faceplate-imported-phone', path: record('Device', 'example-imported-sw-01'), ready: '.inventory-drawing', viewports: ['phone'] },
  { name: 'rack-panel-faceplate', path: record('Rack', 'example-rack-a01', '&selectedKind=Device&selected=example-srv-a01-01'), ready: '.inventory-faceplate .inventory-drawing', viewports: ['desktop-light', 'desktop-dark', 'phone'] },
];

/** The `telemetry=` values pages may use: the mock scenarios and `none`. */
export const TELEMETRY_SCENARIOS = ['normal', 'high-load', 'stale', 'missing', 'mismatch', 'none'];
