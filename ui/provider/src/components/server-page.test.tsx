// The Server page (slice 6): its header and cards answer "what is it, and is
// it OK?" from one page, for a healthy server, one needing action, one in use
// and one Fleet has no summary for; a Device that is not a server keeps the Device
// page. Summaries are the preview's own (summaries.json, derived by Fleet's
// projector), so nothing here computes a verdict.
import type { ReactNode } from 'react';
import { fireEvent, render, screen, within } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { HEALTH_WORDS, OPERATION_BANNER_WORDS, SERVER_PAGE, STAGES } from '../../../shared/wording';
import { PhysicalInventory } from './physical-inventory';
import { serverDetail } from './server-page';
import type { DetailView } from './inventory-record-detail';
import { PLUGIN_ID, PROVIDER_PROJECT } from '../lib/api';
import { FIXTURE_INVENTORY_CAPACITIES, FIXTURE_INVENTORY_OFFERING } from '../lib/fixtures';
import { FIXTURE_ALLOCATIONS } from '../lib/machine-fixtures';
import { fixtureInventory } from '../lib/inventory-fixtures';
import { SERVER_STATUS_QUERY_KEY, SUMMARY_MAX_AGE_MS, type RawServerStatus } from '../lib/server-status';
import { fixtureServerStatuses } from '../lib/server-status-fixtures';
import { toMachineCapacity, toMachineOffering } from '../types';
import { deviceOperationsKey, OPERATIONS_QUERY_KEY, operationRecord, type OperationKind, type OperationRecord } from '../lib/operations';
import { POWER_QUERY_KEY } from '../lib/device-power';
import { fixtureDeviceOperations } from '../lib/operation-fixtures';
import type { DeviceAddress } from '../../../shared/fleet-api';

const BASE = '/plugins/metal/inventory';
const HEALTHY = 'example-srv-a02-03';
const NEEDS_ACTION = 'example-srv-a01-05';
const IN_USE = 'example-srv-a01-01';
const NO_SUMMARY = 'example-srv-a03-01';

// The fixture summaries hold one for every Device; this one has none, as a server Fleet has not written a summary for.
const withoutSummary = (name: string) => fixtureServerStatuses().filter(status => status.metadata.name !== name);

function show(name: string, { tab, summaries = withoutSummary(NO_SUMMARY), salePermission = { allowed: true }, operations, allocations = FIXTURE_ALLOCATIONS, inventory = fixtureInventory(), active, unreadable = [], summaryError }: { tab?: string; summaries?: RawServerStatus[]; salePermission?: { allowed: boolean; reason?: string }; operations?: OperationRecord[]; allocations?: typeof FIXTURE_ALLOCATIONS; inventory?: ReturnType<typeof fixtureInventory>; active?: OperationRecord; unreadable?: OperationKind[]; summaryError?: boolean } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData([PLUGIN_ID, 'machinecapacities', PROVIDER_PROJECT], FIXTURE_INVENTORY_CAPACITIES.map(toMachineCapacity));
  client.setQueryData([PLUGIN_ID, 'machineallocations', PROVIDER_PROJECT], allocations);
  client.setQueryData([PLUGIN_ID, 'machineofferings', PROVIDER_PROJECT], [toMachineOffering(FIXTURE_INVENTORY_OFFERING)]);
  // summaryError: the summaries were never read, and the read failed.
  if (!summaryError) client.setQueryData(SERVER_STATUS_QUERY_KEY, summaries);
  client.setQueryData([PLUGIN_ID, 'sale-permission', 'default'], salePermission);
  if (operations) client.setQueryData(OPERATIONS_QUERY_KEY, { records: operations, unreadable: [] });
  // The banner's reads: this Device's operations by its incarnation, and its custody, naming `active` when one runs.
  const device = [...inventory.slots.flatMap(slot => slot.devices), ...inventory.unboundDevices].find(item => item.metadata.name === name);
  if (device) {
    client.setQueryData(deviceOperationsKey(device), { records: (operations ?? []).filter(record => record.device === name), unreadable });
    client.setQueryData([...POWER_QUERY_KEY, 'custody', name, device.metadata.uid], active ? { metadata: { name }, spec: { deviceRef: { name }, holder: { type: 'Service' }, fence: 4, activeOperation: { kind: active.kind, name: active.name, fence: 4, phase: active.phase, admittedAt: active.admittedAt, deadline: active.deadline, creator: { username: 'staff@example.com' } } } } : null);
  }
  // The host labels a project "Organization / Project".
  client.setQueryData([PLUGIN_ID, 'project-label', 'example-project-alpha'], 'Example Org / Alpha');
  client.setQueryData([PLUGIN_ID, 'project-label', 'example-project-bravo'], 'Example Org / Bravo');
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Not found' }, { status: 404 })));
  const query = `?kind=Device&record=${name}&namespace=default${tab ? `&tab=${tab}` : ''}`;
  return render(<QueryClientProvider client={client}><MemoryRouter initialEntries={[`${BASE}${query}`]}><PhysicalInventory inventory={inventory} /></MemoryRouter></QueryClientProvider>);
}

afterEach(() => { vi.unstubAllGlobals(); });

const card = (name: string) => within(screen.getByTestId(`fleet-plugin-server-${name}`));
const fact = (scope: ReturnType<typeof card>, label: string) => scope.getByText(label, { selector: 'dt' }).nextElementSibling as HTMLElement;
const badges = () => screen.getByTestId('fleet-plugin-server-badges');
const W = SERVER_PAGE;
const C = W.cards;

/** The fixture inventory with spec.addresses recorded on one Device. */
function withAddresses(name: string, addresses: DeviceAddress[]) {
  const inventory = fixtureInventory();
  const add = <T extends { metadata: { name: string }; spec: object }>(device: T): T => device.metadata.name === name ? { ...device, spec: { ...device.spec, addresses } } : device;
  return { ...inventory, slots: inventory.slots.map(slot => ({ ...slot, devices: slot.devices.map(add) })), unboundDevices: inventory.unboundDevices.map(add) };
}
const addressRows = (scope: ReturnType<typeof card>) => within(scope.getByRole('table', { name: C.network.addresses })).getAllByRole('row').map(row => [...row.children].map(cell => cell.textContent));

describe('Server page: header and cards', () => {
  it('reads a healthy, free server as Offered and OK, with nothing to do and no holder', () => {
    show(HEALTHY);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Compute a02-03');
    expect(badges()).toHaveTextContent(new RegExp(`^${STAGES.find(stage => stage.key === 'offered')!.staff}${HEALTH_WORDS.ok.staff}$`));
    expect(fact(card('health'), C.health.health)).toHaveTextContent('Free for any project with an offering for its pool.');
    expect(screen.queryByTestId('fleet-plugin-server-next')).toBeNull();
    expect(fact(card('lifecycle'), W.who.holder)).toHaveTextContent(/^No one$/);
    expect(card('lifecycle').queryByText(W.who.customer, { selector: 'dt' })).toBeNull();
  });

  it('reads a server that needs action with its reason and one next step', () => {
    show(NEEDS_ACTION);
    expect(badges()).toHaveTextContent(HEALTH_WORDS['needs-action'].staff);
    expect(fact(card('health'), C.health.health)).toHaveTextContent("The management controller's TLS key has not been approved.");
    expect(screen.getByTestId('fleet-plugin-server-next')).toHaveTextContent('Approve the BMC key');
  });

  it('names the customer, project and Machine of a server in use, with links', () => {
    show(IN_USE);
    const lifecycle = card('lifecycle');
    expect(fact(lifecycle, C.lifecycle.stage)).toHaveTextContent(/^In use/);
    expect(fact(lifecycle, W.who.holder)).toHaveTextContent(/^Customer$/);
    expect(fact(lifecycle, W.who.customer)).toHaveTextContent(/^Example Org$/);
    expect(lifecycle.getByRole('link', { name: 'Alpha' })).toHaveAttribute('href', '/plugins/metal/machines?project=example-project-alpha');
    expect(lifecycle.getByRole('link', { name: 'web-01' }).getAttribute('href')).toContain('machine=web-01');
    expect(fact(lifecycle, W.who.allocation)).toHaveTextContent('Active');
    // The reason reads the project by its label, as the Servers page does.
    expect(fact(card('health'), C.health.health)).toHaveTextContent('Used by web-01 in Example Org / Alpha');
  });

  it('names the project a releasing server comes from, not a customer that holds it', () => {
    const releasing = (current: boolean) => withoutSummary(NO_SUMMARY).filter(status => current || status.metadata.name !== IN_USE).map(status => status.metadata.name !== IN_USE ? status
      : { ...status, status: { ...status.status!, stage: 'Releasing' as const, heldBy: { ...status.status!.heldBy, type: 'Release' as const, summary: 'Release', allocationPhase: 'Releasing' } } });
    const allocations = FIXTURE_ALLOCATIONS.map(item => item.spec.deviceRef.name === IN_USE ? { ...item, status: { ...item.status, phase: 'Releasing' } } : item);
    // The records say the same while there is no summary.
    for (const current of [true, false]) {
      const { unmount } = show(IN_USE, { summaries: releasing(current), allocations });
      const lifecycle = card('lifecycle');
      expect(fact(lifecycle, W.who.holder)).toHaveTextContent(/^Being released/);
      expect(lifecycle.queryByText(W.who.customer, { selector: 'dt' })).toBeNull();
      expect(lifecycle.queryByText(W.who.project, { selector: 'dt' })).toBeNull();
      expect(within(fact(lifecycle, 'Released by')).getByRole('link', { name: 'Example Org / Alpha' })).toBeInTheDocument();
      expect(fact(lifecycle, 'Machine')).toHaveTextContent('web-01 · released by Example Org / Alpha');
      unmount();
    }
  });

  it('fills Identity, Location, Power and health, Network, Hardware and Firmware from the Device and its discovery', () => {
    show(IN_USE);
    const identity = card('identity');
    expect(fact(identity, C.identity.serial)).toHaveTextContent(/^SYNTH-EX-/);
    expect(fact(identity, C.identity.assetTag)).toHaveTextContent(/^EX-ASSET-/);
    expect(identity.queryByRole('link', { name: /Installed hardware/ })).toBeNull();
    expect(fact(card('hardware'), C.hardware.cores)).toHaveTextContent(/^\d+ cores · \d+ threads · \d+ sockets$/);
    const location = card('location');
    expect(fact(location, C.place.rack).querySelector('a')).not.toBeNull();
    expect(fact(location, C.place.units)).toHaveTextContent(/^U\d+/);
    expect(location.getByRole('link', { name: C.place.elevation })).toBeInTheDocument();
    const health = card('health');
    expect(fact(health, C.health.power)).toHaveTextContent(/^On · \d+ min ago$/);
    expect(fact(card('firmware'), C.firmware.bmc)).toHaveTextContent(/^7\.10\.30/);
    expect(card('firmware').getByTestId('fleet-plugin-server-missing')).toHaveTextContent('Not recorded: BIOS, NIC');
    expect(fact(location, C.place.plannedSlot).querySelector('a')).not.toBeNull();
    expect(fact(location, C.place.depth)).toHaveTextContent(/depth/);
    const network = card('network');
    expect(fact(network, C.network.bmcAddress)).toHaveTextContent(/^https:\/\/192\.0\.2\./);
    const ports = within(network.getByRole('table', { name: C.network.ports })).getAllByRole('row').slice(1).map(row => row.textContent ?? '');
    expect(ports[0]).toMatch(/^Ethernet 0.*Leaf a01 › swp1/);
    expect(screen.queryByRole('region', { name: SERVER_PAGE.hardware.uplinks })).toBeNull();
  });

  it('reads Not recorded for what Fleet does not record, never an empty value', () => {
    show('example-srv-a03-01');
    const health = card('health');
    for (const label of [C.health.power, C.health.lastCheck]) expect(fact(health, label)).toHaveTextContent(C.notRecorded);
    expect(card('hardware').getByTestId('fleet-plugin-server-missing')).toHaveTextContent(/^Not reported: CPU, Cores, Memory/);
    expect(card('hardware').queryByText(C.hardware.cpu, { selector: 'dt' })).toBeNull();
  });

  it('shows a stalled install as one banner under the header, with the API\'s Next as written', () => {
    const ops = fixtureDeviceOperations(Date.now());
    const stalled = { ...operationRecord(ops.stalled.kind, ops.stalled.raw), device: HEALTHY };
    const failed = { ...operationRecord(ops.failed.kind, ops.failed.raw), device: HEALTHY };
    show(HEALTHY, { operations: [failed, stalled], active: stalled });
    const header = within(screen.getByTestId('fleet-plugin-server-header'));
    const banner = header.getByTestId('fleet-plugin-operation-banner');
    expect(banner).toHaveAttribute('data-state', 'stalled');
    expect(banner).toHaveTextContent(/^Install stalled · Installer running · No report for \d+m \d+s/);
    expect(within(banner).getByTestId('fleet-plugin-operation-banner-next').textContent).toBe(ops.stalled.raw.status!.progress!.stalledMessage);
    expect(within(banner).getByRole('link', { name: OPERATION_BANNER_WORDS.open })).toHaveAttribute('href', `/plugins/metal/operations?op_server=${HEALTHY}`);
    // One banner, and it is the header's only status: nothing else says what runs.
    expect(screen.getAllByTestId('fleet-plugin-operation-banner')).toHaveLength(1);
    expect(header.getAllByRole('status')).toEqual([banner]);
    expect(screen.queryByTestId('fleet-plugin-server-operations')).toBeNull();
  });

  it('shows no banner once the newest operation succeeded or was cancelled, and none with no operation', () => {
    const ops = fixtureDeviceOperations(Date.now());
    for (const key of ['succeeded', 'cancelled'] as const) {
      const { unmount } = show(HEALTHY, { operations: [{ ...operationRecord(ops[key].kind, ops[key].raw), device: HEALTHY }] });
      expect(screen.queryByTestId('fleet-plugin-operation-banner')).toBeNull();
      unmount();
    }
    show(HEALTHY, { operations: [] });
    expect(screen.queryByTestId('fleet-plugin-operation-banner')).toBeNull();
  });

  it('does not read a listed run as running when custody names none', () => {
    const ops = fixtureDeviceOperations(Date.now());
    show(HEALTHY, { operations: [{ ...operationRecord(ops.stalled.kind, ops.stalled.raw), device: HEALTHY }] });
    expect(screen.queryByTestId('fleet-plugin-operation-banner')).toBeNull();
  });

  it('says the operations could not be read, rather than nothing', () => {
    show(HEALTHY, { operations: [], unreadable: ['DeviceWipe'] });
    expect(screen.getByTestId('fleet-plugin-operation-banner')).toHaveAttribute('data-state', 'unreadable');
    expect(screen.getByTestId('fleet-plugin-operation-banner')).toHaveTextContent(OPERATION_BANNER_WORDS.unreadable);
  });

  it('ends the History card with All operations, filtered to this server', () => {
    show(HEALTHY);
    fireEvent.click(screen.getByRole('button', { name: C.history.title }));
    expect(within(screen.getByTestId('fleet-plugin-server-history-card')).getByRole('link', { name: C.history.allOperations })).toHaveAttribute('href', `/plugins/metal/operations?op_server=${HEALTHY}`);
  });

  it.each([
    ['an installed image, by its label and build, with when', IN_USE, /^Debian 12 · 15 Dec build · installed 3 hours ago$/],
    ['a proven wipe', HEALTHY, /^Not installed$/],
    ['an install that did not complete', 'example-srv-a01-02', /^Unknown$/],
    ['a disk nothing has recorded', NEEDS_ACTION, /^Not recorded yet$/],
    ['a server with no summary', NO_SUMMARY, /^Unknown$/],
  ])('reads the OS from the boot disk record: %s', (_, name, words) => {
    show(name);
    expect(fact(card('lifecycle'), C.os.label)).toHaveTextContent(words);
  });

  it('reads the OS without the customer Machine: no customer project is read', () => {
    show(IN_USE);
    const calls = (fetch as unknown as { mock: { calls: unknown[][] } }).mock.calls.map(call => String(call[0]));
    expect(calls.filter(url => url.includes('/machines/'))).toEqual([]);
  });

  it('reads Wiping while a release wipes a server whose record still says Installed (#1118)', () => {
    const wiping = withoutSummary(NO_SUMMARY).map(status => status.metadata.name !== IN_USE ? status
      : { ...status, status: { ...status.status!, stage: 'Releasing' as const, operation: { kind: 'DeviceWipe', name: 'example-release-wipe', phase: 'Dispatched' } } });
    show(IN_USE, { summaries: wiping });
    expect(fact(card('lifecycle'), C.os.label)).toHaveTextContent(/^Wiping$/);
  });

  it('reads a reinstall over the recorded image in the row and the banner alike, by the label the install recorded', () => {
    const now = Date.now();
    const install = { ...operationRecord('DeviceInstallation', { metadata: { name: 'example-reinstall', annotations: { 'fleet.datumapis.com/image-display-name': 'Ubuntu 24.04' } }, spec: { deviceRef: { name: IN_USE }, image: { name: 'ubuntu-24-04-20261201' } }, status: { phase: 'Dispatched', fence: 4, admittedAt: new Date(now - 60_000).toISOString(), deadline: new Date(now + 3_600_000).toISOString() } }), device: IN_USE };
    const running = withoutSummary(NO_SUMMARY).map(status => status.metadata.name !== IN_USE ? status
      : { ...status, status: { ...status.status!, operation: { kind: 'DeviceInstallation', name: 'example-reinstall', phase: 'Dispatched' } } });
    show(IN_USE, { summaries: running, operations: [install], active: install });
    expect(fact(card('lifecycle'), C.os.label)).toHaveTextContent(/^Reinstalling Ubuntu 24\.04$/);
    expect(screen.getByTestId('fleet-plugin-operation-banner')).toHaveTextContent(/^Reinstalling Ubuntu 24\.04/);
  });

  it('keeps the recorded image in the row while the banner reads the install waiting', () => {
    const install = { ...operationRecord('DeviceInstallation', { metadata: { name: 'example-reinstall', annotations: { 'fleet.datumapis.com/image-display-name': 'Ubuntu 24.04' } }, spec: { deviceRef: { name: IN_USE }, image: { name: 'ubuntu-24-04-20261201' } }, status: { phase: 'Pending' } }), device: IN_USE };
    const waiting = withoutSummary(NO_SUMMARY).map(status => status.metadata.name !== IN_USE ? status
      : { ...status, status: { ...status.status!, operation: { kind: 'DeviceInstallation', name: 'example-reinstall', phase: 'Pending' } } });
    show(IN_USE, { summaries: waiting, operations: [install], active: install });
    expect(screen.getByTestId('fleet-plugin-operation-banner')).toHaveAttribute('data-state', 'waiting');
    expect(fact(card('lifecycle'), C.os.label)).toHaveTextContent(/^Debian 12 · 15 Dec build · installed 3 hours ago$/);
  });

  it('shows no OS while the summary loads, and Unknown once its read fails', async () => {
    show(HEALTHY, { summaryError: true });
    expect(fact(card('lifecycle'), C.os.label)).toHaveAttribute('aria-busy', 'true');
    expect(fact(card('lifecycle'), C.os.label)).toHaveTextContent(/^$/);
    // The read fails: the fetch stub answers 404.
    expect(await screen.findByText(C.os.unknown, { selector: '[data-testid="fleet-plugin-server-os"] dd *' })).toBeInTheDocument();
  });

  it('reads health Unknown when Fleet has no summary, and takes the stage and holder from the records', () => {
    show(NO_SUMMARY);
    expect(badges()).toHaveTextContent(new RegExp(`${HEALTH_WORDS.unknown.staff}$`));
    expect(fact(card('lifecycle'), C.lifecycle.stage)).toHaveTextContent(W.records.hint);
    expect(screen.queryByTestId('fleet-plugin-server-next')).toBeNull();
  });

  it('keeps the holder and Machine the records show when the summary goes stale, marked as from records', () => {
    const old = fixtureServerStatuses(Date.now() - SUMMARY_MAX_AGE_MS - 60_000);
    show(IN_USE, { summaries: old });
    expect(badges()).toHaveTextContent(HEALTH_WORDS.unknown.staff);
    expect(fact(card('lifecycle'), W.who.holder)).toHaveTextContent(`Customer · ${W.records.hint}`);
    expect(card('lifecycle').getByRole('link', { name: 'web-01' })).toBeInTheDocument();
    expect(fact(card('lifecycle'), C.lifecycle.stage)).toHaveTextContent(/^In use/);
    const sale = screen.getByTestId('fleet-plugin-device-usage').querySelector('[data-from="records"]');
    expect(sale).toHaveTextContent(new RegExp(`^In use · ${HEALTH_WORDS.unknown.staff} · ${W.records.hint}$`));
  });
});

describe('Server page: header', () => {
  it.each([
    ['a current reading with its age', 5 * 60_000, /On · 5 min ago$/, null],
    ['a reading over two hours old as stale', 3 * 3_600_000, /On · Stale\. Check: Power was last read 3 h ago, over the 2 h limit, so it may have changed · 3 h ago$/, 'warning'],
  ])('shows %s, in the header and the health card', (_, age, words, tone) => {
    const inventory = fixtureInventory();
    const discovery = inventory.slots.flatMap(slot => slot.devices).find(device => device.metadata.name === IN_USE)!.status!.discovery!;
    discovery.inventory!.observedAt = new Date(Date.now() - age).toISOString();
    show(IN_USE, { inventory });
    const header = screen.getByTestId('fleet-plugin-server-header').querySelector<HTMLElement>('.fleet-site-fact:last-child')!;
    for (const place of [header, fact(card('health'), C.health.power)]) {
      expect(place).toHaveTextContent(words);
      expect(within(place).getByText(/^On/).getAttribute('data-tone')).toBe(tone);
    }
  });

  it('offers only Power and Qualify: no sale, edit, refresh or More', () => {
    show(HEALTHY);
    const actions = within(screen.getByTestId('fleet-plugin-server-actions'));
    // Each control renders nothing while its permission is not granted.
    for (const button of actions.queryAllByRole('button')) expect(button).toHaveTextContent(/^(Power|Qualify)/);
    const header = within(screen.getByTestId('fleet-plugin-server-header'));
    for (const name of ['Edit record', 'More server actions', 'Put up for sale', 'Take off sale', 'Refresh inventory']) expect(header.queryByRole('button', { name })).toBeNull();
    expect(screen.queryByText(/Managed elsewhere/)).toBeNull();
  });
});

describe('Server page: cards below the top cards', () => {
  it('has no tabs, and keeps History and Records collapsed at the bottom until opened', () => {
    show(HEALTHY);
    expect(screen.queryByRole('tablist')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-history')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: C.history.title }));
    expect(within(screen.getByTestId('fleet-plugin-server-history')).getByRole('region', { name: /^History/ })).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: C.records.title }));
    expect(card('records').getByText(W.overview.device, { selector: 'dt' }).nextElementSibling).toHaveTextContent(HEALTHY);
    const order = [...screen.getByTestId('fleet-plugin-server-cards').querySelectorAll('[role="region"][data-testid^="fleet-plugin-server-"]')].map(region => region.getAttribute('data-testid'));
    expect(order.slice(-2)).toEqual(['fleet-plugin-server-history-card', 'fleet-plugin-server-records']);
  });

  it('marks a port two Cables name as Records disagree, and an uncabled port as Not recorded', () => {
    const ports = () => within(card('network').getByRole('table', { name: C.network.ports })).getAllByRole('row').slice(1).map(row => within(row).getAllByRole('cell').map(cell => cell.textContent));
    const view = show(IN_USE);
    expect(ports()[1]).toContain('Records disagree');
    view.unmount();
    show(HEALTHY);
    expect(ports().map(row => row.join(' '))).toEqual(expect.arrayContaining([expect.stringContaining(W.hardware.notRecorded)]));
  });

  it('follows each PSU to its feed and PDU outlet, leaving out a draw no collector reports', () => {
    show(IN_USE);
    const power = within(card('power-feeds').getByRole('table', { name: C.powerFeeds.title }));
    expect(power.getAllByRole('columnheader').map(cell => cell.textContent)).not.toContain(W.hardware.draw);
    const rows = power.getAllByRole('row').slice(1).map(row => within(row).getAllByRole('cell').map(cell => cell.textContent));
    expect(rows.length).toBeGreaterThan(0);
    expect(rows.some(([, , outlet]) => / › /.test(outlet ?? ''))).toBe(true);
    expect(screen.queryByRole('region', { name: W.hardware.sensors })).toBeNull();
  });
});

describe('Server page: addresses', () => {
  it('lists the recorded addresses on the Network card, primary first, with their interface', () => {
    show(HEALTHY, { inventory: withAddresses(HEALTHY, [
      { address: '2001:db8:2::3/64', family: 'IPv6', interface: 'bond0' },
      { address: '198.51.100.3/24', family: 'IPv4', interface: 'bond0' },
      { address: '203.0.113.3/24', family: 'IPv4', interface: 'bond0', primary: true },
    ]) });
    expect(addressRows(card('network'))).toEqual([
      [C.network.address, C.network.interface],
      [`203.0.113.3/24${C.network.primary}`, 'bond0'],
      ['198.51.100.3/24', 'bond0'],
      ['2001:db8:2::3/64', 'bond0'],
    ]);
    // Primary is a muted word, not a pill.
    expect(card('network').getByText(C.network.primary).closest('[data-tone]')).toBeNull();
  });

  it('shows an IPv6-only address without an interface column when none is recorded', () => {
    show(HEALTHY, { inventory: withAddresses(HEALTHY, [{ address: '2001:db8:2::3/64', family: 'IPv6', primary: true }]) });
    expect(addressRows(card('network'))).toEqual([[C.network.address], [`2001:db8:2::3/64${C.network.primary}`]]);
  });

  it('adds nothing when no address is recorded', () => {
    show(HEALTHY);
    expect(screen.queryByTestId('fleet-plugin-device-addresses')).toBeNull();
    expect(card('network').queryByRole('table', { name: C.network.addresses })).toBeNull();
  });

  it("lists a network Device's addresses on its Management card", () => {
    show('example-leaf-a01', { inventory: withAddresses('example-leaf-a01', [{ address: '192.0.2.250/24', family: 'IPv4', interface: 'mgmt0', primary: true }]) });
    const management = within(screen.getByTestId('fleet-plugin-device-management'));
    expect(within(management.getByRole('table', { name: C.network.addresses })).getAllByRole('row').map(row => row.textContent)).toEqual([
      `${C.network.address}${C.network.interface}`,
      `192.0.2.250/24${C.network.primary}mgmt0`,
    ]);
  });
});

describe('Device page for a Device that is not a server', () => {
  it('gets the device header and cards: no server cards, no tabs', () => {
    show('example-leaf-a01');
    expect(screen.queryByTestId('fleet-plugin-server-header')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-cards')).toBeNull();
    expect(screen.queryByTestId('fleet-plugin-server-actions')).toBeNull();
    expect(screen.getByTestId('fleet-plugin-device-header')).toBeInTheDocument();
    expect(screen.getByTestId('fleet-plugin-device-cards')).toBeInTheDocument();
    expect(screen.queryByRole('tablist')).toBeNull();
  });
});

describe('Server page: issue Review links', () => {
  const view = (management: unknown): DetailView => ({
    summary: undefined,
    issues: [{ id: 'claim', text: 'a', tab: 'location' }, { id: 'nic', text: 'b', tab: 'hardware' }, { id: 'none', text: 'c' }],
    primary: null,
    tabs: [],
    parts: { management: management as ReactNode },
  });
  const links = (management: unknown) => serverDetail({} as never, {} as never, view(management)).issues.map(issue => issue.href);

  it('links to the discovery card only when it renders', () => {
    expect(links('management')).toEqual(['#fleet-server-location', '#fleet-server-discovery', undefined]);
    expect(links(undefined)).toEqual(['#fleet-server-location', undefined, undefined]);
  });
});
