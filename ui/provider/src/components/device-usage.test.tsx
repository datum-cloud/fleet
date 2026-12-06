import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PhysicalInventory } from './physical-inventory';
import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { FIXTURE_INVENTORY_CAPACITIES, FIXTURE_INVENTORY_OFFERING } from '../lib/fixtures';
import { FIXTURE_ALLOCATIONS } from '../lib/machine-fixtures';
import { FIXTURE_NAMES, fixtureInventory, inventoryFixture } from '../lib/inventory-fixtures';
import { toInventory } from '../inventory';
import { toMachineCapacity, toMachineOffering } from '../types';
import { chooseValue, openFilters } from '../test/field-select';
import { isCapacityRead } from '../test/power-reads';

const BASE = '/plugins/metal/inventory';
const record = (name: string) => `?kind=Device&record=${name}&namespace=default`;

function Url() {
  const location = useLocation();
  return <output data-testid="url">{location.search}</output>;
}

/** The page with capacity already read (seeded), or with every capacity read answering `status`. */
function show(query: string, status?: number, inventory = fixtureInventory()) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  if (status === undefined) {
    client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity));
    client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], FIXTURE_ALLOCATIONS);
    client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
  }
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (status !== undefined && isCapacityRead(url)) return Response.json({ error: 'DO NOT DISPLAY internal detail' }, { status });
    return Response.json({ error: 'Not found' }, { status: 404 });
  }));
  return render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}${query}`]}><Url /><PhysicalInventory inventory={inventory} /></MemoryRouter></QueryClientProvider>);
}

const strip = () => screen.getByTestId('fleet-plugin-device-usage');
const fact = (label: string) => within(strip()).getByText(label, { selector: 'dt' }).nextElementSibling as HTMLElement;
const url = () => new URLSearchParams(screen.getByTestId('url').textContent ?? '');

beforeEach(() => vi.stubGlobal('confirm', vi.fn(() => true)));
afterEach(() => { vi.unstubAllGlobals(); });

describe('Device page: capacity strip', () => {
  it('shows a server in use in the Capacity tab\'s words: state, pool, Machine and the offering that sells its pool', () => {
    show(record(FIXTURE_NAMES.inUseServer));
    expect(strip()).toHaveAttribute('aria-label', 'Capacity');
    expect(fact('Capacity')).toHaveTextContent(/^In use/);
    expect(fact('Capacity').querySelector('[data-state]')).toHaveAttribute('data-state', 'in-use');
    // In use, with a warning mark and the cause read from this Device, as its header reads it: here the Device is current.
    expect(fact('Capacity').querySelector('[data-state]')!.getAttribute('aria-label')).toBe("In use: Used by web-01 in example-project-alpha; the Device's hardware read is current (2 min ago), but Fleet's capacity check still reports it old.");
    expect(within(fact('Capacity')).getByTestId('fleet-plugin-capacity-state-warning')).toBeInTheDocument();
    expect(within(fact('Pool')).getByRole('link', { name: 'example-dc1-metal' })).toHaveAttribute('href', '/plugins/metal?pool=example-dc1-metal');
    expect(within(fact('Machine')).getByRole('link', { name: 'web-01' })).toHaveAttribute('href', '/plugins/metal/machines?project=example-project-alpha&namespace=default&machine=web-01');
    expect(fact('Machine')).toHaveTextContent('web-01 · example-project-alpha');
    expect(fact('Offerings')).toHaveTextContent('Example DC1 metal');
    expect(within(strip()).queryByText('Reserved for')).toBeNull();
  });

  it('shows the Location as a fact, changed in place from the same dialog as Set Location', async () => {
    show(record(FIXTURE_NAMES.availableServer));
    expect(fact('Location')).toHaveTextContent(/^example-location/);
    fireEvent.click(within(fact('Location')).getByRole('button', { name: 'Change Location' }));
    expect(await screen.findByRole('dialog')).toHaveTextContent(/Change Location of/);
  });

  it('shows a server without a Location as None, with the reason and Set', () => {
    const unplaced = FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity).map((capacity) => ({ ...capacity, location: undefined }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], unplaced);
    client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], FIXTURE_ALLOCATIONS);
    client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Not found' }, { status: 404 })));
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}${record(FIXTURE_NAMES.availableServer)}`]}><PhysicalInventory inventory={fixtureInventory()} /></MemoryRouter></QueryClientProvider>);
    expect(fact('Capacity')).toHaveTextContent(/^No Location/);
    expect(fact('Location')).toHaveTextContent(/^None/);
    expect(within(fact('Location')).getByRole('button', { name: /No Location: no Machine can be given this server/ })).toBeInTheDocument();
    expect(within(fact('Location')).getByRole('button', { name: 'Set Location' })).toBeInTheDocument();
  });

  it('shows who a reserved server is for, linking to the project', () => {
    show(record(FIXTURE_NAMES.reservedServer));
    expect(fact('Capacity')).toHaveTextContent(/^Reserved/);
    expect(within(fact('Reserved for')).getByRole('link', { name: 'example-project-bravo' })).toHaveAttribute('href', '/plugins/metal/machines?project=example-project-bravo');
    expect(within(strip()).queryByText('Machine')).toBeNull();
  });

  it.each([[FIXTURE_NAMES.availableServer, 'Available'], [FIXTURE_NAMES.unhealthyServer, 'Unhealthy']])('shows %s as %s', (name, label) => {
    show(record(name));
    expect(fact('Capacity')).toHaveTextContent(new RegExp(`^${label}`));
  });

  it('offers registration, preselected, for a server that is not capacity and can be registered', async () => {
    show(record(FIXTURE_NAMES.registrableServer));
    expect(fact('Capacity')).toHaveTextContent(/^Not capacity/);
    expect(await within(strip()).findByRole('button', { name: 'Register server' })).toBeInTheDocument();
    expect(within(strip()).queryByRole('list', { name: 'To register' })).toBeNull();
  });

  it('lists what is missing as things to do, each opening the form check, and no Register button', async () => {
    show(record(FIXTURE_NAMES.unidentifiedServer));
    expect(fact('Capacity')).toHaveTextContent(/^Not capacity/);
    const steps = within(strip()).getByRole('list', { name: 'To register' });
    expect(within(steps).getAllByRole('listitem').map(item => item.textContent)).toEqual(['Record the serial number', 'Record the system UUID']);
    const first = within(steps).getByRole('button', { name: /^Record the serial number: / });
    expect(first).not.toHaveAttribute('title');
    fireEvent.click(first);
    expect(await screen.findByText('Both serial and system UUID are required; partial identity is ambiguous')).toBeInTheDocument();
    expect(within(strip()).queryByRole('button', { name: 'Register server' })).toBeNull();
  });

  it.each([FIXTURE_NAMES.leaf, FIXTURE_NAMES.pdu, FIXTURE_NAMES.patchPanel])('shows nothing for %s, which is not a server', name => {
    show(record(name));
    expect(screen.queryByTestId('fleet-plugin-device-usage')).toBeNull();
  });

  it('keeps the page when capacity is denied: "Unreadable" with the reason as the tooltip, never the server message', async () => {
    show(record(FIXTURE_NAMES.inUseServer), 403);
    await waitFor(() => expect(fact('Capacity')).toHaveTextContent(/^Unreadable/));
    expect(within(fact('Capacity')).getByRole('button', { name: 'Why: Permission denied (403)' })).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Compute a01-01' })).toBeInTheDocument();
    expect(screen.queryByText(/DO NOT DISPLAY/)).toBeNull();
  });
});

describe('Devices list: capacity column and filter', () => {
  const table = () => screen.getByRole('table', { name: 'Devices' });
  const row = (name: string) => within(table()).getByRole('link', { name }).closest('tr')!;
  const cell = (name: string, head: string) => {
    const heads = within(table()).getAllByRole('columnheader').map(item => item.textContent);
    return row(name).children[heads.indexOf(head)] as HTMLElement;
  };

  it('shows a badge for servers and nothing for other Devices', () => {
    show('?kind=Device');
    expect(within(table()).getAllByRole('columnheader').map(item => item.textContent)).toEqual(['Name', 'Rack', 'U', 'Face', 'Model', 'Capacity', 'Serial', 'Asset tag', 'Power feed']);
    expect(cell('Compute a01-01', 'Capacity')).toHaveTextContent(/^In use/);
    expect(cell('Compute a01-05', 'Capacity')).toHaveTextContent(/^Unhealthy/);
    expect(cell('Compute a02-02', 'Capacity')).toHaveTextContent(/^Not capacity/);
    expect(cell('Leaf a01', 'Capacity')).toHaveTextContent('');
  });

  it('filters to servers that are not capacity, and to one capacity state', () => {
    show('?kind=Device');
    openFilters();
    chooseValue(screen.getByRole('combobox', { name: 'Filter by capacity' }), 'not-capacity');
    expect(url().get('capacity')).toBe('not-capacity');
    const names = () => within(table()).getAllByRole('row').slice(1).map(item => item.querySelector('a')?.textContent);
    expect(names()).toEqual(expect.arrayContaining(['Compute a02-02', 'Compute a03-04']));
    expect(names()).not.toContain('Compute a01-01');
    expect(names()).not.toContain('Leaf a01');
    chooseValue(screen.getByRole('combobox', { name: 'Filter by capacity' }), 'unhealthy');
    expect(names()).toEqual(['Compute a01-05']);
    expect(screen.getByRole('button', { name: 'Filter, 1 active' })).toBeInTheDocument();
  });

  it('labels the feed column Power feed and shows an unknown feed as a muted dash with its reason', () => {
    show('?kind=Device');
    const unknown = cell('Compute a02-02', 'Power feed');
    expect(unknown).toHaveTextContent(/^—/);
    expect(unknown.querySelector('[title]')).toHaveAttribute('title', 'Feed unknown\nPSU 1: No cable recorded\nPSU 2: No cable recorded');
    expect(unknown).not.toHaveTextContent('?');
    expect(row('Compute a02-02')).not.toHaveAttribute('data-attention');
  });

  it('disables the capacity filter and shows muted dashes when capacity is unreadable', async () => {
    show('?kind=Device', 403);
    await waitFor(() => expect(cell('Compute a01-01', 'Capacity')).toHaveTextContent(/^—/));
    expect(cell('Compute a01-01', 'Capacity').querySelector('[title]')).toHaveAttribute('title', 'Capacity unreadable · Permission denied (403)');
    openFilters();
    expect(screen.getByRole('combobox', { name: 'Filter by capacity' })).toBeDisabled();
    expect(screen.getByTestId('inventory-capacity-filter-blocked')).toHaveTextContent('Capacity unreadable: Permission denied (403). Not filtering by it.');
  });

  it('hides no row by a capacity filter it cannot apply', async () => {
    show('?kind=Device&capacity=unhealthy', 403);
    await waitFor(() => expect(cell('Compute a01-01', 'Capacity')).toHaveTextContent(/^—/));
    expect(within(table()).getByRole('link', { name: 'Compute a02-02' })).toBeInTheDocument();
    expect(within(table()).getByRole('link', { name: 'Leaf a01' })).toBeInTheDocument();
  });

  it('links a capacity state\'s next step to the Device\'s Hardware & management tab, from the list and from the Device page', async () => {
    const { unmount } = show('?kind=Device');
    fireEvent.click(within(cell('Compute a01-05', 'Capacity')).getByRole('button', { name: /^Unhealthy: / }));
    const fromList = within(await screen.findByTestId('inventory-capacity-state-popover')).getByRole('link', { name: 'Approve the BMC key' });
    const listed = new URL(fromList.getAttribute('href')!, 'https://inventory.test').searchParams;
    expect([listed.get('record'), listed.get('tab')]).toEqual([FIXTURE_NAMES.unhealthyServer, 'hardware']);
    unmount();
    show(record(FIXTURE_NAMES.unhealthyServer));
    fireEvent.click(within(fact('Capacity')).getByRole('button', { name: /^Unhealthy: / }));
    const fromPage = within(await screen.findByTestId('fleet-plugin-capacity-state-popover')).getByRole('link', { name: 'Approve the BMC key' });
    const page = new URL(fromPage.getAttribute('href')!, 'https://inventory.test').searchParams;
    expect([page.get('record'), page.get('tab')]).toEqual([FIXTURE_NAMES.unhealthyServer, 'hardware']);
  });

  it('opens a server\'s capacity state from the list without opening the row', async () => {
    show('?kind=Device');
    fireEvent.click(within(cell('Compute a02-02', 'Capacity')).getByRole('button', { name: /^Not capacity: Not registered as capacity, so it cannot be sold\./ }));
    expect(await screen.findByTestId('inventory-capacity-state-popover')).toHaveTextContent('Not registered as capacity, so it cannot be sold.');
    expect(url().get('record')).toBeNull();
  });

  it('drops the colour edge for a reason every listed row shares, and keeps it for a reason of its own', () => {
    // No Device reports its placement: every row is located by its installation plan.
    const planned = inventoryFixture.devices.filter(item => item.spec.claimRef.name === `${item.metadata.name}-install` && item.spec.reportedPlacement?.position !== undefined)
      .map(item => ({ ...item, spec: { ...item.spec, reportedPlacement: undefined } }));
    show('?kind=Device', undefined, toInventory(inventoryFixture.claims, planned, inventoryFixture.physical));
    const shared = 'Planned location from the installation plan; no placement reported';
    expect(row('Compute a02-02')).toHaveAttribute('title', shared);
    expect(row('Compute a02-02')).not.toHaveAttribute('data-attention');
    // Any row still edged has a reason of its own besides the shared one.
    for (const item of within(table()).getAllByRole('row').filter(element => element.hasAttribute('data-attention'))) expect(item.getAttribute('title')).not.toBe(shared);
  });

  it('takes the shared reason from every listed Device, so a search does not colour a row', () => {
    const planned = inventoryFixture.devices.filter(item => item.spec.claimRef.name === `${item.metadata.name}-install` && item.spec.reportedPlacement?.position !== undefined)
      .map(item => ({ ...item, spec: { ...item.spec, reportedPlacement: undefined } }));
    show('?kind=Device&q=a02-02', undefined, toInventory(inventoryFixture.claims, planned, inventoryFixture.physical));
    expect(row('Compute a02-02')).not.toHaveAttribute('data-attention');
  });

  it('keeps the colour edge when the reason is a single row\'s own', () => {
    show('?kind=Device&q=unplaced');
    expect(row('Compute unplaced-01')).toHaveAttribute('data-attention', 'unavailable');
  });

  it('opens a record from the filtered list and keeps the filter for the way back', () => {
    show('?kind=Device&capacity=not-capacity');
    fireEvent.click(within(table()).getByRole('link', { name: 'Compute a02-02' }));
    expect(url().get('record')).toBe('example-srv-a02-02');
    expect(url().get('capacity')).toBe('not-capacity');
  });
});
