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
import { SERVER_STATUS_QUERY_KEY } from '../lib/server-status';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import { summary } from '../test/server-status';
import { INSTALL_SETTINGS_WORDS as I, SALE_WORDS } from '../../../shared/wording';

const BASE = '/plugins/metal/inventory';
const record = (name: string) => `?kind=Device&record=${name}&namespace=default`;

function Url() {
  const location = useLocation();
  return <output data-testid="url">{location.search}</output>;
}

/** The page with capacity already read (seeded), or with every capacity read answering `status`. */
function show(query: string, status?: number, inventory = fixtureInventory(), capacities = FIXTURE_INVENTORY_CAPACITIES) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  if (status === undefined) {
    client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], capacities.map(toMachineCapacity));
    client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], FIXTURE_ALLOCATIONS);
    client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
    client.setQueryData(SERVER_STATUS_QUERY_KEY, fixtureServerStatuses());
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

describe('Server page: Hardware card', () => {
  const capacity = FIXTURE_INVENTORY_CAPACITIES[0];
  const route = record(capacity.spec.deviceRef!.name);
  const card = () => screen.getByTestId('fleet-plugin-server-hardware');
  const fact = (label: string) => within(card()).getByText(label, { selector: 'dt' }).nextElementSibling as HTMLElement;

  it('states the sale record\'s hardware as plain rows, with each drive the BMC reports and no kind, source or field path', () => {
    const inventory = structuredClone(fixtureInventory());
    const device = inventory.slots.flatMap(slot => slot.devices).find(item => item.metadata.name === capacity.spec.deviceRef!.name)!;
    device.spec.unmappedMACAddresses = ['00:00:5e:00:53:fe'];
    const observation = device.status!.discovery!.inventory!;
    observation.systems![0].storage = { drives: [{ id: 'bay-1', model: 'Example drive', protocol: 'SAS', mediaType: 'SSD', capacityBytes: 1_920_000_000_000, firmware: 'EX-1', serialNumber: 'EX-SERIAL', encryptionStatus: 'Encrypted', inVolume: true }] };
    show(route, undefined, inventory, [{ ...capacity, status: { hardware: {
      cpu: { model: 'Example CPU', sockets: 2, cores: 24, threads: 48, architecture: 'amd64' }, memory: { capacity: '128Gi' }, firmware: { bootMode: 'UEFI' },
      gpus: [{ name: 'gpu-1', vendor: 'Example', model: 'G1', memory: '8Gi' }], disks: [{ name: 'logical-a', capacity: '1Ti', media: 'SSD', interface: 'NVMe' }, { name: 'logical-b' }], interfaces: [{ name: 'net-1', speed: '1Gbps', type: 'Ethernet' }],
    } } }]);
    expect(fact('CPU')).toHaveTextContent('Example CPU · amd64');
    expect(fact('Cores')).toHaveTextContent('24 cores · 48 threads · 2 sockets');
    expect(fact('Memory')).toHaveTextContent('128 GiB');
    expect(fact('Disks')).toHaveTextContent('1 TiB SSD NVMe, logical-b');
    expect(fact('NICs')).toHaveTextContent('1Gbps Ethernet');
    expect(fact('GPUs')).toHaveTextContent('Example G1 8 GiB');
    expect(fact('Boot mode')).toHaveTextContent('UEFI');
    expect(card()).not.toHaveTextContent(/MachineCapacity|status\.hardware|Source|Not reported/);
    const drives = within(within(card()).getByRole('table', { name: 'Drives' })).getAllByRole('row').slice(1);
    expect(drives.map(row => row.textContent)).toEqual(['Example drive1.92 TBSASSSDEX-SERIAL']);
    expect(within(screen.getByTestId('fleet-plugin-server-discovery')).getByText('Recorded MAC addresses without an interface').nextElementSibling).toHaveTextContent('00:00:5e:00:53:fe');
  });

  it('lists what is not reported as one muted line, and no drives from an observation of another endpoint', () => {
    const inventory = structuredClone(fixtureInventory());
    const device = inventory.slots.flatMap(slot => slot.devices).find(item => item.metadata.name === capacity.spec.deviceRef!.name)!;
    const observation = device.status!.discovery!.inventory!;
    observation.endpoint = 'https://previous.example.test';
    observation.systems![0].storage = { drives: [{ id: 'bay-previous' }] };
    show(route, undefined, inventory, [{ ...capacity, status: {} }]);
    expect(within(card()).getByTestId('fleet-plugin-server-missing')).toHaveTextContent(/^Not reported: CPU, Cores, Memory, Disks, NICs, GPUs, Boot mode$/);
    expect(card()).not.toHaveTextContent('bay-previous');
  });

  it.each([
    ['multiple', [capacity, { ...capacity, metadata: { ...capacity.metadata, name: 'another-record' } }]],
    ['missing UID', [{ ...capacity, metadata: { ...capacity.metadata, annotations: {} } }]],
    ['replaced device', [{ ...capacity, metadata: { ...capacity.metadata, annotations: { 'fleet.datumapis.com/registration-device-uid': 'former' } } }]],
    ['other namespace', [{ ...capacity, metadata: { ...capacity.metadata, namespace: 'other' } }]],
  ] as const)('does not attribute a sale record\'s hardware for %s, and keeps what the BMC observed', (_, capacities) => {
    show(route, undefined, fixtureInventory(), capacities.map(item => ({ ...item, status: { hardware: { memory: { capacity: '999Gi' } } } })));
    expect(card()).not.toHaveTextContent('999 GiB');
    expect(fact('Memory')).toHaveTextContent('512 GiB');
  });

  it('keeps the Device observation when capacity reads are denied', () => {
    show(route, 403);
    expect(fact('Memory')).toHaveTextContent('512 GiB');
    expect(screen.getByRole('table', { name: 'Host NICs' })).toBeVisible();
  });
});

describe('Device page: capacity strip', () => {
  it('shows a server in use in the Servers page\'s words: state, pool, Machine and the offering that sells its pool', () => {
    show(record(FIXTURE_NAMES.inUseServer));
    expect(strip()).toHaveAttribute('aria-label', 'Sale');
    expect(fact('Sale')).toHaveTextContent(/^In use · Needs action/);
    expect(fact('Sale').querySelector('[data-stage]')).toHaveAttribute('data-stage', 'InUse');
    // Fleet's summary as written: in use, needing action, with the cause the projector read from this Device.
    expect(fact('Sale').querySelector('[data-stage]')!.getAttribute('aria-label')).toBe('In use · Needs action: Used by web-01 in example-project-alpha; discovery has not matched the hardware to this version of the record. Next: Retry discovery');
    expect(within(fact('Pool')).getByRole('link', { name: 'example-dc1-metal' })).toHaveAttribute('href', '/plugins/metal/servers?pool=example-dc1-metal');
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

  it('says whether a customer can install an operating system, and opens Install settings', async () => {
    const [set] = FIXTURE_INVENTORY_CAPACITIES;
    const target = set.spec.httpsInstall!;
    const installs = () => screen.getByTestId('fleet-plugin-device-installs');
    const only = (httpsInstall?: typeof target) => [{ ...set, spec: { ...set.spec, httpsInstall } }];
    const first = show(record(FIXTURE_NAMES.server));
    expect(fact(I.row)).toHaveTextContent(I.setUp);
    expect(installs()).toHaveAttribute('data-state', 'set');
    first.unmount();
    const second = show(record(FIXTURE_NAMES.server), undefined, undefined, only({ ...target, targetDiskSerial: 'SYNTH-OLD' }));
    expect(installs()).toHaveAttribute('data-state', 'unusable');
    second.unmount();
    vi.stubGlobal('fetch', vi.fn());
    show(record(FIXTURE_NAMES.server), undefined, undefined, only());
    expect(installs()).toHaveAttribute('data-state', 'empty');
    // The permission check fails here, so the action stays off with the reason.
    const action = screen.getByTestId('fleet-plugin-device-install-edit');
    await waitFor(() => expect(action).toHaveAttribute('title', SALE_WORDS.permissionUnknown));
    expect(action).toBeDisabled();
  });

  it('shows a server without a Location as None, with the reason and Set', () => {
    const unplaced = FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity).map((capacity) => ({ ...capacity, location: undefined }));
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], unplaced);
    client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], FIXTURE_ALLOCATIONS);
    client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
    client.setQueryData(SERVER_STATUS_QUERY_KEY, [summary({ name: `device-synthetic-${FIXTURE_NAMES.availableServer}`, device: FIXTURE_NAMES.availableServer }, { stage: 'Qualified', health: 'NeedsAction', summary: 'It has no Location, so no Machine can be given it.', next: 'Set its Location' })]);
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Not found' }, { status: 404 })));
    render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}${record(FIXTURE_NAMES.availableServer)}`]}><PhysicalInventory inventory={fixtureInventory()} /></MemoryRouter></QueryClientProvider>);
    expect(fact('Sale')).toHaveTextContent(/^Qualified · Needs action/);
    expect(fact('Location')).toHaveTextContent(/^None/);
    expect(within(fact('Location')).getByRole('button', { name: /No location: no Machine can be given this server/ })).toBeInTheDocument();
    expect(within(fact('Location')).getByRole('button', { name: 'Set Location' })).toBeInTheDocument();
  });

  it('shows who a reserved server is for, linking to the project', () => {
    show(record(FIXTURE_NAMES.reservedServer));
    expect(fact('Sale')).toHaveTextContent(/^Offered/);
    expect(fact('Sale').querySelector('[data-stage]')!.getAttribute('aria-label')).toBe('Offered: Only example-project-bravo can use this server.');
    expect(within(fact('Reserved for')).getByRole('link', { name: 'example-project-bravo' })).toHaveAttribute('href', '/plugins/metal/machines?project=example-project-bravo');
    expect(within(strip()).queryByText('Machine')).toBeNull();
  });

  it.each([[FIXTURE_NAMES.availableServer, 'Offered'], [FIXTURE_NAMES.unhealthyServer, 'Qualified · Needs action']])('shows %s as %s', (name, label) => {
    show(record(name));
    expect(fact('Sale')).toHaveTextContent(new RegExp(`^${label}`));
  });

  it('offers registration, preselected, for a server that is not capacity and can be registered', async () => {
    show(record(FIXTURE_NAMES.registrableServer));
    expect(fact('Sale')).toHaveTextContent(/^No sale record/);
    expect(await within(strip()).findByRole('button', { name: 'Register server' })).toBeInTheDocument();
    expect(within(strip()).queryByRole('list', { name: 'To register' })).toBeNull();
  });

  it('lists what is missing as things to do, each opening the form check, and no Register button', async () => {
    show(record(FIXTURE_NAMES.unidentifiedServer));
    expect(fact('Sale')).toHaveTextContent(/^No sale record/);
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
    await waitFor(() => expect(fact('Sale')).toHaveTextContent(/^Unreadable/));
    expect(within(fact('Sale')).getByRole('button', { name: 'Why: Permission denied (403)' })).toBeInTheDocument();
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
    expect(within(table()).getAllByRole('columnheader').map(item => item.textContent)).toEqual(['Name', 'Rack', 'U', 'Face', 'Model', 'Sale', 'Serial', 'Asset tag', 'Power feed']);
    expect(cell('Compute a01-01', 'Sale')).toHaveTextContent(/^In use · Needs action/);
    expect(cell('Compute a01-05', 'Sale')).toHaveTextContent(/^Qualified · Needs action/);
    expect(cell('Compute a02-02', 'Sale')).toHaveTextContent(/^No sale record/);
    expect(cell('Leaf a01', 'Sale')).toHaveTextContent('');
  });

  it('filters to servers that are not capacity, to servers needing action, and to one stage', () => {
    show('?kind=Device');
    openFilters();
    chooseValue(screen.getByRole('combobox', { name: 'Filter by sale state' }), 'not-capacity');
    expect(url().get('capacity')).toBe('not-capacity');
    const names = () => within(table()).getAllByRole('row').slice(1).map(item => item.querySelector('a')?.textContent);
    expect(names()).toEqual(expect.arrayContaining(['Compute a02-02', 'Compute a03-04']));
    expect(names()).not.toContain('Compute a01-01');
    expect(names()).not.toContain('Leaf a01');
    chooseValue(screen.getByRole('combobox', { name: 'Filter by sale state' }), 'needs-action');
    expect(names()).toEqual(['Compute a01-05', 'Compute a01-01']);
    chooseValue(screen.getByRole('combobox', { name: 'Filter by sale state' }), 'Qualified');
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
    await waitFor(() => expect(cell('Compute a01-01', 'Sale')).toHaveTextContent(/^—/));
    expect(cell('Compute a01-01', 'Sale').querySelector('[title]')).toHaveAttribute('title', 'Sale state unreadable · Permission denied (403)');
    openFilters();
    expect(screen.getByRole('combobox', { name: 'Filter by sale state' })).toBeDisabled();
    expect(screen.getByTestId('inventory-capacity-filter-blocked')).toHaveTextContent('Sale state unreadable: Permission denied (403). Not filtering by it.');
  });

  it('hides no row by a capacity filter it cannot apply', async () => {
    show('?kind=Device&capacity=unhealthy', 403);
    await waitFor(() => expect(cell('Compute a01-01', 'Sale')).toHaveTextContent(/^—/));
    expect(within(table()).getByRole('link', { name: 'Compute a02-02' })).toBeInTheDocument();
    expect(within(table()).getByRole('link', { name: 'Leaf a01' })).toBeInTheDocument();
  });

  it('links a capacity state\'s next step to the Device\'s Hardware & management tab, from the list and from the Device page', async () => {
    const { unmount } = show('?kind=Device');
    fireEvent.click(within(cell('Compute a01-05', 'Sale')).getByRole('button', { name: /^Qualified · Needs action: / }));
    const fromList = within(await screen.findByTestId('inventory-capacity-state-popover')).getByRole('link', { name: 'Approve the BMC key' });
    const listed = new URL(fromList.getAttribute('href')!, 'https://inventory.test').searchParams;
    expect([listed.get('record'), listed.get('tab')]).toEqual([FIXTURE_NAMES.unhealthyServer, 'hardware']);
    unmount();
    show(record(FIXTURE_NAMES.unhealthyServer));
    fireEvent.click(within(fact('Sale')).getByRole('button', { name: /^Qualified · Needs action: / }));
    const fromPage = within(await screen.findByTestId('fleet-plugin-capacity-state-popover')).getByRole('link', { name: 'Approve the BMC key' });
    const page = new URL(fromPage.getAttribute('href')!, 'https://inventory.test').searchParams;
    expect([page.get('record'), page.get('tab')]).toEqual([FIXTURE_NAMES.unhealthyServer, 'hardware']);
  });

  it('links each server\'s Sale cell to its one row on Servers, and nothing else\'s', async () => {
    show('?kind=Device');
    const link = await within(cell('Compute a02-02', 'Sale')).findByRole('link', { name: 'Open on Servers' });
    const target = new URL(link.getAttribute('href')!, 'https://inventory.test');
    expect(target.pathname).toBe('/plugins/metal/servers');
    expect(target.searchParams.get('server')).toBe(`device:default/${inventoryFixture.devices.find(item => item.spec.displayName === 'Compute a02-02')?.metadata.name}`);
    expect(within(cell('Compute a01-05', 'Sale')).getByRole('link', { name: 'Open on Servers' })).toBeInTheDocument();
    expect(within(row('Leaf a01')).queryByRole('link', { name: 'Open on Servers' })).toBeNull();
  });

  it('opens a server\'s capacity state from the list without opening the row', async () => {
    show('?kind=Device');
    fireEvent.click(within(cell('Compute a02-02', 'Sale')).getByRole('button', { name: /^No sale record: No sale record, so it cannot be sold\./ }));
    expect(await screen.findByTestId('inventory-capacity-state-popover')).toHaveTextContent('No sale record, so it cannot be sold.');
    expect(url().get('record')).toBeNull();
  });

  it('drops the colour edge for a reason every listed row shares, and keeps it for a reason of its own', () => {
    // No Device reports its placement: every row is located by its installation plan.
    const planned = inventoryFixture.devices.filter(item => item.spec.claimRef.name === `${item.metadata.name}-install` && item.spec.reportedPlacement?.position !== undefined)
      .map(item => ({ ...item, spec: { ...item.spec, reportedPlacement: undefined } }));
    show('?kind=Device', undefined, toInventory(inventoryFixture.claims, planned, inventoryFixture.physical));
    const shared = 'Planned location from the planned slot; no placement reported';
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
