// The Device page for a Device that is not a server: the Server page's header
// and cards, chosen by the Device's function. A switch gets Ports and cabling,
// a PDU Outlets and feeds, a patch panel Identity and Location only, and every
// one History and Records collapsed at the bottom, with no tabs.
import { fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { DEVICE_PAGE, HEALTH_WORDS, SERVER_PAGE } from '../../../shared/wording';
import { PhysicalInventory } from './physical-inventory';
import { deviceCardsDetail, deviceHealth } from './device-page';
import type { DetailView } from './inventory-record-detail';
import { FIXTURE_NAMES, fixtureInventory } from '../lib/inventory-fixtures';
import { OPERATIONS_QUERY_KEY, type OperationRecord } from '../lib/operations';
import { fixtureOperations } from '../lib/operation-fixtures';
import type { RawDevice } from '../inventory';

const BASE = '/plugins/metal/inventory';
const W = DEVICE_PAGE;
const C = SERVER_PAGE.cards;

function show(name: string, operations: OperationRecord[] = [], inventory = fixtureInventory()) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(OPERATIONS_QUERY_KEY, { records: operations, unreadable: [] });
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Not found' }, { status: 404 })));
  return render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}?kind=Device&record=${name}&namespace=default`]}><PhysicalInventory inventory={inventory} /></MemoryRouter></QueryClientProvider>);
}

afterEach(() => { vi.unstubAllGlobals(); });

const cards = () => [...screen.getByTestId('fleet-plugin-device-cards').querySelectorAll('[role="region"][aria-labelledby]')]
  .filter(region => !region.parentElement?.closest('[role="region"][aria-labelledby]'))
  .map(region => document.getElementById(region.getAttribute('aria-labelledby')!)?.textContent?.replace(/\d+$/, ''));

describe('Device page: header', () => {
  it("names a switch's kind and health, its model and location, with no action buttons", () => {
    show(FIXTURE_NAMES.leaf);
    const header = screen.getByTestId('fleet-plugin-device-header');
    expect(within(header).getByRole('heading', { level: 1 })).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-device-badges')).toHaveTextContent(new RegExp(`^Network${HEALTH_WORDS.unknown.staff}$`));
    expect(header.querySelector('.fleet-site-facts')).toHaveTextContent(/Rack A01/);
    expect(within(header).queryAllByRole('button')).toHaveLength(0);
    expect(screen.queryByRole('tablist')).toBeNull();
  });

  it('marks a power state read over two hours ago as stale, with its age', () => {
    const inventory = fixtureInventory();
    const leaf = inventory.slots.flatMap(slot => slot.devices).find(device => device.metadata.name === FIXTURE_NAMES.leaf)!;
    leaf.status = { ...leaf.status, discovery: { inventory: { observedAt: new Date(Date.now() - 3 * 3_600_000).toISOString(), endpoint: 'https://192.0.2.1', systems: [{ id: 'System.1', uuid: leaf.spec.identity.systemUUID, serialNumber: leaf.spec.identity.serial, powerState: 'On' }] } } };
    show(FIXTURE_NAMES.leaf, [], inventory);
    expect(screen.getByTestId('fleet-plugin-device-header').querySelector('.fleet-site-facts')).toHaveTextContent(/On · Stale.* · 3 h ago$/);
  });

  it('reads health from the BMC discovery conditions, and Unknown without them', () => {
    const device = (statuses: string[]) => ({ status: { conditions: ['Reachable', 'Authenticated', 'IdentityMatched'].map((type, index) => ({ type, status: statuses[index] })) } }) as unknown as RawDevice;
    expect(deviceHealth({ status: {} } as RawDevice)).toBe('Unknown');
    expect(deviceHealth(device(['True', 'True', 'True']))).toBe('OK');
    expect(deviceHealth(device(['True', 'False', 'True']))).toBe('NeedsAction');
    expect(deviceHealth(device(['True', 'Unknown', 'True']))).toBe('Unknown');
  });
});

describe('Device page: cards by function', () => {
  it('gives a switch Identity, Location and Ports and cabling, then History and Records collapsed', () => {
    show(FIXTURE_NAMES.leaf);
    expect(cards()).toEqual([C.identity.title, C.place.title, W.ports.title, C.history.title, C.records.title]);
    const ports = screen.getByTestId('fleet-plugin-device-ports');
    expect(within(ports).getByRole('table', { name: 'Components and Cables' })).toBeInTheDocument();
    for (const id of ['history-card', 'records']) expect(within(screen.getByTestId(`fleet-plugin-device-${id}`)).getByRole('button')).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(within(screen.getByTestId('fleet-plugin-device-records')).getByRole('button'));
    expect(screen.getByTestId('fleet-plugin-device-records')).toHaveTextContent(FIXTURE_NAMES.leaf);
  });

  it("lists a switch's operations on the Operations page, from the History card, not a card of their own", () => {
    const [operation] = fixtureOperations();
    show(FIXTURE_NAMES.leaf, [{ ...operation, device: FIXTURE_NAMES.leaf }]);
    expect(screen.queryByTestId('fleet-plugin-device-operations')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: C.history.title }));
    expect(within(screen.getByTestId('fleet-plugin-device-history-card')).getByRole('link', { name: C.history.allOperations })).toHaveAttribute('href', expect.stringContaining(`/operations?op_server=${FIXTURE_NAMES.leaf}`));
  });

  it("gives a PDU its outlets and what each one powers, inlets first", () => {
    show(FIXTURE_NAMES.pdu);
    expect(cards()).toEqual([C.identity.title, C.place.title, W.outlets.title, C.history.title, C.records.title]);
    const table = within(screen.getByTestId('fleet-plugin-device-outlets')).getByRole('table', { name: W.outlets.title });
    const rows = within(table).getAllByRole('row').slice(1).map(row => within(row).getAllByRole('cell').map(cell => cell.textContent));
    expect(rows[0][1]).toBe('Power inlet');
    expect(rows.some(([, type, peer]) => type === 'Power outlet' && / › /.test(peer ?? ''))).toBe(true);
    expect(within(table).getAllByRole('link').length).toBeGreaterThan(0);
  });

  it('gives a patch panel Identity and Location only', () => {
    show(FIXTURE_NAMES.patchPanel);
    expect(cards()).toEqual([C.identity.title, C.place.title, C.history.title, C.records.title]);
    expect(screen.getByTestId('fleet-plugin-device-badges')).toHaveTextContent(/^Passive/);
  });

  it('says Not recorded for a missing value instead of hiding the row', () => {
    const inventory = fixtureInventory();
    delete inventory.slots.flatMap(slot => slot.devices).find(item => item.metadata.name === FIXTURE_NAMES.patchPanel)!.spec.assetTag;
    show(FIXTURE_NAMES.patchPanel, [], inventory);
    const identity = within(screen.getByTestId('fleet-plugin-device-identity'));
    expect(identity.getByText(C.identity.assetTag, { selector: 'dt' }).nextElementSibling).toHaveTextContent(C.notRecorded);
  });
});

describe('Device page: issue Review links', () => {
  it('links a location issue to the Location card and drops links to tabs that are gone', () => {
    const view: DetailView = { summary: undefined, issues: [{ id: 'claim', text: 'a', tab: 'location' }, { id: 'nic', text: 'b', tab: 'hardware' }, { id: 'none', text: 'c' }], primary: null, tabs: [] };
    const detail = deviceCardsDetail({} as never, {} as never, view);
    expect(detail.issues.map(issue => [issue.tab, issue.href])).toEqual([[undefined, '#fleet-device-location'], [undefined, undefined], [undefined, undefined]]);
    expect(detail.tabs).toEqual([]);
  });
});
